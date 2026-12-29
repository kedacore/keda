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

package keda

import (
	"context"
	"errors"
	"sync"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/mock/mock_client"
	"github.com/kedacore/keda/v2/pkg/mock/mock_eventemitter"
	"github.com/kedacore/keda/v2/pkg/mock/mock_scale"
	"github.com/kedacore/keda/v2/pkg/mock/mock_scaling"
)

var _ = Describe("ScaledObjectFinalizer restoring the replica count", func() {
	var (
		reconciler     ScaledObjectReconciler
		client         *mock_client.MockClient
		scaleInterface *mock_scale.MockScaleInterface
		eventEmitter   *mock_eventemitter.MockEventHandler
		scaledObject   *kedav1alpha1.ScaledObject
		ctrl           *gomock.Controller
	)

	resource := schema.GroupResource{Group: "apps", Resource: "deployments"}
	conflict := apierrors.NewConflict(resource, "my-deployment", errors.New("the object has been modified"))

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		client = mock_client.NewMockClient(ctrl)
		eventEmitter = mock_eventemitter.NewMockEventHandler(ctrl)
		scaleHandler := mock_scaling.NewMockScaleHandler(ctrl)
		scaleHandler.EXPECT().DeleteScalableObject(gomock.Any(), gomock.Any()).Return(nil)
		scaleClient := mock_scale.NewMockScalesGetter(ctrl)
		scaleInterface = mock_scale.NewMockScaleInterface(ctrl)
		scaleClient.EXPECT().Scales("my-ns").Return(scaleInterface)
		reconciler = ScaledObjectReconciler{
			scaledObjectsGenerations: &sync.Map{},
			Client:                   client,
			EventEmitter:             eventEmitter,
			ScaleHandler:             scaleHandler,
			ScaleClient:              scaleClient,
		}

		originalReplicas := int32(3)
		scaledObject = &kedav1alpha1.ScaledObject{
			ObjectMeta: metav1.ObjectMeta{Name: "my-so", Namespace: "my-ns", Finalizers: []string{scaledObjectFinalizer}},
			Spec: kedav1alpha1.ScaledObjectSpec{
				ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "my-deployment"},
				Advanced:       &kedav1alpha1.AdvancedConfig{RestoreToOriginalReplicaCount: true},
				Triggers:       []kedav1alpha1.ScaleTriggers{{Type: "cron"}},
			},
			Status: kedav1alpha1.ScaledObjectStatus{
				OriginalReplicaCount: &originalReplicas,
				ScaleTargetGVKR:      &kedav1alpha1.GroupVersionKindResource{Group: "apps", Version: "v1", Kind: "Deployment", Resource: "deployments"},
			},
		}
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	finalize := func() error {
		return reconciler.finalizeScaledObject(context.Background(), logr.Discard(), scaledObject, "my-ns/my-so")
	}

	expectFinalizerRemoved := func() {
		client.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
		eventEmitter.EXPECT().Emit(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
	}

	scaleObject := func() *autoscalingv1.Scale { return &autoscalingv1.Scale{} }

	It("keeps the finalizer when reading the scale fails", func() {
		scaleInterface.EXPECT().Get(gomock.Any(), gomock.Any(), "my-deployment", gomock.Any()).Return(nil, errors.New("timeout"))

		Expect(finalize()).To(MatchError("timeout"))
		Expect(scaledObject.Finalizers).To(ContainElement(scaledObjectFinalizer))
	})

	It("keeps the finalizer when writing the scale fails", func() {
		scaleInterface.EXPECT().Get(gomock.Any(), gomock.Any(), "my-deployment", gomock.Any()).Return(scaleObject(), nil)
		scaleInterface.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("denied"))

		Expect(finalize()).To(MatchError("denied"))
		Expect(scaledObject.Finalizers).To(ContainElement(scaledObjectFinalizer))
	})

	It("reads the scale again after a conflict", func() {
		scaleInterface.EXPECT().Get(gomock.Any(), gomock.Any(), "my-deployment", gomock.Any()).Return(scaleObject(), nil).Times(2)
		var written int32
		gomock.InOrder(
			scaleInterface.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, conflict),
			scaleInterface.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, _ schema.GroupVersionResource, scale *autoscalingv1.Scale, _ metav1.UpdateOptions) (*autoscalingv1.Scale, error) {
					written = scale.Spec.Replicas
					return scale, nil
				}),
		)
		expectFinalizerRemoved()

		Expect(finalize()).To(Succeed())
		Expect(written).To(Equal(int32(3)))
		Expect(scaledObject.Finalizers).To(BeEmpty())
	})

	It("keeps the finalizer when every write conflicts", func() {
		attempts := retry.DefaultRetry.Steps
		scaleInterface.EXPECT().Get(gomock.Any(), gomock.Any(), "my-deployment", gomock.Any()).Return(scaleObject(), nil).Times(attempts)
		scaleInterface.EXPECT().Update(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, conflict).Times(attempts)

		Expect(finalize()).To(MatchError(conflict))
		Expect(scaledObject.Finalizers).To(ContainElement(scaledObjectFinalizer))
	})

	DescribeTable("finishes when the scaleTarget is gone",
		func(missing error) {
			scaleInterface.EXPECT().Get(gomock.Any(), gomock.Any(), "my-deployment", gomock.Any()).Return(nil, missing)
			expectFinalizerRemoved()

			Expect(finalize()).To(Succeed())
			Expect(scaledObject.Finalizers).To(BeEmpty())
		},
		Entry("not found", apierrors.NewNotFound(resource, "my-deployment")),
		Entry("its kind is no longer served", &meta.NoResourceMatchError{}),
	)
})
