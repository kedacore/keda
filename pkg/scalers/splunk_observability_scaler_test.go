package scalers

import (
	"context"
	"errors"
	"log"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/signalfx/signalflow-client-go/v2/signalflow"
	"github.com/signalfx/signalfx-go/idtool"
	v2 "k8s.io/api/autoscaling/v2"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

type parseSplunkObservabilityMetadataTestData struct {
	metadata   map[string]string
	authParams map[string]string
	isError    bool
}

type SplunkObservabilityMetricIdentifier struct {
	metadataTestData *parseSplunkObservabilityMetadataTestData
	triggerIndex     int
	metricName       string
}

var validSplunkObservabilityAuthParams = map[string]string{
	"accessToken": "my-super-secret-access-token",
	"realm":       "my-realm",
}

var invalidSplunkObservabilityAuthParams = map[string]string{
	"accessToken": "",
	"realm":       "my-realm",
}

var validSplunkObservabilityMetadata = map[string]string{
	"query":                 "data('demo.trans.latency').max().publish()",
	"duration":              "10",
	"targetValue":           "200.0",
	"queryAggregator":       "avg",
	"activationTargetValue": "1.1",
}

var testSplunkObservabilityMetadata = []parseSplunkObservabilityMetadataTestData{
	// Valid metadata and valid auth params, pass.
	{validSplunkObservabilityMetadata, validSplunkObservabilityAuthParams, false},
	// no params at all, fail
	{map[string]string{}, map[string]string{}, true},
	// No metadada but valid auth, fail.
	{map[string]string{}, validSplunkObservabilityAuthParams, true},
	// Valid metadada but no auth params, fail.
	{validSplunkObservabilityMetadata, map[string]string{}, true},
	// Missing 'query' field, fail
	{map[string]string{"duration": "10", "targetValue": "200.0", "queryAggregator": "avg", "activationTargetValue": "1.1"}, validSplunkObservabilityAuthParams, true},
	// Missing 'duration' field, fail
	{map[string]string{"query": "data('demo.trans.latency').max().publish()", "targetValue": "200.0", "queryAggregator": "avg", "activationTargetValue": "1.1"}, validSplunkObservabilityAuthParams, true},
	// Missing 'targetValue' field, fail
	{map[string]string{"query": "data('demo.trans.latency').max().publish()", "duration": "10", "queryAggregator": "avg", "activationTargetValue": "1.1"}, validSplunkObservabilityAuthParams, true},
	// Missing 'queryAggregator' field defaults to avg, pass
	{map[string]string{"query": "data('demo.trans.latency').max().publish()", "duration": "10", "targetValue": "200.0", "activationTargetValue": "1.1"}, validSplunkObservabilityAuthParams, false},
	// Missing 'activationTargetValue' field, fail
	{map[string]string{"query": "data('demo.trans.latency').max().publish()", "duration": "10", "targetValue": "200.0", "queryAggregator": "avg"}, validSplunkObservabilityAuthParams, true},
	// Unsupported 'queryAggregator' value, fail
	{map[string]string{"query": "data('demo.trans.latency').max().publish()", "duration": "10", "targetValue": "200.0", "queryAggregator": "median", "activationTargetValue": "1.1"}, validSplunkObservabilityAuthParams, true},
	// Empty 'accessToken' field
	{map[string]string{"query": "data('demo.trans.latency').max().publish()", "duration": "10", "targetValue": "200.0", "queryAggregator": "avg"}, invalidSplunkObservabilityAuthParams, true},
}

var SplunkObservabilityMetricIdentifiers = []SplunkObservabilityMetricIdentifier{
	{&testSplunkObservabilityMetadata[0], 0, "s0-signalfx"},
	{&testSplunkObservabilityMetadata[0], 1, "s1-signalfx"},
}

func TestSplunkObservabilityParseMetadata(t *testing.T) {
	for _, testData := range testSplunkObservabilityMetadata {
		_, err := parseSplunkObservabilityMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadata, AuthParams: testData.authParams})
		if err != nil && !testData.isError {
			t.Error("Expected success but got error", err)
		} else if testData.isError && err == nil {
			t.Error("Expected error but got success")
		}
	}
}

func TestSplunkObservabilityQueryAggregatorDefault(t *testing.T) {
	meta, err := parseSplunkObservabilityMetadata(&scalersconfig.ScalerConfig{
		TriggerMetadata: map[string]string{
			"query":                 "data('demo.trans.latency').max().publish()",
			"duration":              "10",
			"targetValue":           "200.0",
			"activationTargetValue": "1.1",
		},
		AuthParams: validSplunkObservabilityAuthParams,
	})
	if err != nil {
		t.Fatal("expected omitted queryAggregator to parse:", err)
	}
	if meta.QueryAggregator != "avg" {
		t.Errorf("expected default queryAggregator %q, got %q", "avg", meta.QueryAggregator)
	}
}

func TestSplunkObservabilityGetMetricSpecForScaling(t *testing.T) {
	for _, testData := range SplunkObservabilityMetricIdentifiers {
		ctx := context.Background()
		meta, err := parseSplunkObservabilityMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: testData.metadataTestData.metadata, AuthParams: validSplunkObservabilityAuthParams, TriggerIndex: testData.triggerIndex})
		if err != nil {
			t.Fatal("Could not parse Splunk Observability metadata:", err)
		}
		mockSplunkObservabilityScaler := splunkObservabilityScaler{
			metadata: meta,
		}

		metricSpec := mockSplunkObservabilityScaler.GetMetricSpecForScaling(ctx)
		metricName := metricSpec[0].External.Metric.Name
		if metricName != testData.metricName {
			t.Error("Wrong External metric source name:", metricName)
		}
	}
}

func TestSplunkObservabilityGetMetricSpecForScalingMetricType(t *testing.T) {
	testCases := []struct {
		name       string
		metricType v2.MetricTargetType
		expected   v2.MetricTargetType
		isError    bool
	}{
		{name: "omitted defaults to Value", metricType: "", expected: v2.ValueMetricType},
		{name: "AverageValue", metricType: v2.AverageValueMetricType, expected: v2.AverageValueMetricType},
		{name: "Value", metricType: v2.ValueMetricType, expected: v2.ValueMetricType},
		{name: "Utilization is rejected", metricType: v2.UtilizationMetricType, isError: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := parseSplunkObservabilityMetadata(&scalersconfig.ScalerConfig{
				TriggerMetadata: validSplunkObservabilityMetadata,
				AuthParams:      validSplunkObservabilityAuthParams,
				MetricType:      tc.metricType,
			})
			if tc.isError {
				if err == nil {
					t.Fatal("expected error but got success")
				}
				return
			}
			if err != nil {
				t.Fatal("Could not parse Splunk Observability metadata:", err)
			}

			scaler := splunkObservabilityScaler{metadata: meta}
			target := scaler.GetMetricSpecForScaling(context.Background())[0].External.Target

			if target.Type != tc.expected {
				t.Errorf("expected target type %q, got %q", tc.expected, target.Type)
			}
			if tc.expected == v2.AverageValueMetricType && (target.AverageValue == nil || target.Value != nil) {
				t.Errorf("expected only AverageValue to be set, got AverageValue=%v Value=%v", target.AverageValue, target.Value)
			}
			if tc.expected == v2.ValueMetricType && (target.Value == nil || target.AverageValue != nil) {
				t.Errorf("expected only Value to be set, got AverageValue=%v Value=%v", target.AverageValue, target.Value)
			}
		})
	}
}

func countSplunkO11ySignalflowGoroutines() int {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	count := 0
	for _, stack := range strings.Split(string(buf[:n]), "\n\n") {
		if strings.Contains(stack, "signalflow-client-go") {
			count++
		}
	}
	return count
}

const splunkO11yFakeProgram = "data('demo.trans.latency').max().publish()"

type splunkO11yLogRecorder struct {
	started chan struct{}
	once    sync.Once
}

func (r *splunkO11yLogRecorder) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "Executing SignalFlow program "+splunkO11yFakeProgram) {
		r.once.Do(func() { close(r.started) })
	}
	return len(p), nil
}

func newFakeSplunkO11yScalerWithBackend(t *testing.T, duration int) (*splunkObservabilityScaler, <-chan struct{}, func()) {
	t.Helper()

	fake := signalflow.NewRunningFakeBackend()
	client, err := fake.Client()
	if err != nil {
		fake.Stop()
		t.Fatal("could not create fake backend client:", err)
	}

	tsid := idtool.ID(1)
	fake.AddProgramTSIDs(splunkO11yFakeProgram, []idtool.ID{tsid})
	fake.SetTSIDFloatData(tsid, 42.0)

	scaler := &splunkObservabilityScaler{
		metadata: &splunkObservabilityMetadata{
			Query:           splunkO11yFakeProgram,
			Duration:        duration,
			QueryAggregator: "max",
		},
		apiClient: client,
		logger:    logr.Discard(),
	}

	recorder := &splunkO11yLogRecorder{started: make(chan struct{})}
	fake.SetLogger(log.New(recorder, "", 0))
	cleanup := func() {
		_ = scaler.Close(context.Background())
		fake.Stop()
	}
	return scaler, recorder.started, cleanup
}

// newFakeSplunkO11yScaler wires a scaler to a fake backend that streams indefinitely without closing.
func newFakeSplunkO11yScaler(t *testing.T, duration int) (*splunkObservabilityScaler, func()) {
	t.Helper()
	scaler, _, stop := newFakeSplunkO11yScalerWithBackend(t, duration)
	return scaler, stop
}

func waitForSplunkO11yJob(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("SignalFlow fake backend did not start the query")
	}
}

// Regression guard: a stuck stream must not block getQueryResult past the parent context deadline.
func TestSplunkObservabilityGetQueryResultReturnsOnParentContextCancel(t *testing.T) {
	scaler, started, stop := newFakeSplunkO11yScalerWithBackend(t, 3600)
	defer stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := scaler.getQueryResult(ctx)
		done <- err
	}()
	waitForSplunkO11yJob(t, started)

	start := time.Now()
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancelled query to return an error")
		}
		if elapsed := time.Since(start); elapsed >= splunkO11yDrainTimeout/2 {
			t.Fatalf("getQueryResult returned after %v, waited for timeout cleanup", elapsed)
		}
	case <-time.After(splunkO11yDrainTimeout):
		t.Fatal("getQueryResult did not return after parent context was cancelled; it is hanging")
	}
}

// newConnectedSplunkO11yScaler returns a scaler whose client has authenticated. The
// client's connect loop takes the client lock before dialing, so a test that locks the
// client any earlier can keep it from connecting. Execute then returns on its ctx
// instead of blocking on the lock.
func newConnectedSplunkO11yScaler(t *testing.T) *splunkObservabilityScaler {
	t.Helper()
	scaler, backend := newSplunkO11yLifecycleScaler(t, 3600, splunkO11yLifecycleConfig{})
	select {
	case <-backend.connected:
	case <-time.After(5 * time.Second):
		t.Fatal("SignalFlow client did not authenticate")
	}
	return scaler
}

// startStuckSplunkO11yQuery holds the SignalFlow client lock so Execute blocks inside
// the client, and returns once getQueryResult has given up waiting on it. The query
// stays in flight, keeping Close's teardown pending, until unlock is called.
// The client must already be connected; see newConnectedSplunkO11yScaler.
func startStuckSplunkO11yQuery(t *testing.T, scaler *splunkObservabilityScaler) (unlock func()) {
	t.Helper()

	client := scaler.apiClient
	client.Lock()
	var once sync.Once
	unlock = func() { once.Do(client.Unlock) }

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := scaler.getQueryResult(ctx)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			unlock()
			t.Fatal("expected stuck query to return an error")
		}
	case <-time.After(splunkO11yDrainTimeout):
		unlock()
		t.Fatal("getQueryResult did not return while Execute was stuck")
	}
	return unlock
}

func splunkO11yCloseDone(s *splunkObservabilityScaler) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeDone
}

func isSplunkO11yChanClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// splunkO11yClientClosed reports whether client.Close has run. The client exposes no
// such state, but it panics when closed twice, so only call this once teardown is
// expected to be complete: on a client that is still open it closes it.
func splunkO11yClientClosed(client *signalflow.Client) (closed bool) {
	defer func() { closed = recover() != nil }()
	client.Close()
	return false
}

// Regression guard for #8280: if Execute is stuck on the SignalFlow client lock,
// neither getQueryResult nor Close may block past their own bounds, and the client
// must still be closed once the stuck query is released.
func TestSplunkObservabilityStuckExecuteDoesNotHang(t *testing.T) {
	scaler := newConnectedSplunkO11yScaler(t)
	client := scaler.apiClient
	unlock := startStuckSplunkO11yQuery(t, scaler)
	defer unlock()

	start := time.Now()
	if err := scaler.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > splunkO11yCloseTimeout+time.Second {
		t.Fatalf("Close took %v with a stuck query", elapsed)
	}
	unlock()

	select {
	case <-splunkO11yCloseDone(scaler):
	case <-time.After(splunkO11yCloseTimeout):
		t.Fatal("background teardown did not finish after the client was unlocked")
	}
	if !splunkO11yClientClosed(client) {
		t.Fatal("expected the client to be closed once the stuck query was released")
	}
}

// The scale loop calls getQueryResult with a ctx that has no deadline. A stuck Execute
// must still give up after executeTimeout, and the query must stay in flight until
// Execute returns so Close does not tear the client down under it.
func TestSplunkObservabilityStuckExecuteTimesOutWithoutDeadline(t *testing.T) {
	scaler := newConnectedSplunkO11yScaler(t)
	const executeTimeout = 200 * time.Millisecond
	scaler.executeTimeout = executeTimeout

	client := scaler.apiClient
	client.Lock()
	var once sync.Once
	unlock := func() { once.Do(client.Unlock) }
	defer unlock()

	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := scaler.getQueryResult(context.Background())
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected an execute timeout error, got %v", err)
		}
		if elapsed := time.Since(start); elapsed < executeTimeout || elapsed > executeTimeout+time.Second {
			t.Fatalf("getQueryResult returned after %v, want about %v", elapsed, executeTimeout)
		}
	case <-time.After(executeTimeout + splunkO11yDrainTimeout):
		t.Fatal("getQueryResult did not return with a deadline-less ctx while Execute was stuck")
	}

	scaler.mu.Lock()
	active := len(scaler.activeQueries)
	scaler.mu.Unlock()
	if active != 1 {
		t.Fatalf("expected the timed-out query to stay in flight until Execute returns, got %d active", active)
	}

	unlock()
	if err := scaler.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !isSplunkO11yChanClosed(splunkO11yCloseDone(scaler)) {
		t.Fatal("Close did not finish after the stuck Execute was released")
	}
}

// A Close that times out must not publish completion while teardown is pending, and a
// repeated Close must wait on that same teardown instead of returning as if it were done.
func TestSplunkObservabilityCloseTimeoutDoesNotReportCompletionEarly(t *testing.T) {
	scaler := newConnectedSplunkO11yScaler(t)
	client := scaler.apiClient
	unlock := startStuckSplunkO11yQuery(t, scaler)
	defer unlock()

	const callerTimeout = 200 * time.Millisecond
	closeWithTimeout := func(name string) {
		t.Helper()
		// Start timing before the deadline is set, so a Close that returns exactly at the
		// deadline can never measure shorter than callerTimeout.
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), callerTimeout)
		defer cancel()
		if err := scaler.Close(ctx); err != nil {
			t.Fatalf("%s Close: %v", name, err)
		}
		// Close honors the caller's deadline, and returning sooner means it saw teardown as complete.
		if elapsed := time.Since(start); elapsed < callerTimeout || elapsed > callerTimeout+time.Second {
			t.Fatalf("%s Close took %v, want about %v while teardown is pending", name, elapsed, callerTimeout)
		}
		if isSplunkO11yChanClosed(splunkO11yCloseDone(scaler)) {
			t.Fatalf("%s Close published completion while a query was still in flight", name)
		}
	}
	closeWithTimeout("first")
	closeWithTimeout("repeated")

	unlock()
	if err := scaler.Close(context.Background()); err != nil {
		t.Fatalf("final Close: %v", err)
	}
	if !isSplunkO11yChanClosed(splunkO11yCloseDone(scaler)) {
		t.Fatal("Close timed out after the stuck query was released")
	}
	if !splunkO11yClientClosed(client) {
		t.Fatal("Close reported completion before the client was closed")
	}
}

// Every concurrent Close caller must return only after the client is torn down.
func TestSplunkObservabilityConcurrentCloseWaitsForTeardown(t *testing.T) {
	scaler := newConnectedSplunkO11yScaler(t)
	client := scaler.apiClient
	unlock := startStuckSplunkO11yQuery(t, scaler)
	defer unlock()

	const callers = 4
	completed := make(chan bool, callers)
	for range callers {
		go func() {
			_ = scaler.Close(context.Background())
			completed <- isSplunkO11yChanClosed(splunkO11yCloseDone(scaler))
		}()
	}
	time.AfterFunc(100*time.Millisecond, unlock)

	for range callers {
		select {
		case ok := <-completed:
			if !ok {
				t.Fatal("a Close caller returned before teardown finished")
			}
		case <-time.After(splunkO11yCloseTimeout + time.Second):
			t.Fatal("Close did not return within its bound")
		}
	}
	if !splunkO11yClientClosed(client) {
		t.Fatal("expected the client to be closed after all Close callers returned")
	}
}

func TestSplunkObservabilityCloseCancelsActiveQuery(t *testing.T) {
	scaler, started, stop := newFakeSplunkO11yScalerWithBackend(t, 3600)
	defer stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queryDone := make(chan error, 1)
	go func() {
		_, err := scaler.getQueryResult(ctx)
		queryDone <- err
	}()
	waitForSplunkO11yJob(t, started)

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- scaler.Close(context.Background())
	}()

	select {
	case err := <-queryDone:
		if err == nil {
			t.Fatal("expected Close to cancel the active query")
		}
	case <-time.After(time.Second):
		cancel()
		select {
		case err := <-queryDone:
			_ = err
		case <-time.After(splunkO11yDrainTimeout):
		}
		t.Fatal("Close did not cancel the active query")
	}

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not wait for query cleanup")
	}
}

func TestSplunkObservabilityCloseReapsClientGoroutines(t *testing.T) {
	before := countSplunkO11ySignalflowGoroutines()

	scaler, stop := newFakeSplunkO11yScaler(t, 2)
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := scaler.getQueryResult(ctx); err != nil {
		t.Fatalf("getQueryResult: %v", err)
	}
	if during := countSplunkO11ySignalflowGoroutines(); during <= before {
		t.Fatal("expected signalflow goroutines while the client is open")
	}

	if err := scaler.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var after int
	for {
		after = countSplunkO11ySignalflowGoroutines()
		if after <= before || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if after > before {
		t.Fatalf("expected no leftover signalflow goroutines after Close, got %d (baseline %d)", after-before, before)
	}
}

func TestSplunkObservabilityGetQueryResultAfterClose(t *testing.T) {
	scaler, stop := newFakeSplunkO11yScaler(t, 1)
	defer stop()

	if err := scaler.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := scaler.getQueryResult(ctx)
	if err == nil {
		t.Fatal("expected error from getQueryResult after Close")
	}
	if !strings.Contains(err.Error(), "splunk observability scaler is closed") {
		t.Fatalf("expected closed error, got %v", err)
	}
}

func TestSplunkObservabilityCloseIsIdempotent(t *testing.T) {
	scaler, stop := newFakeSplunkO11yScaler(t, 1)
	defer stop()

	if err := scaler.Close(context.Background()); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := scaler.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestSplunkObservabilityReconnectsAfterWebsocketDrop(t *testing.T) {
	baseline := countSplunkO11yBufferGoroutines()
	scaler, backend := newSplunkO11yLifecycleScaler(t, 3600, splunkO11yLifecycleConfig{})
	client := scaler.apiClient
	select {
	case <-backend.connected:
	case <-time.After(5 * time.Second):
		t.Fatal("SignalFlow client did not authenticate")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if value, err := scaler.getQueryResult(ctx); err != nil || value != 42 {
		t.Fatalf("healthy poll: got value %v, error %v", value, err)
	}

	backend.closeExistingConnections()

	reconnectCtx, reconnectCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer reconnectCancel()
	// Observe automatic reauthentication before querying again; repeated Execute
	// requests must not be responsible for reconnecting the client.
	select {
	case <-backend.connected:
	case <-reconnectCtx.Done():
		t.Fatal("SignalFlow client did not reconnect within 20s")
	}
	if value, err := scaler.getQueryResult(reconnectCtx); err != nil || value != 42 {
		t.Fatalf("poll after reconnect: got value %v, error %v", value, err)
	}
	if scaler.apiClient != client {
		t.Fatal("reconnection replaced the SignalFlow client")
	}
	assertSplunkO11yBuffersReaped(t, baseline)
}

func TestSplunkObservabilityRollup(t *testing.T) {
	tests := []struct {
		name       string
		aggregator string
		maxValue   float64
		minValue   float64
		valueSum   float64
		valueCount int
		latest     float64
		want       float64
		wantErr    bool
	}{
		{name: "max", aggregator: "max", maxValue: 30, minValue: 10, valueSum: 60, valueCount: 3, latest: 30, want: 30},
		{name: "min", aggregator: "min", maxValue: 30, minValue: 10, valueSum: 60, valueCount: 3, latest: 30, want: 10},
		{name: "avg", aggregator: "avg", maxValue: 30, minValue: 10, valueSum: 60, valueCount: 3, latest: 30, want: 20},
		{name: "sum", aggregator: "sum", maxValue: 30, minValue: 10, valueSum: 60, valueCount: 3, latest: 30, want: 60},
		{name: "count", aggregator: "count", maxValue: 30, minValue: 10, valueSum: 60, valueCount: 3, latest: 30, want: 3},
		{name: "latest", aggregator: "latest", maxValue: 30, minValue: 10, valueSum: 60, valueCount: 3, latest: 25, want: 25},
		{name: "single series empty aggregator", aggregator: "", maxValue: 42, minValue: 42, valueSum: 42, valueCount: 1, latest: 42, wantErr: true},
		{name: "multi series empty aggregator", aggregator: "", maxValue: 30, minValue: 10, valueSum: 60, valueCount: 3, latest: 30, wantErr: true},
		{name: "invalid", aggregator: "median", maxValue: 30, minValue: 10, valueSum: 60, valueCount: 3, latest: 30, wantErr: true},
		{name: "no data", aggregator: "max", valueCount: 0, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := splunkObservabilityRollup(tt.aggregator, tt.maxValue, tt.minValue, tt.valueSum, tt.valueCount, tt.latest)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %v want %v", got, tt.want)
			}
		})
	}
}
