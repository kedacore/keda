package scalers

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-logr/logr"
	"github.com/oracle/oci-go-sdk/v65/common"
	ociqueue "github.com/oracle/oci-go-sdk/v65/queue"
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
func NewOCIQueueScaler(ctx context.Context, config *scalersconfig.ScalerConfig) (Scaler, error) {
	metricType, err := GetMetricTargetType(config)
	if err != nil {
		return nil, fmt.Errorf("error getting scaler metric type: %w", err)
	}

	logger := InitializeLogger(config, "oci_queue_scaler")

	meta, err := parseOCIQueueMetadata(config)
	if err != nil {
		return nil, fmt.Errorf("error parsing OCI queue metadata: %w", err)
	}

	client, err := newOCIQueueStatsClient(ctx, meta, config)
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

// ociQueueGetter abstracts the OCI Queue control plane call used to resolve the messages endpoint
type ociQueueGetter interface {
	GetQueue(ctx context.Context, request ociqueue.GetQueueRequest) (ociqueue.GetQueueResponse, error)
}

// ociQueueSDKClient implements ociQueueStatsClient on top of the OCI SDK
type ociQueueSDKClient struct {
	client     ociqueue.QueueClient
	httpClient *http.Client
}

// newOCIQueueStatsClient creates the OCI Queue data plane client
func newOCIQueueStatsClient(ctx context.Context, meta *ociQueueMetadata, config *scalersconfig.ScalerConfig) (ociQueueStatsClient, error) {
	provider, err := ociutils.GetConfigurationProvider(meta.Region, config.PodIdentity, meta.CredentialsMetadata)
	if err != nil {
		return nil, err
	}

	httpClient := kedautil.CreateHTTPClient(config.GlobalHTTPTimeout, false)

	endpoint := meta.MessagesEndpoint
	if endpoint == "" {
		adminClient, err := ociqueue.NewQueueAdminClientWithConfigurationProvider(provider)
		if err != nil {
			return nil, fmt.Errorf("error creating OCI queue admin client: %w", err)
		}
		ociutils.ConfigureClient(&adminClient.BaseClient, httpClient)

		endpoint, err = resolveOCIQueueMessagesEndpoint(ctx, adminClient, meta.QueueID)
		if err != nil {
			httpClient.CloseIdleConnections()
			return nil, err
		}
	}

	client, err := newOCIQueueSDKClient(provider, endpoint, httpClient)
	if err != nil {
		httpClient.CloseIdleConnections()
		return nil, err
	}
	return client, nil
}

func newOCIQueueSDKClient(provider common.ConfigurationProvider, endpoint string, httpClient *http.Client) (*ociQueueSDKClient, error) {
	client, err := ociqueue.NewQueueClientWithConfigurationProvider(provider)
	if err != nil {
		return nil, fmt.Errorf("error creating OCI queue client: %w", err)
	}
	ociutils.ConfigureClient(&client.BaseClient, httpClient)
	// The data plane API must be called on the queue specific messages endpoint
	client.Host = endpoint

	return &ociQueueSDKClient{client: client, httpClient: httpClient}, nil
}

// resolveOCIQueueMessagesEndpoint looks up the messages endpoint of the queue through the control plane API
func resolveOCIQueueMessagesEndpoint(ctx context.Context, getter ociQueueGetter, queueID string) (string, error) {
	resp, err := getter.GetQueue(ctx, ociqueue.GetQueueRequest{QueueId: common.String(queueID)})
	if err != nil {
		return "", fmt.Errorf("error resolving messages endpoint of OCI queue %s: %w", queueID, err)
	}
	if resp.MessagesEndpoint == nil || *resp.MessagesEndpoint == "" {
		return "", fmt.Errorf("OCI queue %s has no messages endpoint", queueID)
	}
	return *resp.MessagesEndpoint, nil
}

func (c *ociQueueSDKClient) GetStats(ctx context.Context, queueID, channelID string) (ociQueueStats, error) {
	request := ociqueue.GetStatsRequest{QueueId: common.String(queueID)}
	if channelID != "" {
		request.ChannelId = common.String(channelID)
	}

	resp, err := c.client.GetStats(ctx, request)
	if err != nil {
		return ociQueueStats{}, err
	}
	if resp.Queue == nil {
		return ociQueueStats{}, fmt.Errorf("OCI queue %s stats response has no queue stats", queueID)
	}

	// Both counters are mandatory in the API. A missing counter must not be read as an empty
	// queue, as that would scale the workload in, so it is reported as an error instead.
	if resp.Queue.VisibleMessages == nil {
		return ociQueueStats{}, fmt.Errorf("OCI queue %s stats response has no visibleMessages", queueID)
	}
	if resp.Queue.InFlightMessages == nil {
		return ociQueueStats{}, fmt.Errorf("OCI queue %s stats response has no inFlightMessages", queueID)
	}

	return ociQueueStats{
		VisibleMessages:  *resp.Queue.VisibleMessages,
		InFlightMessages: *resp.Queue.InFlightMessages,
	}, nil
}

func (c *ociQueueSDKClient) Close() {
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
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

// getQueueLength returns the number of visible messages, plus in-flight messages when includeInFlight is set
func (s *ociQueueScaler) getQueueLength(ctx context.Context) (int64, error) {
	stats, err := s.client.GetStats(ctx, s.metadata.QueueID, s.metadata.ChannelID)
	if err != nil {
		return -1, err
	}

	queueLength := stats.VisibleMessages
	if s.metadata.IncludeInFlight {
		queueLength += stats.InFlightMessages
	}
	return queueLength, nil
}
