package scalers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	url_pkg "net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/oauth2"
	v2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/metrics/pkg/apis/external_metrics"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/eventreason"
	"github.com/kedacore/keda/v2/pkg/metricscollector"
	"github.com/kedacore/keda/v2/pkg/scalers/authentication"
	"github.com/kedacore/keda/v2/pkg/scalers/aws"
	"github.com/kedacore/keda/v2/pkg/scalers/azure"
	"github.com/kedacore/keda/v2/pkg/scalers/gcp"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	kedautil "github.com/kedacore/keda/v2/pkg/util"
)

// gcpManagedPrometheusHost serves the Google Cloud Managed Service for Prometheus query API.
const gcpManagedPrometheusHost = "monitoring.googleapis.com"

type prometheusScaler struct {
	metricType         v2.MetricTargetType
	metadata           *prometheusMetadata
	httpClient         *http.Client
	logger             logr.Logger
	scalableObjectName string
	scalableObjectNS   string
	triggerName        string
	metricName         string
	resourceType       string
}

// IgnoreNullValues - sometimes should consider there is an error we can accept
// default value is true/t, to ignore the null value return from prometheus
// change to false/f if can not accept prometheus return null values
// https://github.com/kedacore/keda/issues/3065
type prometheusMetadata struct {
	triggerIndex int

	PrometheusAuth      *authentication.Config `keda:"optional"`
	ServerAddress       string                 `keda:"name=serverAddress,       order=triggerMetadata"`
	Query               string                 `keda:"name=query,               order=triggerMetadata"`
	QueryParameters     map[string]string      `keda:"name=queryParameters,     order=triggerMetadata,            optional"`
	Threshold           float64                `keda:"name=threshold,           order=triggerMetadata"`
	ActivationThreshold float64                `keda:"name=activationThreshold, order=triggerMetadata,            optional"`
	Namespace           string                 `keda:"name=namespace,           order=triggerMetadata,            optional"`
	CustomHeaders       map[string]string      `keda:"name=customHeaders,       order=triggerMetadata,            optional"`
	IgnoreNullValues    bool                   `keda:"name=ignoreNullValues,    order=triggerMetadata,            default=true"`
	UnsafeSSL           bool                   `keda:"name=unsafeSsl,           order=triggerMetadata,            optional"`
	AwsRegion           string                 `keda:"name=awsRegion,           order=triggerMetadata;authParams, optional"`
	Timeout             time.Duration          `keda:"name=timeout,             order=triggerMetadata,            optional"` // custom HTTP client timeout
	IdentityOwner       string                 `keda:"name=identityOwner,       order=triggerMetadata,            optional"`
}

type promQueryResult struct {
	Status string `json:"status"`

	Data struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric struct{} `json:"metric"`
			Value  []any    `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

// NewPrometheusScaler creates a new prometheusScaler
func NewPrometheusScaler(config *scalersconfig.ScalerConfig) (Scaler, error) {
	metricType, err := GetMetricTargetType(config)
	if err != nil {
		return nil, fmt.Errorf("error getting scaler metric type: %w", err)
	}

	logger := InitializeLogger(config, "prometheus_scaler")

	meta, err := parsePrometheusMetadata(config)
	if err != nil {
		return nil, fmt.Errorf("error parsing prometheus metadata: %w", err)
	}

	// handle HTTP client timeout
	httpClientTimeout := config.GlobalHTTPTimeout
	if meta.Timeout > 0 {
		httpClientTimeout = meta.Timeout
	}

	httpClient := kedautil.CreateHTTPClient(httpClientTimeout, meta.UnsafeSSL)
	if config.PodIdentity.Provider == kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount {
		// The OAuth2 transport authorizes every request, so a redirect would carry
		// the Google access token. Managed Prometheus does not redirect queries.
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}

	switch {
	case !meta.PrometheusAuth.Disabled():
		if meta.PrometheusAuth.CA != "" || meta.PrometheusAuth.EnabledTLS() {
			// create http.RoundTripper with auth settings from ScalerConfig
			transport, err := authentication.CreateHTTPRoundTripper(
				authentication.NetHTTP,
				meta.PrometheusAuth,
			)
			if err != nil {
				logger.V(1).Error(err, "init Prometheus client http transport")
				return nil, err
			}
			httpClient.Transport = transport
		}

		if meta.PrometheusAuth.EnabledOAuth() {
			if msg := meta.PrometheusAuth.InsecureOAuthWarning(); msg != "" {
				logger.Info(msg)
				if config.Recorder != nil {
					config.Recorder.Eventf(config.ScaledObject, nil, corev1.EventTypeWarning, eventreason.KEDAScalersInfo, eventreason.KEDAScalersInfo, "%s", msg)
				}
			}

			baseTransport := httpClient.Transport
			tokenSource := meta.PrometheusAuth.OAuthTokenSource(context.Background(), &http.Client{
				Timeout:   httpClientTimeout,
				Transport: baseTransport,
			})
			httpClient.Transport = &oauth2.Transport{Source: tokenSource, Base: baseTransport}
		}
	case config.PodIdentity.Provider == kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount:
		// The workload service account is the only credential source: never let
		// Azure or AWS transports replace or wrap the Google OAuth2 transport.
		gcpTransport, err := gcp.GetGCPOAuth2HTTPTransport(config, httpClient.Transport, gcp.GcpScopeMonitoringRead)
		if err != nil {
			return nil, err
		}
		httpClient.Transport = gcpTransport
	default:
		// could be the case of azure managed prometheus. Try and get the round-tripper.
		// If it's not the case of azure managed prometheus, we will get both transport and err as nil and proceed assuming no auth.
		azureTransport, err := azure.TryAndGetAzureManagedPrometheusHTTPRoundTripper(logger, config.PodIdentity, config.TriggerMetadata)
		if err != nil {
			logger.V(1).Error(err, "error while init Azure Managed Prometheus client http transport")
			return nil, err
		}

		// transport should not be nil if its a case of azure managed prometheus
		if azureTransport != nil {
			httpClient.Transport = azureTransport
		}

		gcpTransport, err := gcp.GetGCPOAuth2HTTPTransport(config, httpClient.Transport, gcp.GcpScopeMonitoringRead)
		if err != nil && !errors.Is(err, gcp.ErrGoogleApplicationCrendentialsNotFound) {
			logger.V(1).Error(err, "failed to get GCP client HTTP transport (either using Google application credentials or workload identity)")
			return nil, err
		}

		if err == nil && gcpTransport != nil {
			httpClient.Transport = gcpTransport
		}

		awsTransport, err := aws.NewSigV4RoundTripper(config, meta.AwsRegion)
		if err != nil {
			logger.V(1).Error(err, "failed to get AWS client HTTP transport")
			return nil, err
		}

		if awsTransport != nil {
			httpClient.Transport = awsTransport
		}
	}

	return &prometheusScaler{
		metricType:         metricType,
		metadata:           meta,
		httpClient:         httpClient,
		logger:             logger,
		scalableObjectName: config.ScalableObjectName,
		scalableObjectNS:   config.ScalableObjectNamespace,
		triggerName:        config.TriggerName,
		metricName:         GenerateMetricNameWithIndex(meta.triggerIndex, kedautil.NormalizeString("prometheus")),
		resourceType:       config.ScalableObjectType,
	}, nil
}

func parsePrometheusMetadata(config *scalersconfig.ScalerConfig) (meta *prometheusMetadata, err error) {
	meta = &prometheusMetadata{}
	if err := config.TypedConfig(meta); err != nil {
		return nil, fmt.Errorf("error parsing prometheus metadata: %w", err)
	}

	meta.triggerIndex = config.TriggerIndex
	err = checkAuthConfigWithPodIdentity(config, meta)
	if err != nil {
		return nil, err
	}
	if config.PodIdentity.Provider == kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount {
		if err := checkWorkloadServiceAccountEndpoint(meta); err != nil {
			return nil, err
		}
	}

	return meta, nil
}

func checkAuthConfigWithPodIdentity(config *scalersconfig.ScalerConfig, meta *prometheusMetadata) error {
	if meta == nil || meta.PrometheusAuth.Disabled() {
		return nil
	}
	if config.PodIdentity.Provider != kedav1alpha1.PodIdentityProviderNone && config.PodIdentity.Provider != "" {
		return fmt.Errorf("pod identity cannot be enabled with other auth types")
	}
	return nil
}

// checkWorkloadServiceAccountEndpoint keeps tokens minted for a workload service
// account at Google Cloud Managed Service for Prometheus. serverAddress is set by
// the ScaledObject author, so any other destination could receive the token.
func checkWorkloadServiceAccountEndpoint(meta *prometheusMetadata) error {
	serverURL, err := url_pkg.Parse(meta.ServerAddress)
	if err != nil || meta.UnsafeSSL || serverURL.Scheme != "https" || !strings.EqualFold(serverURL.Hostname(), gcpManagedPrometheusHost) ||
		(serverURL.Port() != "" && serverURL.Port() != "443") {
		return fmt.Errorf("podIdentity.provider %s requires serverAddress to use https://%s without unsafeSsl", kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount, gcpManagedPrometheusHost)
	}
	return nil
}

func (s *prometheusScaler) Close(context.Context) error {
	if s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
	return nil
}

func (s *prometheusScaler) GetMetricSpecForScaling(context.Context) []v2.MetricSpec {
	metricName := kedautil.NormalizeString("prometheus")
	externalMetric := &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{
			Name: GenerateMetricNameWithIndex(s.metadata.triggerIndex, metricName),
		},
		Target: GetMetricTargetMili(s.metricType, s.metadata.Threshold),
	}
	metricSpec := v2.MetricSpec{
		External: externalMetric, Type: externalMetricType,
	}
	return []v2.MetricSpec{metricSpec}
}

func (s *prometheusScaler) ExecutePromQuery(ctx context.Context) (float64, error) {
	t := time.Now().UTC().Format(time.RFC3339)
	queryEscaped := url_pkg.QueryEscape(s.metadata.Query)
	url := fmt.Sprintf("%s/api/v1/query?query=%s&time=%s", s.metadata.ServerAddress, queryEscaped, t)

	// set 'namespace' parameter for namespaced Prometheus requests (e.g. for Thanos Querier)
	if s.metadata.Namespace != "" {
		url = fmt.Sprintf("%s&namespace=%s", url, s.metadata.Namespace)
	}

	for queryParameterKey, queryParameterValue := range s.metadata.QueryParameters {
		queryParameterKeyEscaped := url_pkg.QueryEscape(queryParameterKey)
		queryParameterValueEscaped := url_pkg.QueryEscape(queryParameterValue)
		url = fmt.Sprintf("%s&%s=%s", url, queryParameterKeyEscaped, queryParameterValueEscaped)
	}

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return -1, err
	}

	for headerName, headerValue := range s.metadata.CustomHeaders {
		req.Header.Add(headerName, headerValue)
	}

	switch {
	case s.metadata.PrometheusAuth.Disabled():
		break
	case s.metadata.PrometheusAuth.EnabledBearerAuth():
		req.Header.Set("Authorization", s.metadata.PrometheusAuth.GetBearerToken())
	case s.metadata.PrometheusAuth.EnabledBasicAuth():
		req.SetBasicAuth(s.metadata.PrometheusAuth.Username, s.metadata.PrometheusAuth.Password)
	case s.metadata.PrometheusAuth.EnabledCustomAuth():
		req.Header.Set(s.metadata.PrometheusAuth.CustomAuthHeader, s.metadata.PrometheusAuth.CustomAuthValue)
	}

	r, err := s.httpClient.Do(req)
	if err != nil {
		return -1, err
	}
	defer r.Body.Close()

	if r.StatusCode < 200 || r.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, r.Body)
		err := fmt.Errorf("prometheus query api returned error. status: %d", r.StatusCode)
		s.logger.Error(err, "prometheus query api returned error")
		return -1, err
	}

	b, err := io.ReadAll(r.Body)
	if err != nil {
		return -1, err
	}

	var result promQueryResult
	err = json.Unmarshal(b, &result)
	if err != nil {
		return -1, err
	}

	var v float64 = -1

	// allow for zero element or single element result sets
	if len(result.Data.Result) == 0 {
		metricscollector.RecordEmptyUpstreamResponse(s.scalableObjectNS, s.scalableObjectName, s.triggerName, s.metricName, s.resourceType, s.metadata.IgnoreNullValues)
		if s.metadata.IgnoreNullValues {
			return 0, nil
		}
		return -1, fmt.Errorf("prometheus metrics 'prometheus' target may be lost, the result is empty")
	} else if len(result.Data.Result) > 1 {
		return -1, fmt.Errorf("prometheus query %s returned multiple elements", s.metadata.Query)
	}

	valueLen := len(result.Data.Result[0].Value)
	if valueLen == 0 {
		metricscollector.RecordEmptyUpstreamResponse(s.scalableObjectNS, s.scalableObjectName, s.triggerName, s.metricName, s.resourceType, s.metadata.IgnoreNullValues)
		if s.metadata.IgnoreNullValues {
			return 0, nil
		}
		return -1, fmt.Errorf("prometheus metrics 'prometheus' target may be lost, the value list is empty")
	} else if valueLen < 2 {
		return -1, fmt.Errorf("prometheus query %s didn't return enough values", s.metadata.Query)
	}

	val := result.Data.Result[0].Value[1]
	if val != nil {
		str, ok := val.(string)
		if !ok {
			return -1, fmt.Errorf("prometheus query %s returned a non-string value %v", s.metadata.Query, val)
		}
		v, err = strconv.ParseFloat(str, 64)
		if err != nil {
			s.logger.Error(err, "Error converting prometheus value", "prometheus_value", str)
			return -1, err
		}
	}

	if math.IsInf(v, 0) || math.IsNaN(v) {
		if s.metadata.IgnoreNullValues {
			return 0, nil
		}
		err := fmt.Errorf("prometheus query returns %f", v)
		s.logger.Error(err, "Error converting prometheus value")
		return -1, err
	}

	return v, nil
}

func (s *prometheusScaler) GetMetricsAndActivity(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
	val, err := s.ExecutePromQuery(ctx)
	if err != nil {
		s.logger.Error(err, "error executing prometheus query")
		return []external_metrics.ExternalMetricValue{}, false, err
	}

	metric := GenerateMetricInMili(metricName, val)

	return []external_metrics.ExternalMetricValue{metric}, val > s.metadata.ActivationThreshold, nil
}
