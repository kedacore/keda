/*
Copyright 2025 The KEDA Authors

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

package scalers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/apache/rocketmq-client-go/v2"
	"github.com/apache/rocketmq-client-go/v2/admin"
	"github.com/apache/rocketmq-client-go/v2/consumer"
	"github.com/apache/rocketmq-client-go/v2/primitive"
	"github.com/go-logr/logr"
	v2 "k8s.io/api/autoscaling/v2"
	"k8s.io/metrics/pkg/apis/external_metrics"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

type rocketmqScaler struct {
	metricType  v2.MetricTargetType
	metadata    rocketmqMetadata
	pullConsumer rocketmq.PullConsumer
	admin       admin.Admin
	logger      logr.Logger
	mu          sync.Mutex
	closed      bool
}

type rocketmqMetadata struct {
	// NameServer is the address of the RocketMQ name server
	// Format: "host1:port1;host2:port2"
	NameServers string `keda:"name=nameServers,order=triggerMetadata;resolvedEnv"`

	// Topic to consume from
	Topic string `keda:"name=topic,order=triggerMetadata;resolvedEnv"`

	// ConsumerGroup for the consumer
	ConsumerGroup string `keda:"name=consumerGroup,order=triggerMetadata;resolvedEnv"`

	// AccessKey for authentication (optional)
	AccessKey string `keda:"name=accessKey,order=triggerMetadata;authParams,optional"`

	// SecretKey for authentication (optional)
	SecretKey string `keda:"name=secretKey,order=triggerMetadata;authParams,optional"`

	// Namespace for RocketMQ 5.x (optional)
	Namespace string `keda:"name=namespace,order=triggerMetadata,optional"`

	// Credentials for authentication (optional)
	Credentials string `keda:"name=credentials,order=triggerMetadata;authParams,optional"`

	// LagThreshold for scaling up
	LagThreshold int64 `keda:"name=lagThreshold,order=triggerMetadata,default=10"`

	// ActivationLagThreshold for scaling to zero
	ActivationLagThreshold int64 `keda:"name=activationLagThreshold,order=triggerMetadata,default=0"`

	// TriggerIndex for metric naming
	triggerIndex int
}

const (
	rocketmqMetricName        = "rocketmq_lag"
	defaultLagThreshold       = 10
	defaultActivationLagThreshold = 0
	rocketmqScalerName        = "rocketmq"
)

var (
	ErrInvalidLagThreshold = errors.New("lagThreshold must be a positive number")
	ErrInvalidActivationLagThreshold = errors.New("activationLagThreshold must be a non-negative number")
)

// NewRocketmqScaler creates a new rocketmqScaler
func NewRocketmqScaler(ctx context.Context, config *scalersconfig.ScalerConfig) (Scaler, error) {
	metricType, err := GetMetricTargetType(config)
	if err != nil {
		return nil, fmt.Errorf("error getting scaler metric type: %w", err)
	}

	logger := InitializeLogger(config, rocketmqScalerName)

	metadata, err := parseRocketmqMetadata(config, logger)
	if err != nil {
		return nil, fmt.Errorf("error parsing rocketmq metadata: %w", err)
	}

	pullConsumer, adminClient, err := getRocketmqClients(ctx, metadata)
	if err != nil {
		return nil, fmt.Errorf("error creating rocketmq clients: %w", err)
	}

	s := &rocketmqScaler{
		pullConsumer: pullConsumer,
		admin:        adminClient,
		metricType:   metricType,
		metadata:     metadata,
		logger:       logger,
	}

	// Start a background goroutine to periodically check connection health
	go s.healthCheck(ctx)

	return s, nil
}

func parseRocketmqMetadata(config *scalersconfig.ScalerConfig, logger logr.Logger) (rocketmqMetadata, error) {
	meta := rocketmqMetadata{}
	if err := config.TypedConfig(&meta); err != nil {
		return meta, fmt.Errorf("error parsing rocketmq metadata: %w", err)
	}

	// Validate required fields
	if meta.NameServers == "" {
		return meta, errors.New("nameServers is required")
	}
	if meta.Topic == "" {
		return meta, errors.New("topic is required")
	}
	if meta.ConsumerGroup == "" {
		return meta, errors.New("consumerGroup is required")
	}

	if meta.LagThreshold <= 0 {
		return meta, errors.New("lagThreshold must be a positive number")
	}
	if meta.ActivationLagThreshold < 0 {
		return meta, errors.New("activationLagThreshold must be a non-negative number")
	}

	// Parse name servers (semicolon separated)
	servers := strings.Split(meta.NameServers, ";")
	for i := range servers {
		servers[i] = strings.TrimSpace(servers[i])
	}
	meta.NameServers = strings.Join(servers, ";")

	meta.triggerIndex = config.TriggerIndex

	return meta, nil
}

func getRocketmqClients(ctx context.Context, metadata rocketmqMetadata) (rocketmq.PullConsumer, admin.Admin, error) {
	// Create nameserver address
	namesrvAddr, err := primitive.NewNamesrvAddr(metadata.NameServers)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid nameserver address: %w", err)
	}

	// Create pull consumer for lag calculation
	pullConsumer, err := rocketmq.NewPullConsumer(
		consumer.WithGroupName(metadata.ConsumerGroup),
		consumer.WithNameServer(namesrvAddr),
		consumer.WithCredentials(primitive.Credentials{
			AccessKey: metadata.AccessKey,
			SecretKey: metadata.SecretKey,
		}),
		consumer.WithNamespace(metadata.Namespace),
		consumer.WithCredentials(primitive.Credentials{
			AccessKey: metadata.AccessKey,
			SecretKey: metadata.SecretKey,
		}),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("error creating pull consumer: %w", err)
	}

	err = pullConsumer.Subscribe(metadata.Topic, consumer.MessageSelector{})
	if err != nil {
		return nil, nil, fmt.Errorf("error subscribing to topic: %w", err)
	}

	err = pullConsumer.Start()
	if err != nil {
		return nil, nil, fmt.Errorf("error starting pull consumer: %w", err)
	}

	// Create admin client for getting queue info
	adminClient, err := admin.NewAdmin(
		admin.WithResolver(primitive.NewPassthroughResolver(strings.Split(metadata.NameServers, ";"))),
		admin.WithCredentials(primitive.Credentials{
			AccessKey: metadata.AccessKey,
			SecretKey: metadata.SecretKey,
		}),
		admin.WithNamespace(metadata.Namespace),
	)
	if err != nil {
		pullConsumer.Shutdown()
		return nil, nil, fmt.Errorf("error creating admin client: %w", err)
	}

	return pullConsumer, adminClient, nil
}

func (s *rocketmqScaler) GetMetricsAndActivity(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return []external_metrics.ExternalMetricValue{}, false, fmt.Errorf("scaler is closed")
	}
	s.mu.Unlock()

	totalLag := int64(0)
	active := false

	// Get message queues for the topic using admin client
	ctxWithTimeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	queues, err := s.admin.FetchPublishMessageQueues(ctxWithTimeout, s.metadata.Topic)
	if err != nil {
		s.logger.Error(err, "Failed to get message queues for topic")
		return []external_metrics.ExternalMetricValue{}, false, fmt.Errorf("failed to get message queues: %w", err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex

	// Group queues by broker
	queuesByBroker := make(map[string][]*primitive.MessageQueue)
	for _, q := range queues {
		queuesByBroker[q.BrokerName] = append(queuesByBroker[q.BrokerName], q)
	}

	for brokerName, brokerQueues := range queuesByBroker {
		wg.Add(1)
		go func(broker string, brokerQueues []*primitive.MessageQueue) {
			defer wg.Done()

			// Get consumer lag for each queue
			for _, q := range brokerQueues {
				lag, err := s.getLagForQueue(ctx, q.BrokerName, q.Topic, int32(q.QueueId))
				if err != nil {
					s.logger.Error(err, "Failed to get lag for queue", "broker", q.BrokerName, "queue", q.QueueId)
					continue
				}

				mu.Lock()
				totalLag += lag
				if lag > s.metadata.LagThreshold {
					active = true
				}
				mu.Unlock()
			}
		}(brokerName, brokerQueues)
	}

	wg.Wait()

	metric := GenerateMetricInMili(metricName, float64(totalLag))
	return []external_metrics.ExternalMetricValue{metric}, active, nil
}

func (s *rocketmqScaler) getLagForQueue(ctx context.Context, brokerName, topic string, queueId int32) (int64, error) {
	// Create a message queue for the specific queue
	mq := primitive.MessageQueue{
		Topic:      s.metadata.Topic,
		BrokerName: brokerName,
		QueueId:    int(queueId),
	}

	// Pull one message to get the min/max offsets for this queue
	// We use offset -1 to get the min/max without consuming messages
	pullResult, err := s.pullConsumer.PullFrom(ctx, &mq, -1, 1)
	if err != nil {
		// If pull fails, try to get current offset from consumer
		_, offsetErr := s.pullConsumer.CurrentOffset(&primitive.MessageQueue{
			Topic:      s.metadata.Topic,
			BrokerName: brokerName,
			QueueId:    int(queueId),
		})
		if offsetErr != nil {
			return 0, fmt.Errorf("failed to get offset: %w", offsetErr)
		}
		// If we can't get max offset, return 0 lag
		return 0, nil
	}

	if pullResult == nil {
		return 0, nil
	}

	// Calculate lag = maxOffset - currentOffset
	// The pull result contains MinOffset and MaxOffset for the queue
	minOffset := pullResult.MinOffset
	maxOffset := pullResult.MaxOffset

	// Get current consumer offset for this queue
	currentOffset, err := s.pullConsumer.CurrentOffset(&primitive.MessageQueue{
		Topic:      s.metadata.Topic,
		BrokerName: brokerName,
		QueueId:    int(queueId),
	})
	if err != nil {
		// If we can't get current offset, estimate lag from pull result
		if maxOffset > minOffset {
			return maxOffset - minOffset, nil
		}
		return 0, nil
	}

	// Calculate lag = maxOffset - currentOffset
	lag := maxOffset - currentOffset
	if lag < 0 {
		lag = 0
	}
	return lag, nil
}

func (s *rocketmqScaler) GetMetricSpecForScaling(ctx context.Context) []v2.MetricSpec {
	metricName := GenerateMetricNameWithIndex(s.metadata.triggerIndex, rocketmqMetricName)
	target := GetMetricTarget(s.metricType, s.metadata.LagThreshold)

	externalMetric := &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{
			Name: metricName,
		},
		Target: target,
	}

	return []v2.MetricSpec{
		{
			Type:       v2.ExternalMetricSourceType,
			External:   externalMetric,
		},
	}
}

func (s *rocketmqScaler) healthCheck(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()

			// Check if pull consumer is still running
			_, err := s.pullConsumer.CurrentOffset(&primitive.MessageQueue{
				Topic:      s.metadata.Topic,
				BrokerName: "", // Will use default
				QueueId:    0,
			})
			if err != nil {
				s.logger.Error(err, "Health check failed, attempting to reconnect")
				s.reconnect()
			}
		}
	}
}

func (s *rocketmqScaler) reconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return
	}

	// Shutdown existing connections
	if s.pullConsumer != nil {
		s.pullConsumer.Shutdown()
	}
	if s.admin != nil {
		s.admin.Close()
	}

	// Recreate clients
	pullConsumer, adminClient, err := getRocketmqClients(context.Background(), s.metadata)
	if err != nil {
		s.logger.Error(err, "Failed to reconnect to RocketMQ")
		return
	}

	s.pullConsumer = pullConsumer
	s.admin = adminClient
}

func (s *rocketmqScaler) Close(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true

	var errs []error
	if s.pullConsumer != nil {
		if err := s.pullConsumer.Shutdown(); err != nil {
			errs = append(errs, fmt.Errorf("error shutting down pull consumer: %w", err))
		}
	}
	if s.admin != nil {
		if err := s.admin.Close(); err != nil {
			errs = append(errs, fmt.Errorf("error closing admin client: %w", err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("errors during close: %v", errs)
	}
	return nil
}