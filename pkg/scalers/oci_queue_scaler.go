package scalers

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	v2 "k8s.io/api/autoscaling/v2"
	"k8s.io/metrics/pkg/apis/external_metrics"

	ociutils "github.com/kedacore/keda/v2/pkg/scalers/oci"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	kedautil "github.com/kedacore/keda/v2/pkg/util"
)

type ociQueueScaler struct {
	metricType v2.MetricTargetType
	metadata   *ociQueueMetadata
	client     ociQueueStatsClient
	logger     logr.Logger
}

type ociQueueMetadata struct {
	QueueID               string `keda:"name=queueId,               order=triggerMetadata"`
	Region                string `keda:"name=region,                order=triggerMetadata;authParams"`
	MessagesEndpoint      string `keda:"name=messagesEndpoint,      order=triggerMetadata, optional"`
	ChannelID             string `keda:"name=channelId,             order=triggerMetadata, optional"`
	QueueLength           int64  `keda:"name=queueLength,           order=triggerMetadata, default=5"`
	ActivationQueueLength int64  `keda:"name=activationQueueLength, order=triggerMetadata, default=0"`
	IncludeInFlight       bool   `keda:"name=includeInFlight,       order=triggerMetadata, default=false"`

	ociutils.CredentialsMetadata `keda:"optional"`

	triggerIndex int
}

// Validate implements scalersconfig.CustomValidator
func (m *ociQueueMetadata) Validate() error {
	if m.QueueLength <= 0 {
		return errors.New("queueLength must be greater than 0")
	}
	if m.ActivationQueueLength < 0 {
		return errors.New("activationQueueLength must be greater than or equal to 0")
	}
	return nil
}

// ociQueueStats is the subset of the OCI Queue GetStats response the scaler needs
type ociQueueStats struct {
	VisibleMessages  int64
	InFlightMessages int64
}

// ociQueueStatsClient abstracts the OCI Queue data plane client so it can be mocked in tests
type ociQueueStatsClient interface {
	GetStats(ctx context.Context, queueID, channelID string) (ociQueueStats, error)
	Close()
}

// NewOCIQueueScaler creates a new ociQueueScaler
func NewOCIQueueScaler(_ context.Context, config *scalersconfig.ScalerConfig) (Scaler, error) {
	metricType, err := GetMetricTargetType(config)
	if err != nil {
		return nil, fmt.Errorf("error getting scaler metric type: %w", err)
	}

	logger := InitializeLogger(config, "oci_queue_scaler")

	meta, err := parseOCIQueueMetadata(config)
	if err != nil {
		return nil, fmt.Errorf("error parsing OCI queue metadata: %w", err)
	}

	client, err := newOCIQueueStatsClient(meta)
	if err != nil {
		return nil, fmt.Errorf("error creating OCI queue client: %w", err)
	}

	return &ociQueueScaler{
		metricType: metricType,
		metadata:   meta,
		client:     client,
		logger:     logger,
	}, nil
}

func parseOCIQueueMetadata(config *scalersconfig.ScalerConfig) (*ociQueueMetadata, error) {
	meta := &ociQueueMetadata{}
	if err := config.TypedConfig(meta); err != nil {
		return nil, err
	}
	meta.triggerIndex = config.TriggerIndex
	return meta, nil
}

// newOCIQueueStatsClient creates the OCI Queue data plane client
func newOCIQueueStatsClient(_ *ociQueueMetadata) (ociQueueStatsClient, error) {
	// TODO: authenticate (API key) and resolve the messages endpoint
	return nil, errors.New("not implemented")
}

func (s *ociQueueScaler) Close(context.Context) error {
	if s.client != nil {
		s.client.Close()
	}
	return nil
}

func (s *ociQueueScaler) GetMetricSpecForScaling(context.Context) []v2.MetricSpec {
	name := fmt.Sprintf("oci-queue-%s", s.metadata.QueueID)
	if s.metadata.ChannelID != "" {
		name = fmt.Sprintf("%s-%s", name, s.metadata.ChannelID)
	}
	externalMetric := &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{
			Name: GenerateMetricNameWithIndex(s.metadata.triggerIndex, kedautil.NormalizeString(name)),
		},
		Target: GetMetricTarget(s.metricType, s.metadata.QueueLength),
	}
	metricSpec := v2.MetricSpec{External: externalMetric, Type: externalMetricType}
	return []v2.MetricSpec{metricSpec}
}

// GetMetricsAndActivity returns value for a supported metric and an error if there is a problem getting the metric
func (s *ociQueueScaler) GetMetricsAndActivity(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
	queueLength, err := s.getQueueLength(ctx)
	if err != nil {
		s.logger.Error(err, "Error getting OCI queue length", "queueId", s.metadata.QueueID)
		return []external_metrics.ExternalMetricValue{}, false, err
	}

	metric := GenerateMetricInMili(metricName, float64(queueLength))
	return []external_metrics.ExternalMetricValue{metric}, queueLength > s.metadata.ActivationQueueLength, nil
}

func (s *ociQueueScaler) getQueueLength(_ context.Context) (int64, error) {
	// TODO: call GetStats and compute visible (+ in-flight) messages
	return -1, errors.New("not implemented")
}
