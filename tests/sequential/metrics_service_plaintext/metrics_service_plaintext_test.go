//go:build e2e
// +build e2e

package metrics_service_plaintext_test

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"k8s.io/metrics/pkg/apis/external_metrics/v1beta1"
	"k8s.io/utils/ptr"

	. "github.com/kedacore/keda/v2/tests/helper"
)

const (
	testNamespace = "metrics-service-plaintext-test"
	plaintextFlag = "--metrics-service-insecure-plaintext"
	plaintextArg  = plaintextFlag + "=true"
)

//go:embed fixtures.yaml
var fixtures string

func TestMetricsServicePlaintext(t *testing.T) {
	kc := GetKubernetesClient(t)
	CreateNamespace(t, kc, testNamespace)
	t.Cleanup(func() { DeleteNamespace(t, testNamespace) })
	KubectlApplyWithTemplate(t, testNamespace, "metrics-service-plaintext", fixtures)

	t.Log("Querying external metrics with default mutual TLS")
	waitForExternalMetric(t, kc)

	var changed []*appsv1.Deployment
	t.Cleanup(func() {
		// Restore both pod templates before waiting for readiness: the adapter
		// cannot become ready until the operator speaks the same transport.
		var restored []*appsv1.Deployment
		for _, deployment := range changed {
			result, err := setPlaintext(t, kc, deployment.Name, false)
			if err != nil {
				t.Errorf("restore %s: %v", deployment.Name, err)
				continue
			}
			restored = append(restored, result)
		}
		waitForRollouts(t, kc, restored)
	})

	for _, name := range []string{KEDAOperator, KEDAMetricsAPIServer} {
		deployment, err := setPlaintext(t, kc, name, true)
		require.NoError(t, err)
		changed = append(changed, deployment)
	}
	waitForRollouts(t, kc, changed)

	t.Log("Querying external metrics with plaintext gRPC")
	waitForExternalMetric(t, kc)
}

func setPlaintext(t *testing.T, kc *kubernetes.Clientset, name string, enabled bool) (*appsv1.Deployment, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	deployments := kc.AppsV1().Deployments(KEDANamespace)
	var updated *appsv1.Deployment
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		deployment, err := deployments.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		for i := range deployment.Spec.Template.Spec.Containers {
			container := &deployment.Spec.Template.Spec.Containers[i]
			if container.Name != name {
				continue
			}
			if enabled {
				if slices.ContainsFunc(container.Args, func(arg string) bool {
					return arg == plaintextFlag || strings.HasPrefix(arg, plaintextFlag+"=")
				}) {
					return fmt.Errorf("%s already has %s set; this test expects the default transport", name, plaintextFlag)
				}
				container.Args = append(container.Args, plaintextArg)
			} else {
				container.Args = slices.DeleteFunc(container.Args, func(arg string) bool { return arg == plaintextArg })
			}
			updated, err = deployments.Update(ctx, deployment, metav1.UpdateOptions{})
			return err
		}
		return fmt.Errorf("deployment %s has no container named %s", name, name)
	})
	return updated, err
}

func waitForRollouts(t *testing.T, kc *kubernetes.Clientset, deployments []*appsv1.Deployment) {
	t.Helper()
	for _, d := range deployments {
		require.Truef(t, WaitForDeploymentRollout(t, kc, d.Name, d.Namespace, d.Generation, ptr.Deref(d.Spec.Replicas, 1), 90, 2),
			"deployment %s did not finish rolling out", d.Name)
	}
}

func waitForExternalMetric(t *testing.T, kc *kubernetes.Clientset) {
	t.Helper()
	path := "/apis/external.metrics.k8s.io/v1beta1/namespaces/" + testNamespace + "/s0-metric-api-value"
	var lastErr error
	err := wait.PollUntilContextTimeout(t.Context(), 2*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		raw, err := kc.CoreV1().RESTClient().Get().AbsPath(path).
			Param("labelSelector", "scaledobject.keda.sh/name=metrics-fixture").DoRaw(ctx)
		if err != nil {
			lastErr = err
			return false, nil
		}
		var metrics v1beta1.ExternalMetricValueList
		if err := json.Unmarshal(raw, &metrics); err != nil {
			return false, err
		}
		if len(metrics.Items) == 1 && metrics.Items[0].Value.Value() == 10 {
			return true, nil
		}
		lastErr = fmt.Errorf("expected one metric with value 10, got %s", raw)
		return false, nil
	})
	require.NoErrorf(t, err, "querying %s: %v", path, lastErr)
}
