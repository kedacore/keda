package scalers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

type dynatraceMetadataTestData struct {
	metadata   map[string]string
	authParams map[string]string
	errorCase  bool
}

type dynatraceMetricIdentifier struct {
	metadataTestData *dynatraceMetadataTestData
	triggerIndex     int
	name             string
}

var testDynatraceMetadata = []dynatraceMetadataTestData{
	{map[string]string{}, map[string]string{}, true},
	// all properly formed for metricSelector
	{map[string]string{"threshold": "100", "from": "now-3d", "metricSelector": "MyCustomEvent:filter(eq(\"someProperty\",\"someValue\")):count:splitBy(\"dt.entity.process_group\"):fold"}, map[string]string{"host": "http://dummy:1234", "token": "dummy"}, false},
	// all properly formed for query
	{map[string]string{"threshold": "100", "query": "dql-query", "queryTimeoutSeconds": "300", "queryPollingWait": "30m", "queryPollingTries": "15"}, map[string]string{"host": "http://dummy:1234", "token": "dummy"}, false},
	// malformed threshold
	{map[string]string{"threshold": "abc", "from": "now-3d", "metricSelector": "MyCustomEvent:filter(eq(\"someProperty\",\"someValue\")):count:splitBy(\"dt.entity.process_group\"):fold"}, map[string]string{"host": "http://dummy:1234", "token": "dummy"}, true},
	// malformed activationThreshold
	{map[string]string{"activationThreshold": "abc", "threshold": "100", "from": "now-3d", "metricSelector": "MyCustomEvent:filter(eq(\"someProperty\",\"someValue\")):count:splitBy(\"dt.entity.process_group\"):fold"}, map[string]string{"host": "http://dummy:1234", "token": "dummy"}, true},
	// missing threshold
	{map[string]string{"metricSelector": "MyCustomEvent:filter(eq(\"someProperty\",\"someValue\")):count:splitBy(\"dt.entity.process_group\"):fold"}, map[string]string{"host": "http://dummy:1234", "token": "dummy"}, true},
	// missing metricsSelector and query
	{map[string]string{"threshold": "100"}, map[string]string{"host": "http://dummy:1234", "token": "dummy"}, true},
	// set metricsSelector and query
	{map[string]string{"threshold": "100", "metricSelector": "selector", "query": "query"}, map[string]string{"host": "http://dummy:1234", "token": "dummy"}, true},
	// set and query and from
	{map[string]string{"threshold": "100", "from": "now-3d", "query": "dql-query"}, map[string]string{"host": "http://dummy:1234", "token": "dummy"}, true},
	// missing token (must come from auth params)
	{map[string]string{"token": "foo", "threshold": "100", "from": "now-3d", "metricSelector": "MyCustomEvent:filter(eq(\"someProperty\",\"someValue\")):count:splitBy(\"dt.entity.process_group\"):fold"}, map[string]string{"host": "http://dummy:1234"}, true},
}

var dynatraceMetricIdentifiers = []dynatraceMetricIdentifier{
	{&testDynatraceMetadata[1], 0, "s0-dynatrace"},
	{&testDynatraceMetadata[1], 1, "s1-dynatrace"},
}

func TestDynatraceParseMetadata(t *testing.T) {
	for _, testData := range testDynatraceMetadata {
		_, err := parseDynatraceMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadata, AuthParams: testData.authParams})
		if err != nil && !testData.errorCase {
			fmt.Printf("X: %s", testData.metadata)
			t.Error("Expected success but got error", err)
		}
		if testData.errorCase && err == nil {
			fmt.Printf("X: %s", testData.metadata)
			t.Error("Expected error but got success")
		}
	}
}
func TestDynatraceGetMetricSpecForScaling(t *testing.T) {
	for _, testData := range dynatraceMetricIdentifiers {
		meta, err := parseDynatraceMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadataTestData.metadata, AuthParams: testData.metadataTestData.authParams, TriggerIndex: testData.triggerIndex})
		if err != nil {
			t.Fatal("Could not parse metadata:", err)
		}
		mockDynatraceScaler := dynatraceScaler{
			metadata:   meta,
			httpClient: nil,
		}

		metricSpec := mockDynatraceScaler.GetMetricSpecForScaling(context.Background())
		metricName := metricSpec[0].External.Metric.Name
		if metricName != testData.name {
			t.Error("Wrong External metric source name:", metricName)
		}
	}
}

func TestDynatraceGetMetricBySelector(t *testing.T) {
	testCases := []struct {
		name       string
		values     string
		wantMetric float64
		wantActive bool
		wantError  string
	}{
		{
			name:       "skips null buckets",
			values:     "[null, 42, null]",
			wantMetric: 42,
			wantActive: true,
		},
		{
			name:   "preserves zero as the first value",
			values: "[0, 5]",
		},
		{
			name:       "uses the oldest non-null value",
			values:     "[null, 7, 9]",
			wantMetric: 7,
			wantActive: true,
		},
		{
			name:       "uses a single value",
			values:     "[7]",
			wantMetric: 7,
			wantActive: true,
		},
		{
			name:      "errors when all buckets are null",
			values:    "[null, null]",
			wantError: "dynatrace response does not contain any non-null values for the metric series",
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				response := json.RawMessage(`{"result":[{"data":[{"values":` + tt.values + `}]}]}`)
				assert.NoError(t, json.NewEncoder(w).Encode(response))
			}))
			t.Cleanup(server.Close)

			scaler, err := NewDynatraceScaler(&scalersconfig.ScalerConfig{
				TriggerMetadata:   map[string]string{"threshold": "100", "metricSelector": "selector", "host": server.URL},
				AuthParams:        map[string]string{"token": "dummy"},
				GlobalHTTPTimeout: time.Minute,
			})
			require.NoError(t, err)

			metrics, active, err := scaler.GetMetricsAndActivity(t.Context(), "dynatrace")
			assert.Equal(t, tt.wantActive, active)
			if tt.wantError != "" {
				require.EqualError(t, err, tt.wantError)
				assert.Empty(t, metrics)
				return
			}
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			assert.Equal(t, tt.wantMetric, metrics[0].Value.AsFloat64Slow())
		})
	}
}

func TestDynatraceGetMetricByQuery(t *testing.T) {
	testCases := []struct {
		name                           string
		executeResponseFail            bool
		executeState                   string
		pollResponseFail               bool
		pollResponseAfter              int
		pollIntermediateState          string
		pollTerminalState              string
		pollNotificationType           string
		pollNotificationMessage        string
		pollNotificationMessagePresent bool
		expectedError                  string
		metricValue                    float64
		isError                        bool
	}{
		{
			name:                "value returned successfully on first poll",
			executeResponseFail: false,
			pollResponseFail:    false,
			pollResponseAfter:   0,
			metricValue:         100.1,
			isError:             false,
		},
		{
			name:                "value returned successfully on second poll",
			executeResponseFail: false,
			pollResponseFail:    false,
			pollResponseAfter:   1,
			metricValue:         200.2,
			isError:             false,
		},
		{
			name:                "value not returned during max polls",
			executeResponseFail: false,
			pollResponseFail:    false,
			pollResponseAfter:   3,
			isError:             true,
		},
		{
			name:                "execute fail",
			executeResponseFail: true,
			isError:             true,
		},
		{
			name:             "polling fail",
			pollResponseFail: true,
			isError:          true,
		},
		{
			name:                "value returned successfully when execute returns NOT_STARTED",
			executeState:        "NOT_STARTED",
			executeResponseFail: false,
			pollResponseFail:    false,
			pollResponseAfter:   0,
			metricValue:         300.3,
			isError:             false,
		},
		{
			name:                "execute returns unknown state returns error",
			executeState:        "UNKNOWN_STATE",
			executeResponseFail: false,
			isError:             true,
		},
		{
			name:                  "poll returns NOT_STARTED then SUCCEEDED",
			executeResponseFail:   false,
			pollResponseFail:      false,
			pollIntermediateState: "NOT_STARTED",
			pollResponseAfter:     1,
			metricValue:           400.4,
			isError:               false,
		},
		{
			name:                "poll returns FAILED",
			executeResponseFail: false,
			pollTerminalState:   "FAILED",
			isError:             true,
		},
		{
			name:                "poll returns CANCELLED",
			executeResponseFail: false,
			pollTerminalState:   "CANCELLED",
			isError:             true,
		},
		{
			name:                "poll returns RESULT_GONE",
			executeResponseFail: false,
			pollTerminalState:   "RESULT_GONE",
			isError:             true,
		},
		{
			name:                           "poll returns missing bucket permissions notification with message",
			pollNotificationType:           "MISSING_BUCKET_PERMISSIONS",
			pollNotificationMessage:        "No bucket permissions for table metrics.",
			pollNotificationMessagePresent: true,
			isError:                        true,
			expectedError:                  "error executing DQL query: No bucket permissions for table metrics.",
		},
		{
			name:                 "poll returns missing bucket permissions notification without message",
			pollNotificationType: "MISSING_BUCKET_PERMISSIONS",
			isError:              true,
			expectedError:        "error executing DQL query: missing bucket permissions",
		},
		{
			name:                           "poll returns missing bucket permissions notification with empty message",
			pollNotificationType:           "MISSING_BUCKET_PERMISSIONS",
			pollNotificationMessagePresent: true,
			isError:                        true,
			expectedError:                  "error executing DQL query: missing bucket permissions",
		},
		{
			name:                           "poll accepts metric for another notification type with permission message",
			pollNotificationType:           "OTHER_NOTIFICATION",
			pollNotificationMessage:        "No bucket permissions for table metrics.",
			pollNotificationMessagePresent: true,
			metricValue:                    100.1,
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			executeState := tt.executeState
			if executeState == "" {
				executeState = "RUNNING"
			}
			pollIntermediateState := tt.pollIntermediateState
			if pollIntermediateState == "" {
				pollIntermediateState = "RUNNING"
			}
			pollTerminalState := tt.pollTerminalState
			if pollTerminalState == "" {
				pollTerminalState = "SUCCEEDED"
			}
			pollingCount := 0
			var apiStub = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/platform/storage/query/v1/query:execute" {
					if tt.executeResponseFail {
						http.Error(w, "Bad Request", http.StatusBadRequest)
						return
					} else {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusAccepted)
						bytes, err := json.Marshal(dynatraceExecuteQueryResponse{
							State:        executeState,
							RequestToken: "token",
						})
						assert.NoError(t, err)
						_, err = w.Write(bytes)
						assert.NoError(t, err)
					}
				}
				if r.URL.Path == "/platform/storage/query/v1/query:poll" {
					if tt.pollResponseFail {
						http.Error(w, "Bad Request", http.StatusBadRequest)
						return
					} else {
						pollingCount++
						if pollingCount > tt.pollResponseAfter {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusOK)
							queryResponse := dynatraceQueryResponse{
								State: pollTerminalState,
							}
							queryResponse.Result.Records = []struct {
								R float64 `json:"r"`
							}{{R: tt.metricValue}}
							var response any = queryResponse
							if tt.pollNotificationType != "" {
								notification := map[string]any{
									"notificationType": tt.pollNotificationType,
									"severity":         "WARNING",
								}
								if tt.pollNotificationMessagePresent {
									notification["message"] = tt.pollNotificationMessage
								}
								response = map[string]any{
									"state": pollTerminalState,
									"result": map[string]any{
										"records": []map[string]any{{"r": tt.metricValue}},
										"metadata": map[string]any{
											"grail": map[string]any{
												"notifications": []map[string]any{notification},
											},
										},
									},
								}
							}
							bytes, err := json.Marshal(response)
							assert.NoError(t, err)
							_, err = w.Write(bytes)
							assert.NoError(t, err)
						} else {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusOK)
							bytes, err := json.Marshal(dynatraceQueryResponse{
								State: pollIntermediateState,
							})
							assert.NoError(t, err)
							_, err = w.Write(bytes)
							assert.NoError(t, err)
						}
					}
				}
			}))

			metadata := map[string]string{"threshold": "100", "query": "dql-query", "host": apiStub.URL, "queryPollingWait": "0s", "queryPollingTries": "2"}
			auth := map[string]string{"token": "123ws"}
			scaler, err := NewDynatraceScaler(&scalersconfig.ScalerConfig{TriggerMetadata: metadata, AuthParams: auth, TriggerIndex: 0, GlobalHTTPTimeout: time.Minute})
			if err != nil {
				t.Fatal("Could not start scaler:", err)
			}

			metric, _, err := scaler.GetMetricsAndActivity(t.Context(), "dummy")
			if tt.isError {
				assert.Error(t, err)
				if tt.expectedError != "" {
					assert.EqualError(t, err, tt.expectedError)
				}
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.metricValue, metric[0].Value.AsFloat64Slow())
			}
		})
	}
}
