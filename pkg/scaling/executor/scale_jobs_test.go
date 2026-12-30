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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/eventreason"
	"github.com/kedacore/keda/v2/pkg/mock/mock_client"
)

func TestCleanUpNormalCase(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// Setup ScaledJob
	// successfulJobHistoryLimit = 2
	// failedJobHistoryLimit = 2
	scaledJob := getMockScaledJob(2, 2)

	var actualDeletedJobName = make(map[string]string)

	// Setup current running jobs
	client := getMockClient(t, ctrl, &[]mockJobParameter{
		{Name: "name1", FinishedAt: "2020-07-29T15:37:00Z", JobConditionType: batchv1.JobComplete},
		{Name: "name2", FinishedAt: "2020-07-29T15:36:00Z", JobConditionType: batchv1.JobComplete},
		{Name: "name3", FinishedAt: "2020-07-29T15:38:00Z", JobConditionType: batchv1.JobComplete},
	}, &actualDeletedJobName)

	scaleExecutor := getMockScaleExecutor(client)

	err := scaleExecutor.cleanUp(ctx, scaledJob)
	if err != nil {
		t.Errorf("Unable to cleanup as: %v", err)
		return
	}

	_, ok := actualDeletedJobName["name2"]
	assert.True(t, ok)
}

func TestNewNewScalingStrategy(t *testing.T) {
	logger := logf.Log.WithName("ScaledJobTest")
	strategy := NewScalingStrategy(logger, getMockScaledJobWithStrategy("custom", "custom", int32(10), "0"))
	assert.Equal(t, "executor.customScalingStrategy", fmt.Sprintf("%T", strategy))
	strategy = NewScalingStrategy(logger, getMockScaledJobWithStrategy("accurate", "accurate", int32(0), "0"))
	assert.Equal(t, "executor.accurateScalingStrategy", fmt.Sprintf("%T", strategy))
	strategy = NewScalingStrategy(logger, getMockScaledJobWithDefaultStrategy("default"))
	assert.Equal(t, "executor.defaultScalingStrategy", fmt.Sprintf("%T", strategy))
	strategy = NewScalingStrategy(logger, getMockScaledJobWithStrategy("default", "default", int32(0), "0"))
	assert.Equal(t, "executor.defaultScalingStrategy", fmt.Sprintf("%T", strategy))
}

func maxScaleValue(maxValue, _ int64) int64 {
	return maxValue
}

func TestDefaultScalingStrategy(t *testing.T) {
	logger := logf.Log.WithName("ScaledJobTest")
	strategy := NewScalingStrategy(logger, getMockScaledJobWithDefaultStrategy("default"))
	// maxScale doesn't exceed MaxReplicaCount. You can ignore on this sceanrio
	// pendingJobCount isn't relevant on this scenario
	assert.Equal(t, int64(1), maxScaleValue(strategy.GetEffectiveMaxScale(3, 2, 0, 5, 1)))
	assert.Equal(t, int64(2), maxScaleValue(strategy.GetEffectiveMaxScale(2, 0, 0, 5, 1)))
}

func TestCustomScalingStrategy(t *testing.T) {
	logger := logf.Log.WithName("ScaledJobTest")
	customScalingQueueLengthDeduction := int32(1)
	customScalingRunningJobPercentage := "0.5"
	strategy := NewScalingStrategy(logger, getMockScaledJobWithStrategy("custom", "custom", customScalingQueueLengthDeduction, customScalingRunningJobPercentage))
	// maxScale doesn't exceed MaxReplicaCount. You can ignore on this sceanrio
	// pendingJobCount isn't relevant on this scenario
	assert.Equal(t, int64(1), maxScaleValue(strategy.GetEffectiveMaxScale(3, 2, 0, 5, 1)))
	assert.Equal(t, int64(9), maxScaleValue(strategy.GetEffectiveMaxScale(10, 0, 0, 10, 1)))
	strategy = NewScalingStrategy(logger, getMockScaledJobWithCustomStrategyWithNilParameter("custom", "custom"))

	// If you don't set the two parameters is the same behavior as DefaultStrategy
	assert.Equal(t, int64(1), maxScaleValue(strategy.GetEffectiveMaxScale(3, 2, 0, 5, 1)))
	assert.Equal(t, int64(2), maxScaleValue(strategy.GetEffectiveMaxScale(2, 0, 0, 5, 1)))

	// Empty String will be DefaultStrategy
	customScalingQueueLengthDeduction = int32(1)
	customScalingRunningJobPercentage = ""
	strategy = NewScalingStrategy(logger, getMockScaledJobWithStrategy("custom", "custom", customScalingQueueLengthDeduction, customScalingRunningJobPercentage))
	assert.Equal(t, "executor.defaultScalingStrategy", fmt.Sprintf("%T", strategy))

	// Set 0 as customScalingRunningJobPercentage
	customScalingQueueLengthDeduction = int32(2)
	customScalingRunningJobPercentage = "0"
	strategy = NewScalingStrategy(logger, getMockScaledJobWithStrategy("custom", "custom", customScalingQueueLengthDeduction, customScalingRunningJobPercentage))
	assert.Equal(t, int64(1), maxScaleValue(strategy.GetEffectiveMaxScale(3, 2, 0, 5, 1)))

	// Exceed the MaxReplicaCount
	customScalingQueueLengthDeduction = int32(-2)
	customScalingRunningJobPercentage = "0"
	strategy = NewScalingStrategy(logger, getMockScaledJobWithStrategy("custom", "custom", customScalingQueueLengthDeduction, customScalingRunningJobPercentage))
	assert.Equal(t, int64(4), maxScaleValue(strategy.GetEffectiveMaxScale(3, 2, 0, 4, 1)))
}

// TestCustomScalingStrategyNilQueueLengthDeduction is a regression test for
// issue #7798: a nil CustomScalingQueueLengthDeduction (an omitempty *int32
// field) must be treated as zero deduction instead of panicking with a nil
// pointer dereference.
func TestCustomScalingStrategyNilQueueLengthDeduction(t *testing.T) {
	// Direct struct construction: deduction is nil, percentage is set.
	percentage := 0.5
	strategy := customScalingStrategy{
		CustomScalingQueueLengthDeduction: nil,
		CustomScalingRunningJobPercentage: &percentage,
	}
	// maxScale(10) - deduction(0) - int64(float64(2)*0.5) = 9
	assert.Equal(t, int64(9), maxScaleValue(strategy.GetEffectiveMaxScale(10, 2, 0, 100, 1)))
	// With no running jobs the deduction being nil should yield maxScale.
	assert.Equal(t, int64(10), maxScaleValue(strategy.GetEffectiveMaxScale(10, 0, 0, 100, 1)))

	// End-to-end via NewScalingStrategy: a ScaledJob that uses the "custom"
	// strategy with a valid CustomScalingRunningJobPercentage but omits the
	// optional CustomScalingQueueLengthDeduction field.
	logger := logf.Log.WithName("ScaledJobTest")
	scaledJob := getMockScaledJobWithCustomStrategyNilDeduction("custom", "custom", "0.5")
	strategyFromFactory := NewScalingStrategy(logger, scaledJob)
	assert.Equal(t, "executor.customScalingStrategy", fmt.Sprintf("%T", strategyFromFactory))
	assert.Equal(t, int64(9), maxScaleValue(strategyFromFactory.GetEffectiveMaxScale(10, 2, 0, 100, 1)))
}

func TestAccurateScalingStrategy(t *testing.T) {
	logger := logf.Log.WithName("ScaledJobTest")
	strategy := NewScalingStrategy(logger, getMockScaledJobWithStrategy("accurate", "accurate", 0, "0"))

	// maxScale doesn't exceed MaxReplicaCount. You can ignore on this sceanrio
	assert.Equal(t, int64(3), maxScaleValue(strategy.GetEffectiveMaxScale(3, 2, 0, 5, 1)))
	assert.Equal(t, int64(3), maxScaleValue(strategy.GetEffectiveMaxScale(5, 2, 0, 5, 1)))

	// Test with 2 pending jobs
	assert.Equal(t, int64(1), maxScaleValue(strategy.GetEffectiveMaxScale(3, 4, 2, 10, 1)))
	assert.Equal(t, int64(1), maxScaleValue(strategy.GetEffectiveMaxScale(5, 4, 2, 5, 1)))

	// Test with 3 running jobs are pending
	assert.Equal(t, int64(0), maxScaleValue(strategy.GetEffectiveMaxScale(3, 3, 3, 5, 1)))

	// Test with running jobs are pending with higher numbers
	assert.Equal(t, int64(0), maxScaleValue(strategy.GetEffectiveMaxScale(15, 15, 15, 20, 1)))

	// Similar scenario, but with different numbers
	assert.Equal(t, int64(0), maxScaleValue(strategy.GetEffectiveMaxScale(10, 10, 10, 15, 1)))

	// Partial pending jobs scenario
	assert.Equal(t, int64(5), maxScaleValue(strategy.GetEffectiveMaxScale(20, 15, 10, 20, 1)))
}

func TestEagerScalingStrategy(t *testing.T) {
	logger := logf.Log.WithName("ScaledJobTest")
	strategy := NewScalingStrategy(logger, getMockScaledJobWithStrategy("eager", "eager", 0, "0"))

	maxScale, scaleTo := strategy.GetEffectiveMaxScale(4, 3, 0, 10, 1)
	assert.Equal(t, int64(4), maxScale)
	assert.Equal(t, int64(10), scaleTo)
	maxScale, scaleTo = strategy.GetEffectiveMaxScale(4, 0, 3, 10, 1)
	assert.Equal(t, int64(4), maxScale)
	assert.Equal(t, int64(10), scaleTo)

	maxScale, scaleTo = strategy.GetEffectiveMaxScale(4, 7, 0, 10, 1)
	assert.Equal(t, int64(3), maxScale)
	assert.Equal(t, int64(10), scaleTo)
	maxScale, scaleTo = strategy.GetEffectiveMaxScale(4, 1, 6, 10, 1)
	assert.Equal(t, int64(3), maxScale)
	assert.Equal(t, int64(10), scaleTo)

	maxScale, scaleTo = strategy.GetEffectiveMaxScale(15, 0, 0, 10, 1)
	assert.Equal(t, int64(10), maxScale)
	assert.Equal(t, int64(10), scaleTo)
}

// A strategy that uses the pending Jobs without being listed in usesPendingJobCount would always get 0
func TestUsesPendingJobCountMatchesStrategies(t *testing.T) {
	logger := logf.Log.WithName("ScaledJobTest")
	for _, strategyName := range []string{"", "default", "custom", "accurate", "eager"} {
		scaledJob := getMockScaledJobWithStrategy(strategyName, strategyName, 1, "0.5")
		strategy := NewScalingStrategy(logger, scaledJob)

		withoutPendingJobs := maxScaleValue(strategy.GetEffectiveMaxScale(5, 3, 0, 7, 5))
		withPendingJobs := maxScaleValue(strategy.GetEffectiveMaxScale(5, 3, 2, 7, 5))
		assert.Equal(t, withoutPendingJobs != withPendingJobs, usesPendingJobCount(scaledJob), "strategy %q", strategyName)
	}
}

func TestCleanUpMixedCaseWithSortByTime(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// Setup ScaledJob
	// successfulJobHistoryLimit = 1
	// failedJobHistoryLimit = 2
	scaledJob := getMockScaledJob(1, 2)

	var actualDeletedJobName = make(map[string]string)

	// Setup current running jobs
	client := getMockClient(t, ctrl, &[]mockJobParameter{
		{Name: "success1", FinishedAt: "2020-07-29T15:37:00Z", JobConditionType: batchv1.JobComplete},
		{Name: "success2", FinishedAt: "2020-07-29T15:36:00Z", JobConditionType: batchv1.JobComplete},
		{Name: "success3", FinishedAt: "2020-07-29T15:35:00Z", JobConditionType: batchv1.JobComplete},
		{Name: "fail1", FinishedAt: "2020-07-29T15:37:00Z", JobConditionType: batchv1.JobFailed},
		{Name: "fail2", FinishedAt: "2020-07-29T15:36:00Z", JobConditionType: batchv1.JobFailed},
		{Name: "fail3", FinishedAt: "2020-07-29T15:38:00Z", JobConditionType: batchv1.JobFailed},
	}, &actualDeletedJobName)

	scaleExecutor := getMockScaleExecutor(client)

	err := scaleExecutor.cleanUp(ctx, scaledJob)
	if err != nil {
		t.Errorf("Unable to cleanup as: %v", err)
		return
	}
	assert.Equal(t, 3, len(actualDeletedJobName))
	_, ok := actualDeletedJobName["success2"]
	assert.True(t, ok)
	_, ok = actualDeletedJobName["success3"]
	assert.True(t, ok)
	_, ok = actualDeletedJobName["fail2"]
	assert.True(t, ok)
}

func TestRunningJobCountSmallerMinReplicaCount(t *testing.T) {
	scaleExecutor := getMockScaleExecutor(nil)
	scaledJob := getMockScaledJobWithMinReplicaCountAndDefaultStrategy(2)

	var runningJobCount int64
	var scaleTo int64
	var maxScale int64
	var pendingJobCount int64

	effectiveMaxScale, scaleTo := scaleExecutor.getScalingDecision(scaledJob, runningJobCount, scaleTo, maxScale, pendingJobCount, scaleExecutor.logger)
	assert.Equal(t, int64(2), effectiveMaxScale)
	assert.Equal(t, int64(2), scaleTo)
}

func TestRunningJobCountIsDeductedFromMinReplicaCount(t *testing.T) {
	scaleExecutor := getMockScaleExecutor(nil)
	scaledJob := getMockScaledJobWithMinReplicaCountAndDefaultStrategy(2)

	var runningJobCount int64 = 1
	var scaleTo int64
	var maxScale int64
	var pendingJobCount int64

	effectiveMaxScale, scaleTo := scaleExecutor.getScalingDecision(scaledJob, runningJobCount, scaleTo, maxScale, pendingJobCount, scaleExecutor.logger)
	assert.Equal(t, int64(1), effectiveMaxScale)
	assert.Equal(t, int64(1), scaleTo)
}

func TestRunningJobCountGreaterOrEqualMinReplicaCountExecutesScalingStrategy(t *testing.T) {
	scaleExecutor := getMockScaleExecutor(nil)
	scaledJob := getMockScaledJobWithMinReplicaCountAndDefaultStrategy(1)

	var runningJobCount int64 = 1
	var scaleTo int64 = 2
	var maxScale int64 = 2
	var pendingJobCount int64

	effectiveMaxScale, scaleTo := scaleExecutor.getScalingDecision(scaledJob, runningJobCount, scaleTo, maxScale, pendingJobCount, scaleExecutor.logger)
	assert.Equal(t, int64(2), effectiveMaxScale)
	assert.Equal(t, int64(2), scaleTo)
}

func TestCleanUpDefaultValue(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	// Setup ScaledJob
	// The optional value is not configured 100 by default
	// successfulJobHistoryLimit = nil
	// failedJobHistoryLimit = nil
	scaledJob := getMockScaledJobWithDefault()

	var actualDeletedJobName = make(map[string]string)
	mockJobParameters := make([]mockJobParameter, 202)
	// Setup the first one will be removed.
	mockJobParameters[0] = mockJobParameter{Name: "success0", FinishedAt: "2020-07-29T15:35:00Z", JobConditionType: batchv1.JobComplete}
	for i := 1; i < 101; i++ {
		mockJobParameters[i] = mockJobParameter{Name: fmt.Sprintf("success%d", i), FinishedAt: "2020-07-29T15:40:00Z", JobConditionType: batchv1.JobComplete}
	}
	mockJobParameters[101] = mockJobParameter{Name: "fail101", FinishedAt: "2020-07-29T15:35:00Z", JobConditionType: batchv1.JobFailed}
	for i := 102; i < 202; i++ {
		mockJobParameters[i] = mockJobParameter{Name: fmt.Sprintf("fail%d", i), FinishedAt: "2020-07-29T15:40:00Z", JobConditionType: batchv1.JobFailed}
	}

	// Setup current running jobs
	client := getMockClient(t, ctrl, &mockJobParameters, &actualDeletedJobName)

	scaleExecutor := getMockScaleExecutor(client)

	err := scaleExecutor.cleanUp(ctx, scaledJob)
	if err != nil {
		t.Errorf("Unable to cleanup as: %v", err)
		return
	}

	assert.Equal(t, 2, len(actualDeletedJobName))
	_, ok := actualDeletedJobName["success0"]
	assert.True(t, ok)
	_, ok = actualDeletedJobName["fail101"]
	assert.True(t, ok)
}

func TestGetPendingJobCount(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	pendingPodConditions := []string{"Ready", "PodScheduled"}
	readyCondition := getPodCondition(v1.PodReady)
	podScheduledCondition := getPodCondition(v1.PodScheduled)

	testPendingJobTestData := []pendingJobTestData{
		{PodStatus: v1.PodStatus{Phase: v1.PodSucceeded}, PendingJobCount: 0},
		{PodStatus: v1.PodStatus{Phase: v1.PodRunning}, PendingJobCount: 0},
		{PodStatus: v1.PodStatus{Phase: v1.PodFailed}, PendingJobCount: 1},
		{PodStatus: v1.PodStatus{Phase: v1.PodPending}, PendingJobCount: 1},
		{PodStatus: v1.PodStatus{Phase: v1.PodUnknown}, PendingJobCount: 1},
		{PendingPodConditions: pendingPodConditions, PodStatus: v1.PodStatus{Conditions: []v1.PodCondition{}}, PendingJobCount: 1},
		{PendingPodConditions: pendingPodConditions, PodStatus: v1.PodStatus{Conditions: []v1.PodCondition{readyCondition}}, PendingJobCount: 1},
		{PendingPodConditions: pendingPodConditions, PodStatus: v1.PodStatus{Conditions: []v1.PodCondition{podScheduledCondition}}, PendingJobCount: 1},
		{PendingPodConditions: pendingPodConditions, PodStatus: v1.PodStatus{Conditions: []v1.PodCondition{readyCondition, podScheduledCondition}}, PendingJobCount: 0},

		// Test case: Job with 2 pods, both have all conditions - should NOT be pending
		{
			PendingPodConditions: pendingPodConditions,
			PodStatuses: []v1.PodStatus{
				{Conditions: []v1.PodCondition{readyCondition, podScheduledCondition}},
				{Conditions: []v1.PodCondition{readyCondition, podScheduledCondition}},
			},
			PendingJobCount: 0,
		},

		// Test case: Job with 2 pods, 1 has all conditions, 1 doesn't - should NOT be pending
		{
			PendingPodConditions: pendingPodConditions,
			PodStatuses: []v1.PodStatus{
				{Conditions: []v1.PodCondition{readyCondition, podScheduledCondition}},
				{Conditions: []v1.PodCondition{readyCondition}}, // missing PodScheduled
			},
			PendingJobCount: 0,
		},

		// Test case: Job with 2 pods, neither has all conditions - should be pending
		{
			PendingPodConditions: pendingPodConditions,
			PodStatuses: []v1.PodStatus{
				{Conditions: []v1.PodCondition{readyCondition}},        // missing PodScheduled
				{Conditions: []v1.PodCondition{podScheduledCondition}}, // missing Ready
			},
			PendingJobCount: 1,
		},

		// Test case: Job with 3 pods, 1 has all conditions - should NOT be pending
		{
			PendingPodConditions: pendingPodConditions,
			PodStatuses: []v1.PodStatus{
				{Conditions: []v1.PodCondition{}},                                      // no conditions
				{Conditions: []v1.PodCondition{readyCondition}},                        // partial conditions
				{Conditions: []v1.PodCondition{readyCondition, podScheduledCondition}}, // all conditions
			},
			PendingJobCount: 0,
		},

		// Test case: Job with 3 pods, none have all conditions - should be pending
		{
			PendingPodConditions: pendingPodConditions,
			PodStatuses: []v1.PodStatus{
				{Conditions: []v1.PodCondition{}},                      // no conditions
				{Conditions: []v1.PodCondition{readyCondition}},        // partial conditions
				{Conditions: []v1.PodCondition{podScheduledCondition}}, // partial conditions
			},
			PendingJobCount: 1,
		},
		// Edge case: Empty conditions list
		{
			PendingPodConditions: []string{},
			PodStatuses: []v1.PodStatus{
				{Phase: v1.PodRunning, Conditions: []v1.PodCondition{readyCondition}},
			},
			PendingJobCount: 0, // No conditions to check, pod is running, so not pending
		},
	}

	for i, testData := range testPendingJobTestData {
		ctx := context.Background()

		// Support both single pod and multiple pods test cases
		var client *mock_client.MockClient
		if len(testData.PodStatuses) > 0 {
			client = getMockClientForTestingPendingPodsMultiple(t, ctrl, testData.PodStatuses)
		} else {
			client = getMockClientForTestingPendingPods(t, ctrl, testData.PodStatus)
		}

		scaleExecutor := getMockScaleExecutor(client)
		scaledJob := getMockScaledJobWithPendingPodConditions(testData.PendingPodConditions)
		result := scaleExecutor.getPendingJobCount(ctx, scaledJob)

		assert.Equal(t, testData.PendingJobCount, result, "Test case %d failed", i)
	}
}

// Test to check issue #6727
func TestAreAllPendingPodConditionsFulfilledBugScenario(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	pendingPodConditions := []string{"Ready", "PodScheduled"}
	readyCondition := getPodCondition(v1.PodReady)
	podScheduledCondition := getPodCondition(v1.PodScheduled)

	podStatuses := []v1.PodStatus{
		{Conditions: []v1.PodCondition{readyCondition, podScheduledCondition}},
		{Conditions: []v1.PodCondition{readyCondition, podScheduledCondition}},
	}

	ctx := context.Background()
	client := getMockClientForTestingPendingPodsMultiple(t, ctrl, podStatuses)
	scaleExecutor := getMockScaleExecutor(client)
	scaledJob := getMockScaledJobWithPendingPodConditions(pendingPodConditions)

	result := scaleExecutor.getPendingJobCount(ctx, scaledJob)

	// Should be 0, because both pods have all required conditions
	assert.Equal(t, int64(0), result, "Job with pods having all conditions should not be pending")
}

// Test to check that every Job is only matched with its own Pods
func TestGetPendingJobCount_MultipleJobs(t *testing.T) {
	ready := getPodCondition(v1.PodReady)
	scheduled := getPodCondition(v1.PodScheduled)
	podInOtherNamespace := getPodOfJob("pending", "other-namespace", v1.PodStatus{Phase: v1.PodRunning, Conditions: []v1.PodCondition{ready, scheduled}})
	podInOtherNamespace.Namespace = "other"

	objs := []runtimeclient.Object{
		// never pending
		getJobOfScaledJob("running"),
		getPodOfJob("running", "1", v1.PodStatus{Phase: v1.PodRunning, Conditions: []v1.PodCondition{ready, scheduled}}),
		getJobOfScaledJob("retried"),
		getPodOfJob("retried", "1", v1.PodStatus{Phase: v1.PodFailed}),
		getPodOfJob("retried", "2", v1.PodStatus{Phase: v1.PodRunning, Conditions: []v1.PodCondition{ready, scheduled}}),

		// only pending with pendingPodConditions
		getJobOfScaledJob("completed-pod"),
		getPodOfJob("completed-pod", "1", v1.PodStatus{Phase: v1.PodSucceeded, Conditions: []v1.PodCondition{scheduled}}),
		getJobOfScaledJob("split-conditions"),
		getPodOfJob("split-conditions", "1", v1.PodStatus{Phase: v1.PodRunning, Conditions: []v1.PodCondition{ready}}),
		getPodOfJob("split-conditions", "2", v1.PodStatus{Phase: v1.PodRunning, Conditions: []v1.PodCondition{scheduled}}),

		// always pending
		getJobOfScaledJob("pending"),
		getPodOfJob("pending", "1", v1.PodStatus{Phase: v1.PodPending, Conditions: []v1.PodCondition{scheduled}}),
		podInOtherNamespace,
		getJobOfScaledJob("no-pod"),

		// not counted, because the Job is finished
		getJobOfScaledJob("finished", batchv1.JobCondition{Type: batchv1.JobComplete, Status: v1.ConditionTrue}),
	}

	tests := []struct {
		name                 string
		pendingPodConditions []string
		podListErr           error
		expected             int64
	}{
		{name: "pod phases", expected: 2},
		{name: "pendingPodConditions", pendingPodConditions: []string{"Ready", "PodScheduled"}, expected: 4},
		{name: "pod phases, listing Pods fails", podListErr: errors.New("list failed"), expected: 6},
		{name: "pendingPodConditions, listing Pods fails", pendingPodConditions: []string{"Ready", "PodScheduled"}, podListErr: errors.New("list failed"), expected: 6},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scaleExecutor, podLists := getScaleExecutorCountingPodLists(tt.podListErr, objs...)
			scaledJob := getMockScaledJobWithPendingPodConditions(tt.pendingPodConditions)
			scaledJob.Name = "test"
			scaledJob.Namespace = "test"

			assert.Equal(t, tt.expected, scaleExecutor.getPendingJobCount(context.Background(), scaledJob))
			assert.Equal(t, 1, *podLists)
		})
	}
}

func TestGetPendingJobCount_ListsPodsAtMostOnce(t *testing.T) {
	for unfinishedJobs, expectedPodLists := range map[int]int{0: 0, 1: 1, 50: 1} {
		t.Run(fmt.Sprintf("%d unfinished Jobs", unfinishedJobs), func(t *testing.T) {
			objs := []runtimeclient.Object{
				getJobOfScaledJob("finished", batchv1.JobCondition{Type: batchv1.JobComplete, Status: v1.ConditionTrue}),
			}
			for i := range unfinishedJobs {
				objs = append(objs, getJobOfScaledJob(fmt.Sprintf("job-%d", i)))
			}
			scaleExecutor, podLists := getScaleExecutorCountingPodLists(nil, objs...)
			scaledJob := getMockScaledJobWithDefaultStrategyAndMeta()

			assert.Equal(t, int64(unfinishedJobs), scaleExecutor.getPendingJobCount(context.Background(), scaledJob))
			assert.Equal(t, expectedPodLists, *podLists)
		})
	}
}

// Loading the Pods of other workloads would slow down small ScaledJobs in busy namespaces
func TestGetPodsByJobName_OnlyLoadsPodsOfScaledJob(t *testing.T) {
	otherPod := getPodOfJob("other-job", "1", v1.PodStatus{Phase: v1.PodRunning})
	otherPod.Labels["scaledjob.keda.sh/name"] = "other-scaledjob"
	scaleExecutor, _ := getScaleExecutorCountingPodLists(nil, getPodOfJob("job", "1", v1.PodStatus{Phase: v1.PodRunning}), otherPod)

	podsByJobName := scaleExecutor.getPodsByJobName(context.Background(), getMockScaledJobWithDefaultStrategyAndMeta())

	assert.Len(t, podsByJobName, 1)
	assert.Len(t, podsByJobName["job"], 1)
}

func TestRequestJobScale_ListsPodsOnlyIfStrategyUsesPendingJobs(t *testing.T) {
	// 3 unfinished Jobs, 2 of them are pending
	objs := []runtimeclient.Object{
		getJobOfScaledJob("running"),
		getPodOfJob("running", "1", v1.PodStatus{Phase: v1.PodRunning}),
		getJobOfScaledJob("pending"),
		getPodOfJob("pending", "1", v1.PodStatus{Phase: v1.PodPending}),
		getJobOfScaledJob("no-pod"),
	}

	tests := []struct {
		name                 string
		strategy             string
		runningJobPercentage string
		expectedPodLists     int
		expectedCreatedJobs  int
	}{
		{name: "unset", strategy: "", expectedPodLists: 0, expectedCreatedJobs: 2},
		{name: "default", strategy: "default", expectedPodLists: 0, expectedCreatedJobs: 2},
		{name: "custom", strategy: "custom", runningJobPercentage: "0.5", expectedPodLists: 0, expectedCreatedJobs: 3},
		{name: "custom with fallback to default", strategy: "custom", runningJobPercentage: "invalid", expectedPodLists: 0, expectedCreatedJobs: 2},
		// both would create 4 Jobs if the pending Jobs weren't taken into account
		{name: "accurate", strategy: "accurate", expectedPodLists: 1, expectedCreatedJobs: 3},
		{name: "eager", strategy: "eager", expectedPodLists: 1, expectedCreatedJobs: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scaleExecutor, podLists := getScaleExecutorCountingPodLists(nil, objs...)
			scaledJob := getMockScaledJobWithStrategy("test", tt.strategy, 1, tt.runningJobPercentage)
			scaledJob.Namespace = "test"
			scaledJob.Spec.JobTargetRef = &batchv1.JobSpec{}
			maxReplicaCount := int32(7)
			scaledJob.Spec.MaxReplicaCount = &maxReplicaCount

			result := scaleExecutor.RequestJobScale(ctx, scaledJob, true, false, 5, 5, ScaleExecutorOptions{})

			assert.NoError(t, result.Error)
			assert.Equal(t, tt.expectedPodLists, *podLists)
			jobs := &batchv1.JobList{}
			assert.NoError(t, scaleExecutor.client.List(ctx, jobs))
			assert.Len(t, jobs.Items, 3+tt.expectedCreatedJobs)
		})
	}
}

func TestCreateJobs(t *testing.T) {
	ctx := context.Background()
	logger := logf.Log.WithName("CreateJobsTest")
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	client := mock_client.NewMockClient(ctrl)
	scaleExecutor := getMockScaleExecutor(client)

	client.EXPECT().
		Create(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, obj runtime.Object, _ ...runtimeclient.CreateOption) {
		j, ok := obj.(*batchv1.Job)
		if !ok {
			t.Error("Cast failed on batchv1.Job at mocking client.Create()")
		}
		if ok {
			assert.Equal(t, "test-", j.ObjectMeta.GenerateName)
			assert.Equal(t, "test", j.ObjectMeta.Namespace)
		}
	}).Times(2).
		Return(nil)

	scaledJob := getMockScaledJobWithDefaultStrategyAndMeta()
	createdCount, err := scaleExecutor.createJobs(ctx, logger, scaledJob, 2, 2)
	assert.NoError(t, err)
	assert.Equal(t, int64(2), createdCount)
}

func TestCreateJobs_KubernetesAPITimeoutStopsBatch(t *testing.T) {
	ctx := context.Background()
	logger := logf.Log.WithName("CreateJobsTimeoutTest")
	ctrl := gomock.NewController(t)
	client := mock_client.NewMockClient(ctrl)
	scaleExecutor := getMockScaleExecutor(client)
	recorder := events.NewFakeRecorder(10)
	scaleExecutor.recorder = recorder

	const timeout = 20 * time.Millisecond
	scaleExecutor.kubernetesAPITimeout = timeout
	scaledJob := getMockScaledJobWithDefaultStrategyAndMeta()
	pollingInterval := int32(0)
	scaledJob.Spec.PollingInterval = &pollingInterval

	gomock.InOrder(
		client.EXPECT().Create(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil),
		client.EXPECT().Create(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(operationCtx context.Context, _ runtime.Object, _ ...runtimeclient.CreateOption) error {
				deadline, ok := operationCtx.Deadline()
				assert.True(t, ok)
				assert.WithinDuration(t, time.Now().Add(timeout), deadline, 10*time.Millisecond)
				<-operationCtx.Done()
				return operationCtx.Err()
			}),
	)

	startedAt := time.Now()
	createdCount, err := scaleExecutor.createJobs(ctx, logger, scaledJob, 3, 3)

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int64(1), createdCount)
	assert.Less(t, time.Since(startedAt), time.Second)
	assert.Contains(t, <-recorder.Events, "Failed to create job")
	assert.Equal(t, "Normal KEDAJobsCreated Created 1 jobs", <-recorder.Events)
}

func TestRequestJobScale_ReportsJobCreationFailure(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	client := mock_client.NewMockClient(ctrl)
	scaleExecutor := getMockScaleExecutor(client)
	scaleExecutor.recorder = events.NewFakeRecorder(10)
	scaledJob := getMockScaledJobWithDefaultStrategyAndMeta()
	createErr := errors.New("job creation failed")

	client.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	client.EXPECT().Create(gomock.Any(), gomock.Any(), gomock.Any()).Return(createErr)

	result := scaleExecutor.RequestJobScale(ctx, scaledJob, true, false, 1, 1, ScaleExecutorOptions{})

	assert.ErrorIs(t, result.Error, createErr)
	readyCondition := result.Conditions.GetReadyCondition()
	assert.True(t, readyCondition.IsFalse())
	assert.Equal(t, eventreason.KEDAJobCreateFailed, readyCondition.Reason)
}

func TestDeleteJobsWithHistoryLimit_KubernetesAPITimeout(t *testing.T) {
	ctx := context.Background()
	logger := logf.Log.WithName("DeleteJobsTimeoutTest")
	ctrl := gomock.NewController(t)
	client := mock_client.NewMockClient(ctrl)
	scaleExecutor := getMockScaleExecutor(client)

	const timeout = 20 * time.Millisecond
	scaleExecutor.kubernetesAPITimeout = timeout
	jobs := []batchv1.Job{{ObjectMeta: metav1.ObjectMeta{Name: "job-1"}}, {ObjectMeta: metav1.ObjectMeta{Name: "job-2"}}}

	client.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(operationCtx context.Context, _ runtime.Object, _ ...runtimeclient.DeleteOption) error {
			deadline, ok := operationCtx.Deadline()
			assert.True(t, ok)
			assert.WithinDuration(t, time.Now().Add(timeout), deadline, 10*time.Millisecond)
			<-operationCtx.Done()
			return operationCtx.Err()
		})

	startedAt := time.Now()
	err := scaleExecutor.deleteJobsWithHistoryLimit(ctx, logger, jobs, 0, 0)

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(startedAt), time.Second)
}

func TestGenerateJobs(t *testing.T) {
	var (
		expectedAnnotations = map[string]string{
			"test":                         "test",
			"scaledjob.keda.sh/generation": "0",
		}
		expectedLabels = map[string]string{
			"app.kubernetes.io/managed-by": "keda-operator",
			"app.kubernetes.io/name":       "test",
			"app.kubernetes.io/part-of":    "test",
			"app.kubernetes.io/version":    "main",
			"scaledjob.keda.sh/name":       "test",
			"test":                         "test",
		}
	)

	logger := logf.Log.WithName("GenerateJobsTest")
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	client := mock_client.NewMockClient(ctrl)
	scaleExecutor := getMockScaleExecutor(client)
	scaledJob := getMockScaledJobWithDefaultStrategyAndMeta()

	jobs := scaleExecutor.generateJobs(logger, scaledJob, 2)

	assert.Equal(t, 2, len(jobs))
	for _, j := range jobs {
		assert.Equal(t, expectedAnnotations, j.Annotations)
		assert.Equal(t, expectedLabels, j.Labels)
		// getPendingJobCount finds the Pods by this label
		assert.Equal(t, "test", j.Spec.Template.Labels["scaledjob.keda.sh/name"])
		assert.Equal(t, v1.RestartPolicyOnFailure, j.Spec.Template.Spec.RestartPolicy)
	}
}

type mockJobParameter struct {
	Name             string
	FinishedAt       string
	JobConditionType batchv1.JobConditionType
}

type pendingJobTestData struct {
	PendingPodConditions []string
	PodStatus            v1.PodStatus   // For single pod tests
	PodStatuses          []v1.PodStatus // For multiple pods tests
	PendingJobCount      int64
}

func getMockScaleExecutor(client *mock_client.MockClient) *scaleExecutor {
	scheme := runtime.NewScheme()
	utilruntime.Must(kedav1alpha1.AddToScheme(scheme))
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	return &scaleExecutor{
		client:           client,
		scaleClient:      nil,
		reconcilerScheme: scheme,
		logger:           logf.Log.WithName("scaleexecutor"),
		recorder:         events.NewFakeRecorder(1),
	}
}

func getMockScaledJob(successfulJobHistoryLimit, failedJobHistoryLimit int) *kedav1alpha1.ScaledJob {
	successfulJobHistoryLimit32 := int32(successfulJobHistoryLimit)
	failedJobHistoryLimit32 := int32(failedJobHistoryLimit)
	scaledJob := &kedav1alpha1.ScaledJob{
		Spec: kedav1alpha1.ScaledJobSpec{
			SuccessfulJobsHistoryLimit: &successfulJobHistoryLimit32,
			FailedJobsHistoryLimit:     &failedJobHistoryLimit32,
		},
	}
	scaledJob.Name = "azure-storage-queue-consumer"
	return scaledJob
}

func getMockScaledJobWithDefault() *kedav1alpha1.ScaledJob {
	scaledJob := &kedav1alpha1.ScaledJob{
		Spec: kedav1alpha1.ScaledJobSpec{},
	}
	scaledJob.Name = "azure-storage-queue-consumer"
	return scaledJob
}

func getMockScaledJobWithMinReplicaCountAndDefaultStrategy(minReplicaCount int32) *kedav1alpha1.ScaledJob {
	maxReplicaCount := int32(100)
	scaledJob := &kedav1alpha1.ScaledJob{
		Spec: kedav1alpha1.ScaledJobSpec{
			MinReplicaCount: &minReplicaCount,
			MaxReplicaCount: &maxReplicaCount,
		},
	}
	return scaledJob
}

func getMockScaledJobWithStrategy(name, scalingStrategy string, customScalingQueueLengthDeduction int32, customScalingRunningJobPercentage string) *kedav1alpha1.ScaledJob {
	scaledJob := &kedav1alpha1.ScaledJob{
		Spec: kedav1alpha1.ScaledJobSpec{
			ScalingStrategy: kedav1alpha1.ScalingStrategy{
				Strategy:                          scalingStrategy,
				CustomScalingQueueLengthDeduction: &customScalingQueueLengthDeduction,
				CustomScalingRunningJobPercentage: customScalingRunningJobPercentage,
			},
		},
	}
	scaledJob.Name = name
	return scaledJob
}

func getMockScaledJobWithCustomStrategyWithNilParameter(name, scalingStrategy string) *kedav1alpha1.ScaledJob {
	scaledJob := &kedav1alpha1.ScaledJob{
		Spec: kedav1alpha1.ScaledJobSpec{
			ScalingStrategy: kedav1alpha1.ScalingStrategy{
				Strategy: scalingStrategy,
			},
		},
	}
	scaledJob.Name = name
	return scaledJob
}

func getMockScaledJobWithCustomStrategyNilDeduction(name, scalingStrategy, customScalingRunningJobPercentage string) *kedav1alpha1.ScaledJob {
	scaledJob := &kedav1alpha1.ScaledJob{
		Spec: kedav1alpha1.ScaledJobSpec{
			ScalingStrategy: kedav1alpha1.ScalingStrategy{
				Strategy:                          scalingStrategy,
				CustomScalingRunningJobPercentage: customScalingRunningJobPercentage,
			},
		},
	}
	scaledJob.Name = name
	return scaledJob
}

func getMockScaledJobWithDefaultStrategy(name string) *kedav1alpha1.ScaledJob {
	scaledJob := &kedav1alpha1.ScaledJob{
		Spec: kedav1alpha1.ScaledJobSpec{
			JobTargetRef: &batchv1.JobSpec{},
		},
	}
	scaledJob.Name = name
	return scaledJob
}

func getMockScaledJobWithDefaultStrategyAndMeta() *kedav1alpha1.ScaledJob {
	sc := getMockScaledJobWithDefaultStrategy("test")
	sc.Namespace = "test"
	sc.Labels = map[string]string{"test": "test"}
	sc.Annotations = map[string]string{"test": "test"}
	return sc
}

func getMockScaledJobWithPendingPodConditions(pendingPodConditions []string) *kedav1alpha1.ScaledJob {
	scaledJob := &kedav1alpha1.ScaledJob{
		Spec: kedav1alpha1.ScaledJobSpec{
			ScalingStrategy: kedav1alpha1.ScalingStrategy{
				PendingPodConditions: pendingPodConditions,
			},
		},
	}

	return scaledJob
}

func getMockClient(t *testing.T, ctrl *gomock.Controller, jobs *[]mockJobParameter, deletedJobName *map[string]string) *mock_client.MockClient {
	client := mock_client.NewMockClient(ctrl)

	client.EXPECT().
		List(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, list runtime.Object, _ ...runtimeclient.ListOption) {
		j, ok := list.(*batchv1.JobList)
		if ok {
			for _, job := range *jobs {
				j.Items = append(j.Items, *getJob(t, job.Name, job.FinishedAt, job.JobConditionType))
			}
		}
	}).
		Return(nil)

	client.EXPECT().
		Delete(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, obj runtime.Object, opt *runtimeclient.DeleteOptions) {
		j, ok := obj.(*batchv1.Job)
		if !ok {
			t.Error("Cast failed on batchv1.Job at mocking client.Delete()")
		}
		if *opt.PropagationPolicy != metav1.DeletePropagationBackground {
			t.Error("Job Delete PropagationPolicy is not DeletePropagationForeground")
		}
		(*deletedJobName)[j.GetName()] = j.GetName()
	}).
		Return(nil).AnyTimes()
	return client
}

func getMockClientForTestingPendingPods(t *testing.T, ctrl *gomock.Controller, podStatus v1.PodStatus) *mock_client.MockClient {
	client := mock_client.NewMockClient(ctrl)
	gomock.InOrder(
		// listing jobs
		client.EXPECT().
			List(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, list runtime.Object, _ ...runtimeclient.ListOption) {
			j, ok := list.(*batchv1.JobList)

			if !ok {
				t.Error("Cast failed on batchv1.JobList at mocking client.List()")
			}

			if ok {
				j.Items = append(j.Items, batchv1.Job{})
			}
		}).
			Return(nil),
		// listing pods
		client.EXPECT().
			List(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, list runtime.Object, _ ...runtimeclient.ListOption) {
			p, ok := list.(*v1.PodList)

			if !ok {
				t.Error("Cast failed on v1.PodList at mocking client.List()")
			}

			if ok {
				p.Items = append(p.Items, v1.Pod{Status: podStatus})
			}
		}).
			Return(nil),
	)

	return client
}

// getMockClientForTestingPendingPodsMultiple returns mock client function for testing pending pod conditions with multiple pods in a job
func getMockClientForTestingPendingPodsMultiple(t *testing.T, ctrl *gomock.Controller, podStatuses []v1.PodStatus) *mock_client.MockClient {
	client := mock_client.NewMockClient(ctrl)
	gomock.InOrder(
		// listing jobs
		client.EXPECT().
			List(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, list runtime.Object, _ ...runtimeclient.ListOption) {
			j, ok := list.(*batchv1.JobList)

			if !ok {
				t.Error("Cast failed on batchv1.JobList at mocking client.List()")
			}

			if ok {
				j.Items = append(j.Items, batchv1.Job{})
			}
		}).
			Return(nil),
		// listing pods - multiple pods this time
		client.EXPECT().
			List(gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, list runtime.Object, _ ...runtimeclient.ListOption) {
			p, ok := list.(*v1.PodList)

			if !ok {
				t.Error("Cast failed on v1.PodList at mocking client.List()")
			}

			if ok {
				for _, podStatus := range podStatuses {
					p.Items = append(p.Items, v1.Pod{Status: podStatus})
				}
			}
		}).
			Return(nil),
	)

	return client
}

func getJob(t *testing.T, name string, finishedAt string, jobConditionType batchv1.JobConditionType) *batchv1.Job {
	parsedTime, err := time.Parse(time.RFC3339, finishedAt)
	if err != nil {
		t.Errorf("Can not parse %s as RFC3339: %v", finishedAt, err)
	}
	timestamp := metav1.NewTime(parsedTime)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{
				{
					Type:               jobConditionType,
					Status:             v1.ConditionTrue,
					LastTransitionTime: timestamp,
				},
			},
		},
	}
	if jobConditionType == batchv1.JobComplete {
		job.Status.CompletionTime = &timestamp
	}
	return job
}

func getPodCondition(podConditionType v1.PodConditionType) v1.PodCondition {
	return v1.PodCondition{
		Type:   podConditionType,
		Status: v1.ConditionTrue,
	}
}

// getJobOfScaledJob returns a Job of the ScaledJob test/test, it is unfinished unless conditions say otherwise
func getJobOfScaledJob(name string, conditions ...batchv1.JobCondition) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "test",
			Labels:    map[string]string{"scaledjob.keda.sh/name": "test"},
		},
		Status: batchv1.JobStatus{Conditions: conditions},
	}
}

// getPodOfJob returns a Pod with the labels that Kubernetes and generateJobs give to the Pods of a Job
func getPodOfJob(jobName, podSuffix string, status v1.PodStatus) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName + "-" + podSuffix,
			Namespace: "test",
			Labels:    map[string]string{"job-name": jobName, "scaledjob.keda.sh/name": "test"},
		},
		Status: status,
	}
}

// getScaleExecutorCountingPodLists returns a scaleExecutor whose client holds objs, and the number of times it has listed Pods.
// If podListErr is set, listing Pods fails.
func getScaleExecutorCountingPodLists(podListErr error, objs ...runtimeclient.Object) (*scaleExecutor, *int) {
	podLists := 0
	scaleExecutor := getMockScaleExecutor(nil)
	scaleExecutor.recorder = events.NewFakeRecorder(10)
	// unlike the mock client, the fake client applies the namespace and label selector of a List
	scaleExecutor.client = fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, client runtimeclient.WithWatch, list runtimeclient.ObjectList, opts ...runtimeclient.ListOption) error {
			if _, ok := list.(*v1.PodList); ok {
				podLists++
				if podListErr != nil {
					return podListErr
				}
			}
			return client.List(ctx, list, opts...)
		},
	}).Build()
	return scaleExecutor, &podLists
}
