package scalers

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/signalfx/signalflow-client-go/v2/signalflow"
	"github.com/signalfx/signalflow-client-go/v2/signalflow/messages"
	v2 "k8s.io/api/autoscaling/v2"
	"k8s.io/metrics/pkg/apis/external_metrics"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	kedautil "github.com/kedacore/keda/v2/pkg/util"
)

// splunkO11yStreamMargin bounds the stream read beyond the configured Duration.
const splunkO11yStreamMargin = 10 * time.Second

// splunkO11yDrainTimeout is a short best-effort budget for draining after Stop.
const splunkO11yDrainTimeout = 2 * time.Second

// splunkO11yExecuteTimeout bounds how long a query waits for Execute to start the computation.
// The scale loop's ctx usually has no deadline, so without it a stuck Execute would block forever.
const splunkO11yExecuteTimeout = 10 * time.Second

// splunkO11yCloseTimeout bounds how long Close waits for in-flight queries to finish cleanup.
const splunkO11yCloseTimeout = 2 * splunkO11yDrainTimeout

type splunkObservabilityMetadata struct {
	TriggerIndex int
	MetricType   v2.MetricTargetType

	AccessToken           string  `keda:"name=accessToken,           order=authParams"`
	Realm                 string  `keda:"name=realm,                 order=authParams"`
	Query                 string  `keda:"name=query,                 order=triggerMetadata"`
	Duration              int     `keda:"name=duration,              order=triggerMetadata"`
	TargetValue           float64 `keda:"name=targetValue,   	     order=triggerMetadata"`
	QueryAggregator       string  `keda:"name=queryAggregator,       order=triggerMetadata, enum=min;max;avg;sum;count;latest, default=avg"`
	ActivationTargetValue float64 `keda:"name=activationTargetValue, order=triggerMetadata"`
}

type splunkObservabilityScaler struct {
	metadata      *splunkObservabilityMetadata
	apiClient     *signalflow.Client
	logger        logr.Logger
	mu            sync.Mutex
	closed        bool
	nextQueryID   uint64
	activeQueries map[uint64]context.CancelFunc
	inFlight      sync.WaitGroup
	closeDone     chan struct{}

	// executeTimeout overrides splunkO11yExecuteTimeout when set; tests use it to stay fast.
	executeTimeout time.Duration
}

func parseSplunkObservabilityMetadata(config *scalersconfig.ScalerConfig) (*splunkObservabilityMetadata, error) {
	meta := &splunkObservabilityMetadata{}
	meta.TriggerIndex = config.TriggerIndex

	if err := config.TypedConfig(meta); err != nil {
		return nil, fmt.Errorf("error parsing splunk observability metadata: %w", err)
	}

	// Value preserves this scaler's historical default; other scalers default to AverageValue.
	meta.MetricType = v2.ValueMetricType
	if config.MetricType != "" {
		metricType, err := GetMetricTargetType(config)
		if err != nil {
			return nil, fmt.Errorf("error getting scaler metric type: %w", err)
		}
		meta.MetricType = metricType
	}

	return meta, nil
}

func newSplunkO11yConnection(meta *splunkObservabilityMetadata, logger logr.Logger) (*signalflow.Client, error) {
	apiClient, err := signalflow.NewClient(
		signalflow.StreamURLForRealm(meta.Realm),
		signalflow.AccessToken(meta.AccessToken),
		signalflow.OnError(func(err error) {
			logger.Error(err, "error in SignalFlow client")
		}))
	if err != nil {
		return nil, fmt.Errorf("error creating SignalFlow client: %w", err)
	}

	return apiClient, nil
}

func NewSplunkObservabilityScaler(config *scalersconfig.ScalerConfig) (Scaler, error) {
	logger := InitializeLogger(config, "splunk_observability_scaler")

	meta, err := parseSplunkObservabilityMetadata(config)
	if err != nil {
		return nil, fmt.Errorf("error parsing Splunk metadata: %w", err)
	}

	apiClient, err := newSplunkO11yConnection(meta, logger)
	if err != nil {
		return nil, fmt.Errorf("error establishing Splunk Observability Cloud connection: %w", err)
	}

	return &splunkObservabilityScaler{
		metadata:  meta,
		apiClient: apiClient,
		logger:    logger,
	}, nil
}

// stopAndDrain stops the computation and reads all of its output channels until
// they close or a short grace period elapses. The SignalFlow client buffers each
// output independently, so leaving even an unused channel unread retains its
// forwarding goroutine. A processing error is returned after cleanup completes.
func (s *splunkObservabilityScaler) stopAndDrain(comp *signalflow.Computation, process func(*messages.DataMessage) error) error {
	stopCtx, cancel := context.WithTimeout(context.Background(), splunkO11yDrainTimeout)
	defer cancel()

	if err := comp.Stop(stopCtx); err != nil {
		s.logger.V(1).Info("Failed to stop SignalFlow computation", "error", err)
	}

	dataCh := comp.Data()
	infoCh := comp.Info()
	eventsCh := comp.Events()
	expirationsCh := comp.Expirations()
	var processErr error
	for dataCh != nil || infoCh != nil || eventsCh != nil || expirationsCh != nil {
		// Give the deadline priority so a backend that keeps sending cannot extend the grace budget.
		select {
		case <-stopCtx.Done():
			s.logger.V(1).Info("Gave up draining SignalFlow output channels after stop")
			return processErr
		default:
		}

		select {
		case msg, ok := <-dataCh:
			if !ok {
				dataCh = nil
				continue
			}
			if process != nil {
				if err := process(msg); err != nil {
					processErr = err
					process = nil
				}
			}
		case _, ok := <-infoCh:
			if !ok {
				infoCh = nil
			}
		case _, ok := <-eventsCh:
			if !ok {
				eventsCh = nil
			}
		case _, ok := <-expirationsCh:
			if !ok {
				expirationsCh = nil
			}
		case <-stopCtx.Done():
			s.logger.V(1).Info("Gave up draining SignalFlow output channels after stop")
			return processErr
		}
	}
	return processErr
}

func (s *splunkObservabilityScaler) startQuery(ctx context.Context) (*signalflow.Client, context.Context, func(), error) {
	queryCtx, cancel := context.WithCancel(ctx)

	s.mu.Lock()
	if s.closed || s.apiClient == nil {
		s.mu.Unlock()
		cancel()
		return nil, nil, nil, fmt.Errorf("splunk observability scaler is closed")
	}

	queryID := s.nextQueryID
	s.nextQueryID++
	if s.activeQueries == nil {
		s.activeQueries = make(map[uint64]context.CancelFunc)
	}
	s.activeQueries[queryID] = cancel
	s.inFlight.Add(1)
	apiClient := s.apiClient
	s.mu.Unlock()

	finishQuery := func() {
		s.mu.Lock()
		delete(s.activeQueries, queryID)
		s.mu.Unlock()
		cancel()
		s.inFlight.Done()
	}

	return apiClient, queryCtx, finishQuery, nil
}

func (s *splunkObservabilityScaler) getQueryResult(ctx context.Context) (float64, error) {
	apiClient, queryCtx, finishQuery, err := s.startQuery(ctx)
	if err != nil {
		return -1, err
	}
	cleanupStarted := false
	defer func() {
		if !cleanupStarted {
			finishQuery()
		}
	}()

	// Execute can block on the SignalFlow client's internal lock without observing
	// its ctx, so run it separately and stop waiting once the query is cancelled or
	// Execute takes too long. The ctx only covers sending the request, so the
	// computation itself is unaffected when executeCtx is cancelled after it starts.
	executeTimeout := s.executeTimeout
	if executeTimeout <= 0 {
		executeTimeout = splunkO11yExecuteTimeout
	}
	executeCtx, cancelExecute := context.WithTimeout(queryCtx, executeTimeout)
	defer cancelExecute()
	type executeResult struct {
		comp *signalflow.Computation
		err  error
	}
	executeCh := make(chan executeResult, 1)
	go func() {
		comp, err := apiClient.Execute(executeCtx, &signalflow.ExecuteRequest{
			Program: s.metadata.Query,
		})
		executeCh <- executeResult{comp, err}
	}()

	var comp *signalflow.Computation
	select {
	case res := <-executeCh:
		if res.err != nil {
			return -1, fmt.Errorf("could not execute signalflow query: %w", res.err)
		}
		comp = res.comp
	case <-executeCtx.Done():
		// Keep the query in flight until Execute returns so Close does not tear the client down under it.
		cleanupStarted = true
		go func() {
			if res := <-executeCh; res.comp != nil {
				_ = s.stopAndDrain(res.comp, nil)
			}
			finishQuery()
		}()
		if err := queryCtx.Err(); err != nil {
			return -1, fmt.Errorf("splunk observability query ended before execute returned: %w", err)
		}
		return -1, fmt.Errorf("splunk observability execute did not return within %v: %w", executeTimeout, executeCtx.Err())
	}

	s.logger.V(1).Info("Started MTS stream.")

	streamDuration := time.Duration(s.metadata.Duration) * time.Second
	// Hard deadline beyond the Duration window so a non-responsive backend cannot block forever.
	streamCtx, cancel := context.WithTimeout(queryCtx, streamDuration+splunkO11yStreamMargin)
	defer cancel()

	stopTimer := time.NewTimer(streamDuration)
	defer stopTimer.Stop()

	maxValue := math.Inf(-1)
	minValue := math.Inf(1)
	valueSum := 0.0
	valueCount := 0
	latestValue := 0.0

	process := func(msg *messages.DataMessage) error {
		if len(msg.Payloads) == 0 {
			s.logger.V(1).Info("No data retrieved.")
			return nil
		}
		for _, pl := range msg.Payloads {
			value, ok := pl.Value().(float64)
			if !ok {
				return fmt.Errorf("could not convert Splunk Observability metric value to float64")
			}
			s.logger.V(1).Info(fmt.Sprintf("Encountering value %.4f\n", value))
			maxValue = math.Max(maxValue, value)
			minValue = math.Min(minValue, value)
			valueSum += value
			valueCount++
			latestValue = value
		}
		return nil
	}

	s.logger.V(1).Info("Now iterating over results.")

	dataCh := comp.Data()
	infoCh := comp.Info()
	eventsCh := comp.Events()
	expirationsCh := comp.Expirations()

	// timedOut handles the hard-deadline path: stop, drain, and return the timeout error.
	timedOut := func() (float64, error) {
		s.logger.V(1).Info("Context done before stream completed; stopping computation.")
		cleanupStarted = true
		go func() {
			_ = s.stopAndDrain(comp, nil)
			finishQuery()
		}()
		return -1, fmt.Errorf("splunk observability query ended before stream completed: %w", streamCtx.Err())
	}

loop:
	for dataCh != nil || infoCh != nil || eventsCh != nil || expirationsCh != nil {
		// Give the hard deadline priority: select has no fairness, so a continuously
		// ready dataCh could otherwise starve the streamCtx.Done() case.
		select {
		case <-streamCtx.Done():
			return timedOut()
		default:
		}

		select {
		case <-streamCtx.Done():
			return timedOut()
		case <-stopTimer.C:
			s.logger.V(1).Info("Stopping MTS stream after duration.")
			// Stop, but keep processing any remaining buffered messages for this window.
			if err := s.stopAndDrain(comp, process); err != nil {
				return -1, err
			}
			break loop
		case msg, ok := <-dataCh:
			if !ok {
				dataCh = nil
				continue
			}
			if err := process(msg); err != nil {
				_ = s.stopAndDrain(comp, nil)
				return -1, err
			}
		case _, ok := <-infoCh:
			if !ok {
				infoCh = nil
			}
		case _, ok := <-eventsCh:
			if !ok {
				eventsCh = nil
			}
		case _, ok := <-expirationsCh:
			if !ok {
				expirationsCh = nil
			}
		}
	}

	result, err := splunkObservabilityRollup(s.metadata.QueryAggregator, maxValue, minValue, valueSum, valueCount, latestValue)
	if err != nil {
		return result, err
	}
	s.logger.V(1).Info(fmt.Sprintf("Returning %s value: %.4f\n", s.metadata.QueryAggregator, result))
	return result, nil
}

func splunkObservabilityRollup(aggregator string, maxValue, minValue, valueSum float64, valueCount int, latestValue float64) (float64, error) {
	if valueCount == 0 {
		return 0, fmt.Errorf("query returned no data points")
	}
	if valueCount > 1 && aggregator == "" {
		return 0, fmt.Errorf("query returned more than 1 series; modify the query to return only 1 series or add a queryAggregator")
	}
	switch aggregator {
	case "max":
		return maxValue, nil
	case "min":
		return minValue, nil
	case "avg":
		return valueSum / float64(valueCount), nil
	case "sum":
		return valueSum, nil
	case "count":
		return float64(valueCount), nil
	case "latest":
		return latestValue, nil
	default:
		return 0, fmt.Errorf("invalid queryAggregator: %q", aggregator)
	}
}

func (s *splunkObservabilityScaler) GetMetricsAndActivity(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
	num, err := s.getQueryResult(ctx)

	if err != nil {
		s.logger.Error(err, "error getting metrics from Splunk Observability Cloud.")
		return []external_metrics.ExternalMetricValue{}, false, fmt.Errorf("error getting metrics from Splunk Observability Cloud: %w", err)
	}
	metric := GenerateMetricInMili(metricName, num)

	return []external_metrics.ExternalMetricValue{metric}, num > s.metadata.ActivationTargetValue, nil
}

func (s *splunkObservabilityScaler) GetMetricSpecForScaling(context.Context) []v2.MetricSpec {
	metricName := kedautil.NormalizeString("signalfx")
	externalMetric := &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{
			Name: GenerateMetricNameWithIndex(s.metadata.TriggerIndex, metricName),
		},
		Target: GetMetricTargetMili(s.metadata.MetricType, s.metadata.TargetValue),
	}
	metricSpec := v2.MetricSpec{
		External: externalMetric, Type: externalMetricType,
	}
	return []v2.MetricSpec{metricSpec}
}

func (s *splunkObservabilityScaler) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		done := s.closeDone
		s.mu.Unlock()
		if done != nil {
			s.waitForClose(ctx, done)
		}
		return nil
	}
	s.closed = true
	s.closeDone = make(chan struct{})
	done := s.closeDone
	apiClient := s.apiClient
	s.apiClient = nil
	cancels := make([]context.CancelFunc, 0, len(s.activeQueries))
	for _, cancel := range s.activeQueries {
		cancels = append(cancels, cancel)
	}
	s.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	// Close the client only after in-flight queries finish, since using it after
	// Close panics. Wait for them in the background so a query stuck inside the
	// SignalFlow client cannot block Close indefinitely. done is closed only once
	// the client is closed, so no Close caller can observe completion early.
	go func() {
		s.inFlight.Wait()
		if apiClient != nil {
			apiClient.Close()
		}
		close(done)
	}()

	s.waitForClose(ctx, done)
	return nil
}

// waitForClose waits for teardown to finish, bounded by ctx and splunkO11yCloseTimeout.
func (s *splunkObservabilityScaler) waitForClose(ctx context.Context, done <-chan struct{}) {
	waitCtx, cancel := context.WithTimeout(ctx, splunkO11yCloseTimeout)
	defer cancel()
	select {
	case <-done:
	case <-waitCtx.Done():
		s.logger.Info("Timed out waiting for in-flight Splunk Observability queries; client will be closed once they finish")
	}
}
