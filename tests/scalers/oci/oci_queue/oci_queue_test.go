//go:build e2e
// +build e2e

package oci_queue_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"github.com/oracle/oci-go-sdk/v65/common"
	ociqueue "github.com/oracle/oci-go-sdk/v65/queue"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"

	. "github.com/kedacore/keda/v2/tests/helper"
)

// Load environment variables from .env file
var _ = godotenv.Load("../../../.env")

const (
	testName = "oci-queue-test"
)

type templateData struct {
	TestNamespace    string
	DeploymentName   string
	ScaledObjectName string
	SecretName       string
	TriggerAuthName  string
	TenancyOCID      string
	UserOCID         string
	Fingerprint      string
	PrivateKey       string
	Region           string
	QueueID          string
}

const (
	secretTemplate = `apiVersion: v1
kind: Secret
metadata:
  name: {{.SecretName}}
  namespace: {{.TestNamespace}}
data:
  tenancyOcid: {{.TenancyOCID}}
  userOcid: {{.UserOCID}}
  fingerprint: {{.Fingerprint}}
  privateKey: {{.PrivateKey}}
`

	triggerAuthenticationTemplate = `apiVersion: keda.sh/v1alpha1
kind: TriggerAuthentication
metadata:
  name: {{.TriggerAuthName}}
  namespace: {{.TestNamespace}}
spec:
  secretTargetRef:
  - parameter: tenancyOcid
    name: {{.SecretName}}
    key: tenancyOcid
  - parameter: userOcid
    name: {{.SecretName}}
    key: userOcid
  - parameter: fingerprint
    name: {{.SecretName}}
    key: fingerprint
  - parameter: privateKey
    name: {{.SecretName}}
    key: privateKey
`

	deploymentTemplate = `
apiVersion: apps/v1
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
      - name: nginx
        image: ghcr.io/nginx/nginx-unprivileged:1.26
        ports:
        - containerPort: 80
`

	scaledObjectTemplate = `
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{.ScaledObjectName}}
  namespace: {{.TestNamespace}}
  labels:
    app: {{.DeploymentName}}
spec:
  scaleTargetRef:
    name: {{.DeploymentName}}
  maxReplicaCount: 2
  minReplicaCount: 0
  pollingInterval: 5
  cooldownPeriod: 1
  triggers:
    - type: oci-queue
      authenticationRef:
        name: {{.TriggerAuthName}}
      metadata:
        queueId: {{.QueueID}}
        region: {{.Region}}
        queueLength: "1"
        activationQueueLength: "5"
`
)

var (
	testNamespace    = fmt.Sprintf("%s-ns", testName)
	deploymentName   = fmt.Sprintf("%s-deployment", testName)
	scaledObjectName = fmt.Sprintf("%s-so", testName)
	secretName       = fmt.Sprintf("%s-secret", testName)
	triggerAuthName  = fmt.Sprintf("%s-auth", testName)
	queueName        = fmt.Sprintf("keda-e2e-queue-%d", GetRandomNumber())
	tenancyOCID      = os.Getenv("TF_OCI_TENANCY_OCID")
	userOCID         = os.Getenv("TF_OCI_USER_OCID")
	fingerprint      = os.Getenv("TF_OCI_FINGERPRINT")
	privateKey       = os.Getenv("TF_OCI_PRIVATE_KEY")
	region           = os.Getenv("TF_OCI_REGION")
	compartmentOCID  = os.Getenv("TF_OCI_COMPARTMENT_OCID")
	maxReplicaCount  = 2
	minReplicaCount  = 0
)

func TestOCIQueueScaler(t *testing.T) {
	require.NotEmpty(t, tenancyOCID, "TF_OCI_TENANCY_OCID env variable is required for OCI queue tests")
	require.NotEmpty(t, userOCID, "TF_OCI_USER_OCID env variable is required for OCI queue tests")
	require.NotEmpty(t, fingerprint, "TF_OCI_FINGERPRINT env variable is required for OCI queue tests")
	require.NotEmpty(t, privateKey, "TF_OCI_PRIVATE_KEY env variable is required for OCI queue tests")
	require.NotEmpty(t, region, "TF_OCI_REGION env variable is required for OCI queue tests")
	require.NotEmpty(t, compartmentOCID, "TF_OCI_COMPARTMENT_OCID env variable is required for OCI queue tests")

	// setup OCI queue
	provider := common.NewRawConfigurationProvider(tenancyOCID, userOCID, region, fingerprint, privateKey, nil)
	adminClient, err := ociqueue.NewQueueAdminClientWithConfigurationProvider(provider)
	require.NoErrorf(t, err, "cannot create OCI queue admin client - %s", err)

	// createQueue registers the queue deletion with t.Cleanup
	queueID, messagesEndpoint := createQueue(t, adminClient)

	queueClient, err := ociqueue.NewQueueClientWithConfigurationProvider(provider)
	require.NoErrorf(t, err, "cannot create OCI queue client - %s", err)
	queueClient.Host = messagesEndpoint

	// Create kubernetes resources
	kc := GetKubernetesClient(t)
	data, templates := getTemplateData(queueID)
	CreateKubernetesResources(t, kc, testNamespace, data, templates)
	defer DeleteKubernetesResources(t, testNamespace, data, templates)

	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, minReplicaCount, 60, 1),
		"replica count should be 0 after 1 minute")

	// test scaling
	testActivation(t, kc, queueClient, queueID)
	testScaleOut(t, kc, queueClient, queueID)
	testScaleIn(t, kc, adminClient, queueID)
}

func testActivation(t *testing.T, kc *kubernetes.Clientset, queueClient ociqueue.QueueClient, queueID string) {
	t.Log("--- testing activation ---")
	addMessages(t, queueClient, queueID, 4)
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, minReplicaCount, 60)
}

func testScaleOut(t *testing.T, kc *kubernetes.Clientset, queueClient ociqueue.QueueClient, queueID string) {
	t.Log("--- testing scale out ---")
	addMessages(t, queueClient, queueID, 6)
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, maxReplicaCount, 180, 1),
		"replica count should be 2 after 3 minutes")
}

func testScaleIn(t *testing.T, kc *kubernetes.Clientset, adminClient ociqueue.QueueAdminClient, queueID string) {
	t.Log("--- testing scale in ---")
	_, err := adminClient.PurgeQueue(context.Background(), ociqueue.PurgeQueueRequest{
		QueueId:           common.String(queueID),
		PurgeQueueDetails: ociqueue.PurgeQueueDetails{PurgeType: ociqueue.PurgeQueueDetailsPurgeTypeNormal},
	})
	assert.NoErrorf(t, err, "cannot purge queue - %s", err)

	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, minReplicaCount, 180, 1),
		"replica count should be 0 after 3 minutes")
}

func addMessages(t *testing.T, queueClient ociqueue.QueueClient, queueID string, messages int) {
	entries := make([]ociqueue.PutMessagesDetailsEntry, 0, messages)
	for i := 0; i < messages; i++ {
		entries = append(entries, ociqueue.PutMessagesDetailsEntry{Content: common.String(fmt.Sprintf("Message - %d", i))})
	}
	_, err := queueClient.PutMessages(context.Background(), ociqueue.PutMessagesRequest{
		QueueId:            common.String(queueID),
		PutMessagesDetails: ociqueue.PutMessagesDetails{Messages: entries},
	})
	assert.NoErrorf(t, err, "cannot put messages - %s", err)
}

// createQueue creates a queue and waits until it is active, returning its OCID and messages endpoint.
// The queue is deleted when the test finishes.
func createQueue(t *testing.T, adminClient ociqueue.QueueAdminClient) (string, string) {
	t.Log("--- creating OCI queue ---")
	resp, err := adminClient.CreateQueue(context.Background(), ociqueue.CreateQueueRequest{
		CreateQueueDetails: ociqueue.CreateQueueDetails{
			DisplayName:        common.String(queueName),
			CompartmentId:      common.String(compartmentOCID),
			RetentionInSeconds: common.Int(3600),
		},
	})
	require.NoErrorf(t, err, "cannot create queue - %s", err)
	require.NotNil(t, resp.OpcWorkRequestId, "create queue response has no work request id")

	// Queue creation is asynchronous and usually completes within a minute
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	var queueID string
	err = KedaEventually(ctx, func(ctx context.Context) (bool, error) {
		wr, err := adminClient.GetWorkRequest(ctx, ociqueue.GetWorkRequestRequest{WorkRequestId: resp.OpcWorkRequestId})
		if err != nil {
			return false, err
		}
		switch wr.Status {
		case ociqueue.OperationStatusSucceeded:
			for _, r := range wr.Resources {
				if r.ActionType == ociqueue.ActionTypeCreated && r.Identifier != nil {
					queueID = *r.Identifier
					return true, nil
				}
			}
			return false, fmt.Errorf("work request %s succeeded without a created queue", *resp.OpcWorkRequestId)
		case ociqueue.OperationStatusFailed, ociqueue.OperationStatusCanceled:
			return false, fmt.Errorf("work request %s ended with status %s", *resp.OpcWorkRequestId, wr.Status)
		default:
			return false, nil
		}
	}, 5*time.Second)
	require.NoErrorf(t, err, "queue was not created - %s", err)

	// Register the deletion as soon as the queue exists, so it is removed even if a later step fails.
	// t.Cleanup runs after the test's deferred calls, i.e. after the Kubernetes resources are deleted.
	t.Cleanup(func() { deleteQueue(t, adminClient, queueID) })

	q, err := adminClient.GetQueue(context.Background(), ociqueue.GetQueueRequest{QueueId: common.String(queueID)})
	require.NoErrorf(t, err, "cannot get queue - %s", err)
	require.NotNil(t, q.MessagesEndpoint, "queue has no messages endpoint")

	return queueID, *q.MessagesEndpoint
}

func deleteQueue(t *testing.T, adminClient ociqueue.QueueAdminClient, queueID string) {
	t.Log("--- deleting OCI queue ---")
	_, err := adminClient.DeleteQueue(context.Background(), ociqueue.DeleteQueueRequest{QueueId: common.String(queueID)})
	assert.NoErrorf(t, err, "cannot delete queue - %s", err)
}

func getTemplateData(queueID string) (templateData, []Template) {
	return templateData{
		TestNamespace:    testNamespace,
		DeploymentName:   deploymentName,
		ScaledObjectName: scaledObjectName,
		SecretName:       secretName,
		TriggerAuthName:  triggerAuthName,
		TenancyOCID:      base64.StdEncoding.EncodeToString([]byte(tenancyOCID)),
		UserOCID:         base64.StdEncoding.EncodeToString([]byte(userOCID)),
		Fingerprint:      base64.StdEncoding.EncodeToString([]byte(fingerprint)),
		PrivateKey:       base64.StdEncoding.EncodeToString([]byte(privateKey)),
		Region:           region,
		QueueID:          queueID,
	}, []Template{
		{Name: "secretTemplate", Config: secretTemplate},
		{Name: "triggerAuthenticationTemplate", Config: triggerAuthenticationTemplate},
		{Name: "deploymentTemplate", Config: deploymentTemplate},
		{Name: "scaledObjectTemplate", Config: scaledObjectTemplate},
	}
}
