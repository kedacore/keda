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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func TestHTTPStatusCodeLabel(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		isError    bool
		want       string
	}{
		{"transport error", 0, true, "error"},
		{"isError flag takes precedence over non-zero code", 500, true, "error"},
		{"200 OK", 200, false, "200"},
		{"201 Created", 201, false, "201"},
		{"301 Moved", 301, false, "301"},
		{"400 Bad Request", 400, false, "400"},
		{"404 Not Found", 404, false, "404"},
		{"500 Internal Server Error", 500, false, "500"},
		{"503 Service Unavailable", 503, false, "503"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := httpStatusCodeLabel(tt.statusCode, tt.isError)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPromMetrics_RecordHTTPClientRequest(t *testing.T) {
	httpClientRequestDuration := newHTTPClientRequestDuration(true)
	p := &PromMetrics{
		enableHighCardinalityLabels: true,
		httpClientRequestDuration:   httpClientRequestDuration,
	}

	// Verify no panic and label combinations are created without error.
	p.RecordHTTPClientRequest(0.05, 200, false, "prometheus", "my-trigger", "my-metric", "default", "my-so")
	p.RecordHTTPClientRequest(0.1, 404, false, "redis", "redis-trigger", "redis-metric", "default", "my-so")
	p.RecordHTTPClientRequest(0.2, 500, false, "prometheus", "my-trigger", "my-metric", "default", "my-so")
	p.RecordHTTPClientRequest(0.3, 0, true, "", "", "", "", "")

	m := &dto.Metric{}

	counter, err := httpClientRequestsTotal.GetMetricWithLabelValues("default", "my-so", "prometheus", "my-trigger", "my-metric", "200")
	require.NoError(t, err)
	require.NoError(t, counter.Write(m))
	assert.EqualValues(t, 1, m.Counter.GetValue())

	counter, err = httpClientRequestsTotal.GetMetricWithLabelValues("default", "my-so", "redis", "redis-trigger", "redis-metric", "404")
	require.NoError(t, err)
	require.NoError(t, counter.Write(m))
	assert.EqualValues(t, 1, m.Counter.GetValue())

	counter, err = httpClientRequestsTotal.GetMetricWithLabelValues("default", "my-so", "prometheus", "my-trigger", "my-metric", "500")
	require.NoError(t, err)
	require.NoError(t, counter.Write(m))
	assert.EqualValues(t, 1, m.Counter.GetValue())

	counter, err = httpClientRequestsTotal.GetMetricWithLabelValues("", "", "", "", "", "error")
	require.NoError(t, err)
	require.NoError(t, counter.Write(m))
	assert.EqualValues(t, 1, m.Counter.GetValue())

	hist, err := httpClientRequestDuration.GetMetricWithLabelValues("default", "my-so", "prometheus", "my-trigger", "my-metric", "200")
	require.NoError(t, err)
	require.NoError(t, hist.(prometheus.Metric).Write(m))
	assert.EqualValues(t, 1, m.Histogram.GetSampleCount())
	assert.InDelta(t, 0.05, m.Histogram.GetSampleSum(), 0.001)
}

func TestNewPromMetrics_DisablesHighCardinalityLabels(t *testing.T) {
	previousRegistry := ctrlmetrics.Registry
	ctrlmetrics.Registry = prometheus.NewRegistry()
	t.Cleanup(func() {
		ctrlmetrics.Registry = previousRegistry
	})

	p := NewPromMetrics(false)
	p.RecordHTTPClientRequest(0.05, 200, false, "prometheus", "my-trigger", "my-metric", "default", "my-so")

	families, err := ctrlmetrics.Registry.Gather()
	require.NoError(t, err)

	names := map[string]struct{}{}
	for _, family := range families {
		names[family.GetName()] = struct{}{}
	}

	_, ok := names["keda_scaler_http_requests_total"]
	assert.True(t, ok, "keda_scaler_http_requests_total should be registered when high-cardinality labels are disabled")

	_, ok = names["keda_scaler_http_request_duration_seconds"]
	assert.True(t, ok, "keda_scaler_http_request_duration_seconds should be registered when high-cardinality labels are disabled")

	hist, err := p.httpClientRequestDuration.GetMetricWithLabelValues("prometheus", "200")
	require.NoError(t, err)
	m := &dto.Metric{}
	require.NoError(t, hist.(prometheus.Metric).Write(m))
	assert.EqualValues(t, 1, m.Histogram.GetSampleCount())

	_, err = p.httpClientRequestDuration.GetMetricWithLabelValues("default", "my-so", "prometheus", "my-trigger", "my-metric", "200")
	assert.Error(t, err, "high-cardinality labels should not be accepted when disabled")
}

func TestPromMetrics_DeleteScalableObjectMetrics(t *testing.T) {
	tests := []struct {
		name           string
		namespace      string
		isScaledObject bool
	}{
		{name: "ScaledObject", namespace: "delete-scaledobject", isScaledObject: true},
		{name: "ScaledJob", namespace: "delete-scaledjob", isScaledObject: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &PromMetrics{
				enableHighCardinalityLabels: true,
				httpClientRequestDuration:   newHTTPClientRequestDuration(true),
			}
			otherNamespace := tt.namespace + "-other"
			recordScalableObjectSeries(p, tt.namespace, "deleted", tt.isScaledObject)
			recordScalableObjectSeries(p, tt.namespace, "kept", tt.isScaledObject)
			recordScalableObjectSeries(p, otherNamespace, "deleted", tt.isScaledObject)
			t.Cleanup(func() {
				p.DeleteScalableObjectMetrics(tt.namespace, "kept", tt.isScaledObject)
				p.DeleteScalableObjectMetrics(otherNamespace, "deleted", tt.isScaledObject)
			})

			p.DeleteScalableObjectMetrics(tt.namespace, "deleted", tt.isScaledObject)

			for metric, vec := range scalableObjectVecs(p, tt.isScaledObject) {
				deleted := prometheus.Labels{"namespace": tt.namespace, vec.nameLabel: "deleted"}
				kept := prometheus.Labels{"namespace": tt.namespace, vec.nameLabel: "kept"}
				otherNamespaceDeleted := prometheus.Labels{"namespace": otherNamespace, vec.nameLabel: "deleted"}

				assert.Zero(t, countSeries(t, vec.collector, deleted), "%s still has series of the deleted object", metric)
				assert.NotZero(t, countSeries(t, vec.collector, kept), "%s lost the series of another object", metric)
				assert.NotZero(t, countSeries(t, vec.collector, otherNamespaceDeleted), "%s lost the series of an object in another namespace", metric)
			}
		})
	}
}

func TestPromMetrics_DeleteScalableObjectMetricsKeepsOtherKind(t *testing.T) {
	p := &PromMetrics{
		enableHighCardinalityLabels: true,
		httpClientRequestDuration:   newHTTPClientRequestDuration(true),
	}
	namespace := "delete-other-kind"
	recordScalableObjectSeries(p, namespace, "shared", true)
	recordScalableObjectSeries(p, namespace, "shared", false)
	t.Cleanup(func() {
		p.DeleteScalableObjectMetrics(namespace, "shared", false)
	})

	p.DeleteScalableObjectMetrics(namespace, "shared", true)

	assert.Zero(t, countSeries(t, scalerMetricsValue, prometheus.Labels{"namespace": namespace, "scaledObject": "shared", "type": "scaledobject"}))
	assert.NotZero(t, countSeries(t, scalerMetricsValue, prometheus.Labels{"namespace": namespace, "scaledObject": "shared", "type": "scaledjob"}))
	assert.NotZero(t, countSeries(t, internalLoopLatency, prometheus.Labels{"namespace": namespace, "resource": "shared", "type": "scaledjob"}))
	assert.NotZero(t, countSeries(t, scaledJobErrors, prometheus.Labels{"namespace": namespace, "scaledJob": "shared"}))
	assert.NotZero(t, countSeries(t, emptyUpstreamResponse, prometheus.Labels{"namespace": namespace, "scaledResource": "shared", "resourceType": "ScaledJob"}))
}

// recordScalableObjectSeries records every series that the operator exports for a ScaledObject or ScaledJob
func recordScalableObjectSeries(p *PromMetrics, namespace string, name string, isScaledObject bool) {
	p.RecordScalerMetric(namespace, name, "prometheus", 0, "s0-prometheus", isScaledObject, 1)
	p.RecordScalerLatency(namespace, name, "prometheus", 0, "s0-prometheus", isScaledObject, time.Second)
	p.RecordScalerActive(namespace, name, "prometheus", 0, "s0-prometheus", isScaledObject, true)
	p.RecordScalerError(namespace, name, "prometheus", 0, "s0-prometheus", isScaledObject, nil)
	p.RecordScalableObjectLatency(namespace, name, isScaledObject, time.Second)
	p.RecordHTTPClientRequest(0.1, 200, false, "prometheus", "trigger", "s0-prometheus", namespace, name)
	if isScaledObject {
		p.RecordScaledObjectPaused(namespace, name, false)
		p.RecordScaledObjectError(namespace, name, errors.New("scaled object error"))
		p.RecordEmptyUpstreamResponse(namespace, name, "trigger", "s0-prometheus", "ScaledObject", false)
	} else {
		p.RecordScaledJobError(namespace, name, errors.New("scaled job error"))
		p.RecordEmptyUpstreamResponse(namespace, name, "trigger", "s0-prometheus", "ScaledJob", false)
	}
}

type scalableObjectVec struct {
	collector prometheus.Collector
	nameLabel string
}

// scalableObjectVecs returns the metrics that carry the name of a ScaledObject or ScaledJob, with the label that holds it
func scalableObjectVecs(p *PromMetrics, isScaledObject bool) map[string]scalableObjectVec {
	vecs := map[string]scalableObjectVec{
		"keda_scaler_metrics_value":                  {scalerMetricsValue, "scaledObject"},
		"keda_scaler_metrics_latency_seconds":        {scalerMetricsLatency, "scaledObject"},
		"keda_scaler_active":                         {scalerActive, "scaledObject"},
		"keda_scaler_detail_errors_total":            {scalerErrors, "scaledObject"},
		"keda_internal_scale_loop_latency_seconds":   {internalLoopLatency, "resource"},
		"keda_scaler_empty_upstream_responses_total": {emptyUpstreamResponse, "scaledResource"},
		"keda_scaler_http_requests_total":            {httpClientRequestsTotal, "scaled_resource"},
		"keda_scaler_http_request_duration_seconds":  {p.httpClientRequestDuration, "scaled_resource"},
	}
	if isScaledObject {
		vecs["keda_scaled_object_paused"] = scalableObjectVec{scaledObjectPaused, "scaledObject"}
		vecs["keda_scaled_object_errors_total"] = scalableObjectVec{scaledObjectErrors, "scaledObject"}
	} else {
		vecs["keda_scaled_job_errors_total"] = scalableObjectVec{scaledJobErrors, "scaledJob"}
	}
	return vecs
}

// countSeries returns how many series of c have all the given labels
func countSeries(t *testing.T, c prometheus.Collector, labels prometheus.Labels) int {
	t.Helper()
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(c))
	families, err := registry.Gather()
	require.NoError(t, err)

	count := 0
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			values := map[string]string{}
			for _, pair := range metric.GetLabel() {
				values[pair.GetName()] = pair.GetValue()
			}
			matches := true
			for name, value := range labels {
				if values[name] != value {
					matches = false
					break
				}
			}
			if matches {
				count++
			}
		}
	}
	return count
}
