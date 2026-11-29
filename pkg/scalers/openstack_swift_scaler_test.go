package scalers

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/stretchr/testify/assert"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

type parseOpenstackSwiftMetadataTestData struct {
	metadata map[string]string
}

type parseOpenstackSwiftAuthMetadataTestData struct {
	authMetadata map[string]string
}

type openstackSwiftMetricIdentifier struct {
	resolvedEnv          map[string]string
	metadataTestData     *parseOpenstackSwiftMetadataTestData
	authMetadataTestData *parseOpenstackSwiftAuthMetadataTestData
	scaledIndex          int
	name                 string
}

var openstackSwiftMetadataTestData = []parseOpenstackSwiftMetadataTestData{
	// Only required parameters
	{metadata: map[string]string{"containerName": "my-container"}},
	// Adding objectCount
	{metadata: map[string]string{"swiftURL": "http://localhost:8080/v1/my-account-id", "containerName": "my-container", "objectCount": "5"}},
	// Adding objectPrefix
	{metadata: map[string]string{"swiftURL": "http://localhost:8080/v1/my-account-id", "containerName": "my-container", "objectCount": "5", "objectPrefix": "my-prefix"}},
	// Adding objectDelimiter
	{metadata: map[string]string{"swiftURL": "http://localhost:8080/v1/my-account-id", "containerName": "my-container", "objectCount": "5", "objectDelimiter": "/"}},
	// Adding objectLimit
	{metadata: map[string]string{"swiftURL": "http://localhost:8080/v1/my-account-id", "containerName": "my-container", "objectCount": "5", "objectLimit": "1000"}},
	// Adding timeout
	{metadata: map[string]string{"swiftURL": "http://localhost:8080/v1/my-account-id", "containerName": "my-container", "objectCount": "5", "timeout": "2"}},
	// Adding onlyFiles
	{metadata: map[string]string{"swiftURL": "http://localhost:8080/v1/my-account-id", "containerName": "my-container", "onlyFiles": "true"}},
}

var openstackSwiftAuthMetadataTestData = []parseOpenstackSwiftAuthMetadataTestData{
	{authMetadata: map[string]string{"userID": "my-id", "password": "my-password", "projectID": "my-project-id", "authURL": "http://localhost:5000/v3/"}},
	{authMetadata: map[string]string{"appCredentialID": "my-app-credential-id", "appCredentialSecret": "my-app-credential-secret", "authURL": "http://localhost:5000/v3/"}},
}

var invalidOpenstackSwiftMetadataTestData = []parseOpenstackSwiftMetadataTestData{
	// Missing containerName
	{metadata: map[string]string{"swiftURL": "http://localhost:8080/v1/my-account-id", "objectCount": "5"}},
	// objectCount is not an integer value
	{metadata: map[string]string{"containerName": "my-container", "swiftURL": "http://localhost:8080/v1/my-account-id", "objectCount": "5.5"}},
	// activationObjectCount is not an integer value
	{metadata: map[string]string{"containerName": "my-container", "swiftURL": "http://localhost:8080/v1/my-account-id", "objectCount": "5", "activationObjectCount": "5.5"}},
	// timeout is not an integer value
	{metadata: map[string]string{"containerName": "my-container", "swiftURL": "http://localhost:8080/v1/my-account-id", "objectCount": "5", "timeout": "2.5"}},
	// onlyFiles is not a boolean value
	{metadata: map[string]string{"containerName": "my-container", "swiftURL": "http://localhost:8080/v1/my-account-id", "objectCount": "5", "onlyFiles": "yes"}},
}

var invalidOpenstackSwiftAuthMetadataTestData = []parseOpenstackSwiftAuthMetadataTestData{
	// Using Password method:

	// Missing userID
	{authMetadata: map[string]string{"password": "my-password", "projectID": "my-project-id", "authURL": "http://localhost:5000/v3/"}},
	// Missing password
	{authMetadata: map[string]string{"userID": "my-id", "projectID": "my-project-id", "authURL": "http://localhost:5000/v3/"}},
	// Missing projectID
	{authMetadata: map[string]string{"userID": "my-id", "password": "my-password", "authURL": "http://localhost:5000/v3/"}},
	// Missing authURL
	{authMetadata: map[string]string{"userID": "my-id", "password": "my-password", "projectID": "my-project-id"}},

	// Using Application Credentials method:

	// Missing appCredentialID
	{authMetadata: map[string]string{"appCredentialSecret": "my-app-credential-secret", "authURL": "http://localhost:5000/v3/"}},
	// Missing appCredentialSecret
	{authMetadata: map[string]string{"appCredentialID": "my-app-credential-id", "authURL": "http://localhost:5000/v3/"}},
	// Missing authURL
	{authMetadata: map[string]string{"appCredentialID": "my-app-credential-id", "appCredentialSecret": "my-app-credential-secret"}},
}

func TestOpenstackSwiftGetMetricSpecForScaling(t *testing.T) {
	testCases := []openstackSwiftMetricIdentifier{
		{nil, &openstackSwiftMetadataTestData[0], &openstackSwiftAuthMetadataTestData[0], 0, "s0-openstack-swift-my-container"},
		{nil, &openstackSwiftMetadataTestData[1], &openstackSwiftAuthMetadataTestData[0], 1, "s1-openstack-swift-my-container"},
		{nil, &openstackSwiftMetadataTestData[2], &openstackSwiftAuthMetadataTestData[0], 2, "s2-openstack-swift-my-container-my-prefix"},
		{nil, &openstackSwiftMetadataTestData[3], &openstackSwiftAuthMetadataTestData[0], 3, "s3-openstack-swift-my-container"},
		{nil, &openstackSwiftMetadataTestData[4], &openstackSwiftAuthMetadataTestData[0], 4, "s4-openstack-swift-my-container"},
		{nil, &openstackSwiftMetadataTestData[5], &openstackSwiftAuthMetadataTestData[0], 5, "s5-openstack-swift-my-container"},
		{nil, &openstackSwiftMetadataTestData[6], &openstackSwiftAuthMetadataTestData[0], 6, "s6-openstack-swift-my-container"},

		{nil, &openstackSwiftMetadataTestData[0], &openstackSwiftAuthMetadataTestData[1], 0, "s0-openstack-swift-my-container"},
		{nil, &openstackSwiftMetadataTestData[1], &openstackSwiftAuthMetadataTestData[1], 1, "s1-openstack-swift-my-container"},
		{nil, &openstackSwiftMetadataTestData[2], &openstackSwiftAuthMetadataTestData[1], 2, "s2-openstack-swift-my-container-my-prefix"},
		{nil, &openstackSwiftMetadataTestData[3], &openstackSwiftAuthMetadataTestData[1], 3, "s3-openstack-swift-my-container"},
		{nil, &openstackSwiftMetadataTestData[4], &openstackSwiftAuthMetadataTestData[1], 4, "s4-openstack-swift-my-container"},
		{nil, &openstackSwiftMetadataTestData[5], &openstackSwiftAuthMetadataTestData[1], 5, "s5-openstack-swift-my-container"},
		{nil, &openstackSwiftMetadataTestData[6], &openstackSwiftAuthMetadataTestData[1], 6, "s6-openstack-swift-my-container"},
	}

	for _, testData := range testCases {
		meta, err := parseOpenstackSwiftMetadata(&scalersconfig.ScalerConfig{ResolvedEnv: testData.resolvedEnv, TriggerMetadata: testData.metadataTestData.metadata, AuthParams: testData.authMetadataTestData.authMetadata, TriggerIndex: testData.scaledIndex})
		if err != nil {
			t.Fatal("Could not parse metadata:", err)
		}

		mockSwiftScaler := openstackSwiftScaler{"", meta, &gophercloud.ServiceClient{}, logr.Discard()}

		metricSpec := mockSwiftScaler.GetMetricSpecForScaling(context.Background())

		metricName := metricSpec[0].External.Metric.Name

		if metricName != testData.name {
			t.Error("Wrong External metric source name:", metricName)
		}
	}
}

func TestParseOpenstackSwiftMetadataForInvalidCases(t *testing.T) {
	testCases := []openstackSwiftMetricIdentifier{
		{nil, &invalidOpenstackSwiftMetadataTestData[0], &parseOpenstackSwiftAuthMetadataTestData{}, 0, "s0-missing containerName"},
		{nil, &invalidOpenstackSwiftMetadataTestData[1], &parseOpenstackSwiftAuthMetadataTestData{}, 1, "s1-objectCount is not an integer value"},
		{nil, &invalidOpenstackSwiftMetadataTestData[2], &parseOpenstackSwiftAuthMetadataTestData{}, 2, "s2-onlyFiles is not a boolean value"},
		{nil, &invalidOpenstackSwiftMetadataTestData[3], &parseOpenstackSwiftAuthMetadataTestData{}, 3, "s3-timeout is not an integer value"},
	}

	for _, testData := range testCases {
		t.Run(testData.name, func(pt *testing.T) {
			_, err := parseOpenstackSwiftMetadata(&scalersconfig.ScalerConfig{ResolvedEnv: testData.resolvedEnv, TriggerMetadata: testData.metadataTestData.metadata, AuthParams: testData.authMetadataTestData.authMetadata, TriggerIndex: testData.scaledIndex})
			assert.NotNil(t, err)
		})
	}
}

func TestParseOpenstackSwiftAuthenticationMetadataForInvalidCases(t *testing.T) {
	testCases := []openstackSwiftMetricIdentifier{
		{nil, &parseOpenstackSwiftMetadataTestData{}, &invalidOpenstackSwiftAuthMetadataTestData[0], 0, "s0-missing userID"},
		{nil, &parseOpenstackSwiftMetadataTestData{}, &invalidOpenstackSwiftAuthMetadataTestData[1], 1, "s1-missing password"},
		{nil, &parseOpenstackSwiftMetadataTestData{}, &invalidOpenstackSwiftAuthMetadataTestData[2], 2, "s2-missing projectID"},
		{nil, &parseOpenstackSwiftMetadataTestData{}, &invalidOpenstackSwiftAuthMetadataTestData[3], 3, "s3-missing authURL for password method"},
		{nil, &parseOpenstackSwiftMetadataTestData{}, &invalidOpenstackSwiftAuthMetadataTestData[4], 4, "s4-missing appCredentialID"},
		{nil, &parseOpenstackSwiftMetadataTestData{}, &invalidOpenstackSwiftAuthMetadataTestData[5], 5, "s5-missing appCredentialSecret"},
		{nil, &parseOpenstackSwiftMetadataTestData{}, &invalidOpenstackSwiftAuthMetadataTestData[6], 6, "s6-missing authURL for application credentials method"},
	}

	for _, testData := range testCases {
		t.Run(testData.name, func(pt *testing.T) {
			_, err := parseOpenstackSwiftMetadata(&scalersconfig.ScalerConfig{ResolvedEnv: testData.resolvedEnv, TriggerMetadata: testData.metadataTestData.metadata, AuthParams: testData.authMetadataTestData.authMetadata, TriggerIndex: testData.scaledIndex})
			assert.NotNil(t, err)
		})
	}
}

// newFakeSwiftContainer serves a container holding names: HEAD reports the
// object count, and GET lists the objects the way Swift does, applying the
// prefix, delimiter and limit query parameters.
func newFakeSwiftContainer(t *testing.T, container string, names []string) (*httptest.Server, *[]string) {
	t.Helper()
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		if r.URL.Path != "/v1/AUTH_test/"+container {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodHead {
			w.Header().Set("X-Container-Object-Count", strconv.Itoa(len(names)))
			w.WriteHeader(http.StatusNoContent)
			return
		}

		query := r.URL.Query()
		prefix, delimiter := query.Get("prefix"), query.Get("delimiter")
		limit, _ := strconv.Atoi(query.Get("limit"))
		var entries []map[string]string
		seen := map[string]bool{}
		for _, name := range names {
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			entry := map[string]string{"name": name}
			if i := strings.Index(name[len(prefix):], delimiter); delimiter != "" && i >= 0 {
				subdir := name[:len(prefix)+i+len(delimiter)]
				if seen[subdir] {
					continue
				}
				seen[subdir] = true
				entry = map[string]string{"subdir": subdir}
			}
			if limit > 0 && len(entries) == limit {
				break
			}
			entries = append(entries, entry)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		assert.NoError(t, json.NewEncoder(w).Encode(entries))
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func TestOpenstackSwiftGetMetricsAndActivity(t *testing.T) {
	names := []string{
		"jobs/", "jobs/a", "jobs/b",
		"logs/2026/1.log", "logs/2026/2.log",
		"readme.txt", "setup.sh", "tmp/", "z1", "z2",
	}

	for name, tc := range map[string]struct {
		metadata map[string]string
		want     int64
		request  string
	}{
		"no filter counts the whole container": {
			want:    10,
			request: "HEAD /v1/AUTH_test/work",
		},
		"objectPrefix": {
			metadata: map[string]string{"objectPrefix": "jobs/"},
			want:     3,
			request:  "GET /v1/AUTH_test/work?prefix=jobs%2F",
		},
		"objectPrefix and onlyFiles": {
			metadata: map[string]string{"objectPrefix": "jobs/", "onlyFiles": "true"},
			want:     2,
			request:  "GET /v1/AUTH_test/work?prefix=jobs%2F",
		},
		"objectDelimiter": {
			metadata: map[string]string{"objectDelimiter": "/"},
			want:     7,
			request:  "GET /v1/AUTH_test/work?delimiter=%2F",
		},
		"objectDelimiter and onlyFiles": {
			metadata: map[string]string{"objectDelimiter": "/", "onlyFiles": "true"},
			want:     4,
			request:  "GET /v1/AUTH_test/work?delimiter=%2F",
		},
		"objectPrefix and objectDelimiter": {
			metadata: map[string]string{"objectPrefix": "logs/", "objectDelimiter": "/"},
			want:     1,
			request:  "GET /v1/AUTH_test/work?delimiter=%2F&prefix=logs%2F",
		},
		"objectPrefix and objectLimit": {
			metadata: map[string]string{"objectPrefix": "jobs/", "objectLimit": "2"},
			want:     2,
			request:  "GET /v1/AUTH_test/work?limit=2&prefix=jobs%2F",
		},
		"onlyFiles applies objectLimit to the files": {
			metadata: map[string]string{"onlyFiles": "true", "objectLimit": "3"},
			want:     3,
			request:  "GET /v1/AUTH_test/work",
		},
		"objectLimit alone keeps the container count": {
			metadata: map[string]string{"objectLimit": "3"},
			want:     10,
			request:  "HEAD /v1/AUTH_test/work",
		},
	} {
		t.Run(name, func(t *testing.T) {
			server, requests := newFakeSwiftContainer(t, "work", names)

			metadata := map[string]string{"containerName": "work"}
			maps.Copy(metadata, tc.metadata)
			meta, err := parseOpenstackSwiftMetadata(&scalersconfig.ScalerConfig{
				TriggerMetadata: metadata,
				AuthParams: map[string]string{
					"authURL": "http://keystone:5000/v3", "userID": "user", "password": "secret", "projectID": "project",
				},
			})
			assert.NoError(t, err)

			scaler := &openstackSwiftScaler{
				metadata: meta,
				swiftClient: &gophercloud.ServiceClient{
					ProviderClient: &gophercloud.ProviderClient{HTTPClient: *server.Client()},
					Endpoint:       server.URL + "/v1/AUTH_test/",
				},
				logger: logr.Discard(),
			}

			metrics, active, err := scaler.GetMetricsAndActivity(context.Background(), "s0-openstack-swift-work")
			assert.NoError(t, err)
			assert.Len(t, metrics, 1)
			assert.Equal(t, tc.want, metrics[0].Value.Value())
			assert.True(t, active)
			assert.Equal(t, []string{tc.request}, *requests)
		})
	}
}

func TestParseOpenstackSwiftMetadataObjectLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		objectLimit string
		want        int
		wantErr     bool
	}{
		"unset":        {want: 0},
		"positive":     {objectLimit: "1000", want: 1000},
		"not a number": {objectLimit: "ten", wantErr: true},
		"negative":     {objectLimit: "-1", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			metadata := map[string]string{"containerName": "work"}
			if tc.objectLimit != "" {
				metadata["objectLimit"] = tc.objectLimit
			}
			meta, err := parseOpenstackSwiftMetadata(&scalersconfig.ScalerConfig{
				TriggerMetadata: metadata,
				AuthParams: map[string]string{
					"authURL": "http://keystone:5000/v3", "userID": "user", "password": "secret", "projectID": "project",
				},
			})
			if tc.wantErr {
				assert.ErrorContains(t, err, "objectLimit")
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.want, meta.objectLimit)
		})
	}
}

// timeout bounds the requests to Keystone and Swift, as documented.
func TestNewOpenstackSwiftScalerHonorsTimeout(t *testing.T) {
	release := make(chan struct{})
	keystone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(func() {
		close(release)
		keystone.Close()
	})

	start := time.Now()
	_, err := NewOpenstackSwiftScaler(context.Background(), &scalersconfig.ScalerConfig{
		TriggerMetadata: map[string]string{"containerName": "work", "timeout": "1"},
		AuthParams: map[string]string{
			"authURL": keystone.URL + "/v3", "userID": "user", "password": "secret", "projectID": "project",
		},
	})
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second, "the Keystone request didn't time out after 1s")
}
