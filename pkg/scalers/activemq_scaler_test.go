package scalers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

const (
	testInvalidRestAPITemplate = "testInvalidRestAPITemplate"
	defaultTargetQueueSize     = 10
)

type parseActiveMQMetadataTestData struct {
	name        string
	metadata    map[string]string
	authParams  map[string]string
	resolvedEnv map[string]string
	isError     bool
}

type activeMQMetricIdentifier struct {
	metadataTestData *parseActiveMQMetadataTestData
	triggerIndex     int
	name             string
}

// Setting metric identifier mock name
var activeMQMetricIdentifiers = []activeMQMetricIdentifier{
	{&testActiveMQMetadata[1], 0, "s0-activemq-testQueue"},
	{&testActiveMQMetadata[10], 1, "s1-activemq-testQueue"},
}

var testActiveMQMetadata = []parseActiveMQMetadataTestData{
	{
		name:       "nothing passed",
		metadata:   map[string]string{},
		authParams: map[string]string{},
		isError:    true,
	},
	{
		name: "properly formed metadata",
		metadata: map[string]string{
			"managementEndpoint":        "localhost:8161",
			"destinationName":           "testQueue",
			"brokerName":                "localhost",
			"targetQueueSize":           "10",
			"activationTargetQueueSize": "0",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		isError: false,
	},
	{
		name: "no metricName passed, metricName is generated from destinationName",
		metadata: map[string]string{
			"managementEndpoint": "localhost:8161",
			"destinationName":    "testQueue",
			"brokerName":         "localhost",
			"targetQueueSize":    "10",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		isError: false,
	},
	{
		name: "Invalid targetQueueSize using a string",
		metadata: map[string]string{
			"managementEndpoint": "localhost:8161",
			"destinationName":    "testQueue",
			"brokerName":         "localhost",
			"targetQueueSize":    "AA",
			"metricName":         "testMetricName",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		isError: true,
	},
	{
		name: "Invalid activatingTargetQueueSize using a string",
		metadata: map[string]string{
			"managementEndpoint":        "localhost:8161",
			"destinationName":           "testQueue",
			"brokerName":                "localhost",
			"targetQueueSize":           "10",
			"activationTargetQueueSize": "AA",
			"metricName":                "testMetricName",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		isError: true,
	},
	{
		name: "missing management endpoint should fail",
		metadata: map[string]string{
			"destinationName": "testQueue",
			"brokerName":      "localhost",
			"targetQueueSize": "10",
			"metricName":      "testMetricName",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		isError: true,
	},
	{
		name: "missing destination name, should fail",
		metadata: map[string]string{
			"managementEndpoint": "localhost:8161",
			"brokerName":         "localhost",
			"targetQueueSize":    "10",
			"metricName":         "testMetricName",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		isError: true,
	},
	{
		name: "missing broker name, should fail",
		metadata: map[string]string{
			"managementEndpoint": "localhost:8161",
			"destinationName":    "testQueue",
			"targetQueueSize":    "10",
			"metricName":         "testMetricName",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		isError: true,
	},
	{
		name: "missing username, should fail",
		metadata: map[string]string{
			"managementEndpoint": "localhost:8161",
			"destinationName":    "testQueue",
			"brokerName":         "localhost",
			"targetQueueSize":    "10",
			"metricName":         "testMetricName",
		},
		authParams: map[string]string{
			"password": "pass123",
		},
		isError: true,
	},
	{
		name: "missing password, should fail",
		metadata: map[string]string{
			"managementEndpoint": "localhost:8161",
			"destinationName":    "testQueue",
			"brokerName":         "localhost",
			"targetQueueSize":    "10",
			"metricName":         "testMetricName",
		},
		authParams: map[string]string{
			"username": "testUsername",
		},
		isError: true,
	},
	{
		name: "properly formed metadata with restAPITemplate",
		metadata: map[string]string{
			"restAPITemplate": "http://localhost:8161/api/jolokia/read/org.apache.activemq:type=Broker,brokerName=localhost,destinationType=Queue,destinationName=testQueue/QueueSize",
			"targetQueueSize": "10",
			"metricName":      "testMetricName",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		isError: false,
	},
	{
		name: "invalid restAPITemplate, should fail",
		metadata: map[string]string{
			"restAPITemplate": testInvalidRestAPITemplate,
			"targetQueueSize": "10",
			"metricName":      "testMetricName",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		isError: true,
	},
	{
		name: "missing username, should fail",
		metadata: map[string]string{
			"restAPITemplate": "http://localhost:8161/api/jolokia/read/org.apache.activemq:type=Broker,brokerName=localhost,destinationType=Queue,destinationName=testQueue/QueueSize",
			"targetQueueSize": "10",
			"metricName":      "testMetricName",
		},
		authParams: map[string]string{
			"password": "pass123",
		},
		isError: true,
	},
	{
		name: "missing password, should fail",
		metadata: map[string]string{
			"restAPITemplate": "http://localhost:8161/api/jolokia/read/org.apache.activemq:type=Broker,brokerName=localhost,destinationType=Queue,destinationName=testQueue/QueueSize",
			"targetQueueSize": "10",
			"metricName":      "testMetricName",
		},
		authParams: map[string]string{
			"username": "testUsername",
		},
		isError: true,
	},
	{
		name: "managementEndpoint from authParams",
		metadata: map[string]string{
			"destinationName": "testQueue",
			"brokerName":      "localhost",
			"targetQueueSize": "10",
		},
		authParams: map[string]string{
			"managementEndpoint": "localhost:8161",
			"username":           "testUsername",
			"password":           "pass123",
		},
		isError: false,
	},
	{
		name: "managementEndpoint from a resolved environment variable",
		metadata: map[string]string{
			"managementEndpointFromEnv": "ACTIVEMQ_MANAGEMENT_ENDPOINT",
			"destinationName":           "testQueue",
			"brokerName":                "localhost",
			"targetQueueSize":           "10",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		resolvedEnv: map[string]string{
			"ACTIVEMQ_MANAGEMENT_ENDPOINT": "localhost:8161",
		},
		isError: false,
	},
}

func TestActiveMQDefaultCorsHeader(t *testing.T) {
	metadata := map[string]string{"managementEndpoint": "localhost:8161", "destinationName": "queue1", "brokerName": "broker-activemq", "username": "myUserName", "password": "myPassword"}
	meta, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: metadata, AuthParams: nil})

	if err != nil {
		t.Error("Expected success but got error", err)
	}
	if meta.CorsHeader != "http://localhost:8161" {
		t.Errorf("Expected http://localhost:8161 but got %s", meta.CorsHeader)
	}
}

func TestActiveMQCorsHeader(t *testing.T) {
	metadata := map[string]string{"managementEndpoint": "localhost:8161", "destinationName": "queue1", "brokerName": "broker-activemq", "username": "myUserName", "password": "myPassword", "corsHeader": "test"}
	meta, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: metadata, AuthParams: nil})

	if err != nil {
		t.Error("Expected success but got error", err)
	}
	if meta.CorsHeader != "test" {
		t.Errorf("Expected test but got %s", meta.CorsHeader)
	}
}

func TestParseActiveMQMetadata(t *testing.T) {
	for _, testData := range testActiveMQMetadata {
		t.Run(testData.name, func(t *testing.T) {
			metadata, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadata, AuthParams: testData.authParams, ResolvedEnv: testData.resolvedEnv})
			if err != nil && !testData.isError {
				t.Error("Expected success but got error", err)
			}
			if testData.isError && err == nil {
				t.Error("Expected error but got success")
			}
			if metadata != nil && metadata.Password != "" && metadata.Password != testData.authParams["password"] {
				t.Error("Expected password from configuration but found something else: ", metadata.Password)
				fmt.Println(testData)
			}
		})
	}
}

// TypedConfig turns a panic in Validate into an error, so these cases check
// the parsed values and the error text, not only whether there is an error.
func TestActiveMQRestAPITemplateParsing(t *testing.T) {
	const prefix = "http://localhost:8161/api/jolokia/read/org.apache.activemq"
	tests := []struct {
		name                        string
		template                    string
		wantBroker, wantDestination string
		wantErr                     string
	}{
		{
			name:            "complete",
			template:        prefix + ":type=Broker,brokerName=localhost,destinationType=Queue,destinationName=testQueue/QueueSize",
			wantBroker:      "localhost",
			wantDestination: "testQueue",
		},
		{
			name:            "encoded comma in a value",
			template:        prefix + ":type=Broker,brokerName=localhost,destinationType=Queue,destinationName=q%2Cr/QueueSize",
			wantBroker:      "localhost",
			wantDestination: "q,r",
		},
		{
			name:            "encoded separators",
			template:        prefix + "%3Atype%3DBroker%2CbrokerName%3Dlocalhost%2CdestinationType%3DQueue%2CdestinationName%3DtestQueue/QueueSize",
			wantBroker:      "localhost",
			wantDestination: "testQueue",
		},
		{
			name:            "encoded commas",
			template:        prefix + ":type=Broker%2CbrokerName=localhost%2CdestinationType=Queue%2CdestinationName=testQueue/QueueSize",
			wantBroker:      "localhost",
			wantDestination: "testQueue",
		},
		{
			name:            "encoded colon and a colon in a value",
			template:        prefix + "%3Atype=Broker,brokerName=localhost,destinationType=Queue,destinationName=q:r/QueueSize",
			wantBroker:      "localhost",
			wantDestination: "q:r",
		},
		{
			name:            "colon in a value",
			template:        prefix + ":type=Broker,brokerName=localhost,destinationType=Queue,destinationName=q:r/QueueSize",
			wantBroker:      "localhost",
			wantDestination: "q:r",
		},
		{
			name:     "no destinationName",
			template: prefix + ":type=Broker,brokerName=localhost/QueueSize",
			wantErr:  "no destinationName is given",
		},
		{
			name:     "no brokerName",
			template: prefix + ":type=Broker,destinationType=Queue,destinationName=testQueue/QueueSize",
			wantErr:  "no brokerName given",
		},
		{
			name:     "no properties",
			template: prefix,
			wantErr:  "no destinationName is given",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{
				TriggerMetadata: map[string]string{"restAPITemplate": tt.template},
				AuthParams:      map[string]string{"username": "testUsername", "password": "pass123"},
			})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseActiveMQMetadata() error = %v, want an error containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseActiveMQMetadata() error = %v, want nil", err)
			}
			if meta.BrokerName != tt.wantBroker || meta.DestinationName != tt.wantDestination {
				t.Errorf("parseActiveMQMetadata() broker, destination = %s, %s, want %s, %s",
					meta.BrokerName, meta.DestinationName, tt.wantBroker, tt.wantDestination)
			}
		})
	}
}

func TestActiveMQManagementEndpointSources(t *testing.T) {
	tests := []struct {
		name       string
		metadata   map[string]string
		authParams map[string]string
		expected   string
	}{
		{
			name:       "from trigger metadata",
			metadata:   map[string]string{"managementEndpoint": "metadata:8161", "destinationName": "testQueue", "brokerName": "localhost"},
			authParams: map[string]string{"username": "testUsername", "password": "pass123"},
			expected:   "metadata:8161",
		},
		{
			name:       "from authParams",
			metadata:   map[string]string{"destinationName": "testQueue", "brokerName": "localhost"},
			authParams: map[string]string{"managementEndpoint": "auth:8161", "username": "testUsername", "password": "pass123"},
			expected:   "auth:8161",
		},
		{
			name:       "trigger metadata wins over authParams",
			metadata:   map[string]string{"managementEndpoint": "metadata:8161", "destinationName": "testQueue", "brokerName": "localhost"},
			authParams: map[string]string{"managementEndpoint": "auth:8161", "username": "testUsername", "password": "pass123"},
			expected:   "metadata:8161",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			meta, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: test.metadata, AuthParams: test.authParams})
			if err != nil {
				t.Fatal("Expected success but got error", err)
			}
			if meta.ManagementEndpoint != test.expected {
				t.Errorf("Expected %s but got %s", test.expected, meta.ManagementEndpoint)
			}
		})
	}
}

var testDefaultTargetQueueSize = []parseActiveMQMetadataTestData{
	{
		name: "properly formed metadata",
		metadata: map[string]string{
			"managementEndpoint": "localhost:8161",
			"destinationName":    "testQueue",
			"brokerName":         "localhost",
		},
		authParams: map[string]string{
			"username": "testUsername",
			"password": "pass123",
		},
		isError: false,
	},
}

func TestParseDefaultTargetQueueSize(t *testing.T) {
	for _, testData := range testDefaultTargetQueueSize {
		t.Run(testData.name, func(t *testing.T) {
			metadata, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadata, AuthParams: testData.authParams, ResolvedEnv: testData.resolvedEnv})
			switch {
			case err != nil && !testData.isError:
				t.Error("Expected success but got error", err)
			case testData.isError && err == nil:
				t.Error("Expected error but got success")
			case metadata.TargetQueueSize != defaultTargetQueueSize:
				t.Error("Expected default targetQueueSize =", defaultTargetQueueSize, "but got", metadata.TargetQueueSize)
			}
		})
	}
}

func TestActiveMQGetMetricSpecForScaling(t *testing.T) {
	for _, testData := range activeMQMetricIdentifiers {
		ctx := context.Background()
		metadata, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadataTestData.metadata, AuthParams: testData.metadataTestData.authParams, TriggerIndex: testData.triggerIndex})
		if err != nil {
			t.Fatal("Could not parse metadata:", err)
		}
		mockActiveMQScaler := activeMQScaler{
			metadata:   metadata,
			httpClient: http.DefaultClient,
		}

		metricSpec := mockActiveMQScaler.GetMetricSpecForScaling(ctx)
		metricName := metricSpec[0].External.Metric.Name
		if metricName != testData.name {
			t.Errorf("Wrong External metric source name: %s, expected: %s", metricName, testData.name)
		}
	}
}

type getMonitoringEndpointTestData struct {
	metadata map[string]string
	expected string
}

var getMonitoringEndpointData = []getMonitoringEndpointTestData{
	{
		expected: "http://localhost:8161/api/jolokia/read/org.apache.activemq:type=Broker,brokerName=localhost,destinationType=Queue,destinationName=testQueue/QueueSize",
		metadata: map[string]string{
			"managementEndpoint": "localhost:8161",
			"destinationName":    "testQueue",
			"brokerName":         "localhost",
			"targetQueueSize":    "10",
		},
	},
	{
		expected: "https://myBrokerHost:8162/api/jolokia/read/org.apache.activemq:type=Broker,brokerName=myBrokerName,destinationType=Queue,destinationName=keda-test/QueueSize",
		metadata: map[string]string{
			"targetQueueSize": "10",
			"restAPITemplate": "https://myBrokerHost:8162/api/jolokia/read/org.apache.activemq:type=Broker,brokerName=myBrokerName,destinationType=Queue,destinationName=keda-test/QueueSize",
		},
	},
}

func TestActiveMQGetMonitoringEndpoint(t *testing.T) {
	authParams := map[string]string{
		"username": "testUsername",
		"password": "pass123",
	}
	for _, testData := range getMonitoringEndpointData {
		metadata, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadata, AuthParams: authParams, TriggerIndex: 0})
		if err != nil {
			t.Fatal("Could not parse metadata:", err)
		}
		mockActiveMQScaler := activeMQScaler{
			metadata:   metadata,
			httpClient: http.DefaultClient,
		}

		endpoint, err := mockActiveMQScaler.getMonitoringEndpoint()
		if err != nil {
			t.Fatal("Could not get the endpoint:", err)
		}

		if endpoint != testData.expected {
			t.Errorf("Wrong endpoint: %s, expected: %s", endpoint, testData.expected)
		}
	}
}

func TestActiveMQUsePostSendsJolokiaReadRequest(t *testing.T) {
	var gotMethod, gotPath, gotContentType, gotOrigin string
	var gotBody jolokiaReadRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		gotOrigin = r.Header.Get("Origin")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"value":7,"status":200,"timestamp":1}`))
	}))
	defer server.Close()

	metadata, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{
		TriggerMetadata: map[string]string{
			"managementEndpoint": server.Listener.Addr().String(),
			"brokerName":         "myBrokerName",
			"destinationName":    "keda-test",
			"corsHeader":         "http://keda.example",
			"usePost":            "true",
		},
		AuthParams: map[string]string{"username": "u", "password": "p"},
	})
	if err != nil {
		t.Fatal("Could not parse metadata:", err)
	}
	scaler := activeMQScaler{metadata: metadata, httpClient: server.Client()}

	count, err := scaler.getQueueMessageCount(context.Background())
	if err != nil {
		t.Fatal("Could not get the queue size:", err)
	}

	if count != 7 {
		t.Errorf("Wrong queue size: %d, expected 7", count)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("Wrong method: %s, expected POST", gotMethod)
	}
	if gotPath != "/api/jolokia" {
		t.Errorf("Wrong path: %s, expected /api/jolokia", gotPath)
	}
	if gotContentType != "application/json" {
		t.Errorf("Wrong Content-Type: %s", gotContentType)
	}
	if gotOrigin != "http://keda.example" {
		t.Errorf("Wrong Origin: %s", gotOrigin)
	}
	expectedBody := jolokiaReadRequest{
		Type:      "read",
		MBean:     "org.apache.activemq:type=Broker,brokerName=myBrokerName,destinationType=Queue,destinationName=keda-test",
		Attribute: "QueueSize",
	}
	if gotBody != expectedBody {
		t.Errorf("Wrong body: %+v, expected %+v", gotBody, expectedBody)
	}
}

func TestActiveMQUsePostKeepsCustomJMXDomain(t *testing.T) {
	metadata, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{
		TriggerMetadata: map[string]string{
			"managementEndpoint": "localhost:8161",
			"brokerName":         "myBrokerName",
			"destinationName":    "keda-test",
			"usePost":            "true",
			"restAPITemplate":    "http://localhost:8161/api/jolokia/read/my.custom.domain:type=Broker,brokerName=myBrokerName,destinationType=Queue,destinationName=keda-test/QueueSize",
		},
		AuthParams: map[string]string{"username": "u", "password": "p"},
	})
	if err != nil {
		t.Fatal("Could not parse metadata:", err)
	}
	scaler := activeMQScaler{metadata: metadata, httpClient: http.DefaultClient}

	endpoint, body, err := scaler.getJolokiaPostRequest()
	if err != nil {
		t.Fatal("Could not build the POST request:", err)
	}
	if endpoint != "http://localhost:8161/api/jolokia" {
		t.Errorf("Wrong endpoint: %s", endpoint)
	}
	var request jolokiaReadRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal("Could not decode the request body:", err)
	}
	if request.MBean != "my.custom.domain:type=Broker,brokerName=myBrokerName,destinationType=Queue,destinationName=keda-test" {
		t.Errorf("Wrong mbean: %s", request.MBean)
	}
	if request.Attribute != "QueueSize" {
		t.Errorf("Wrong attribute: %s", request.Attribute)
	}
}

func TestActiveMQUsePostParsesTheReadURL(t *testing.T) {
	for _, tc := range []struct {
		name         string
		template     string
		wantEndpoint string
		wantMBean    string
	}{
		{
			name:         "query parameters stay on the endpoint",
			template:     "http://localhost:8161/api/jolokia/read/org.apache.activemq:type=Broker,brokerName=b,destinationType=Queue,destinationName=q/QueueSize?ignoreErrors=true",
			wantEndpoint: "http://localhost:8161/api/jolokia?ignoreErrors=true",
			wantMBean:    "org.apache.activemq:type=Broker,brokerName=b,destinationType=Queue,destinationName=q",
		},
		{
			name:         "jolokia escapes are decoded",
			template:     "http://localhost:8161/api/jolokia/read/org.apache.activemq:type=Broker,brokerName=b,destinationType=Queue,destinationName=a!/b!!c/QueueSize",
			wantEndpoint: "http://localhost:8161/api/jolokia",
			wantMBean:    "org.apache.activemq:type=Broker,brokerName=b,destinationType=Queue,destinationName=a/b!c",
		},
		{
			name:         "jolokia escapes are decoded when the path has a space",
			template:     "http://localhost:8161/api/jolokia/read/org.apache.activemq:type=Broker,brokerName=b,destinationType=Queue,destinationName=a!/b c/QueueSize",
			wantEndpoint: "http://localhost:8161/api/jolokia",
			wantMBean:    "org.apache.activemq:type=Broker,brokerName=b,destinationType=Queue,destinationName=a/b c",
		},
		{
			name:         "percent-encoded jolokia escapes are decoded",
			template:     "http://localhost:8161/api/jolokia/read/org.apache.activemq:type=Broker,brokerName=b,destinationType=Queue,destinationName=a%21%2Fb%20c/QueueSize",
			wantEndpoint: "http://localhost:8161/api/jolokia",
			wantMBean:    "org.apache.activemq:type=Broker,brokerName=b,destinationType=Queue,destinationName=a/b c",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadata, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{
				TriggerMetadata: map[string]string{
					"managementEndpoint": "localhost:8161",
					"brokerName":         "b",
					"destinationName":    "q",
					"usePost":            "true",
					"restAPITemplate":    tc.template,
				},
				AuthParams: map[string]string{"username": "u", "password": "p"},
			})
			if err != nil {
				t.Fatal("Could not parse metadata:", err)
			}
			scaler := activeMQScaler{metadata: metadata, httpClient: http.DefaultClient}

			endpoint, body, err := scaler.getJolokiaPostRequest()
			if err != nil {
				t.Fatal("Could not build the POST request:", err)
			}
			if endpoint != tc.wantEndpoint {
				t.Errorf("Wrong endpoint: %s, expected %s", endpoint, tc.wantEndpoint)
			}
			var request jolokiaReadRequest
			if err := json.Unmarshal(body, &request); err != nil {
				t.Fatal("Could not decode the request body:", err)
			}
			if request.MBean != tc.wantMBean {
				t.Errorf("Wrong mbean: %s, expected %s", request.MBean, tc.wantMBean)
			}
			if request.Attribute != "QueueSize" {
				t.Errorf("Wrong attribute: %s, expected QueueSize", request.Attribute)
			}
		})
	}
}

func TestActiveMQUsePostRequiresReadURL(t *testing.T) {
	metadata, err := parseActiveMQMetadata(&scalersconfig.ScalerConfig{
		TriggerMetadata: map[string]string{
			"managementEndpoint": "localhost:8161",
			"brokerName":         "myBrokerName",
			"destinationName":    "keda-test",
			"usePost":            "true",
			"restAPITemplate":    "http://localhost:8161/api/other/org.apache.activemq:type=Broker,brokerName=myBrokerName,destinationType=Queue,destinationName=keda-test/QueueSize?token=secret",
		},
		AuthParams: map[string]string{"username": "u", "password": "p"},
	})
	if err != nil {
		t.Fatal("Could not parse metadata:", err)
	}
	scaler := activeMQScaler{metadata: metadata, httpClient: http.DefaultClient}

	_, _, err = scaler.getJolokiaPostRequest()
	if err == nil {
		t.Fatal("Expected an error for a URL without /read/")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("Expected the error not to include the configured URL, got: %s", err)
	}
}
