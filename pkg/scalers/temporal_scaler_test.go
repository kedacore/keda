package scalers

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/kedacore/keda/v2/pkg/metricscollector"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

var (
	temporalEndpoint  = "localhost:7233"
	temporalNamespace = "v2"
	temporalQueueName = "default"

	logger = logr.Discard()
)

type parseTemporalMetadataTestData struct {
	metadata map[string]string
	isError  bool
}

type temporalMetricIdentifier struct {
	metadataTestData *parseTemporalMetadataTestData
	triggerIndex     int
	name             string
}

var testTemporalMetadata = []parseTemporalMetadataTestData{
	// nothing passed
	{map[string]string{}, true},
	// Missing taskQueue, should fail
	{map[string]string{"endpoint": temporalEndpoint, "namespace": temporalNamespace}, true},
	// Missing namespace, should success
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName}, false},
	// Missing endpoint, should fail
	{map[string]string{"taskQueue": temporalQueueName, "namespace": temporalNamespace}, true},
	// invalid minConnectTimeout
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "minConnectTimeout": "-1"}, true},
	// All good.
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace}, false},
	// All good + activationLagThreshold
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "activationTargetQueueSize": "10"}, false},
	// workerDeploymentName without workerDeploymentBuildId
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "workerDeploymentName": "my-deploy"}, true},
	// workerDeploymentBuildId without workerDeploymentName
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "workerDeploymentBuildId": "v1"}, true},
	// buildId is rejected during parsing, so the combination never reaches Validate()
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "workerDeploymentName": "my-deploy", "workerDeploymentBuildId": "v1", "buildId": "v1"}, true},
	// selectAllActive is rejected during parsing, so the combination never reaches Validate()
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "workerDeploymentName": "my-deploy", "workerDeploymentBuildId": "v1", "selectAllActive": "true"}, true},
	// valid deployment config
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "workerDeploymentName": "my-deploy", "workerDeploymentBuildId": "v1"}, false},
	// legacy buildId is rejected as of v2.21
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "buildId": "v1"}, true},
	// workflowTaskQueueForCount without includeRunningWorkflowCount
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "workflowTaskQueueForCount": "wf-queue"}, true},
	// includeRunningWorkflowCount alone is valid
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "includeRunningWorkflowCount": "true"}, false},
	// includeRunningWorkflowCount + workflowTaskQueueForCount is valid
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "includeRunningWorkflowCount": "true", "workflowTaskQueueForCount": "wf-queue"}, false},
	// includeRunningWorkflowCount rejects unsafe characters in taskQueue
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": "bad queue' OR '1'='1", "namespace": temporalNamespace, "includeRunningWorkflowCount": "true"}, true},
	// selectAllActive is rejected as of v2.21
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "selectAllActive": "true"}, true},
	// selectUnversioned is rejected as of v2.21
	{map[string]string{"endpoint": temporalEndpoint, "taskQueue": temporalQueueName, "namespace": temporalNamespace, "selectUnversioned": "true"}, true},
}

var temporalMetricIdentifiers = []temporalMetricIdentifier{
	{&testTemporalMetadata[5], 0, "s0-temporal-v2-default"},
	{&testTemporalMetadata[5], 1, "s1-temporal-v2-default"},
	// deployment version: metric name includes workerDeploymentName + workerDeploymentBuildId
	{&testTemporalMetadata[11], 0, "s0-temporal-v2-default-my-deploy-v1"},
}

func TestTemporalParseMetadata(t *testing.T) {
	for _, testData := range testTemporalMetadata {
		metadata := &scalersconfig.ScalerConfig{TriggerMetadata: testData.metadata}
		_, err := parseTemporalMetadata(metadata, logger)

		if err != nil && !testData.isError {
			t.Error("Expected success but got err", err)
		}
		if err == nil && testData.isError {
			t.Error("Expected error but got success")
		}
	}
}

func TestTemporalGetMetricSpecForScaling(t *testing.T) {
	for _, testData := range temporalMetricIdentifiers {
		metadata, err := parseTemporalMetadata(&scalersconfig.ScalerConfig{
			TriggerMetadata: testData.metadataTestData.metadata,
			TriggerIndex:    testData.triggerIndex,
		}, logger)

		if err != nil {
			t.Fatal("Could not parse metadata:", err)
		}
		mockScaler := temporalScaler{
			metadata: metadata,
		}
		metricSpec := mockScaler.GetMetricSpecForScaling(context.Background())
		metricName := metricSpec[0].External.Metric.Name

		if metricName != testData.name {
			t.Error("Wrong External metric source name:", metricName)
		}
	}
}

func TestParseTemporalMetadata(t *testing.T) {
	cases := []struct {
		name        string
		metadata    map[string]string
		wantMeta    *temporalMetadata
		authParams  map[string]string
		resolvedEnv map[string]string
		wantErr     bool
	}{
		{
			name: "empty queue name",
			metadata: map[string]string{
				"endpoint":  "test:7233",
				"namespace": "default",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 0,
				MinConnectTimeout:         5,
				EnableTLS:                 true,
			},
			wantErr: true,
		},
		{
			name: "empty namespace",
			metadata: map[string]string{
				"endpoint":  "test:7233",
				"taskQueue": "testxx",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "testxx",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 0,
				MinConnectTimeout:         5,
				EnableTLS:                 true,
			},
			wantErr: false,
		},
		{
			name: "activationTargetQueueSize should not be 0",
			metadata: map[string]string{
				"endpoint":                  "test:7233",
				"namespace":                 "default",
				"taskQueue":                 "testxx",
				"activationTargetQueueSize": "12",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "testxx",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 12,
				MinConnectTimeout:         5,
				EnableTLS:                 true,
			},
			wantErr: false,
		},
		{
			name: "apiKey should not be empty",
			metadata: map[string]string{
				"endpoint":  "test:7233",
				"namespace": "default",
				"taskQueue": "testxx",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "testxx",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 0,
				APIKey:                    "test01",
				MinConnectTimeout:         5,
				EnableTLS:                 true,
			},
			authParams: map[string]string{
				"apiKey": "test01",
			},
			wantErr: false,
		},
		{
			name: "queue type should not be empty",
			metadata: map[string]string{
				"endpoint":   "test:7233",
				"namespace":  "default",
				"taskQueue":  "testxx",
				"queueTypes": "workflow,activity",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "testxx",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 0,
				QueueTypes:                []string{"workflow", "activity"},
				MinConnectTimeout:         5,
				EnableTLS:                 true,
			},
			wantErr: false,
		},
		{
			name: "read config from env",
			resolvedEnv: map[string]string{
				"endpoint":  "test:7233",
				"namespace": "default",
				"taskQueue": "testxx",
			},
			metadata: map[string]string{
				"endpointFromEnv":  "endpoint",
				"namespaceFromEnv": "namespace",
				"taskQueueFromEnv": "taskQueue",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "testxx",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 0,
				APIKey:                    "test01",
				MinConnectTimeout:         5,
				EnableTLS:                 true,
			},
			authParams: map[string]string{
				"apiKey": "test01",
			},
			wantErr: false,
		},
		{
			name: "apiKey provided",
			metadata: map[string]string{
				"endpoint":  "test:7233",
				"namespace": "default",
				"taskQueue": "testxx",
				"apiKey":    "test-api-key",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "testxx",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 0,
				APIKey:                    "test-api-key",
				MinConnectTimeout:         5,
				EnableTLS:                 true,
			},
			authParams: map[string]string{
				"apiKey": "test-api-key",
			},
			wantErr: false,
		},
		{
			name: "apiKey with enableTLS false (plaintext gRPC)",
			metadata: map[string]string{
				"endpoint":  "test:7233",
				"namespace": "default",
				"taskQueue": "testxx",
				"enableTLS": "false",
			},
			authParams: map[string]string{
				"apiKey": "test-api-key",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "testxx",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 0,
				APIKey:                    "test-api-key",
				MinConnectTimeout:         5,
				EnableTLS:                 false,
			},
			wantErr: false,
		},
		{
			name: "with tlsServerName",
			metadata: map[string]string{
				"endpoint":      "test:7233",
				"namespace":     "default",
				"taskQueue":     "testxx",
				"tlsServerName": "my-namespace.tmpr.cloud",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "testxx",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 0,
				MinConnectTimeout:         5,
				EnableTLS:                 true,
				TLSServerName:             "my-namespace.tmpr.cloud",
			},
			wantErr: false,
		},
		{
			name: "with tlsServerName and apiKey",
			metadata: map[string]string{
				"endpoint":      "test:7233",
				"namespace":     "default",
				"taskQueue":     "testxx",
				"tlsServerName": "my-namespace.tmpr.cloud",
			},
			authParams: map[string]string{
				"apiKey": "test01",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "testxx",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 0,
				APIKey:                    "test01",
				MinConnectTimeout:         5,
				EnableTLS:                 true,
				TLSServerName:             "my-namespace.tmpr.cloud",
			},
			wantErr: false,
		},
		{
			name: "with tlsServerName and certificate",
			metadata: map[string]string{
				"endpoint":      "test:7233",
				"namespace":     "default",
				"taskQueue":     "testxx",
				"tlsServerName": "my-namespace.tmpr.cloud",
			},
			authParams: map[string]string{
				"cert":        "cert-data",
				"key":         "key-data",
				"keyPassword": "password",
				"ca":          "ca-data",
			},
			wantMeta: &temporalMetadata{
				Endpoint:                  "test:7233",
				Namespace:                 "default",
				TaskQueue:                 "testxx",
				TargetQueueSize:           5,
				ActivationTargetQueueSize: 0,
				Cert:                      "cert-data",
				Key:                       "key-data",
				KeyPassword:               "password",
				CA:                        "ca-data",
				MinConnectTimeout:         5,
				EnableTLS:                 true,
				TLSServerName:             "my-namespace.tmpr.cloud",
			},
			wantErr: false,
		},
	}

	for _, testCase := range cases {
		c := testCase
		t.Run(c.name, func(t *testing.T) {
			config := &scalersconfig.ScalerConfig{
				TriggerMetadata: c.metadata,
				AuthParams:      c.authParams,
				ResolvedEnv:     c.resolvedEnv,
			}
			meta, err := parseTemporalMetadata(config, logger)
			if c.wantErr == true && err != nil {
				t.Log("Expected error, got err")
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, c.wantMeta, meta)
		})
	}
}

func TestTemporalDefaultQueueTypes(t *testing.T) {
	metadata, err := parseTemporalMetadata(&scalersconfig.ScalerConfig{
		TriggerMetadata: map[string]string{
			"endpoint": "localhost:7233", "taskQueue": "testcc",
		},
	}, logger)

	assert.NoError(t, err, "error should be nil")
	assert.Empty(t, metadata.QueueTypes, "queueTypes should be empty")

	assert.Len(t, getQueueTypes(metadata.QueueTypes), 3, "all queue types should be there")

	metadata.QueueTypes = []string{"workflow"}
	assert.Len(t, getQueueTypes(metadata.QueueTypes), 1, "only one type should be there")
}

func makeVersionTaskQueue(name string, qt enumspb.TaskQueueType, backlog int64) *workflowservice.DescribeWorkerDeploymentVersionResponse_VersionTaskQueue {
	return &workflowservice.DescribeWorkerDeploymentVersionResponse_VersionTaskQueue{
		Name:  name,
		Type:  qt,
		Stats: &taskqueuepb.TaskQueueStats{ApproximateBacklogCount: backlog},
	}
}

func TestSumDeploymentBacklog(t *testing.T) {
	all := []*workflowservice.DescribeWorkerDeploymentVersionResponse_VersionTaskQueue{
		makeVersionTaskQueue("queue-a", enumspb.TASK_QUEUE_TYPE_WORKFLOW, 10),
		makeVersionTaskQueue("queue-a", enumspb.TASK_QUEUE_TYPE_ACTIVITY, 20),
		makeVersionTaskQueue("queue-a", enumspb.TASK_QUEUE_TYPE_NEXUS, 5),
		makeVersionTaskQueue("queue-b", enumspb.TASK_QUEUE_TYPE_WORKFLOW, 100),
		{Name: "queue-a", Type: enumspb.TASK_QUEUE_TYPE_WORKFLOW, Stats: nil},
	}

	cases := []struct {
		name          string
		taskQueues    []*workflowservice.DescribeWorkerDeploymentVersionResponse_VersionTaskQueue
		taskQueueName string
		queueTypes    []string
		want          int64
	}{
		{
			name:       "no filters sums everything",
			taskQueues: all,
			want:       135,
		},
		{
			name:          "filter by task queue name",
			taskQueues:    all,
			taskQueueName: "queue-a",
			want:          35,
		},
		{
			name:       "filter by queue type workflow",
			taskQueues: all,
			queueTypes: []string{"workflow"},
			want:       110,
		},
		{
			name:          "filter by name and type",
			taskQueues:    all,
			taskQueueName: "queue-a",
			queueTypes:    []string{"activity"},
			want:          20,
		},
		{
			name:          "filter matches nothing",
			taskQueues:    all,
			taskQueueName: "nonexistent",
			want:          0,
		},
		{
			name:       "nil stats entry skipped",
			taskQueues: all,
			queueTypes: []string{"workflow"},
			// queue-a workflow=10, queue-a workflow with nil stats=skipped, queue-b workflow=100
			want: 110,
		},
		{
			name:       "multiple type filter",
			taskQueues: all,
			queueTypes: []string{"workflow", "activity"},
			want:       130,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sumDeploymentBacklog(tc.taskQueues, tc.taskQueueName, tc.queueTypes)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestScalerMode(t *testing.T) {
	cases := []struct {
		name string
		meta temporalMetadata
		want string
	}{
		{"no versioning fields", temporalMetadata{}, "unversioned"},
		{"workerDeploymentName set", temporalMetadata{WorkerDeploymentName: "d"}, "deployment-version"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, scalerMode(&tc.meta))
		})
	}
}

func TestRunningWorkflowCountQuery(t *testing.T) {
	cases := []struct {
		name    string
		meta    temporalMetadata
		want    string
		wantErr bool
	}{
		{
			name: "unversioned scopes with is null",
			meta: temporalMetadata{TaskQueue: "orders"},
			want: "ExecutionStatus = 'Running' AND TaskQueue = 'orders' AND TemporalWorkerDeploymentVersion is null",
		},
		{
			name: "deployment version scopes by TemporalWorkerDeploymentVersion using the v1.32+ colon delimiter",
			meta: temporalMetadata{TaskQueue: "orders", WorkerDeploymentName: "orders-svc", WorkerDeploymentBuildID: "v1"},
			want: "ExecutionStatus = 'Running' AND TaskQueue = 'orders' AND TemporalWorkerDeploymentVersion = 'orders-svc:v1'",
		},
		{
			name: "workflowTaskQueueForCount overrides taskQueue",
			meta: temporalMetadata{TaskQueue: "activities", WorkflowTaskQueueForCount: "workflows"},
			want: "ExecutionStatus = 'Running' AND TaskQueue = 'workflows' AND TemporalWorkerDeploymentVersion is null",
		},
		{
			name:    "unsafe task queue is rejected",
			meta:    temporalMetadata{TaskQueue: "bad' OR '1"},
			wantErr: true,
		},
		{
			name:    "unsafe deployment name is rejected",
			meta:    temporalMetadata{TaskQueue: "orders", WorkerDeploymentName: "bad name", WorkerDeploymentBuildID: "v1"},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &temporalScaler{metadata: &tc.meta}
			got, err := s.runningWorkflowCountQuery()
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestIsActiveWithoutBacklogVersionStatus(t *testing.T) {
	cases := []struct {
		name   string
		status enumspb.WorkerDeploymentVersionStatus
		want   bool
	}{
		{"draining stays active without hitting visibility", enumspb.WORKER_DEPLOYMENT_VERSION_STATUS_DRAINING, true},
		{"drained scales down", enumspb.WORKER_DEPLOYMENT_VERSION_STATUS_DRAINED, false},
		{"inactive scales down", enumspb.WORKER_DEPLOYMENT_VERSION_STATUS_INACTIVE, false},
		{"unspecified scales down", enumspb.WORKER_DEPLOYMENT_VERSION_STATUS_UNSPECIFIED, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &temporalScaler{
				metadata: &temporalMetadata{TaskQueue: "orders", WorkerDeploymentName: "orders-svc", WorkerDeploymentBuildID: "v1"},
				logger:   logger,
			}
			got := s.isActiveWithoutBacklog(context.Background(), true, tc.status)
			assert.Equal(t, tc.want, got)
		})
	}
}

func generateTemporalTestCertAndKey(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return string(certPEM), string(keyPEM)
}

func TestBuildTemporalTLSConfig(t *testing.T) {
	t.Run("apiKey + enableTLS=true produces non-nil TLS config", func(t *testing.T) {
		meta := &temporalMetadata{APIKey: "secret", EnableTLS: true}
		tlsCfg, err := buildTemporalTLSConfig(meta, logger)
		assert.NoError(t, err)
		assert.NotNil(t, tlsCfg)
	})
	t.Run("apiKey + enableTLS=false produces nil TLS config (plaintext)", func(t *testing.T) {
		meta := &temporalMetadata{APIKey: "secret", EnableTLS: false}
		tlsCfg, err := buildTemporalTLSConfig(meta, logger)
		assert.NoError(t, err)
		assert.Nil(t, tlsCfg)
	})
	t.Run("cert+key without apiKey always produces non-nil TLS config", func(t *testing.T) {
		certPEM, keyPEM := generateTemporalTestCertAndKey(t)
		meta := &temporalMetadata{Cert: certPEM, Key: keyPEM}
		tlsCfg, err := buildTemporalTLSConfig(meta, logger)
		assert.NoError(t, err)
		assert.NotNil(t, tlsCfg)
	})
	t.Run("apiKey + cert+key produces non-nil TLS config with client cert (mTLS + apiKey)", func(t *testing.T) {
		certPEM, keyPEM := generateTemporalTestCertAndKey(t)
		meta := &temporalMetadata{APIKey: "secret", EnableTLS: true, Cert: certPEM, Key: keyPEM}
		tlsCfg, err := buildTemporalTLSConfig(meta, logger)
		assert.NoError(t, err)
		assert.NotNil(t, tlsCfg)
		assert.NotEmpty(t, tlsCfg.Certificates, "client certificate must be present in TLS config")
	})
}

func TestBuildTemporalConnectionOptions(t *testing.T) {
	t.Run("apiKey + enableTLS=false disables TLS (plaintext)", func(t *testing.T) {
		meta := &temporalMetadata{APIKey: "secret", EnableTLS: false}
		opts, err := buildTemporalConnectionOptions(meta, nil, logger)
		assert.NoError(t, err)
		assert.Nil(t, opts.TLS)
		assert.True(t, opts.TLSDisabled, "TLSDisabled must be set, or the SDK enables TLS for the API key")
	})
	t.Run("no apiKey + enableTLS=false leaves TLSDisabled unset", func(t *testing.T) {
		meta := &temporalMetadata{EnableTLS: false}
		opts, err := buildTemporalConnectionOptions(meta, nil, logger)
		assert.NoError(t, err)
		assert.Nil(t, opts.TLS)
		assert.False(t, opts.TLSDisabled)
	})
	t.Run("apiKey + enableTLS=true keeps TLS", func(t *testing.T) {
		meta := &temporalMetadata{APIKey: "secret", EnableTLS: true}
		opts, err := buildTemporalConnectionOptions(meta, nil, logger)
		assert.NoError(t, err)
		assert.NotNil(t, opts.TLS)
		assert.False(t, opts.TLSDisabled)
	})
	t.Run("apiKey + cert+key + enableTLS=false keeps mTLS", func(t *testing.T) {
		certPEM, keyPEM := generateTemporalTestCertAndKey(t)
		meta := &temporalMetadata{APIKey: "secret", EnableTLS: false, Cert: certPEM, Key: keyPEM}
		opts, err := buildTemporalConnectionOptions(meta, nil, logger)
		assert.NoError(t, err)
		assert.NotNil(t, opts.TLS)
		assert.False(t, opts.TLSDisabled)
	})
}

func TestAuthType(t *testing.T) {
	cases := []struct {
		name string
		meta temporalMetadata
		want string
	}{
		{"nothing set", temporalMetadata{}, "none"},
		{"apiKey set", temporalMetadata{APIKey: "secret"}, "apiKey"},
		{"cert set", temporalMetadata{Cert: "cert-data"}, "mtls"},
		{"apiKey takes precedence over cert", temporalMetadata{APIKey: "secret", Cert: "cert-data"}, "apiKey"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, authType(&tc.meta))
		})
	}
}

var temporalPromMetricsOnce sync.Once

type fakeTemporalFrontend struct {
	workflowservice.UnimplementedWorkflowServiceServer
}

func (fakeTemporalFrontend) GetSystemInfo(context.Context, *workflowservice.GetSystemInfoRequest) (*workflowservice.GetSystemInfoResponse, error) {
	return &workflowservice.GetSystemInfoResponse{}, nil
}

func (fakeTemporalFrontend) DescribeTaskQueue(context.Context, *workflowservice.DescribeTaskQueueRequest) (*workflowservice.DescribeTaskQueueResponse, error) {
	return &workflowservice.DescribeTaskQueueResponse{
		Stats: &taskqueuepb.TaskQueueStats{ApproximateBacklogCount: 7},
	}, nil
}

func TestTemporalGRPCClientMetrics(t *testing.T) {
	temporalPromMetricsOnce.Do(func() {
		metricscollector.NewMetricsCollectors(metricscollector.Options{
			EnablePrometheusMetrics:     true,
			EnableHighCardinalityLabels: true,
		})
	})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	// nosemgrep: go.grpc.security.grpc-server-insecure-connection.grpc-server-insecure-connection
	server := grpc.NewServer()
	workflowservice.RegisterWorkflowServiceServer(server, fakeTemporalFrontend{})
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)

	// The collectors are process wide, so use a trigger name of our own to find this test's series.
	triggerName := fmt.Sprintf("temporal-metrics-%d", time.Now().UnixNano())
	config := &scalersconfig.ScalerConfig{
		TriggerType:             "temporal",
		TriggerName:             triggerName,
		ScalableObjectNamespace: "test-namespace",
		ScalableObjectName:      "test-scaledobject",
		TriggerMetadata: map[string]string{
			"endpoint":   lis.Addr().String(),
			"taskQueue":  "test-queue",
			"queueTypes": "workflow",
		},
	}

	scaler, err := NewTemporalScaler(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = scaler.Close(t.Context()) })

	metrics, _, err := scaler.GetMetricsAndActivity(t.Context(), "s0-temporal")
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	assert.EqualValues(t, 7, metrics[0].Value.Value())

	families, err := ctrlmetrics.Registry.Gather()
	require.NoError(t, err)
	labels := map[string]string{
		"grpc_type":       "unary",
		"grpc_service":    "temporal.api.workflowservice.v1.WorkflowService",
		"grpc_code":       "OK",
		"scaler":          "temporal",
		"namespace":       "test-namespace",
		"scaled_resource": "test-scaledobject",
		"trigger_name":    triggerName,
	}

	// The call made while connecting isn't tied to a metric, so its metric name is empty.
	labels["grpc_method"] = "GetSystemInfo"
	labels["metric_name"] = ""
	dial := findTemporalPromMetric(families, "keda_grpc_client_handled_total", labels)
	require.NotNil(t, dial, "GetSystemInfo should be recorded with the scaler labels")
	assert.EqualValues(t, 1, dial.GetCounter().GetValue())

	labels["grpc_method"] = "DescribeTaskQueue"
	labels["metric_name"] = "s0-temporal"
	describe := findTemporalPromMetric(families, "keda_grpc_client_handled_total", labels)
	require.NotNil(t, describe, "DescribeTaskQueue should be recorded with the scaler labels")
	assert.EqualValues(t, 1, describe.GetCounter().GetValue())
}

func findTemporalPromMetric(families []*dto.MetricFamily, name string, labels map[string]string) *dto.Metric {
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			matched := 0
			for _, label := range metric.GetLabel() {
				if want, ok := labels[label.GetName()]; ok && want == label.GetValue() {
					matched++
				}
			}
			if matched == len(labels) {
				return metric
			}
		}
	}
	return nil
}
