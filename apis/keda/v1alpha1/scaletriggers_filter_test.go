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

package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kedacore/keda/v2/pkg/scalerfilter"
)

func TestVerifyScalerFilter(t *testing.T) {
	t.Cleanup(scalerfilter.Reset)

	triggers := []ScaleTriggers{{Type: "cron"}, {Type: "kafka"}}
	tests := []struct {
		name        string
		enabled     []string
		disabled    []string
		oldTriggers []ScaleTriggers
		errContains string
	}{
		{name: "no filter"},
		{name: "deny-list without a used type", disabled: []string{"prometheus"}},
		{name: "allow-list with every used type", enabled: []string{"cron", "kafka"}},
		{name: "deny-list with a used type", disabled: []string{"kafka"}, errContains: `scaler type "kafka" is disabled on this KEDA instance: it is listed in --disabled-scalers`},
		{name: "allow-list without a used type", enabled: []string{"cron"}, errContains: `scaler type "kafka" is disabled on this KEDA instance: it is not listed in --enabled-scalers`},
		{name: "update keeps a filtered type the object already used", disabled: []string{"kafka"}, oldTriggers: triggers},
		{name: "update adds a filtered type", disabled: []string{"kafka"}, oldTriggers: triggers[:1], errContains: `scaler type "kafka" is disabled`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := scalerfilter.Configure(tt.enabled, tt.disabled)
			require.NoError(t, err)

			err = verifyScalerFilter("default", "name", "update", triggers, tt.oldTriggers)
			if tt.errContains == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.errContains)
			}
		})
	}
}

func TestScaledJobWebhookScalerFilter(t *testing.T) {
	t.Cleanup(scalerfilter.Reset)
	_, err := scalerfilter.Configure(nil, []string{"kafka"})
	require.NoError(t, err)

	dryRun := false
	newScaledJob := func(finalizers []string, triggerTypes ...string) *ScaledJob {
		sj := &ScaledJob{ObjectMeta: metav1.ObjectMeta{Name: "sj", Namespace: "default", Finalizers: finalizers}}
		for _, triggerType := range triggerTypes {
			sj.Spec.Triggers = append(sj.Spec.Triggers, ScaleTriggers{Type: triggerType})
		}
		return sj
	}

	_, err = newScaledJob(nil, "kafka").ValidateCreate(&dryRun)
	require.ErrorContains(t, err, `scaler type "kafka" is disabled`)

	_, err = newScaledJob(nil, "cron").ValidateCreate(&dryRun)
	require.NoError(t, err)

	// An existing object with a filtered scaler must stay deletable when it
	// carries more than one finalizer, as with foreground cascading deletion.
	old := newScaledJob([]string{"finalizer.keda.sh", "foregroundDeletion"}, "kafka")
	_, err = newScaledJob([]string{"foregroundDeletion"}, "kafka").ValidateUpdate(old, &dryRun)
	require.NoError(t, err)

	_, err = newScaledJob(nil, "cron", "kafka").ValidateUpdate(newScaledJob(nil, "cron"), &dryRun)
	require.ErrorContains(t, err, `scaler type "kafka" is disabled`)
}
