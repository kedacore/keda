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

package benchmark

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func TestSummarizeLatencies(t *testing.T) {
	assert.Equal(t, LatencySummary{}, SummarizeLatencies(nil))

	single := SummarizeLatencies([]time.Duration{42 * time.Millisecond})
	assert.Equal(t, 1, single.Count)
	assert.InDelta(t, 42.0, single.P50Ms, 0.01)
	assert.InDelta(t, 42.0, single.P99Ms, 0.01)

	samples := make([]time.Duration, 100)
	for i := range 100 {
		samples[i] = time.Duration(100-i) * time.Millisecond
	}
	summary := SummarizeLatencies(samples)
	assert.Equal(t, 100, summary.Count)
	assert.InDelta(t, 1.0, summary.MinMs, 0.01)
	assert.InDelta(t, 50.0, summary.P50Ms, 0.01)
	assert.InDelta(t, 95.0, summary.P95Ms, 0.01)
	assert.InDelta(t, 99.0, summary.P99Ms, 0.01)
	assert.InDelta(t, 100.0, summary.MaxMs, 0.01)
	assert.InDelta(t, 50.5, summary.MeanMs, 0.01)
	assert.Equal(t, 100*time.Millisecond, samples[0], "input slice must not be mutated")
}

func TestParseAndComputeComponentDelta(t *testing.T) {
	beforeRaw := []byte(`
# TYPE process_start_time_seconds gauge
process_start_time_seconds 1700000000.25
# TYPE process_resident_memory_bytes gauge
process_resident_memory_bytes 52428800
# TYPE go_memstats_alloc_bytes gauge
go_memstats_alloc_bytes 20971520
# TYPE process_cpu_seconds_total counter
process_cpu_seconds_total 1.25
# TYPE rest_client_requests_total counter
rest_client_requests_total{code="200",method="GET"} 100
rest_client_requests_total{code="200",method="PATCH"} 20
# TYPE workqueue_adds_total counter
workqueue_adds_total{name="scaledobject"} 40
# TYPE workqueue_depth gauge
workqueue_depth{name="scaledobject"} 2
`)
	afterRaw := []byte(`
# TYPE process_start_time_seconds gauge
process_start_time_seconds 1700000000.25
# TYPE process_resident_memory_bytes gauge
process_resident_memory_bytes 104857600
# TYPE go_memstats_alloc_bytes gauge
go_memstats_alloc_bytes 31457280
# TYPE process_cpu_seconds_total counter
process_cpu_seconds_total 3.75
# TYPE rest_client_requests_total counter
rest_client_requests_total{code="200",method="GET"} 250
rest_client_requests_total{code="200",method="PATCH"} 70
# TYPE workqueue_adds_total counter
workqueue_adds_total{name="scaledobject"} 190
# TYPE workqueue_depth gauge
workqueue_depth{name="scaledobject"} 7
`)

	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	before, err := ParseComponentMetrics(beforeRaw)
	require.NoError(t, err)
	before.SampledAt = base
	after, err := ParseComponentMetrics(afterRaw)
	require.NoError(t, err)
	after.SampledAt = base.Add(10 * time.Second)

	delta, ok := ComputeComponentDelta(before, after)
	require.True(t, ok)
	assert.InDelta(t, 100.0, delta.PeakRSSMiB, 0.01)
	assert.InDelta(t, 30.0, delta.PeakGoAllocMiB, 0.01)
	assert.InDelta(t, 2.5, delta.CPUDeltaSeconds, 0.01)
	assert.InDelta(t, 200.0, delta.APICallsDelta, 0.01)
	assert.InDelta(t, 20.0, delta.APICallsPerSec, 0.01)
	assert.InDelta(t, 150.0, delta.WorkqueueAddsDelta, 0.01)
	assert.InDelta(t, 7.0, delta.MaxWorkqueueDepth, 0.01)

	report := Report{
		ScaledObjects:        1000,
		TargetReplicas:       5,
		TotalDesiredReplicas: 5000,
		TargetPodsScheduled:  0,
		HoldDurationSec:      30,
		Components:           map[string]ComponentDelta{"keda-operator": delta},
	}
	table := report.FormatTable()
	assert.Contains(t, table, "5000 desired replicas across 1000 ScaleTargets (0 target pods scheduled)")
	assert.Contains(t, table, "keda-operator")

	// A slower scrape on another component uses its own SampledAt window (200 calls / 20s = 10/s).
	slowerAfter := after
	slowerAfter.SampledAt = base.Add(20 * time.Second)
	slowerDelta, ok := ComputeComponentDelta(before, slowerAfter)
	require.True(t, ok)
	assert.InDelta(t, 10.0, slowerDelta.APICallsPerSec, 0.01)
}

func TestComputeComponentDeltaCounterReset(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	// Process restart detected via process_start_time_seconds even when new counters exceed old values.
	_, ok := ComputeComponentDelta(
		ComponentMetrics{SampledAt: base, ProcessStartTimeSeconds: 1000, RestRequestsTotal: 100},
		ComponentMetrics{SampledAt: base.Add(10 * time.Second), ProcessStartTimeSeconds: 1005, RestRequestsTotal: 150},
	)
	assert.False(t, ok)

	// Counter reset detected when any cumulative counter decreases.
	_, ok = ComputeComponentDelta(
		ComponentMetrics{SampledAt: base, RestRequestsTotal: 100},
		ComponentMetrics{SampledAt: base.Add(10 * time.Second), RestRequestsTotal: 10},
	)
	assert.False(t, ok)
}

func TestScaleTargetOverlayManifests(t *testing.T) {
	crdBytes, err := os.ReadFile(filepath.Join("..", "..", "config", "e2e", "scaletarget_crd.yaml"))
	require.NoError(t, err)

	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(crdBytes, &crd))
	assert.Equal(t, "scaletargets.testing.keda.sh", crd.Name)
	assert.Equal(t, "testing.keda.sh", crd.Spec.Group)
	assert.Equal(t, "ScaleTarget", crd.Spec.Names.Kind)
	assert.Empty(t, crd.Spec.Names.ShortNames)
	require.Len(t, crd.Spec.Versions, 1)

	v := crd.Spec.Versions[0]
	require.NotNil(t, v.Subresources)
	require.NotNil(t, v.Subresources.Status)
	require.NotNil(t, v.Subresources.Scale)
	assert.Equal(t, ".spec.replicas", v.Subresources.Scale.SpecReplicasPath)
	assert.Equal(t, ".status.replicas", v.Subresources.Scale.StatusReplicasPath)
	require.NotNil(t, v.Subresources.Scale.LabelSelectorPath)
	assert.Equal(t, ".spec.selector", *v.Subresources.Scale.LabelSelectorPath,
		"labelSelectorPath must point to .spec.selector so raw CRD works without a status reflector")

	var selectorColPath string
	for _, col := range v.AdditionalPrinterColumns {
		if col.Name == "Selector" {
			selectorColPath = col.JSONPath
		}
	}
	assert.Equal(t, ".spec.selector", selectorColPath)

	specProps := v.Schema.OpenAPIV3Schema.Properties["spec"].Properties
	require.NotNil(t, specProps["replicas"].Minimum)
	assert.InDelta(t, 0.0, *specProps["replicas"].Minimum, 0.001)

	rbacBytes, err := os.ReadFile(filepath.Join("..", "..", "config", "e2e", "scaletarget_rbac.yaml"))
	require.NoError(t, err)
	docs := strings.Split(string(rbacBytes), "\n---\n")
	require.Len(t, docs, 2)

	var role rbacv1.ClusterRole
	require.NoError(t, yaml.Unmarshal([]byte(docs[0]), &role))
	require.Len(t, role.Rules, 1)
	assert.Equal(t, []string{"testing.keda.sh"}, role.Rules[0].APIGroups)
	assert.Equal(t, []string{"scaletargets"}, role.Rules[0].Resources)
	assert.ElementsMatch(t, []string{"get", "list", "watch"}, role.Rules[0].Verbs)

	var binding rbacv1.ClusterRoleBinding
	require.NoError(t, yaml.Unmarshal([]byte(docs[1]), &binding))
	assert.Equal(t, "ClusterRole", binding.RoleRef.Kind)
	assert.Equal(t, role.Name, binding.RoleRef.Name)
	require.Len(t, binding.Subjects, 1)
	assert.Equal(t, "ServiceAccount", binding.Subjects[0].Kind)
	assert.Equal(t, "keda-operator", binding.Subjects[0].Name)
	assert.Equal(t, "keda", binding.Subjects[0].Namespace)
}
