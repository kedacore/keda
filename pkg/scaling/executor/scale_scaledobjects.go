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

package executor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/eventreason"
	"github.com/kedacore/keda/v2/pkg/scaling/resolver"
)

func (e *scaleExecutor) RequestScale(ctx context.Context, scaledObject *kedav1alpha1.ScaledObject, isActive bool, isError bool, options ScaleExecutorOptions) ScaleResult {
	logger := e.logger.WithValues("scaledobject.Name", scaledObject.Name, "scaledObject.Namespace", scaledObject.Namespace, "scaleTarget.Name", scaledObject.Spec.ScaleTargetRef.Name)
	var currentReplicas int32
	result := ScaleResult{Conditions: kedav1alpha1.Conditions{}}
	result.Conditions.SetReadyCondition(metav1.ConditionTrue, kedav1alpha1.ScaledObjectConditionReadySuccessReason, kedav1alpha1.ScaledObjectConditionReadySuccessMessage)
	result.TriggersActivity = getTriggersActivity(scaledObject, options)

	// get the current replica count
	pollingInterval, err := getPollingInterval(scaledObject)
	if err != nil {
		result.Error = err
		return result
	}
	operationCtx, cancel := context.WithTimeout(ctx, pollingInterval+e.kubernetesAPITimeout)
	currentReplicas, err = resolver.GetCurrentReplicas(operationCtx, e.client, e.scaleClient, scaledObject)
	cancel()
	if err != nil {
		logger.Error(err, "Error getting current replicas count for ScaleTarget")
		result.Conditions.SetReadyCondition(metav1.ConditionFalse, "ErrorGettingCurrentReplicas", fmt.Sprintf("Error getting current replicas count for ScaleTarget: %v", err))
		result.Error = fmt.Errorf("error getting current replicas count for ScaleTarget: %w", err)
		return result
	}

	// Return early if paused to skip normal scaling logic
	if e.handlePaused(scaledObject, &result) {
		return result
	}
	// if scaledObject.Spec.MinReplicaCount is not set, then set the default value (0)
	minReplicas := int32(0)
	if scaledObject.Spec.MinReplicaCount != nil {
		minReplicas = *scaledObject.Spec.MinReplicaCount
	}

	if isActive || scaledObject.NeedToForceActivation() {
		if scaledObject.NeedToForceActivation() {
			result.Conditions.SetActiveCondition(metav1.ConditionTrue, "ScalerActive", "Scaling is performed because activation is being forced by annotation")
		} else {
			result.Conditions.SetActiveCondition(metav1.ConditionTrue, "ScalerActive", "Scaling is performed because triggers are active")
		}
		// a scale target is active if triggers are active or if activation is being forced via annotation
		switch {
		case scaledObject.Spec.IdleReplicaCount != nil && currentReplicas < minReplicas, currentReplicas == 0:
			// triggers are active, Idle Replicas mode is enabled AND replica count is less than minimum replica count => scale the ScaleTarget up
			e.scaleFromZeroOrIdle(ctx, logger, scaledObject, options.ActiveTriggers, &result)
		case isError:
			// some triggers are active, but some responded with error
			result.Conditions.SetReadyCondition(metav1.ConditionUnknown, "PartialTriggerError", "Some triggers defined in ScaledObject are not working correctly")
			logger.V(1).Info("Some triggers defined in ScaledObject are not working correctly")
		default:
			// triggers are active, but we didn't need to scale (replica count > 0)
			// Throttling preserves cooldown because the first inactive evaluation records a fresh timestamp.
			cooldownPeriod := getCooldownPeriod(scaledObject)
			if scaledObject.IsCooldownPeriodRelevant() && cooldownPeriod > 0 &&
				(scaledObject.Status.LastActiveTime == nil || time.Since(scaledObject.Status.LastActiveTime.Time) >= cooldownPeriod/2) {
				result.LastActiveTime = &metav1.Time{Time: time.Now()}
			}
		}
	} else {
		// isActive == false
		// Unknown with recorded activity conservatively starts a full cooldown. Without a
		// recorded timestamp, initialCooldownPeriod still applies from creation.
		activeCondition := scaledObject.Status.Conditions.GetActiveCondition()
		if activeCondition.IsTrue() || (activeCondition.IsUnknown() && scaledObject.Status.LastActiveTime != nil) {
			result.LastActiveTime = &metav1.Time{Time: time.Now()}
		}
		result.Conditions.SetActiveCondition(metav1.ConditionFalse, "ScalerNotActive", "Scaling is not performed because triggers are not active")
		switch {
		case isError && scaledObject.Spec.Fallback != nil && scaledObject.Spec.Fallback.Replicas != 0:
			// We need to have this switch case even if just for logging.
			// Otherwise, if we have `minReplicas=zero`, we will fall into the third case expression,
			// which will scale the target to 0. Scaling the target to 0 means the HPA will not scale it to fallback.replicas
			// after fallback.failureThreshold has passed because of what's described here:
			// https://kubernetes.io/docs/tasks/run-application/horizontal-pod-autoscale/#implicit-maintenance-mode-deactivation
			logger.V(1).Info("ScaleTarget will fallback to Fallback.Replicas after Fallback.FailureThreshold")
		case isError && scaledObject.Spec.Fallback == nil:
			// there are no active triggers, but a scaler responded with an error AND there is not a fallback replicas count defined
			msg := "Triggers defined in ScaledObject are not working correctly"
			result.Conditions.SetReadyCondition(metav1.ConditionFalse, "TriggerError", msg)
			logger.V(1).Info(msg)
		case scaledObject.Spec.IdleReplicaCount != nil && currentReplicas > *scaledObject.Spec.IdleReplicaCount, currentReplicas > 0 && minReplicas == 0:
			// there are no active triggers, Idle Replicas mode is enabled AND current replicas count is greater than Idle Replicas count
			// Try to scale the deployment down, HPA will handle other scale in operations
			e.scaleToZeroOrIdle(ctx, logger, scaledObject, &result)
		case scaledObject.Spec.IdleReplicaCount == nil && currentReplicas < minReplicas:
			// there are no active triggers AND ScaleTarget replicas count is less than minimum replica count specified in ScaledObject AND Idle Replicas mode is disabled
			// ScaleTarget replicas count to correct value
			_, err := e.updateScaleOnScaleTarget(ctx, scaledObject, *scaledObject.Spec.MinReplicaCount)
			if err == nil {
				msg := "Successfully set ScaleTarget replicas count to ScaledObject minReplicaCount"
				logger.Info(msg, "Original Replicas Count", currentReplicas, "New Replicas Count", *scaledObject.Spec.MinReplicaCount)
			} else {
				result.Error = fmt.Errorf("error setting ScaleTarget replicas count to ScaledObject minReplicaCount: %w", err)
				result.Conditions.SetReadyCondition(metav1.ConditionFalse, "ErrorScalingTarget", result.Error.Error())
			}
		default:
			// there are no active triggers AND nothing needs to be done (eg. deployment is scaled down)
			logger.V(1).Info("ScaleTarget no change")
		}
	}
	e.checkHPAHealth(ctx, logger, scaledObject, &result)

	return result
}

// checkHPAHealth checks the HPA's health and sets the ScaledObject-only HPAActive condition
// accordingly. It mirrors the HPA's own ScalingActive condition and does not read or mutate the
// Ready condition: Ready reflects ScaledObject-level validity only, while HPAActive reflects the
// HPA's operational health.
//
// If the HPA cannot currently be observed (no HPA yet, a transient read error, or the HPA hasn't
// reported a ScalingActive condition yet), HPAActive is left completely untouched so the last
// genuinely observed state persists until the HPA can be read again.
func (e *scaleExecutor) checkHPAHealth(ctx context.Context, logger logr.Logger, scaledObject *kedav1alpha1.ScaledObject, result *ScaleResult) {
	status, reason, message := e.getHPAHealth(ctx, logger, scaledObject)
	if status == "" {
		return
	}
	result.Conditions.SetHPAActiveCondition(status, reason, message)
}

// getHPAHealth inspects the HPA's ScalingActive condition to determine HPA health. It returns a
// tri-state result:
//   - metav1.ConditionTrue: the HPA is healthy - either actively scaling (reason
//     ScaledObjectConditionHPAActiveReason) or intentionally idle because KEDA has scaled the
//     target to zero (reason ScaledObjectConditionHPAScalingDisabledReason).
//   - metav1.ConditionFalse: the HPA is unhealthy. The HPA's own cond.Reason is passed through as-is
//     so downstream tooling can filter on the specific reason (e.g. FailedGetExternalMetric);
//     ScaledObjectConditionHPAMetricsUnavailableReason is used as a fallback only when the HPA
//     reports an empty reason.
//   - "" (empty status): the HPA could not be observed on this reconcile (no HPA yet, a transient
//     read error, or the HPA hasn't reported a ScalingActive condition yet). This is distinct from
//     "healthy" - callers must not treat it as such.
func (e *scaleExecutor) getHPAHealth(ctx context.Context, logger logr.Logger, scaledObject *kedav1alpha1.ScaledObject) (status metav1.ConditionStatus, reason string, message string) {
	hpaName := scaledObject.Status.HpaName
	if hpaName == "" {
		logger.V(1).Info("HPA name not found in ScaledObject status, skipping health check")
		return "", "", ""
	}

	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	err := e.client.Get(ctx, types.NamespacedName{Name: hpaName, Namespace: scaledObject.Namespace}, hpa)
	if err != nil {
		logger.Error(err, "Could not read HPA status, skipping health check")
		return "", "", ""
	}

	// Check HPA's ScalingActive condition
	for _, cond := range hpa.Status.Conditions {
		if cond.Type != autoscalingv2.ScalingActive {
			continue
		}
		switch {
		case cond.Status == corev1.ConditionTrue:
			return metav1.ConditionTrue, kedav1alpha1.ScaledObjectConditionHPAActiveReason, "HPA is actively scaling"
		case cond.Reason == "ScalingDisabled":
			// KEDA manages scale-to-zero; HPA disables itself at 0 replicas.
			return metav1.ConditionTrue, kedav1alpha1.ScaledObjectConditionHPAScalingDisabledReason, cond.Message
		default:
			hpaReason := cond.Reason
			if hpaReason == "" {
				hpaReason = kedav1alpha1.ScaledObjectConditionHPAMetricsUnavailableReason
			}
			msg := fmt.Sprintf("HPA is not actively scaling: %s", cond.Message)
			return metav1.ConditionFalse, hpaReason, msg
		}
	}

	logger.V(1).Info("HPA has not yet reported a ScalingActive condition, skipping health check")
	return "", "", ""
}

// A ScaleTarget is scaled down after cooldownPeriod from its last activity, or after initialCooldownPeriod
// from ScaledObject creation when LastActiveTime is nil.
func (e *scaleExecutor) scaleToZeroOrIdle(ctx context.Context, logger logr.Logger, scaledObject *kedav1alpha1.ScaledObject, result *ScaleResult) {
	if scaledObject.NeedToPauseScaleIn() {
		// The Pause Scale Down annotation is set so we should not scale down this target
		logger.Info("Pause Scale Down annotation set on ScaledObject, no scaling down on inactive trigger")
		return
	}

	var initialCooldownPeriod time.Duration

	if scaledObject.Spec.InitialCooldownPeriod != nil {
		initialCooldownPeriod = time.Second * time.Duration(*scaledObject.Spec.InitialCooldownPeriod)
	} else {
		initialCooldownPeriod = time.Second * time.Duration(defaultInitialCooldownPeriod)
	}

	cooldownPeriod := getCooldownPeriod(scaledObject)

	lastActiveTime := scaledObject.Status.LastActiveTime
	if result.LastActiveTime != nil {
		lastActiveTime = result.LastActiveTime
	}

	// When LastActiveTime is nil, initialCooldownPeriod is measured from ScaledObject creation.
	if (lastActiveTime == nil && scaledObject.CreationTimestamp.Add(initialCooldownPeriod).Before(time.Now())) || (lastActiveTime != nil &&
		lastActiveTime.Add(cooldownPeriod).Before(time.Now())) {
		// or last time a trigger was active was > cooldown period, so scale in.
		idleValue, scaleToReplicas := getIdleOrMinimumReplicaCount(scaledObject)

		currentReplicas, err := e.updateScaleOnScaleTarget(ctx, scaledObject, scaleToReplicas)
		if err == nil {
			msg := "Successfully set ScaleTarget replicas count to ScaledObject"
			if idleValue {
				msg += " idleReplicaCount"
			} else {
				msg += " minReplicaCount"
			}
			logger.Info(msg, "Original Replicas Count", currentReplicas, "New Replicas Count", scaleToReplicas)

			e.recorder.Eventf(scaledObject, nil, corev1.EventTypeNormal, eventreason.KEDAScaleTargetDeactivated, eventreason.KEDAScaleTargetDeactivated,
				"Deactivated %s %s/%s from %d to %d", scaledObject.Status.ScaleTargetKind, scaledObject.Namespace, scaledObject.Spec.ScaleTargetRef.Name, currentReplicas, scaleToReplicas)
			result.Conditions.SetActiveCondition(metav1.ConditionFalse, "ScalerNotActive", "Scaling is not performed because triggers are not active")
		} else {
			result.Error = fmt.Errorf("error deactivating ScaleTarget: %w", err)
			result.Conditions.SetReadyCondition(metav1.ConditionFalse, "ErrorScalingTarget", result.Error.Error())
			e.recorder.Eventf(scaledObject, nil, corev1.EventTypeWarning, eventreason.KEDAScaleTargetDeactivationFailed, eventreason.KEDAScaleTargetDeactivationFailed,
				"Failed to deactivate %s %s/%s from %d to %d: %v", scaledObject.Status.ScaleTargetKind, scaledObject.Namespace, scaledObject.Spec.ScaleTargetRef.Name, currentReplicas, scaleToReplicas, err)
		}
	} else {
		logger.V(1).Info("ScaleTarget cooling down", "LastActiveTime", lastActiveTime, "CoolDownPeriod", cooldownPeriod)
		result.Conditions.SetActiveCondition(metav1.ConditionFalse, "ScalerCooldown", "Scaler cooling down because triggers are not active")
	}
}

func (e *scaleExecutor) scaleFromZeroOrIdle(ctx context.Context, logger logr.Logger, scaledObject *kedav1alpha1.ScaledObject, activeTriggers []string, result *ScaleResult) {
	if scaledObject.NeedToPauseScaleOut() {
		// The Pause Scale Out annotation is set so we should not scale up (out) this target
		logger.Info("Pause Scale Out annotation set on ScaledObject, no scaling out on active trigger")
		return
	}

	var replicas int32
	if scaledObject.Spec.MinReplicaCount != nil && *scaledObject.Spec.MinReplicaCount > 0 {
		replicas = *scaledObject.Spec.MinReplicaCount
	} else {
		replicas = 1
	}

	currentReplicas, err := e.updateScaleOnScaleTarget(ctx, scaledObject, replicas)

	if err == nil {
		logger.Info("Successfully updated ScaleTarget",
			"Original Replicas Count", currentReplicas,
			"New Replicas Count", replicas)

		eventMessage := fmt.Sprintf(
			"Scaled %s %s/%s from %d to %d, triggered by %s",
			scaledObject.Status.ScaleTargetKind,
			scaledObject.Namespace,
			scaledObject.Spec.ScaleTargetRef.Name,
			currentReplicas,
			replicas,
			strings.Join(activeTriggers, ";"),
		)

		if scaledObject.NeedToForceActivation() {
			// If activation is caused by the force annotation, record a different event message
			eventMessage = fmt.Sprintf(
				"Scaled %s %s/%s from %d to %d, caused by forced activation annotation",
				scaledObject.Status.ScaleTargetKind,
				scaledObject.Namespace,
				scaledObject.Spec.ScaleTargetRef.Name,
				currentReplicas,
				replicas,
			)
		}

		e.recorder.Eventf(scaledObject, nil, corev1.EventTypeNormal, eventreason.KEDAScaleTargetActivated, eventreason.KEDAScaleTargetActivated, "%s", eventMessage)

		// Scale was successful. Record lastActiveTime in the result for the handler to persist.
		result.LastActiveTime = &metav1.Time{Time: time.Now()}
	} else {
		result.Error = fmt.Errorf("error activating ScaleTarget: %w", err)
		result.Conditions.SetReadyCondition(metav1.ConditionFalse, "ErrorScalingTarget", result.Error.Error())
		e.recorder.Eventf(scaledObject, nil, corev1.EventTypeWarning, eventreason.KEDAScaleTargetActivationFailed, eventreason.KEDAScaleTargetActivationFailed, "Failed to scale %s %s/%s from %d to %d: %v", scaledObject.Status.ScaleTargetKind, scaledObject.Namespace, scaledObject.Spec.ScaleTargetRef.Name, currentReplicas, replicas, err)
	}
}

func (e *scaleExecutor) getScaleTargetScale(ctx context.Context, scaledObject *kedav1alpha1.ScaledObject) (*autoscalingv1.Scale, error) {
	return e.scaleClient.Scales(scaledObject.Namespace).Get(ctx, scaledObject.Status.ScaleTargetGVKR.GroupVersionResource(), scaledObject.Spec.ScaleTargetRef.Name, metav1.GetOptions{})
}

func (e *scaleExecutor) updateScaleOnScaleTarget(ctx context.Context, scaledObject *kedav1alpha1.ScaledObject, replicas int32) (int32, error) {
	pollingInterval, err := getPollingInterval(scaledObject)
	if err != nil {
		return -1, err
	}
	operationCtx, cancel := context.WithTimeout(ctx, pollingInterval+e.kubernetesAPITimeout)
	defer cancel()
	scale, err := e.getScaleTargetScale(operationCtx, scaledObject)
	if err != nil {
		return -1, err
	}

	// Update with requested replicas.
	currentReplicas := scale.Spec.Replicas
	scale.Spec.Replicas = replicas

	_, err = e.scaleClient.Scales(scaledObject.Namespace).Update(operationCtx, scaledObject.Status.ScaleTargetGVKR.GroupVersionResource(), scale, metav1.UpdateOptions{})
	return currentReplicas, err
}

// handlePaused skips normal scaling logic while the ScaledObject is paused.
func (e *scaleExecutor) handlePaused(scaledObject *kedav1alpha1.ScaledObject, scaleResult *ScaleResult) bool {
	if scaledObject.NeedToBePausedByAnnotation() {
		scaleResult.Conditions.SetPausedCondition(metav1.ConditionTrue, "ScaledObjectPaused", "ScaledObject is paused")
		return true
	}
	return false
}

// getIdleOrMinimumReplicaCount returns true if the second value returned is from IdleReplicaCount
// it returns false if it is from MinReplicaCount followed by the actual value
func getIdleOrMinimumReplicaCount(scaledObject *kedav1alpha1.ScaledObject) (bool, int32) {
	if scaledObject.Spec.IdleReplicaCount != nil {
		return true, *scaledObject.Spec.IdleReplicaCount
	}

	if scaledObject.Spec.MinReplicaCount == nil {
		return false, 0
	}

	return false, *scaledObject.Spec.MinReplicaCount
}

func getCooldownPeriod(scaledObject *kedav1alpha1.ScaledObject) time.Duration {
	if scaledObject.Spec.CooldownPeriod != nil {
		return time.Second * time.Duration(*scaledObject.Spec.CooldownPeriod)
	}
	return time.Second * time.Duration(defaultCooldownPeriod)
}
