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

package scaling

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	v2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/metrics/pkg/apis/external_metrics"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/common/message"
	"github.com/kedacore/keda/v2/pkg/eventreason"
	"github.com/kedacore/keda/v2/pkg/fallback"
	"github.com/kedacore/keda/v2/pkg/k8s"
	"github.com/kedacore/keda/v2/pkg/metricscollector"
	"github.com/kedacore/keda/v2/pkg/metricsservice/api"
	"github.com/kedacore/keda/v2/pkg/scalers"
	"github.com/kedacore/keda/v2/pkg/scalers/authentication"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	"github.com/kedacore/keda/v2/pkg/scaling/cache"
	"github.com/kedacore/keda/v2/pkg/scaling/cache/metricscache"
	"github.com/kedacore/keda/v2/pkg/scaling/executor"
	"github.com/kedacore/keda/v2/pkg/scaling/modifiers"
	"github.com/kedacore/keda/v2/pkg/scaling/resolver"
	"github.com/kedacore/keda/v2/pkg/scaling/scaledjob"
)

var (
	log = logf.Log.WithName("scale_handler")
)

// ScaleHandler encapsulates the logic of calling the right scalers for
// each ScaledObject and making the final scale decision and operation
type ScaleHandler interface {
	HandleScalableObject(ctx context.Context, scalableObject kedav1alpha1.ScalableObject) error
	DeleteScalableObject(ctx context.Context, scalableObject kedav1alpha1.ScalableObject) error
	GetScalersCache(ctx context.Context, scalableObject kedav1alpha1.ScalableObject) (*cache.ScalersCache, error)
	ClearScalersCache(ctx context.Context, scalableObject kedav1alpha1.ScalableObject) error

	GetScaledObjectMetrics(ctx context.Context, scaledObjectName, scaledObjectNamespace, metricName string) (*external_metrics.ExternalMetricValueList, error)
	SubscribeMetric(ctx context.Context, subscriber string, metricMetadata *api.ScaledObjectRef) bool
	UnsubscribeMetric(ctx context.Context, subscriber string, metadata *api.ScaledObjectRef) bool
	GetRawMetricsChan(subscriber string) (rawMetrics chan RawMetrics, done chan bool)

	// MetricSpecReconcileChan returns a channel of events that request a
	// ScaledObject reconcile. It is fed when an external-push scaler streams
	// updated metric specs (StreamMetricSpec) so the ScaledObject reconciler
	// can rebuild the HPA from the freshly cached specs.
	MetricSpecReconcileChan() <-chan event.GenericEvent
}

type scaleHandler struct {
	client                   client.Client
	scaleClient              k8s.ScalesGetter
	scaleLoopContexts        *sync.Map
	scaleExecutor            executor.ScaleExecutor
	globalHTTPTimeout        time.Duration
	kubernetesAPITimeout     time.Duration
	scaleLoopJitterMax       time.Duration
	recorder                 events.EventRecorder
	scalerCaches             map[string]*cache.ScalersCache
	scalerCachesLock         *sync.RWMutex
	scaledObjectsMetricCache metricscache.MetricsCache
	authClientSet            *authentication.AuthClientSet
	rawMetricsSubscriptions  map[string]*RawMetricSubscriptions
	// redundant, but it will speed up the lookups
	metricToSubscriptions map[metricMeta][]*RawMetricSubscriptions
	subsLock              *sync.RWMutex
	// metricSpecReconcileCh delivers reconcile requests for ScaledObjects whose
	// external-push scalers have streamed updated metric specs.
	metricSpecReconcileCh chan event.GenericEvent
}

// NewScaleHandler creates a ScaleHandler object
func NewScaleHandler(client client.Client, scaleClient k8s.ScalesGetter, reconcilerScheme *runtime.Scheme, globalHTTPTimeout, kubernetesAPITimeout, scaleLoopJitterMax time.Duration, recorder events.EventRecorder, authClientSet *authentication.AuthClientSet) ScaleHandler {
	return &scaleHandler{
		client:                   client,
		scaleClient:              scaleClient,
		scaleLoopContexts:        &sync.Map{},
		scaleExecutor:            executor.NewScaleExecutor(client, scaleClient, reconcilerScheme, kubernetesAPITimeout, recorder),
		globalHTTPTimeout:        globalHTTPTimeout,
		kubernetesAPITimeout:     kubernetesAPITimeout,
		scaleLoopJitterMax:       scaleLoopJitterMax,
		recorder:                 recorder,
		scalerCaches:             map[string]*cache.ScalersCache{},
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		authClientSet:            authClientSet,
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
		metricSpecReconcileCh:    make(chan event.GenericEvent, 1024),
	}
}

// jitterOffset returns the delay before the first poll of a scale loop: a stable value in
// [0, min(pollingInterval, jitterMax)) derived from the UID of the object. It returns zero when
// jitter is disabled (jitterMax <= 0) or pollingInterval <= 0.
func jitterOffset(uid types.UID, pollingInterval, jitterMax time.Duration) time.Duration {
	if pollingInterval <= 0 || jitterMax <= 0 {
		return 0
	}
	window := min(pollingInterval, jitterMax)
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(uid))
	return time.Duration(hash.Sum64() % uint64(window))
}

// MetricSpecReconcileChan returns the channel of reconcile requests triggered
// by streamed metric spec updates. See the ScaleHandler interface for details.
func (h *scaleHandler) MetricSpecReconcileChan() <-chan event.GenericEvent {
	return h.metricSpecReconcileCh
}

// enqueueMetricSpecReconcile asks the ScaledObject reconciler to reconcile the
// named ScaledObject. Updates are never dropped because the shared reconcile
// channel is full; instead this call waits for channel capacity or returns
// when ctx is cancelled.
func (h *scaleHandler) enqueueMetricSpecReconcile(ctx context.Context, name, namespace string) {
	evt := event.GenericEvent{Object: &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}}
	select {
	case <-ctx.Done():
	case h.metricSpecReconcileCh <- evt:
	}
}

// watchMetricSpecUpdates forwards streamed metric spec updates into the latest
// ScalersCache for the ScaledObject. This keeps StreamMetricSpec working across
// cache invalidations caused by scaler errors, where the original cache
// instance is closed and replaced but the existing push-scaler stream is still
// alive.
//
// The watcher is bound to the identity (uid and generation) of the ScaledObject
// that created it. Because cancelling the scale-loop context does not guarantee
// the watcher stops before it processes a buffered stream response (Go may pick
// the stream case over ctx.Done() when both are ready), the resolved cache is
// verified against that identity before applying the update. This prevents a
// stale watcher from writing an old generation's metric spec into a newer
// generation's cache, or into a cache belonging to a different object that was
// recreated under the same namespace and name. Same-identity cache
// replacements (e.g. after a scaler error) keep the same uid and generation, so
// legitimate updates still flow.
func (h *scaleHandler) watchMetricSpecUpdates(ctx context.Context, scaledObjectName, scaledObjectNamespace string, triggerIndex int, streamer scalers.MetricSpecStreamer, uid types.UID, generation int64) {
	logger := log.WithValues("namespace", scaledObjectNamespace, "name", scaledObjectName, "triggerIndex", triggerIndex)

	for {
		select {
		case <-ctx.Done():
			return
		case specs, ok := <-streamer.MetricSpecChan():
			if !ok {
				return
			}

			// Fast-path: bail out if the scale loop was cancelled while this
			// response was buffered. This is only an optimization; the identity
			// check below is the actual guard against applying stale updates.
			if ctx.Err() != nil {
				return
			}

			// UpdateMetricSpecForScaler also rejects these, but a scaler that
			// streams no metric specs is a scaler bug worth surfacing rather
			// than dropping silently.
			if len(specs) == 0 {
				logger.V(1).Info("ignoring streamed metric spec update with no metric specs")
				continue
			}

			scalersCache, err := h.getScalersCacheForScaledObject(ctx, scaledObjectName, scaledObjectNamespace)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				logger.Error(err, "error getting scalers cache for metric spec update")
				continue
			}

			// UpdateMetricSpecForScaler validates the cache identity (uid and
			// generation) and applies the update atomically under the cache
			// lock, so the cache cannot become stale between the check and the
			// write.
			if scalersCache.UpdateMetricSpecForScaler(triggerIndex, specs, uid, generation) {
				h.enqueueMetricSpecReconcile(ctx, scaledObjectName, scaledObjectNamespace)
			}
		}
	}
}

/// --------------------------------------------------------------------------- ///
/// ----------            Scaling logic related methods               --------- ///
/// --------------------------------------------------------------------------- ///

// HandleScalableObject is the initial method when Scalable is created and it handles the main scaling logic
func (h *scaleHandler) HandleScalableObject(ctx context.Context, scalableObject kedav1alpha1.ScalableObject) error {
	withTriggers, err := kedav1alpha1.AsDuckWithTriggers(scalableObject)
	if err != nil {
		log.Error(err, "error duck typing object into withTrigger", "scalableObject", scalableObject)
		return err
	}

	key := withTriggers.GenerateIdentifier()
	ctx, cancel := context.WithCancel(ctx)

	// cancel the outdated ScaleLoop for the same ScaledObject (if exists)
	value, loaded := h.scaleLoopContexts.LoadOrStore(key, cancel)
	if loaded {
		cancelValue, ok := value.(context.CancelFunc)
		if ok {
			cancelValue()
		}
		h.scaleLoopContexts.Store(key, cancel)
	} else {
		h.recorder.Eventf(withTriggers, nil, corev1.EventTypeNormal, eventreason.KEDAScalersStarted, "ScalersWatchStarted", "%s", message.ScalerStartMsg)
	}

	// a mutex is used to synchronize scale requests per scalableObject
	scalingMutex := &sync.Mutex{}

	// passing deep copy of ScaledObject/ScaledJob to the scaleLoop go routines, it's a precaution to not have global objects shared between threads
	go h.startPushScalers(ctx, withTriggers, scalableObject.DeepCopyObject().(kedav1alpha1.ScalableObject), scalingMutex)
	go h.startScaleLoop(ctx, withTriggers, scalableObject.DeepCopyObject().(kedav1alpha1.ScalableObject), scalingMutex)
	return nil
}

// DeleteScalableObject stops handling logic for input ScalableObject
func (h *scaleHandler) DeleteScalableObject(ctx context.Context, scalableObject kedav1alpha1.ScalableObject) error {
	withTriggers, err := kedav1alpha1.AsDuckWithTriggers(scalableObject)
	if err != nil {
		log.Error(err, "error duck typing object into withTrigger", "scalableObject", scalableObject)
		return err
	}

	key := withTriggers.GenerateIdentifier()
	result, hasScaleLoopContext := h.scaleLoopContexts.Load(key)
	if hasScaleLoopContext {
		cancel, isCancelFunc := result.(context.CancelFunc)
		if isCancelFunc {
			cancel()
		}
		h.scaleLoopContexts.Delete(key)
	} else {
		log.V(1).Info("ScalableObject was not found in controller cache", "key", key)
	}

	// Cache entries can exist even when HPA creation fails before the scale loop starts.
	h.scaledObjectsMetricCache.Delete(key)
	if err := h.ClearScalersCache(ctx, scalableObject); err != nil {
		log.Error(err, "error clearing scalers cache", "scalableObject", scalableObject, "key", key)
	}

	if hasScaleLoopContext {
		h.recorder.Eventf(withTriggers, nil, corev1.EventTypeNormal, eventreason.KEDAScalersStopped, eventreason.KEDAScalersStopped, "%s", "Stopped scalers watch")
	}

	return nil
}

// startScaleLoop blocks forever and checks the scalableObject based on its pollingInterval
func (h *scaleHandler) startScaleLoop(ctx context.Context, withTriggers *kedav1alpha1.WithTriggers, scalableObject kedav1alpha1.ScalableObject, scalingMutex sync.Locker) {
	logger := log.WithValues("type", withTriggers.Kind, "namespace", withTriggers.Namespace, "name", withTriggers.Name)

	pollingInterval := withTriggers.GetPollingInterval()
	logger.V(1).Info("Watching with pollingInterval", "PollingInterval", pollingInterval)
	if offset := jitterOffset(withTriggers.UID, pollingInterval, h.scaleLoopJitterMax); offset > 0 {
		logger.V(1).Info("Delaying first poll", "InitialDelay", offset)
		jitterTimer := time.NewTimer(offset)
		select {
		case <-jitterTimer.C:
		case <-ctx.Done():
			jitterTimer.Stop()
			logger.V(1).Info("Context canceled before first poll")
			h.clearScaleLoopCaches(ctx, withTriggers, scalableObject, logger)
			return
		}
	}

	_, isScaledObject := scalableObject.(*kedav1alpha1.ScaledObject)
	next := time.Now()

	for {
		// we calculate the next execution time based on the pollingInterval and record the difference
		// between the expected execution time and the real execution time
		delay := time.Since(next)
		metricscollector.RecordScalableObjectLatency(withTriggers.Namespace, withTriggers.Name, isScaledObject, delay)

		tmr := time.NewTimer(pollingInterval)
		next = time.Now().Add(pollingInterval)

		h.checkScalers(ctx, scalableObject, scalingMutex)

		select {
		case <-tmr.C:
			tmr.Stop()
		case <-ctx.Done():
			logger.V(1).Info("Context canceled")
			h.clearScaleLoopCaches(ctx, withTriggers, scalableObject, logger)
			tmr.Stop()
			return
		}
	}
}

func (h *scaleHandler) clearScaleLoopCaches(ctx context.Context, withTriggers *kedav1alpha1.WithTriggers, scalableObject kedav1alpha1.ScalableObject, logger logr.Logger) {
	h.scaledObjectsMetricCache.Delete(withTriggers.GenerateIdentifier())
	if err := h.ClearScalersCache(ctx, scalableObject); err != nil {
		logger.Error(err, "error clearing scalers cache")
	}
}

// startPushScalers starts all push scalers defined in the input scalableOjbect
func (h *scaleHandler) startPushScalers(ctx context.Context, withTriggers *kedav1alpha1.WithTriggers, scalableObject kedav1alpha1.ScalableObject, scalingMutex sync.Locker) {
	logger := log.WithValues("type", withTriggers.Kind, "namespace", withTriggers.Namespace, "name", withTriggers.Name)
	scalersCache, err := h.GetScalersCache(ctx, scalableObject)
	if err != nil {
		logger.Error(err, "Error getting scalers", "object", scalableObject)
		return
	}

	for i, ps := range scalersCache.GetPushScalers() {
		// Only ScaledObjects own an HPA that can be re-targeted via StreamMetricSpec.
		if so, isScaledObject := scalableObject.(*kedav1alpha1.ScaledObject); isScaledObject {
			if streamer, ok := ps.Scaler.(scalers.MetricSpecStreamer); ok {
				go h.watchMetricSpecUpdates(ctx, so.Name, so.Namespace, ps.TriggerIndex, streamer, so.UID, so.Generation)
			}
		}
		go func(s scalers.PushScaler, triggerIndex, pushScalerIndex int) {
			activeCh := make(chan bool)
			go s.Run(ctx, activeCh)
			for {
				select {
				case <-ctx.Done():
					return
				case active, channelOpen := <-activeCh:
					if !channelOpen {
						logger.V(1).Info("Push scaler channel closed", "scalableObject", scalableObject, "pushScalerIndex", pushScalerIndex)
						return
					}
					if !active {
						// inactivation events are ignored and inactivation happens through the standard metric scaling logic
						logger.V(4).Info("Push scaler inactivation event received", "scalableObject", scalableObject, "pushScalerIndex", pushScalerIndex)
						continue
					}
					switch scalableObject.(type) {
					case *kedav1alpha1.ScaledObject:
						// fetch fresh SO from cache to get up-to-date ExternalMetricNames
						freshSO := &kedav1alpha1.ScaledObject{}
						if err := h.client.Get(ctx, types.NamespacedName{Name: scalableObject.GetName(), Namespace: scalableObject.GetNamespace()}, freshSO); err != nil {
							logger.Error(err, "error fetching ScaledObject for push scaler")
							continue
						}
						metricName := metricNameForTriggerIndex(freshSO.Status.ExternalMetricNames, triggerIndex)
						if metricName == "" {
							logger.V(1).Info("Could not resolve metric name for push scaler, will retry on next activation", "triggerIndex", triggerIndex)
							continue
						}
						opts := executor.ScaleExecutorOptions{
							ForPushScalerMetric: metricName,
							ActiveTriggers:      []string{metricName},
						}
						scalingMutex.Lock()
						result := h.scaleExecutor.RequestScale(ctx, freshSO, active, false, opts)
						h.handleResult(ctx, freshSO, result)
						scalingMutex.Unlock()
					case *kedav1alpha1.ScaledJob:
						logger.Info("Warning: External Push Scaler does not support ScaledJob", "object", scalableObject)
					}
				}
			}
		}(ps.Scaler, ps.TriggerIndex, i)
	}
}

// metricNameForTriggerIndex finds the external metric name for the given trigger index from the ExternalMetricNames list. Metric names follow the format "s{index}-{name}".
func metricNameForTriggerIndex(metricNames []string, triggerIndex int) string {
	prefix := fmt.Sprintf("s%d-", triggerIndex)
	for _, name := range metricNames {
		if strings.HasPrefix(name, prefix) {
			return name
		}
	}
	return ""
}

// metricNamesForTriggerIndex returns every external metric name owned by the given trigger index.
// A single scaler can expose more than one external metric, so the metric-spec failure path has to
// drive fallback for all of them, not just the first match.
func metricNamesForTriggerIndex(metricNames []string, triggerIndex int) []string {
	prefix := fmt.Sprintf("s%d-", triggerIndex)
	var owned []string
	for _, name := range metricNames {
		if strings.HasPrefix(name, prefix) {
			owned = append(owned, name)
		}
	}
	return owned
}

// handleResult applies the ScaleResult to the scalable object's status in the API server.
// It fetches the latest object, merges the result fields, and performs a single status patch with conflict retry.
func (h *scaleHandler) handleResult(ctx context.Context, obj kedav1alpha1.ScalableObject, result executor.ScaleResult) {
	logger := log.WithValues("namespace", obj.GetNamespace(), "name", obj.GetName())
	withTriggers, err := kedav1alpha1.AsDuckWithTriggers(obj)
	if err != nil {
		logger.Error(err, "error duck typing object into withTrigger")
		return
	}
	operationCtx, cancel := context.WithTimeout(ctx, withTriggers.GetPollingInterval()+h.kubernetesAPITimeout)
	defer cancel()
	if result.Error != nil {
		logger.Error(result.Error, "error during scaling")
	}

	// Compute the triggers activity delta by comparing the executor's desired state against the baseline
	// the delta is then safely applied to the freshly fetched object on retries
	var activityUpdates map[string]kedav1alpha1.TriggerActivityStatus
	var activityRemovals map[string]struct{}
	if result.TriggersActivity != nil {
		baseline := obj.GetStatusTriggersActivity()
		activityUpdates = make(map[string]kedav1alpha1.TriggerActivityStatus)
		for k, v := range result.TriggersActivity {
			if existing, ok := baseline[k]; !ok || existing != v {
				activityUpdates[k] = v
			}
		}
		activityRemovals = make(map[string]struct{})
		for k := range baseline {
			if _, ok := result.TriggersActivity[k]; !ok {
				activityRemovals[k] = struct{}{}
			}
		}
	}

	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := reflect.New(reflect.TypeOf(obj).Elem()).Interface().(kedav1alpha1.ScalableObject)
		if err := h.client.Get(operationCtx, types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, current); err != nil {
			return err
		}

		original := current.DeepCopyObject().(client.Object)

		// apply conditions from the result
		conds := current.GetStatusConditions()
		for _, cond := range result.Conditions {
			conds.SetCondition(cond.Type, cond.Status, cond.Reason, cond.Message)
		}

		// apply last active time
		if result.LastActiveTime != nil {
			current.SetStatusLastActiveTime(result.LastActiveTime)
		}

		// Apply paused replica count only when explicitly set
		if result.PauseReplicas != nil {
			current.SetStatusPausedReplicaCount(result.PauseReplicas)
		}

		// apply triggers activity delta
		if activityUpdates != nil || activityRemovals != nil {
			existing := current.GetStatusTriggersActivity()
			maps.Copy(existing, activityUpdates)
			for k := range activityRemovals {
				delete(existing, k)
			}
			current.SetStatusTriggersActivity(existing)
		}

		// skip the patch if nothing changed
		if equality.Semantic.DeepEqual(original, current) {
			return nil
		}

		return h.client.Status().Patch(operationCtx, current, client.MergeFrom(original))
	})
	if err != nil {
		logger.Error(err, "failed to update status")
	}
}

// checkScalers contains the main logic for the ScaleHandler scaling logic.
// It'll check each trigger active status then call RequestScale
func (h *scaleHandler) checkScalers(ctx context.Context, scalableObject kedav1alpha1.ScalableObject, scalingMutex sync.Locker) {
	scalingMutex.Lock()
	defer scalingMutex.Unlock()
	switch obj := scalableObject.(type) {
	case *kedav1alpha1.ScaledObject:
		err := h.client.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, obj)
		if err != nil {
			log.Error(err, "error getting scaledObject", "object", scalableObject)
			return
		}
		fallbackStatus := obj.Status.Conditions.GetFallbackCondition().Status
		isActive, isError, metricsRecords, activeTriggers, isFallbackActive, err := h.getScaledObjectState(ctx, obj)
		if err != nil {
			if errors.Is(err, cache.ErrCacheClosed) {
				// The scalers cache was closed while its state was being
				// collected (e.g. the ScaledObject is being deleted), so this
				// tick has no usable state. Skip it quietly instead of
				// logging an error, matching the ScaledJob and HPA paths.
				log.V(1).Info("discarding scale decision, scalers cache is closed", "scaledObject.Namespace", obj.Namespace, "scaledObject.Name", obj.Name)
				return
			}
			log.Error(err, "error getting state of scaledObject", "scaledObject.Namespace", obj.Namespace, "scaledObject.Name", obj.Name)
			return
		}

		if isFallbackActive && fallbackStatus != metav1.ConditionTrue {
			h.recorder.Eventf(obj, nil, corev1.EventTypeNormal, eventreason.ScaledObjectFallbackActivated, eventreason.ScaledObjectFallbackActivated, "%s", message.ScaledObjectFallbackActivatedMsg)
		} else if !isFallbackActive && fallbackStatus == metav1.ConditionTrue {
			h.recorder.Eventf(obj, nil, corev1.EventTypeNormal, eventreason.ScaledObjectFallbackDeactivated, eventreason.ScaledObjectFallbackDeactivated, "%s", message.ScaledObjectFallbackDeactivatedMsg)
		}

		result := h.scaleExecutor.RequestScale(ctx, obj, isActive, isError, executor.ScaleExecutorOptions{ActiveTriggers: activeTriggers})
		h.handleResult(ctx, obj, result)

		if len(metricsRecords) > 0 {
			log.V(1).Info("Storing metrics to cache", "scaledObject.Namespace", obj.Namespace, "scaledObject.Name", obj.Name, "metricsRecords", metricsRecords)
			h.scaledObjectsMetricCache.StoreRecords(obj.GenerateIdentifier(), metricsRecords)
		}
	case *kedav1alpha1.ScaledJob:
		err := h.client.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, obj)
		if err != nil {
			log.Error(err, "error getting scaledJob", "scaledJob.Namespace", obj.Namespace, "scaledJob.Name", obj.Name)
			return
		}

		isActive, isError, scaleTo, maxScale, activeTriggers := h.getScaledJobState(ctx, obj)

		result := h.scaleExecutor.RequestJobScale(ctx, obj, isActive, isError, scaleTo, maxScale, executor.ScaleExecutorOptions{ActiveTriggers: activeTriggers})
		h.handleResult(ctx, obj, result)
	}
}

/// --------------------------------------------------------------------------- ///
/// ----------              ScalersCache related methods              --------- ///
/// --------------------------------------------------------------------------- ///

// GetScalersCache returns cache for input scalableObject, if the object is not found in the cache, it returns a new one
// if the input object is ScaledObject, it also compares the Generation of the input of object with the one stored in the cache,
// this is needed for out of scalerLoop invocations of this method (in package `controllers/keda`).
func (h *scaleHandler) GetScalersCache(ctx context.Context, scalableObject kedav1alpha1.ScalableObject) (*cache.ScalersCache, error) {
	withTriggers, err := kedav1alpha1.AsDuckWithTriggers(scalableObject)
	if err != nil {
		return nil, err
	}
	key := withTriggers.GenerateIdentifier()
	generation := withTriggers.Generation

	return h.performGetScalersCache(ctx, key, scalableObject, &generation, "", "", "")
}

// getScalersCacheForScaledObject returns cache for input ScaledObject, referenced by name and namespace
// we don't need to compare the Generation, because this method should be called only inside scale loop, where we have up to date object.
func (h *scaleHandler) getScalersCacheForScaledObject(ctx context.Context, scaledObjectName, scaledObjectNamespace string) (*cache.ScalersCache, error) {
	key := kedav1alpha1.GenerateIdentifier("ScaledObject", scaledObjectNamespace, scaledObjectName)

	return h.performGetScalersCache(ctx, key, nil, nil, "ScaledObject", scaledObjectNamespace, scaledObjectName)
}

// performGetScalersCache returns cache for input scalableObject, it is common code used by GetScalersCache() and getScalersCacheForScaledObject() methods
func (h *scaleHandler) performGetScalersCache(ctx context.Context, key string, scalableObject kedav1alpha1.ScalableObject, scalableObjectGeneration *int64, scalableObjectKind, scalableObjectNamespace, scalableObjectName string) (*cache.ScalersCache, error) {
	h.scalerCachesLock.RLock()

	if cache, ok := h.scalerCaches[key]; ok {
		// generation was specified -> let's include it in the check as well
		if scalableObjectGeneration != nil {
			if cache.ScalableObjectGeneration == *scalableObjectGeneration {
				h.scalerCachesLock.RUnlock()
				return cache, nil
			}
		} else {
			h.scalerCachesLock.RUnlock()
			return cache, nil
		}
	}

	h.scalerCachesLock.RUnlock()

	if scalableObject == nil {
		switch scalableObjectKind {
		case "ScaledObject":
			scaledObject := &kedav1alpha1.ScaledObject{}
			err := h.client.Get(ctx, types.NamespacedName{Name: scalableObjectName, Namespace: scalableObjectNamespace}, scaledObject)
			if err != nil {
				log.Error(err, "failed to get ScaledObject", "name", scalableObjectName, "namespace", scalableObjectNamespace)
				return nil, err
			}
			scalableObject = scaledObject
		case "ScaledJob":
			scaledJob := &kedav1alpha1.ScaledJob{}
			err := h.client.Get(ctx, types.NamespacedName{Name: scalableObjectName, Namespace: scalableObjectNamespace}, scaledJob)
			if err != nil {
				log.Error(err, "failed to get ScaledJob", "name", scalableObjectName, "namespace", scalableObjectNamespace)
				return nil, err
			}
			scalableObject = scaledJob
		default:
			err := fmt.Errorf("unknown ScalableObjectKind, got=%q", scalableObjectKind)
			log.Error(err, "unknown kind", "name", scalableObjectName, "namespace", scalableObjectNamespace)
			return nil, err
		}
	}

	withTriggers, err := kedav1alpha1.AsDuckWithTriggers(scalableObject)
	if err != nil {
		return nil, err
	}

	podTemplateSpec, containerName, err := resolver.ResolveScaleTargetPodSpec(ctx, h.client, scalableObject)
	if err != nil {
		return nil, err
	}

	asMetricSource := false
	switch obj := scalableObject.(type) {
	case *kedav1alpha1.ScaledObject:
		asMetricSource = obj.IsUsingModifiers()
	default:
	}

	scalers, err := h.buildScalers(ctx, withTriggers, podTemplateSpec, containerName, asMetricSource)
	if err != nil {
		return nil, err
	}

	newCache := &cache.ScalersCache{
		Scalers:                  scalers,
		ScalableObjectGeneration: withTriggers.Generation,
		Recorder:                 h.recorder,
		ReaderDrainBudget:        max(5*time.Second, 2*h.globalHTTPTimeout),
	}
	switch obj := scalableObject.(type) {
	case *kedav1alpha1.ScaledObject:
		if obj.Spec.Advanced != nil && obj.Spec.Advanced.ScalingModifiers.Formula != "" {
			// validate scalingModifiers struct and compile formula
			program, err := kedav1alpha1.ValidateAndCompileScalingModifiers(obj)
			if err != nil {
				log.Error(err, "error validating-compiling scalingModifiers")
				return nil, err
			}
			newCache.CompiledFormula = program
		}
		newCache.ScaledObject = obj
	default:
	}

	h.scalerCachesLock.Lock()
	defer h.scalerCachesLock.Unlock()

	if oldCache, ok := h.scalerCaches[key]; ok {
		// Scalers Close() could be impacted by timeouts, blocking the mutex
		// until the timeout happens. Instead of locking the mutex, we take
		// the old cache item and we close it in another goroutine, not locking
		// the cache: https://github.com/kedacore/keda/issues/5083
		go oldCache.Close(ctx)
	}

	h.scalerCaches[key] = newCache
	return h.scalerCaches[key], nil
}

// ClearScalersCache invalidates the scalers cache for the input scalableObject.
// Metric records are kept; they are only deleted when the scalable object is stopped.
func (h *scaleHandler) ClearScalersCache(ctx context.Context, scalableObject kedav1alpha1.ScalableObject) error {
	withTriggers, err := kedav1alpha1.AsDuckWithTriggers(scalableObject)
	if err != nil {
		return err
	}

	key := withTriggers.GenerateIdentifier()

	h.scalerCachesLock.Lock()
	defer h.scalerCachesLock.Unlock()
	if cache, ok := h.scalerCaches[key]; ok {
		log.V(1).WithValues("key", key).Info("Removing entry from ScalersCache; scaler close runs asynchronously")
		delete(h.scalerCaches, key)
		go cache.Close(ctx)
	}

	return nil
}

/// --------------------------------------------------------------------------- ///
/// ----------             ScaledObject related methods               --------- ///
/// --------------------------------------------------------------------------- ///

// metricSpecError holds the fallback outcome for a scaler whose metric spec could not be
// retrieved. A single scaler can own more than one external metric, so the fallback is
// resolved per metric and the results are aggregated here.
type metricSpecErrorFallback struct {
	// metrics holds the fallback values produced for the failed scaler. For the static /
	// current-replicas behaviors these are real fallback metrics; for the scalingModifiers
	// behavior they are the "nil" placeholder metrics the formula engine consumes.
	metrics []external_metrics.ExternalMetricValue
	// triggerPairs maps each produced metric name to its trigger name, so the scalingModifiers
	// formula can pair the placeholder with the failed trigger.
	triggerPairs map[string]string
	// fallbackActive is true when whole-object fallback metrics were produced (non-modifier
	// behaviors). It must drive the ScaledObject fallback condition and HPA response.
	fallbackActive bool
	// placeholderActive is true when scalingModifiers produced placeholder metrics past the
	// threshold. GetMetricsWithFallback intentionally reports fallbackActive=false in that
	// case so the formula still runs, so this is tracked separately and must not be confused
	// with whole-object fallback.
	placeholderActive bool
}

// fallbackForMetricSpecError feeds the per-metric fallback health counter when a scaler's
// metric spec cannot be retrieved (for example an external gRPC scaler that has become
// unreachable). The regular fallback path runs once a metric spec is known and the metric
// value fetch fails, but when the spec lookup itself fails the per-trigger loop never runs,
// so the counter is never incremented and fallback can never activate. This is the primary
// scenario fallback is meant to cover, so the failure is routed through the same
// fallback.GetMetricsWithFallback machinery here.
//
// The metric names are recovered from the ScaledObject status (ExternalMetricNames), which the
// operator keeps populated for the life of the HPA, so they are still available during the
// outage. Every metric owned by the failed trigger is processed, each with its own health key
// and fallback value. The real metric target (type and value) is recovered from the scaler's
// last-known cached metric specs when available so doFallback computes the correct value; when
// no cached spec exists a positive AverageValue target is synthesised so doFallback still
// produces a well-defined replica count.
func (h *scaleHandler) fallbackForMetricSpecError(ctx context.Context, scaledObject *kedav1alpha1.ScaledObject, scalersCache *cache.ScalersCache, triggerIndex int, triggerName string, specErr error, logger logr.Logger) metricSpecErrorFallback {
	result := metricSpecErrorFallback{triggerPairs: map[string]string{}}

	metricNames := metricNamesForTriggerIndex(scaledObject.Status.ExternalMetricNames, triggerIndex)
	if len(metricNames) == 0 {
		// Without a known metric name the health counter has no key to track, so there is
		// nothing to do beyond the error already surfaced by the caller.
		logger.V(1).Info("could not resolve metric name for failed scaler, skipping fallback counter", "scaler", triggerName, "triggerIndex", triggerIndex)
		return result
	}

	// Recover the last-known metric specs so the real target (type and value) can be reused.
	// doFallback multiplies the target by fallback.replicas, so using a synthetic unit target
	// would return a value the HPA then rescales against its own target, yielding the wrong
	// replica count. cachedSpecs is nil when the scaler never streamed a spec, in which case a
	// synthetic AverageValue target is used as a last resort.
	cachedSpecs := scalersCache.CachedMetricSpecsForScaler(triggerIndex)

	soh := fallback.ScaledObjectHandler{
		Ctx:          ctx,
		KubeClient:   h.client,
		ScaleClient:  h.scaleClient,
		UpdateLock:   &scalersCache.ScaledObjectUpdateLock,
		ScaledObject: scaledObject,
	}

	for _, metricName := range metricNames {
		metricSpec := metricSpecForFallback(metricName, cachedSpecs)

		metrics, fallbackActive, err := fallback.GetMetricsWithFallback(soh, nil, specErr, metricName, metricSpec)
		if err != nil {
			// Below the failure threshold GetMetricsWithFallback returns the suppressed error,
			// which is the same error the caller already logged, so keep this quiet.
			logger.V(1).Info("fallback not active yet for failed metric spec", "scaler", triggerName, "metricName", metricName)
			continue
		}

		if len(metrics) == 0 {
			continue
		}

		result.metrics = append(result.metrics, metrics...)
		result.triggerPairs[metricName] = triggerName

		// scalingModifiers past the threshold returns a placeholder metric with
		// fallbackActive=false, on purpose, so the formula still runs and treats the trigger
		// as nil. That placeholder must be retained and paired with its trigger, but it must
		// not flip the whole-object fallback flag.
		if fallbackActive {
			result.fallbackActive = true
			logger.Info("Fallback activated for unreachable scaler", "scaler", triggerName, "metricName", metricName)
		} else {
			result.placeholderActive = true
			logger.V(1).Info("Fallback placeholder produced for unreachable scaler with scalingModifiers", "scaler", triggerName, "metricName", metricName)
		}
	}

	return result
}

// metricSpecForFallback returns the metric spec to use when driving fallback for a metric whose
// live spec could not be retrieved. It reuses the metric's last-known cached spec (preserving
// the real target type and value) when one is available, otherwise it synthesises a positive
// AverageValue target so doFallback can still compute a replica count.
func metricSpecForFallback(metricName string, cachedSpecs []v2.MetricSpec) v2.MetricSpec {
	for i := range cachedSpecs {
		if cachedSpecs[i].External != nil && cachedSpecs[i].External.Metric.Name == metricName {
			return cachedSpecs[i]
		}
	}

	return v2.MetricSpec{
		External: &v2.ExternalMetricSource{
			Metric: v2.MetricIdentifier{Name: metricName},
			Target: v2.MetricTarget{
				Type:         v2.AverageValueMetricType,
				AverageValue: resource.NewQuantity(1, resource.DecimalSI),
			},
		},
	}
}

// processMetricsWithFallback processes metrics with fallback support and handles metric recording
func (h *scaleHandler) processMetricsWithFallback(soh fallback.ScaledObjectHandler, rawMetrics []external_metrics.ExternalMetricValue, rawErr error, metricName string, triggerName string, triggerIndex int, metricSpec v2.MetricSpec, sendRawMetricsCondition bool, isMetricActive bool, logger logr.Logger) ([]external_metrics.ExternalMetricValue, bool, error) {
	// check if we need to set a fallback
	metrics, fallbackActive, err := fallback.GetMetricsWithFallback(soh, rawMetrics, rawErr, metricName, metricSpec)
	so := soh.ScaledObject

	if err != nil {
		logger.Error(err, "error getting metric for trigger", "trigger", triggerName)
	} else {
		// Record metrics
		for _, metric := range metrics {
			metricValue := metric.Value.AsApproximateFloat64()
			metricscollector.RecordScalerMetric(so.Namespace, so.Name, triggerName, triggerIndex, metric.MetricName, true, metricValue)
		}

		// Send raw metrics if conditions are met
		if sendRawMetricsCondition {
			go h.sendWhenSubscribed(so.Name, so.Namespace, triggerName, isMetricActive, metrics)
		}
	}

	return metrics, fallbackActive, err
}

// observeMetric is the single place a trigger source is observed on behalf of a ScaledObject:
// it queries the scaler for the given metric, records the query latency and applies fallback
// processing. When cachedRaw is set (a useCachedMetrics record, refreshed by the scale loop
// every pollingInterval), it is used as the raw query outcome instead of querying the trigger
// source. rawMetricsMode selects which raw-metrics subscription source the observation is
// streamed to. The returned error is non-nil only when the scalers cache was replaced mid-read
// (cache.ErrCacheClosed); the caller should discard the observation, the next iteration uses
// the fresh cache.
func (h *scaleHandler) observeMetric(ctx context.Context, logger logr.Logger, scaledObject *kedav1alpha1.ScaledObject, scalersCache *cache.ScalersCache, triggerIndex int, triggerName string, spec v2.MetricSpec, cachedRaw *metricscache.MetricsRecord, rawMetricsMode RawMetricsMode) (metricscache.MetricsRecord, error) {
	metricName := spec.External.Metric.Name

	var rawMetrics []external_metrics.ExternalMetricValue
	var isMetricActive bool
	var rawErr error
	if cachedRaw != nil {
		rawMetrics = cachedRaw.Metric
		isMetricActive = cachedRaw.IsMetricActive
		rawErr = cachedRaw.ScalerError
		logger.V(1).Info("Reading metrics from cache", "scaler", triggerName, "metricName", metricName, "metricsRecord", *cachedRaw)
	} else {
		var latency time.Duration
		rawMetrics, isMetricActive, latency, rawErr = scalersCache.GetMetricsAndActivityForScaler(ctx, triggerIndex, metricName)
		if latency != -1 {
			metricscollector.RecordScalerLatency(scaledObject.Namespace, scaledObject.Name, triggerName, triggerIndex, metricName, true, latency)
		}
		logger.V(1).Info("Getting metrics and activity from scaler", "scaler", triggerName, "metricName", metricName, "metrics", rawMetrics, "activity", isMetricActive, "scalerError", rawErr)
	}
	if errors.Is(rawErr, cache.ErrCacheClosed) {
		return metricscache.MetricsRecord{}, rawErr
	}

	soh := fallback.ScaledObjectHandler{
		Ctx:          ctx,
		KubeClient:   h.client,
		ScaleClient:  h.scaleClient,
		UpdateLock:   &scalersCache.ScaledObjectUpdateLock,
		ScaledObject: scaledObject,
	}
	metrics, fallbackActive, err := h.processMetricsWithFallback(soh, rawMetrics, rawErr, metricName, triggerName, triggerIndex, spec, shouldSendRawMetrics(rawMetricsMode), isMetricActive, logger)
	return metricscache.MetricsRecord{
		Metric:         metrics,
		IsMetricActive: isMetricActive,
		FallbackActive: fallbackActive,
		ScalerError:    err,
	}, nil
}

// triggerNameForScaler returns the trigger name configured on the scalable object for the
// scaler, falling back to the scaler's type name when the trigger has no name.
func triggerNameForScaler(scaler scalers.Scaler, scalerConfig scalersconfig.ScalerConfig) string {
	if scalerConfig.TriggerName != "" {
		return scalerConfig.TriggerName
	}
	return strings.Replace(fmt.Sprintf("%T", scaler), "*scalers.", "", 1)
}

// GetScaledObjectMetrics returns metrics for specified metric name for a ScaledObject identified by its name and namespace.
// It could either query the metric value directly from the scaler or from a cache, that's being stored for the scaler.
func (h *scaleHandler) GetScaledObjectMetrics(ctx context.Context, scaledObjectName, scaledObjectNamespace, metricsName string) (*external_metrics.ExternalMetricValueList, error) {
	logger := log.WithValues("scaledObject.Namespace", scaledObjectNamespace, "scaledObject.Name", scaledObjectName)
	var matchingMetrics []external_metrics.ExternalMetricValue
	var fallbackMetrics []external_metrics.ExternalMetricValue

	scalersCache, err := h.getScalersCacheForScaledObject(ctx, scaledObjectName, scaledObjectNamespace)
	metricscollector.RecordScaledObjectError(scaledObjectNamespace, scaledObjectName, err)

	if err != nil {
		return nil, fmt.Errorf("error getting scalers %w", err)
	}

	var scaledObject *kedav1alpha1.ScaledObject
	if scalersCache.ScaledObject != nil {
		scaledObject = scalersCache.ScaledObject
	} else {
		err := fmt.Errorf("scaledObject not found in the cache")
		logger.Error(err, "scaledObject not found in the cache")
		return nil, err
	}
	isScalerError := false
	scaledObjectIdentifier := scaledObject.GenerateIdentifier()

	// returns all relevant metrics for current scaler (standard is one metric,
	// composite scaler gets all external metrics for further computation)
	metricsArray, err := h.getTrueMetricArray(ctx, metricsName, scaledObject)
	if err != nil {
		logger.Error(err, "error getting true metrics array, probably because of invalid cache")
	}
	metricTriggerPairList := make(map[string]string)
	isFallbackActive := false
	// hasUnhandledScalerError records whether any scaler error was left unhandled, i.e. not
	// absorbed by whole-object fallback or by a scalingModifiers placeholder. It is tracked per
	// trigger rather than globally so that a scalingModifiers placeholder on one trigger does not
	// mask a genuine below-threshold failure on another: the early error return below must still
	// fire when a real failure went unhandled, even if some other trigger produced a placeholder.
	hasUnhandledScalerError := false

	// let's check metrics for all scalers in a ScaledObject
	// as we can have multiple metrics in parallel for scaling modifiers
	// we parallelize the scalers process to speed up the
	// querying of the metric sources
	type metricResult struct {
		record            metricscache.MetricsRecord
		metricTriggerPair map[string]string
		metricName        string
		triggerName       string
		triggerIndex      int
		observed          bool
	}
	allScalers, scalerConfigs := scalersCache.GetScalers()
	// When the scale loop derives the ScaledObject state from the metrics observed here instead
	// of querying the trigger sources itself (see hpaObservedRecord), this is the only place the
	// trigger sources are polled, so persist the observations for the loop.
	storeRecordsForState := scaledObject.UsesHPAObservations()
	// the matching metrics length has to be the same as required metrics length
	matchingMetricsChan := make(chan metricResult, len(metricsArray))
	wg := sync.WaitGroup{}
	for triggerIndex := range allScalers {
		triggerName := triggerNameForScaler(allScalers[triggerIndex], scalerConfigs[triggerIndex])

		metricSpecs, err := scalersCache.GetMetricSpecForScalingForScaler(ctx, triggerIndex)
		if errors.Is(err, cache.ErrCacheClosed) {
			continue
		}
		if err != nil {
			isScalerError = true
			logger.Error(err, "error getting metric spec for the scaler", "scaler", triggerName)
			scalersCache.Recorder.Eventf(scaledObject, nil, corev1.EventTypeWarning, eventreason.KEDAScalerFailed, eventreason.KEDAScalerFailed, "%s", err.Error())

			// The per-trigger metric loop below never runs when the spec lookup fails, so drive
			// the fallback health counter here. Otherwise fallback can never activate for a
			// scaler that is unreachable, which is the main case fallback is meant to cover.
			fb := h.fallbackForMetricSpecError(ctx, scaledObject, scalersCache, triggerIndex, triggerName, err, logger)
			switch {
			case fb.fallbackActive:
				isFallbackActive = true
				fallbackMetrics = append(fallbackMetrics, fb.metrics...)
			case fb.placeholderActive:
				// scalingModifiers placeholder metrics are not whole-object fallback: they must
				// reach the formula engine via matchingMetrics so the failed trigger evaluates
				// to nil. HandleScalingModifiers runs with isFallbackActive=false in that case.
				matchingMetrics = append(matchingMetrics, fb.metrics...)
			default:
				// This trigger's failure was not absorbed by fallback or a placeholder (for
				// example a below-threshold failure, or no fallback configured), so it is a
				// genuine unhandled error that must still be reported to the HPA.
				hasUnhandledScalerError = true
			}
			maps.Copy(metricTriggerPairList, fb.triggerPairs)
		}

		if len(metricsArray) == 0 {
			err = fmt.Errorf("no metrics found getting metricsArray array %s", metricsName)
			logger.Error(err, "error metricsArray is empty")
			scalersCache.Recorder.Eventf(scaledObject, nil, corev1.EventTypeWarning, eventreason.KEDAScalerFailed, eventreason.KEDAScalerFailed, "%s", err.Error())
		}
		for _, spec := range metricSpecs {
			// skip cpu/memory resource scaler
			if spec.External == nil {
				continue
			}
			// Filter only the desired metric or if composite scaler is active,
			// metricsArray contains all external metrics
			if modifiers.ArrayContainsElement(spec.External.Metric.Name, metricsArray) {
				// if compositeScaler is used, override with current metric, otherwise do nothing
				metricName := spec.External.Metric.Name
				wg.Add(1)
				go func(results chan metricResult, wg *sync.WaitGroup, metricName string, triggerIndex int, scalerConfig scalersconfig.ScalerConfig, spec v2.MetricSpec) {
					defer wg.Done()
					result := metricResult{
						metricName:   metricName,
						triggerName:  triggerName,
						triggerIndex: triggerIndex,
					}

					// Pair metric values with their trigger names. This is applied only when
					// ScalingModifiers.Formula is defined in SO.
					var pairErr error
					result.metricTriggerPair, pairErr = modifiers.GetPairTriggerAndMetric(scaledObject, metricName, scalerConfig.TriggerName)
					if pairErr != nil {
						logger.Error(pairErr, "error pairing triggers & metrics for compositeScaler")
					}

					// if cache is defined for this scaler/metric, let's try to hit it first
					var cachedRaw *metricscache.MetricsRecord
					if scalerConfig.TriggerUseCachedMetrics {
						if record, found := h.scaledObjectsMetricCache.ReadRecord(scaledObjectIdentifier, metricName); found {
							cachedRaw = &record
						}
					}

					record, err := h.observeMetric(ctx, logger, scaledObject, scalersCache, triggerIndex, triggerName, spec, cachedRaw, RawMetricsHPA)
					if err != nil {
						// scalers cache was replaced mid-read, discard the observation
						results <- result
						return
					}

					result.observed = true
					result.record = record
					results <- result
				}(matchingMetricsChan, &wg, metricName, triggerIndex, scalerConfigs[triggerIndex], spec)
			}
		}
	}

	wg.Wait()
	close(matchingMetricsChan)
	for result := range matchingMetricsChan {
		maps.Copy(metricTriggerPairList, result.metricTriggerPair)

		// The fallback is already handled by processMetricsWithFallback
		if result.record.FallbackActive {
			isFallbackActive = true
			fallbackMetrics = append(fallbackMetrics, result.record.Metric...)
		}

		if result.record.ScalerError != nil {
			isScalerError = true
			// A metric error that reaches here without fallback active for this result was not
			// absorbed, so it is an unhandled error that must be reported to the HPA.
			if !result.record.FallbackActive {
				hasUnhandledScalerError = true
			}
		}

		if storeRecordsForState && result.observed {
			h.scaledObjectsMetricCache.StoreRecord(scaledObjectIdentifier, result.metricName, result.record)
		}

		metricscollector.RecordScalerError(scaledObjectNamespace, scaledObjectName, result.triggerName, result.triggerIndex, result.metricName, true, result.record.ScalerError)
		matchingMetrics = append(matchingMetrics, result.record.Metric...)
	}
	// invalidate the cache for the ScaledObject, if we hit an error in any scaler
	// in this case we try to build all scalers (and resolve all secrets/creds) again in the next call
	if isScalerError {
		err := h.ClearScalersCache(ctx, scaledObject)
		if err != nil {
			logger.Error(err, "error clearing scalers cache")
		}
		logger.V(1).Info("scaler error encountered, clearing scaler cache")
	}

	// This case happens in failed times under failureThreshold. Report error to HPA directly.
	// Only a genuinely unhandled error short-circuits here: a scalingModifiers placeholder is not
	// whole-object fallback (isFallbackActive stays false) but handles its trigger's failure, so
	// it does not count as unhandled. Tracking this per trigger (rather than a single global
	// "placeholder active" flag) ensures a placeholder on one trigger cannot mask a real
	// below-threshold failure on another, which must still reach the HPA.
	if !isFallbackActive && hasUnhandledScalerError {
		return nil, fmt.Errorf("metric:%s encountered error", metricsName)
	}

	// When a metric-spec lookup fails for the only scaler the fallback value lives in
	// fallbackMetrics (non-modifier behavior) rather than matchingMetrics, so recover it before
	// the empty-result check would otherwise short-circuit the fallback response.
	matchingMetrics, err = recoverMatchingMetricsFromFallback(scaledObject, metricsName, matchingMetrics, fallbackMetrics, isFallbackActive)
	if err != nil {
		return nil, err
	}

	// handle scalingModifiers here and simply return the matchingMetrics
	matchingMetrics = modifiers.HandleScalingModifiers(scaledObject, matchingMetrics, metricTriggerPairList, isFallbackActive, fallbackMetrics, scalersCache, logger)

	if len(matchingMetrics) == 0 {
		return nil, fmt.Errorf("no matching metrics found for %s", metricsName)
	}

	return &external_metrics.ExternalMetricValueList{
		Items: matchingMetrics,
	}, nil
}

// recoverMatchingMetricsFromFallback keeps an active fallback from being swallowed by the
// empty-result check. When no live metric was produced but fallback is active, a direct
// (non-modifier) request pulls in the fallback values matching the requested metric name so they
// reach the response; a modifier request leaves matchingMetrics empty so HandleScalingModifiers
// can build the composite response from fallbackMetrics. When fallback is not active an empty
// result is a genuine error.
func recoverMatchingMetricsFromFallback(scaledObject *kedav1alpha1.ScaledObject, metricsName string, matchingMetrics, fallbackMetrics []external_metrics.ExternalMetricValue, isFallbackActive bool) ([]external_metrics.ExternalMetricValue, error) {
	if len(matchingMetrics) > 0 {
		return matchingMetrics, nil
	}
	if !isFallbackActive {
		return nil, fmt.Errorf("no matching metrics found for %s", metricsName)
	}
	if scaledObject.IsUsingModifiers() {
		return matchingMetrics, nil
	}
	for _, fallbackMetric := range fallbackMetrics {
		if fallbackMetric.MetricName == metricsName {
			matchingMetrics = append(matchingMetrics, fallbackMetric)
		}
	}
	return matchingMetrics, nil
}

// scalerState is used as return
// for the function getScalerState. It contains
// the state of the scaler and all the required
// info for calculating the ScaledObjectState
type scalerState struct {
	// IsActive will be overridden by formula calculation
	IsActive        bool
	TriggerName     string
	Metrics         []external_metrics.ExternalMetricValue
	Pairs           map[string]string
	Records         map[string]metricscache.MetricsRecord
	Err             error
	FallbackActive  bool
	FallbackMetrics []external_metrics.ExternalMetricValue
}

// getScaledObjectState returns whether the input ScaledObject:
// is active as the first return value,
// the second return value indicates whether there was any error during querying scalers,
// the third return value is a map of metrics record - a metric value for each scaler and its metric
// the fourth return indicates whether fallback is active
// the fifth value contains error if is not able to access scalers cache
func (h *scaleHandler) getScaledObjectState(ctx context.Context, scaledObject *kedav1alpha1.ScaledObject) (bool, bool, map[string]metricscache.MetricsRecord, []string, bool, error) {
	logger := log.WithValues("scaledObject.Namespace", scaledObject.Namespace, "scaledObject.Name", scaledObject.Name)

	isScaledObjectActive := false
	isScaledObjectError := false
	metricsRecord := map[string]metricscache.MetricsRecord{}
	metricTriggerPairList := make(map[string]string)
	var matchingMetrics []external_metrics.ExternalMetricValue
	var fallbackMetrics []external_metrics.ExternalMetricValue
	var activeTriggers []string
	isFallbackActive := false

	scalersCache, err := h.GetScalersCache(ctx, scaledObject)
	metricscollector.RecordScaledObjectError(scaledObject.Namespace, scaledObject.Name, err)
	if err != nil {
		return false, true, map[string]metricscache.MetricsRecord{}, []string{}, false, fmt.Errorf("error getting scalers cache %w", err)
	}

	// count the number of non-external triggers (cpu/mem) in order to check for
	// scale to zero requirements if atleast one cpu/mem trigger is given.
	// This is calculated here because of algorithm complexity but
	// evaluated in the loop below.
	cpuMemCount := 0
	for _, trigger := range scaledObject.Spec.Triggers {
		if trigger.Type == "cpu" || trigger.Type == "memory" {
			cpuMemCount++
		}
	}

	// Evaluated once per tick so every scaler in this tick sources its state consistently,
	// either all from the HPA observations or all from querying the trigger sources.
	hpaObservationsUsable := scaledObject.UsesHPAObservations() && h.hpaActivelyQuerying(ctx, scaledObject)

	// Let's collect status of all allScalers in parallel,
	// no matter if any scaler raises error or is active
	allScalers, scalerConfigs := scalersCache.GetScalers()
	if len(allScalers) == 0 {
		return false, true, map[string]metricscache.MetricsRecord{}, []string{}, false, fmt.Errorf("no scalers found in scalers cache for ScaledObject %s/%s: %w", scaledObject.Namespace, scaledObject.Name, cache.ErrCacheClosed)
	}
	results := make(chan scalerState, len(allScalers))
	wg := sync.WaitGroup{}
	for scalerIndex := range allScalers {
		wg.Add(1)
		go func(scaler scalers.Scaler, index int, scalerConfig scalersconfig.ScalerConfig, results chan scalerState, wg *sync.WaitGroup) {
			results <- h.getScalerState(ctx, scaler, index, scalerConfig, scalersCache, logger, scaledObject, hpaObservationsUsable)
			wg.Done()
		}(allScalers[scalerIndex], scalerIndex, scalerConfigs[scalerIndex], results, &wg)
	}
	wg.Wait()
	close(results)
	cacheClosed := false
	for result := range results {
		if errors.Is(result.Err, cache.ErrCacheClosed) {
			cacheClosed = true
		}
		if result.IsActive {
			isScaledObjectActive = true
			// Collect external metric names for active triggers
			for _, metric := range result.Metrics {
				activeTriggers = append(activeTriggers, metric.MetricName)
			}
		}
		if result.Err != nil {
			isScaledObjectError = true
		}

		// Handle fallback
		if result.FallbackActive {
			isFallbackActive = true
			fallbackMetrics = append(fallbackMetrics, result.FallbackMetrics...)
		}

		matchingMetrics = append(matchingMetrics, result.Metrics...)
		maps.Copy(metricTriggerPairList, result.Pairs)
		maps.Copy(metricsRecord, result.Records)

		// A closed cache is not a scaler error: the ScaledObject is going
		// away, so don't count it towards scaled_object_errors.
		if !errors.Is(result.Err, cache.ErrCacheClosed) {
			metricscollector.RecordScaledObjectError(scaledObject.Namespace, scaledObject.Name, result.Err)
		}
	}

	if cacheClosed {
		return false, true, map[string]metricscache.MetricsRecord{}, []string{}, false, fmt.Errorf("discarding scale decision: %w", cache.ErrCacheClosed)
	}

	// invalidate the cache for the ScaledObject, if we hit an error in any scaler
	// in this case we try to build all scalers (and resolve all secrets/creds) again in the next call
	if isScaledObjectError {
		err := h.ClearScalersCache(ctx, scaledObject)
		if err != nil {
			logger.Error(err, "error clearing scalers cache")
		}
		logger.V(1).Info("scaler error encountered, clearing scaler cache")
	}

	// apply scaling modifiers
	matchingMetrics = modifiers.HandleScalingModifiers(scaledObject, matchingMetrics, metricTriggerPairList, isFallbackActive, fallbackMetrics, scalersCache, logger)

	// when we are using formula, we need to reevaluate if it's active here
	if scaledObject.IsUsingModifiers() {
		// we need to reset the activity even if there is an error
		isScaledObjectActive = false
		activeTriggers = []string{}
		if !isScaledObjectError {
			activationValue := float64(0)
			if scaledObject.Spec.Advanced.ScalingModifiers.ActivationTarget != "" {
				targetValue, err := strconv.ParseFloat(scaledObject.Spec.Advanced.ScalingModifiers.ActivationTarget, 64)
				if err != nil {
					return false, true, metricsRecord, []string{}, false, fmt.Errorf("scalingModifiers.ActivationTarget parsing error %w", err)
				}
				activationValue = targetValue
			}

			for _, metric := range matchingMetrics {
				value := metric.Value.AsApproximateFloat64()
				metricscollector.RecordScalerMetric(scaledObject.Namespace, scaledObject.Name, kedav1alpha1.CompositeMetricName, 0, metric.MetricName, true, value)
				metricscollector.RecordScalerActive(scaledObject.Namespace, scaledObject.Name, kedav1alpha1.CompositeMetricName, 0, metric.MetricName, true, value > activationValue)
				if !isScaledObjectActive {
					isScaledObjectActive = value > activationValue

					if isScaledObjectActive {
						activeTriggers = append(activeTriggers, metric.MetricName)
					}
				}
			}
		}
	}

	// cpu/memory scaler only can scale to zero if there is any other external metric because otherwise
	// it'll never scale from 0. If all the triggers are only cpu/memory, we enforce the IsActive
	if len(scaledObject.Spec.Triggers) <= cpuMemCount && !isScaledObjectError {
		isScaledObjectActive = true
	}
	return isScaledObjectActive, isScaledObjectError, metricsRecord, activeTriggers, isFallbackActive, err
}

// hpaObservedRecord returns the observation the HPA-driven metrics path stored for the given
// metric, if the scale loop may use it instead of querying the trigger source.
// hpaObservationsUsable is evaluated once per scale loop tick (see getScaledObjectState) and
// combines ScaledObject.UsesHPAObservations with hpaActivelyQuerying. Push scalers are not
// excluded: their activations are handled immediately by startPushScalers, outside the scale
// loop. The second return value reports whether a usable observation exists; if false
// the caller must query the trigger source itself. That happens whenever the HPA is not actively
// querying or the record is missing, e.g. before the HPA's first query or after the records were
// dropped, so the scale loop transparently falls back to authoritative polling in every abnormal
// situation.
func (h *scaleHandler) hpaObservedRecord(scaledObject *kedav1alpha1.ScaledObject, metricName string, hpaObservationsUsable bool) (metricscache.MetricsRecord, bool) {
	if !hpaObservationsUsable {
		return metricscache.MetricsRecord{}, false
	}
	return h.scaledObjectsMetricCache.ReadRecord(scaledObject.GenerateIdentifier(), metricName)
}

// hpaActivelyQuerying reports whether the ScaledObject's HPA is currently querying the external
// metrics, and therefore whether the stored observations are being refreshed. It reads the HPA's
// own ScalingActive condition, the same source the executor's checkHPAHealth mirrors. Only an
// explicit True counts: a False condition (implicit maintenance mode after the workload was
// manually scaled to zero, or failing metric queries), a missing condition, a missing HPA or a
// read error all mean the observations can no longer be trusted to be current.
// This is deliberately stricter than checkHPAHealth, which reads the same condition but answers
// a different question: it reports a ScalingDisabled HPA as healthy, since KEDA scaling the
// target to zero is expected. A disabled HPA does not compute metrics though, so it refreshes
// no observations, which is exactly what this function must not report as usable.
func (h *scaleHandler) hpaActivelyQuerying(ctx context.Context, scaledObject *kedav1alpha1.ScaledObject) bool {
	if scaledObject.Status.HpaName == "" {
		return false
	}
	hpa := &v2.HorizontalPodAutoscaler{}
	if err := h.client.Get(ctx, types.NamespacedName{Name: scaledObject.Status.HpaName, Namespace: scaledObject.Namespace}, hpa); err != nil {
		return false
	}
	for _, cond := range hpa.Status.Conditions {
		if cond.Type == v2.ScalingActive {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// getScalerState returns getStateScalerResult with the state
// for a specific scaler. The state contains if it's active or
// with errors, but also the records for the cache and the metrics
// for the custom formulas
func (h *scaleHandler) getScalerState(ctx context.Context, scaler scalers.Scaler, triggerIndex int, scalerConfig scalersconfig.ScalerConfig,
	scalersCache *cache.ScalersCache, logger logr.Logger, scaledObject *kedav1alpha1.ScaledObject, hpaObservationsUsable bool) scalerState {
	result := scalerState{
		IsActive:        false,
		Err:             nil,
		TriggerName:     "",
		Metrics:         []external_metrics.ExternalMetricValue{},
		Pairs:           map[string]string{},
		Records:         map[string]metricscache.MetricsRecord{},
		FallbackActive:  false,
		FallbackMetrics: []external_metrics.ExternalMetricValue{},
	}

	result.TriggerName = triggerNameForScaler(scaler, scalerConfig)

	metricSpecs, err := scalersCache.GetMetricSpecForScalingForScaler(ctx, triggerIndex)
	if err != nil {
		if errors.Is(err, cache.ErrCacheClosed) {
			result.Err = err
			return result
		}
		result.Err = err
		logger.Error(err, "error getting metric spec for the scaler", "scaler", result.TriggerName)
		scalersCache.Recorder.Eventf(scaledObject, nil, corev1.EventTypeWarning, eventreason.KEDAScalerFailed, eventreason.KEDAScalerFailed, "%s", err.Error())

		// The per-trigger metric loop below never runs when the spec lookup fails, so drive the
		// fallback health counter here so fallback can still activate for an unreachable scaler.
		fb := h.fallbackForMetricSpecError(ctx, scaledObject, scalersCache, triggerIndex, result.TriggerName, err, logger)
		if fb.fallbackActive {
			result.FallbackActive = true
			result.FallbackMetrics = append(result.FallbackMetrics, fb.metrics...)
			result.Metrics = append(result.Metrics, fb.metrics...)
			result.IsActive = true
		} else if fb.placeholderActive {
			// scalingModifiers placeholder metrics must reach the formula engine via the regular
			// metric list so the failed trigger evaluates to nil, without flipping FallbackActive.
			result.Metrics = append(result.Metrics, fb.metrics...)
		}
		if result.Pairs == nil {
			result.Pairs = map[string]string{}
		}
		maps.Copy(result.Pairs, fb.triggerPairs)
	}

	for _, spec := range metricSpecs {
		if spec.External == nil {
			if !scaledObject.IsUsingModifiers() {
				if spec.Resource != nil {
					metricscollector.RecordScalerActive(scaledObject.Namespace, scaledObject.Name, result.TriggerName, triggerIndex, string(spec.Resource.Name), true, true)
				}
				if spec.ContainerResource != nil {
					metricscollector.RecordScalerActive(scaledObject.Namespace, scaledObject.Name, result.TriggerName, triggerIndex, string(spec.ContainerResource.Name), true, true)
				}
			}
			continue
		}

		metricName := spec.External.Metric.Name

		// if the HPA-driven metrics path recently observed this metric, reuse its observation
		// instead of querying the trigger source a second time (the mirror image of the
		// useCachedMetrics read in GetScaledObjectMetrics, fallback is already applied)
		var record metricscache.MetricsRecord
		if observed, ok := h.hpaObservedRecord(scaledObject, metricName, hpaObservationsUsable); ok {
			record = observed

			logger.V(1).Info("Using metrics observed by the HPA", "scaler", result.TriggerName, "metricName", metricName, "metrics", record.Metric, "activity", record.IsMetricActive, "scalerError", record.ScalerError)

			if record.ScalerError == nil && shouldSendRawMetrics(RawMetricsPollingInterval) {
				// send the raw metric to all subscribed clients in a non-blocking fashion
				go h.sendWhenSubscribed(scaledObject.Name, scaledObject.Namespace, result.TriggerName, record.IsMetricActive, record.Metric)
			}
		} else {
			var errCacheClosed error
			record, errCacheClosed = h.observeMetric(ctx, logger, scaledObject, scalersCache, triggerIndex, result.TriggerName, spec, nil, RawMetricsPollingInterval)
			if errCacheClosed != nil {
				// Return immediately: a later spec's ScalerError would
				// overwrite result.Err below and hide the closed-cache
				// signal from getScaledObjectState.
				result.Err = errCacheClosed
				return result
			}
		}
		metrics, isMetricActive, fallbackActive, err := record.Metric, record.IsMetricActive, record.FallbackActive, record.ScalerError

		// Store fallback information
		if fallbackActive {
			result.FallbackActive = true
			result.FallbackMetrics = append(result.FallbackMetrics, metrics...)
		}

		result.Metrics = append(result.Metrics, metrics...)

		// When fallback is active, the scaler should be considered active
		isActiveOrFallback := fallbackActive || isMetricActive

		if scalerConfig.TriggerUseCachedMetrics {
			result.Records[metricName] = record
		}

		if err != nil {
			result.Err = err
			if scaledObject.IsUsingModifiers() {
				logger.Error(err, "error getting metric source", "source", result.TriggerName)
				scalersCache.Recorder.Eventf(scaledObject, nil, corev1.EventTypeWarning, eventreason.KEDAMetricSourceFailed, eventreason.KEDAMetricSourceFailed, "%s", err.Error())
			} else {
				logger.Error(err, "error getting scale decision", "scaler", result.TriggerName)
				scalersCache.Recorder.Eventf(scaledObject, nil, corev1.EventTypeWarning, eventreason.KEDAScalerFailed, eventreason.KEDAScalerFailed, "%s", err.Error())
			}
		} else {
			result.IsActive = isActiveOrFallback
			if !scaledObject.IsUsingModifiers() {
				if result.IsActive {
					if spec.External != nil {
						logger.V(1).Info("Scaler for scaledObject is active", "scaler", result.TriggerName, "metricName", metricName)
					}
					if spec.Resource != nil {
						logger.V(1).Info("Scaler for scaledObject is active", "scaler", result.TriggerName, "metricName", spec.Resource.Name)
					}
				}
				metricscollector.RecordScalerActive(scaledObject.Namespace, scaledObject.Name, result.TriggerName, triggerIndex, metricName, true, result.IsActive)
			}
		}

		result.Pairs, err = modifiers.GetPairTriggerAndMetric(scaledObject, metricName, scalerConfig.TriggerName)
		if err != nil {
			logger.Error(err, "error pairing triggers & metrics for compositeScaler")
		}

		metricscollector.RecordScalerError(scaledObject.Namespace, scaledObject.Name, result.TriggerName, triggerIndex, metricName, true, err)
	}
	return result
}

/// --------------------------------------------------------------------------- ///
/// ----------             ScaledJob related methods               --------- ///
/// --------------------------------------------------------------------------- ///

// getScaledJobMetrics returns metrics for specified metric name for a ScaledJob identified by its name and namespace.
// It could either query the metric value directly from the scaler or from a cache, that's being stored for the scaler.
func (h *scaleHandler) getScaledJobMetrics(ctx context.Context, scaledJob *kedav1alpha1.ScaledJob) ([]scaledjob.ScalerMetrics, bool, []string) {
	logger := log.WithValues("scaledJob.Namespace", scaledJob.Namespace, "scaledJob.Name", scaledJob.Name)

	scalersCache, err := h.GetScalersCache(ctx, scaledJob)
	metricscollector.RecordScaledJobError(scaledJob.Namespace, scaledJob.Name, err)
	if err != nil {
		log.Error(err, "error getting scalers cache", "scaledJob.Namespace", scaledJob.Namespace, "scaledJob.Name", scaledJob.Name)
		return nil, true, []string{}
	}
	var isError bool
	var scalersMetrics []scaledjob.ScalerMetrics
	var activeTriggers []string
	var allTriggerNames []string
	scalers, scalerConfigs := scalersCache.GetScalers()
	for scalerIndex, scaler := range scalers {
		scalerName := triggerNameForScaler(scalers[scalerIndex], scalerConfigs[scalerIndex])
		isActive := false
		scalerType := fmt.Sprintf("%T:", scaler)

		scalerLogger := log.WithValues("scaledJob.Name", scaledJob.Name, "Scaler", scalerType)

		metricSpecs := scaler.GetMetricSpecForScaling(ctx)

		for _, spec := range metricSpecs {
			// skip scaler that doesn't return any metric specs (usually External scaler with incorrect metadata)
			// or skip cpu/memory resource scaler
			if len(metricSpecs) < 1 || spec.External == nil {
				continue
			}
			metricName := spec.External.Metric.Name
			allTriggerNames = append(allTriggerNames, metricName)
			metrics, isTriggerActive, latency, err := scalersCache.GetMetricsAndActivityForScaler(ctx, scalerIndex, metricName)
			// Cache was replaced mid-read; the next poll uses the fresh cache.
			if errors.Is(err, cache.ErrCacheClosed) {
				continue
			}
			metricscollector.RecordScaledJobError(scaledJob.Namespace, scaledJob.Name, err)
			if latency != -1 {
				metricscollector.RecordScalerLatency(scaledJob.Namespace, scaledJob.Name, scalerName, scalerIndex, metricName, false, latency)
			}
			if err != nil {
				scalerLogger.Error(err, "Error getting scaler metrics and activity, but continue")
				scalersCache.Recorder.Eventf(scaledJob, nil, corev1.EventTypeWarning, eventreason.KEDAScalerFailed, eventreason.KEDAScalerFailed, "%s", err.Error())
				isError = true
				continue
			}
			if shouldSendRawMetrics(RawMetricsPollingInterval) {
				// send the raw metric to all subscribed clients in a non-blocking fashion
				go h.sendWhenSubscribed(scaledJob.Name, scaledJob.Namespace, scalerName, isTriggerActive, metrics)
			}
			if isTriggerActive {
				isActive = true
				activeTriggers = append(activeTriggers, metricName)
			}
			queueLength, maxValue, targetAverageValue := scaledjob.CalculateQueueLengthAndMaxValue(metrics, metricSpecs, scaledJob.MaxReplicaCount())

			scalerLogger.V(1).Info("Scaler Metric value", "isTriggerActive", isTriggerActive, metricSpecs[0].External.Metric.Name, queueLength, "targetAverageValue", targetAverageValue)

			scalersMetrics = append(scalersMetrics, scaledjob.ScalerMetrics{
				QueueLength: queueLength,
				MaxValue:    maxValue,
				IsActive:    isActive,
			})
			for _, metric := range metrics {
				metricValue := metric.Value.AsApproximateFloat64()
				metricscollector.RecordScalerMetric(scaledJob.Namespace, scaledJob.Name, scalerName, scalerIndex, metric.MetricName, false, metricValue)
			}

			if isTriggerActive {
				if spec.External != nil {
					logger.V(1).Info("Scaler for scaledJob is active", "scaler", scalerName, "metricName", metricName)
				}
				if spec.Resource != nil {
					logger.V(1).Info("Scaler for scaledJob is active", "scaler", scalerName, "metricName", spec.Resource.Name)
				}
			}

			metricscollector.RecordScalerError(scaledJob.Namespace, scaledJob.Name, scalerName, scalerIndex, metricName, false, err)
			metricscollector.RecordScalerActive(scaledJob.Namespace, scaledJob.Name, scalerName, scalerIndex, metricName, false, isTriggerActive)
		}
	}

	// Update ExternalMetricNames in ScaledJob status
	if !slices.Equal(scaledJob.Status.ExternalMetricNames, allTriggerNames) {
		scaledJob.Status.ExternalMetricNames = allTriggerNames
	}

	return scalersMetrics, isError, activeTriggers
}

// getScaledJobState returns the state of a ScaledJob including active status, errors, and active triggers
func (h *scaleHandler) getScaledJobState(ctx context.Context, scaledJob *kedav1alpha1.ScaledJob) (bool, bool, int64, int64, []string) {
	logger := logf.Log.WithName("scalemetrics")

	scalersMetrics, isError, activeTriggers := h.getScaledJobMetrics(ctx, scaledJob)
	isActive, queueLength, maxValue, maxFloatValue :=
		scaledjob.IsScaledJobActive(scalersMetrics, scaledJob.Spec.ScalingStrategy.MultipleScalersCalculation, scaledJob.MinReplicaCount(), scaledJob.MaxReplicaCount())

	logger.V(1).WithValues("scaledJob.Name", scaledJob.Name).Info("Checking if ScaleJob Scalers are active", "isActive", isActive, "maxValue", maxFloatValue, "MultipleScalersCalculation", scaledJob.Spec.ScalingStrategy.MultipleScalersCalculation, "activeTriggers", activeTriggers)
	return isActive, isError, queueLength, maxValue, activeTriggers
}

// getTrueMetricArray is a help function made for composite scaler to determine
// what metrics should be used. In case of composite scaler (ScalingModifiers struct),
// all external metrics will be used. Returns all external metrics otherwise it
// returns the same metric given.
// TODO: if the bug (mentioned in function below) is fixed this can be moved to
// 'modifiers/' directory with the rest of the functions
func (h *scaleHandler) getTrueMetricArray(ctx context.Context, metricName string, so *kedav1alpha1.ScaledObject) ([]string, error) {
	// if composite scaler is given return all external metrics

	// bug fix for the invalid cache (not loaded properly) and needs to be fetched again
	// Tracking issue: https://github.com/kedacore/keda/issues/4955
	if so != nil && so.Spec.Advanced != nil && so.Spec.Advanced.ScalingModifiers.Target != "" {
		if len(so.Status.ExternalMetricNames) == 0 {
			scaledObject := &kedav1alpha1.ScaledObject{}
			err := h.client.Get(ctx, types.NamespacedName{Name: so.Name, Namespace: so.Namespace}, scaledObject)
			if err != nil {
				log.Error(err, "failed to get ScaledObject", "name", so.Name, "namespace", so.Namespace)
				return nil, err
			}
			if len(scaledObject.Status.ExternalMetricNames) == 0 {
				err := fmt.Errorf("failed to get ScaledObject.Status.ExternalMetricNames, probably invalid ScaledObject cache")
				log.Error(err, "failed to get ScaledObject.Status.ExternalMetricNames, probably invalid ScaledObject cache", "scaledObject.Name", scaledObject.Name, "scaledObject.Namespace", scaledObject.Namespace)
				return nil, err
			}

			so = scaledObject
		}
		return so.Status.ExternalMetricNames, nil
	}
	return []string{metricName}, nil
}
