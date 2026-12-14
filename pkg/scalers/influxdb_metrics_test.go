package scalers

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/flight"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	otlpmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kedacore/keda/v2/pkg/metricscollector"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

type influxDBMetricsReceiver struct {
	otlpmetricspb.UnimplementedMetricsServiceServer
	exports chan *otlpmetricspb.ExportMetricsServiceRequest
}

func (r influxDBMetricsReceiver) Export(_ context.Context, request *otlpmetricspb.ExportMetricsServiceRequest) (*otlpmetricspb.ExportMetricsServiceResponse, error) {
	select {
	case r.exports <- request:
	default:
	}
	return &otlpmetricspb.ExportMetricsServiceResponse{}, nil
}

func TestInfluxDBV3ExportsGRPCClientMetrics(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	endpoint := "http://" + listener.Addr().String()
	server := grpc.NewServer()
	flight.RegisterFlightServiceServer(server, &flight.BaseFlightServer{})
	receiver := influxDBMetricsReceiver{exports: make(chan *otlpmetricspb.ExportMetricsServiceRequest, 1)}
	otlpmetricspb.RegisterMetricsServiceServer(server, receiver)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", endpoint)
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "3600000")
	previous := otel.GetMeterProvider()
	t.Cleanup(func() { otel.SetMeterProvider(previous) })
	metricscollector.NewMetricsCollectors(metricscollector.Options{EnableOpenTelemetryMetrics: true})
	provider, ok := otel.GetMeterProvider().(*sdkmetric.MeterProvider)
	require.True(t, ok, "expected an OpenTelemetry SDK meter provider")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, provider.Shutdown(ctx))
	})

	config := scalersconfig.ScalerConfig{
		TriggerType: "influxdb",
		AuthParams:  map[string]string{"authToken": "test-token"},
		TriggerMetadata: map[string]string{
			"serverURL":      endpoint,
			"influxVersion":  "3",
			"database":       "test",
			"query":          "SELECT value FROM test",
			"metricKey":      "value",
			"thresholdValue": "10",
		},
	}
	scaler, err := NewInfluxDBScaler(&config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, scaler.Close(context.Background())) })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = metricscollector.BuildScalerRequestCtx(ctx, config, "influxdb-test")
	_, _, err = scaler.GetMetricsAndActivity(ctx, "influxdb-test")
	// The test Flight server responds to DoGet with Unimplemented.
	require.Equal(t, codes.Unimplemented, status.Code(err), "query error: %v", err)
	require.NoError(t, provider.ForceFlush(ctx))
	select {
	case exported := <-receiver.exports:
		for _, resource := range exported.GetResourceMetrics() {
			for _, scope := range resource.GetScopeMetrics() {
				for _, metric := range scope.GetMetrics() {
					if metric.GetName() == "keda.rpc.client.call.count" {
						points := metric.GetSum().GetDataPoints()
						require.Len(t, points, 1)
						require.EqualValues(t, 1, points[0].GetAsInt())
						labels := make(map[string]string)
						for _, label := range points[0].GetAttributes() {
							labels[label.GetKey()] = label.GetValue().GetStringValue()
						}
						require.Equal(t, "influxdb", labels["scaler"])
						require.Equal(t, "arrow.flight.protocol.FlightService/DoGet", labels["rpc.method"])
						require.Equal(t, "UNIMPLEMENTED", labels["rpc.response.status_code"])
						return
					}
				}
			}
		}
		t.Fatal("the export did not include keda.rpc.client.call.count")
	default:
		t.Fatal("the OpenTelemetry collector received no metrics")
	}
}
