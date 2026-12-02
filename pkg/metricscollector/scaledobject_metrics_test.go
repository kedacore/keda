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

func activateIdentityMetrics(t *testing.T, object metav1.Object) ScaledObjectMetrics {
	t.Helper()
	ReconcileScaledObjectMetrics(object, false, false)
	metrics := ForScaledObject(object)
	require.True(t, metrics.Activate(func() {}))
	return metrics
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
			oldMetrics := activateIdentityMetrics(t, object)
			recordIdentityMetrics(oldMetrics, "old")
			assertIdentityMetrics(t, object, "old")

			if replacement {
				object.UID = "replacement"
			} else {
				object.Generation++
			}
			current := activateIdentityMetrics(t, object)
			recordIdentityMetrics(oldMetrics, "late")
			recordIdentityMetrics(current, "current")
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
	metrics := activateIdentityMetrics(t, object)
	recordIdentityMetrics(metrics, "existing")
	ForgetScaledObjectMetrics(object.Namespace, object.Name)
	ForgetScaledObjectMetrics(object.Namespace, object.Name)
	recordIdentityMetrics(metrics, "late")
	assertIdentityMetrics(t, object, "existing")

	object.UID = "replacement"
	current := activateIdentityMetrics(t, object)
	recordIdentityMetrics(metrics, "late-after-recreation")
	recordIdentityMetrics(current, "current")
	assertIdentityMetrics(t, object, "current")
}

func TestScaledObjectMetricsConcurrentResetAndRecording(t *testing.T) {
	collector := withPromCollector(t)
	object := &metav1.ObjectMeta{Namespace: t.Name(), Name: "sample", UID: "original", Generation: 1}
	other := &metav1.ObjectMeta{Namespace: t.Name() + "-other", Name: "sample", UID: "other", Generation: 1}
	var oldMetrics, otherMetrics ScaledObjectMetrics
	for _, item := range []*metav1.ObjectMeta{object, other} {
		t.Cleanup(func() {
			ForgetScaledObjectMetrics(item.Namespace, item.Name)
			collector.DeleteScalerMetrics(item.Namespace, item.Name, true)
		})
		metrics := activateIdentityMetrics(t, item)
		if item == object {
			oldMetrics = metrics
		} else {
			otherMetrics = metrics
		}
	}
	recordIdentityMetrics(otherMetrics, "unrelated")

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
	current := activateIdentityMetrics(t, object)
	workers.Wait()
	recordIdentityMetrics(current, "current")
	assertIdentityMetrics(t, object, "current")
	assertIdentityMetrics(t, other, "unrelated")
}

func TestScaledObjectMetricsActivationWaitsForRecording(t *testing.T) {
	collector := withPromCollector(t)
	object := &metav1.ObjectMeta{Namespace: t.Name(), Name: "sample", UID: "original", Generation: 1}
	t.Cleanup(func() {
		ForgetScaledObjectMetrics(object.Namespace, object.Name)
		collector.DeleteScalerMetrics(object.Namespace, object.Name, true)
	})
	oldMetrics := activateIdentityMetrics(t, object)
	recording := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	recorded := make(chan struct{})
	go func() {
		defer close(recorded)
		oldMetrics.record(func() {
			close(recording)
			<-release
			RecordScalerMetric(object.Namespace, object.Name, "prometheus", 0, "old", true, 7)
		})
	}()
	select {
	case <-recording:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the observation")
	}
	updated := object.DeepCopy()
	updated.Generation++
	replacement := ForScaledObject(updated)
	published := make(chan struct{})
	activated := make(chan bool, 1)
	go func() {
		activated <- replacement.Activate(func() { close(published) })
	}()
	// A pending writer prevents new readers from acquiring the lock, even while
	// the existing observation holds its read lock.
	require.Eventually(t, func() bool {
		if oldMetrics.identity.mutex.TryRLock() {
			oldMetrics.identity.mutex.RUnlock()
			return false
		}
		return true
	}, 5*time.Second, time.Millisecond, "activation must reach the recording lock")
	select {
	case <-published:
		t.Error("cache published before the previous observation completed")
	default:
	}
	unblock()
	<-recorded
	select {
	case ok := <-activated:
		require.True(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cache publication")
	}
	recordIdentityMetrics(replacement, "current")
	assertIdentityMetrics(t, updated, "current")
}

func TestScaledObjectMetricsSameGenerationCacheHandoff(t *testing.T) {
	collector := withPromCollector(t)
	object := &metav1.ObjectMeta{Namespace: t.Name(), Name: "sample", UID: "original", Generation: 1}
	t.Cleanup(func() {
		ForgetScaledObjectMetrics(object.Namespace, object.Name)
		collector.DeleteScalerMetrics(object.Namespace, object.Name, true)
	})
	ReconcileScaledObjectMetrics(object, false, false)
	oldMetrics := ForScaledObject(object)
	require.True(t, oldMetrics.Activate(func() {}))
	replacement := ForScaledObject(object)
	require.True(t, oldMetrics.IsActive(), "building a cache must preserve the installed owner")
	require.False(t, replacement.IsActive(), "unpublished caches must not record")
	require.True(t, replacement.Activate(func() {}))
	require.False(t, oldMetrics.IsActive(), "publication must revoke the previous cache")
	recordIdentityMetrics(replacement, "current")
	recordIdentityMetrics(oldMetrics, "late")
	assertIdentityMetrics(t, object, "current")
}

func TestScaledObjectMetricsRejectsSupersededCachePublication(t *testing.T) {
	collector := withPromCollector(t)
	for _, change := range []string{"newer observed generation", "newer active generation", "UID", "pause", "unregister", "unregister before capture"} {
		t.Run(change, func(t *testing.T) {
			object := &metav1.ObjectMeta{Namespace: t.Name(), Name: "sample", UID: "original", Generation: 7}
			t.Cleanup(func() {
				ForgetScaledObjectMetrics(object.Namespace, object.Name)
				collector.DeleteScalerMetrics(object.Namespace, object.Name, true)
			})
			current := activateIdentityMetrics(t, object)
			candidateObject := object.DeepCopy()
			candidateObject.Generation = 8
			candidate := ForScaledObject(candidateObject)
			updated := object.DeepCopy()
			switch change {
			case "newer observed generation":
				updated.Generation = 9
				ReconcileScaledObjectMetrics(updated, false, false)
			case "newer active generation":
				updated.Generation = 9
				current = activateIdentityMetrics(t, updated)
			case "UID", "unregister", "unregister before capture":
				if change != "UID" {
					ForgetScaledObjectMetrics(object.Namespace, object.Name)
				}
				if change == "unregister before capture" {
					candidate = ForScaledObject(candidateObject)
					published := false
					require.False(t, candidate.Activate(func() { published = true }))
					assert.False(t, published)
				}
				updated.UID = "replacement"
				current = activateIdentityMetrics(t, updated)
			case "pause":
				ReconcileScaledObjectMetrics(object, true, false)
			}
			recordIdentityMetrics(current, "current")
			published := false
			require.False(t, candidate.Activate(func() { published = true }))
			assert.False(t, published)
			if change != "pause" {
				assertIdentityMetrics(t, object, "current")
			}
		})
	}
}
