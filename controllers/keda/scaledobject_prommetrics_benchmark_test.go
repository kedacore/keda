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
	"fmt"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
)

func benchmarkScaledObjects(b *testing.B, namespace string, count int) (*ScaledObjectReconciler, []*kedav1alpha1.ScaledObject) {
	b.Helper()
	setupPromMetrics(b)
	resetPromMetricsForBenchmark()
	b.Cleanup(resetPromMetricsForBenchmark)
	r := &ScaledObjectReconciler{}
	objects := make([]*kedav1alpha1.ScaledObject, count)
	for i := range objects {
		objects[i] = &kedav1alpha1.ScaledObject{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  namespace,
				Name:       fmt.Sprintf("app-%05d", i),
				UID:        types.UID(fmt.Sprintf("uid-%05d", i)),
				Generation: 1,
			},
			Spec: kedav1alpha1.ScaledObjectSpec{Triggers: []kedav1alpha1.ScaleTriggers{{Type: "prometheus"}}},
		}
		r.updatePromMetrics(objects[i], namespace+"/"+objects[i].Name)
	}
	for _, so := range objects {
		recordPromScalerSeries(namespace, so.Name, "prometheus", "queue", true)
	}
	return r, objects
}

func BenchmarkUpdatePromMetricsUnchanged(b *testing.B) {
	for _, population := range []int{1000, 20000} {
		for _, workers := range []int{5, 50} {
			b.Run(fmt.Sprintf("Objects%d/Workers%d", population, workers), func(b *testing.B) {
				namespace := fmt.Sprintf("metrics-benchmark-%d-%d", population, workers)
				r, objects := benchmarkScaledObjects(b, namespace, population)
				b.ReportAllocs()
				b.ResetTimer()

				var wg sync.WaitGroup
				for worker := range workers {
					wg.Add(1)
					go func(worker int) {
						defer wg.Done()
						for i := worker; i < b.N; i += workers {
							so := objects[i%population]
							r.updatePromMetrics(so, namespace+"/"+so.Name)
						}
					}(worker)
				}
				wg.Wait()
			})
		}
	}
}
