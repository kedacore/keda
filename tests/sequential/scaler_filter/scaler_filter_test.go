//go:build e2e
// +build e2e

package scaler_filter_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	. "github.com/kedacore/keda/v2/tests/helper"
)

const (
	testName = "scaler-filter-test"

	disabledScalersFlag   = "--disabled-scalers"
	filteredScalerType    = "kubernetes-workload"
	webhooksContainerName = "keda-admission-webhooks"
	disabledScalerMessage = `scaler type "kubernetes-workload" is disabled on this KEDA instance`
)

var (
	testNamespace           = fmt.Sprintf("%s-ns", testName)
	deploymentName          = fmt.Sprintf("%s-deployment", testName)
	newDeploymentName       = fmt.Sprintf("%s-new-deployment", testName)
	monitoredDeploymentName = fmt.Sprintf("%s-monitored", testName)
	scaledObjectName        = fmt.Sprintf("%s-so", testName)
	newScaledObjectName     = fmt.Sprintf("%s-new-so", testName)
)

type templateData struct {
	TestNamespace           string
	DeploymentName          string
	NewDeploymentName       string
	MonitoredDeploymentName string
	ScaledObjectName        string
	NewScaledObjectName     string
}

const (
	monitoredDeploymentTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.MonitoredDeploymentName}}
  namespace: {{.TestNamespace}}
  labels:
    deploy: workload-test
spec:
  replicas: 0
  selector:
    matchLabels:
      pod: workload-test
  template:
    metadata:
      labels:
        pod: workload-test
    spec:
      containers:
        - name: nginx
          image: 'ghcr.io/nginx/nginx-unprivileged:1.26'`

	deploymentTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.DeploymentName}}
  namespace: {{.TestNamespace}}
  labels:
    deploy: workload-sut
spec:
  replicas: 0
  selector:
    matchLabels:
      pod: workload-sut
  template:
    metadata:
      labels:
        pod: workload-sut
    spec:
      containers:
      - name: nginx
        image: 'ghcr.io/nginx/nginx-unprivileged:1.26'`

	newDeploymentTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.NewDeploymentName}}
  namespace: {{.TestNamespace}}
  labels:
    deploy: workload-new-sut
spec:
  replicas: 0
  selector:
    matchLabels:
      pod: workload-new-sut
  template:
    metadata:
      labels:
        pod: workload-new-sut
    spec:
      containers:
      - name: nginx
        image: 'ghcr.io/nginx/nginx-unprivileged:1.26'`

	scaledObjectTemplate = `apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{.ScaledObjectName}}
  namespace: {{.TestNamespace}}
spec:
  scaleTargetRef:
    name: {{.DeploymentName}}
  pollingInterval: 1
  cooldownPeriod: 0
  minReplicaCount: 0
  maxReplicaCount: 10
  advanced:
    horizontalPodAutoscalerConfig:
      behavior:
        scaleDown:
          stabilizationWindowSeconds: 5
  triggers:
  - type: kubernetes-workload
    metadata:
      podSelector: 'pod=workload-test'
      value: '1'
`

	newScaledObjectTemplate = `apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{.NewScaledObjectName}}
  namespace: {{.TestNamespace}}
spec:
  scaleTargetRef:
    name: {{.NewDeploymentName}}
  minReplicaCount: 0
  maxReplicaCount: 10
  triggers:
  - type: kubernetes-workload
    metadata:
      podSelector: 'pod=workload-test'
      value: '1'
`
)

// TestScalerFilter disables a scaler type on the operator and the admission
// webhooks while a ScaledObject that uses it exists, and verifies that KEDA
// stops scaling that ScaledObject, that new ScaledObjects of the type are
// rejected, and that scaling resumes once the scaler type is enabled again.
func TestScalerFilter(t *testing.T) {
	t.Log("--- setting up ---")
	kc := GetKubernetesClient(t)
	data, templates := getTemplateData()

	CreateKubernetesResources(t, kc, testNamespace, data, templates)
	t.Cleanup(func() {
		DeleteKubernetesResources(t, testNamespace, data, templates)
	})

	testScalesWithoutFilter(t, kc)

	// Registered before the filter is set so that the KEDA installation is
	// restored for the tests that follow, also when an assertion fails. Each
	// deployment has its own cleanup, so a failure to restore one of them
	// does not keep the other from being restored.
	t.Cleanup(func() {
		removeDisabledScalersArg(t, kc, KEDAAdmissionWebhooks, webhooksContainerName)
	})
	t.Cleanup(func() {
		removeDisabledScalersArg(t, kc, KEDAOperator, KEDAOperator)
	})
	disableScaler(t, kc)

	testExistingScaledObjectIsNotScaled(t, kc)
	testWebhookRejectsNewScaledObject(t, data)
	testWebhookAllowsUpdateOfExistingScaledObject(t)

	enableAllScalers(t, kc)
	testScalingResumes(t, kc, data)
}

func getTemplateData() (templateData, []Template) {
	data := templateData{
		TestNamespace:           testNamespace,
		DeploymentName:          deploymentName,
		NewDeploymentName:       newDeploymentName,
		MonitoredDeploymentName: monitoredDeploymentName,
		ScaledObjectName:        scaledObjectName,
		NewScaledObjectName:     newScaledObjectName,
	}
	templates := []Template{
		{Name: "deploymentTemplate", Config: deploymentTemplate},
		{Name: "newDeploymentTemplate", Config: newDeploymentTemplate},
		{Name: "monitoredDeploymentTemplate", Config: monitoredDeploymentTemplate},
		{Name: "scaledObjectTemplate", Config: scaledObjectTemplate},
	}
	return data, templates
}

func testScalesWithoutFilter(t *testing.T, kc *kubernetes.Clientset) {
	t.Log("--- testing scaling without a filter ---")

	KubernetesScaleDeployment(t, kc, monitoredDeploymentName, 2, testNamespace)
	require.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 2, 60, 5),
		"replica count should be 2 after 5 minutes")
}

func testExistingScaledObjectIsNotScaled(t *testing.T, kc *kubernetes.Clientset) {
	t.Log("--- testing that an existing ScaledObject is not scaled ---")

	CheckKubectlGetResult(t, "ScaledObject", scaledObjectName, testNamespace,
		`-o jsonpath="{.status.conditions[?(@.type=='Ready')].status}`, "False")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	err := KedaEventually(ctx, func(ctx context.Context) (bool, error) {
		events, err := kc.EventsV1().Events(testNamespace).List(ctx, metav1.ListOptions{
			FieldSelector: "reason=KEDAScalerFailed,regarding.name=" + scaledObjectName,
		})
		if err != nil {
			return false, err
		}
		for _, event := range events.Items {
			if strings.Contains(event.Note, disabledScalerMessage) {
				return true, nil
			}
		}
		return false, nil
	}, IntervalShort)
	assert.NoError(t, err, "ScaledObject should get a KEDAScalerFailed event that names the disabled scaler")

	// The workload must keep its replica count although the monitored
	// deployment now asks for more.
	KubernetesScaleDeployment(t, kc, monitoredDeploymentName, 4, testNamespace)
	AssertReplicaCountNotChangeDuringTimePeriod(t, kc, deploymentName, testNamespace, 2, 60)
}

func testWebhookRejectsNewScaledObject(t *testing.T, data templateData) {
	t.Log("--- testing that the webhook rejects a new ScaledObject ---")

	err := KubectlApplyWithErrors(t, data, "newScaledObjectTemplate", newScaledObjectTemplate)
	require.Error(t, err, "a ScaledObject that uses a disabled scaler should be rejected")
	assert.Contains(t, err.Error(), disabledScalerMessage)
}

func testWebhookAllowsUpdateOfExistingScaledObject(t *testing.T) {
	t.Log("--- testing that the webhook allows an update of an existing ScaledObject ---")

	_, err := ExecuteCommand(fmt.Sprintf("kubectl annotate scaledobject/%s -n %s e2e.keda.sh/scaler-filter=updated --overwrite", scaledObjectName, testNamespace))
	assert.NoErrorf(t, err, "an existing ScaledObject that already uses the disabled scaler should stay updatable - %s", err)
}

func testScalingResumes(t *testing.T, kc *kubernetes.Clientset, data templateData) {
	t.Log("--- testing that scaling resumes without the filter ---")

	assert.True(t, WaitForDeploymentReplicaReadyCount(t, kc, deploymentName, testNamespace, 4, 60, 5),
		"replica count should be 4 after 5 minutes")

	err := KubectlApplyWithErrors(t, data, "newScaledObjectTemplate", newScaledObjectTemplate)
	assert.NoErrorf(t, err, "the ScaledObject should be accepted once the scaler is enabled again - %s", err)
	KubectlDeleteWithTemplate(t, data, "newScaledObjectTemplate", newScaledObjectTemplate)
}

func disableScaler(t *testing.T, kc *kubernetes.Clientset) {
	t.Logf("--- disabling the %s scaler ---", filteredScalerType)

	SetDeploymentContainerArg(t, kc, KEDAAdmissionWebhooks, KEDANamespace, webhooksContainerName, disabledScalersFlag, filteredScalerType)
	SetDeploymentContainerArg(t, kc, KEDAOperator, KEDANamespace, KEDAOperator, disabledScalersFlag, filteredScalerType)
}

func enableAllScalers(t *testing.T, kc *kubernetes.Clientset) {
	t.Log("--- enabling all scalers ---")

	removeDisabledScalersArg(t, kc, KEDAOperator, KEDAOperator)
	removeDisabledScalersArg(t, kc, KEDAAdmissionWebhooks, webhooksContainerName)
}

// removeDisabledScalersArg removes the --disabled-scalers flag from a container
// of a KEDA deployment and waits for the rollout. The flag has to be removed
// instead of emptied, because KEDA refuses to start with an empty scaler list.
// It is safe to call more than once: when the flag is already gone it only
// waits for the rollout.
func removeDisabledScalersArg(t *testing.T, kc *kubernetes.Clientset, name, containerName string) {
	const namespace, flagName = KEDANamespace, disabledScalersFlag
	t.Helper()

	// Not t.Context(): this also runs from t.Cleanup, where that context is
	// already cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// The deployment controller can update the deployment between the read
	// and the write, for example while a rollout is still in progress.
	var updatedDeployment *appsv1.Deployment
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		deployment, err := kc.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}

		removed := false
		for i, container := range deployment.Spec.Template.Spec.Containers {
			if container.Name != containerName {
				continue
			}
			args := slices.DeleteFunc(slices.Clone(container.Args), func(arg string) bool {
				return arg == flagName || strings.HasPrefix(arg, flagName+"=")
			})
			removed = len(args) != len(container.Args)
			deployment.Spec.Template.Spec.Containers[i].Args = args
		}
		if !removed {
			// Still wait for the rollout below: an earlier attempt may have
			// removed the flag without seeing its rollout finish.
			updatedDeployment = deployment
			return nil
		}

		updatedDeployment, err = kc.AppsV1().Deployments(namespace).Update(ctx, deployment, metav1.UpdateOptions{})
		return err
	})
	require.NoErrorf(t, err, "cannot remove %s from deployment %s/%s - %s", flagName, namespace, name, err)

	targetReplicas := int32(1)
	if updatedDeployment.Spec.Replicas != nil {
		targetReplicas = *updatedDeployment.Spec.Replicas
	}
	assert.True(t, WaitForDeploymentRollout(t, kc, name, namespace, updatedDeployment.Generation, targetReplicas, 60, 2),
		"deployment %s/%s should finish rollout after removing %s", namespace, name, flagName)
}
