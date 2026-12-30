//go:build e2e
// +build e2e

package apache_iggy_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/apache/iggy/foreign/go/client/tcp"
	iggcon "github.com/apache/iggy/foreign/go/contracts"
	"github.com/joho/godotenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"

	. "github.com/kedacore/keda/v2/tests/helper"
)

// Load environment variables from .env file
var _ = godotenv.Load("../../.env")

const (
	testName = "apache-iggy-test"

	// Seconds between two checks of a replica count.
	waitInterval = 2
	// 2 minutes: a cold pull of the Iggy image, then the 5 second readiness delay.
	serverReadyIterations = 60
	// 2 minutes: a cold image pull, one 5 second poll and up to three 15 second HPA
	// steps, because the scale up policy at most doubles the replicas each period.
	scaleOutIterations = 60
	// 10 minutes: normally one 5 second poll and the pod shutdown, with room for a
	// slow cluster. Each check is 10 seconds apart.
	scaleInIterations = 60
	scaleInInterval   = 10

	// The first poll follows the ScaledObject within seconds. The rest is for a slow cluster.
	idlePollTimeout = time.Minute

	// Six 5 second polls without a change from zero, or while the lag is persistent.
	noChangeSeconds = 30
	// Four 15 second HPA periods without going past the partitions that have lag.
	noScaleOutSeconds = 60
)

var (
	testNamespace    = fmt.Sprintf("%s-ns", testName)
	deploymentName   = fmt.Sprintf("%s-deployment", testName)
	scaledObjectName = fmt.Sprintf("%s-so", testName)
	iggyServerName   = fmt.Sprintf("%s-server", testName)
	iggyServiceName  = fmt.Sprintf("%s-service", testName)
	secretName       = fmt.Sprintf("%s-secret", testName)
	triggerAuthName  = fmt.Sprintf("%s-ta", testName)

	iggyServerAddress = fmt.Sprintf("%s.%s.svc.cluster.local:8090", iggyServiceName, testNamespace)
	iggyImage         = "apache/iggy:0.10.0"

	streamName = "test-stream"

	// Topics: each test scenario gets its own topic to avoid cross-test interference
	basicTopic                      = "basic-topic"
	zeroInvalidOffsetTopic          = "zero-invalid-offset-topic"
	oneInvalidOffsetTopic           = "one-invalid-offset-topic"
	persistentLagTopic              = "persistent-lag-topic"
	limitPartitionsTopic            = "limit-partitions-topic"
	evenDistributionTopic           = "even-distribution-topic"
	topicPartitions                 = 3
	evenDistributionTopicPartitions = 10

	groupName = "test-group"
)

type templateData struct {
	TestNamespace                      string
	DeploymentName                     string
	ScaledObjectName                   string
	IggyServerName                     string
	IggyServiceName                    string
	IggyServerAddress                  string
	IggyImage                          string
	SecretName                         string
	TriggerAuthName                    string
	StreamID                           string
	TopicID                            string
	ConsumerGroupID                    string
	ScaleToZeroOnInvalid               string
	ExcludePersistentLag               string
	LimitToPartitionsWithLag           string
	EnsureEvenDistributionOfPartitions string
}

const (
	iggyServerDeploymentTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.IggyServerName}}
  namespace: {{.TestNamespace}}
spec:
  replicas: 1
  selector:
    matchLabels:
      app: {{.IggyServerName}}
  template:
    metadata:
      labels:
        app: {{.IggyServerName}}
    spec:
      containers:
      - name: iggy-server
        image: {{.IggyImage}}
        env:
        - name: POD_IP
          valueFrom:
            fieldRef:
              fieldPath: status.podIP
        - name: IGGY_ROOT_USERNAME
          value: iggy
        - name: IGGY_ROOT_PASSWORD
          value: iggy
        - name: IGGY_TCP_ADDRESS
          value: 0.0.0.0:8090
        - name: IGGY_NODE_ADVERTISED_ADDRESS
          value: $(POD_IP)
        # The server uses io_uring, which the default seccomp profile blocks.
        securityContext:
          seccompProfile:
            type: Unconfined
          capabilities:
            add:
            - IPC_LOCK
        ports:
        - containerPort: 8090
          name: tcp
        readinessProbe:
          tcpSocket:
            port: 8090
          initialDelaySeconds: 5
          periodSeconds: 5
`

	iggyServiceTemplate = `apiVersion: v1
kind: Service
metadata:
  name: {{.IggyServiceName}}
  namespace: {{.TestNamespace}}
spec:
  selector:
    app: {{.IggyServerName}}
  ports:
  - port: 8090
    targetPort: 8090
    name: tcp
`

	secretTemplate = `apiVersion: v1
kind: Secret
metadata:
  name: {{.SecretName}}
  namespace: {{.TestNamespace}}
type: Opaque
stringData:
  username: iggy
  password: iggy
`

	triggerAuthTemplate = `apiVersion: keda.sh/v1alpha1
kind: TriggerAuthentication
metadata:
  name: {{.TriggerAuthName}}
  namespace: {{.TestNamespace}}
spec:
  secretTargetRef:
  - parameter: username
    name: {{.SecretName}}
    key: username
  - parameter: password
    name: {{.SecretName}}
    key: password
`

	targetDeploymentTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.DeploymentName}}
  namespace: {{.TestNamespace}}
  labels:
    app: {{.DeploymentName}}
spec:
  replicas: 0
  selector:
    matchLabels:
      app: {{.DeploymentName}}
  template:
    metadata:
      labels:
        app: {{.DeploymentName}}
    spec:
      containers:
      - name: consumer
        image: busybox
        command: ["sleep", "infinity"]
`

	scaledObjectTemplate = `apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{.ScaledObjectName}}
  namespace: {{.TestNamespace}}
  labels:
    app: {{.DeploymentName}}
spec:
  pollingInterval: 5
  cooldownPeriod: 0
  scaleTargetRef:
    name: {{.DeploymentName}}
  advanced:
    horizontalPodAutoscalerConfig:
      behavior:
        scaleUp:
          stabilizationWindowSeconds: 0
          policies:
          - type: Percent
            value: 100
            periodSeconds: 15
        scaleDown:
          stabilizationWindowSeconds: 0
          policies:
          - type: Percent
            value: 100
            periodSeconds: 15
  triggers:
  - type: apache-iggy
    authenticationRef:
      name: {{.TriggerAuthName}}
    metadata:
      serverAddress: {{.IggyServerAddress}}
      streamId: '{{.StreamID}}'
      topicId: '{{.TopicID}}'
      consumerGroupId: '{{.ConsumerGroupID}}'
      lagThreshold: '1'
      activationLagThreshold: '1'
`

	// Note: activationLagThreshold is intentionally omitted (defaults to 0) so that
	// lag=1 from the invalid-offset fallback path triggers activation (1 > 0 = true).
	invalidOffsetScaledObjectTemplate = `apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{.ScaledObjectName}}
  namespace: {{.TestNamespace}}
  labels:
    app: {{.DeploymentName}}
spec:
  pollingInterval: 5
  cooldownPeriod: 0
  scaleTargetRef:
    name: {{.DeploymentName}}
  advanced:
    horizontalPodAutoscalerConfig:
      behavior:
        scaleUp:
          stabilizationWindowSeconds: 0
          policies:
          - type: Percent
            value: 100
            periodSeconds: 15
        scaleDown:
          stabilizationWindowSeconds: 0
          policies:
          - type: Percent
            value: 100
            periodSeconds: 15
  triggers:
  - type: apache-iggy
    authenticationRef:
      name: {{.TriggerAuthName}}
    metadata:
      serverAddress: {{.IggyServerAddress}}
      streamId: '{{.StreamID}}'
      topicId: '{{.TopicID}}'
      consumerGroupId: '{{.ConsumerGroupID}}'
      lagThreshold: '1'
      scaleToZeroOnInvalidOffset: '{{.ScaleToZeroOnInvalid}}'
`

	persistentLagScaledObjectTemplate = `apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{.ScaledObjectName}}
  namespace: {{.TestNamespace}}
  labels:
    app: {{.DeploymentName}}
spec:
  pollingInterval: 5
  cooldownPeriod: 0
  scaleTargetRef:
    name: {{.DeploymentName}}
  advanced:
    horizontalPodAutoscalerConfig:
      behavior:
        scaleUp:
          stabilizationWindowSeconds: 0
          policies:
          - type: Percent
            value: 100
            periodSeconds: 15
        scaleDown:
          stabilizationWindowSeconds: 0
          policies:
          - type: Percent
            value: 100
            periodSeconds: 15
  triggers:
  - type: apache-iggy
    authenticationRef:
      name: {{.TriggerAuthName}}
    metadata:
      serverAddress: {{.IggyServerAddress}}
      streamId: '{{.StreamID}}'
      topicId: '{{.TopicID}}'
      consumerGroupId: '{{.ConsumerGroupID}}'
      lagThreshold: '1'
      excludePersistentLag: '{{.ExcludePersistentLag}}'
`

	limitPartitionsScaledObjectTemplate = `apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{.ScaledObjectName}}
  namespace: {{.TestNamespace}}
  labels:
    app: {{.DeploymentName}}
spec:
  pollingInterval: 5
  cooldownPeriod: 0
  scaleTargetRef:
    name: {{.DeploymentName}}
  advanced:
    horizontalPodAutoscalerConfig:
      behavior:
        scaleUp:
          stabilizationWindowSeconds: 0
          policies:
          - type: Percent
            value: 100
            periodSeconds: 15
        scaleDown:
          stabilizationWindowSeconds: 0
          policies:
          - type: Percent
            value: 100
            periodSeconds: 15
  triggers:
  - type: apache-iggy
    authenticationRef:
      name: {{.TriggerAuthName}}
    metadata:
      serverAddress: {{.IggyServerAddress}}
      streamId: '{{.StreamID}}'
      topicId: '{{.TopicID}}'
      consumerGroupId: '{{.ConsumerGroupID}}'
      lagThreshold: '1'
      activationLagThreshold: '1'
      limitToPartitionsWithLag: '{{.LimitToPartitionsWithLag}}'
`

	evenDistributionScaledObjectTemplate = `apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{.ScaledObjectName}}
  namespace: {{.TestNamespace}}
  labels:
    app: {{.DeploymentName}}
spec:
  pollingInterval: 5
  cooldownPeriod: 0
  scaleTargetRef:
    name: {{.DeploymentName}}
  advanced:
    horizontalPodAutoscalerConfig:
      behavior:
        scaleUp:
          stabilizationWindowSeconds: 0
          policies:
          - type: Percent
            value: 100
            periodSeconds: 15
        scaleDown:
          stabilizationWindowSeconds: 0
          policies:
          - type: Percent
            value: 100
            periodSeconds: 15
  triggers:
  - type: apache-iggy
    authenticationRef:
      name: {{.TriggerAuthName}}
    metadata:
      serverAddress: {{.IggyServerAddress}}
      streamId: '{{.StreamID}}'
      topicId: '{{.TopicID}}'
      consumerGroupId: '{{.ConsumerGroupID}}'
      lagThreshold: '1'
      activationLagThreshold: '1'
      ensureEvenDistributionOfPartitions: '{{.EnsureEvenDistributionOfPartitions}}'
`
)

func TestScaler(t *testing.T) {
	t.Log("--- setting up ---")
	kc := GetKubernetesClient(t)
	data, templates := getTemplateData()

	CreateKubernetesResources(t, kc, testNamespace, data, templates)
	t.Cleanup(func() {
		DeleteKubernetesResources(t, testNamespace, data, templates)
	})

	// Wait for iggy server to be ready
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, iggyServerName, testNamespace, 1, serverReadyIterations, waitInterval),
		"iggy server should be ready")

	client := connectIggy(t, kc)
	_, err := client.CreateStream(t.Context(), streamName, nil)
	require.NoError(t, err)

	iggyCreateTopic(t, client, basicTopic, topicPartitions)
	iggyCreateTopic(t, client, zeroInvalidOffsetTopic, 1)
	iggyCreateTopic(t, client, oneInvalidOffsetTopic, 1)
	iggyCreateTopic(t, client, persistentLagTopic, topicPartitions)
	iggyCreateTopic(t, client, limitPartitionsTopic, topicPartitions)
	iggyCreateTopic(t, client, evenDistributionTopic, evenDistributionTopicPartitions)

	// Test scenarios
	testBasicLagScaling(t, kc, client, data)
	testScaleToZeroOnInvalidOffset(t, kc, client, data)
	testOneOnInvalidOffset(t, kc, client, data)
	testPersistentLag(t, kc, client, data)
	testLimitToPartitionsWithLag(t, kc, client, data)
	testEnsureEvenDistributionOfPartitions(t, kc, client, data)
}

// --- Test scenarios ---

func testBasicLagScaling(t *testing.T, kc *kubernetes.Clientset, client iggcon.Client, data templateData) {
	t.Log("--- testing basic lag scaling ---")
	data.TopicID = basicTopic

	iggyStartWithoutLag(t, client, basicTopic, topicPartitions)

	KubectlApplyWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	defer KubectlDeleteWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	KubectlApplyWithTemplate(t, data, "scaledObjectTemplate", scaledObjectTemplate)
	defer KubectlDeleteWithTemplate(t, data, "scaledObjectTemplate", scaledObjectTemplate)

	// Everything is consumed, lag=0 across all partitions: should stay at 0
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 0, noChangeSeconds)

	// Publish 1 message to partition 0: total lag=1, activationLagThreshold=1, 1 is NOT > 1
	iggyPublishMessage(t, client, basicTopic, 0)
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 0, noChangeSeconds)

	// Publish 1 more to partition 1: total lag=2, 2 > 1 → active, scale to 2
	iggyPublishMessage(t, client, basicTopic, 1)
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 2, scaleOutIterations, waitInterval),
		"replica count should be 2")

	// Publish 5 more spread across partitions: total lag=7, but capped at partition count (3)
	for i := 0; i < 5; i++ {
		iggyPublishMessage(t, client, basicTopic, i%topicPartitions)
	}
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, topicPartitions, scaleOutIterations, waitInterval),
		"replica count should be capped at partition count %d", topicPartitions)
}

func testScaleToZeroOnInvalidOffset(t *testing.T, kc *kubernetes.Clientset, client iggcon.Client, data templateData) {
	t.Log("--- testing scaleToZeroOnInvalidOffset ---")
	data.TopicID = zeroInvalidOffsetTopic
	data.ScaleToZeroOnInvalid = StringTrue

	KubectlApplyWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	defer KubectlDeleteWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	KubectlApplyWithTemplate(t, data, "invalidOffsetScaledObjectTemplate", invalidOffsetScaledObjectTemplate)
	defer KubectlDeleteWithTemplate(t, data, "invalidOffsetScaledObjectTemplate", invalidOffsetScaledObjectTemplate)

	// A failed poll also leaves the deployment at 0, so check that the empty topic was read.
	assert.True(t, waitForSuccessfulIdlePoll(t), "the scaler should poll the empty topic without an error")

	// No committed offsets, scaleToZeroOnInvalidOffset=true → lag=0 → inactive → stay at 0
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 0, noChangeSeconds)

	// Still no committed offset, but one waiting message → lag=1 → active → scale to 1
	iggyPublishMessage(t, client, zeroInvalidOffsetTopic, 0)
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 1, scaleOutIterations, waitInterval),
		"replica count should be 1 with a waiting message")
}

func testOneOnInvalidOffset(t *testing.T, kc *kubernetes.Clientset, client iggcon.Client, data templateData) {
	t.Log("--- testing oneOnInvalidOffset ---")
	data.TopicID = oneInvalidOffsetTopic
	data.ScaleToZeroOnInvalid = StringFalse

	iggyPublishMessage(t, client, oneInvalidOffsetTopic, 0)

	KubectlApplyWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	defer KubectlDeleteWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	KubectlApplyWithTemplate(t, data, "invalidOffsetScaledObjectTemplate", invalidOffsetScaledObjectTemplate)
	defer KubectlDeleteWithTemplate(t, data, "invalidOffsetScaledObjectTemplate", invalidOffsetScaledObjectTemplate)

	// No committed offsets, scaleToZeroOnInvalidOffset=false → lag=1 per partition → active → scale to 1
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 1, scaleOutIterations, waitInterval),
		"replica count should be 1")

	// Consume the message, so the group has a committed offset and no lag
	iggyCommitOffset(t, client, oneInvalidOffsetTopic, 0)
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 0, scaleInIterations, scaleInInterval),
		"replica count should be 0")
}

func testPersistentLag(t *testing.T, kc *kubernetes.Clientset, client iggcon.Client, data templateData) {
	t.Log("--- testing persistent lag ---")

	iggyStartWithoutLag(t, client, persistentLagTopic, topicPartitions)

	data.TopicID = persistentLagTopic
	data.ExcludePersistentLag = StringTrue

	KubectlApplyWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	defer KubectlDeleteWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	KubectlApplyWithTemplate(t, data, "persistentLagScaledObjectTemplate", persistentLagScaledObjectTemplate)
	defer KubectlDeleteWithTemplate(t, data, "persistentLagScaledObjectTemplate", persistentLagScaledObjectTemplate)

	// Publish messages to create lag. First poll records previousOffset per partition.
	iggyPublishMessage(t, client, persistentLagTopic, 0)
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 1, scaleOutIterations, waitInterval),
		"replica count should be 1 after initial lag")

	// Publish more messages WITHOUT updating offsets: simulates stuck consumer.
	for i := 0; i < 5; i++ {
		iggyPublishMessage(t, client, persistentLagTopic, i%topicPartitions)
	}

	// After 2+ polling cycles, scaler detects storedOffset hasn't changed → persistent lag.
	// totalLag=0 (persistent excluded), but totalLagWithPersistent > 0 so isActive=true → stays at 1.
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 1, noChangeSeconds)
}

func testLimitToPartitionsWithLag(t *testing.T, kc *kubernetes.Clientset, client iggcon.Client, data templateData) {
	t.Log("--- testing limitToPartitionsWithLag ---")

	iggyStartWithoutLag(t, client, limitPartitionsTopic, topicPartitions)

	data.TopicID = limitPartitionsTopic
	data.LimitToPartitionsWithLag = StringTrue

	KubectlApplyWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	defer KubectlDeleteWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	KubectlApplyWithTemplate(t, data, "limitPartitionsScaledObjectTemplate", limitPartitionsScaledObjectTemplate)
	defer KubectlDeleteWithTemplate(t, data, "limitPartitionsScaledObjectTemplate", limitPartitionsScaledObjectTemplate)

	// No lag: stay at 0
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 0, noChangeSeconds)

	// Publish 1 message to partition 0: total lag=1, 1 is NOT > activationLagThreshold(1)
	iggyPublishMessage(t, client, limitPartitionsTopic, 0)
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 0, noChangeSeconds)

	// Publish 5 more to partition 0: total lag on partition 1 is high,
	// but limitToPartitionsWithLag caps replicas at partitions-with-lag (1) → scale to 1
	for i := 0; i < 5; i++ {
		iggyPublishMessage(t, client, limitPartitionsTopic, 0)
	}
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 1, scaleOutIterations, waitInterval),
		"replica count should be 1 with lag on 1 partition")
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 1, noScaleOutSeconds)

	// Publish 5 messages to partition 1: now 2 partitions have lag → scale to 2
	for i := 0; i < 5; i++ {
		iggyPublishMessage(t, client, limitPartitionsTopic, 1)
	}
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 2, scaleOutIterations, waitInterval),
		"replica count should be 2 with lag on 2 partitions")
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 2, noScaleOutSeconds)
}

func testEnsureEvenDistributionOfPartitions(t *testing.T, kc *kubernetes.Clientset, client iggcon.Client, data templateData) {
	t.Log("--- testing ensureEvenDistributionOfPartitions ---")

	iggyStartWithoutLag(t, client, evenDistributionTopic, evenDistributionTopicPartitions)

	data.TopicID = evenDistributionTopic
	data.EnsureEvenDistributionOfPartitions = StringTrue

	KubectlApplyWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	defer KubectlDeleteWithTemplate(t, data, "targetDeploymentTemplate", targetDeploymentTemplate)
	KubectlApplyWithTemplate(t, data, "evenDistributionScaledObjectTemplate", evenDistributionScaledObjectTemplate)
	defer KubectlDeleteWithTemplate(t, data, "evenDistributionScaledObjectTemplate", evenDistributionScaledObjectTemplate)

	// No lag: stay at 0
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 0, noChangeSeconds)

	// Publish 1 message: lag=1, 1 is NOT > activationLagThreshold(1) → stay at 0
	iggyPublishMessage(t, client, evenDistributionTopic, 0)
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 0, noChangeSeconds)

	// Publish 4 more: total lag=5
	// Factors of 10: 1, 2, 5, 10. desiredReplicas from lag=5/threshold=1 = 5.
	// 5 is a factor of 10, so ensureEvenDistribution picks 5 → scale to 5
	for i := 0; i < 4; i++ {
		iggyPublishMessage(t, client, evenDistributionTopic, i%evenDistributionTopicPartitions)
	}
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 5, scaleOutIterations, waitInterval),
		"replica count should be 5 (factor of 10)")

	// Publish 3 more: total lag=8
	// desiredReplicas from lag=8/threshold=1 = 8. Next factor of 10 >= 8 is 10 → scale to 10
	for i := 0; i < 3; i++ {
		iggyPublishMessage(t, client, evenDistributionTopic, i%evenDistributionTopicPartitions)
	}
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 10, scaleOutIterations, waitInterval),
		"replica count should be 10 (next factor of 10 after 8)")
}

// --- Helper functions ---

// waitForSuccessfulIdlePoll waits until KEDA has polled the trigger and found it inactive.
// KEDA also reports a failing trigger as inactive, but then the ScaledObject is not ready.
func waitForSuccessfulIdlePoll(t *testing.T) bool {
	t.Helper()
	kedaClient := GetKedaKubernetesClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), idlePollTimeout)
	defer cancel()

	err := KedaEventually(ctx, func(ctx context.Context) (bool, error) {
		so, err := kedaClient.ScaledObjects(testNamespace).Get(ctx, scaledObjectName, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("cannot get scaledobject %s/%s - %w", testNamespace, scaledObjectName, err)
		}
		active, ready := so.Status.Conditions.GetActiveCondition(), so.Status.Conditions.GetReadyCondition()
		t.Logf("ScaledObject %s: Active=%s, Ready=%s (%s)", scaledObjectName, active.Status, ready.Status, ready.Reason)
		return active.IsFalse() && ready.IsTrue(), nil
	}, IntervalShort)
	if err != nil {
		t.Log(err)
		return false
	}
	return true
}

// connectIggy reaches the server through a port forward. The test uses the SDK because
// only a member of a consumer group can commit its offsets, which the CLI cannot do.
func connectIggy(t *testing.T, kc *kubernetes.Clientset) iggcon.Client {
	t.Helper()
	pods, err := kc.CoreV1().Pods(testNamespace).List(t.Context(), metav1.ListOptions{LabelSelector: "app=" + iggyServerName})
	require.NoError(t, err)
	require.NotEmpty(t, pods.Items, "iggy server pod should exist")

	url := kc.CoreV1().RESTClient().Post().Resource("pods").Namespace(testNamespace).
		Name(pods.Items[0].Name).SubResource("portforward").URL()
	transport, upgrader, err := spdy.RoundTripperFor(KubeConfig)
	require.NoError(t, err)
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url)

	stop, ready := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(stop) })
	forwarder, err := portforward.New(dialer, []string{"0:8090"}, stop, ready, io.Discard, io.Discard)
	require.NoError(t, err)
	failed := make(chan error, 1)
	go func() { failed <- forwarder.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-failed:
		require.NoError(t, err, "port forward to the iggy server failed")
	// The pod is already ready, so this only waits for the API server.
	case <-time.After(30 * time.Second):
		require.Fail(t, "port forward to the iggy server timed out")
	}
	ports, err := forwarder.GetPorts()
	require.NoError(t, err)

	client := tcp.NewIggyTcpClient(nil,
		tcp.WithServerAddress(fmt.Sprintf("127.0.0.1:%d", ports[0].Local)),
		tcp.WithAutoLogin(tcp.NewUsernamePasswordCredentials("iggy", "iggy")))
	t.Cleanup(func() { _ = client.Close() })
	// The server is ready, so a login takes seconds. The rest is for a slow cluster.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	require.NoError(t, client.Connect(ctx), "iggy server should accept connections")
	return client
}

func iggyID(t *testing.T, name string) iggcon.Identifier {
	t.Helper()
	identifier, err := iggcon.NewIdentifier(name)
	require.NoError(t, err)
	return identifier
}

func iggyCreateTopic(t *testing.T, client iggcon.Client, topic string, partitions int) {
	t.Helper()
	partitionsCount := uint32(partitions)
	_, err := client.CreateTopic(t.Context(), iggyID(t, streamName), topic, &iggcon.TopicOptions{PartitionsCount: &partitionsCount})
	require.NoError(t, err)
	_, err = client.CreateConsumerGroup(t.Context(), iggyID(t, streamName), iggyID(t, topic), groupName)
	require.NoError(t, err)
}

func iggyPublishMessage(t *testing.T, client iggcon.Client, topic string, partitionID int) {
	t.Helper()
	message, err := iggcon.NewIggyMessage([]byte("test-message"))
	require.NoError(t, err)
	_, err = client.SendMessages(t.Context(), iggyID(t, streamName), iggyID(t, topic),
		iggcon.PartitionId(uint32(partitionID)), []iggcon.IggyMessage{message})
	require.NoError(t, err)
}

// iggyCommitOffset joins the group, commits offset 0 for the given partitions and
// leaves again, like a consumer that read the first message of each of them.
func iggyCommitOffset(t *testing.T, client iggcon.Client, topic string, partitionIDs ...uint32) {
	t.Helper()
	stream, topicID, group := iggyID(t, streamName), iggyID(t, topic), iggyID(t, groupName)
	require.NoError(t, client.JoinConsumerGroup(t.Context(), stream, topicID, group))
	for _, partitionID := range partitionIDs {
		// The commit is refused until the group has assigned the partition, which
		// follows the join, so 30 seconds is only reached if it never happens.
		require.Eventually(t, func() bool {
			return client.StoreConsumerOffset(t.Context(), iggcon.NewGroupConsumer(group), stream, topicID, 0, &partitionID) == nil
		}, 30*time.Second, 200*time.Millisecond, "offset of partition %d should be committed", partitionID)
	}
	require.NoError(t, client.LeaveConsumerGroup(t.Context(), stream, topicID, group))
}

// iggyStartWithoutLag publishes one message to every partition and consumes it.
func iggyStartWithoutLag(t *testing.T, client iggcon.Client, topic string, partitions int) {
	t.Helper()
	partitionIDs := make([]uint32, 0, partitions)
	for i := range partitions {
		iggyPublishMessage(t, client, topic, i)
		partitionIDs = append(partitionIDs, uint32(i))
	}
	iggyCommitOffset(t, client, topic, partitionIDs...)
}

func getTemplateData() (templateData, []Template) {
	return templateData{
		TestNamespace:     testNamespace,
		DeploymentName:    deploymentName,
		ScaledObjectName:  scaledObjectName,
		IggyServerName:    iggyServerName,
		IggyServiceName:   iggyServiceName,
		IggyServerAddress: iggyServerAddress,
		IggyImage:         iggyImage,
		SecretName:        secretName,
		TriggerAuthName:   triggerAuthName,
		StreamID:          streamName,
		ConsumerGroupID:   groupName,
	}, []Template{
		{Name: "iggyServerDeploymentTemplate", Config: iggyServerDeploymentTemplate},
		{Name: "iggyServiceTemplate", Config: iggyServiceTemplate},
		{Name: "secretTemplate", Config: secretTemplate},
		{Name: "triggerAuthTemplate", Config: triggerAuthTemplate},
	}
}
