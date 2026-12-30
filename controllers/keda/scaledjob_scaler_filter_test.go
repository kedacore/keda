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

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/mock/mock_eventemitter"
	"github.com/kedacore/keda/v2/pkg/mock/mock_scaling"
	"github.com/kedacore/keda/v2/pkg/scalerfilter"
)

var _ = Describe("ScaledJobScalerFilter", func() {
	AfterEach(func() {
		scalerfilter.Reset()
	})

	It("refuses a ScaledJob with a filtered scaler before deleting Jobs of the previous version", func() {
		// The filter is process-wide and the suite's manager keeps reconciling
		// objects of other specs, so this uses a trigger type that no other
		// spec in the suite uses.
		_, err := scalerfilter.Configure(nil, []string{"solr"})
		Expect(err).ToNot(HaveOccurred())

		scheme := runtime.NewScheme()
		Expect(kedav1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())

		scaledJob := &kedav1alpha1.ScaledJob{
			ObjectMeta: metav1.ObjectMeta{Name: "my-sj", Namespace: "my-ns", Generation: 2},
			Spec: kedav1alpha1.ScaledJobSpec{
				Triggers: []kedav1alpha1.ScaleTriggers{{Type: "solr"}},
			},
		}
		// A running Job of the previous generation, which the default rollout
		// strategy deletes during a reconcile.
		previousJob := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "my-sj-previous",
				Namespace:   "my-ns",
				Labels:      map[string]string{"scaledjob.keda.sh/name": "my-sj"},
				Annotations: map[string]string{"scaledjob.keda.sh/generation": "1"},
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(scaledJob, previousJob).
			WithStatusSubresource(&kedav1alpha1.ScaledJob{}).
			Build()

		// The mocks are strict: building scalers, starting a scale loop or
		// emitting a rollout cleanup event fails the test.
		ctrl := gomock.NewController(GinkgoT())
		scaleHandler := mock_scaling.NewMockScaleHandler(ctrl)
		scaleHandler.EXPECT().DeleteScalableObject(gomock.Any(), gomock.Any()).Return(nil)
		reconciler := ScaledJobReconciler{
			Client:       fakeClient,
			EventEmitter: mock_eventemitter.NewMockEventHandler(ctrl),
			scaleHandler: scaleHandler,
		}

		conditions := scaledJob.Status.Conditions.DeepCopy()
		msg, err := reconciler.reconcileScaledJob(context.Background(), logr.Discard(), scaledJob, &conditions)
		Expect(err).To(MatchError(ContainSubstring(`scaler type "solr" is disabled on this KEDA instance`)))
		Expect(msg).To(ContainSubstring(`scaler type "solr" is disabled on this KEDA instance`))

		Expect(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(previousJob), &batchv1.Job{})).To(Succeed())
	})
})
