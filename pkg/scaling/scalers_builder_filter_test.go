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

package scaling

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/scalerfilter"
)

// TestKnownTriggerTypesMatchBuilder keeps scalerfilter.KnownTriggerTypes in
// sync with the trigger types buildScaler can build.
func TestKnownTriggerTypesMatchBuilder(t *testing.T) {
	source, err := os.ReadFile("scalers_builder.go")
	require.NoError(t, err)

	_, block, found := strings.Cut(string(source), "// TRIGGERS-START")
	require.True(t, found, "TRIGGERS-START marker not found")
	block, _, found = strings.Cut(block, "// TRIGGERS-END")
	require.True(t, found, "TRIGGERS-END marker not found")

	var builderTypes []string
	quoted := regexp.MustCompile(`"([^"]+)"`)
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "case ") {
			continue
		}
		for _, match := range quoted.FindAllStringSubmatch(line, -1) {
			builderTypes = append(builderTypes, match[1])
		}
	}
	require.NotEmpty(t, builderTypes)
	require.Equal(t, builderTypes, scalerfilter.KnownTriggerTypes,
		"pkg/scalerfilter/known_types.go must list the same trigger types, in the same order, as buildScaler")
}

func TestBuildScalersRefusesFilteredScaler(t *testing.T) {
	t.Cleanup(scalerfilter.Reset)

	withTriggers := &kedav1alpha1.WithTriggers{
		ObjectMeta:   metav1.ObjectMeta{Name: "scaled-object", Namespace: "default"},
		InternalKind: "ScaledObject",
		Spec: kedav1alpha1.WithTriggersSpec{Triggers: []kedav1alpha1.ScaleTriggers{
			{Type: "cron", Metadata: map[string]string{"timezone": "UTC", "start": "0 8 * * *", "end": "0 18 * * *", "desiredReplicas": "2"}, AuthenticationRef: &kedav1alpha1.AuthenticationRef{Name: "auth"}},
			{Type: "kafka", AuthenticationRef: &kedav1alpha1.AuthenticationRef{Name: "auth"}},
		}},
	}
	// Count API reads so the tests can assert that the object is refused before
	// anything is looked up, also for the allowed trigger that comes first.
	var reads atomic.Int32
	newHandler := func() *scaleHandler {
		reads.Store(0)
		testScheme := runtime.NewScheme()
		require.NoError(t, kedav1alpha1.AddToScheme(testScheme))
		return &scaleHandler{
			client: fake.NewClientBuilder().WithScheme(testScheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads.Inc()
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build(),
			recorder: events.NewFakeRecorder(10),
		}
	}

	tests := []struct {
		name        string
		enabled     []string
		disabled    []string
		errContains string
	}{
		{name: "deny-list", disabled: []string{"kafka"}, errContains: `scaler type "kafka" is disabled on this KEDA instance: it is listed in --disabled-scalers`},
		{name: "allow-list", enabled: []string{"cron"}, errContains: `scaler type "kafka" is disabled on this KEDA instance: it is not listed in --enabled-scalers`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := scalerfilter.Configure(tt.enabled, tt.disabled)
			require.NoError(t, err)

			builders, err := newHandler().buildScalers(context.Background(), withTriggers, nil, "", false)
			require.ErrorContains(t, err, tt.errContains)
			require.Empty(t, builders)
			require.Zero(t, reads.Load(), "nothing may be read for an object with a filtered scaler")
		})
	}

	t.Run("a cached factory refuses a scaler that is filtered later", func(t *testing.T) {
		scalerfilter.Reset()
		cronOnly := withTriggers.DeepCopy()
		cronOnly.Spec.Triggers = cronOnly.Spec.Triggers[:1]

		builders, err := newHandler().buildScalers(context.Background(), cronOnly, nil, "", false)
		require.NoError(t, err)
		require.Len(t, builders, 1)
		require.NoError(t, builders[0].Scaler.Close(context.Background()))

		_, err = scalerfilter.Configure(nil, []string{"cron"})
		require.NoError(t, err)
		_, _, err = builders[0].Factory(context.Background())
		require.ErrorContains(t, err, `scaler type "cron" is disabled`)
	})
}
