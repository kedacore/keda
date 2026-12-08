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
	"context"
	"io"
	"maps"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/kedacore/keda/v2/pkg/scalers/externalscaler"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

const (
	testGRPCFullMethod = "/externalscaler.ExternalScaler/GetMetrics"
	testGRPCMethod     = "externalscaler.ExternalScaler/GetMetrics"
)

type testExternalScalerServer struct {
	externalscaler.UnimplementedExternalScalerServer
}

func (testExternalScalerServer) GetMetrics(context.Context, *externalscaler.GetMetricsRequest) (*externalscaler.GetMetricsResponse, error) {
	return nil, status.Error(codes.Unavailable, "unavailable")
}

func (testExternalScalerServer) StreamIsActive(_ *externalscaler.ScaledObjectRef, stream grpc.ServerStreamingServer[externalscaler.IsActiveResponse]) error {
	return stream.Send(&externalscaler.IsActiveResponse{Result: true})
}

func testGRPCRequestContext(ctx context.Context, suffix string) context.Context {
	return BuildScalerRequestCtx(ctx, scalersconfig.ScalerConfig{
		TriggerType:             "external-" + suffix,
		TriggerName:             "trigger-" + suffix,
		ScalableObjectNamespace: "namespace-" + suffix,
		ScalableObjectName:      "resource-" + suffix,
	}, "metric-"+suffix)
}

func TestPromGRPCClientMetrics(t *testing.T) {
	for _, enableHighCardinalityLabels := range []bool{false, true} {
		t.Run("high-cardinality="+strconv.FormatBool(enableHighCardinalityLabels), func(t *testing.T) {
			previousRegistry, previousClientMetrics := ctrlmetrics.Registry, promClientMetrics
			registry := prometheus.NewRegistry()
			ctrlmetrics.Registry = registry
			promClientMetrics = newPromClientMetrics(enableHighCardinalityLabels)
			t.Cleanup(func() {
				ctrlmetrics.Registry, promClientMetrics = previousRegistry, previousClientMetrics
			})

			listener := bufconn.Listen(1024 * 1024)
			server := grpc.NewServer()
			externalscaler.RegisterExternalScalerServer(server, testExternalScalerServer{})
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)

			conn, err := grpc.NewClient("passthrough:///external-scaler", append(GRPCClientDialOptions(),
				grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
					return listener.DialContext(ctx)
				}),
			)...)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client := externalscaler.NewExternalScalerClient(conn)
			_, err = client.GetMetrics(testGRPCRequestContext(ctx, "unary"), &externalscaler.GetMetricsRequest{})
			require.Equal(t, codes.Unavailable, status.Code(err))
			stream, err := client.StreamIsActive(testGRPCRequestContext(ctx, "stream"), &externalscaler.ScaledObjectRef{})
			require.NoError(t, err)
			_, err = stream.Recv()
			require.NoError(t, err)
			_, err = stream.Recv()
			require.ErrorIs(t, err, io.EOF)

			families, err := registry.Gather()
			require.NoError(t, err)
			for _, rpc := range []struct {
				suffix, method, kind string
				code                 codes.Code
			}{
				{"unary", "GetMetrics", "unary", codes.Unavailable},
				{"stream", "StreamIsActive", "server_stream", codes.OK},
			} {
				histogramLabels := map[string]string{
					"grpc_type":    rpc.kind,
					"grpc_service": "externalscaler.ExternalScaler",
					"grpc_method":  rpc.method,
					"scaler":       "external-" + rpc.suffix,
				}
				resourceLabels := map[string]string{
					"namespace":       "namespace-" + rpc.suffix,
					"scaled_resource": "resource-" + rpc.suffix,
					"trigger_name":    "trigger-" + rpc.suffix,
					"metric_name":     "metric-" + rpc.suffix,
				}
				counterLabels := maps.Clone(histogramLabels)
				maps.Copy(counterLabels, resourceLabels)
				counters := []string{"keda_grpc_client_started_total"}
				if rpc.suffix == "stream" {
					counters = append(counters, "keda_grpc_client_msg_sent_total", "keda_grpc_client_msg_received_total")
				}
				for _, name := range counters {
					metric := findPromMetric(families, name, counterLabels)
					require.NotNil(t, metric, "%s: %s", rpc.method, name)
					assert.EqualValues(t, 1, metric.GetCounter().GetValue())
				}
				counterLabels["grpc_code"] = rpc.code.String()
				handled := findPromMetric(families, "keda_grpc_client_handled_total", counterLabels)
				require.NotNil(t, handled, rpc.method)
				assert.EqualValues(t, 1, handled.GetCounter().GetValue())

				if enableHighCardinalityLabels {
					maps.Copy(histogramLabels, resourceLabels)
				}
				duration := findPromMetric(families, "keda_grpc_client_handling_seconds", histogramLabels)
				require.NotNil(t, duration, rpc.method)
				assert.Len(t, duration.GetLabel(), len(histogramLabels))
				assert.EqualValues(t, 1, duration.GetHistogram().GetSampleCount())
			}
		})
	}
}

func TestOtelGRPCStreamClientMetrics(t *testing.T) {
	resetTestOtel(true)
	handler := newOtelGRPCClientHandler(testOtel)
	ctx := testGRPCRequestContext(t.Context(), "otel")
	const streamMethod = "externalscaler.ExternalScaler/StreamIsActive"
	ctx = handler.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/" + streamMethod})
	beginTime := time.Now().Add(-200 * time.Millisecond)
	handler.HandleRPC(ctx, &stats.Begin{
		Client:         true,
		BeginTime:      beginTime,
		IsServerStream: true,
	})
	handler.HandleRPC(ctx, &stats.OutPayload{Client: true})
	handler.HandleRPC(ctx, &stats.InPayload{Client: true})
	handler.HandleRPC(ctx, &stats.InPayload{Client: true})
	handler.HandleRPC(ctx, &stats.End{Client: true, BeginTime: beginTime, EndTime: time.Now()})

	got := metricdata.ResourceMetrics{}
	require.NoError(t, testReader.Collect(context.Background(), &got))

	duration := findOtelMetric(got, "keda.rpc.client.call.duration")
	require.NotNil(t, duration)
	durationPoint := duration.Data.(metricdata.Histogram[float64]).DataPoints[0]
	assert.Equal(t, uint64(1), durationPoint.Count)
	assertOtelStringAttribute(t, durationPoint.Attributes, "scaler", "external-otel")
	assertOtelStringAttribute(t, durationPoint.Attributes, "namespace", "namespace-otel")

	callCount := findOtelMetric(got, "keda.rpc.client.call.count")
	require.NotNil(t, callCount)
	callPoint := callCount.Data.(metricdata.Sum[int64]).DataPoints[0]
	assert.Equal(t, int64(1), callPoint.Value)
	assertOtelStringAttribute(t, callPoint.Attributes, "rpc.system.name", "grpc")
	assertOtelStringAttribute(t, callPoint.Attributes, "rpc.method", streamMethod)
	assertOtelStringAttribute(t, callPoint.Attributes, "rpc.response.status_code", codes.OK.String())

	messageCount := findOtelMetric(got, "keda.rpc.client.stream.message.count")
	require.NotNil(t, messageCount)
	points := messageCount.Data.(metricdata.Sum[int64]).DataPoints
	require.Len(t, points, 2)
	counts := make(map[string]int64)
	for _, point := range points {
		assertOtelStringAttribute(t, point.Attributes, "rpc.method", streamMethod)
		assertOtelStringAttribute(t, point.Attributes, "namespace", "namespace-otel")
		direction, ok := point.Attributes.Value(attribute.Key("rpc.message.type"))
		require.True(t, ok)
		counts[direction.AsString()] = point.Value
	}
	assert.Equal(t, map[string]int64{"SENT": 1, "RECEIVED": 2}, counts)
}

func TestOtelGRPCUnaryStatusConsistency(t *testing.T) {
	for _, tc := range []struct {
		name string
		code codes.Code
		want string
	}{
		{name: "success", code: codes.OK, want: "OK"},
		{name: "cancelled", code: codes.Canceled, want: "CANCELLED"},
		{name: "deadline", code: codes.DeadlineExceeded, want: "DEADLINE_EXCEEDED"},
		{name: "unavailable", code: codes.Unavailable, want: "UNAVAILABLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetTestOtel(true)
			handler := newOtelGRPCClientHandler(testOtel)
			ctx := handler.TagRPC(testGRPCRequestContext(t.Context(), tc.name), &stats.RPCTagInfo{FullMethodName: testGRPCFullMethod})
			begin := time.Now()
			handler.HandleRPC(ctx, &stats.Begin{Client: true, BeginTime: begin})
			handler.HandleRPC(ctx, &stats.OutPayload{Client: true})
			if tc.code == codes.OK {
				handler.HandleRPC(ctx, &stats.InPayload{Client: true})
			}
			handler.HandleRPC(ctx, &stats.End{
				Client: true, BeginTime: begin, EndTime: begin.Add(200 * time.Millisecond),
				Error: status.Error(tc.code, tc.name),
			})

			var got metricdata.ResourceMetrics
			require.NoError(t, testReader.Collect(t.Context(), &got))
			duration := findOtelMetric(got, "keda.rpc.client.call.duration")
			require.NotNil(t, duration)
			durations := duration.Data.(metricdata.Histogram[float64]).DataPoints
			require.Len(t, durations, 1)
			assert.Equal(t, uint64(1), durations[0].Count)
			assert.InDelta(t, 0.2, durations[0].Sum, 0.000001)
			assertOtelStringAttribute(t, durations[0].Attributes, "rpc.response.status_code", tc.want)
			calls := findOtelMetric(got, "keda.rpc.client.call.count")
			require.NotNil(t, calls)
			counts := calls.Data.(metricdata.Sum[int64]).DataPoints
			require.Len(t, counts, 1)
			assert.Equal(t, int64(1), counts[0].Value)
			assertOtelStringAttribute(t, counts[0].Attributes, "rpc.response.status_code", tc.want)
			assert.Nil(t, findOtelMetric(got, "rpc.client.call.duration"), "the view must rename, not duplicate, the duration metric")
			assert.Nil(t, findOtelMetric(got, "keda.rpc.client.stream.message.count"), "unary payloads must not count as stream messages")
		})
	}
}

func TestOtelGRPCClientMetricsLimitHistogramAttributes(t *testing.T) {
	resetTestOtel(false)
	handler := newOtelGRPCClientHandler(testOtel)
	ctx := testGRPCRequestContext(t.Context(), "low-cardinality")
	ctx = handler.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/externalscaler.ExternalScaler/StreamIsActive"})
	now := time.Now()
	handler.HandleRPC(ctx, &stats.Begin{Client: true, BeginTime: now, IsServerStream: true})
	handler.HandleRPC(ctx, &stats.OutPayload{Client: true})
	handler.HandleRPC(ctx, &stats.InPayload{Client: true})
	handler.HandleRPC(ctx, &stats.End{Client: true, BeginTime: now, EndTime: now})

	var got metricdata.ResourceMetrics
	require.NoError(t, testReader.Collect(t.Context(), &got))
	resourceAttributes := map[string]string{
		"namespace":       "namespace-low-cardinality",
		"scaled_resource": "resource-low-cardinality",
		"trigger_name":    "trigger-low-cardinality",
		"metric_name":     "metric-low-cardinality",
	}
	for _, counter := range []struct {
		name   string
		points int
	}{
		{"keda.rpc.client.call.count", 1},
		{"keda.rpc.client.stream.message.count", 2},
	} {
		metric := findOtelMetric(got, counter.name)
		require.NotNil(t, metric, counter.name)
		points := metric.Data.(metricdata.Sum[int64]).DataPoints
		require.Len(t, points, counter.points)
		for _, point := range points {
			assert.Equal(t, int64(1), point.Value)
			assertOtelStringAttribute(t, point.Attributes, "scaler", "external-low-cardinality")
			for key, value := range resourceAttributes {
				assertOtelStringAttribute(t, point.Attributes, key, value)
			}
		}
	}

	duration := findOtelMetric(got, "keda.rpc.client.call.duration")
	require.NotNil(t, duration)
	durationPoints := duration.Data.(metricdata.Histogram[float64]).DataPoints
	require.Len(t, durationPoints, 1)
	assert.Equal(t, uint64(1), durationPoints[0].Count)
	for key := range resourceAttributes {
		_, ok := durationPoints[0].Attributes.Value(attribute.Key(key))
		assert.False(t, ok, "duration attribute %s should be omitted", key)
	}
	assertOtelStringAttribute(t, durationPoints[0].Attributes, "scaler", "external-low-cardinality")
}

func TestGRPCStatusCode(t *testing.T) {
	assert.Equal(t, "OK", grpcStatusCode(nil))
	assert.Equal(t, "OK", grpcStatusCode(io.EOF))
	assert.Equal(t, "CANCELLED", grpcStatusCode(context.Canceled))
	assert.Equal(t, "DEADLINE_EXCEEDED", grpcStatusCode(context.DeadlineExceeded))
	assert.Equal(t, "INVALID_ARGUMENT", grpcStatusCode(status.Error(codes.InvalidArgument, "invalid argument")))
	assert.Equal(t, "INTERNAL", grpcStatusCode(status.Error(codes.Internal, "internal")))
	assert.Equal(t, "CODE(99)", grpcStatusCode(status.Error(codes.Code(99), "unknown code")))
}

func findPromMetric(families []*dto.MetricFamily, name string, labels map[string]string) *dto.Metric {
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			matches := true
			for label, value := range labels {
				if prometheusLabelValue(metric, label) != value {
					matches = false
					break
				}
			}
			if matches {
				return metric
			}
		}
	}
	return nil
}

func prometheusLabelValue(metric *dto.Metric, name string) string {
	for _, label := range metric.GetLabel() {
		if label.GetName() == name {
			return label.GetValue()
		}
	}
	return ""
}

func findOtelMetric(resourceMetrics metricdata.ResourceMetrics, name string) *metricdata.Metrics {
	for _, scopeMetrics := range resourceMetrics.ScopeMetrics {
		if metric := retrieveMetric(scopeMetrics.Metrics, name); metric != nil {
			return metric
		}
	}
	return nil
}
