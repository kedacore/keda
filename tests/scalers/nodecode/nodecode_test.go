//go:build e2e
// +build e2e

package nodecode_test

import (
	"fmt"
	"testing"

	"github.com/joho/godotenv"
	"github.com/stretchr/testify/assert"

	. "github.com/kedacore/keda/v2/tests/helper"
)

// Load environment variables from .env file
var _ = godotenv.Load("../../.env")

const (
	testName = "nodecode-test"
)

var (
	testNamespace      = fmt.Sprintf("%s-ns", testName)
	deploymentName     = fmt.Sprintf("%s-deployment", testName)
	apiName            = fmt.Sprintf("%s-api", testName)
	serviceName        = fmt.Sprintf("%s-api", testName)
	usageConfigMapName = fmt.Sprintf("%s-usage", testName)
	apiSecretName      = fmt.Sprintf("%s-api-key", testName)
	triggerAuthName    = fmt.Sprintf("%s-ta", testName)
	scaledObjectName   = fmt.Sprintf("%s-so", testName)
	apiURL             = fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", serviceName, testNamespace)
	minReplicaCount    = 0
	maxReplicaCount    = 2
)

// usageConfigMapTemplate is served by busybox httpd as /www/usage, so the
// scaler's GET /usage returns it. The ConfigMap is replaced to move the value.
const usageConfigMapTemplate = `
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{.UsageConfigMapName}}
  namespace: {{.TestNamespace}}
data:
  usage: '{"object":"usage","pays":"plan","plan":{"name":"founders","left":{{.RequestsLeft}},"requests":42000,"threads":4,"running":0},"balance":[],"running":0}'
`

var (
	apiSecretTemplate = `apiVersion: v1
kind: Secret
metadata:
  name: ` + apiSecretName + `
  namespace: ` + testNamespace + `
stringData:
  NODECODE_API_KEY: sk-nc-test
`

	apiDeploymentTemplate = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ` + apiName + `
  namespace: ` + testNamespace + `
  labels:
    app: ` + apiName + `
spec:
  replicas: 1
  selector:
    matchLabels:
      app: ` + apiName + `
  template:
    metadata:
      labels:
        app: ` + apiName + `
    spec:
      containers:
      - name: httpd
        image: busybox:1.36
        command: ["httpd", "-f", "-p", "8080", "-h", "/www"]
        ports:
        - containerPort: 8080
        volumeMounts:
        - name: usage
          mountPath: /www
          readOnly: true
      volumes:
      - name: usage
        configMap:
          name: ` + usageConfigMapName + `
`

	apiServiceTemplate = `
apiVersion: v1
kind: Service
metadata:
  name: ` + serviceName + `
  namespace: ` + testNamespace + `
spec:
  selector:
    app: ` + apiName + `
  ports:
  - port: 8080
    targetPort: 8080
`

	triggerAuthTemplate = `
apiVersion: keda.sh/v1alpha1
kind: TriggerAuthentication
metadata:
  name: ` + triggerAuthName + `
  namespace: ` + testNamespace + `
spec:
  secretTargetRef:
    - parameter: apiKey
      name: ` + apiSecretName + `
      key: NODECODE_API_KEY
`

	deploymentTemplate = `
apiVersion: apps/v1
kind: Deployment
metadata:
  labels:
    app: ` + deploymentName + `
  name: ` + deploymentName + `
  namespace: ` + testNamespace + `
spec:
  selector:
    matchLabels:
      app: ` + deploymentName + `
  replicas: 0
  template:
    metadata:
      labels:
        app: ` + deploymentName + `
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
  name: ` + scaledObjectName + `
  namespace: ` + testNamespace + `
  labels:
    app: ` + deploymentName + `
spec:
  scaleTargetRef:
    name: ` + deploymentName + `
  minReplicaCount: ` + fmt.Sprintf("%d", minReplicaCount) + `
  maxReplicaCount: ` + fmt.Sprintf("%d", maxReplicaCount) + `
  cooldownPeriod: 1
  triggers:
  - type: nodecode
    metadata:
      nodecodeAPIURL: "` + apiURL + `"
      targetRequestsLeft: "100"
      activationRequestsLeft: "200"
    authenticationRef:
      name: ` + triggerAuthName + `
`
)

type templateData struct {
	TestNamespace      string
	DeploymentName     string
	UsageConfigMapName string
	RequestsLeft       int
}

func getTemplateData(requestsLeft int) (templateData, []Template) {
	return templateData{
			TestNamespace:      testNamespace,
			DeploymentName:     deploymentName,
			UsageConfigMapName: usageConfigMapName,
			RequestsLeft:       requestsLeft,
		}, []Template{
			{Name: "usageConfigMapTemplate", Config: usageConfigMapTemplate},
			{Name: "apiSecretTemplate", Config: apiSecretTemplate},
			{Name: "apiDeploymentTemplate", Config: apiDeploymentTemplate},
			{Name: "apiServiceTemplate", Config: apiServiceTemplate},
			{Name: "triggerAuthTemplate", Config: triggerAuthTemplate},
			{Name: "deploymentTemplate", Config: deploymentTemplate},
			{Name: "scaledObjectTemplate", Config: scaledObjectTemplate},
		}
}

func setRequestsLeft(t *testing.T, requestsLeft int) {
	data, _ := getTemplateData(requestsLeft)
	KubectlReplaceWithTemplate(t, data, "usageConfigMapTemplate", usageConfigMapTemplate)
}

func TestScaler(t *testing.T) {
	// setup
	t.Log("--- setting up ---")
	kc := GetKubernetesClient(t)
	data, templates := getTemplateData(150)
	CreateKubernetesResources(t, kc, testNamespace, data, templates)

	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, minReplicaCount, 180, 3),
		"replica count should be %d after 9 minutes", minReplicaCount)

	// 150 requests left is above the target (100) but below the activation
	// threshold (200): the ScaledObject stays at minReplicaCount.
	t.Log("--- testing activation ---")
	setRequestsLeft(t, 150)
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, minReplicaCount, 60)

	// 450 requests left gives ceil(450/100) = 5 replicas, capped at maxReplicaCount.
	t.Log("--- testing scale out ---")
	setRequestsLeft(t, 450)
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, maxReplicaCount, 60, 3),
		"replica count should be %d after 3 minutes", maxReplicaCount)

	// 50 requests left is below the activation threshold: scale to zero.
	t.Log("--- testing scale in ---")
	setRequestsLeft(t, 50)
	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, minReplicaCount, 60, 3),
		"replica count should be %d after 3 minutes", minReplicaCount)

	// cleanup
	DeleteKubernetesResources(t, testNamespace, data, templates)
}
