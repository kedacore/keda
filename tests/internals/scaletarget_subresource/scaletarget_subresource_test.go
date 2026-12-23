//go:build e2e

/*
Copyright 2026 The KEDA Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package scaletarget_subresource_test

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/kedacore/keda/v2/tests/helper"
)

const testName = "scaletarget-subresource-test"

var (
	testNamespace           = fmt.Sprintf("%s-ns", testName)
	monitoredDeploymentName = fmt.Sprintf("%s-monitored", testName)
	scaleTargetName         = fmt.Sprintf("%s-target", testName)
	scaledObjectName        = fmt.Sprintf("%s-so", testName)

	scaleTargetGVR = schema.GroupVersionResource{
		Group:    "testing.keda.sh",
		Version:  "v1alpha1",
		Resource: "scaletargets",
	}
)

type templateData struct {
	TestNamespace           string
	MonitoredDeploymentName string
	ScaleTargetName         string
	ScaledObjectName        string
}

const (
	monitoredDeploymentTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.MonitoredDeploymentName}}
  namespace: {{.TestNamespace}}
  labels:
    app: {{.MonitoredDeploymentName}}
spec:
  replicas: 0
  selector:
    matchLabels:
      app: {{.MonitoredDeploymentName}}
  template:
    metadata:
      labels:
        app: {{.MonitoredDeploymentName}}
    spec:
      containers:
        - name: nginx
          image: 'ghcr.io/nginx/nginx-unprivileged:1.26'
`

	scaleTargetTemplate = `apiVersion: testing.keda.sh/v1alpha1
kind: ScaleTarget
metadata:
  name: {{.ScaleTargetName}}
  namespace: {{.TestNamespace}}
spec:
  replicas: 0
  selector: app={{.ScaleTargetName}}
`

	scaledObjectTemplate = `apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{.ScaledObjectName}}
  namespace: {{.TestNamespace}}
spec:
  scaleTargetRef:
    apiVersion: testing.keda.sh/v1alpha1
    kind: ScaleTarget
    name: {{.ScaleTargetName}}
  pollingInterval: 5
  cooldownPeriod: 5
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
        podSelector: 'app={{.MonitoredDeploymentName}}'
        value: '1'
`
)

func TestScaler(t *testing.T) {
	t.Log("--- setting up ---")
	kc := helper.GetKubernetesClient(t)
	dyn, err := dynamic.NewForConfig(helper.KubeConfig)
	require.NoError(t, err)

	ensureScaleTargetOverlay(t)

	data, templates := getTemplateData()
	t.Cleanup(func() {
		helper.DeleteKubernetesResources(t, testNamespace, data, templates)
	})

	helper.CreateKubernetesResources(t, kc, testNamespace, data, templates)
	assert.True(t, waitForScaleTargetReplicaCount(t, dyn, 0, 2*time.Minute),
		"ScaleTarget spec.replicas should be 0 after 2 minutes")

	testScaleOut(t, kc, dyn)
	testScaleIn(t, kc, dyn)
}

func testScaleOut(t *testing.T, kc *kubernetes.Clientset, dyn dynamic.Interface) {
	t.Log("--- testing scale out ---")

	helper.KubernetesScaleDeployment(t, kc, monitoredDeploymentName, 5, testNamespace)
	assert.True(t, waitForScaleTargetReplicaCount(t, dyn, 5, 2*time.Minute),
		"ScaleTarget spec.replicas should be 5 after 2 minutes")
	assertZeroTargetPods(t, kc)

	helper.KubernetesScaleDeployment(t, kc, monitoredDeploymentName, 10, testNamespace)
	assert.True(t, waitForScaleTargetReplicaCount(t, dyn, 10, 2*time.Minute),
		"ScaleTarget spec.replicas should be 10 after 2 minutes")
	assertZeroTargetPods(t, kc)
}

func testScaleIn(t *testing.T, kc *kubernetes.Clientset, dyn dynamic.Interface) {
	t.Log("--- testing scale in ---")

	helper.KubernetesScaleDeployment(t, kc, monitoredDeploymentName, 5, testNamespace)
	assert.True(t, waitForScaleTargetReplicaCount(t, dyn, 5, 2*time.Minute),
		"ScaleTarget spec.replicas should be 5 after 2 minutes")

	helper.KubernetesScaleDeployment(t, kc, monitoredDeploymentName, 0, testNamespace)
	assert.True(t, waitForScaleTargetReplicaCount(t, dyn, 0, 2*time.Minute),
		"ScaleTarget spec.replicas should be 0 after 2 minutes")
}

func waitForScaleTargetReplicaCount(t *testing.T, dyn dynamic.Interface, target int64, timeout time.Duration) bool {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()

	err := helper.KedaEventually(waitCtx, func(ctx context.Context) (bool, error) {
		obj, err := dyn.Resource(scaleTargetGVR).Namespace(testNamespace).Get(ctx, scaleTargetName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		replicas, found, err := unstructured.NestedInt64(obj.Object, "spec", "replicas")
		if err != nil {
			return false, err
		}
		if !found {
			replicas = 0
		}
		t.Logf("Waiting for ScaleTarget replicas to hit target. ScaleTarget - %s, Desired - %d, Target - %d",
			scaleTargetName, replicas, target)
		return replicas == target, nil
	}, time.Second)
	return err == nil
}

func assertZeroTargetPods(t *testing.T, kc *kubernetes.Clientset) {
	t.Helper()
	pods, err := kc.CoreV1().Pods(testNamespace).List(t.Context(), metav1.ListOptions{
		LabelSelector: "app=" + scaleTargetName,
	})
	require.NoError(t, err)
	assert.Empty(t, pods.Items, "ScaleTarget must schedule 0 target pods")
}

func ensureScaleTargetOverlay(t *testing.T) {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "resolve caller file path")
	e2eDir := filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "config", "e2e")

	applyCmd := fmt.Sprintf("kubectl apply -f %s -f %s",
		filepath.Join(e2eDir, "scaletarget_crd.yaml"),
		filepath.Join(e2eDir, "scaletarget_rbac.yaml"))
	out, err := helper.ExecuteCommand(applyCmd)
	require.NoErrorf(t, err, "apply ScaleTarget overlay failed: %s", string(out))

	waitOut, waitErr := helper.ExecuteCommand("kubectl wait --for=condition=Established --timeout=30s crd/scaletargets.testing.keda.sh")
	require.NoErrorf(t, waitErr, "wait for ScaleTarget CRD Established failed: %s", string(waitOut))
}

func getTemplateData() (templateData, []helper.Template) {
	return templateData{
		TestNamespace:           testNamespace,
		MonitoredDeploymentName: monitoredDeploymentName,
		ScaleTargetName:         scaleTargetName,
		ScaledObjectName:        scaledObjectName,
	}, []helper.Template{
		{Name: "monitoredDeploymentTemplate", Config: monitoredDeploymentTemplate},
		{Name: "scaleTargetTemplate", Config: scaleTargetTemplate},
		{Name: "scaledObjectTemplate", Config: scaledObjectTemplate},
	}
}
