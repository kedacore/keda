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
	"fmt"
	"sync"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	v2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/mock/mock_client"
	mock_scalers "github.com/kedacore/keda/v2/pkg/mock/mock_scaler"
	"github.com/kedacore/keda/v2/pkg/mock/mock_scaling"
	"github.com/kedacore/keda/v2/pkg/scalers"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	"github.com/kedacore/keda/v2/pkg/scaling/cache"
)

var _ = Describe("hpa", func() {
	var (
		reconciler   ScaledObjectReconciler
		scaleHandler *mock_scaling.MockScaleHandler
		client       *mock_client.MockClient
		statusWriter *mock_client.MockStatusWriter
		scaler       *mock_scalers.MockScaler
		logger       logr.Logger
		ctrl         *gomock.Controller
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		client = mock_client.NewMockClient(ctrl)
		scaleHandler = mock_scaling.NewMockScaleHandler(ctrl)
		scaler = mock_scalers.NewMockScaler(ctrl)
		statusWriter = mock_client.NewMockStatusWriter(ctrl)
		logger = logr.Discard()
		reconciler = ScaledObjectReconciler{
			Client:       client,
			ScaleHandler: scaleHandler,
		}
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	It("should remove deleted metric from health status", func() {
		numberOfFailures := int32(87)
		health := make(map[string]v1alpha1.HealthStatus)
		health["another metric name"] = v1alpha1.HealthStatus{
			NumberOfFailures: &numberOfFailures,
			Status:           v1alpha1.HealthStatusFailing,
		}

		scaledObject := setupTest(health, scaler, scaleHandler)

		var capturedScaledObject v1alpha1.ScaledObject
		client.EXPECT().Status().Return(statusWriter)
		statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(arg any, scaledObject *v1alpha1.ScaledObject, anotherArg any, opts ...any) {
			capturedScaledObject = *scaledObject
		})

		_, err := reconciler.getScaledObjectMetricSpecs(context.Background(), logger, scaledObject)

		Expect(err).ToNot(HaveOccurred())
		Expect(capturedScaledObject.Status.Health).To(BeEmpty())
	})

	It("should return error when scalers return empty metric specs", func() {
		scaledObject := &v1alpha1.ScaledObject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-scaled-object",
				Namespace: "test-namespace",
			},
		}

		emptyScaler := mock_scalers.NewMockScaler(ctrl)
		scalersCache := cache.ScalersCache{
			Scalers: []cache.ScalerBuilder{{
				Scaler: emptyScaler,
				Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
					return emptyScaler, &scalersconfig.ScalerConfig{}, nil
				},
			}},
			Recorder: nil,
		}

		ctx := context.Background()
		// Queried once directly and once more after the cache refreshed the scaler.
		emptyScaler.EXPECT().GetMetricSpecForScaling(ctx).Return([]v2.MetricSpec{}).Times(2)
		emptyScaler.EXPECT().Close(ctx).Return(nil)
		scaleHandler.EXPECT().GetScalersCache(ctx, gomock.Eq(scaledObject)).Return(&scalersCache, nil)

		specs, err := reconciler.getScaledObjectMetricSpecs(ctx, logger, scaledObject)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no metric specs returned from scalers"))
		// A ScaledObject with only unreachable scalers is retried like a partial discovery.
		Expect(err).To(MatchError(cache.ErrIncompleteMetricSpecDiscovery))
		Expect(specs).To(BeNil())
	})

	It("should return error when scalers return nil metric specs", func() {
		scaledObject := &v1alpha1.ScaledObject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-scaled-object",
				Namespace: "test-namespace",
			},
		}

		emptyScaler := mock_scalers.NewMockScaler(ctrl)
		scalersCache := cache.ScalersCache{
			Scalers: []cache.ScalerBuilder{{
				Scaler: emptyScaler,
				Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
					return emptyScaler, &scalersconfig.ScalerConfig{}, nil
				},
			}},
			Recorder: nil,
		}

		ctx := context.Background()
		// Queried once directly and once more after the cache refreshed the scaler.
		emptyScaler.EXPECT().GetMetricSpecForScaling(ctx).Return(nil).Times(2)
		emptyScaler.EXPECT().Close(ctx).Return(nil)
		scaleHandler.EXPECT().GetScalersCache(ctx, gomock.Eq(scaledObject)).Return(&scalersCache, nil)

		specs, err := reconciler.getScaledObjectMetricSpecs(ctx, logger, scaledObject)

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no metric specs returned from scalers"))
		Expect(specs).To(BeNil())
	})

	It("should not remove existing metric from health status", func() {
		numberOfFailures := int32(87)
		health := make(map[string]v1alpha1.HealthStatus)
		health["another metric name"] = v1alpha1.HealthStatus{
			NumberOfFailures: &numberOfFailures,
			Status:           v1alpha1.HealthStatusFailing,
		}

		health["some metric name"] = v1alpha1.HealthStatus{
			NumberOfFailures: &numberOfFailures,
			Status:           v1alpha1.HealthStatusFailing,
		}

		scaledObject := setupTest(health, scaler, scaleHandler)

		var capturedScaledObject v1alpha1.ScaledObject
		client.EXPECT().Status().Return(statusWriter)
		statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(arg any, scaledObject *v1alpha1.ScaledObject, anotherArg any, opts ...any) {
			capturedScaledObject = *scaledObject
		})

		_, err := reconciler.getScaledObjectMetricSpecs(context.Background(), logger, scaledObject)

		expectedHealth := make(map[string]v1alpha1.HealthStatus)
		expectedHealth["some metric name"] = v1alpha1.HealthStatus{
			NumberOfFailures: &numberOfFailures,
			Status:           v1alpha1.HealthStatusFailing,
		}

		Expect(err).ToNot(HaveOccurred())
		Expect(capturedScaledObject.Status.Health).To(HaveLen(1))
		Expect(capturedScaledObject.Status.Health).To(Equal(expectedHealth))
	})

	It("should keep the composite metric when a trigger fails discovery after being cached", func() {
		scaledObject := &v1alpha1.ScaledObject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-scaled-object",
				Namespace: "test-namespace",
			},
			Spec: v1alpha1.ScaledObjectSpec{
				Advanced: &v1alpha1.AdvancedConfig{
					ScalingModifiers: v1alpha1.ScalingModifiers{
						Formula: "metric_1 + metric_2",
						Target:  "2",
					},
				},
			},
		}

		flakyScaler := mock_scalers.NewMockScaler(ctrl)
		scalersCache := cache.ScalersCache{
			Scalers: []cache.ScalerBuilder{
				{
					Scaler:       scaler,
					ScalerConfig: scalersconfig.ScalerConfig{TriggerIndex: 0},
					Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
						return scaler, &scalersconfig.ScalerConfig{TriggerIndex: 0}, nil
					},
				},
				{
					Scaler:       flakyScaler,
					ScalerConfig: scalersconfig.ScalerConfig{TriggerIndex: 1},
					Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
						return flakyScaler, &scalersconfig.ScalerConfig{TriggerIndex: 1}, nil
					},
				},
			},
			Recorder:             nil,
			LastKnownMetricSpecs: cache.NewMetricSpecStore(0),
		}

		ctx := context.Background()
		scaler.EXPECT().GetMetricSpecForScaling(ctx).Return([]v2.MetricSpec{externalMetricSpec("s0-metric-1")}).Times(2)
		gomock.InOrder(
			flakyScaler.EXPECT().GetMetricSpecForScaling(ctx).Return([]v2.MetricSpec{externalMetricSpec("s1-metric-2")}),
			// Unreachable on the second reconcile, queried once more after the cache refreshed it.
			flakyScaler.EXPECT().GetMetricSpecForScaling(ctx).Return(nil).Times(2),
		)
		flakyScaler.EXPECT().Close(ctx).Return(nil)
		scaleHandler.EXPECT().GetScalersCache(ctx, gomock.Any()).Return(&scalersCache, nil).Times(2)

		var capturedScaledObject v1alpha1.ScaledObject
		client.EXPECT().Status().Return(statusWriter).Times(2)
		statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(arg any, scaledObject *v1alpha1.ScaledObject, anotherArg any, opts ...any) {
			capturedScaledObject = *scaledObject
		}).Times(2)

		_, err := reconciler.getScaledObjectMetricSpecs(ctx, logger, scaledObject)
		Expect(err).ToNot(HaveOccurred())

		specs, err := reconciler.getScaledObjectMetricSpecs(ctx, logger, scaledObject)

		Expect(err).ToNot(HaveOccurred())
		Expect(specs).To(HaveLen(1))
		Expect(specs[0].External.Metric.Name).To(Equal(v1alpha1.CompositeMetricName))
		Expect(capturedScaledObject.Status.CompositeScalerName).To(Equal(v1alpha1.CompositeMetricName))
		Expect(capturedScaledObject.Status.ExternalMetricNames).To(ConsistOf("s0-metric-1", "s1-metric-2"))
	})

	Describe("incomplete metric spec discovery after an operator restart", func() {
		var scaledObject *v1alpha1.ScaledObject

		BeforeEach(func() {
			reconciler.scaledObjectsGenerations = &sync.Map{}
			scaledObject = &v1alpha1.ScaledObject{
				ObjectMeta: v1.ObjectMeta{
					Name:       "test-scaled-object",
					Namespace:  "test-namespace",
					Generation: 3,
				},
			}
		})

		expectHPALookup := func(found bool) {
			key := types.NamespacedName{Name: "keda-hpa-test-scaled-object", Namespace: "test-namespace"}
			client.EXPECT().Get(gomock.Any(), key, gomock.Any()).DoAndReturn(func(_ context.Context, _ types.NamespacedName, hpa *v2.HorizontalPodAutoscaler, _ ...any) error {
				if !found {
					return apierrors.NewNotFound(schema.GroupResource{Group: "autoscaling", Resource: "horizontalpodautoscalers"}, key.Name)
				}
				hpa.Name = key.Name
				hpa.Namespace = key.Namespace
				return nil
			})
		}

		It("should start the scale loop once on the existing HPA", func() {
			ctx := context.Background()
			expectHPALookup(true)
			scaleHandler.EXPECT().HandleScalableObject(ctx, scaledObject).Return(nil).Times(1)

			Expect(reconciler.startScaleLoopOnExistingHPA(ctx, logger, scaledObject)).To(Succeed())
			// The retries of the failing reconcile must not restart the running loop.
			Expect(reconciler.startScaleLoopOnExistingHPA(ctx, logger, scaledObject)).To(Succeed())

			// The reconcile that completes discovery must not restart it either.
			changed, err := reconciler.scaledObjectGenerationChanged(logger, scaledObject)
			Expect(err).ToNot(HaveOccurred())
			Expect(changed).To(BeFalse())
		})

		It("should leave the conditions to the scale loop only while it runs on an incomplete discovery", func() {
			ctx := context.Background()
			discoveryErr := fmt.Errorf("failed to ensure HPA: %w", cache.ErrIncompleteMetricSpecDiscovery)

			// No loop yet, the reconciler is the only one reporting the failure.
			Expect(reconciler.scaleLoopOwnsConditions(scaledObject, discoveryErr)).To(BeFalse())

			expectHPALookup(true)
			scaleHandler.EXPECT().HandleScalableObject(ctx, scaledObject).Return(nil)
			Expect(reconciler.startScaleLoopOnExistingHPA(ctx, logger, scaledObject)).To(Succeed())

			Expect(reconciler.scaleLoopOwnsConditions(scaledObject, discoveryErr)).To(BeTrue())
			Expect(reconciler.scaleLoopOwnsConditions(scaledObject, fmt.Errorf("some other failure"))).To(BeFalse())
		})

		It("should keep the old HPA when the renamed one cannot be built", func() {
			ctx := context.Background()
			oldHpa := &v2.HorizontalPodAutoscaler{ObjectMeta: v1.ObjectMeta{Name: "old-name", Namespace: "test-namespace"}}
			scaleHandler.EXPECT().GetScalersCache(ctx, gomock.Any()).Return(nil, cache.ErrIncompleteMetricSpecDiscovery)
			client.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

			err := reconciler.renameHPA(ctx, logger, scaledObject, oldHpa, &v1alpha1.GroupVersionKindResource{})

			Expect(err).To(MatchError(cache.ErrIncompleteMetricSpecDiscovery))
		})

		It("should not start the scale loop without an HPA", func() {
			ctx := context.Background()
			expectHPALookup(false)
			scaleHandler.EXPECT().HandleScalableObject(gomock.Any(), gomock.Any()).Times(0)

			Expect(reconciler.startScaleLoopOnExistingHPA(ctx, logger, scaledObject)).To(Succeed())
		})

		It("should requeue after a fixed interval instead of failing the reconcile", func() {
			discoveryErr := fmt.Errorf("failed to ensure HPA: %w", cache.ErrIncompleteMetricSpecDiscovery)

			result, err := reconcileResult(discoveryErr)

			Expect(err).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(incompleteDiscoveryRequeueInterval))
		})

		It("should keep failing the reconcile on any other error", func() {
			otherErr := fmt.Errorf("some other failure")

			result, err := reconcileResult(otherErr)

			Expect(err).To(MatchError(otherErr))
			Expect(result.RequeueAfter).To(BeZero())

			result, err = reconcileResult(nil)

			Expect(err).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		})
	})

})

func setupTest(health map[string]v1alpha1.HealthStatus, scaler *mock_scalers.MockScaler, scaleHandler *mock_scaling.MockScaleHandler) *v1alpha1.ScaledObject {
	scaledObject := &v1alpha1.ScaledObject{
		ObjectMeta: v1.ObjectMeta{
			Name: "some scaled object name",
		},
		Status: v1alpha1.ScaledObjectStatus{
			Health: health,
		},
	}

	scalersCache := cache.ScalersCache{
		Scalers: []cache.ScalerBuilder{{
			Scaler: scaler,
			Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
				return scaler, &scalersconfig.ScalerConfig{}, nil
			},
		}},
		Recorder: nil,
	}
	metricSpec := v2.MetricSpec{
		External: &v2.ExternalMetricSource{
			Metric: v2.MetricIdentifier{
				Name: "some metric name",
			},
		},
	}
	metricSpecs := []v2.MetricSpec{metricSpec}
	ctx := context.Background()
	scaler.EXPECT().GetMetricSpecForScaling(ctx).Return(metricSpecs)
	scaleHandler.EXPECT().GetScalersCache(context.Background(), gomock.Eq(scaledObject)).Return(&scalersCache, nil)

	return scaledObject
}

func externalMetricSpec(name string) v2.MetricSpec {
	return v2.MetricSpec{
		Type: v2.ExternalMetricSourceType,
		External: &v2.ExternalMetricSource{
			Metric: v2.MetricIdentifier{
				Name: name,
			},
		},
	}
}
