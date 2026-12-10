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
	"sync"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/mock/mock_client"
	"github.com/kedacore/keda/v2/pkg/mock/mock_eventemitter"
	"github.com/kedacore/keda/v2/pkg/mock/mock_scaling"
)

// Each delete path on its own: the finalizer, and the NotFound branch of Reconcile that runs when an object is
// already gone. The specs that delete real objects in scaledobject_controller_test.go and scaledjob_controller_test.go
// go through both.
var _ = Describe("Metrics of a deleted ScaledObject or ScaledJob", func() {
	var (
		mockCtrl     *gomock.Controller
		client       *mock_client.MockClient
		scaleHandler *mock_scaling.MockScaleHandler
		eventEmitter *mock_eventemitter.MockEventHandler
	)

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		client = mock_client.NewMockClient(mockCtrl)
		scaleHandler = mock_scaling.NewMockScaleHandler(mockCtrl)
		eventEmitter = mock_eventemitter.NewMockEventHandler(mockCtrl)
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	// expectOnlyDeleted records series for name and for another name, runs deleteObject and checks that only the series of name are gone
	expectOnlyDeleted := func(name string, isScaledObject bool, deleteObject func()) {
		keptName := name + "-kept"
		recordObjectMetrics(name, isScaledObject)
		recordObjectMetrics(keptName, isScaledObject)
		Expect(objectMetrics(name)).ToNot(BeEmpty())
		kept := objectMetrics(keptName)

		deleteObject()

		Expect(objectMetrics(name)).To(BeEmpty())
		Expect(objectMetrics(keptName)).To(Equal(kept))
	}

	reconcileGone := func(reconcile func(context.Context, ctrl.Request) (ctrl.Result, error), name string) {
		client.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(apierrors.NewNotFound(schema.GroupResource{Group: "keda.sh"}, name))
		_, err := reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}})
		Expect(err).ToNot(HaveOccurred())
	}

	It("deletes the series of a ScaledObject that is already gone when it is reconciled", func() {
		reconciler := &ScaledObjectReconciler{Client: client}
		expectOnlyDeleted("so-gone", true, func() {
			reconcileGone(reconciler.Reconcile, "so-gone")
		})
	})

	It("deletes the series of a ScaledObject when its finalizer runs", func() {
		scaledObject := &kedav1alpha1.ScaledObject{
			ObjectMeta: metav1.ObjectMeta{Name: "so-finalized", Namespace: "default", Finalizers: []string{scaledObjectFinalizer}},
		}
		reconciler := &ScaledObjectReconciler{
			Client:                   client,
			ScaleHandler:             scaleHandler,
			EventEmitter:             eventEmitter,
			scaledObjectsGenerations: &sync.Map{},
		}
		scaleHandler.EXPECT().DeleteScalableObject(gomock.Any(), gomock.Any()).Return(nil)
		client.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
		eventEmitter.EXPECT().Emit(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())

		expectOnlyDeleted(scaledObject.Name, true, func() {
			err := reconciler.finalizeScaledObject(context.Background(), logr.Discard(), scaledObject, types.NamespacedName{Namespace: "default", Name: scaledObject.Name})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	It("deletes the series of a ScaledJob that is already gone when it is reconciled", func() {
		reconciler := &ScaledJobReconciler{Client: client}
		expectOnlyDeleted("sj-gone", false, func() {
			reconcileGone(reconciler.Reconcile, "sj-gone")
		})
	})

	It("deletes the series of a ScaledJob when its finalizer runs", func() {
		scaledJob := &kedav1alpha1.ScaledJob{
			ObjectMeta: metav1.ObjectMeta{Name: "sj-finalized", Namespace: "default", Finalizers: []string{scaledJobFinalizer}},
		}
		reconciler := &ScaledJobReconciler{
			Client:       client,
			EventEmitter: eventEmitter,
			scaleHandler: scaleHandler,
		}
		scaleHandler.EXPECT().DeleteScalableObject(gomock.Any(), gomock.Any()).Return(nil)
		client.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
		eventEmitter.EXPECT().Emit(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())

		expectOnlyDeleted(scaledJob.Name, false, func() {
			err := reconciler.finalizeScaledJob(context.Background(), logr.Discard(), scaledJob, types.NamespacedName{Namespace: "default", Name: scaledJob.Name})
			Expect(err).ToNot(HaveOccurred())
		})
	})
})
