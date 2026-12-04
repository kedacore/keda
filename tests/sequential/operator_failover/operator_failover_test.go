//go:build e2e
// +build e2e

package operator_failover_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/metrics/pkg/apis/external_metrics/v1beta1"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	kedautil "github.com/kedacore/keda/v2/pkg/util"
	. "github.com/kedacore/keda/v2/tests/helper"
)

const (
	testNamespace = "operator-failover-test-ns"
	workloadName  = "operator-failover-workload"
	leaseName     = "operator.keda.sh"
	// Allow time for pod startup and gRPC reconnect backoff (up to two minutes).
	recoveryTimeout = 3 * time.Minute
	pollInterval    = 2 * time.Second

	workloadTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.Name}}
  namespace: {{.Namespace}}
spec:
  replicas: 1
  selector:
    matchLabels:
      app: {{.Name}}
  template:
    metadata:
      labels:
        app: {{.Name}}
    spec:
      containers:
      - name: nginx
        image: 'ghcr.io/nginx/nginx-unprivileged:1.26'
---
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{.Name}}
  namespace: {{.Namespace}}
spec:
  scaleTargetRef:
    name: {{.Name}}
  minReplicaCount: 1
  maxReplicaCount: 1
  triggers:
  - type: kubernetes-workload
    metadata:
      podSelector: 'app={{.Name}}'
      onlyReadyPods: 'true'
      value: '1'`
)

func TestExternalMetricsSurviveOperatorFailover(t *testing.T) {
	kc := GetKubernetesClient(t)
	pods := kc.CoreV1().Pods(KEDANamespace)
	deployments := kc.AppsV1().Deployments(KEDANamespace)
	op, err := deployments.Get(t.Context(), KEDAOperator, metav1.GetOptions{})
	require.NoError(t, err)
	adapter, err := deployments.Get(t.Context(), KEDAMetricsAPIServer, metav1.GetOptions{})
	require.NoError(t, err)
	require.EqualValues(t, 1, *adapter.Spec.Replicas, "a second adapter could mask a stuck connection")
	adapterSelector, err := metav1.LabelSelectorAsSelector(adapter.Spec.Selector)
	require.NoError(t, err)

	// The original regression occurred when a single adapter started with more than two operators.
	originalReplicas := *op.Spec.Replicas
	t.Cleanup(func() {
		KubernetesScaleDeployment(t, kc, KEDAOperator, int64(originalReplicas), KEDANamespace)
		require.True(t, WaitForDeploymentReplicaReadyCount(t, kc, KEDAOperator, KEDANamespace, int(originalReplicas), 90, 2),
			"operator deployment should return to its original replica count")
	})
	KubernetesScaleDeployment(t, kc, KEDAOperator, 3, KEDANamespace)
	require.True(t, WaitForDeploymentReplicaReadyCount(t, kc, KEDAOperator, KEDANamespace, 3, 90, 2))

	CreateNamespace(t, kc, testNamespace)
	t.Cleanup(func() { DeleteNamespace(t, testNamespace) })
	d := struct{ Name, Namespace string }{Name: workloadName, Namespace: testNamespace}
	KubectlApplyWithTemplate(t, d, "operatorFailoverWorkload", workloadTemplate)
	metricName := waitForMetricName(t)

	listOptions := metav1.ListOptions{LabelSelector: adapterSelector.String()}
	oldAdapters, err := pods.List(t.Context(), listOptions)
	require.NoError(t, err)
	require.Len(t, oldAdapters.Items, 1)
	oldAdapter := &oldAdapters.Items[0]
	require.NoError(t, pods.Delete(t.Context(), oldAdapter.Name, deleteOptions(oldAdapter)))

	var replacement *corev1.Pod
	waitFor(t, "a new adapter to become ready", func(ctx context.Context) (bool, error) {
		list, err := pods.List(ctx, listOptions)
		if err != nil || len(list.Items) != 1 {
			return false, err
		}
		pod := &list.Items[0]
		if pod.UID == oldAdapter.UID || pod.DeletionTimestamp != nil || !kedautil.IsPodReady(pod) {
			return false, nil
		}
		replacement = pod
		return true, nil
	})
	waitForExternalMetric(t, kc, metricName)

	leader := waitForLeader(t, kc, "")
	leaderPod, err := pods.Get(t.Context(), leader, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, pods.Delete(t.Context(), leader, deleteOptions(leaderPod)))
	t.Logf("Operator leadership changed from %s to %s", leader, waitForLeader(t, kc, leader))
	waitFor(t, "the old leader pod to be gone", func(ctx context.Context) (bool, error) {
		_, err := pods.Get(ctx, leader, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	waitForExternalMetric(t, kc, metricName)

	currentAdapter, err := pods.Get(t.Context(), replacement.Name, metav1.GetOptions{})
	require.NoError(t, err, "the adapter should recover without being replaced")
	require.Equal(t, replacement.UID, currentAdapter.UID)
	for _, container := range currentAdapter.Status.ContainerStatuses {
		require.Zero(t, container.RestartCount, "adapter container %s restarted", container.Name)
	}
}

func deleteOptions(pod *corev1.Pod) metav1.DeleteOptions {
	return metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}}
}

func waitForLeader(t *testing.T, kc *kubernetes.Clientset, previous string) string {
	t.Helper()
	var leader string
	waitFor(t, "an elected operator", func(ctx context.Context) (bool, error) {
		lease, err := kc.CoordinationV1().Leases(KEDANamespace).Get(ctx, leaseName, metav1.GetOptions{})
		if err != nil || lease.Spec.HolderIdentity == nil {
			return false, err
		}
		// client-go constructs the identity as the pod hostname followed by an underscore and UUID.
		leader, _, _ = strings.Cut(*lease.Spec.HolderIdentity, "_")
		return leader != "" && leader != previous, nil
	})
	return leader
}

func waitForMetricName(t *testing.T) string {
	t.Helper()
	objects := GetKedaKubernetesClient(t).ScaledObjects(testNamespace)
	var name string
	waitFor(t, "the ScaledObject to publish its metric name", func(ctx context.Context) (bool, error) {
		so, err := objects.Get(ctx, workloadName, metav1.GetOptions{})
		if err != nil || len(so.Status.ExternalMetricNames) != 1 {
			return false, err
		}
		name = so.Status.ExternalMetricNames[0]
		return true, nil
	})
	return name
}

func waitForExternalMetric(t *testing.T, kc *kubernetes.Clientset, name string) {
	t.Helper()
	waitFor(t, "the aggregated API to return a metric value of 1", func(ctx context.Context) (bool, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		raw, err := kc.CoreV1().RESTClient().Get().
			AbsPath("/apis/external.metrics.k8s.io/v1beta1/namespaces", testNamespace, name).
			Param("labelSelector", kedav1alpha1.ScaledObjectOwnerAnnotation+"="+workloadName).
			SetHeader("Accept", "application/json").
			DoRaw(ctx)
		if err != nil {
			return false, err
		}
		var metrics v1beta1.ExternalMetricValueList
		if err := json.Unmarshal(raw, &metrics); err != nil {
			return false, err
		}
		if len(metrics.Items) != 1 || metrics.Items[0].MetricName != name || metrics.Items[0].Value.MilliValue() != 1000 {
			return false, fmt.Errorf("unexpected metric response: %s", raw)
		}
		return true, nil
	})
}

func waitFor(t *testing.T, description string, condition func(context.Context) (bool, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), recoveryTimeout)
	defer cancel()
	require.NoError(t, KedaEventually(ctx, condition, pollInterval), "timed out waiting for %s", description)
}
