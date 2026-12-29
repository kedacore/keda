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
	"bytes"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	prommodel "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

const bytesPerMiB = 1024 * 1024

// LatencySummary holds millisecond latency percentiles across N targets.
type LatencySummary struct {
	Count  int     `json:"count"`
	MinMs  float64 `json:"minMs"`
	P50Ms  float64 `json:"p50Ms"`
	P95Ms  float64 `json:"p95Ms"`
	P99Ms  float64 `json:"p99Ms"`
	MaxMs  float64 `json:"maxMs"`
	MeanMs float64 `json:"meanMs"`
}

// ComponentMetrics captures a point-in-time Prometheus snapshot from a KEDA control-plane pod.
type ComponentMetrics struct {
	SampledAt               time.Time
	ProcessStartTimeSeconds float64
	RSSBytes                float64
	GoAllocBytes            float64
	CPUTimeSeconds          float64
	RestRequestsTotal       float64
	WorkqueueAdds           float64
	WorkqueueDepth          float64
}

// ComponentDelta summarizes resource usage and request rates between two snapshots.
type ComponentDelta struct {
	PeakRSSMiB         float64 `json:"peakRssMiB"`
	PeakGoAllocMiB     float64 `json:"peakGoAllocMiB"`
	CPUDeltaSeconds    float64 `json:"cpuDeltaSeconds"`
	APICallsDelta      float64 `json:"apiCallsDelta"`
	APICallsPerSec     float64 `json:"apiCallsPerSec"`
	WorkqueueAddsDelta float64 `json:"workqueueAddsDelta"`
	MaxWorkqueueDepth  float64 `json:"maxWorkqueueDepth"`
}

// Report is the structured summary emitted at the end of TestScaleTargetBenchmark.
type Report struct {
	ScaledObjects        int                       `json:"scaledObjects"`
	TargetReplicas       int64                     `json:"targetReplicas"`
	TotalDesiredReplicas int64                     `json:"totalDesiredReplicas"`
	TargetPodsScheduled  int                       `json:"targetPodsScheduled"`
	PollingIntervalSec   int                       `json:"pollingIntervalSec"`
	CooldownPeriodSec    int                       `json:"cooldownPeriodSec"`
	HoldDurationSec      float64                   `json:"holdDurationSec"`
	CreateDurationMs     float64                   `json:"createDurationMs"`
	CreateObjectsPerSec  float64                   `json:"createObjectsPerSec"`
	HPAReadyDurationMs   float64                   `json:"hpaReadyDurationMs"`
	ScaleOutLatency      LatencySummary            `json:"scaleOutLatency"`
	ScaleInLatency       LatencySummary            `json:"scaleInLatency"`
	DeleteDrainMs        float64                   `json:"deleteDrainMs"`
	Components           map[string]ComponentDelta `json:"components,omitempty"`
}

// SummarizeLatencies computes min/p50/p95/p99/max/mean in milliseconds without mutating samples.
func SummarizeLatencies(samples []time.Duration) LatencySummary {
	n := len(samples)
	if n == 0 {
		return LatencySummary{}
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)

	var totalMs float64
	for _, d := range sorted {
		totalMs += durationMs(d)
	}

	return LatencySummary{
		Count:  n,
		MinMs:  durationMs(sorted[0]),
		P50Ms:  percentileMs(sorted, 0.50),
		P95Ms:  percentileMs(sorted, 0.95),
		P99Ms:  percentileMs(sorted, 0.99),
		MaxMs:  durationMs(sorted[n-1]),
		MeanMs: round2(totalMs / float64(n)),
	}
}

func percentileMs(sorted []time.Duration, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(q*float64(len(sorted)))) - 1
	idx = max(0, min(len(sorted)-1, idx))
	return durationMs(sorted[idx])
}

func durationMs(d time.Duration) float64 {
	return round2(float64(d) / float64(time.Millisecond))
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// ParseComponentMetrics parses Prometheus text-format exposition bytes into a ComponentMetrics snapshot.
func ParseComponentMetrics(raw []byte) (ComponentMetrics, error) {
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if !strings.HasSuffix(normalized, "\n") {
		normalized += "\n"
	}

	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(normalized))
	if err != nil {
		return ComponentMetrics{}, fmt.Errorf("parse prometheus metrics: %w", err)
	}

	return ComponentMetrics{
		ProcessStartTimeSeconds: sumFamilyValues(families["process_start_time_seconds"]),
		RSSBytes:                sumFamilyValues(families["process_resident_memory_bytes"]),
		GoAllocBytes:            sumFamilyValues(families["go_memstats_alloc_bytes"]),
		CPUTimeSeconds:          sumFamilyValues(families["process_cpu_seconds_total"]),
		RestRequestsTotal:       sumFamilyValues(families["rest_client_requests_total"]),
		WorkqueueAdds:           sumFamilyValues(families["workqueue_adds_total"]),
		WorkqueueDepth:          sumFamilyValues(families["workqueue_depth"]),
	}, nil
}

func sumFamilyValues(fam *prommodel.MetricFamily) float64 {
	if fam == nil {
		return 0
	}
	var sum float64
	for _, m := range fam.GetMetric() {
		switch fam.GetType() {
		case prommodel.MetricType_COUNTER:
			sum += m.GetCounter().GetValue()
		case prommodel.MetricType_GAUGE:
			sum += m.GetGauge().GetValue()
		case prommodel.MetricType_UNTYPED:
			sum += m.GetUntyped().GetValue()
		}
	}
	return sum
}

// ComputeComponentDelta calculates resource peaks and counter rates across a component's sampling window.
// It returns false when process identity changed or any cumulative counter decreased across the window.
func ComputeComponentDelta(before, after ComponentMetrics) (ComponentDelta, bool) {
	if before.ProcessStartTimeSeconds != after.ProcessStartTimeSeconds ||
		after.CPUTimeSeconds < before.CPUTimeSeconds ||
		after.RestRequestsTotal < before.RestRequestsTotal ||
		after.WorkqueueAdds < before.WorkqueueAdds {
		return ComponentDelta{}, false
	}

	apiDelta := after.RestRequestsTotal - before.RestRequestsTotal
	var apiPerSec float64
	if !before.SampledAt.IsZero() && after.SampledAt.After(before.SampledAt) {
		apiPerSec = round2(apiDelta / after.SampledAt.Sub(before.SampledAt).Seconds())
	}

	return ComponentDelta{
		PeakRSSMiB:         round2(max(before.RSSBytes, after.RSSBytes) / bytesPerMiB),
		PeakGoAllocMiB:     round2(max(before.GoAllocBytes, after.GoAllocBytes) / bytesPerMiB),
		CPUDeltaSeconds:    round2(after.CPUTimeSeconds - before.CPUTimeSeconds),
		APICallsDelta:      round2(apiDelta),
		APICallsPerSec:     apiPerSec,
		WorkqueueAddsDelta: round2(after.WorkqueueAdds - before.WorkqueueAdds),
		MaxWorkqueueDepth:  round2(max(before.WorkqueueDepth, after.WorkqueueDepth)),
	}, true
}

// FormatTable renders a human-readable summary of the benchmark run.
func (r Report) FormatTable() string {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "=== ScaleTarget Control-Plane Benchmark (%d ScaledObjects, target=%d replicas) ===\n",
		r.ScaledObjects, r.TargetReplicas)
	fmt.Fprintf(&buf, "Create %d pairs:      %.2f ms (%.2f pairs/s)\n",
		r.ScaledObjects, r.CreateDurationMs, r.CreateObjectsPerSec)
	fmt.Fprintf(&buf, "HPA readiness:        %.2f ms\n", r.HPAReadyDurationMs)
	fmt.Fprintf(&buf, "Scale-out (0 -> %d):   min=%.2fms p50=%.2fms p95=%.2fms p99=%.2fms max=%.2fms mean=%.2fms\n",
		r.TargetReplicas,
		r.ScaleOutLatency.MinMs, r.ScaleOutLatency.P50Ms, r.ScaleOutLatency.P95Ms,
		r.ScaleOutLatency.P99Ms, r.ScaleOutLatency.MaxMs, r.ScaleOutLatency.MeanMs)
	fmt.Fprintf(&buf, "Peak target state:    %d desired replicas across %d ScaleTargets (%d target pods scheduled)\n",
		r.TotalDesiredReplicas, r.ScaledObjects, r.TargetPodsScheduled)
	fmt.Fprintf(&buf, "Scale-in  (%d -> 0):   min=%.2fms p50=%.2fms p95=%.2fms p99=%.2fms max=%.2fms mean=%.2fms\n",
		r.TargetReplicas,
		r.ScaleInLatency.MinMs, r.ScaleInLatency.P50Ms, r.ScaleInLatency.P95Ms,
		r.ScaleInLatency.P99Ms, r.ScaleInLatency.MaxMs, r.ScaleInLatency.MeanMs)
	fmt.Fprintf(&buf, "Delete & drain:       %.2f ms\n", r.DeleteDrainMs)

	if len(r.Components) > 0 {
		fmt.Fprintf(&buf, "--- Control-Plane Steady-State Window (%.1fs) ---\n", r.HoldDurationSec)
		names := make([]string, 0, len(r.Components))
		for name := range r.Components {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			c := r.Components[name]
			fmt.Fprintf(&buf, "%-26s RSS=%.2fMiB GoAlloc=%.2fMiB CPU=%.2fs APICalls=%.0f (%.2f/s) WQAdds=%.0f WQMaxDepth=%.0f\n",
				name, c.PeakRSSMiB, c.PeakGoAllocMiB, c.CPUDeltaSeconds,
				c.APICallsDelta, c.APICallsPerSec, c.WorkqueueAddsDelta, c.MaxWorkqueueDepth)
		}
	}
	return buf.String()
}
