/*
Copyright 2023 The KEDA Authors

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

// This scaler is based on the Apache RocketMQ Go client v2.
// It uses PullConsumer for message lag calculation with health checks
// and automatic reconnection.

package scalers

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/apache/rocketmq-client-go/v2"
	"github.com/apache/rocketmq-client-go/v2/admin"
	"github.com/apache/rocketmq-client-go/v2/consumer"
	"github.com/apache/rocketmq-client-go/v2/primitive"
	"github.com/go-logr/logr"
	v2 "k8s.io/api/autoscaling/v2"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/metrics/pkg/apis/external_metrics"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	kedautil "github.com/kedacore/keda/v2/pkg/util"
)

const (
	rocketmqMetricType            = "External"
	defaultMsgLagThreshold        = 10
	defaultActivationLagThreshold = 0
	healthCheckInterval           = 30 * time.Second
	reconnectInterval             = 10 * time.Second
	maxReconnectAttempts          = 10
)

type rocketmqScaler struct {
	metadata     *rocketmqMetadata
	consumer     rocketmq.PullConsumer
	adminCli     admin.Admin
	logger       logr.Logger
	mu           sync.RWMutex
	connected    bool
	reconnecting bool
	stopChan     chan struct{}
	doneChan     chan struct{}
	wg           sync.WaitGroup
}

type rocketmqMetadata struct {
	Endpoints              []string `keda:"name=endpoints,order=triggerMetadata;resolvedEnv"`
	Topic                  string   `keda:"name=topic,order=triggerMetadata;resolvedEnv"`
	ConsumerGroup          string   `keda:"name=consumerGroup,order=triggerMetadata;resolvedEnv"`
	MsgLagThreshold        int64    `keda:"name=msgLagThreshold,order=triggerMetadata,default=10"`
	ActivationLagThreshold int64    `keda:"name=activationLagThreshold,order=triggerMetadata,default=0"`
	AccessKey              string   `keda:"name=accessKey,order=authParams,optional"`
	SecretKey              string   `keda:"name=secretKey,order=authParams,optional"`
	InstanceName           string   `keda:"name=instanceName,order=triggerMetadata,optional"`

	triggerIndex int
}

func NewRocketMQScaler(ctx context.Context, config *scalersconfig.ScalerConfig) (Scaler, error) {
	logger := InitializeLogger(config, "rocketmq_scaler")

	metadata, err := parseRocketMQMetadata(config)
	if err != nil {
		return nil, fmt.Errorf("error parsing rocketmq metadata: %w", err)
	}

	consumer, adminCli, err := createRocketMQClients(metadata)
	if err != nil {
		return nil, fmt.Errorf("error creating rocketmq clients: %w", err)
	}

	s := &rocketmqScaler{
		metadata:  metadata,
		consumer:  consumer,
		adminCli:  adminCli,
		logger:    logger,
		connected: true,
		stopChan:  make(chan struct{}),
		doneChan:  make(chan struct{}),
	}

	// Start health check loop
	s.wg.Add(1)
	go s.healthCheckLoop(ctx)

	return s, nil
}

func parseRocketMQMetadata(config *scalersconfig.ScalerConfig) (*rocketmqMetadata, error) {
	meta := &rocketmqMetadata{}
	if err := config.TypedConfig(meta); err != nil {
		return nil, fmt.Errorf("error parsing rocketmq metadata: %w", err)
	}

	if len(meta.Endpoints) == 0 {
		return nil, errors.New("endpoints must be specified")
	}
	if meta.Topic == "" {
		return nil, errors.New("topic must be specified")
	}
	if meta.ConsumerGroup == "" {
		return nil, errors.New("consumerGroup must be specified")
	}

	meta.triggerIndex = config.TriggerIndex
	return meta, nil
}

func createRocketMQClients(metadata *rocketmqMetadata) (rocketmq.PullConsumer, admin.Admin, error) {
	opts := []consumer.Option{
		consumer.WithGroupName(metadata.ConsumerGroup),
		consumer.WithNameServer(metadata.Endpoints),
	}

	if metadata.AccessKey != "" && metadata.SecretKey != "" {
		opts = append(opts, consumer.WithCredentials(primitive.Credentials{
			AccessKey: metadata.AccessKey,
			SecretKey: metadata.SecretKey,
		}))
	}

	if metadata.InstanceName != "" {
		opts = append(opts, consumer.WithInstance(metadata.InstanceName))
	}

	consumer, err := rocketmq.NewPullConsumer(opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("error creating rocketmq pull consumer: %w", err)
	}

	if err := consumer.Start(); err != nil {
		return nil, nil, fmt.Errorf("error starting rocketmq pull consumer: %w", err)
	}

	adminOpts := []admin.AdminOption{
		admin.WithResolver(primitive.NewPassthroughResolver(metadata.Endpoints)),
	}

	if metadata.AccessKey != "" && metadata.SecretKey != "" {
		adminOpts = append(adminOpts, admin.WithCredentials(primitive.Credentials{
			AccessKey: metadata.AccessKey,
			SecretKey: metadata.SecretKey,
		}))
	}

	adminCli, err := admin.NewAdmin(adminOpts...)
	if err != nil {
		// best effort cleanup; shutdown errors are not actionable here
		_ = consumer.Shutdown()
		return nil, nil, fmt.Errorf("error creating rocketmq admin client: %w", err)
	}

	return consumer, adminCli, nil
}

func (s *rocketmqScaler) healthCheckLoop(ctx context.Context) {
	defer s.wg.Done()
	defer close(s.doneChan)

	ticker := time.NewTicker(healthCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopChan:
			return
		case <-ticker.C:
			s.checkHealth(ctx)
		}
	}
}

func (s *rocketmqScaler) checkHealth(ctx context.Context) {
	// Attempt a lightweight operation to verify the connection is alive
	_, err := s.getAdminCli().FetchPublishMessageQueues(ctx, s.metadata.Topic)
	if err != nil {
		s.logger.Error(err, "rocketmq health check failed, attempting reconnection")
		s.setDisconnected()
		// Run reconnection in a separate goroutine so the health check loop
		// is not blocked and Close() cannot deadlock waiting on doneChan.
		s.wg.Add(1)
		go s.reconnect(ctx)
		s.wg.Done()
		return
	}

	s.mu.Lock()
	if !s.connected {
		s.logger.Info("rocketmq connection restored")
		s.connected = true
	}
	s.mu.Unlock()
}

// getAdminCli returns a copy of the admin client safe to use outside the lock.
func (s *rocketmqScaler) getAdminCli() admin.Admin {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.adminCli
}

// getConsumer returns a copy of the consumer safe to use outside the lock.
func (s *rocketmqScaler) getConsumer() rocketmq.PullConsumer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.consumer
}

// setDisconnected marks the scaler as disconnected.
func (s *rocketmqScaler) setDisconnected() {
	s.mu.Lock()
	s.connected = false
	s.mu.Unlock()
}

// setConnected marks the scaler as connected and replaces the clients.
func (s *rocketmqScaler) setConnected(consumer rocketmq.PullConsumer, adminCli admin.Admin) {
	s.mu.Lock()
	s.consumer = consumer
	s.adminCli = adminCli
	s.connected = true
	s.reconnecting = false
	s.mu.Unlock()
}

// setReconnecting marks the scaler as reconnecting to prevent concurrent attempts.
func (s *rocketmqScaler) setReconnecting() bool {
	s.mu.Lock()
	if s.reconnecting || !s.connected {
		s.mu.Unlock()
		return false
	}
	s.reconnecting = true
	s.mu.Unlock()
	return true
}

func (s *rocketmqScaler) reconnect(ctx context.Context) {
	defer s.wg.Done()

	if !s.setReconnecting() {
		return
	}

	var lastErr error
	for attempt := 1; attempt <= maxReconnectAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return
		case <-s.stopChan:
			return
		case <-time.After(reconnectInterval):
		}

		s.logger.Info("attempting rocketmq reconnection", "attempt", attempt, "max", maxReconnectAttempts)

		// Close the old consumer and admin
		if oldConsumer := s.getConsumer(); oldConsumer != nil {
			if err := oldConsumer.Shutdown(); err != nil {
				s.logger.Error(err, "error shutting down old rocketmq consumer during reconnect")
			}
		}
		if oldAdmin := s.getAdminCli(); oldAdmin != nil {
			if err := oldAdmin.Close(); err != nil {
				s.logger.Error(err, "error closing old rocketmq admin during reconnect")
			}
		}

		consumer, adminCli, err := createRocketMQClients(s.metadata)
		if err != nil {
			lastErr = err
			s.logger.Error(err, "reconnection attempt failed", "attempt", attempt)
			continue
		}

		s.setConnected(consumer, adminCli)
		s.logger.Info("rocketmq reconnection successful")
		return
	}

	s.mu.Lock()
	s.reconnecting = false
	s.mu.Unlock()
	s.logger.Error(lastErr, "rocketmq reconnection failed after max attempts", "maxAttempts", maxReconnectAttempts)
}

func (s *rocketmqScaler) GetMetricsAndActivity(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
	totalLag, err := s.getTotalMsgLag(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("error getting rocketmq message lag: %w", err)
	}

	metric := GenerateMetricInMili(metricName, float64(totalLag))
	isActive := totalLag > s.metadata.ActivationLagThreshold

	return []external_metrics.ExternalMetricValue{metric}, isActive, nil
}

func (s *rocketmqScaler) getTotalMsgLag(ctx context.Context) (int64, error) {
	s.mu.RLock()
	if !s.connected {
		s.mu.RUnlock()
		return 0, errors.New("rocketmq consumer not connected")
	}
	consumer := s.consumer
	adminCli := s.adminCli
	s.mu.RUnlock()

	if consumer == nil || adminCli == nil {
		return 0, errors.New("rocketmq client not initialized")
	}

	// Get topic route data to find message queues
	messageQueues, err := adminCli.FetchPublishMessageQueues(ctx, s.metadata.Topic)
	if err != nil {
		return 0, fmt.Errorf("error fetching rocketmq message queues: %w", err)
	}

	var totalLag int64
	for _, mq := range messageQueues {
		// Get the consumer offset for this queue
		consumerOffset, err := consumer.CurrentOffset(mq)
		if err != nil {
			s.logger.Error(err, "error getting consume offset", "queue", mq)
			continue
		}

		// Pull messages from current offset to get MaxOffset from PullResult
		pullResult, err := consumer.PullFrom(ctx, mq, consumerOffset, 1)
		if err != nil {
			s.logger.Error(err, "error pulling from queue", "queue", mq)
			continue
		}

		maxOffset := pullResult.MaxOffset
		lag := maxOffset - consumerOffset
		if lag < 0 {
			lag = 0
		}
		totalLag += lag
	}

	return totalLag, nil
}

func (s *rocketmqScaler) GetMetricSpecForScaling(context.Context) []v2.MetricSpec {
	targetMetricValue := resource.NewQuantity(s.metadata.MsgLagThreshold, resource.DecimalSI)

	externalMetric := &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{
			Name: GenerateMetricNameWithIndex(s.metadata.triggerIndex, kedautil.NormalizeString(s.metadata.Topic)),
		},
		Target: v2.MetricTarget{
			Type:         v2.AverageValueMetricType,
			AverageValue: targetMetricValue,
		},
	}
	metricSpec := v2.MetricSpec{External: externalMetric, Type: rocketmqMetricType}
	return []v2.MetricSpec{metricSpec}
}

func (s *rocketmqScaler) Close(context.Context) error {
	close(s.stopChan)

	// Wait for the health check loop and any in-flight reconnect to finish.
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		s.logger.Error(errors.New("timeout waiting for goroutines to stop"), "close timed out")
	}

	s.mu.Lock()
	if s.consumer != nil {
		if err := s.consumer.Shutdown(); err != nil {
			s.mu.Unlock()
			return fmt.Errorf("error shutting down rocketmq consumer: %w", err)
		}
	}
	if s.adminCli != nil {
		if err := s.adminCli.Close(); err != nil {
			s.mu.Unlock()
			return fmt.Errorf("error closing rocketmq admin: %w", err)
		}
	}
	s.connected = false
	s.mu.Unlock()

	return nil
}
