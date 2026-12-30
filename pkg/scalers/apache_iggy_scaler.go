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

package scalers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/apache/iggy/foreign/go/client/tcp"
	iggcon "github.com/apache/iggy/foreign/go/contracts"
	ierror "github.com/apache/iggy/foreign/go/errors"
	"github.com/go-logr/logr"
	v2 "k8s.io/api/autoscaling/v2"
	"k8s.io/metrics/pkg/apis/external_metrics"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	kedautil "github.com/kedacore/keda/v2/pkg/util"
)

const (
	apacheIggyMetricType            = "External"
	apacheIggyDefaultRequestTimeout = 3 * time.Second
)

type apacheIggyScaler struct {
	metricType     v2.MetricTargetType
	metadata       *apacheIggyMetadata
	client         iggcon.Client
	logger         logr.Logger
	streamID       iggcon.Identifier
	topicID        iggcon.Identifier
	consumer       iggcon.Consumer
	requestTimeout time.Duration
	// caFile holds the CA certificate on disk, because the SDK only takes a path
	// and reads it again on every reconnect. Empty when no CA is configured.
	caFile string

	// previousOffsetsMu guards previousOffsets: the polling loop and the metrics
	// server can query the same scaler at the same time.
	previousOffsetsMu sync.Mutex
	previousOffsets   map[uint32]int64
}

type apacheIggyMetadata struct {
	ServerAddress                      string `keda:"name=serverAddress,          order=triggerMetadata;authParams;resolvedEnv"`
	StreamID                           string `keda:"name=streamId,               order=triggerMetadata"`
	TopicID                            string `keda:"name=topicId,                order=triggerMetadata"`
	ConsumerGroupID                    string `keda:"name=consumerGroupId,        order=triggerMetadata"`
	LagThreshold                       int64  `keda:"name=lagThreshold,           order=triggerMetadata, default=10"`
	ActivationLagThreshold             int64  `keda:"name=activationLagThreshold, order=triggerMetadata, default=0"`
	PartitionLimitation                []int  `keda:"name=partitionLimitation,      order=triggerMetadata, optional, range"`
	LimitToPartitionsWithLag           bool   `keda:"name=limitToPartitionsWithLag, order=triggerMetadata, optional"`
	ExcludePersistentLag               bool   `keda:"name=excludePersistentLag,     order=triggerMetadata, optional"`
	ScaleToZeroOnInvalidOffset         bool   `keda:"name=scaleToZeroOnInvalidOffset,         order=triggerMetadata, optional"`
	AllowIdleConsumers                 bool   `keda:"name=allowIdleConsumers,                 order=triggerMetadata, optional"`
	EnsureEvenDistributionOfPartitions bool   `keda:"name=ensureEvenDistributionOfPartitions, order=triggerMetadata, optional"`

	// Auth - username/password
	Username string `keda:"name=username, order=authParams;resolvedEnv, optional"`
	Password string `keda:"name=password, order=authParams;resolvedEnv, optional"`

	// Auth - Personal Access Token
	AccessToken string `keda:"name=accessToken, order=authParams;resolvedEnv, optional"`

	// TLS
	TLS       string `keda:"name=tls,       order=triggerMetadata;authParams, enum=enable;disable, default=disable"`
	UnsafeSsl bool   `keda:"name=unsafeSsl, order=triggerMetadata, default=false"`
	CA        string `keda:"name=ca,        order=authParams, optional"`

	TriggerIndex int
}

func (m *apacheIggyMetadata) Validate() error {
	if m.LagThreshold <= 0 {
		return fmt.Errorf("lagThreshold must be a positive number")
	}
	if m.ActivationLagThreshold < 0 {
		return fmt.Errorf("activationLagThreshold must be a positive number or zero")
	}
	if m.AllowIdleConsumers && m.LimitToPartitionsWithLag {
		return fmt.Errorf("allowIdleConsumers and limitToPartitionsWithLag cannot be set simultaneously")
	}
	if m.LimitToPartitionsWithLag && m.EnsureEvenDistributionOfPartitions {
		return fmt.Errorf("limitToPartitionsWithLag and ensureEvenDistributionOfPartitions cannot be set simultaneously")
	}

	for _, partitionID := range m.PartitionLimitation {
		if partitionID < 0 {
			return fmt.Errorf("partitionLimitation values must be >= 0, got %d", partitionID)
		}
	}

	// Without this check the credentials would be sent in plain text although the
	// user configured certificates.
	if m.TLS != tlsEnable && (m.CA != "" || m.UnsafeSsl) {
		return fmt.Errorf("ca and unsafeSsl require tls to be set to enable")
	}

	hasUserPass := m.Username != "" || m.Password != ""
	hasPAT := m.AccessToken != ""

	if hasUserPass && hasPAT {
		return fmt.Errorf("username/password and accessToken are mutually exclusive")
	}
	if !hasUserPass && !hasPAT {
		return fmt.Errorf("one of username/password or accessToken must be provided")
	}
	if hasUserPass && (m.Username == "" || m.Password == "") {
		return fmt.Errorf("both username and password must be provided together")
	}

	return nil
}

func parseApacheIggyMetadata(config *scalersconfig.ScalerConfig) (*apacheIggyMetadata, error) {
	meta := &apacheIggyMetadata{TriggerIndex: config.TriggerIndex}
	if err := config.TypedConfig(meta); err != nil {
		return nil, err
	}
	return meta, nil
}

// NewApacheIggyScaler creates a new Apache Iggy scaler.
func NewApacheIggyScaler(ctx context.Context, config *scalersconfig.ScalerConfig) (Scaler, error) {
	s := &apacheIggyScaler{
		previousOffsets: make(map[uint32]int64),
		requestTimeout:  config.GlobalHTTPTimeout,
	}
	if s.requestTimeout <= 0 {
		s.requestTimeout = apacheIggyDefaultRequestTimeout
	}

	metricType, err := GetMetricTargetType(config)
	if err != nil {
		return nil, fmt.Errorf("error getting scaler metric type: %w", err)
	}
	s.metricType = metricType
	s.logger = InitializeLogger(config, "apache_iggy_scaler")

	meta, err := parseApacheIggyMetadata(config)
	if err != nil {
		return nil, fmt.Errorf("error parsing apache iggy metadata: %w", err)
	}
	s.metadata = meta

	// Cache identifiers: these are immutable value types derived from constant metadata
	streamID, err := newIggyIdentifier(meta.StreamID)
	if err != nil {
		return nil, fmt.Errorf("error creating stream identifier: %w", err)
	}
	s.streamID = streamID

	topicID, err := newIggyIdentifier(meta.TopicID)
	if err != nil {
		return nil, fmt.Errorf("error creating topic identifier: %w", err)
	}
	s.topicID = topicID

	groupID, err := newIggyIdentifier(meta.ConsumerGroupID)
	if err != nil {
		return nil, fmt.Errorf("error creating consumer group identifier: %w", err)
	}
	s.consumer = iggcon.NewGroupConsumer(groupID)

	if err := s.connect(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// newIggyIdentifier builds an Iggy identifier from a metadata value, treating a
// fully-numeric value as a numeric resource ID and anything else as a resource
// name, matching the SDK's "unique ID or name" contract. A resource literally
// named with a pure-number string can therefore only be addressed by its ID.
func newIggyIdentifier(value string) (iggcon.Identifier, error) {
	if n, err := strconv.ParseUint(value, 10, 32); err == nil {
		return iggcon.NewIdentifier(uint32(n))
	}
	return iggcon.NewIdentifier(value)
}

// connect opens an authenticated client. The SDK reconnects and signs in again on
// its own after that, and KEDA rebuilds the scaler when a request still fails.
func (s *apacheIggyScaler) connect(ctx context.Context) error {
	credentials := tcp.NewUsernamePasswordCredentials(s.metadata.Username, s.metadata.Password)
	if s.metadata.AccessToken != "" {
		credentials = tcp.NewPersonalAccessTokenCredentials(s.metadata.AccessToken)
	}
	options := []tcp.Option{
		tcp.WithServerAddress(s.metadata.ServerAddress),
		tcp.WithAutoLogin(credentials),
	}

	if s.metadata.TLS == tlsEnable {
		tlsOptions := []tcp.TLSOption{tcp.WithTLSValidateCertificate(!s.metadata.UnsafeSsl)}
		if s.metadata.CA != "" {
			caFile, err := writeIggyCAFile(s.metadata.CA)
			if err != nil {
				return err
			}
			s.caFile = caFile
			tlsOptions = append(tlsOptions, tcp.WithTLSCAFile(caFile))
		}
		options = append(options, tcp.WithTLS(tlsOptions...))
	}

	client := tcp.NewIggyTcpClient(nil, options...)
	connectCtx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()
	if err := client.Connect(connectCtx); err != nil {
		_ = client.Close()
		s.removeCAFile()
		return fmt.Errorf("error connecting to iggy: %w", err)
	}
	s.client = client
	return nil
}

func writeIggyCAFile(ca string) (string, error) {
	dir := filepath.Join(os.TempDir(), "iggy")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("error creating temporary directory %s, a writable emptyDir must be mounted there when running in a container: %w", dir, err)
	}
	file, err := os.CreateTemp(dir, "ca-*.pem")
	if err != nil {
		return "", fmt.Errorf("error creating iggy CA file: %w", err)
	}
	_, writeErr := file.WriteString(ca)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(file.Name())
		return "", fmt.Errorf("error writing iggy CA file: %w", err)
	}
	return file.Name(), nil
}

func (s *apacheIggyScaler) removeCAFile() {
	if s.caFile == "" {
		return
	}
	if err := os.Remove(s.caFile); err != nil {
		s.logger.Error(err, "error removing iggy CA file")
	}
	s.caFile = ""
}

func (s *apacheIggyScaler) GetMetricSpecForScaling(_ context.Context) []v2.MetricSpec {
	externalMetric := &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{
			Name: GenerateMetricNameWithIndex(s.metadata.TriggerIndex, kedautil.NormalizeString(fmt.Sprintf("iggy-%s-%s-%s", s.metadata.StreamID, s.metadata.TopicID, s.metadata.ConsumerGroupID))),
		},
		Target: GetMetricTarget(s.metricType, s.metadata.LagThreshold),
	}
	metricSpec := v2.MetricSpec{External: externalMetric, Type: apacheIggyMetricType}
	return []v2.MetricSpec{metricSpec}
}

func (s *apacheIggyScaler) GetMetricsAndActivity(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
	topic, err := s.getTopic(ctx)
	if err != nil {
		return []external_metrics.ExternalMetricValue{}, false, err
	}

	partitionLags := make([]int64, 0, len(topic.Partitions))
	partitionLagsWithPersistent := make([]int64, 0, len(topic.Partitions))

	for _, partition := range topic.Partitions {
		if len(s.metadata.PartitionLimitation) > 0 && !slices.Contains(s.metadata.PartitionLimitation, int(partition.Id)) {
			continue
		}
		lag, lagWithPersistent, err := s.getPartitionLag(ctx, partition)
		if err != nil {
			return []external_metrics.ExternalMetricValue{}, false, err
		}
		partitionLags = append(partitionLags, lag)
		partitionLagsWithPersistent = append(partitionLagsWithPersistent, lagWithPersistent)
	}

	totalLag, totalLagWithPersistent := calculateIggyLag(partitionLags, partitionLagsWithPersistent, s.metadata.LagThreshold, s.metadata.AllowIdleConsumers, s.metadata.LimitToPartitionsWithLag, s.metadata.EnsureEvenDistributionOfPartitions)
	isActive := totalLagWithPersistent > s.metadata.ActivationLagThreshold

	s.logger.V(1).Info("Found iggy consumer group lag",
		"stream", s.metadata.StreamID,
		"topic", s.metadata.TopicID,
		"consumerGroup", s.metadata.ConsumerGroupID,
		"totalLag", totalLag,
		"totalLagWithPersistent", totalLagWithPersistent,
		"partitionCount", len(topic.Partitions))

	metric := GenerateMetricInMili(metricName, float64(totalLag))
	return []external_metrics.ExternalMetricValue{metric}, isActive, nil
}

func (s *apacheIggyScaler) Close(ctx context.Context) error {
	if s.client != nil {
		logoutCtx, cancel := context.WithTimeout(ctx, s.requestTimeout)
		defer cancel()
		if err := s.client.LogoutUser(logoutCtx); err != nil {
			s.logger.V(1).Info("Error logging out from iggy", "error", err)
		}
		if err := s.client.Close(); err != nil {
			s.logger.V(1).Info("Error closing iggy client", "error", err)
		}
	}
	s.removeCAFile()
	return nil
}

func (s *apacheIggyScaler) getTopic(ctx context.Context) (*iggcon.TopicDetails, error) {
	requestCtx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()
	topic, err := s.client.GetTopic(requestCtx, s.streamID, s.topicID)
	if err != nil {
		return nil, fmt.Errorf("error getting topic: %w", err)
	}
	return topic, nil
}

// getPartitionLag returns the lag used for scaling, which leaves out persistent lag
// when excludePersistentLag is set, and the full lag used for activation.
func (s *apacheIggyScaler) getPartitionLag(ctx context.Context, partition iggcon.PartitionContract) (int64, int64, error) {
	requestCtx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()
	partitionID := partition.Id
	offset, err := s.client.GetConsumerOffset(requestCtx, s.consumer, s.streamID, s.topicID, &partitionID)
	if err != nil && !errors.Is(err, ierror.ErrConsumerOffsetNotFound) {
		return 0, 0, fmt.Errorf("error fetching consumer offset for partition %d: %w", partitionID, err)
	}

	// The SDK reports a group without a committed offset as a nil offset and no error.
	if err != nil || offset == nil {
		s.logger.V(1).Info("No committed offset for partition", "partition", partitionID)
		lag := int64(1)
		if s.metadata.ScaleToZeroOnInvalidOffset {
			// Not CurrentOffset: that is 0 for an empty partition and also for one
			// that holds a single message.
			lag = int64(partition.MessagesCount)
		}
		return lag, lag, nil
	}

	storedOffset := int64(offset.StoredOffset)
	lag := max(int64(offset.CurrentOffset)-storedOffset, 0)
	if s.metadata.ExcludePersistentLag && s.isOffsetUnchanged(partitionID, storedOffset) {
		return 0, lag, nil
	}
	return lag, lag, nil
}

// isOffsetUnchanged records the stored offset and reports whether it is the same as
// in the previous poll.
func (s *apacheIggyScaler) isOffsetUnchanged(partitionID uint32, storedOffset int64) bool {
	s.previousOffsetsMu.Lock()
	defer s.previousOffsetsMu.Unlock()
	previousOffset, found := s.previousOffsets[partitionID]
	s.previousOffsets[partitionID] = storedOffset
	return found && previousOffset == storedOffset
}

// calculateIggyLag computes total lag from per-partition lags.
// partitionLags may exclude persistent lag; partitionLagsWithPersistent always includes all lag.
// Returns (totalLag, totalLagWithPersistent) where totalLag is capped for scaling.
func calculateIggyLag(partitionLags, partitionLagsWithPersistent []int64, lagThreshold int64, allowIdleConsumers, limitToPartitionsWithLag, ensureEvenDistribution bool) (int64, int64) {
	var totalLag int64
	var partitionsWithLag int64
	for _, lag := range partitionLags {
		if lag > 0 {
			totalLag += lag
			partitionsWithLag++
		}
	}

	var totalLagWithPersistent int64
	for _, lag := range partitionLagsWithPersistent {
		if lag > 0 {
			totalLagWithPersistent += lag
		}
	}

	totalPartitions := int64(len(partitionLags))

	if !allowIdleConsumers || limitToPartitionsWithLag || ensureEvenDistribution {
		upperBound := totalPartitions

		// Without lag the smallest factor is still 1, which would report lag that is not there.
		if ensureEvenDistribution && totalLag > 0 {
			nextFactor := getNextFactorThatBalancesConsumersToTopicPartitions(totalLag, totalPartitions, lagThreshold)
			totalLag = nextFactor * lagThreshold
		}

		if limitToPartitionsWithLag {
			upperBound = partitionsWithLag
		}

		// >= because the HPA rounds the replica count up and this division rounds down.
		if lagThreshold > 0 && upperBound > 0 && (totalLag/lagThreshold) >= upperBound {
			totalLag = upperBound * lagThreshold
		}
	}

	return totalLag, totalLagWithPersistent
}
