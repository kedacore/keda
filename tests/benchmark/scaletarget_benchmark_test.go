//go:build e2e && benchmark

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

package benchmark

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	"github.com/kedacore/keda/v2/tests/helper"
)

var _ = godotenv.Load("../.env")

const (
	benchmarkNamespacePrefix = "scaletarget-benchmark-"
	metricsServerName        = "scaletarget-benchmark-metrics"
	metricsServiceName       = "scaletarget-benchmark-metrics-svc"
	webhookMetricsService    = "keda-admission-webhooks"
	cleanupReserve           = 3*time.Minute + 45*time.Second
	targetValuePerPod        = 10
	defaultObjectCount       = 50
	defaultConcurrency       = 20
	defaultReplicas          = 5
	defaultPollInterval      = 5
	defaultCooldown          = 5
)

var (
	benchmarkNamespace string
	scaleTargetGVR     = schema.GroupVersionResource{
		Group:    "testing.keda.sh",
		Version:  "v1alpha1",
		Resource: "scaletargets",
	}
	scaledObjectGVR = schema.GroupVersionResource{
		Group:    "keda.sh",
		Version:  "v1alpha1",
		Resource: "scaledobjects",
	}
)

type benchmarkConfig struct {
	scaledObjects   int
	concurrency     int
	targetReplicas  int64
	pollingInterval int
	cooldownPeriod  int
	holdDuration    time.Duration
	scaleTimeout    time.Duration
	outputFile      string
}

type metricsServerTemplateData struct {
	TestNamespace string
	DeployName    string
	ServiceName   string
}

const metricsServerTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.DeployName}}
  namespace: {{.TestNamespace}}
  labels:
    app: {{.DeployName}}
spec:
  replicas: 1
  selector:
    matchLabels:
      app: {{.DeployName}}
  template:
    metadata:
      labels:
        app: {{.DeployName}}
    spec:
      containers:
        - name: metrics
          image: ghcr.io/kedacore/tests-metrics-api
          ports:
            - containerPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: {{.ServiceName}}
  namespace: {{.TestNamespace}}
spec:
  selector:
    app: {{.DeployName}}
  ports:
    - name: http
      port: 8080
      targetPort: 8080
`

func TestScaleTargetBenchmark(t *testing.T) {
	cfg := loadBenchmarkConfig(t)
	ctx := t.Context()
	if deadline, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-cleanupReserve))
		defer cancel()
	}

	kc := helper.GetKubernetesClient(t)
	dyn := newBenchmarkDynamicClient(t)

	verifyScaleTargetOverlay(ctx, t, kc)

	var suffix [6]byte
	_, err := rand.Read(suffix[:])
	require.NoError(t, err, "generate benchmark namespace suffix")
	ns := fmt.Sprintf("%s%x", benchmarkNamespacePrefix, suffix)
	benchmarkNamespace = ns

	var nsUID types.UID
	fleetCleaned := false
	t.Cleanup(func() {
		if !fleetCleaned {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			_ = deleteAllScaledObjects(cleanupCtx, dyn, cfg.scaledObjects, cfg.concurrency)
			_ = helper.KedaEventually(cleanupCtx, func(c context.Context) (bool, error) {
				return scaledObjectsCleared(c, dyn)
			}, 500*time.Millisecond)
			cancel()
		}
		zero := int64(0)
		delOpts := metav1.DeleteOptions{GracePeriodSeconds: &zero}
		if nsUID != "" {
			delOpts.Preconditions = &metav1.Preconditions{UID: &nsUID}
		}
		delCtx, cancelDel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelDel()
		delErr := helper.KedaEventually(delCtx, func(c context.Context) (bool, error) {
			err := kc.CoreV1().Namespaces().Delete(c, ns, delOpts)
			if err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
			return true, nil
		}, 500*time.Millisecond)
		if assert.NoErrorf(t, delErr, "failed deleting benchmark namespace %s", ns) {
			waitDelCtx, cancelWaitDel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancelWaitDel()
			waitErr := helper.KedaEventually(waitDelCtx, func(c context.Context) (bool, error) {
				cur, getErr := kc.CoreV1().Namespaces().Get(c, ns, metav1.GetOptions{})
				if apierrors.IsNotFound(getErr) {
					return true, nil
				}
				if getErr != nil {
					return false, getErr
				}
				return nsUID != "" && cur.UID != nsUID, nil
			}, 500*time.Millisecond)
			assert.NoErrorf(t, waitErr, "timed out waiting for benchmark namespace %s deletion", ns)
		}
	})

	nsObj, err := kc.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   ns,
			Labels: map[string]string{"type": "e2e"},
		},
	}, metav1.CreateOptions{})
	if nsObj != nil {
		nsUID = nsObj.UID
	}
	require.NoError(t, err, "create unique benchmark namespace")
	t.Logf("Created benchmark namespace - %s", ns)

	tmplData := metricsServerTemplateData{
		TestNamespace: benchmarkNamespace,
		DeployName:    metricsServerName,
		ServiceName:   metricsServiceName,
	}

	helper.KubectlApplyWithTemplate(t, tmplData, "metricsServerTemplate", metricsServerTemplate)
	require.True(t,
		helper.WaitForDeploymentReplicaReadyCount(t, kc, metricsServerName, benchmarkNamespace, 1, 60, 2),
		"metrics-api deployment should become ready")
	_ = setMetricsAPIValue(ctx, t, kc, 0)

	createStart := time.Now()
	require.NoError(t, createFleet(ctx, dyn, cfg))
	createDur := time.Since(createStart)

	hpaStart := time.Now()
	waitForAllHPAs(ctx, t, kc, cfg.scaledObjects, cfg.scaleTimeout)
	hpaReadyDur := time.Since(hpaStart)

	scaleOutLatencies := driveAndMeasureConvergence(ctx, t, kc, dyn, cfg.scaledObjects, cfg.targetReplicas, int(cfg.targetReplicas)*targetValuePerPod, cfg.scaleTimeout)
	targetPods := countTargetWorkloadPods(ctx, t, kc)
	require.Zerof(t, targetPods, "ScaleTarget must schedule 0 target workload pods at peak scale (found %d)", targetPods)

	beforeMetrics := scrapeControlPlaneSnapshot(ctx, t, kc)
	holdElapsed := waitHoldWindow(ctx, t, cfg.holdDuration)
	afterMetrics := scrapeControlPlaneSnapshot(ctx, t, kc)

	scaleInLatencies := driveAndMeasureConvergence(ctx, t, kc, dyn, cfg.scaledObjects, 0, 0, cfg.scaleTimeout)

	deleteStart := time.Now()
	require.NoError(t, deleteAllScaledObjects(ctx, dyn, cfg.scaledObjects, cfg.concurrency))
	waitForZeroScaledObjects(ctx, t, dyn, cfg.scaleTimeout)
	fleetCleaned = true
	deleteDrainDur := time.Since(deleteStart)

	report := Report{
		ScaledObjects:        cfg.scaledObjects,
		TargetReplicas:       cfg.targetReplicas,
		TotalDesiredReplicas: int64(cfg.scaledObjects) * cfg.targetReplicas,
		TargetPodsScheduled:  targetPods,
		PollingIntervalSec:   cfg.pollingInterval,
		CooldownPeriodSec:    cfg.cooldownPeriod,
		HoldDurationSec:      round2(holdElapsed.Seconds()),
		CreateDurationMs:     durationMs(createDur),
		CreateObjectsPerSec:  round2(float64(cfg.scaledObjects) / max(0.001, createDur.Seconds())),
		HPAReadyDurationMs:   durationMs(hpaReadyDur),
		ScaleOutLatency:      SummarizeLatencies(scaleOutLatencies),
		ScaleInLatency:       SummarizeLatencies(scaleInLatencies),
		DeleteDrainMs:        durationMs(deleteDrainDur),
		Components:           diffSnapshots(t, beforeMetrics, afterMetrics),
	}

	t.Logf("\n%s", report.FormatTable())

	rawJSON, err := json.Marshal(report)
	require.NoError(t, err)
	t.Logf("BENCHMARK_RESULT_JSON=%s", string(rawJSON))

	if cfg.outputFile != "" {
		require.NoError(t, os.WriteFile(cfg.outputFile, append(rawJSON, '\n'), 0o600))
	}
}

func loadBenchmarkConfig(t *testing.T) benchmarkConfig {
	t.Helper()
	cfg := benchmarkConfig{
		scaledObjects:   envInt(t, "BENCHMARK_SCALED_OBJECTS", defaultObjectCount),
		concurrency:     envInt(t, "BENCHMARK_CONCURRENCY", defaultConcurrency),
		targetReplicas:  int64(envInt(t, "BENCHMARK_TARGET_REPLICAS", defaultReplicas)),
		pollingInterval: envInt(t, "BENCHMARK_POLLING_INTERVAL", defaultPollInterval),
		cooldownPeriod:  envInt(t, "BENCHMARK_COOLDOWN_PERIOD", defaultCooldown),
		holdDuration:    envDuration(t, "BENCHMARK_HOLD_DURATION", 15*time.Second),
		scaleTimeout:    envDuration(t, "BENCHMARK_SCALE_TIMEOUT", 5*time.Minute),
		outputFile:      os.Getenv("BENCHMARK_OUTPUT_FILE"),
	}
	if deadline, ok := t.Deadline(); ok && time.Until(deadline) <= cfg.holdDuration+cleanupReserve+time.Minute {
		t.Fatalf("test timeout (%s) must exceed BENCHMARK_HOLD_DURATION (%s) plus setup, convergence, and cleanup reserve (%s); increase BENCHMARK_TIMEOUT or -timeout",
			time.Until(deadline).Round(time.Second), cfg.holdDuration, cleanupReserve+time.Minute)
	}
	return cfg
}

func waitHoldWindow(ctx context.Context, t *testing.T, d time.Duration) time.Duration {
	t.Helper()
	holdStart := time.Now()
	holdTimer := time.NewTimer(d)
	select {
	case <-holdTimer.C:
	case <-ctx.Done():
		holdTimer.Stop()
		t.Fatalf("benchmark canceled during steady-state hold window: %v", ctx.Err())
	}
	return time.Since(holdStart)
}

func envInt(t *testing.T, key string, fallback int) int {
	t.Helper()
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	require.NoErrorf(t, err, "invalid integer %s=%q", key, raw)
	require.Positivef(t, v, "%s must be > 0", key)
	return v
}

func envDuration(t *testing.T, key string, fallback time.Duration) time.Duration {
	t.Helper()
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	require.NoErrorf(t, err, "invalid duration %s=%q", key, raw)
	require.GreaterOrEqualf(t, d, time.Duration(0), "%s must be >= 0", key)
	return d
}

func newBenchmarkDynamicClient(t *testing.T) dynamic.Interface {
	t.Helper()
	require.NotNil(t, helper.KubeConfig, "helper.KubeConfig must be initialized")
	restCfg := rest.CopyConfig(helper.KubeConfig)
	restCfg.QPS = 200
	restCfg.Burst = 400
	dyn, err := dynamic.NewForConfig(restCfg)
	require.NoError(t, err)
	return dyn
}

func verifyScaleTargetOverlay(ctx context.Context, t *testing.T, kc *kubernetes.Clientset) {
	t.Helper()
	waitOut, err := helper.ExecuteCommand("kubectl wait --for=condition=Established --timeout=30s crd/scaletargets.testing.keda.sh")
	require.NoErrorf(t, err, "ScaleTarget CRD not established (deploy KEDA with config/e2e via 'make deploy' first): %s", string(waitOut))
	_, err = kc.RbacV1().ClusterRoleBindings().Get(ctx, "keda-operator-e2e-scaletarget", metav1.GetOptions{})
	require.NoError(t, err, "ScaleTarget RBAC binding not found (deploy KEDA with config/e2e via 'make deploy' first)")
}

func createFleet(ctx context.Context, dyn dynamic.Interface, cfg benchmarkConfig) error {
	metricsURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080/api/value", metricsServiceName, benchmarkNamespace)
	maxReplicas := max(int64(10), cfg.targetReplicas*2)

	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(cfg.concurrency)

	for i := range cfg.scaledObjects {
		g.Go(func() error {
			targetName := fmt.Sprintf("st-bench-%04d", i)
			soName := scaledObjectNameFor(i)

			st := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "testing.keda.sh/v1alpha1",
					"kind":       "ScaleTarget",
					"metadata": map[string]any{
						"name":      targetName,
						"namespace": benchmarkNamespace,
					},
					"spec": map[string]any{
						"replicas": int64(0),
						"selector": "app=" + targetName,
					},
				},
			}
			if _, err := dyn.Resource(scaleTargetGVR).Namespace(benchmarkNamespace).Create(gCtx, st, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("create ScaleTarget %s: %w", targetName, err)
			}

			so := &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]any{
						"name":      soName,
						"namespace": benchmarkNamespace,
					},
					"spec": map[string]any{
						"scaleTargetRef": map[string]any{
							"apiVersion": "testing.keda.sh/v1alpha1",
							"kind":       "ScaleTarget",
							"name":       targetName,
						},
						"pollingInterval": int64(cfg.pollingInterval),
						"cooldownPeriod":  int64(cfg.cooldownPeriod),
						"minReplicaCount": int64(0),
						"maxReplicaCount": maxReplicas,
						"advanced": map[string]any{
							"horizontalPodAutoscalerConfig": map[string]any{
								"behavior": map[string]any{
									"scaleDown": map[string]any{
										"stabilizationWindowSeconds": int64(5),
									},
								},
							},
						},
						"triggers": []any{
							map[string]any{
								"type": "metrics-api",
								"metadata": map[string]any{
									"targetValue":   strconv.Itoa(targetValuePerPod),
									"url":           metricsURL,
									"valueLocation": "value",
								},
							},
						},
					},
				},
			}
			if _, err := dyn.Resource(scaledObjectGVR).Namespace(benchmarkNamespace).Create(gCtx, so, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("create ScaledObject %s: %w", soName, err)
			}
			return nil
		})
	}
	return g.Wait()
}

func waitForAllHPAs(ctx context.Context, t *testing.T, kc *kubernetes.Clientset, want int, timeout time.Duration) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	lastCount := 0
	lastLog := time.Now()
	err := helper.KedaEventually(waitCtx, func(c context.Context) (bool, error) {
		list, err := kc.AutoscalingV2().HorizontalPodAutoscalers(benchmarkNamespace).List(c, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		lastCount = len(list.Items)
		if lastCount < want && time.Since(lastLog) >= 15*time.Second {
			t.Logf("waiting for HPAs in %s: %d/%d", benchmarkNamespace, lastCount, want)
			lastLog = time.Now()
		}
		return lastCount >= want, nil
	}, 500*time.Millisecond)
	require.NoErrorf(t, err, "timed out waiting for %d HorizontalPodAutoscalers in %s (got %d/%d)", want, benchmarkNamespace, lastCount, want)
}

func countTargetWorkloadPods(ctx context.Context, t *testing.T, kc *kubernetes.Clientset) int {
	t.Helper()
	pods, err := kc.CoreV1().Pods(benchmarkNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app!=" + metricsServerName,
	})
	require.NoError(t, err)
	return len(pods.Items)
}

func setMetricsAPIValue(ctx context.Context, t *testing.T, kc *kubernetes.Clientset, val int) time.Time {
	t.Helper()
	writeStart := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := helper.KedaEventually(waitCtx, func(c context.Context) (bool, error) {
		res := kc.CoreV1().RESTClient().Post().
			Namespace(benchmarkNamespace).
			Resource("services").
			Name(metricsServiceName+":8080").
			SubResource("proxy", "api", "value", strconv.Itoa(val)).
			Do(c)
		if reqErr := res.Error(); reqErr != nil {
			return false, reqErr
		}
		return true, nil
	}, 250*time.Millisecond)
	require.NoErrorf(t, err, "failed to set metrics-api value=%d via service proxy", val)
	return writeStart
}

func driveAndMeasureConvergence(
	ctx context.Context,
	t *testing.T,
	kc *kubernetes.Clientset,
	dyn dynamic.Interface,
	totalObjects int,
	wantReplicas int64,
	metricVal int,
	timeout time.Duration,
) []time.Duration {
	t.Helper()

	watchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		mu          sync.Mutex
		convergedAt = make(map[string]time.Time, totalObjects)
		doneCh      = make(chan struct{})
		closeOnce   sync.Once
	)

	recordIfConverged := func(obj any) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return
		}
		rep, found, _ := unstructured.NestedInt64(u.Object, "spec", "replicas")
		if !found {
			rep = 0
		}
		if rep != wantReplicas {
			return
		}
		mu.Lock()
		if _, exists := convergedAt[u.GetName()]; !exists {
			convergedAt[u.GetName()] = time.Now()
			if len(convergedAt) >= totalObjects {
				closeOnce.Do(func() { close(doneCh) })
			}
		}
		mu.Unlock()
	}

	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dyn, 0, benchmarkNamespace, nil)
	defer func() {
		cancel()
		factory.Shutdown()
	}()

	inf := factory.ForResource(scaleTargetGVR).Informer()
	_, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    recordIfConverged,
		UpdateFunc: func(_, newObj any) { recordIfConverged(newObj) },
	})
	require.NoError(t, err)

	factory.Start(watchCtx.Done())
	require.Truef(t, cache.WaitForCacheSync(watchCtx.Done(), inf.HasSynced),
		"timed out syncing ScaleTarget informer for replicas=%d", wantReplicas)

	start := setMetricsAPIValue(ctx, t, kc, metricVal)

	select {
	case <-doneCh:
	case <-watchCtx.Done():
		mu.Lock()
		gotCount := len(convergedAt)
		mu.Unlock()
		t.Fatalf("timed out waiting for %d ScaleTargets to reach spec.replicas=%d (converged %d/%d)",
			totalObjects, wantReplicas, gotCount, totalObjects)
	}

	cancel()

	mu.Lock()
	defer mu.Unlock()
	samples := make([]time.Duration, 0, len(convergedAt))
	for _, ts := range convergedAt {
		samples = append(samples, max(0, ts.Sub(start)))
	}
	return samples
}

func scrapeControlPlaneSnapshot(ctx context.Context, t *testing.T, kc *kubernetes.Clientset) map[string]ComponentMetrics {
	t.Helper()
	services := []string{
		helper.KEDAOperator,
		helper.KEDAMetricsAPIServer,
		webhookMetricsService,
	}
	out := make(map[string]ComponentMetrics, len(services))
	for _, svc := range services {
		raw, err := kc.CoreV1().Services(helper.KEDANamespace).ProxyGet("http", svc, "8080", "metrics", nil).DoRaw(ctx)
		sampledAt := time.Now()
		if err != nil {
			t.Logf("WARN: skipping metrics scrape for %s/%s: %v", helper.KEDANamespace, svc, err)
			continue
		}
		parsed, parseErr := ParseComponentMetrics(raw)
		if parseErr != nil {
			t.Logf("WARN: failed parsing metrics for %s/%s: %v", helper.KEDANamespace, svc, parseErr)
			continue
		}
		parsed.SampledAt = sampledAt
		out[svc] = parsed
	}
	return out
}

func diffSnapshots(t *testing.T, before, after map[string]ComponentMetrics) map[string]ComponentDelta {
	t.Helper()
	deltas := make(map[string]ComponentDelta, len(after))
	for name, afterSnap := range after {
		beforeSnap, ok := before[name]
		if !ok {
			continue
		}
		delta, valid := ComputeComponentDelta(beforeSnap, afterSnap)
		if !valid {
			t.Logf("WARN: skipping metrics delta for %s/%s: process restart or counter reset detected", helper.KEDANamespace, name)
			continue
		}
		deltas[name] = delta
	}
	return deltas
}

func deleteAllScaledObjects(ctx context.Context, dyn dynamic.Interface, count, concurrency int) error {
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(concurrency)
	for i := range count {
		g.Go(func() error {
			name := scaledObjectNameFor(i)
			err := dyn.Resource(scaledObjectGVR).Namespace(benchmarkNamespace).Delete(gCtx, name, metav1.DeleteOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			return nil
		})
	}
	return g.Wait()
}

func scaledObjectsCleared(ctx context.Context, dyn dynamic.Interface) (bool, error) {
	list, err := dyn.Resource(scaledObjectGVR).Namespace(benchmarkNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	return len(list.Items) == 0, nil
}

func waitForZeroScaledObjects(ctx context.Context, t *testing.T, dyn dynamic.Interface, timeout time.Duration) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	remaining := -1
	err := helper.KedaEventually(waitCtx, func(c context.Context) (bool, error) {
		list, err := dyn.Resource(scaledObjectGVR).Namespace(benchmarkNamespace).List(c, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		remaining = len(list.Items)
		return remaining == 0, nil
	}, 500*time.Millisecond)
	require.NoErrorf(t, err, "timed out waiting for ScaledObjects to finish finalizer drain in %s (remaining %d)", benchmarkNamespace, remaining)
}

func scaledObjectNameFor(i int) string {
	return fmt.Sprintf("so-bench-%04d", i)
}
