package scalers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/go-logr/logr"
	v2 "k8s.io/api/autoscaling/v2"
	"k8s.io/metrics/pkg/apis/external_metrics"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	kedautil "github.com/kedacore/keda/v2/pkg/util"
)

const (
	defaultNodecodeAPIURL     = "https://api.nodecode.ai/v1"
	defaultTargetRequestsLeft = 1000
)

type nodecodeScaler struct {
	metricType v2.MetricTargetType
	metadata   *nodecodeMetadata
	httpClient *http.Client
	logger     logr.Logger
}

type nodecodeMetadata struct {
	APIKey                 string `keda:"name=apiKey,                 order=authParams;triggerMetadata"`
	NodecodeAPIURL         string `keda:"name=nodecodeAPIURL,         order=authParams;triggerMetadata, default=https://api.nodecode.ai/v1"`
	TargetRequestsLeft     int64  `keda:"name=targetRequestsLeft,     order=triggerMetadata, default=1000"`
	ActivationRequestsLeft int64  `keda:"name=activationRequestsLeft, order=triggerMetadata, default=0"`
	UnsafeSsl              bool   `keda:"name=unsafeSsl,              order=triggerMetadata, default=false"`

	triggerIndex int
}

func (m *nodecodeMetadata) Validate() error {
	if m.APIKey == "" {
		return fmt.Errorf("apiKey must be given, either in the trigger metadata or in a TriggerAuthentication")
	}
	if m.TargetRequestsLeft <= 0 {
		return fmt.Errorf("targetRequestsLeft must be greater than zero, got %d", m.TargetRequestsLeft)
	}
	if m.ActivationRequestsLeft < 0 {
		return fmt.Errorf("activationRequestsLeft must not be negative, got %d", m.ActivationRequestsLeft)
	}
	return nil
}

// nodecodeUsage is the part of GET /v1/usage this scaler reads. plan is null for an
// account that has no plan (it pays by API credit, or it is unlimited).
type nodecodeUsage struct {
	Object string          `json:"object"`
	Pays   string          `json:"pays"`
	Plan   *nodecodePlan   `json:"plan"`
	Error  *nodecodeAPIErr `json:"error"`
}

type nodecodePlan struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Left     int64  `json:"left"`
	Requests int64  `json:"requests"`
	Threads  int64  `json:"threads"`
	Running  int64  `json:"running"`
	EndsAt   string `json:"ends_at"`
}

type nodecodeAPIErr struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func NewNodecodeScaler(config *scalersconfig.ScalerConfig) (Scaler, error) {
	metricType, err := GetMetricTargetType(config)
	if err != nil {
		return nil, fmt.Errorf("error getting scaler metric type: %w", err)
	}

	meta, err := parseNodecodeMetadata(config)
	if err != nil {
		return nil, fmt.Errorf("error parsing nodecode metadata: %w", err)
	}

	httpClient := kedautil.CreateHTTPClient(config.GlobalHTTPTimeout, meta.UnsafeSsl)

	return &nodecodeScaler{
		metricType: metricType,
		metadata:   meta,
		httpClient: httpClient,
		logger:     InitializeLogger(config, "nodecode_scaler"),
	}, nil
}

func parseNodecodeMetadata(config *scalersconfig.ScalerConfig) (*nodecodeMetadata, error) {
	meta := &nodecodeMetadata{triggerIndex: config.TriggerIndex}

	if err := config.TypedConfig(meta); err != nil {
		return nil, fmt.Errorf("error parsing nodecode metadata: %w", err)
	}

	meta.NodecodeAPIURL = strings.TrimSuffix(meta.NodecodeAPIURL, "/")

	return meta, nil
}

func (s *nodecodeScaler) Close(context.Context) error {
	if s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
	return nil
}

func (s *nodecodeScaler) GetMetricSpecForScaling(context.Context) []v2.MetricSpec {
	externalMetric := &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{
			Name: GenerateMetricNameWithIndex(s.metadata.triggerIndex, kedautil.NormalizeString("nodecode")),
		},
		Target: GetMetricTarget(s.metricType, s.metadata.TargetRequestsLeft),
	}
	metricSpec := v2.MetricSpec{External: externalMetric, Type: externalMetricType}
	return []v2.MetricSpec{metricSpec}
}

// requestsLeft reads GET /v1/usage and returns the requests left on the account's plan.
func (s *nodecodeScaler) requestsLeft(ctx context.Context) (int64, error) {
	url := s.metadata.NodecodeAPIURL + "/usage"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+s.metadata.APIKey)
	req.Header.Set("Accept", "application/json")

	r, err := s.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() {
		if closeErr := r.Body.Close(); closeErr != nil {
			s.logger.Error(closeErr, "Failed to close response body")
		}
	}()

	b, err := io.ReadAll(r.Body)
	if err != nil {
		return 0, err
	}

	var usage nodecodeUsage
	if err := json.Unmarshal(b, &usage); err != nil {
		return 0, fmt.Errorf("the Nodecode API answered HTTP %d with a body that is not JSON: %w", r.StatusCode, err)
	}

	if r.StatusCode != http.StatusOK {
		if usage.Error != nil && usage.Error.Message != "" {
			return 0, fmt.Errorf("the Nodecode API returned HTTP %d: %s", r.StatusCode, usage.Error.Message)
		}
		return 0, fmt.Errorf("the Nodecode API returned HTTP %d", r.StatusCode)
	}

	if usage.Plan == nil {
		return 0, fmt.Errorf("the Nodecode account has no plan to read requests left from (it pays with %q)", usage.Pays)
	}

	return usage.Plan.Left, nil
}

func (s *nodecodeScaler) GetMetricsAndActivity(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
	left, err := s.requestsLeft(ctx)
	if err != nil {
		s.logger.Error(err, "error reading the Nodecode usage")
		return []external_metrics.ExternalMetricValue{}, false, err
	}

	metric := GenerateMetricInMili(metricName, float64(left))

	return []external_metrics.ExternalMetricValue{metric}, left > s.metadata.ActivationRequestsLeft, nil
}
