/*
Copyright 2021 The KEDA Authors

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

package keda

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/eventemitter"
	"github.com/kedacore/keda/v2/pkg/k8s"
	"github.com/kedacore/keda/v2/pkg/metricscollector"
	"github.com/kedacore/keda/v2/pkg/scalers/authentication"
	"github.com/kedacore/keda/v2/pkg/scaling"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var cfg *rest.Config
var testEnv *envtest.Environment
var k8sClient client.Client

var ctx context.Context
var cancel context.CancelFunc

var promMetricsCollectorOnce sync.Once

const scaledJobKubernetesAPITimeout = 5 * time.Second

type jobCreateContextObservation struct {
	generateName string
	deadline     time.Time
	hasDeadline  bool
	observedAt   time.Time
}

type jobCreateObservingClient struct {
	client.Client
	observations chan<- jobCreateContextObservation
}

func (c *jobCreateObservingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if job, ok := obj.(*batchv1.Job); ok {
		deadline, hasDeadline := ctx.Deadline()
		select {
		case c.observations <- jobCreateContextObservation{
			generateName: job.GenerateName,
			deadline:     deadline,
			hasDeadline:  hasDeadline,
			observedAt:   time.Now(),
		}:
		default:
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}

type managerWithClient struct {
	ctrl.Manager
	client client.Client
}

func (m *managerWithClient) GetClient() client.Client {
	return m.client
}

var jobCreateContextObservations chan jobCreateContextObservation

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.UseDevMode(true), zap.WriteTo(GinkgoWriter)))

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}

	var err error
	done := make(chan any)
	go func() {
		defer GinkgoRecover()
		cfg, err = testEnv.Start()
		close(done)
	}()
	Eventually(done).WithTimeout(time.Minute).Should(BeClosed())
	Expect(err).ToNot(HaveOccurred())
	Expect(cfg).ToNot(BeNil())

	err = kedav1alpha1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	// +kubebuilder:scaffold:scheme

	ctx, cancel = context.WithCancel(context.Background())

	// Record the operator's Prometheus metrics, so that tests can check what the controllers leave behind
	promMetricsCollectorOnce.Do(func() {
		metricscollector.NewMetricsCollectors(metricscollector.Options{EnablePrometheusMetrics: true})
	})

	k8sManager, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme.Scheme,
	})
	Expect(err).ToNot(HaveOccurred())

	scaleClient, _, err := k8s.InitScaleClient(k8sManager)
	Expect(err).ToNot(HaveOccurred())

	authClientSet := &authentication.AuthClientSet{}

	err = (&ScaledObjectReconciler{
		Client:       k8sManager.GetClient(),
		Scheme:       k8sManager.GetScheme(),
		ScaleHandler: scaling.NewScaleHandler(k8sManager.GetClient(), scaleClient, k8sManager.GetScheme(), time.Duration(10), 0, 0, k8sManager.GetEventRecorder("keda-operator"), authClientSet),
		ScaleClient:  scaleClient,
		EventEmitter: eventemitter.NewEventEmitter(k8sManager.GetClient(), k8sManager.GetEventRecorder("keda-operator"), "kubernetes-default", nil),
	}).SetupWithManager(k8sManager, controller.Options{})
	Expect(err).ToNot(HaveOccurred())

	jobCreateContextObservations = make(chan jobCreateContextObservation, 100)
	scaledJobClient := &jobCreateObservingClient{
		Client:       k8sManager.GetClient(),
		observations: jobCreateContextObservations,
	}
	scaledJobManager := &managerWithClient{
		Manager: k8sManager,
		client:  scaledJobClient,
	}

	err = (&ScaledJobReconciler{
		Client:               k8sManager.GetClient(),
		Scheme:               k8sManager.GetScheme(),
		KubernetesAPITimeout: scaledJobKubernetesAPITimeout,
		EventEmitter:         eventemitter.NewEventEmitter(k8sManager.GetClient(), k8sManager.GetEventRecorder("keda-operator"), "kubernetes-default", nil),
		AuthClientSet:        authClientSet,
	}).SetupWithManager(scaledJobManager, controller.Options{})
	Expect(err).ToNot(HaveOccurred())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).ToNot(HaveOccurred())
	Expect(k8sClient).ToNot(BeNil())

	go func() {
		err = k8sManager.Start(ctx)
		Expect(err).ToNot(HaveOccurred())
	}()
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")

	// stop k8sManager
	cancel()

	err := testEnv.Stop()
	Expect(err).ToNot(HaveOccurred())
})

// recordObjectMetrics records a series of every operator metric that carries the name of a ScaledObject or ScaledJob in the default namespace
func recordObjectMetrics(name string, isScaledObject bool) {
	namespace := "default"
	metricscollector.RecordScalerMetric(namespace, name, "cronScaler", 0, "s0-cron", isScaledObject, 1)
	metricscollector.RecordScalerLatency(namespace, name, "cronScaler", 0, "s0-cron", isScaledObject, time.Second)
	metricscollector.RecordScalerActive(namespace, name, "cronScaler", 0, "s0-cron", isScaledObject, true)
	metricscollector.RecordScalerError(namespace, name, "cronScaler", 0, "s0-cron", isScaledObject, nil)
	metricscollector.RecordScalableObjectLatency(namespace, name, isScaledObject, time.Second)
	metricscollector.RecordHTTPClientRequest(0.1, http.StatusOK, false, "cronScaler", "trigger", "s0-cron", namespace, name)
	if isScaledObject {
		metricscollector.RecordScaledObjectError(namespace, name, errors.New("test error"))
		metricscollector.RecordScaledObjectPaused(namespace, name, false)
		metricscollector.RecordEmptyUpstreamResponse(namespace, name, "trigger", "s0-cron", "ScaledObject", false)
	} else {
		metricscollector.RecordScaledJobError(namespace, name, errors.New("test error"))
		metricscollector.RecordEmptyUpstreamResponse(namespace, name, "trigger", "s0-cron", "ScaledJob", false)
	}
}

// objectMetrics returns the operator's Prometheus series that carry the name of a ScaledObject or ScaledJob in the default namespace
func objectMetrics(name string) []string {
	metricFamilies, err := metrics.Registry.Gather()
	Expect(err).ToNot(HaveOccurred())

	var series []string
	for _, family := range metricFamilies {
		if !strings.HasPrefix(family.GetName(), "keda_") {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string, len(metric.GetLabel()))
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			if labels["namespace"] != "default" {
				continue
			}
			for _, key := range []string{"scaledObject", "scaledJob", "resource", "scaledResource", "scaled_resource"} {
				if labels[key] == name {
					series = append(series, fmt.Sprintf("%s%v", family.GetName(), labels))
					break
				}
			}
		}
	}
	return series
}
