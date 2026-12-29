package scalers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v2 "k8s.io/api/autoscaling/v2"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

const nodecodeUsageWithPlan = `{"object":"usage","pays":"plan","plan":{"name":"founders","label":"Founders Base","left":41188,"requests":42000,"threads":4,"running":0,"ends_at":"2027-01-11T00:00:00Z"},"balance":[],"running":0}`

const nodecodeUsageWithoutPlan = `{"object":"usage","pays":"balance","plan":null,"balance":[{"currency":"eur","micros":12400000}],"running":0}`

type parseNodecodeMetadataTestData struct {
	metadata   map[string]string
	authParams map[string]string
	isError    bool
}

var testNodecodeMetadata = []parseNodecodeMetadataTestData{
	// all properly formed, api key in the auth params
	{map[string]string{}, map[string]string{"apiKey": "sk-nc-test"}, false},
	// api key only in the trigger metadata
	{map[string]string{"apiKey": "sk-nc-test"}, map[string]string{}, false},
	// the API URL, the target and the activation threshold set
	{map[string]string{"nodecodeAPIURL": "https://api.nodecode.ai/v1/", "targetRequestsLeft": "500", "activationRequestsLeft": "10", "unsafeSsl": "true"}, map[string]string{"apiKey": "sk-nc-test"}, false},
	// no api key
	{map[string]string{}, map[string]string{}, true},
	// malformed targetRequestsLeft
	{map[string]string{"targetRequestsLeft": "one"}, map[string]string{"apiKey": "sk-nc-test"}, true},
	// zero targetRequestsLeft
	{map[string]string{"targetRequestsLeft": "0"}, map[string]string{"apiKey": "sk-nc-test"}, true},
	// negative activationRequestsLeft
	{map[string]string{"activationRequestsLeft": "-1"}, map[string]string{"apiKey": "sk-nc-test"}, true},
}

func TestNodecodeParseMetadata(t *testing.T) {
	for _, testData := range testNodecodeMetadata {
		_, err := parseNodecodeMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadata, AuthParams: testData.authParams})
		if err != nil && !testData.isError {
			t.Error("Expected success but got error", err)
		}
		if testData.isError && err == nil {
			t.Error("Expected error but got success")
		}
	}
}

func TestNodecodeParseMetadataDefaults(t *testing.T) {
	meta, err := parseNodecodeMetadata(&scalersconfig.ScalerConfig{AuthParams: map[string]string{"apiKey": "sk-nc-test"}})
	require.NoError(t, err)
	assert.Equal(t, "https://api.nodecode.ai/v1", meta.NodecodeAPIURL)
	assert.Equal(t, int64(defaultTargetRequestsLeft), meta.TargetRequestsLeft)
	assert.Equal(t, int64(0), meta.ActivationRequestsLeft)
	assert.False(t, meta.UnsafeSsl)

	meta, err = parseNodecodeMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: map[string]string{"nodecodeAPIURL": "https://api.nodecode.ai/v1/"}, AuthParams: map[string]string{"apiKey": "sk-nc-test"}})
	require.NoError(t, err)
	assert.Equal(t, "https://api.nodecode.ai/v1", meta.NodecodeAPIURL)
}

func TestNodecodeGetMetricSpecForScaling(t *testing.T) {
	for _, triggerIndex := range []int{0, 1} {
		meta, err := parseNodecodeMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: map[string]string{"targetRequestsLeft": "500"}, AuthParams: map[string]string{"apiKey": "sk-nc-test"}, TriggerIndex: triggerIndex})
		require.NoError(t, err)

		scaler := &nodecodeScaler{metadata: meta, metricType: v2.AverageValueMetricType}
		metricSpec := scaler.GetMetricSpecForScaling(context.Background())
		assert.Equal(t, []v2.MetricSpec{{
			Type: externalMetricType,
			External: &v2.ExternalMetricSource{
				Metric: v2.MetricIdentifier{Name: GenerateMetricNameWithIndex(triggerIndex, "nodecode")},
				Target: GetMetricTarget(v2.AverageValueMetricType, 500),
			},
		}}, metricSpec)
	}
}

func TestNodecodeRequestsLeft(t *testing.T) {
	cases := []struct {
		name          string
		statusCode    int
		body          string
		checkAuth     bool
		expectedValue int64
		expectedError string
	}{
		{
			name:          "a plan with requests left",
			statusCode:    http.StatusOK,
			body:          nodecodeUsageWithPlan,
			checkAuth:     true,
			expectedValue: 41188,
		},
		{
			name:          "an account without a plan",
			statusCode:    http.StatusOK,
			body:          nodecodeUsageWithoutPlan,
			expectedError: "has no plan",
		},
		{
			name:          "an invalid API key",
			statusCode:    http.StatusUnauthorized,
			body:          `{"error":{"type":"invalid_api_key","message":"Invalid API key."}}`,
			checkAuth:     true,
			expectedError: "Invalid API key.",
		},
		{
			name:          "a body that is not JSON",
			statusCode:    http.StatusBadGateway,
			body:          `<html>bad gateway</html>`,
			expectedError: "not JSON",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/usage", r.URL.Path)
				if tc.checkAuth {
					assert.Equal(t, "Bearer sk-nc-test", r.Header.Get("Authorization"))
				}
				w.WriteHeader(tc.statusCode)
				// nosemgrep: no-direct-write-to-responsewriter
				_, err := w.Write([]byte(tc.body))
				require.NoError(t, err)
			}))
			defer server.Close()

			scaler := &nodecodeScaler{
				metadata: &nodecodeMetadata{
					APIKey:                 "sk-nc-test",
					NodecodeAPIURL:         server.URL,
					TargetRequestsLeft:     500,
					ActivationRequestsLeft: 0,
				},
				httpClient: server.Client(),
				logger:     InitializeLogger(&scalersconfig.ScalerConfig{}, "nodecode_scaler_test"),
			}

			value, err := scaler.requestsLeft(context.Background())
			if tc.expectedError != "" {
				assert.ErrorContains(t, err, tc.expectedError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.expectedValue, value)
		})
	}
}

func TestNodecodeGetMetricsAndActivity(t *testing.T) {
	body := nodecodeUsageWithPlan
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		// nosemgrep: no-direct-write-to-responsewriter
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	newScaler := func(activation int64) *nodecodeScaler {
		return &nodecodeScaler{
			metadata: &nodecodeMetadata{
				APIKey:                 "sk-nc-test",
				NodecodeAPIURL:         server.URL,
				TargetRequestsLeft:     500,
				ActivationRequestsLeft: activation,
			},
			httpClient: server.Client(),
			logger:     InitializeLogger(&scalersconfig.ScalerConfig{}, "nodecode_scaler_test"),
		}
	}

	metrics, active, err := newScaler(0).GetMetricsAndActivity(context.Background(), "s0-nodecode")
	require.NoError(t, err)
	assert.True(t, active)
	require.Len(t, metrics, 1)
	assert.Equal(t, "s0-nodecode", metrics[0].MetricName)
	assert.Equal(t, int64(41188), metrics[0].Value.Value())

	// An activation threshold above the requests left deactivates the scaler.
	_, active, err = newScaler(50000).GetMetricsAndActivity(context.Background(), "s0-nodecode")
	require.NoError(t, err)
	assert.False(t, active)

	// A plan with no requests left is inactive.
	body = `{"object":"usage","pays":"plan","plan":{"left":0,"requests":42000},"running":0}`
	metrics, active, err = newScaler(0).GetMetricsAndActivity(context.Background(), "s0-nodecode")
	require.NoError(t, err)
	assert.False(t, active)
	assert.Equal(t, int64(0), metrics[0].Value.Value())
}
