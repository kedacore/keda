package scalers

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryV1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kedacore/keda/v2/pkg/scalers/authentication"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

type metricsAPIMetadataTestData struct {
	metadata    map[string]string
	raisesError bool
}

var testMetricsAPIMetadata = []metricsAPIMetadataTestData{
	// No metadata
	{metadata: map[string]string{}, raisesError: true},
	// OK
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric.test", "targetValue": "42"}, raisesError: false},
	// Target not an int
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "aa"}, raisesError: true},
	// Activation target not an int
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "1", "activationTargetValue": "aa"}, raisesError: true},
	// Missing metric name
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "targetValue": "aa"}, raisesError: true},
	// Missing url
	{metadata: map[string]string{"valueLocation": "metric", "targetValue": "aa"}, raisesError: true},
	// Missing targetValue
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric"}, raisesError: true},
	// Valid HTTP timeout
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "timeout": "1000"}, raisesError: false},
	// Invalid - negative - HTTP timeout
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "timeout": "-1"}, raisesError: true},
	// Invalid - not a number - HTTP timeout
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "timeout": "a"}, raisesError: true},
	// OK with just aggregateFromKubeServiceEndpoints
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric.test", "targetValue": "42",
		"aggregateFromKubeServiceEndpoints": "true"}, raisesError: false},
	// OK with aggregateFromKubeServiceEndpoints AND zeroOnNoReadyEndpoints
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric.test", "targetValue": "42",
		"aggregateFromKubeServiceEndpoints": "true", "zeroOnNoReadyEndpoints": "true"}, raisesError: false},
	// Invalid configuration: zeroOnNoReadyEndpoints requires aggregateFromKubeServiceEndpoints
	{metadata: map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric.test", "targetValue": "42",
		"aggregateFromKubeServiceEndpoints": "false", "zeroOnNoReadyEndpoints": "true"}, raisesError: true},
}

type metricAPIAuthMetadataTestData struct {
	metadata   map[string]string
	authParams map[string]string
	isError    bool
}

var testMetricsAPIAuthMetadata = []metricAPIAuthMetadataTestData{
	// success TLS
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "tls"}, map[string]string{"ca": "caaa", "cert": "ceert", "key": "keey"}, false},
	// fail TLS, ca not given
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "tls"}, map[string]string{"cert": "ceert", "key": "keey"}, false},
	// fail TLS, key not given
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "tls"}, map[string]string{"ca": "caaa", "cert": "ceert"}, true},
	// fail TLS, cert not given
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "tls"}, map[string]string{"ca": "caaa", "key": "keey"}, true},
	// success apiKeyAuth default
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "apiKey"}, map[string]string{"apiKey": "apiikey"}, false},
	// success apiKeyAuth as query param
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "apiKey"}, map[string]string{"apiKey": "apiikey", "method": "query"}, false},
	// success apiKeyAuth with headers and custom key name
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "apiKey"}, map[string]string{"apiKey": "apiikey", "method": "header", "keyParamName": "custom"}, false},
	// success apiKeyAuth with query param and custom key name
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "apiKey"}, map[string]string{"apiKey": "apiikey", "method": "query", "keyParamName": "custom"}, false},
	// fail apiKeyAuth with no api key
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "apiKey"}, map[string]string{}, true},
	// success basicAuth
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "basic"}, map[string]string{"username": "user", "password": "pass"}, false},
	// fail basicAuth with no username
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "basic"}, map[string]string{}, true},
	// success bearerAuth default
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "bearer"}, map[string]string{"token": "bearerTokenValue"}, false},
	// fail bearerAuth without token
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "bearer"}, map[string]string{}, true},
	// success unsafeSsl true
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "unsafeSsl": "true"}, map[string]string{}, false},
	// success unsafeSsl false
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "unsafeSsl": "false"}, map[string]string{}, false},
	// failed unsafeSsl non bool
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "unsafeSsl": "yes"}, map[string]string{}, true},
	// success with both apiKey and TLS authentication
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "apiKey,tls"}, map[string]string{"apiKey": "apiikey", "ca": "caaa", "cert": "ceert", "key": "keey"}, false},
	// fail custom, the scaler never applies the custom header to the request
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "custom"}, map[string]string{"customAuthHeader": "X-Custom-Auth", "customAuthValue": "customValue"}, true},
	// fail oauth, the scaler never performs the token flow
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "oauth"}, map[string]string{"oauthTokenURI": "http://dummy:1230/oauth/token", "clientID": "clientt", "clientSecret": "secrett"}, true},
	// fail on an unsupported mode combined with a supported one
	{map[string]string{"url": "http://dummy:1230/api/v1/", "valueLocation": "metric", "targetValue": "42", "authMode": "apiKey,custom"}, map[string]string{"apiKey": "apiikey", "customAuthHeader": "X-Custom-Auth", "customAuthValue": "customValue"}, true},
}

func TestParseMetricsAPIMetadata(t *testing.T) {
	for _, testData := range testMetricsAPIMetadata {
		_, err := parseMetricsAPIMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadata, AuthParams: map[string]string{}})
		if err != nil && !testData.raisesError {
			t.Error("Expected success but got error", err)
		}
		if err == nil && testData.raisesError {
			t.Error("Expected error but got success")
		}
	}
}

type metricsAPIMetricIdentifier struct {
	metadataTestData *metricsAPIMetadataTestData
	triggerIndex     int
	name             string
}

var metricsAPIMetricIdentifiers = []metricsAPIMetricIdentifier{
	{metadataTestData: &testMetricsAPIMetadata[1], triggerIndex: 1, name: "s1-metric-api-metric-test"},
}

func TestMetricsAPIGetMetricSpecForScaling(t *testing.T) {
	for _, testData := range metricsAPIMetricIdentifiers {
		s, err := NewMetricsAPIScaler(&scalersconfig.ScalerConfig{
			ResolvedEnv:       map[string]string{},
			TriggerMetadata:   testData.metadataTestData.metadata,
			AuthParams:        map[string]string{},
			GlobalHTTPTimeout: 3000 * time.Millisecond,
			TriggerIndex:      testData.triggerIndex,
		}, nil)
		if err != nil {
			t.Errorf("Error creating the Scaler")
		}

		metricSpec := s.GetMetricSpecForScaling(context.Background())
		metricName := metricSpec[0].External.Metric.Name
		if metricName != testData.name {
			t.Error("Wrong External metric source name:", metricName)
		}
	}
}

func TestGetValueFromResponse(t *testing.T) {
	inputJSON := []byte(`{"components":[{"id": "82328e93e", "tasks": 32, "str": "64", "k":"1k","wrong":"NaN"}],"count":2.43}`)
	inputYAML := []byte(`{components: [{id: 82328e93e, tasks: 32, str: '64', k: 1k, wrong: NaN}], count: 2.43}`)
	inputPrometheus := []byte(`# HELP backend_queue_size Total number of items
	# TYPE backend_queue_size counter
	backend_queue_size{queueName="zero"} 0
	backend_queue_size{queueName="one"} 1
	backend_queue_size{queueName="two", instance="random"} 2
	backend_queue_size{queueName="two", instance="zero"} 20
	# HELP random_metric Random metric generate to include noise
	# TYPE random_metric counter
	random_metric 10`)
	// Ending the file without new line is intended to verify
	// https://github.com/kedacore/keda/issues/6559

	testCases := []struct {
		name      string
		input     []byte
		key       string
		format    APIFormat
		expectVal float64
		expectErr bool
	}{
		{name: "integer", input: inputJSON, key: "count", format: JSONFormat, expectVal: 2.43},
		{name: "string", input: inputJSON, key: "components.0.str", format: JSONFormat, expectVal: 64},
		{name: "{}.[].{}", input: inputJSON, key: "components.0.tasks", format: JSONFormat, expectVal: 32},
		{name: "invalid data", input: inputJSON, key: "components.0.wrong", format: JSONFormat, expectErr: true},

		{name: "integer", input: inputYAML, key: "count", format: YAMLFormat, expectVal: 2.43},
		{name: "string", input: inputYAML, key: "components.0.str", format: YAMLFormat, expectVal: 64},
		{name: "{}.[].{}", input: inputYAML, key: "components.0.tasks", format: YAMLFormat, expectVal: 32},
		{name: "invalid data", input: inputYAML, key: "components.0.wrong", format: YAMLFormat, expectErr: true},

		{name: "no labels", input: inputPrometheus, key: "random_metric", format: PrometheusFormat, expectVal: 10},
		{name: "one label", input: inputPrometheus, key: "backend_queue_size{queueName=\"one\"}", format: PrometheusFormat, expectVal: 1},
		{name: "multiple labels not queried", input: inputPrometheus, key: "backend_queue_size{queueName=\"two\"}", format: PrometheusFormat, expectVal: 2},
		{name: "multiple labels queried", input: inputPrometheus, key: "backend_queue_size{queueName=\"two\", instance=\"zero\"}", format: PrometheusFormat, expectVal: 20},
		{name: "invalid data", input: inputPrometheus, key: "backend_queue_size{invalid=test}", format: PrometheusFormat, expectErr: true},
		{name: "not equal label", input: inputPrometheus, key: "backend_queue_size{queueName!=\"zero\"}", format: PrometheusFormat, expectVal: 1},
		{name: "regex label", input: inputPrometheus, key: "backend_queue_size{queueName=~\"t.o\"}", format: PrometheusFormat, expectVal: 2},
		{name: "regex label is fully anchored", input: inputPrometheus, key: "backend_queue_size{queueName=~\"tw\"}", format: PrometheusFormat, expectErr: true},
		{name: "not regex label", input: inputPrometheus, key: "backend_queue_size{queueName!~\"zero|one\"}", format: PrometheusFormat, expectVal: 2},
		{name: "empty label matches missing label", input: inputPrometheus, key: "backend_queue_size{queueName=\"one\", instance=\"\"}", format: PrometheusFormat, expectVal: 1},
		{name: "not empty label skips missing label", input: inputPrometheus, key: "backend_queue_size{instance!=\"\"}", format: PrometheusFormat, expectVal: 2},
	}

	for _, tc := range testCases {
		t.Run(string(tc.format)+": "+tc.name, func(t *testing.T) {
			v, err := GetValueFromResponse(tc.input, tc.key, tc.format)

			if tc.expectErr {
				assert.Error(t, err)
			}

			assert.EqualValues(t, tc.expectVal, v)
		})
	}
}

func TestMetricAPIScalerAuthParams(t *testing.T) {
	for _, testData := range testMetricsAPIAuthMetadata {
		_, err := parseMetricsAPIMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadata, AuthParams: testData.authParams})

		if err != nil && !testData.isError {
			t.Error("Expected success but got error", err)
		}
		if testData.isError && err == nil {
			t.Error("Expected error but got success")
		}
	}
}

func TestBearerAuth(t *testing.T) {
	authentication := map[string]string{
		"token": "secure-token",
	}

	var apiStub = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if val, ok := r.Header["Authorization"]; ok {
			if val[0] != fmt.Sprintf("Bearer %s", authentication["token"]) {
				t.Errorf("Authorization header malformed")
			}
		} else {
			t.Errorf("Authorization header not found")
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"components":[{"id": "82328e93e", "tasks": 32, "str": "64", "k":"1k","wrong":"NaN"}],"count":2.43}`))
	}))

	metadata := map[string]string{
		"url":           apiStub.URL,
		"valueLocation": "components.0.tasks",
		"targetValue":   "1",
		"authMode":      "bearer",
	}

	s, err := NewMetricsAPIScaler(&scalersconfig.ScalerConfig{
		ResolvedEnv:       map[string]string{},
		TriggerMetadata:   metadata,
		AuthParams:        authentication,
		GlobalHTTPTimeout: 3000 * time.Millisecond,
	}, nil)
	if err != nil {
		t.Errorf("Error creating the Scaler")
	}

	_, _, err = s.GetMetricsAndActivity(context.TODO(), "test-metric")
	if err != nil {
		t.Errorf("Error getting the metric")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type MockHTTPRoundTripper struct {
	mock.Mock
}

func (m *MockHTTPRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	args := m.Called(request)
	resp := args.Get(0).(*http.Response)
	// Clone before mutating: aggregateMetricsFromMultipleEndpoints calls RoundTrip concurrently.
	cloned := *resp
	cloned.Request = request
	return &cloned, args.Error(1)
}

func TestAggregateMetricsFromMultipleEndpoints_AverageAllEndpointsFail(t *testing.T) {
	mockHTTPRoundTripper := MockHTTPRoundTripper{}
	mockHTTPRoundTripper.On("RoundTrip", mock.Anything).Return(&http.Response{
		StatusCode: http.StatusTeapot,
		Body:       http.NoBody,
	}, nil)

	httpClient := http.Client{Transport: &mockHTTPRoundTripper}
	s := metricsAPIScaler{
		metadata: &metricsAPIScalerMetadata{
			URL:             "http://dummy:1230/api/v1/",
			Format:          JSONFormat,
			ValueLocation:   "count",
			AggregationType: AverageAggregationType,
		},
		httpClient: &httpClient,
		logger:     logr.Discard(),
	}

	endpoints := []string{
		"http://dummy:1230/api/v1/a",
		"http://dummy:1230/api/v1/b",
	}
	aggregation, err := s.aggregateMetricsFromMultipleEndpoints(context.Background(), endpoints)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "could not get any metric successfully")
	assert.Equal(t, 0.0, aggregation)
	assert.False(t, math.IsInf(aggregation, 0), "average must not divide by zero when all endpoints fail")
	assert.False(t, math.IsNaN(aggregation))
}

func TestAggregateMetricsFromMultipleEndpoints_AveragePartialSuccess(t *testing.T) {
	mockHTTPRoundTripper := MockHTTPRoundTripper{}
	mockHTTPRoundTripper.On("RoundTrip", mock.MatchedBy(func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/a")
	})).Return(&http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"count": 20}`)),
	}, nil)
	mockHTTPRoundTripper.On("RoundTrip", mock.MatchedBy(func(r *http.Request) bool {
		return strings.HasSuffix(r.URL.Path, "/b")
	})).Return(&http.Response{
		StatusCode: http.StatusTeapot,
		Body:       http.NoBody,
	}, nil)

	httpClient := http.Client{Transport: &mockHTTPRoundTripper}
	s := metricsAPIScaler{
		metadata: &metricsAPIScalerMetadata{
			URL:             "http://dummy:1230/api/v1/",
			Format:          JSONFormat,
			ValueLocation:   "count",
			AggregationType: AverageAggregationType,
		},
		httpClient: &httpClient,
		logger:     logr.Discard(),
	}

	endpoints := []string{
		"http://dummy:1230/api/v1/a",
		"http://dummy:1230/api/v1/b",
	}
	aggregation, err := s.aggregateMetricsFromMultipleEndpoints(context.Background(), endpoints)

	assert.NoError(t, err)
	assert.Equal(t, 20.0, aggregation)
}

func TestAggregateMetricsFromMultipleEndpoints_NoEndpoints(t *testing.T) {
	s := metricsAPIScaler{
		metadata: &metricsAPIScalerMetadata{
			AggregationType: AverageAggregationType,
		},
		logger: logr.Discard(),
	}

	aggregation, err := s.aggregateMetricsFromMultipleEndpoints(context.Background(), nil)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no endpoints provided")
	assert.Equal(t, 0.0, aggregation)
}

func newMockTransport() *MockHTTPRoundTripper {
	m := &MockHTTPRoundTripper{}
	m.On("RoundTrip", mock.Anything).Return(&http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"metric": 42}`)),
	}, nil)
	return m
}

func TestGetMetricValueZeroOnNoReadyEndpoints(t *testing.T) {
	readyTrue := true
	readyFalse := false
	port80 := int32(80)

	tests := []struct {
		name           string
		zeroOnNoReady  bool
		endpointSlices []discoveryV1.EndpointSlice
		wantValue      float64
		wantErr        bool
		wantErrMsg     string
	}{
		{
			name:           "no endpoints, zeroOnNoReadyEndpoints=true returns 0",
			zeroOnNoReady:  true,
			endpointSlices: nil,
			wantValue:      0,
			wantErr:        false,
		},
		{
			name:           "no endpoints, zeroOnNoReadyEndpoints=false returns error",
			zeroOnNoReady:  false,
			endpointSlices: nil,
			wantValue:      0,
			wantErr:        true,
			wantErrMsg:     "no endpoints URLs were given for the service name",
		},
		{
			name:          "only not-ready endpoints, zeroOnNoReadyEndpoints=true returns 0",
			zeroOnNoReady: true,
			endpointSlices: []discoveryV1.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "svc-abc",
						Namespace: "ns",
						Labels:    map[string]string{discoveryV1.LabelServiceName: "svc"},
					},
					Endpoints: []discoveryV1.Endpoint{
						{
							Addresses:  []string{"10.0.0.1"},
							Conditions: discoveryV1.EndpointConditions{Ready: &readyFalse},
						},
					},
					Ports: []discoveryV1.EndpointPort{
						{Port: &port80},
					},
				},
			},
			wantValue: 0,
			wantErr:   false,
		},
		{
			name:          "only not-ready endpoints, zeroOnNoReadyEndpoints=false returns error",
			zeroOnNoReady: false,
			endpointSlices: []discoveryV1.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "svc-abc",
						Namespace: "ns",
						Labels:    map[string]string{discoveryV1.LabelServiceName: "svc"},
					},
					Endpoints: []discoveryV1.Endpoint{
						{
							Addresses:  []string{"10.0.0.1"},
							Conditions: discoveryV1.EndpointConditions{Ready: &readyFalse},
						},
					},
					Ports: []discoveryV1.EndpointPort{
						{Port: &port80},
					},
				},
			},
			wantValue:  0,
			wantErr:    true,
			wantErrMsg: "no endpoints URLs were given for the service name",
		},
		{
			name:          "endpoints present, zeroOnNoReadyEndpoints=true fetches metrics normally",
			zeroOnNoReady: true,
			endpointSlices: []discoveryV1.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "svc-abc",
						Namespace: "ns",
						Labels:    map[string]string{discoveryV1.LabelServiceName: "svc"},
					},
					Endpoints: []discoveryV1.Endpoint{
						{
							Addresses:  []string{"10.0.0.1"},
							Conditions: discoveryV1.EndpointConditions{Ready: &readyTrue},
						},
					},
					Ports: []discoveryV1.EndpointPort{
						{Port: &port80},
					},
				},
			},
			wantValue: 42,
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var runtimeObjects []client.Object
			for i := range tt.endpointSlices {
				runtimeObjects = append(runtimeObjects, &tt.endpointSlices[i])
			}
			kubeClient := fake.NewClientBuilder().WithObjects(runtimeObjects...).Build()

			s := metricsAPIScaler{
				metadata: &metricsAPIScalerMetadata{
					URL:                               "http://svc.ns.svc.cluster.local:80/metrics",
					ValueLocation:                     "metric",
					Format:                            JSONFormat,
					AggregateFromKubeServiceEndpoints: true,
					ZeroOnNoReadyEndpoints:            tt.zeroOnNoReady,
				},
				httpClient: &http.Client{Transport: newMockTransport()},
				logger:     InitializeLogger(&scalersconfig.ScalerConfig{}, "metrics_api_scaler"),
				kubeClient: kubeClient,
			}

			val, err := s.getMetricValue(t.Context())
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrMsg)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.wantValue, val)
		})
	}
}

func TestGetMetricValueErrorMessage(t *testing.T) {
	// mock roundtripper to return non-ok status code
	mockHTTPRoundTripper := MockHTTPRoundTripper{}
	mockHTTPRoundTripper.On("RoundTrip", mock.Anything).Return(&http.Response{StatusCode: http.StatusTeapot}, nil)

	httpClient := http.Client{Transport: &mockHTTPRoundTripper}
	s := metricsAPIScaler{
		metadata:   &metricsAPIScalerMetadata{URL: "http://dummy:1230/api/v1/"},
		httpClient: &httpClient,
	}

	_, err := s.getMetricValue(context.TODO())

	assert.Equal(t, err.Error(), "/api/v1/: api returned 418")
}

func TestSanitizeURL(t *testing.T) {
	assert.Equal(t, "http://metrics.example.com:8080/metrics",
		sanitizeURL("http://user:password@metrics.example.com:8080/metrics?api_key=SUPER_SECRET_KEY&family=a#fragment"))
	assert.Equal(t, "http://metrics.example.com:8080/metrics", sanitizeURL("http://metrics.example.com:8080/metrics?"))
	assert.Equal(t, "", sanitizeURL("http://metrics.example.com:bad/metrics"))
}

func TestSanitizeRequestError(t *testing.T) {
	cause := errors.New("dial tcp: connection refused")

	t.Run("removes credentials from URL", func(t *testing.T) {
		original := &url.Error{
			Op:  "Get",
			URL: "http://user:password@metrics.example.com:8080/metrics?api_key=SUPER_SECRET_KEY&family=a#fragment",
			Err: cause,
		}
		sanitized := sanitizeRequestError(original)

		assert.EqualError(t, sanitized, `Get "http://metrics.example.com:8080/metrics": request failed`)
		assert.NotContains(t, sanitized.Error(), "SUPER_SECRET_KEY")
		assert.ErrorIs(t, sanitized, cause)
		assert.ErrorIs(t, sanitized, original)
		var urlErr *url.Error
		assert.ErrorAs(t, sanitized, &urlErr)
	})

	t.Run("does not render a cause that contains credentials", func(t *testing.T) {
		sanitized := sanitizeRequestError(&url.Error{
			Op:  "Get",
			URL: "http://metrics.example.com:8080/metrics?api_key=SUPER_SECRET_KEY",
			Err: errors.New(`failed to parse Location header "/next%zz?api_key=SUPER_SECRET_KEY": invalid URL escape "%zz"`),
		})

		assert.EqualError(t, sanitized, `Get "http://metrics.example.com:8080/metrics": request failed`)
		assert.NotContains(t, sanitized.Error(), "SUPER_SECRET_KEY")
	})

	t.Run("keeps safe timeout and cancellation reasons", func(t *testing.T) {
		sanitized := sanitizeRequestError(&url.Error{
			Op:  "Get",
			URL: "http://metrics.example.com:8080/metrics?api_key=SUPER_SECRET_KEY",
			Err: fmt.Errorf("request: %w", context.DeadlineExceeded),
		})
		assert.EqualError(t, sanitized, `Get "http://metrics.example.com:8080/metrics": request: context deadline exceeded`)
		assert.ErrorIs(t, sanitized, context.DeadlineExceeded)

		sanitized = sanitizeRequestError(&url.Error{
			Op:  "Get",
			URL: "http://metrics.example.com:8080/metrics?api_key=SUPER_SECRET_KEY",
			Err: context.Canceled,
		})
		assert.EqualError(t, sanitized, `Get "http://metrics.example.com:8080/metrics": context canceled`)
		assert.ErrorIs(t, sanitized, context.Canceled)
	})

	t.Run("keeps safe network and TLS causes", func(t *testing.T) {
		tests := []struct {
			name string
			err  error
			want string
		}{
			{
				name: "connection refused",
				err:  &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")},
				want: `Get "http://metrics.example.com:8080/metrics": dial tcp: connect: connection refused`,
			},
			{
				name: "dns",
				err:  &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "metrics.example.com"}},
				want: `Get "http://metrics.example.com:8080/metrics": dial tcp: lookup metrics.example.com: no such host`,
			},
			{
				name: "tls",
				err:  &tls.CertificateVerificationError{Err: fmt.Errorf("x509: certificate signed by unknown authority")},
				want: `Get "http://metrics.example.com:8080/metrics": tls: failed to verify certificate: x509: certificate signed by unknown authority`,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				original := &url.Error{Op: "Get", URL: "http://metrics.example.com:8080/metrics?api_key=SUPER_SECRET_KEY", Err: tt.err}
				sanitized := sanitizeRequestError(original)
				assert.EqualError(t, sanitized, tt.want)
				assert.NotContains(t, sanitized.Error(), "SUPER_SECRET_KEY")
				var urlErr *url.Error
				assert.ErrorAs(t, sanitized, &urlErr)
				assert.Equal(t, "http://metrics.example.com:8080/metrics", urlErr.URL)
			})
		}
	})

	t.Run("passes through non-url errors", func(t *testing.T) {
		assert.Equal(t, cause, sanitizeRequestError(cause))
	})
}

func TestMetricsAPIErrorDoesNotLeakAPIKey(t *testing.T) {
	const secret = "SUPER_SECRET_KEY"
	transportCause := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}

	newScaler := func(t *testing.T, metadata, authParams map[string]string) *metricsAPIScaler {
		t.Helper()
		scaler, err := NewMetricsAPIScaler(&scalersconfig.ScalerConfig{
			ResolvedEnv:       map[string]string{},
			TriggerMetadata:   metadata,
			AuthParams:        authParams,
			GlobalHTTPTimeout: time.Second,
		}, nil)
		require.NoError(t, err)
		return scaler.(*metricsAPIScaler)
	}

	tests := []struct {
		name        string
		authParams  map[string]string
		metadata    map[string]string
		paramName   string
		wantURL     string
		endpointURL string // when set, call getMetricValueFromURL as the endpoint aggregation path does
	}{
		{
			name:       "default query parameter",
			authParams: map[string]string{"apiKey": secret, "method": "query"},
			metadata: map[string]string{
				"url":           "http://metrics.example.com:9999/metrics?family=a",
				"valueLocation": "value",
				"targetValue":   "1",
				"authMode":      "apiKey",
			},
			paramName: "api_key",
			wantURL:   "http://metrics.example.com:9999/metrics",
		},
		{
			name:       "custom query parameter",
			authParams: map[string]string{"apiKey": secret, "method": "query", "keyParamName": "token"},
			metadata: map[string]string{
				"url":           "http://metrics.example.com:9999/metrics",
				"valueLocation": "value",
				"targetValue":   "1",
				"authMode":      "apiKey",
			},
			paramName: "token",
			wantURL:   "http://metrics.example.com:9999/metrics",
		},
		{
			name:       "service endpoint request",
			authParams: map[string]string{"apiKey": secret, "method": "query"},
			metadata: map[string]string{
				"url":                               "http://metrics.example.com:9999/metrics",
				"valueLocation":                     "value",
				"targetValue":                       "1",
				"authMode":                          "apiKey",
				"aggregateFromKubeServiceEndpoints": "true",
			},
			paramName:   "api_key",
			wantURL:     "http://10.0.0.1:9999/metrics",
			endpointURL: "http://10.0.0.1:9999/metrics?family=a",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newScaler(t, tt.metadata, tt.authParams)
			var gotKey string
			s.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				gotKey = req.URL.Query().Get(tt.paramName)
				return nil, transportCause
			})

			var err error
			if tt.endpointURL != "" {
				_, err = s.getMetricValueFromURL(t.Context(), &tt.endpointURL)
			} else {
				_, _, err = s.GetMetricsAndActivity(t.Context(), "metric")
			}

			require.Error(t, err)
			assert.Equal(t, secret, gotKey, "the request should carry the API key in the query string")
			assert.NotContains(t, err.Error(), secret)
			assert.NotContains(t, err.Error(), tt.paramName+"=")
			assert.NotContains(t, err.Error(), "family=")
			assert.Contains(t, err.Error(), fmt.Sprintf("Get %q: dial tcp: connect: connection refused", tt.wantURL))
			assert.ErrorIs(t, err, transportCause)
		})
	}
}

func TestMetricsAPIRequestConstructionErrorWithQueryAuthDoesNotPanicOrLeakCredentials(t *testing.T) {
	const secret = "SUPER_SECRET_KEY"
	const rawURL = "http://user:password@metrics.example.com:bad/metrics?api_key=" + secret

	scaler, err := NewMetricsAPIScaler(&scalersconfig.ScalerConfig{
		ResolvedEnv: map[string]string{},
		TriggerMetadata: map[string]string{
			"url":           rawURL,
			"valueLocation": "value",
			"targetValue":   "1",
			"authMode":      "apiKey",
		},
		AuthParams:        map[string]string{"apiKey": secret, "method": "query"},
		GlobalHTTPTimeout: time.Second,
	}, nil)
	require.NoError(t, err)

	_, _, err = scaler.GetMetricsAndActivity(t.Context(), "metric")
	require.Error(t, err)
	assert.EqualError(t, err, "error requesting metrics endpoint: parse: request failed")
	for _, part := range []string{"user", "password", secret, "api_key"} {
		assert.NotContains(t, err.Error(), part)
	}
	var urlErr *url.Error
	require.ErrorAs(t, err, &urlErr)
	assert.Empty(t, urlErr.URL)
}

func TestMetricsAPIMalformedRedirectDoesNotLeakAPIKey(t *testing.T) {
	const secret = "SUPER_SECRET_KEY"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/next%zz?api_key="+secret)
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	scaler, err := NewMetricsAPIScaler(&scalersconfig.ScalerConfig{
		ResolvedEnv: map[string]string{},
		TriggerMetadata: map[string]string{
			"url":           server.URL + "/metrics",
			"valueLocation": "value",
			"targetValue":   "1",
			"authMode":      "apiKey",
		},
		AuthParams:        map[string]string{"apiKey": secret, "method": "query"},
		GlobalHTTPTimeout: time.Second,
	}, nil)
	require.NoError(t, err)

	_, _, err = scaler.GetMetricsAndActivity(t.Context(), "metric")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret)
	assert.NotContains(t, err.Error(), "api_key")
	assert.EqualError(t, err, fmt.Sprintf("error requesting metrics endpoint: Get %q: request failed", server.URL+"/metrics"))
}

func TestMetricsAPIRequestConstructionErrorDoesNotLeakCredentials(t *testing.T) {
	const rawURL = "http://user:password@metrics.example.com:bad/metrics?api_key=SUPER_SECRET_KEY"

	scaler, err := NewMetricsAPIScaler(&scalersconfig.ScalerConfig{
		ResolvedEnv: map[string]string{},
		TriggerMetadata: map[string]string{
			"url":           rawURL,
			"valueLocation": "value",
			"targetValue":   "1",
		},
		GlobalHTTPTimeout: time.Second,
	}, nil)
	require.NoError(t, err)

	_, _, err = scaler.GetMetricsAndActivity(t.Context(), "metric")
	require.Error(t, err)
	assert.EqualError(t, err, "error requesting metrics endpoint: parse: request failed")
	for _, secret := range []string{"user", "password", "SUPER_SECRET_KEY", "api_key"} {
		assert.NotContains(t, err.Error(), secret)
	}
	var urlErr *url.Error
	require.ErrorAs(t, err, &urlErr)
	assert.Empty(t, urlErr.URL)
}

func TestGetEndpointsUrlsFromServiceURLMalformedURLRedactsLog(t *testing.T) {
	const rawURL = "http://user:password@metrics-fixture.default:bad/metrics?api_key=SUPER_SECRET_KEY"

	var logs []string
	s := &metricsAPIScaler{
		logger: funcr.New(func(prefix, args string) {
			logs = append(logs, prefix+" "+args)
		}, funcr.Options{}),
	}

	_, err := s.getEndpointsUrlsFromServiceURL(t.Context(), rawURL)
	require.Error(t, err)
	assert.EqualError(t, err, "parse: request failed")
	var urlErr *url.Error
	require.ErrorAs(t, err, &urlErr)
	assert.Empty(t, urlErr.URL)

	joined := strings.Join(logs, "\n")
	assert.NotEmpty(t, joined)
	assert.NotContains(t, joined, "password")
	assert.NotContains(t, joined, "SUPER_SECRET_KEY")
	assert.NotContains(t, joined, "api_key")
	assert.Contains(t, joined, "parse: request failed")
}

func TestMetricsAPILogsRedactURL(t *testing.T) {
	const configuredSecret = "CONFIGURED_SECRET"
	const baseURL = "http://metrics.example.com:8080/metrics"

	newLogger := func() (logr.Logger, *[]string) {
		var logs []string
		logger := funcr.New(func(prefix, args string) {
			logs = append(logs, prefix+" "+args)
		}, funcr.Options{Verbosity: 1})
		return logger, &logs
	}

	t.Run("single metric log", func(t *testing.T) {
		logger, logs := newLogger()
		s := &metricsAPIScaler{
			metadata: &metricsAPIScalerMetadata{
				URL:           baseURL + "?api_key=" + configuredSecret,
				Format:        JSONFormat,
				ValueLocation: "value",
				TargetValue:   1,
			},
			httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"value": 5}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			})},
			logger: logger,
		}

		val, err := s.getMetricValue(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 5.0, val)
		joined := strings.Join(*logs, "\n")
		assert.NotContains(t, joined, configuredSecret)
		assert.Contains(t, joined, baseURL)
	})

	t.Run("aggregation failure log", func(t *testing.T) {
		logger, logs := newLogger()
		s := &metricsAPIScaler{
			metadata: &metricsAPIScalerMetadata{
				URL:             baseURL + "?api_key=" + configuredSecret,
				Format:          JSONFormat,
				ValueLocation:   "value",
				AggregationType: SumAggregationType,
			},
			httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("dial tcp: connection refused")
			})},
			logger: logger,
		}

		_, err := s.aggregateMetricsFromMultipleEndpoints(t.Context(), []string{s.metadata.URL})
		require.Error(t, err)
		joined := strings.Join(*logs, "\n")
		assert.NotEmpty(t, joined)
		assert.NotContains(t, joined, configuredSecret)
		assert.Contains(t, joined, baseURL)
	})
}

func TestGetEndpointsUrlsFromServiceURL_SelectorFiltersCorrectly(t *testing.T) {
	ready := true
	port8080 := int32(8080)

	targetSlice := &discoveryV1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-service-abc",
			Namespace: "my-namespace",
			Labels: map[string]string{
				discoveryV1.LabelServiceName: "my-service",
			},
		},
		Ports: []discoveryV1.EndpointPort{{Port: &port8080}},
		Endpoints: []discoveryV1.Endpoint{{
			Addresses:  []string{"10.0.0.1"},
			Conditions: discoveryV1.EndpointConditions{Ready: &ready},
		}},
	}

	unrelatedSlice := &discoveryV1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-service-xyz",
			Namespace: "my-namespace",
			Labels: map[string]string{
				discoveryV1.LabelServiceName: "other-service",
			},
		},
		Ports: []discoveryV1.EndpointPort{{Port: &port8080}},
		Endpoints: []discoveryV1.Endpoint{{
			Addresses:  []string{"10.0.0.99"},
			Conditions: discoveryV1.EndpointConditions{Ready: &ready},
		}},
	}

	kubeClient := fake.NewClientBuilder().
		WithLists(&discoveryV1.EndpointSliceList{Items: []discoveryV1.EndpointSlice{*targetSlice, *unrelatedSlice}}).
		Build()

	s := metricsAPIScaler{
		kubeClient: kubeClient,
		metadata:   &metricsAPIScalerMetadata{},
		logger:     logr.Discard(),
	}

	urls, err := s.getEndpointsUrlsFromServiceURL(t.Context(), "http://my-service.my-namespace.svc:8080/metrics")
	assert.NoError(t, err)
	assert.Equal(t, []string{"http://10.0.0.1:8080/metrics"}, urls,
		"should only return endpoints from my-service, not other-service")
}

func TestGetEndpointsUrlsFromServiceURL_IPv6(t *testing.T) {
	ready := true
	port8080 := int32(8080)

	slice := &discoveryV1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-service-abc",
			Namespace: "my-namespace",
			Labels: map[string]string{
				discoveryV1.LabelServiceName: "my-service",
			},
		},
		AddressType: discoveryV1.AddressTypeIPv6,
		Ports:       []discoveryV1.EndpointPort{{Port: &port8080}},
		Endpoints: []discoveryV1.Endpoint{{
			Addresses:  []string{"2001:db8::1"},
			Conditions: discoveryV1.EndpointConditions{Ready: &ready},
		}},
	}

	kubeClient := fake.NewClientBuilder().
		WithLists(&discoveryV1.EndpointSliceList{Items: []discoveryV1.EndpointSlice{*slice}}).
		Build()

	s := metricsAPIScaler{
		kubeClient: kubeClient,
		metadata:   &metricsAPIScalerMetadata{},
		logger:     logr.Discard(),
	}

	urls, err := s.getEndpointsUrlsFromServiceURL(t.Context(), "http://my-service.my-namespace.svc:8080/metrics")
	assert.NoError(t, err)
	assert.Equal(t, []string{"http://[2001:db8::1]:8080/metrics"}, urls)

	// the port isn't in the endpoint slice: it's inferred from the scheme and left out of the URL
	urls, err = s.getEndpointsUrlsFromServiceURL(t.Context(), "http://my-service.my-namespace.svc/metrics")
	assert.NoError(t, err)
	assert.Equal(t, []string{"http://[2001:db8::1]/metrics"}, urls)
}

func TestGetEndpointsUrlsFromServiceURL_KeepsQueryString(t *testing.T) {
	ready := true
	port8080 := int32(8080)

	slice := func(name string, addressType discoveryV1.AddressType, address string) discoveryV1.EndpointSlice {
		return discoveryV1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "my-namespace",
				Labels: map[string]string{
					discoveryV1.LabelServiceName: "my-service",
				},
			},
			AddressType: addressType,
			Ports:       []discoveryV1.EndpointPort{{Port: &port8080}},
			Endpoints: []discoveryV1.Endpoint{{
				Addresses:  []string{address},
				Conditions: discoveryV1.EndpointConditions{Ready: &ready},
			}},
		}
	}

	tests := []struct {
		name       string
		slice      discoveryV1.EndpointSlice
		serviceURL string
		expected   []string
	}{
		{
			name:       "query string is kept",
			slice:      slice("my-service-ipv4", discoveryV1.AddressTypeIPv4, "10.0.0.1"),
			serviceURL: "http://my-service.my-namespace.svc:8080/metrics?family=app_queue_metrics",
			expected:   []string{"http://10.0.0.1:8080/metrics?family=app_queue_metrics"},
		},
		{
			name:       "repeated and encoded query parameters are kept as is",
			slice:      slice("my-service-ipv4", discoveryV1.AddressTypeIPv4, "10.0.0.1"),
			serviceURL: "http://my-service.my-namespace.svc:8080/metrics?a=1&b=x%2Fy&a=2&c=hello+world",
			expected:   []string{"http://10.0.0.1:8080/metrics?a=1&b=x%2Fy&a=2&c=hello+world"},
		},
		{
			name:       "query string is kept with an IPv6 endpoint",
			slice:      slice("my-service-ipv6", discoveryV1.AddressTypeIPv6, "2001:db8::1"),
			serviceURL: "http://my-service.my-namespace.svc:8080/metrics?family=a",
			expected:   []string{"http://[2001:db8::1]:8080/metrics?family=a"},
		},
		{
			name:       "query string is kept when the port is inferred from the scheme",
			slice:      slice("my-service-ipv4", discoveryV1.AddressTypeIPv4, "10.0.0.1"),
			serviceURL: "http://my-service.my-namespace.svc/metrics?family=a",
			expected:   []string{"http://10.0.0.1/metrics?family=a"},
		},
		{
			name:       "encoded path is kept",
			slice:      slice("my-service-ipv4", discoveryV1.AddressTypeIPv4, "10.0.0.1"),
			serviceURL: "http://my-service.my-namespace.svc:8080/api%2Fv1/metrics?family=a",
			expected:   []string{"http://10.0.0.1:8080/api%2Fv1/metrics?family=a"},
		},
		{
			name:       "userinfo and fragment are left out",
			slice:      slice("my-service-ipv4", discoveryV1.AddressTypeIPv4, "10.0.0.1"),
			serviceURL: "http://user:pass@my-service.my-namespace.svc:8080/metrics?family=a#fragment",
			expected:   []string{"http://10.0.0.1:8080/metrics?family=a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := fake.NewClientBuilder().
				WithLists(&discoveryV1.EndpointSliceList{Items: []discoveryV1.EndpointSlice{tt.slice}}).
				Build()

			s := metricsAPIScaler{
				kubeClient: kubeClient,
				metadata:   &metricsAPIScalerMetadata{},
				logger:     logr.Discard(),
			}

			urls, err := s.getEndpointsUrlsFromServiceURL(t.Context(), tt.serviceURL)
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, urls)
		})
	}
}

func TestGetMetricAPIServerRequest_APIKeyQueryKeepsEndpointQueryString(t *testing.T) {
	meta := &metricsAPIScalerMetadata{
		URL: "http://my-service.my-namespace.svc:8080/metrics?family=a",
		MetricsAPIAuth: &authentication.Config{
			Modes: []authentication.Type{authentication.APIKeyAuthType},
			APIKeyAuth: authentication.APIKeyAuth{
				APIKey:       "secret",
				Method:       methodValueQuery,
				KeyParamName: "token",
			},
		},
	}
	endpointURL := "http://10.0.0.1:8080/metrics?family=a"

	req, err := getMetricAPIServerRequest(t.Context(), meta, &endpointURL)
	assert.NoError(t, err)
	assert.Equal(t, "10.0.0.1:8080", req.URL.Host)
	assert.Equal(t, "/metrics", req.URL.Path)
	assert.Equal(t, "a", req.URL.Query().Get("family"))
	assert.Equal(t, "secret", req.URL.Query().Get("token"))
}

func TestGetEndpointsUrlsFromServiceURL_DualStack(t *testing.T) {
	ready := true
	port8080 := int32(8080)

	endpoint := func(address string) discoveryV1.Endpoint {
		return discoveryV1.Endpoint{
			Addresses:  []string{address},
			Conditions: discoveryV1.EndpointConditions{Ready: &ready},
		}
	}
	slice := func(name string, addressType discoveryV1.AddressType, endpoints ...discoveryV1.Endpoint) discoveryV1.EndpointSlice {
		return discoveryV1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "my-namespace",
				Labels: map[string]string{
					discoveryV1.LabelServiceName: "my-service",
				},
			},
			AddressType: addressType,
			Ports:       []discoveryV1.EndpointPort{{Port: &port8080}},
			Endpoints:   endpoints,
		}
	}
	// a dual-stack service has an endpoint slice per IP family, each listing every pod
	endpointSlices := &discoveryV1.EndpointSliceList{Items: []discoveryV1.EndpointSlice{
		slice("my-service-ipv4", discoveryV1.AddressTypeIPv4, endpoint("10.0.0.1"), endpoint("10.0.0.2")),
		slice("my-service-ipv6", discoveryV1.AddressTypeIPv6, endpoint("2001:db8::1"), endpoint("2001:db8::2")),
	}}

	tests := []struct {
		name       string
		ipFamilies []corev1.IPFamily
		expected   []string
	}{
		{
			name:       "IPv4 primary",
			ipFamilies: []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			expected:   []string{"http://10.0.0.1:8080/metrics", "http://10.0.0.2:8080/metrics"},
		},
		{
			name:       "IPv6 primary",
			ipFamilies: []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol},
			expected:   []string{"http://[2001:db8::1]:8080/metrics", "http://[2001:db8::2]:8080/metrics"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "my-service", Namespace: "my-namespace"},
				Spec:       corev1.ServiceSpec{IPFamilies: tt.ipFamilies},
			}
			kubeClient := fake.NewClientBuilder().
				WithObjects(service).
				WithLists(endpointSlices.DeepCopy()).
				Build()

			s := metricsAPIScaler{
				kubeClient: kubeClient,
				metadata:   &metricsAPIScalerMetadata{},
				logger:     logr.Discard(),
			}

			urls, err := s.getEndpointsUrlsFromServiceURL(t.Context(), "http://my-service.my-namespace.svc:8080/metrics")
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, urls)
		})
	}
}

func TestParseMetricsAPIMetadataIncludeUnreadyEndpointsRequiresAggregation(t *testing.T) {
	for _, setting := range []string{"false", "true"} {
		t.Run(setting, func(t *testing.T) {
			_, err := parseMetricsAPIMetadata(&scalersconfig.ScalerConfig{
				TriggerMetadata: map[string]string{
					"url":                     "http://workers.default.svc:8080/metrics",
					"valueLocation":           "active_connections",
					"targetValue":             "5",
					"includeUnreadyEndpoints": setting,
				},
			})
			if setting == "true" {
				require.ErrorContains(t, err, "includeUnreadyEndpoints requires aggregateFromKubeServiceEndpoints to be true")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGetMetricValueIncludeUnreadyEndpoints(t *testing.T) {
	trueCondition, falseCondition := true, false
	port := int32(8080)
	busy := discoveryV1.Endpoint{Addresses: []string{"10.0.0.2"}, Conditions: discoveryV1.EndpointConditions{Ready: &falseCondition, Serving: &falseCondition, Terminating: &falseCondition}}
	terminating := discoveryV1.Endpoint{Addresses: []string{"10.0.0.4"}, Conditions: discoveryV1.EndpointConditions{Ready: &trueCondition, Terminating: &trueCondition}}
	mixed := []discoveryV1.Endpoint{
		{Addresses: []string{"10.0.0.1"}, Conditions: discoveryV1.EndpointConditions{Ready: &trueCondition}},
		busy,
		{Addresses: []string{"10.0.0.3"}, Conditions: discoveryV1.EndpointConditions{Ready: &falseCondition}}, // Terminating may be nil.
		terminating, // publishNotReadyAddresses can leave a terminating endpoint ready.
		{Addresses: []string{"10.0.0.5"}, Conditions: discoveryV1.EndpointConditions{Ready: &falseCondition, Serving: &trueCondition, Terminating: &trueCondition}},
		{Addresses: []string{"10.0.0.6"}}, // Nil readiness is accepted by the existing filter.
		{Addresses: []string{"10.0.0.7"}, Conditions: discoveryV1.EndpointConditions{Terminating: &trueCondition}},
	}
	values := map[string]int{"10.0.0.1": 2, "10.0.0.2": 9, "10.0.0.3": 9, "10.0.0.4": 100, "10.0.0.5": 1000, "10.0.0.6": 0, "10.0.0.7": 1000}
	tests := []struct {
		name          string
		setting       string
		endpoints     []discoveryV1.Endpoint
		zeroOnNoReady bool
		scrapeFails   bool
		wantValue     float64
		wantErr       string
		wantScraped   []string
	}{
		{
			name: "default preserves readiness filtering", endpoints: mixed, wantValue: 1102,
			wantScraped: []string{"10.0.0.1", "10.0.0.4", "10.0.0.6", "10.0.0.7"},
		},
		{
			name: "explicit false preserves readiness filtering", setting: "false", endpoints: mixed, wantValue: 1102,
			wantScraped: []string{"10.0.0.1", "10.0.0.4", "10.0.0.6", "10.0.0.7"},
		},
		{
			name: "include busy pods but exclude terminating pods", setting: "true", endpoints: mixed, wantValue: 20,
			wantScraped: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.6"},
		},
		{
			name: "unready load is not zeroed", setting: "true", endpoints: []discoveryV1.Endpoint{busy}, zeroOnNoReady: true,
			wantValue: 9, wantScraped: []string{"10.0.0.2"},
		},
		{
			name: "terminating-only service returns error", setting: "true", endpoints: []discoveryV1.Endpoint{terminating},
			wantErr: "no endpoints URLs were given for the service name",
		},
		{
			name: "terminating-only service can return zero", setting: "true", endpoints: []discoveryV1.Endpoint{terminating}, zeroOnNoReady: true,
		},
		{
			name: "zero option does not hide scrape errors", setting: "true", endpoints: []discoveryV1.Endpoint{busy}, zeroOnNoReady: true, scrapeFails: true,
			wantErr: "could not get any metric successfully", wantScraped: []string{"10.0.0.2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			slice := &discoveryV1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Name: "workers-abc", Namespace: "default",
					Labels: map[string]string{discoveryV1.LabelServiceName: "workers"},
				},
				AddressType: discoveryV1.AddressTypeIPv4,
				Ports:       []discoveryV1.EndpointPort{{Port: &port}},
				Endpoints:   tt.endpoints,
			}
			metadata := map[string]string{
				"url":                               "http://workers.default.svc:8080/metrics",
				"valueLocation":                     "active_connections",
				"targetValue":                       "5",
				"aggregateFromKubeServiceEndpoints": "true",
				"aggregationType":                   "sum",
			}
			if tt.setting != "" {
				metadata["includeUnreadyEndpoints"] = tt.setting
			}
			if tt.zeroOnNoReady {
				metadata["zeroOnNoReadyEndpoints"] = "true"
			}
			scaler, err := NewMetricsAPIScaler(&scalersconfig.ScalerConfig{TriggerMetadata: metadata},
				fake.NewClientBuilder().WithObjects(slice).Build())
			require.NoError(t, err)
			s := scaler.(*metricsAPIScaler)
			transport := &MockHTTPRoundTripper{}
			for address, value := range values {
				status := http.StatusOK
				if tt.scrapeFails {
					status = http.StatusServiceUnavailable
				}
				transport.On("RoundTrip", mock.MatchedBy(func(r *http.Request) bool {
					return r.URL.Hostname() == address
				})).Return(&http.Response{
					StatusCode: status,
					Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"active_connections": %d}`, value))),
				}, nil)
			}
			s.httpClient.Transport = transport

			value, err := s.getMetricValue(t.Context())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantValue, value)
			transport.AssertNumberOfCalls(t, "RoundTrip", len(tt.wantScraped))
			for _, address := range tt.wantScraped {
				transport.AssertCalled(t, "RoundTrip", mock.MatchedBy(func(r *http.Request) bool {
					return r.URL.Hostname() == address
				}))
			}
		})
	}
}
