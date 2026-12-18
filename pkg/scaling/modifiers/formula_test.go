/*
Copyright 2026 The KEDA Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package modifiers

import (
	"testing"

	"github.com/expr-lang/expr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v2 "k8s.io/api/autoscaling/v2"
	"k8s.io/apimachinery/pkg/api/resource"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/metrics/pkg/apis/external_metrics"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/scaling/cache"
)

func TestArrayContainsElement(t *testing.T) {
	tests := []struct {
		name     string
		element  string
		array    []string
		expected bool
	}{
		{
			name:     "element found exact case",
			element:  "trigger1",
			array:    []string{"trigger1", "trigger2"},
			expected: true,
		},
		{
			name:     "element found case insensitive",
			element:  "Trigger1",
			array:    []string{"trigger1", "trigger2"},
			expected: true,
		},
		{
			name:     "element not found",
			element:  "trigger3",
			array:    []string{"trigger1", "trigger2"},
			expected: false,
		},
		{
			name:     "empty array",
			element:  "trigger1",
			array:    []string{},
			expected: false,
		},
		{
			name:     "empty element in non-empty array",
			element:  "",
			array:    []string{"trigger1", "trigger2"},
			expected: false,
		},
		{
			name:     "empty element in array with empty string",
			element:  "",
			array:    []string{"", "trigger1"},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ArrayContainsElement(tt.element, tt.array)
			if result != tt.expected {
				t.Errorf("ArrayContainsElement(%q, %v) = %v, want %v", tt.element, tt.array, result, tt.expected)
			}
		})
	}
}

func TestScalingModifierTriggerValue(t *testing.T) {
	const metricName = "trigger-a"
	metric := external_metrics.ExternalMetricValue{
		MetricName: metricName,
		Value:      *resource.NewMilliQuantity(7000, resource.DecimalSI),
		Timestamp:  v1.Now(),
	}
	compiled, err := expr.Compile("trigger ?? 42.0")
	require.NoError(t, err)
	tests := []struct {
		name        string
		health      *kedav1alpha1.HealthStatus
		unavailable bool
		want        int64
	}{
		{name: "no health status returns the metric value", want: 7000},
		{name: "below threshold returns the metric value", health: &kedav1alpha1.HealthStatus{NumberOfFailures: new(int32(2)), Status: kedav1alpha1.HealthStatusFailing}, want: 7000},
		{name: "at threshold returns the metric value", health: &kedav1alpha1.HealthStatus{NumberOfFailures: new(int32(3)), Status: kedav1alpha1.HealthStatusFailing}, want: 7000},
		{name: "stale failure status does not hide a metric", health: &kedav1alpha1.HealthStatus{NumberOfFailures: new(int32(4)), Status: kedav1alpha1.HealthStatusFailing}, want: 7000},
		{name: "unavailable input uses fallback despite stale healthy status", health: &kedav1alpha1.HealthStatus{NumberOfFailures: new(int32(0)), Status: kedav1alpha1.HealthStatusHappy}, unavailable: true, want: 42000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			so := &kedav1alpha1.ScaledObject{
				Spec:   kedav1alpha1.ScaledObjectSpec{Fallback: &kedav1alpha1.Fallback{FailureThreshold: 3, Replicas: 5, Behavior: kedav1alpha1.FallbackBehaviorScalingModifiers}},
				Status: kedav1alpha1.ScaledObjectStatus{Health: map[string]kedav1alpha1.HealthStatus{}},
			}
			if tt.health != nil {
				so.Status.Health[metricName] = *tt.health
			}
			unavailable := map[string]struct{}{}
			if tt.unavailable {
				unavailable[metricName] = struct{}{}
			}
			result, err := calculateScalingModifiersFormula(so, []external_metrics.ExternalMetricValue{metric}, &cache.ScalersCache{CompiledFormula: compiled}, map[string]string{metricName: "trigger"}, unavailable, nil)
			require.NoError(t, err)
			require.Len(t, result, 1)
			assert.Equal(t, tt.want, result[0].Value.MilliValue())
		})
	}
}

func TestGetPairTriggerAndMetric(t *testing.T) {
	tests := []struct {
		name          string
		scaledObject  *kedav1alpha1.ScaledObject
		metric        string
		trigger       string
		expectedPair  map[string]string
		expectedError bool
	}{
		{
			name: "no formula defined returns empty map",
			scaledObject: &kedav1alpha1.ScaledObject{
				Spec: kedav1alpha1.ScaledObjectSpec{},
			},
			metric:        "metric1",
			trigger:       "trigger1",
			expectedPair:  map[string]string{},
			expectedError: false,
		},
		{
			name: "formula defined with valid trigger returns pair",
			scaledObject: &kedav1alpha1.ScaledObject{
				Spec: kedav1alpha1.ScaledObjectSpec{
					Advanced: &kedav1alpha1.AdvancedConfig{
						ScalingModifiers: kedav1alpha1.ScalingModifiers{
							Formula: "trigger1 + trigger2",
						},
					},
				},
			},
			metric:        "s0-metric1",
			trigger:       "trigger1",
			expectedPair:  map[string]string{"s0-metric1": "trigger1"},
			expectedError: false,
		},
		{
			name: "formula defined with empty trigger returns error",
			scaledObject: &kedav1alpha1.ScaledObject{
				Spec: kedav1alpha1.ScaledObjectSpec{
					Advanced: &kedav1alpha1.AdvancedConfig{
						ScalingModifiers: kedav1alpha1.ScalingModifiers{
							Formula: "trigger1 + trigger2",
						},
					},
				},
			},
			metric:        "s0-metric1",
			trigger:       "",
			expectedPair:  map[string]string{},
			expectedError: true,
		},
		{
			name: "nil advanced returns empty map",
			scaledObject: &kedav1alpha1.ScaledObject{
				Spec: kedav1alpha1.ScaledObjectSpec{
					Advanced: nil,
				},
			},
			metric:        "metric1",
			trigger:       "trigger1",
			expectedPair:  map[string]string{},
			expectedError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := GetPairTriggerAndMetric(tt.scaledObject, tt.metric, tt.trigger)
			if (err != nil) != tt.expectedError {
				t.Errorf("GetPairTriggerAndMetric() error = %v, expectedError %v", err, tt.expectedError)
				return
			}
			if len(result) != len(tt.expectedPair) {
				t.Errorf("GetPairTriggerAndMetric() returned %d pairs, want %d", len(result), len(tt.expectedPair))
				return
			}
			for k, v := range tt.expectedPair {
				if result[k] != v {
					t.Errorf("GetPairTriggerAndMetric()[%q] = %q, want %q", k, result[k], v)
				}
			}
		})
	}
}

func TestCalculateScalingModifiersFormula(t *testing.T) {
	formula := "trigger1 + trigger2"
	compiledFormula, err := expr.Compile(formula)
	if err != nil {
		t.Fatalf("failed to compile formula: %v", err)
	}

	metric1 := external_metrics.ExternalMetricValue{
		MetricName: "s0-metric1",
		Value:      *resource.NewMilliQuantity(2000, resource.DecimalSI),
		Timestamp:  v1.Now(),
	}
	metric2 := external_metrics.ExternalMetricValue{
		MetricName: "s1-metric2",
		Value:      *resource.NewMilliQuantity(5000, resource.DecimalSI),
		Timestamp:  v1.Now(),
	}

	pairList := map[string]string{
		"s0-metric1": "trigger1",
		"s1-metric2": "trigger2",
	}

	cacheObj := &cache.ScalersCache{
		CompiledFormula: compiledFormula,
	}

	scaledObject := &kedav1alpha1.ScaledObject{}

	result, err := calculateScalingModifiersFormula(
		scaledObject,
		[]external_metrics.ExternalMetricValue{metric1, metric2},
		cacheObj,
		pairList,
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("calculateScalingModifiersFormula() error = %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("calculateScalingModifiersFormula() returned %d metrics, want 1", len(result))
	}
	if result[0].MetricName != kedav1alpha1.CompositeMetricName {
		t.Errorf("metric name = %v, want %v", result[0].MetricName, kedav1alpha1.CompositeMetricName)
	}

	// trigger1=2 + trigger2=5 = 7, stored as 7000m
	expectedMilli := int64(7000)
	if result[0].Value.MilliValue() != expectedMilli {
		t.Errorf("metric value = %v milli, want %v milli", result[0].Value.MilliValue(), expectedMilli)
	}
}

func TestCalculateScalingModifiersFormulaFallbackReplicas(t *testing.T) {
	// "trigger1 ?? trigger2" with no constant fallback: when both triggers
	// resolve to nil, expr returns nil and the evaluator substitutes
	// Fallback.Replicas * target as the composite metric value.
	compiled, err := expr.Compile("trigger1 ?? trigger2")
	require.NoError(t, err)

	failing := func(name string) external_metrics.ExternalMetricValue {
		return external_metrics.ExternalMetricValue{
			MetricName: name,
			Value:      *resource.NewQuantity(-1, resource.DecimalSI), // placeholder, marked unavailable in the observation
			Timestamp:  v1.Now(),
		}
	}
	so := &kedav1alpha1.ScaledObject{
		Spec: kedav1alpha1.ScaledObjectSpec{
			Advanced: &kedav1alpha1.AdvancedConfig{
				ScalingModifiers: kedav1alpha1.ScalingModifiers{Target: "2"},
			},
			Fallback: &kedav1alpha1.Fallback{
				FailureThreshold: 3,
				Replicas:         7,
				Behavior:         kedav1alpha1.FallbackBehaviorScalingModifiers,
			},
		},
	}

	result, err := calculateScalingModifiersFormula(
		so,
		[]external_metrics.ExternalMetricValue{failing("s0-trigger1"), failing("s1-trigger2")},
		&cache.ScalersCache{CompiledFormula: compiled},
		map[string]string{"s0-trigger1": "trigger1", "s1-trigger2": "trigger2"},
		map[string]struct{}{"s0-trigger1": {}, "s1-trigger2": {}},
		nil,
	)
	require.NoError(t, err)
	require.Len(t, result, 1)
	// Replicas (7) * target (2) = 14 → HPA divides by target → 7 desired.
	assert.Equal(t, int64(14000), result[0].Value.MilliValue())
}

func TestCalculateScalingModifiersFormulaValueFallbackReplicas(t *testing.T) {
	compiled, err := expr.Compile("trigger1 ?? trigger2")
	require.NoError(t, err)

	so := &kedav1alpha1.ScaledObject{
		Spec: kedav1alpha1.ScaledObjectSpec{
			Advanced: &kedav1alpha1.AdvancedConfig{
				ScalingModifiers: kedav1alpha1.ScalingModifiers{
					Target:     "10",
					MetricType: v2.ValueMetricType,
				},
			},
			Fallback: &kedav1alpha1.Fallback{
				FailureThreshold: 1,
				Replicas:         2,
				Behavior:         kedav1alpha1.FallbackBehaviorScalingModifiers,
			},
		},
	}

	metrics := []external_metrics.ExternalMetricValue{
		{MetricName: "s0-trigger1", Value: *resource.NewQuantity(-1, resource.DecimalSI)},
		{MetricName: "s1-trigger2", Value: *resource.NewQuantity(-1, resource.DecimalSI)},
	}
	normalizeCalls := 0
	result, err := calculateScalingModifiersFormula(
		so,
		metrics,
		&cache.ScalersCache{CompiledFormula: compiled},
		map[string]string{"s0-trigger1": "trigger1", "s1-trigger2": "trigger2"},
		map[string]struct{}{"s0-trigger1": {}, "s1-trigger2": {}},
		func(value float64) (float64, error) {
			normalizeCalls++
			assert.Equal(t, 20.0, value)
			return value / 4, nil
		},
	)
	require.NoError(t, err)
	require.Len(t, result, 1)
	assert.Equal(t, 1, normalizeCalls)

	// With 4 ready replicas, a Value metric of 5 at target 10 gives:
	// ceil(4 * 5 / 10) = 2 desired replicas.
	assert.Equal(t, int64(5000), result[0].Value.MilliValue())
}

func TestCalculateScalingModifiersFormulaNilCompiled(t *testing.T) {
	cacheObj := &cache.ScalersCache{
		CompiledFormula: nil,
	}

	scaledObject := &kedav1alpha1.ScaledObject{}

	_, err := calculateScalingModifiersFormula(
		scaledObject,
		[]external_metrics.ExternalMetricValue{},
		cacheObj,
		map[string]string{},
		nil,
		nil,
	)
	if err == nil {
		t.Error("calculateScalingModifiersFormula() with nil compiled formula should return error")
	}
}
