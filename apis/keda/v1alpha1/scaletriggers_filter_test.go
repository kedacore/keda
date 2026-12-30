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

package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/kedacore/keda/v2/pkg/scalerfilter"
)

func TestVerifyScalerFilter(t *testing.T) {
	t.Cleanup(scalerfilter.Reset)

	triggers := []ScaleTriggers{{Type: "cron"}, {Type: "kafka"}}
	tests := []struct {
		name        string
		enabled     []string
		disabled    []string
		oldTriggers []ScaleTriggers
		errContains string
	}{
		{name: "no filter"},
		{name: "deny-list without a used type", disabled: []string{"prometheus"}},
		{name: "allow-list with every used type", enabled: []string{"cron", "kafka"}},
		{name: "deny-list with a used type", disabled: []string{"kafka"}, errContains: `scaler type "kafka" is disabled on this KEDA instance: it is listed in --disabled-scalers`},
		{name: "allow-list without a used type", enabled: []string{"cron"}, errContains: `scaler type "kafka" is disabled on this KEDA instance: it is not listed in --enabled-scalers`},
		{name: "update keeps a filtered type the object already used", disabled: []string{"kafka"}, oldTriggers: triggers},
		{name: "update adds a filtered type", disabled: []string{"kafka"}, oldTriggers: triggers[:1], errContains: `scaler type "kafka" is disabled`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := scalerfilter.Configure(tt.enabled, tt.disabled)
			require.NoError(t, err)

			err = verifyScalerFilter(triggers, tt.oldTriggers)
			if tt.errContains == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.errContains)
			}
		})
	}
}

func TestScaledJobWebhookScalerFilter(t *testing.T) {
	t.Cleanup(scalerfilter.Reset)
	_, err := scalerfilter.Configure(nil, []string{"kafka"})
	require.NoError(t, err)

	dryRun := false
	newScaledJob := func(finalizers []string, triggerTypes ...string) *ScaledJob {
		sj := &ScaledJob{ObjectMeta: metav1.ObjectMeta{Name: "sj", Namespace: "default", Finalizers: finalizers}}
		for _, triggerType := range triggerTypes {
			sj.Spec.Triggers = append(sj.Spec.Triggers, ScaleTriggers{Type: triggerType})
		}
		return sj
	}

	_, err = newScaledJob(nil, "kafka").ValidateCreate(&dryRun)
	require.ErrorContains(t, err, `scaler type "kafka" is disabled`)

	_, err = newScaledJob(nil, "cron").ValidateCreate(&dryRun)
	require.NoError(t, err)

	// An existing object with a filtered scaler must stay deletable when it
	// carries more than one finalizer, as with foreground cascading deletion.
	old := newScaledJob([]string{"finalizer.keda.sh", "foregroundDeletion"}, "kafka")
	_, err = newScaledJob([]string{"foregroundDeletion"}, "kafka").ValidateUpdate(old, &dryRun)
	require.NoError(t, err)

	_, err = newScaledJob(nil, "cron", "kafka").ValidateUpdate(newScaledJob(nil, "cron"), &dryRun)
	require.ErrorContains(t, err, `scaler type "kafka" is disabled`)
}

// TestScaledObjectWebhookCountsFilteredRequest verifies that a request the
// scaler filter rejects is counted as a validation as well as an error, so
// that the error counter cannot exceed the validation counter.
func TestScaledObjectWebhookCountsFilteredRequest(t *testing.T) {
	t.Cleanup(scalerfilter.Reset)
	_, err := scalerfilter.Configure(nil, []string{"kafka"})
	require.NoError(t, err)

	const namespace = "scaler-filter-metrics-test"
	counterValue := func(name string) float64 {
		families, err := metrics.Registry.Gather()
		require.NoError(t, err)
		var total float64
		for _, family := range families {
			if family.GetName() != name {
				continue
			}
			for _, metric := range family.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "namespace" && label.GetValue() == namespace {
						total += metric.GetCounter().GetValue()
					}
				}
			}
		}
		return total
	}

	const validations = "keda_webhook_scaled_object_validations_total"
	const validationErrors = "keda_webhook_scaled_object_validation_errors_total"
	validationsBefore, errorsBefore := counterValue(validations), counterValue(validationErrors)

	dryRun := false
	so := &ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "so", Namespace: namespace},
		Spec:       ScaledObjectSpec{Triggers: []ScaleTriggers{{Type: "kafka"}}},
	}
	_, err = so.ValidateCreate(&dryRun)
	require.ErrorContains(t, err, `scaler type "kafka" is disabled`)

	require.InDelta(t, 1, counterValue(validations)-validationsBefore, 0)
	require.InDelta(t, 1, counterValue(validationErrors)-errorsBefore, 0)

	// A rejected ScaledJob must not be counted on the ScaledObject counters.
	validationsBefore, errorsBefore = counterValue(validations), counterValue(validationErrors)
	sj := &ScaledJob{
		ObjectMeta: metav1.ObjectMeta{Name: "sj", Namespace: namespace},
		Spec:       ScaledJobSpec{Triggers: []ScaleTriggers{{Type: "kafka"}}},
	}
	_, err = sj.ValidateCreate(&dryRun)
	require.ErrorContains(t, err, `scaler type "kafka" is disabled`)
	_, err = sj.ValidateUpdate(&ScaledJob{}, &dryRun)
	require.ErrorContains(t, err, `scaler type "kafka" is disabled`)

	require.InDelta(t, 0, counterValue(validations)-validationsBefore, 0)
	require.InDelta(t, 0, counterValue(validationErrors)-errorsBefore, 0)
}
