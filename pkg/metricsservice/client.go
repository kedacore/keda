/*
Copyright 2022 The KEDA Authors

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

package metricsservice

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/go-logr/logr"
	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"k8s.io/metrics/pkg/apis/external_metrics"

	"github.com/kedacore/keda/v2/pkg/metricsservice/api"
	"github.com/kedacore/keda/v2/pkg/metricsservice/utils"
)

type GrpcClient struct {
	client           api.MetricsServiceClient
	rawMetricsClient api.RawMetricsServiceClient
	connection       *grpc.ClientConn
}

type Measurement struct {
	Name      string
	Value     float64
	Timestamp *time.Time
}

// NewGrpcClient creates a Metrics Service client using mutual TLS.
func NewGrpcClient(ctx context.Context, url, certDir, authority, confOptions string, clientMetrics *grpcprom.ClientMetrics, rawStream bool) (*GrpcClient, error) {
	return NewGrpcClientWithTransport(ctx, url, certDir, authority, confOptions, clientMetrics, rawStream, false)
}

// NewGrpcClientWithTransport creates a Metrics Service client with plaintext gRPC
// only when insecurePlaintext is true.
func NewGrpcClientWithTransport(ctx context.Context, url, certDir, authority, confOptions string, clientMetrics *grpcprom.ClientMetrics, rawStream, insecurePlaintext bool) (*GrpcClient, error) {
	defaultConfig := `{
		"methodConfig": [{
		  "timeout": "3s",
		  "waitForReady": true,
		  "retryPolicy": {
			  "InitialBackoff": ".25s",
			  "MaxBackoff": "2.0s",
			  "BackoffMultiplier": 2,
			  "RetryableStatusCodes": [ "UNAVAILABLE" ]
		  }
		}]}`
	if confOptions == "" {
		confOptions = defaultConfig
	}

	var creds credentials.TransportCredentials
	if insecurePlaintext {
		creds = insecure.NewCredentials()
	} else {
		var err error
		creds, err = utils.LoadGrpcTLSCredentials(ctx, certDir, false)
		if err != nil {
			return nil, err
		}
	}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithDefaultServiceConfig(confOptions),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second, // Send keepalive pings every 30s
			Timeout:             10 * time.Second, // Wait 10s for ping ack before considering connection dead
			PermitWithoutStream: true,             // Send pings even without active RPCs
		}),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.DefaultConfig, // BaseDelay 1s, Multiplier 1.6, Jitter 0.2, MaxDelay 120s
			MinConnectTimeout: 5 * time.Second,
		}),
	}

	opts = append(
		opts,
		grpc.WithChainUnaryInterceptor(clientMetrics.UnaryClientInterceptor()),
		grpc.WithChainStreamInterceptor(clientMetrics.StreamClientInterceptor()),
	)

	if authority != "" {
		// Set the authority on every request for proxy routing or TLS certificate name matching.
		opts = append(opts, grpc.WithAuthority(authority))
	}

	conn, err := grpc.NewClient(url, opts...)
	if err != nil {
		return nil, err
	}
	grpcClient := GrpcClient{client: api.NewMetricsServiceClient(conn), connection: conn}
	if rawStream {
		grpcClient.rawMetricsClient = api.NewRawMetricsServiceClient(conn)
	}

	return &grpcClient, nil
}

// GetConnectionState returns the current connectivity state of the underlying
// gRPC connection to the KEDA metrics service.
//
// When the connection is Idle it also triggers a non-blocking reconnection
// attempt (moving it towards Connecting) before returning. This matters for the
// readiness probe: once a non-Ready state removes the replica from the
// APIService endpoints, no RPCs flow through this client, so nothing else would
// ever wake an Idle connection. gRPC parks a connection in Idle after
// GRPC_CLIENT_IDLE_TIMEOUT_MS (30 minutes by default) without RPCs, so without
// this nudge the replica could stay NotReady permanently. Connect() is
// non-blocking and a no-op when the connection is not Idle, so it is safe to
// call from a readiness probe.
func (c *GrpcClient) GetConnectionState() connectivity.State {
	state := c.connection.GetState()
	if state == connectivity.Idle {
		c.connection.Connect()
	}
	return state
}

func (c *GrpcClient) GetMetrics(ctx context.Context, scaledObjectName, scaledObjectNamespace, metricName string) (*external_metrics.ExternalMetricValueList, error) {
	// Fail fast if the gRPC connection has been shut down, rather than
	// waiting until the context timeout expires.
	if state := c.connection.GetState(); state == connectivity.Shutdown {
		return nil, fmt.Errorf("gRPC connection is shut down")
	}

	metrics, err := c.client.GetMetrics(ctx, &api.ScaledObjectRef{Name: scaledObjectName, Namespace: scaledObjectNamespace, MetricName: metricName})
	if err != nil {
		return nil, err
	}

	extMetrics, err := protoToExternalMetrics(metrics)
	if err != nil {
		return nil, fmt.Errorf("error when converting metric values %w", err)
	}

	return extMetrics, nil
}

// Subscribe will create a subscription on KEDA side indicating that this particular metric (identified by SO's ns, SO's name and trigger name)
// should be sent in the raw metric stream
func (c *GrpcClient) Subscribe(ctx context.Context, subscriber, scaledObjectName, scaledObjectNamespace, metricName string) (bool, error) {
	if c.rawMetricsClient == nil {
		return false, errors.New("rawMetricsClient is not initialized, initialize the client using NewGrpcClient(...,true)")
	}
	req := &api.SubscriptionRequest{
		Subscriber: subscriber,
		MetricMetadata: &api.ScaledObjectRef{
			Name:       scaledObjectName,
			Namespace:  scaledObjectNamespace,
			MetricName: metricName,
		},
	}
	ack, err := c.rawMetricsClient.SubscribeMetric(ctx, req)
	if err != nil {
		return false, err
	}
	return ack.WasSubscribed, nil
}

// Unsubscribe cancels the subscription on KEDA side -> will stop sending the metric
func (c *GrpcClient) Unsubscribe(ctx context.Context, subscriber, scaledObjectName, scaledObjectNamespace, metricName string) (bool, error) {
	if c.rawMetricsClient == nil {
		return false, errors.New("rawMetricsClient is not initialized, initialize the client using NewGrpcClient(...,true)")
	}
	req := &api.SubscriptionRequest{
		Subscriber: subscriber,
		MetricMetadata: &api.ScaledObjectRef{
			Name:       scaledObjectName,
			Namespace:  scaledObjectNamespace,
			MetricName: metricName,
		},
	}
	ack, err := c.rawMetricsClient.UnsubscribeMetric(ctx, req)
	if err != nil {
		return false, err
	}
	return ack.WasSubscribed, nil
}

// GetRawMetricsStream opens the gRPC connection for receiving the raw metrics from KEDA
// channel with metrics is returned as well as the channel that indicates closed connection or error
// it is up to the caller to make sure the connection is reopened in case of error
// if true is sent to done channel the connection was closed by server
// false represents the gRPC connection error
// note: no metrics will be sent until Subscribe is called
func (c *GrpcClient) GetRawMetricsStream(ctx context.Context, subscriber string) (chan Measurement, chan bool, error) {
	if c.rawMetricsClient == nil {
		return nil, nil, errors.New("rawMetricsClient is not initialized, initialize the client using NewGrpcClient(...,true)")
	}
	logger := log.WithName("GrpcClient").WithValues("subscriber", subscriber)
	req := &api.RawMetricsRequest{
		Subscriber: subscriber,
	}
	metricStream, err := c.rawMetricsClient.GetRawMetricsStream(ctx, req)
	doneChan := make(chan bool)
	metricsChan := make(chan Measurement)
	if err != nil {
		return nil, nil, err
	}

	go func() {
		for {
			resp, e := metricStream.Recv()
			if e == io.EOF {
				logger.Info("Received EOF - stream was closed by server")
				select {
				case doneChan <- true:
				default:
				}
				break
			}
			if e != nil {
				logger.Error(e, "error receiving metric response")
				select {
				case doneChan <- false:
				default:
				}
				break
			}
			for _, m := range resp.Metrics {
				if m == nil {
					continue
				}
				measurement := Measurement{
					Name:  m.Metadata.MetricName,
					Value: m.Value,
				}
				if m.Timestamp != nil {
					t := m.Timestamp.AsTime()
					measurement.Timestamp = &t
				}
				metricsChan <- measurement
				logger.V(10).Info("Received raw metric", "name", m.Metadata.MetricName, "value", m.Value)
			}
		}
	}()

	return metricsChan, doneChan, nil
}

// WaitForConnectionReady waits for the gRPC connection to reach the Ready state.
// It uses WaitForStateChange to efficiently wait for state transitions rather than
// busy-polling, which allows the gRPC transport to properly handle reconnection
// with its built-in backoff logic.
// Returns true if the connection is ready, false if the context is cancelled.
func (c *GrpcClient) WaitForConnectionReady(ctx context.Context, logger logr.Logger) bool {
	for {
		currentState := c.connection.GetState()
		if currentState == connectivity.Ready {
			return true
		}

		logger.Info("Waiting for establishing a gRPC connection to KEDA Metrics Server",
			"currentState", currentState.String())

		// Trigger a connection attempt if the connection is idle
		if currentState == connectivity.Idle {
			c.connection.Connect()
		}

		// Wait for the state to change or context to be cancelled.
		// WaitForStateChange blocks until the connection transitions away from
		// the given state, allowing gRPC's internal reconnection backoff to
		// work properly instead of interfering with it via busy-polling.
		if !c.connection.WaitForStateChange(ctx, currentState) {
			// Context was cancelled
			return false
		}
	}
}

// GetServerURL returns url of the gRPC server this client is connected to
func (c *GrpcClient) GetServerURL() string {
	return c.connection.Target()
}
