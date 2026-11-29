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

package metricscollector

import (
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type scaledObjectMetricIdentity struct {
	mutex      sync.RWMutex
	uid        types.UID
	generation int64
	registered bool
}

var scaledObjectMetricIdentities sync.Map

// ScaledObjectMetrics records scaler metrics only for the registered UID and generation.
type ScaledObjectMetrics struct {
	key        types.NamespacedName
	uid        types.UID
	generation int64
}

// ForScaledObject captures the identity of the object whose scaler is being queried.
func ForScaledObject(object metav1.Object) ScaledObjectMetrics {
	return ScaledObjectMetrics{
		key:        types.NamespacedName{Namespace: object.GetNamespace(), Name: object.GetName()},
		uid:        object.GetUID(),
		generation: object.GetGeneration(),
	}
}

// ResetScaledObjectMetrics registers the current identity and clears its scaler series.
// Recording and cleanup are serialized per object; neither holds the controller's bookkeeping lock.
func ResetScaledObjectMetrics(object metav1.Object) {
	resetScaledObjectMetrics(object, true)
}

// PauseScaledObjectMetrics clears scaler series and rejects observations while fully paused.
func PauseScaledObjectMetrics(object metav1.Object) {
	resetScaledObjectMetrics(object, false)
}

func resetScaledObjectMetrics(object metav1.Object, acceptObservations bool) {
	metrics := ForScaledObject(object)
	value, _ := scaledObjectMetricIdentities.LoadOrStore(metrics.key, &scaledObjectMetricIdentity{})
	identity := value.(*scaledObjectMetricIdentity)
	identity.mutex.Lock()
	defer identity.mutex.Unlock()

	identity.uid = metrics.uid
	identity.generation = metrics.generation
	identity.registered = acceptObservations
	DeleteScalerMetrics(metrics.key.Namespace, metrics.key.Name, true)
}

// ForgetScaledObjectMetrics stops accepting observations and releases identity bookkeeping.
// Series deletion is handled separately from identity bookkeeping.
func ForgetScaledObjectMetrics(namespace, name string) {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	value, ok := scaledObjectMetricIdentities.LoadAndDelete(key)
	if !ok {
		return
	}
	identity := value.(*scaledObjectMetricIdentity)
	identity.mutex.Lock()
	defer identity.mutex.Unlock()
	identity.registered = false
}

func (m ScaledObjectMetrics) record(observe func()) {
	value, ok := scaledObjectMetricIdentities.Load(m.key)
	if !ok {
		return
	}
	identity := value.(*scaledObjectMetricIdentity)
	identity.mutex.RLock()
	defer identity.mutex.RUnlock()
	if identity.registered && identity.uid == m.uid && identity.generation == m.generation {
		observe()
	}
}

// RecordMetric records a scaler's metric value for this object identity.
func (m ScaledObjectMetrics) RecordMetric(scaler string, triggerIndex int, metric string, value float64) {
	m.record(func() { RecordScalerMetric(m.key.Namespace, m.key.Name, scaler, triggerIndex, metric, true, value) })
}

// RecordLatency records a scaler query's duration for this object identity.
func (m ScaledObjectMetrics) RecordLatency(scaler string, triggerIndex int, metric string, value time.Duration) {
	m.record(func() { RecordScalerLatency(m.key.Namespace, m.key.Name, scaler, triggerIndex, metric, true, value) })
}

// RecordActive records a scaler's activity for this object identity.
func (m ScaledObjectMetrics) RecordActive(scaler string, triggerIndex int, metric string, active bool) {
	m.record(func() { RecordScalerActive(m.key.Namespace, m.key.Name, scaler, triggerIndex, metric, true, active) })
}

// RecordError records a scaler's error for this object identity.
func (m ScaledObjectMetrics) RecordError(scaler string, triggerIndex int, metric string, err error) {
	m.record(func() { RecordScalerError(m.key.Namespace, m.key.Name, scaler, triggerIndex, metric, true, err) })
}
