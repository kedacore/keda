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

package metricscollector

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func recordIdentityMetrics(metrics ScaledObjectMetrics, metric string) {
	metrics.RecordMetric("prometheus", 0, metric, 7)
	metrics.RecordLatency("prometheus", 0, metric, 2*time.Second)
	metrics.RecordActive("prometheus", 0, metric, true)
	metrics.RecordError("prometheus", 0, metric, errors.New("backend unavailable"))
}

func assertIdentityMetrics(t *testing.T, object metav1.Object, metricName string) {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(scalerMetricsValue, scalerMetricsLatency, scalerActive, scalerErrors)
	families, err := registry.Gather()
	require.NoError(t, err)
	wantValues := map[string]float64{
		"keda_scaler_metrics_value":           7,
		"keda_scaler_metrics_latency_seconds": 2,
		"keda_scaler_active":                  1,
		"keda_scaler_detail_errors_total":     1,
	}
	for name, want := range wantValues {
		count := 0
		for _, family := range families {
			if family.GetName() != name {
				continue
			}
			for _, metric := range family.Metric {
				labels := make(map[string]string)
				for _, label := range metric.Label {
					labels[label.GetName()] = label.GetValue()
				}
				if labels["namespace"] != object.GetNamespace() || labels["scaledObject"] != object.GetName() {
					continue
				}
				count++
				assert.Equal(t, metricName, labels["metric"], name)
				if metric.Counter != nil {
					assert.Equal(t, want, metric.Counter.GetValue(), name)
				} else {
					assert.Equal(t, want, metric.Gauge.GetValue(), name)
				}
			}
		}
		wantCount := 1
		if metricName == "" {
			wantCount = 0
		}
		assert.Equal(t, wantCount, count, name)
	}
}

func TestScaledObjectMetricsRejectsPreviousIdentities(t *testing.T) {
	collector := withPromCollector(t)
	for _, replacement := range []bool{false, true} {
		t.Run(map[bool]string{false: "generation", true: "uid"}[replacement], func(t *testing.T) {
			object := &metav1.ObjectMeta{Namespace: t.Name(), Name: "sample", UID: "original", Generation: 1}
			t.Cleanup(func() {
				ForgetScaledObjectMetrics(object.Namespace, object.Name)
				collector.DeleteScalerMetrics(object.Namespace, object.Name, true)
			})
			ResetScaledObjectMetrics(object)
			oldMetrics := ForScaledObject(object)
			recordIdentityMetrics(oldMetrics, "old")
			assertIdentityMetrics(t, object, "old")

			if replacement {
				object.UID = "replacement"
			} else {
				object.Generation++
			}
			ResetScaledObjectMetrics(object)
			recordIdentityMetrics(oldMetrics, "late")
			recordIdentityMetrics(ForScaledObject(object), "current")
			assertIdentityMetrics(t, object, "current")
		})
	}
}

func TestScaledObjectMetricsRejectsObservationsAfterUnregister(t *testing.T) {
	collector := withPromCollector(t)
	object := &metav1.ObjectMeta{Namespace: t.Name(), Name: "sample", UID: "original", Generation: 1}
	t.Cleanup(func() {
		ForgetScaledObjectMetrics(object.Namespace, object.Name)
		collector.DeleteScalerMetrics(object.Namespace, object.Name, true)
	})
	ResetScaledObjectMetrics(object)
	metrics := ForScaledObject(object)
	recordIdentityMetrics(metrics, "existing")
	ForgetScaledObjectMetrics(object.Namespace, object.Name)
	ForgetScaledObjectMetrics(object.Namespace, object.Name)
	recordIdentityMetrics(metrics, "late")
	assertIdentityMetrics(t, object, "existing")

	object.UID = "replacement"
	ResetScaledObjectMetrics(object)
	recordIdentityMetrics(metrics, "late-after-recreation")
	recordIdentityMetrics(ForScaledObject(object), "current")
	assertIdentityMetrics(t, object, "current")
}

func TestScaledObjectMetricsConcurrentResetAndRecording(t *testing.T) {
	collector := withPromCollector(t)
	object := &metav1.ObjectMeta{Namespace: t.Name(), Name: "sample", UID: "original", Generation: 1}
	other := &metav1.ObjectMeta{Namespace: t.Name() + "-other", Name: "sample", UID: "other", Generation: 1}
	for _, item := range []*metav1.ObjectMeta{object, other} {
		t.Cleanup(func() {
			ForgetScaledObjectMetrics(item.Namespace, item.Name)
			collector.DeleteScalerMetrics(item.Namespace, item.Name, true)
		})
		ResetScaledObjectMetrics(item)
	}
	recordIdentityMetrics(ForScaledObject(other), "unrelated")
	oldMetrics := ForScaledObject(object)

	var workers sync.WaitGroup
	started := make(chan struct{})
	for range 20 {
		workers.Go(func() {
			<-started
			for range 20 {
				recordIdentityMetrics(oldMetrics, "old")
			}
		})
	}
	close(started)
	object.Generation++
	ResetScaledObjectMetrics(object)
	workers.Wait()
	recordIdentityMetrics(ForScaledObject(object), "current")
	assertIdentityMetrics(t, object, "current")
	assertIdentityMetrics(t, other, "unrelated")
}
