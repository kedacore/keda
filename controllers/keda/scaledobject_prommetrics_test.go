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

package keda

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/metricscollector"
	"github.com/kedacore/keda/v2/pkg/scalers/authentication"
	"github.com/kedacore/keda/v2/pkg/scaling"
)

var scaledObjectPromMetricsSetup sync.Once
var promMetricsTestVectors []interface{ Reset() }

type promMetricsTestRegistry struct{ ctrlmetrics.RegistererGatherer }

func (r promMetricsTestRegistry) MustRegister(collectors ...prometheus.Collector) {
	r.RegistererGatherer.MustRegister(collectors...)
	for _, collector := range collectors {
		if vector, ok := collector.(interface{ Reset() }); ok {
			promMetricsTestVectors = append(promMetricsTestVectors, vector)
		}
	}
}

func setupPromMetrics(t testing.TB) {
	t.Helper()
	scaledObjectPromMetricsSetup.Do(func() {
		original := ctrlmetrics.Registry
		ctrlmetrics.Registry = promMetricsTestRegistry{original}
		defer func() { ctrlmetrics.Registry = original }()
		metricscollector.NewMetricsCollectors(metricscollector.Options{EnablePrometheusMetrics: true})
	})
}

func resetPromMetricsForBenchmark() {
	for _, vector := range promMetricsTestVectors {
		vector.Reset()
	}
	scaledObjectPromMetricsLock.Lock()
	for _, data := range scaledObjectPromMetricsMap {
		metricscollector.ForgetScaledObjectMetrics(data.namespace, data.name)
	}
	scaledObjectPromMetricsMap = make(map[string]scaledObjectMetricsData)
	scaledObjectPromMetricsLock.Unlock()
}

func gatheredMetricsWithLabels(t testing.TB, metricName string, labels map[string]string) []*dto.Metric {
	t.Helper()
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var matchingMetrics []*dto.Metric
	for _, family := range families {
		if family.GetName() != metricName {
			continue
		}
		for _, metric := range family.Metric {
			got := make(map[string]string, len(metric.Label))
			for _, label := range metric.Label {
				got[label.GetName()] = label.GetValue()
			}
			labelMatch := true
			for name, value := range labels {
				if got[name] != value {
					labelMatch = false
					break
				}
			}
			if labelMatch {
				matchingMetrics = append(matchingMetrics, metric)
			}
		}
	}
	return matchingMetrics
}

func metricHasLabels(t testing.TB, metricName string, labels map[string]string) bool {
	t.Helper()
	return len(gatheredMetricsWithLabels(t, metricName, labels)) > 0
}

func metricValueWithLabels(t testing.TB, metricName string, labels map[string]string) (float64, bool) {
	t.Helper()
	for _, metric := range gatheredMetricsWithLabels(t, metricName, labels) {
		if gauge := metric.GetGauge(); gauge != nil {
			return gauge.GetValue(), true
		}
		if counter := metric.GetCounter(); counter != nil {
			return counter.GetValue(), true
		}
	}
	return 0, false
}

func assertScalerSeriesPresence(t *testing.T, labels map[string]string, wantPresent bool, context string) {
	t.Helper()
	for _, metricName := range []string{
		"keda_scaler_metrics_value",
		"keda_scaler_active",
		"keda_scaler_metrics_latency_seconds",
		"keda_scaler_detail_errors_total",
	} {
		if got := metricHasLabels(t, metricName, labels); got != wantPresent {
			t.Errorf("metric %s presence = %t, want %t (%s)", metricName, got, wantPresent, context)
		}
	}
}

func recordPromScalerSeries(namespace, name, scaler, metric string, isScaledObject bool) {
	metricscollector.RecordScalerMetric(namespace, name, scaler, 0, metric, isScaledObject, 7)
	metricscollector.RecordScalerActive(namespace, name, scaler, 0, metric, isScaledObject, true)
	metricscollector.RecordScalerLatency(namespace, name, scaler, 0, metric, isScaledObject, 2*time.Second)
	metricscollector.RecordScalerError(namespace, name, scaler, 0, metric, isScaledObject, errors.New("backend unavailable"))
}

func TestUpdatePromMetricsPreservesSeriesForUnchangedGeneration(t *testing.T) {
	setupPromMetrics(t)

	const namespace = "metrics-unchanged-generation"
	const name = "sample"
	const key = namespace + "/" + name
	r := &ScaledObjectReconciler{}
	so := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("sample-uid"), Generation: 1},
		Spec:       kedav1alpha1.ScaledObjectSpec{Triggers: []kedav1alpha1.ScaleTriggers{{Type: "prometheus"}}},
	}
	t.Cleanup(func() {
		r.updatePromMetricsOnDelete(key)
		metricscollector.DeleteScalerMetrics(namespace, name, true)
	})

	r.updatePromMetrics(so, key)
	recordPromScalerSeries(namespace, name, "prometheus", "queue", true)

	updated := so.DeepCopy()
	updated.ResourceVersion = "2"
	r.updatePromMetrics(updated, key)

	labels := prometheus.Labels{
		"namespace": namespace, "scaledObject": name, "scaler": "prometheus",
		"triggerIndex": "0", "metric": "queue", "type": "scaledobject",
	}
	assertScalerSeriesPresence(t, labels, true, "unchanged generation")
}

func TestScalerMetricsAcrossFailedHPAReconcile(t *testing.T) {
	setupPromMetrics(t)
	for _, failure := range []string{"lookup", "scaler-build", "create"} {
		t.Run(failure, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"7"]}]}}`))
			}))
			t.Cleanup(server.Close)
			so := &kedav1alpha1.ScaledObject{
				ObjectMeta: metav1.ObjectMeta{Namespace: "metrics-failed-hpa-" + failure, Name: "sample", UID: "original", Generation: 7},
				Spec: kedav1alpha1.ScaledObjectSpec{
					ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "target"},
					Triggers: []kedav1alpha1.ScaleTriggers{{Type: "prometheus", Metadata: map[string]string{
						"serverAddress": server.URL, "query": "queue_length", "threshold": "1",
					}}},
				},
				Status: kedav1alpha1.ScaledObjectStatus{ScaleTargetGVKR: &kedav1alpha1.GroupVersionKindResource{
					Group: "apps", Version: "v1", Kind: "Deployment", Resource: "deployments",
				}},
			}
			scheme := runtime.NewScheme()
			require.NoError(t, kedav1alpha1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			require.NoError(t, autoscalingv2.AddToScheme(scheme))
			deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: so.Namespace, Name: "target"},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "consumer", Image: "consumer"}},
				}}}}
			failed := errors.New("HPA API unavailable")
			fail := true
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(so).WithObjects(so, deployment).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*autoscalingv2.HorizontalPodAutoscaler); ok && fail && failure == "lookup" {
						return failed
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*autoscalingv2.HorizontalPodAutoscaler); ok && fail && failure == "create" {
						return failed
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build()
			handler := scaling.NewScaleHandler(kubeClient, nil, scheme, 10*time.Second, time.Second, events.NewFakeRecorder(10), &authentication.AuthClientSet{})
			r := &ScaledObjectReconciler{Client: kubeClient, Scheme: scheme, ScaleHandler: handler}
			key := so.Namespace + "/" + so.Name
			t.Cleanup(func() {
				_ = handler.DeleteScalableObject(t.Context(), so)
				r.updatePromMetricsOnDelete(key)
				metricscollector.DeleteScalerMetrics(so.Namespace, so.Name, true)
			})
			r.updatePromMetrics(so, key)
			oldCache, err := handler.GetScalersCache(t.Context(), so)
			require.NoError(t, err)
			recordPromScalerSeries(so.Namespace, so.Name, "prometheus", "queue", true)
			updated := so.DeepCopy()
			updated.Generation = 8
			if failure == "scaler-build" {
				updated.Spec.Triggers[0].Metadata["threshold"] = "invalid"
			}
			require.NoError(t, kubeClient.Update(t.Context(), updated))
			r.updatePromMetrics(updated, key)
			_, err = r.ensureHPAForScaledObjectExists(t.Context(), logr.Discard(), updated, so.Status.ScaleTargetGVKR)
			require.Error(t, err)
			if failure != "scaler-build" {
				require.ErrorIs(t, err, failed)
			}
			labels := prometheus.Labels{"namespace": so.Namespace, "scaledObject": so.Name, "metric": "queue", "type": "scaledobject"}
			assertScalerSeriesPresence(t, labels, failure != "create", "failed HPA reconciliation")
			oldCache.MetricsRecorder.RecordMetric("prometheus", 0, "queue", 9)
			if failure != "create" {
				value, present := metricValueWithLabels(t, "keda_scaler_metrics_value", labels)
				require.True(t, present)
				require.Equal(t, float64(9), value)
			} else {
				_, err = handler.GetScaledObjectMetrics(t.Context(), so.Name, so.Namespace, "s0-prometheus")
				require.NoError(t, err)
			}
			fail = false
			updated.Spec.Triggers[0].Metadata["threshold"] = "1"
			require.NoError(t, kubeClient.Update(t.Context(), updated))
			_, err = r.ensureHPAForScaledObjectExists(t.Context(), logr.Discard(), updated, so.Status.ScaleTargetGVKR)
			require.NoError(t, err)
			if failure != "create" {
				_, err = handler.GetScaledObjectMetrics(t.Context(), so.Name, so.Namespace, "s0-prometheus")
				require.NoError(t, err)
			}
			currentLabels := prometheus.Labels{"namespace": so.Namespace, "scaledObject": so.Name, "metric": "s0-prometheus", "type": "scaledobject"}
			value, present := metricValueWithLabels(t, "keda_scaler_metrics_value", currentLabels)
			require.True(t, present)
			require.Equal(t, float64(7), value)
			oldCache.MetricsRecorder.RecordMetric("prometheus", 0, "queue", 99)
			assertScalerSeriesPresence(t, labels, false, "old observations after cache replacement")
		})
	}
}

func TestUpdatePromMetricsContinuesCleaningExternalScalerSeries(t *testing.T) {
	setupPromMetrics(t)

	for _, scalerType := range []string{"external", "external-push"} {
		t.Run(scalerType, func(t *testing.T) {
			namespace := "metrics-unchanged-" + scalerType
			name := "sample"
			key := namespace + "/" + name
			r := &ScaledObjectReconciler{}
			so := &kedav1alpha1.ScaledObject{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("sample-" + scalerType), Generation: 1},
				Spec:       kedav1alpha1.ScaledObjectSpec{Triggers: []kedav1alpha1.ScaleTriggers{{Type: scalerType}}},
			}
			t.Cleanup(func() {
				r.updatePromMetricsOnDelete(key)
				metricscollector.DeleteScalerMetrics(namespace, name, true)
			})

			r.updatePromMetrics(so, key)
			recordPromScalerSeries(namespace, name, scalerType, "s0-queue", true)

			r.updatePromMetrics(so, key)

			labels := prometheus.Labels{
				"namespace": namespace, "scaledObject": name, "scaler": scalerType,
				"triggerIndex": "0", "metric": "s0-queue", "type": "scaledobject",
			}
			assertScalerSeriesPresence(t, labels, false, "external scaler reconcile")
		})
	}
}

func TestUpdatePromMetricsCountsAcrossCacheAndUIDChanges(t *testing.T) {
	setupPromMetrics(t)

	const namespace = "metrics-generation-and-uid"
	const name = "sample"
	const key = namespace + "/" + name
	r := &ScaledObjectReconciler{}
	so := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("original-uid"), Generation: 1},
		Spec: kedav1alpha1.ScaledObjectSpec{Triggers: []kedav1alpha1.ScaleTriggers{
			{Type: "redis"}, {Type: "redis"},
		}},
	}
	t.Cleanup(func() {
		r.updatePromMetricsOnDelete(key)
		metricscollector.DeleteScalerMetrics(namespace, name, true)
	})

	redisBefore, _ := metricValueWithLabels(t, "keda_trigger_registered_total", map[string]string{"type": "redis"})
	kafkaBefore, _ := metricValueWithLabels(t, "keda_trigger_registered_total", map[string]string{"type": "kafka"})
	r.updatePromMetrics(so, key)
	recordPromScalerSeries(namespace, name, "redis", "s0-queue", true)
	if got, ok := metricValueWithLabels(t, "keda_trigger_registered_total", map[string]string{"type": "redis"}); !ok || got != redisBefore+2 {
		t.Fatalf("redis trigger total after registration = %v, want %v", got, redisBefore+2)
	}

	updated := so.DeepCopy()
	updated.Generation = 2
	updated.Spec.Triggers = []kedav1alpha1.ScaleTriggers{{Type: "kafka"}}
	r.updatePromMetrics(updated, key)
	require.True(t, metricscollector.ForScaledObject(updated).Activate(func() {}))
	assertScalerSeriesPresence(t, prometheus.Labels{
		"namespace": namespace, "scaledObject": name, "scaler": "redis", "triggerIndex": "0", "metric": "s0-queue", "type": "scaledobject",
	}, false, "generation changed")
	if got, ok := metricValueWithLabels(t, "keda_trigger_registered_total", map[string]string{"type": "redis"}); !ok || got != redisBefore {
		t.Fatalf("redis trigger total after spec update = %v, want %v", got, redisBefore)
	}
	if got, ok := metricValueWithLabels(t, "keda_trigger_registered_total", map[string]string{"type": "kafka"}); !ok || got != kafkaBefore+1 {
		t.Fatalf("kafka trigger total after spec update = %v, want %v", got, kafkaBefore+1)
	}

	recordPromScalerSeries(namespace, name, "kafka", "s0-queue", true)
	replacement := updated.DeepCopy()
	replacement.UID = types.UID("replacement-uid")
	r.updatePromMetrics(replacement, key)
	assertScalerSeriesPresence(t, prometheus.Labels{
		"namespace": namespace, "scaledObject": name, "scaler": "kafka", "triggerIndex": "0", "metric": "s0-queue", "type": "scaledobject",
	}, false, "UID changed")
	if got, ok := metricValueWithLabels(t, "keda_resource_registered_total", map[string]string{"namespace": namespace, "type": "scaled_object"}); !ok || got != 1 {
		t.Fatalf("resource total after UID replacement = %v, want 1", got)
	}
	if got, ok := metricValueWithLabels(t, "keda_trigger_registered_total", map[string]string{"type": "kafka"}); !ok || got != kafkaBefore+1 {
		t.Fatalf("kafka trigger total after UID replacement = %v, want %v", got, kafkaBefore+1)
	}
}

func TestUpdatePromMetricsRecreationCleanupIsScopedToScaledObject(t *testing.T) {
	setupPromMetrics(t)

	const namespace = "metrics-recreation"
	const otherNamespace = "metrics-recreation-other"
	const name = "same-name"
	const key = namespace + "/" + name
	r := &ScaledObjectReconciler{}
	so := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("original-uid"), Generation: 1},
		Spec:       kedav1alpha1.ScaledObjectSpec{Triggers: []kedav1alpha1.ScaleTriggers{{Type: "prometheus"}}},
	}
	labelsFor := func(ns, resourceType string) prometheus.Labels {
		return prometheus.Labels{
			"namespace": ns, "scaledObject": name, "scaler": "prometheus",
			"triggerIndex": "0", "metric": "queue", "type": resourceType,
		}
	}
	t.Cleanup(func() {
		r.updatePromMetricsOnDelete(key)
		metricscollector.DeleteScalerMetrics(namespace, name, true)
		metricscollector.DeleteScalerMetrics(namespace, name, false)
		metricscollector.DeleteScalerMetrics(otherNamespace, name, true)
	})

	r.updatePromMetrics(so, key)
	recordPromScalerSeries(namespace, name, "prometheus", "queue", true)
	recordPromScalerSeries(namespace, name, "prometheus", "queue", false)
	recordPromScalerSeries(otherNamespace, name, "prometheus", "queue", true)

	r.updatePromMetricsOnDelete(key)
	assertScalerSeriesPresence(t, labelsFor(namespace, "scaledobject"), true, "delete bookkeeping")

	replacement := so.DeepCopy()
	replacement.UID = types.UID("replacement-uid")
	r.updatePromMetrics(replacement, key)
	assertScalerSeriesPresence(t, labelsFor(namespace, "scaledobject"), false, "first reconcile after recreation")
	assertScalerSeriesPresence(t, labelsFor(namespace, "scaledjob"), true, "same-name ScaledJob")
	assertScalerSeriesPresence(t, labelsFor(otherNamespace, "scaledobject"), true, "same-name object in another namespace")
}

func TestUpdatePromMetricsSweepsWhilePaused(t *testing.T) {
	setupPromMetrics(t)

	tests := []struct {
		name        string
		namespace   string
		annotations map[string]string
		wantSweep   bool
	}{
		{name: "paused", namespace: "metrics-paused", annotations: map[string]string{kedav1alpha1.PausedAnnotation: "true"}, wantSweep: true},
		{name: "paused replicas", namespace: "metrics-paused-replicas", annotations: map[string]string{kedav1alpha1.PausedReplicasAnnotation: "0"}, wantSweep: true},
		{name: "scale in paused", namespace: "metrics-scale-in-paused", annotations: map[string]string{kedav1alpha1.PausedScaleInAnnotation: "true"}},
		{name: "scale out paused", namespace: "metrics-scale-out-paused", annotations: map[string]string{kedav1alpha1.PausedScaleOutAnnotation: "true"}},
		{name: "pause disabled", namespace: "metrics-pause-disabled", annotations: map[string]string{kedav1alpha1.PausedAnnotation: "false"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const name = "sample"
			key := test.namespace + "/" + name
			r := &ScaledObjectReconciler{}
			so := &kedav1alpha1.ScaledObject{
				ObjectMeta: metav1.ObjectMeta{Namespace: test.namespace, Name: name, UID: types.UID("paused-uid"), Generation: 1},
				Spec:       kedav1alpha1.ScaledObjectSpec{Triggers: []kedav1alpha1.ScaleTriggers{{Type: "prometheus"}}},
			}
			labels := prometheus.Labels{
				"namespace": test.namespace, "scaledObject": name, "scaler": "prometheus",
				"triggerIndex": "0", "metric": "queue", "type": "scaledobject",
			}
			t.Cleanup(func() {
				r.updatePromMetricsOnDelete(key)
				metricscollector.DeleteScalerMetrics(test.namespace, name, true)
			})

			r.updatePromMetrics(so, key)
			recordPromScalerSeries(test.namespace, name, "prometheus", "queue", true)
			metrics := metricscollector.ForScaledObject(so)
			require.True(t, metrics.Activate(func() {}))
			pending := metricscollector.ForScaledObject(so)

			paused := so.DeepCopy()
			paused.Annotations = test.annotations
			r.updatePromMetrics(paused, key)
			assertScalerSeriesPresence(t, labels, !test.wantSweep, "pause annotation without spec change")

			metrics.RecordMetric("prometheus", 0, "queue", 7)
			metrics.RecordLatency("prometheus", 0, "queue", time.Second)
			metrics.RecordActive("prometheus", 0, "queue", true)
			metrics.RecordError("prometheus", 0, "queue", errors.New("late scaler response"))
			assertScalerSeriesPresence(t, labels, !test.wantSweep, "query completes after pause annotation")

			r.updatePromMetrics(paused, key)
			assertScalerSeriesPresence(t, labels, !test.wantSweep, "reconcile with pause annotation")

			r.updatePromMetrics(so, key)
			metrics.RecordMetric("prometheus", 0, "queue", 7)
			metrics.RecordLatency("prometheus", 0, "queue", time.Second)
			metrics.RecordActive("prometheus", 0, "queue", true)
			metrics.RecordError("prometheus", 0, "queue", errors.New("scaler response after resume"))
			assertScalerSeriesPresence(t, labels, !test.wantSweep, "pre-pause query completes after resume")
			if test.wantSweep {
				require.False(t, pending.Activate(func() {}), "pre-pause builds must stay invalid after resume")
				metrics = metricscollector.ForScaledObject(so)
				require.True(t, metrics.Activate(func() {}))
				metrics.RecordMetric("prometheus", 0, "queue", 7)
				metrics.RecordLatency("prometheus", 0, "queue", time.Second)
				metrics.RecordActive("prometheus", 0, "queue", true)
				metrics.RecordError("prometheus", 0, "queue", errors.New("resumed scaler response"))
				assertScalerSeriesPresence(t, labels, true, "resumed cache records")
			}
		})
	}
}

func TestUpdatePromMetricsRejectsObservationsForInitiallyPausedObject(t *testing.T) {
	setupPromMetrics(t)
	const namespace = "metrics-initially-paused"
	const name = "sample"
	const key = namespace + "/" + name
	r := &ScaledObjectReconciler{}
	so := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name, UID: "paused-uid", Generation: 1,
			Annotations: map[string]string{kedav1alpha1.PausedAnnotation: "true"},
		},
		Spec: kedav1alpha1.ScaledObjectSpec{Triggers: []kedav1alpha1.ScaleTriggers{{Type: "prometheus"}}},
	}
	t.Cleanup(func() {
		r.updatePromMetricsOnDelete(key)
		metricscollector.DeleteScalerMetrics(namespace, name, true)
	})
	metrics := metricscollector.ForScaledObject(so)
	recordPromScalerSeries(namespace, name, "prometheus", "queue", true)
	r.updatePromMetrics(so, key)
	metrics.RecordMetric("prometheus", 0, "queue", 7)
	metrics.RecordLatency("prometheus", 0, "queue", time.Second)
	metrics.RecordActive("prometheus", 0, "queue", true)
	metrics.RecordError("prometheus", 0, "queue", errors.New("late scaler response"))
	assertScalerSeriesPresence(t, prometheus.Labels{
		"namespace": namespace, "scaledObject": name, "scaler": "prometheus",
		"triggerIndex": "0", "metric": "queue", "type": "scaledobject",
	}, false, "query completes after first paused reconcile")
}

func TestUpdatePromMetricsConcurrentKeys(t *testing.T) {
	setupPromMetrics(t)

	const namespace = "metrics-concurrent-keys"
	const workers = 50
	r := &ScaledObjectReconciler{}
	objects := make([]*kedav1alpha1.ScaledObject, workers)
	var wg sync.WaitGroup
	for i := range workers {
		objects[i] = &kedav1alpha1.ScaledObject{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: fmt.Sprintf("app-%d", i), UID: types.UID(fmt.Sprintf("uid-%d", i)), Generation: 1},
			Spec:       kedav1alpha1.ScaledObjectSpec{Triggers: []kedav1alpha1.ScaleTriggers{{Type: "prometheus"}}},
		}
	}
	t.Cleanup(func() {
		for _, so := range objects {
			key := so.Namespace + "/" + so.Name
			r.updatePromMetricsOnDelete(key)
			metricscollector.DeleteScalerMetrics(so.Namespace, so.Name, true)
		}
	})

	for _, so := range objects {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := so.Namespace + "/" + so.Name
			r.updatePromMetrics(so, key)
			recordPromScalerSeries(so.Namespace, so.Name, "prometheus", "queue", true)
			for range 5 {
				r.updatePromMetrics(so, key)
			}
		}()
	}
	wg.Wait()

	if got := len(gatheredMetricsWithLabels(t, "keda_scaler_metrics_value", map[string]string{"namespace": namespace})); got != workers {
		t.Fatalf("concurrent scaler metric series = %d, want %d", got, workers)
	}
	if got, ok := metricValueWithLabels(t, "keda_resource_registered_total", map[string]string{"namespace": namespace, "type": "scaled_object"}); !ok || got != workers {
		t.Fatalf("concurrent resource total = %v, want %d", got, workers)
	}
}

func TestUpdatePromMetricsRejectsLateObservations(t *testing.T) {
	setupPromMetrics(t)

	for _, test := range []struct {
		replacement bool
		fallback    bool
	}{
		{}, {replacement: true}, {fallback: true}, {replacement: true, fallback: true},
	} {
		t.Run(fmt.Sprintf("replacement=%t/fallback=%t", test.replacement, test.fallback), func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(started)
				<-release
				_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"7"]}]}}`))
			}))
			t.Cleanup(server.Close)
			t.Cleanup(unblock)

			namespace := fmt.Sprintf("metrics-late-observation-%t-%t", test.replacement, test.fallback)
			so := &kedav1alpha1.ScaledObject{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "sample", UID: "original", Generation: 1},
				Spec: kedav1alpha1.ScaledObjectSpec{
					ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "target"},
					Triggers: []kedav1alpha1.ScaleTriggers{{Type: "prometheus", Metadata: map[string]string{
						"serverAddress": server.URL, "query": "queue_length", "threshold": "1",
					}}},
				},
				Status: kedav1alpha1.ScaledObjectStatus{ScaleTargetGVKR: &kedav1alpha1.GroupVersionKindResource{
					Group: "apps", Version: "v1", Kind: "Deployment", Resource: "deployments",
				}},
			}
			if test.fallback {
				so.Spec.Fallback = &kedav1alpha1.Fallback{FailureThreshold: 1, Replicas: 1}
			}
			scheme := runtime.NewScheme()
			if err := kedav1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := appsv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "target"},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "consumer", Image: "consumer"}},
				}}},
			}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(so).WithObjects(so, deployment).Build()
			handler := scaling.NewScaleHandler(kubeClient, nil, scheme, 10*time.Second, time.Second, events.NewFakeRecorder(10), &authentication.AuthClientSet{})
			r := &ScaledObjectReconciler{}
			key := namespace + "/sample"
			r.updatePromMetrics(so, key)
			t.Cleanup(func() {
				unblock()
				_ = handler.DeleteScalableObject(t.Context(), so)
				r.updatePromMetricsOnDelete(key)
				metricscollector.DeleteScalerMetrics(namespace, so.Name, true)
			})

			finished := make(chan error, 1)
			go func() {
				_, err := handler.GetScaledObjectMetrics(t.Context(), so.Name, namespace, "s0-prometheus")
				finished <- err
			}()
			select {
			case <-started:
			case err := <-finished:
				t.Fatalf("query returned before reaching the scaler: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for the scaler query")
			}

			updated := so.DeepCopy()
			updated.Spec.Triggers = []kedav1alpha1.ScaleTriggers{{Type: "cron", Metadata: map[string]string{
				"timezone": "UTC", "start": "0 0 * * *", "end": "1 0 * * *", "desiredReplicas": "2",
			}}}
			if test.replacement {
				updated.UID = "replacement"
			} else {
				updated.Generation++
			}
			if err := kubeClient.Update(t.Context(), updated); err != nil {
				t.Fatal(err)
			}
			r.updatePromMetrics(updated, key)
			_, err := handler.GetScalersCache(t.Context(), updated)
			require.NoError(t, err)
			unblock()
			select {
			case err := <-finished:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for the old query to finish")
			}
			r.updatePromMetrics(updated, key)
			assertScalerSeriesPresence(t, prometheus.Labels{
				"namespace": namespace, "scaledObject": so.Name, "metric": "s0-prometheus", "type": "scaledobject",
			}, false, "old query completed after cleanup")
		})
	}
}
