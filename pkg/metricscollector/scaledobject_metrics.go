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
	mutex            sync.RWMutex
	uid              types.UID
	generation       int64
	activeGeneration int64
	activeOwner      *scaledObjectMetricOwner
	epoch            uint64
	registered       bool
	paused           bool
}

type scaledObjectMetricOwner struct {
	epoch uint64
}

var scaledObjectMetricIdentities sync.Map

// ScaledObjectMetrics records scaler metrics only for the installed cache owner.
type ScaledObjectMetrics struct {
	key        types.NamespacedName
	uid        types.UID
	generation int64
	identity   *scaledObjectMetricIdentity
	owner      *scaledObjectMetricOwner
}

// ForScaledObject captures an object version and a distinct candidate cache owner.
func ForScaledObject(object metav1.Object) ScaledObjectMetrics {
	key := types.NamespacedName{Namespace: object.GetNamespace(), Name: object.GetName()}
	value, _ := scaledObjectMetricIdentities.Load(key)
	identity, _ := value.(*scaledObjectMetricIdentity)
	var owner *scaledObjectMetricOwner
	if identity != nil {
		identity.mutex.RLock()
		owner = &scaledObjectMetricOwner{epoch: identity.epoch}
		identity.mutex.RUnlock()
	}
	return ScaledObjectMetrics{
		key:        key,
		uid:        object.GetUID(),
		generation: object.GetGeneration(),
		identity:   identity,
		owner:      owner,
	}
}

// ReconcileScaledObjectMetrics tracks object metadata and reports identity changes
// for resource bookkeeping. Existing-generation observations remain valid until
// a replacement scaler cache is published. UID and pause changes clear series
// immediately; forceReset supports scalers whose metric names can change in place.
func ReconcileScaledObjectMetrics(object metav1.Object, paused, forceReset bool) bool {
	key := types.NamespacedName{Namespace: object.GetNamespace(), Name: object.GetName()}
	uid, generation := object.GetUID(), object.GetGeneration()
	value, _ := scaledObjectMetricIdentities.LoadOrStore(key, &scaledObjectMetricIdentity{})
	identity := value.(*scaledObjectMetricIdentity)
	identity.mutex.Lock()
	defer identity.mutex.Unlock()

	if current, ok := scaledObjectMetricIdentities.Load(key); !ok || current != identity {
		return false
	}
	replaced := !identity.registered || identity.uid != uid
	changed := replaced || identity.generation != generation
	needsReset := replaced || identity.paused != paused || (forceReset && identity.activeGeneration == generation)
	if replaced {
		identity.activeGeneration = generation
	}
	if replaced || identity.paused != paused {
		identity.epoch++
		identity.activeOwner = nil
	}
	identity.uid = uid
	identity.generation = generation
	identity.registered = true
	identity.paused = paused
	if needsReset {
		DeleteScalerMetrics(key.Namespace, key.Name, true)
	}
	return changed
}

// Matches identifies the immutable object version used to build a scaler cache.
func (m ScaledObjectMetrics) Matches(object metav1.Object) bool {
	return m.uid == object.GetUID() && m.generation == object.GetGeneration()
}

// ObjectVersion returns the immutable UID and generation used to build this cache.
func (m ScaledObjectMetrics) ObjectVersion() (types.UID, int64) {
	return m.uid, m.generation
}

// IsActive reports whether this cache still owns metric recording for the object.
func (m ScaledObjectMetrics) IsActive() bool {
	if m.identity == nil {
		return false
	}
	m.identity.mutex.RLock()
	defer m.identity.mutex.RUnlock()
	return m.isActive()
}

func (m ScaledObjectMetrics) isActive() bool {
	current, ok := scaledObjectMetricIdentities.Load(m.key)
	return ok && current == m.identity && m.identity.registered && !m.identity.paused &&
		m.identity.uid == m.uid && m.identity.activeGeneration == m.generation &&
		m.owner != nil && m.identity.activeOwner == m.owner
}

// Activate publishes a scaler cache while holding the same lock used by metric
// recording. A generation change clears series before the new cache is visible.
// Superseded builds and builds invalidated by deletion or pause transitions are rejected.
func (m ScaledObjectMetrics) Activate(publish func()) bool {
	identity := m.identity
	if identity == nil {
		return false
	}
	identity.mutex.Lock()
	defer identity.mutex.Unlock()
	if current, ok := scaledObjectMetricIdentities.Load(m.key); !ok || current != identity {
		return false
	}
	if !identity.registered || identity.paused || identity.uid != m.uid || m.owner == nil || m.owner.epoch != identity.epoch || m.generation < identity.generation || m.generation < identity.activeGeneration {
		return false
	}
	if identity.activeGeneration != m.generation {
		DeleteScalerMetrics(m.key.Namespace, m.key.Name, true)
	}
	identity.activeGeneration = m.generation
	identity.activeOwner = m.owner
	publish()
	return true
}

// ForgetScaledObjectMetrics stops accepting observations and releases identity bookkeeping.
// Series deletion is handled separately from identity bookkeeping.
func ForgetScaledObjectMetrics(namespace, name string) {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	value, ok := scaledObjectMetricIdentities.Load(key)
	if !ok {
		return
	}
	identity := value.(*scaledObjectMetricIdentity)
	identity.mutex.Lock()
	defer identity.mutex.Unlock()
	identity.registered = false
	scaledObjectMetricIdentities.CompareAndDelete(key, identity)
}

func (m ScaledObjectMetrics) record(observe func()) {
	if m.identity == nil {
		return
	}
	identity := m.identity
	identity.mutex.RLock()
	defer identity.mutex.RUnlock()
	if m.isActive() {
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
