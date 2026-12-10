package scalers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/oracle/oci-go-sdk/v65/common"
	ociqueue "github.com/oracle/oci-go-sdk/v65/queue"
	"github.com/stretchr/testify/assert"
	"go.uber.org/atomic"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	ociutils "github.com/kedacore/keda/v2/pkg/scalers/oci"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

const (
	testOCIQueueID     = "ocid1.queue.oc1.iad.amaaaaaaexamplequeue"
	testOCIQueueRegion = "us-ashburn-1"
	testOCIChannelID   = "channel-1"
)

type parseOCIQueueMetadataTestData struct {
	name       string
	metadata   map[string]string
	authParams map[string]string
	expected   *ociQueueMetadata
	isError    bool
}

var testOCIQueueMetadata = []parseOCIQueueMetadataTestData{
	{
		name:     "minimal metadata uses defaults",
		metadata: map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion},
		expected: &ociQueueMetadata{
			QueueID:               testOCIQueueID,
			Region:                testOCIQueueRegion,
			QueueLength:           5,
			ActivationQueueLength: 0,
			IncludeInFlight:       false,
		},
	},
	{
		name: "all optional metadata",
		metadata: map[string]string{
			"queueId":               testOCIQueueID,
			"region":                testOCIQueueRegion,
			"messagesEndpoint":      "https://cell-1.queue.messaging.us-ashburn-1.oci.oraclecloud.com",
			"channelId":             testOCIChannelID,
			"queueLength":           "10",
			"activationQueueLength": "3",
			"includeInFlight":       "true",
		},
		expected: &ociQueueMetadata{
			QueueID:               testOCIQueueID,
			Region:                testOCIQueueRegion,
			MessagesEndpoint:      "https://cell-1.queue.messaging.us-ashburn-1.oci.oraclecloud.com",
			ChannelID:             testOCIChannelID,
			QueueLength:           10,
			ActivationQueueLength: 3,
			IncludeInFlight:       true,
		},
	},
	{
		name:       "region from authParams",
		metadata:   map[string]string{"queueId": testOCIQueueID},
		authParams: map[string]string{"region": testOCIQueueRegion},
		expected: &ociQueueMetadata{
			QueueID:     testOCIQueueID,
			Region:      testOCIQueueRegion,
			QueueLength: 5,
		},
	},
	{
		name:     "missing queueId",
		metadata: map[string]string{"region": testOCIQueueRegion},
		isError:  true,
	},
	{
		name:     "missing region",
		metadata: map[string]string{"queueId": testOCIQueueID},
		isError:  true,
	},
	{
		name:     "invalid queueLength",
		metadata: map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "queueLength": "a"},
		isError:  true,
	},
	{
		name:     "zero queueLength",
		metadata: map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "queueLength": "0"},
		isError:  true,
	},
	{
		name:     "negative activationQueueLength",
		metadata: map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "activationQueueLength": "-1"},
		isError:  true,
	},
	{
		name:     "invalid includeInFlight",
		metadata: map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "includeInFlight": "maybe"},
		isError:  true,
	},
}

func TestOCIQueueParseMetadata(t *testing.T) {
	for _, testData := range testOCIQueueMetadata {
		t.Run(testData.name, func(t *testing.T) {
			meta, err := parseOCIQueueMetadata(&scalersconfig.ScalerConfig{
				TriggerMetadata: testData.metadata,
				AuthParams:      testData.authParams,
			})
			if testData.isError {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, testData.expected, meta)
		})
	}
}

func TestOCIQueueGetMetricSpecForScaling(t *testing.T) {
	testCases := []struct {
		name         string
		metadata     map[string]string
		triggerIndex int
		expected     string
	}{
		{
			name:         "queue only",
			metadata:     map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion},
			triggerIndex: 0,
			expected:     "s0-oci-queue-ocid1-queue-oc1-iad-amaaaaaaexamplequeue",
		},
		{
			name:         "queue with channel",
			metadata:     map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "channelId": testOCIChannelID},
			triggerIndex: 1,
			expected:     "s1-oci-queue-ocid1-queue-oc1-iad-amaaaaaaexamplequeue-channel-1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := parseOCIQueueMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: tc.metadata, TriggerIndex: tc.triggerIndex})
			assert.NoError(t, err)

			scaler := ociQueueScaler{metadata: meta, logger: logr.Discard()}
			metricSpec := scaler.GetMetricSpecForScaling(context.Background())
			assert.Equal(t, tc.expected, metricSpec[0].External.Metric.Name)
		})
	}
}

func generateOCITestPrivateKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	assert.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func ociTestAuthParams(t *testing.T) map[string]string {
	return map[string]string{
		"tenancyOcid": "ocid1.tenancy.oc1..example",
		"userOcid":    "ocid1.user.oc1..example",
		"fingerprint": "aa:bb:cc",
		"privateKey":  generateOCITestPrivateKey(t),
	}
}

type mockOCIQueueGetter struct {
	response ociqueue.GetQueueResponse
	err      error
	request  ociqueue.GetQueueRequest
}

func (m *mockOCIQueueGetter) GetQueue(_ context.Context, request ociqueue.GetQueueRequest) (ociqueue.GetQueueResponse, error) {
	m.request = request
	return m.response, m.err
}

func TestResolveOCIQueueMessagesEndpoint(t *testing.T) {
	testCases := []struct {
		name        string
		getter      *mockOCIQueueGetter
		expected    string
		errContains string
	}{
		{
			name: "endpoint returned",
			getter: &mockOCIQueueGetter{response: ociqueue.GetQueueResponse{
				Queue: ociqueue.Queue{MessagesEndpoint: common.String("https://cell-1.queue.messaging.us-ashburn-1.oci.oraclecloud.com")},
			}},
			expected: "https://cell-1.queue.messaging.us-ashburn-1.oci.oraclecloud.com",
		},
		{
			name:        "API error",
			getter:      &mockOCIQueueGetter{err: errors.New("NotAuthorizedOrNotFound")},
			errContains: "NotAuthorizedOrNotFound",
		},
		{
			name:        "nil endpoint",
			getter:      &mockOCIQueueGetter{},
			errContains: "has no messages endpoint",
		},
		{
			name: "empty endpoint",
			getter: &mockOCIQueueGetter{response: ociqueue.GetQueueResponse{
				Queue: ociqueue.Queue{MessagesEndpoint: common.String("")},
			}},
			errContains: "has no messages endpoint",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			endpoint, err := resolveOCIQueueMessagesEndpoint(context.Background(), tc.getter, testOCIQueueID)
			assert.Equal(t, testOCIQueueID, *tc.getter.request.QueueId)
			if tc.errContains != "" {
				assert.ErrorContains(t, err, tc.errContains)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, endpoint)
		})
	}
}

func TestNewOCIQueueStatsClient(t *testing.T) {
	testCases := []struct {
		name        string
		authParams  map[string]string
		podIdentity kedav1alpha1.AuthPodIdentity
		errContains string
	}{
		{
			name:       "API key credentials with messagesEndpoint",
			authParams: ociTestAuthParams(t),
		},
		{
			name:        "missing credentials",
			errContains: "missing OCI API key credentials",
		},
		{
			name:        "unsupported pod identity",
			authParams:  ociTestAuthParams(t),
			podIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderGCP},
			errContains: "not supported",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config := &scalersconfig.ScalerConfig{
				TriggerMetadata: map[string]string{
					"queueId":          testOCIQueueID,
					"region":           testOCIQueueRegion,
					"messagesEndpoint": "https://cell-1.queue.messaging.us-ashburn-1.oci.oraclecloud.com",
				},
				AuthParams:        tc.authParams,
				PodIdentity:       tc.podIdentity,
				GlobalHTTPTimeout: 3 * time.Second,
			}
			meta, err := parseOCIQueueMetadata(config)
			assert.NoError(t, err)

			client, err := newOCIQueueStatsClient(context.Background(), meta, config)
			if tc.errContains != "" {
				assert.ErrorContains(t, err, tc.errContains)
				assert.Nil(t, client)
				return
			}
			assert.NoError(t, err)

			sdkClient, ok := client.(*ociQueueSDKClient)
			if assert.True(t, ok) {
				assert.Equal(t, "https://cell-1.queue.messaging.us-ashburn-1.oci.oraclecloud.com", sdkClient.client.Host)
				assert.Same(t, sdkClient.httpClient, sdkClient.client.HTTPClient)
				assert.Equal(t, 3*time.Second, sdkClient.httpClient.Timeout)
				assert.Equal(t, uint(1), sdkClient.client.Configuration.RetryPolicy.MaximumNumberAttempts)
			}
			client.Close()
		})
	}
}

func TestOCIQueueSDKClientGetStats(t *testing.T) {
	testCases := []struct {
		name          string
		channelID     string
		statusCode    int
		body          string
		expected      ociQueueStats
		expectedCalls int
		isError       bool
		errContains   string
	}{
		{
			name:          "queue stats",
			statusCode:    http.StatusOK,
			body:          `{"queue":{"visibleMessages":12,"inFlightMessages":3},"dlq":{"visibleMessages":0,"inFlightMessages":0}}`,
			expected:      ociQueueStats{VisibleMessages: 12, InFlightMessages: 3},
			expectedCalls: 1,
		},
		{
			name:          "channel stats",
			channelID:     testOCIChannelID,
			statusCode:    http.StatusOK,
			body:          `{"queue":{"visibleMessages":4,"inFlightMessages":1},"dlq":{"visibleMessages":0,"inFlightMessages":0}}`,
			expected:      ociQueueStats{VisibleMessages: 4, InFlightMessages: 1},
			expectedCalls: 1,
		},
		{
			name:          "zero counters",
			statusCode:    http.StatusOK,
			body:          `{"queue":{"visibleMessages":0,"inFlightMessages":0},"dlq":{"visibleMessages":0,"inFlightMessages":0}}`,
			expected:      ociQueueStats{},
			expectedCalls: 1,
		},
		{
			name:          "missing visibleMessages is an error",
			statusCode:    http.StatusOK,
			body:          `{"queue":{"inFlightMessages":3},"dlq":{}}`,
			expectedCalls: 1,
			errContains:   "no visibleMessages",
		},
		{
			name:          "missing inFlightMessages is an error",
			statusCode:    http.StatusOK,
			body:          `{"queue":{"visibleMessages":12},"dlq":{}}`,
			expectedCalls: 1,
			errContains:   "no inFlightMessages",
		},
		{
			name:          "missing queue stats",
			statusCode:    http.StatusOK,
			body:          `{"dlq":{}}`,
			expectedCalls: 1,
			isError:       true,
		},
		{
			name:          "server error is not retried",
			statusCode:    http.StatusInternalServerError,
			body:          `{"code":"InternalServerError","message":"internal error"}`,
			expectedCalls: 1,
			isError:       true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			calls := atomic.NewInt32(0)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Inc()
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/20210201/queues/"+testOCIQueueID+"/stats", r.URL.Path)
				assert.Equal(t, tc.channelID, r.URL.Query().Get("channelId"))
				assert.Contains(t, r.Header.Get("Authorization"), `keyId="ocid1.tenancy.oc1..example/ocid1.user.oc1..example/aa:bb:cc"`)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_ = json.NewEncoder(w).Encode(json.RawMessage(tc.body))
			}))
			defer server.Close()

			creds := ociutils.CredentialsMetadata{
				TenancyOCID: "ocid1.tenancy.oc1..example",
				UserOCID:    "ocid1.user.oc1..example",
				Fingerprint: "aa:bb:cc",
				PrivateKey:  generateOCITestPrivateKey(t),
			}
			provider, err := ociutils.GetConfigurationProvider(testOCIQueueRegion, kedav1alpha1.AuthPodIdentity{}, creds)
			assert.NoError(t, err)

			client, err := newOCIQueueSDKClient(provider, server.URL, server.Client())
			assert.NoError(t, err)
			defer client.Close()

			stats, err := client.GetStats(context.Background(), testOCIQueueID, tc.channelID)
			assert.Equal(t, tc.expectedCalls, int(calls.Load()))
			if tc.errContains != "" {
				assert.ErrorContains(t, err, tc.errContains)
				return
			}
			if tc.isError {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, stats)
		})
	}
}

type mockOCIQueueStatsClient struct {
	stats     ociQueueStats
	err       error
	queueID   string
	channelID string
	closed    bool
}

func (m *mockOCIQueueStatsClient) GetStats(_ context.Context, queueID, channelID string) (ociQueueStats, error) {
	m.queueID = queueID
	m.channelID = channelID
	return m.stats, m.err
}

func (m *mockOCIQueueStatsClient) Close() {
	m.closed = true
}

func TestOCIQueueGetMetricsAndActivity(t *testing.T) {
	testCases := []struct {
		name           string
		metadata       map[string]string
		stats          ociQueueStats
		err            error
		expectedValue  int64
		expectedActive bool
		isError        bool
	}{
		{
			name:           "visible messages only",
			metadata:       map[string]string{},
			stats:          ociQueueStats{VisibleMessages: 12, InFlightMessages: 3},
			expectedValue:  12,
			expectedActive: true,
		},
		{
			name:           "include in-flight messages",
			metadata:       map[string]string{"includeInFlight": "true"},
			stats:          ociQueueStats{VisibleMessages: 12, InFlightMessages: 3},
			expectedValue:  15,
			expectedActive: true,
		},
		{
			name:           "only in-flight messages without includeInFlight is inactive",
			metadata:       map[string]string{},
			stats:          ociQueueStats{InFlightMessages: 3},
			expectedValue:  0,
			expectedActive: false,
		},
		{
			name:           "only in-flight messages with includeInFlight is active",
			metadata:       map[string]string{"includeInFlight": "true"},
			stats:          ociQueueStats{InFlightMessages: 3},
			expectedValue:  3,
			expectedActive: true,
		},
		{
			name:           "empty queue is inactive",
			metadata:       map[string]string{},
			stats:          ociQueueStats{},
			expectedValue:  0,
			expectedActive: false,
		},
		{
			name:           "queue length equal to activation threshold is inactive",
			metadata:       map[string]string{"activationQueueLength": "10"},
			stats:          ociQueueStats{VisibleMessages: 10},
			expectedValue:  10,
			expectedActive: false,
		},
		{
			name:           "queue length above activation threshold is active",
			metadata:       map[string]string{"activationQueueLength": "10"},
			stats:          ociQueueStats{VisibleMessages: 11},
			expectedValue:  11,
			expectedActive: true,
		},
		{
			name:     "API error",
			metadata: map[string]string{},
			err:      errors.New("NotAuthorizedOrNotFound"),
			isError:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			triggerMetadata := map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "channelId": testOCIChannelID}
			for k, v := range tc.metadata {
				triggerMetadata[k] = v
			}
			meta, err := parseOCIQueueMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: triggerMetadata})
			assert.NoError(t, err)

			client := &mockOCIQueueStatsClient{stats: tc.stats, err: tc.err}
			scaler := ociQueueScaler{metadata: meta, client: client, logger: logr.Discard()}

			metrics, active, err := scaler.GetMetricsAndActivity(context.Background(), "s0-oci-queue")
			assert.Equal(t, testOCIQueueID, client.queueID)
			assert.Equal(t, testOCIChannelID, client.channelID)
			if tc.isError {
				assert.ErrorContains(t, err, "NotAuthorizedOrNotFound")
				assert.False(t, active)
				assert.Empty(t, metrics)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.expectedActive, active)
			if assert.Len(t, metrics, 1) {
				assert.Equal(t, "s0-oci-queue", metrics[0].MetricName)
				assert.Equal(t, tc.expectedValue, metrics[0].Value.Value())
			}
		})
	}
}

func TestOCIQueueClose(t *testing.T) {
	client := &mockOCIQueueStatsClient{}
	scaler := ociQueueScaler{client: client, logger: logr.Discard()}

	assert.NoError(t, scaler.Close(context.Background()))
	assert.True(t, client.closed)

	nilClientScaler := ociQueueScaler{logger: logr.Discard()}
	assert.NoError(t, nilClientScaler.Close(context.Background()))
}
