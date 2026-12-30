package scalers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-logr/logr"
	v2 "k8s.io/api/autoscaling/v2"
	"k8s.io/metrics/pkg/apis/external_metrics"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	kedautil "github.com/kedacore/keda/v2/pkg/util"
)

const defaultActiveMQRestAPITemplate = "http://{{.ManagementEndpoint}}/api/jolokia/read/org.apache.activemq:type=Broker,brokerName={{.BrokerName}},destinationType=Queue,destinationName={{.DestinationName}}/QueueSize"

type activeMQScaler struct {
	metricType v2.MetricTargetType
	metadata   *activeMQMetadata
	httpClient *http.Client
	logger     logr.Logger
}

type activeMQMetadata struct {
	metricName   string
	triggerIndex int

	ManagementEndpoint string `keda:"name=managementEndpoint, order=triggerMetadata;authParams;resolvedEnv, optional"`
	DestinationName    string `keda:"name=destinationName,    order=triggerMetadata, optional"`
	BrokerName         string `keda:"name=brokerName,         order=triggerMetadata, optional"`

	// auth
	Username string `keda:"name=username, order=authParams;resolvedEnv;triggerMetadata"`
	Password string `keda:"name=password, order=authParams;resolvedEnv;triggerMetadata"`

	CorsHeader string `keda:"name=corsHeader, order=triggerMetadata, optional"`

	// UsePost sends the Jolokia request as a POST with a JSON body, for brokers whose Jolokia configuration only allows POST
	UsePost bool `keda:"name=usePost, order=triggerMetadata, default=false"`

	RestAPITemplate           string `keda:"name=restAPITemplate,           order=triggerMetadata, optional"`
	TargetQueueSize           int64  `keda:"name=targetQueueSize,           order=triggerMetadata, default=10"`
	ActivationTargetQueueSize int64  `keda:"name=activationTargetQueueSize, order=triggerMetadata, default=0"`
}

func (a *activeMQMetadata) Validate() error {
	if a.RestAPITemplate != "" {
		// parse restAPITemplate to provide managementEndpoint, brokerName, destinationName
		u, err := url.ParseRequestURI(a.RestAPITemplate)
		if err != nil {
			return fmt.Errorf("unable to parse ActiveMQ restAPITemplate: %w", err)
		}
		a.ManagementEndpoint = u.Host
		// Use the path as written in the template, like the Artemis scaler, so that ParseQuery
		// decodes a value once. RawPath holds it only when it differs from the default encoding;
		// otherwise EscapedPath returns it.
		path := u.RawPath
		if path == "" {
			path = u.EscapedPath()
		}
		v, err := activeMQProperties(path)
		if err == nil && (v.Get("destinationName") == "" || v.Get("brokerName") == "") {
			// The template can percent-encode the separators too: split the decoded path.
			v, err = activeMQProperties(u.Path)
		}
		if err != nil {
			return fmt.Errorf("unable to parse ActiveMQ restAPITemplate: %w", err)
		}
		if v.Get("destinationName") == "" {
			return fmt.Errorf("no destinationName is given")
		}
		a.DestinationName = v.Get("destinationName")
		if v.Get("brokerName") == "" {
			return fmt.Errorf("no brokerName given: %s", a.RestAPITemplate)
		}
		a.BrokerName = v.Get("brokerName")
	} else {
		a.RestAPITemplate = defaultActiveMQRestAPITemplate
		if a.ManagementEndpoint == "" {
			return fmt.Errorf("no management endpoint given")
		}
		if a.DestinationName == "" {
			return fmt.Errorf("no destination name given")
		}
		if a.BrokerName == "" {
			return fmt.Errorf("no broker name given")
		}
	}
	if a.CorsHeader == "" {
		a.CorsHeader = fmt.Sprintf(defaultCorsHeader, a.ManagementEndpoint)
	}
	a.metricName = GenerateMetricNameWithIndex(a.triggerIndex, kedautil.NormalizeString(fmt.Sprintf("activemq-%s", a.DestinationName)))
	return nil
}

// activeMQProperties returns the properties of the object name in path. They are empty when
// the path has no ':'.
func activeMQProperties(path string) (url.Values, error) {
	_, properties, _ := strings.Cut(path, ":")
	// This returns : type=Broker,brokerName=<<brokerName>>,destinationType=Queue,destinationName=<<destinationName>>
	splitURL, _, _ := strings.Cut(properties, "/")
	replacer := strings.NewReplacer(",", "&")
	// This returns a map with key: string types and element type [] string. : map[brokerName:[<<brokerName>>] destinationName:[<<destinationName>>] destinationType:[Queue] type:[Broker]]
	return url.ParseQuery(replacer.Replace(splitURL))
}

// jolokiaReadRequest is the body of a Jolokia POST read operation
type jolokiaReadRequest struct {
	Type      string `json:"type"`
	MBean     string `json:"mbean"`
	Attribute string `json:"attribute"`
}

type activeMQMonitoring struct {
	MsgCount  int   `json:"value"`
	Status    int   `json:"status"`
	Timestamp int64 `json:"timestamp"`
}

// NewActiveMQScaler creates a new activeMQ Scaler
func NewActiveMQScaler(config *scalersconfig.ScalerConfig) (Scaler, error) {
	metricType, err := GetMetricTargetType(config)
	if err != nil {
		return nil, fmt.Errorf("error getting scaler metric type: %w", err)
	}

	meta, err := parseActiveMQMetadata(config)
	if err != nil {
		return nil, fmt.Errorf("error parsing ActiveMQ metadata: %w", err)
	}
	httpClient := kedautil.CreateHTTPClient(config.GlobalHTTPTimeout, false)

	return &activeMQScaler{
		metricType: metricType,
		metadata:   meta,
		httpClient: httpClient,
		logger:     InitializeLogger(config, "active_mq_scaler"),
	}, nil
}

func parseActiveMQMetadata(config *scalersconfig.ScalerConfig) (*activeMQMetadata, error) {
	meta := &activeMQMetadata{}
	meta.triggerIndex = config.TriggerIndex
	if err := config.TypedConfig(meta); err != nil {
		return nil, fmt.Errorf("error parsing ActiveMQ metadata: %w", err)
	}
	return meta, nil
}

func (s *activeMQScaler) getMonitoringEndpoint() (string, error) {
	var buf bytes.Buffer
	endpoint := map[string]string{
		"ManagementEndpoint": s.metadata.ManagementEndpoint,
		"BrokerName":         s.metadata.BrokerName,
		"DestinationName":    s.metadata.DestinationName,
	}
	template, err := template.New("monitoring_endpoint").Parse(s.metadata.RestAPITemplate)
	if err != nil {
		return "", fmt.Errorf("error parsing template: %w", err)
	}
	err = template.Execute(&buf, endpoint)
	if err != nil {
		return "", fmt.Errorf("error executing template: %w", err)
	}
	monitoringEndpoint := buf.String()
	return monitoringEndpoint, nil
}

// getJolokiaPostRequest returns the Jolokia endpoint and the body of the POST read request for the queue size.
// The endpoint is the monitoring endpoint without its "/read/..." operation path.
func (s *activeMQScaler) getJolokiaPostRequest() (string, []byte, error) {
	monitoringEndpoint, err := s.getMonitoringEndpoint()
	if err != nil {
		return "", nil, err
	}
	u, err := url.Parse(monitoringEndpoint)
	if err != nil {
		return "", nil, fmt.Errorf("unable to parse the Jolokia read URL: %w", err)
	}
	basePath, readPath, found := strings.Cut(u.Path, "/read/")
	if !found {
		return "", nil, errors.New("usePost requires a Jolokia read URL containing /read/")
	}
	// The read path is "<mbean>/<attribute>", so a restAPITemplate with a custom JMX domain keeps it.
	parts := splitJolokiaPath(readPath)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", nil, errors.New("usePost requires a Jolokia read URL ending in /read/<mbean>/<attribute>")
	}
	mbean, attribute := parts[0], parts[1]

	// The query parameters, if any, stay on the POST endpoint.
	u.RawPath = ""
	u.Path = basePath
	endpoint := u.String()

	body, err := json.Marshal(jolokiaReadRequest{
		Type:      "read",
		MBean:     mbean,
		Attribute: attribute,
	})
	if err != nil {
		return "", nil, err
	}
	return endpoint, body, nil
}

// splitJolokiaPath splits an already URL-decoded Jolokia GET path at its unescaped "/" separators and decodes
// Jolokia's escapes: "!/" for "/", "!!" for "!" and "!" before any other character for that character.
func splitJolokiaPath(path string) []string {
	var parts []string
	var part strings.Builder
	for i := 0; i < len(path); i++ {
		switch {
		case path[i] == '!' && i+1 < len(path):
			i++
			part.WriteByte(path[i])
		case path[i] == '/':
			parts = append(parts, part.String())
			part.Reset()
		default:
			part.WriteByte(path[i])
		}
	}
	return append(parts, part.String())
}

func (s *activeMQScaler) getQueueMessageCount(ctx context.Context) (int64, error) {
	var monitoringInfo *activeMQMonitoring
	var queueMessageCount int64

	client := s.httpClient
	var req *http.Request
	if s.metadata.UsePost {
		url, body, err := s.getJolokiaPostRequest()
		if err != nil {
			return -1, err
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return -1, err
		}
	} else {
		url, err := s.getMonitoringEndpoint()
		if err != nil {
			return -1, err
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return -1, err
		}
	}

	// Add HTTP Auth and Headers
	req.SetBasicAuth(s.metadata.Username, s.metadata.Password)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", s.metadata.CorsHeader)

	resp, err := client.Do(req)
	if err != nil {
		return -1, err
	}

	defer resp.Body.Close()

	if err := json.NewDecoder(resp.Body).Decode(&monitoringInfo); err != nil {
		return -1, err
	}
	if resp.StatusCode == 200 && monitoringInfo.Status == 200 {
		queueMessageCount = int64(monitoringInfo.MsgCount)
	} else {
		return -1, fmt.Errorf("ActiveMQ management endpoint response error code : %d %d", resp.StatusCode, monitoringInfo.Status)
	}

	s.logger.V(1).Info(fmt.Sprintf("ActiveMQ scaler: Providing metrics based on current queue size %d queue size limit %d", queueMessageCount, s.metadata.TargetQueueSize))

	return queueMessageCount, nil
}

// GetMetricSpecForScaling returns the MetricSpec for the Horizontal Pod Autoscaler
func (s *activeMQScaler) GetMetricSpecForScaling(context.Context) []v2.MetricSpec {
	externalMetric := &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{
			Name: s.metadata.metricName,
		},
		Target: GetMetricTarget(s.metricType, s.metadata.TargetQueueSize),
	}
	metricSpec := v2.MetricSpec{
		External: externalMetric, Type: externalMetricType,
	}
	return []v2.MetricSpec{metricSpec}
}

func (s *activeMQScaler) GetMetricsAndActivity(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
	queueSize, err := s.getQueueMessageCount(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("error inspecting ActiveMQ queue size: %w", err)
	}

	metric := GenerateMetricInMili(metricName, float64(queueSize))

	return []external_metrics.ExternalMetricValue{metric}, queueSize > s.metadata.ActivationTargetQueueSize, nil
}

func (s *activeMQScaler) Close(context.Context) error {
	if s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
	return nil
}
