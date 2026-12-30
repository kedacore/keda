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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/expr-lang/expr"
	"github.com/go-logr/logr"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	v2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/metrics/pkg/apis/external_metrics"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/eventreason"
	"github.com/kedacore/keda/v2/pkg/metricscollector"
	"github.com/kedacore/keda/v2/pkg/mock/mock_client"
	mock_scalers "github.com/kedacore/keda/v2/pkg/mock/mock_scaler"
	"github.com/kedacore/keda/v2/pkg/mock/mock_scaling/mock_executor"
	"github.com/kedacore/keda/v2/pkg/scalers"
	"github.com/kedacore/keda/v2/pkg/scalers/authentication"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	"github.com/kedacore/keda/v2/pkg/scaling/cache"
	"github.com/kedacore/keda/v2/pkg/scaling/cache/metricscache"
	"github.com/kedacore/keda/v2/pkg/scaling/executor"
)

const testNamespaceGlobal = "testNamespace"
const compositeMetricNameGlobal = "composite-metric"
const testNameGlobal = "testName"

var promMetricsCollectorOnce sync.Once

func TestGetScaledObjectMetrics_DirectCall(t *testing.T) {
	scaledObjectName := testNameGlobal
	scaledObjectNamespace := testNamespaceGlobal
	metricName := "test-metric-name"
	longPollingInterval := int32(300)

	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(1)
	mockClient := mock_client.NewMockClient(ctrl)
	mockExecutor := mock_executor.NewMockScaleExecutor(ctrl)

	metricsSpecs := []v2.MetricSpec{createMetricSpec(10, metricName)}
	metricValue := scalers.GenerateMetricInMili(metricName, float64(10))

	metricsRecord := map[string]metricscache.MetricsRecord{}
	metricsRecord[metricName] = metricscache.MetricsRecord{
		IsMetricActive: true,
		Metric:         []external_metrics.ExternalMetricValue{metricValue},
		ScalerError:    nil,
	}

	scaler := mock_scalers.NewMockScaler(ctrl)
	// we are going to query metrics directly
	scalerConfig := scalersconfig.ScalerConfig{TriggerUseCachedMetrics: false}
	factory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler, &scalerConfig, nil
	}

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      scaledObjectName,
			Namespace: scaledObjectNamespace,
		},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{
				Name: "test",
			},
			PollingInterval: &longPollingInterval,
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ScaleTargetGVKR: &kedav1alpha1.GroupVersionKindResource{
				Group: "apps",
				Kind:  "Deployment",
			},
		},
	}

	scalerCache := cache.ScalersCache{
		ScaledObject: &scaledObject,
		Scalers: []cache.ScalerBuilder{{
			Scaler:       scaler,
			ScalerConfig: scalerConfig,
			Factory:      factory,
		}},
		Recorder: recorder,
	}

	caches := map[string]*cache.ScalersCache{}
	caches[scaledObject.GenerateIdentifier()] = &scalerCache

	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		scaleExecutor:            mockExecutor,
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs)
	scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{metricValue}, true, nil)
	mockExecutor.EXPECT().RequestScale(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
	expectHandleResult(mockClient)
	sh.checkScalers(context.TODO(), &scaledObject, &sync.RWMutex{})

	expectNoStatusPatch(ctrl)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs)
	// hitting directly GetMetricsAndActivity()
	scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{metricValue}, true, nil)
	metrics, err := sh.GetScaledObjectMetrics(context.TODO(), scaledObjectName, scaledObjectNamespace, metricName)
	assert.NotNil(t, metrics)
	assert.Nil(t, err)

	scaler.EXPECT().Close(gomock.Any())
	scalerCache.Close(context.Background())
}

func TestGetScaledObjectMetrics_FromCache(t *testing.T) {
	scaledObjectName := "testName2"
	scaledObjectNamespace := "testNamespace2"
	metricName := "test-metric-name2"
	longPollingInterval := int32(300)

	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(1)
	mockClient := mock_client.NewMockClient(ctrl)
	mockExecutor := mock_executor.NewMockScaleExecutor(ctrl)

	metricsSpecs := []v2.MetricSpec{createMetricSpec(10, metricName)}
	metricValue := scalers.GenerateMetricInMili(metricName, float64(10))

	metricsRecord := map[string]metricscache.MetricsRecord{}
	metricsRecord[metricName] = metricscache.MetricsRecord{
		IsMetricActive: true,
		Metric:         []external_metrics.ExternalMetricValue{metricValue},
		ScalerError:    nil,
	}

	scaler := mock_scalers.NewMockScaler(ctrl)
	// we are going to use cache for metrics values
	scalerConfig := scalersconfig.ScalerConfig{TriggerUseCachedMetrics: true}
	factory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler, &scalerConfig, nil
	}

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      scaledObjectName,
			Namespace: scaledObjectNamespace,
		},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{
				Name: "test",
			},
			PollingInterval: &longPollingInterval,
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ScaleTargetGVKR: &kedav1alpha1.GroupVersionKindResource{
				Group: "apps",
				Kind:  "Deployment",
			},
		},
	}

	scalerCache := cache.ScalersCache{
		ScaledObject: &scaledObject,
		Scalers: []cache.ScalerBuilder{{
			Scaler:       scaler,
			ScalerConfig: scalerConfig,
			Factory:      factory,
		}},
		Recorder: recorder,
	}

	caches := map[string]*cache.ScalersCache{}
	caches[scaledObject.GenerateIdentifier()] = &scalerCache

	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		scaleExecutor:            mockExecutor,
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs)
	scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{metricValue}, true, nil)
	mockExecutor.EXPECT().RequestScale(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
	expectHandleResult(mockClient)
	sh.checkScalers(context.TODO(), &scaledObject, &sync.RWMutex{})

	expectNoStatusPatch(ctrl)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs)
	// hitting cache here instead of calling GetMetricsAndActivity()
	metrics, err := sh.GetScaledObjectMetrics(context.TODO(), scaledObjectName, scaledObjectNamespace, metricName)
	assert.NotNil(t, metrics)
	assert.Nil(t, err)

	scaler.EXPECT().Close(gomock.Any())
	scalerCache.Close(context.Background())
}

// TestGetScaledObjectMetrics_InParallel executes
// a request to multiple scalers with a delay.
// The sum off all the scalers is more than the timeout
// but all of them in parallel are recovered in time
func TestGetScaledObjectMetrics_InParallel(t *testing.T) {
	scaledObjectName := testNameGlobal
	scaledObjectNamespace := testNamespaceGlobal
	metricNames := []string{
		"test-metric-name-1",
		"test-metric-name-2",
		"test-metric-name-3",
		"test-metric-name-4",
		"test-metric-name-5",
		"test-metric-name-6",
		"test-metric-name-7",
		"test-metric-name-8",
		"test-metric-name-9",
		"test-metric-name-10",
	}
	metricsName := strings.Join(metricNames, ";")
	longPollingInterval := int32(300)

	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(1)
	mockClient := mock_client.NewMockClient(ctrl)
	mockExecutor := mock_executor.NewMockScaleExecutor(ctrl)

	scalerCollection := []*mock_scalers.MockScaler{}

	for range metricNames {
		scalerCollection = append(scalerCollection, mock_scalers.NewMockScaler(ctrl))
	}

	metricsSpecFn := func(index int) []v2.MetricSpec {
		return []v2.MetricSpec{createMetricSpec(10, metricNames[index])}
	}
	metricsValueFn := func(index int) []external_metrics.ExternalMetricValue {
		time.Sleep(200 * time.Millisecond)
		return []external_metrics.ExternalMetricValue{scalers.GenerateMetricInMili(metricNames[index], float64(10))}
	}
	scalerConfigFn := func(index int) *scalersconfig.ScalerConfig {
		return &scalersconfig.ScalerConfig{
			TriggerUseCachedMetrics: false,
			TriggerIndex:            index,
		}
	}

	scalerFactoryFn := func(index int) func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
			return scalerCollection[index], scalerConfigFn(index), nil
		}
	}

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      scaledObjectName,
			Namespace: scaledObjectNamespace,
		},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{
				Name: "test",
			},
			PollingInterval: &longPollingInterval,
			Advanced: &kedav1alpha1.AdvancedConfig{
				ScalingModifiers: kedav1alpha1.ScalingModifiers{
					Target: "1",
				},
			},
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ScaleTargetGVKR: &kedav1alpha1.GroupVersionKindResource{
				Group: "apps",
				Kind:  "Deployment",
			},
			ExternalMetricNames: metricNames,
		},
	}

	scalerCache := cache.ScalersCache{
		ScaledObject: &scaledObject,
		Scalers:      []cache.ScalerBuilder{},
		Recorder:     recorder,
	}
	for i := range metricNames {
		scalerCache.Scalers = append(scalerCache.Scalers, cache.ScalerBuilder{
			Scaler:       scalerCollection[i],
			ScalerConfig: *scalerConfigFn(i),
			Factory:      scalerFactoryFn(i),
		})
	}

	caches := map[string]*cache.ScalersCache{}
	caches[scaledObject.GenerateIdentifier()] = &scalerCache

	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		scaleExecutor:            mockExecutor,
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	for i := range metricNames {
		scalerCollection[i].EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecFn(i))
		scalerCollection[i].EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
			return metricsValueFn(i), true, nil
		})
	}
	mockExecutor.EXPECT().RequestScale(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
	expectHandleResult(mockClient)
	assert.Eventually(t, func() bool {
		sh.checkScalers(context.TODO(), &scaledObject, &sync.RWMutex{})
		return true
	}, 1*time.Second, 400*time.Millisecond, "timeout exceeded: scalers not processed in parallel during `checkScalers`")

	expectNoStatusPatch(ctrl)

	for i := range metricNames {
		scalerCollection[i].EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecFn(i))
		scalerCollection[i].EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
			return metricsValueFn(i), true, nil
		})
	}
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		metrics, err := sh.GetScaledObjectMetrics(context.TODO(), scaledObjectName, scaledObjectNamespace, metricsName)
		assert.NotNil(c, metrics)
		assert.Nil(c, err)
	}, 1*time.Second, 400*time.Millisecond, "timeout exceeded: scalers not processed in parallel during `GetScaledObjectMetrics`")

	for i := range metricNames {
		scalerCollection[i].EXPECT().Close(gomock.Any())
	}
	scalerCache.Close(context.Background())
}

func TestCheckScaledObjectScalersWithError(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	mockExecutor := mock_executor.NewMockScaleExecutor(ctrl)
	recorder := events.NewFakeRecorder(1)

	metricsSpecs := []v2.MetricSpec{createMetricSpec(1, "metric-name")}

	scaler := mock_scalers.NewMockScaler(ctrl)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs)
	scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{}, false, errors.New("some error"))
	scaler.EXPECT().Close(gomock.Any())

	factory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		scaler := mock_scalers.NewMockScaler(ctrl)
		scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{}, false, errors.New("some error"))
		scaler.EXPECT().Close(gomock.Any())
		return scaler, &scalersconfig.ScalerConfig{}, nil
	}

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{
				Name: "test",
			},
		},
	}

	scalerCache := cache.ScalersCache{
		Scalers: []cache.ScalerBuilder{{
			Scaler:  scaler,
			Factory: factory,
		}},
		Recorder: recorder,
	}

	caches := map[string]*cache.ScalersCache{}
	caches[scaledObject.GenerateIdentifier()] = &scalerCache

	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		scaleExecutor:            mockExecutor,
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	isActive, isError, _, activeTriggers, _, _ := sh.getScaledObjectState(context.TODO(), &scaledObject)
	scalerCache.Close(context.Background())

	assert.Equal(t, false, isActive)
	assert.Equal(t, true, isError)
	assert.Empty(t, activeTriggers)
}

func TestCheckScaledObjectScalersWithTriggerAuthError(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	mockExecutor := mock_executor.NewMockScaleExecutor(ctrl)
	recorder := events.NewFakeRecorder(1)

	scaler := mock_scalers.NewMockScaler(ctrl)
	scaler.EXPECT().Close(gomock.Any())

	factory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		scaler := mock_scalers.NewMockScaler(ctrl)
		scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{}, false, errors.New("some error"))
		scaler.EXPECT().Close(gomock.Any())
		return scaler, &scalersconfig.ScalerConfig{}, nil
	}

	deployment := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "deployment-test",
			Namespace: "test",
		},
		Spec: appsv1.DeploymentSpec{
			Template: v1.PodTemplateSpec{
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name: "container",
						},
					},
				},
			},
		},
	}

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scaledobject-test",
			Namespace: "test",
		},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{
				Name: deployment.Name,
			},
			Triggers: []kedav1alpha1.ScaleTriggers{
				{
					Name: triggerName1,
					Type: "fake_trig1",
					AuthenticationRef: &kedav1alpha1.AuthenticationRef{
						Name: "triggerauth-test",
					},
				},
			},
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ScaleTargetGVKR: &kedav1alpha1.GroupVersionKindResource{
				Group: "apps",
				Kind:  "Deployment",
			},
			ExternalMetricNames: []string{metricName1, metricName2},
		},
	}

	triggerAuth := kedav1alpha1.TriggerAuthentication{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "triggerauth-test",
			Namespace: "test",
		},
		Spec: kedav1alpha1.TriggerAuthenticationSpec{
			HashiCorpVault: &kedav1alpha1.HashiCorpVault{
				Address:        "invalid-vault-address",
				Authentication: "token",
				Credential: &kedav1alpha1.Credential{
					Token: "my-token",
				},
				Mount: "kubernetes",
				Role:  "my-role",
				Secrets: []kedav1alpha1.VaultSecret{
					{
						Parameter: "username",
						Key:       "username",
						Path:      "secret_v2/data/my-username-path",
					},
				},
			},
		},
	}

	scalerCache := cache.ScalersCache{
		Scalers: []cache.ScalerBuilder{{
			Scaler:  scaler,
			Factory: factory,
		}},
		Recorder: recorder,
	}

	mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: deployment.Name, Namespace: deployment.Namespace}, gomock.Any()).SetArg(2, deployment)
	mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: triggerAuth.Name, Namespace: triggerAuth.Namespace}, gomock.Any()).SetArg(2, triggerAuth)

	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		scaleExecutor:            mockExecutor,
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             map[string]*cache.ScalersCache{},
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		authClientSet: &authentication.AuthClientSet{
			SecretLister: nil,
		},
		rawMetricsSubscriptions: map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:   map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                &sync.RWMutex{},
	}

	isActive, isError, _, activeTriggers, _, _ := sh.getScaledObjectState(context.TODO(), &scaledObject)
	scalerCache.Close(context.Background())

	assert.Equal(t, false, isActive)
	assert.Equal(t, true, isError)
	assert.Empty(t, activeTriggers)

	failureEvent := <-recorder.Events
	assert.Contains(t, failureEvent, "KEDAScalerFailed")
	assert.Contains(t, failureEvent, "unsupported protocol scheme")
}

func TestCheckScaledObjectFindFirstActiveNotIgnoreOthers(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	mockExecutor := mock_executor.NewMockScaleExecutor(ctrl)
	recorder := events.NewFakeRecorder(1)

	metricsSpecs := []v2.MetricSpec{createMetricSpec(1, "metric-name")}
	metricValue := scalers.GenerateMetricInMili("metric-name", float64(10))

	activeFactory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		scaler := mock_scalers.NewMockScaler(ctrl)
		scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs)
		scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{metricValue}, true, nil)
		scaler.EXPECT().Close(gomock.Any())
		return scaler, &scalersconfig.ScalerConfig{}, nil
	}
	activeScaler, _, err := activeFactory(context.Background())
	assert.Nil(t, err)

	failingFactory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		scaler := mock_scalers.NewMockScaler(ctrl)
		scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{}, false, errors.New("some error"))
		scaler.EXPECT().Close(gomock.Any())
		return scaler, &scalersconfig.ScalerConfig{}, nil
	}
	failingScaler := mock_scalers.NewMockScaler(ctrl)
	failingScaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs)
	failingScaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{}, false, errors.New("some error"))
	failingScaler.EXPECT().Close(gomock.Any())

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{
				Name: "test",
			},
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ExternalMetricNames: []string{"metric-name"},
		},
	}

	scalers := []cache.ScalerBuilder{{
		Scaler:  activeScaler,
		Factory: activeFactory,
	}, {
		Scaler:  failingScaler,
		Factory: failingFactory,
	}}

	scalerCache := cache.ScalersCache{
		Scalers:  scalers,
		Recorder: recorder,
	}

	caches := map[string]*cache.ScalersCache{}
	caches[scaledObject.GenerateIdentifier()] = &scalerCache

	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		scaleExecutor:            mockExecutor,
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	isActive, isError, _, activeTriggers, _, _ := sh.getScaledObjectState(context.TODO(), &scaledObject)
	scalerCache.Close(context.Background())

	assert.Equal(t, true, isActive)
	assert.Equal(t, true, isError)
	assert.Equal(t, []string{"metric-name"}, activeTriggers)
}

func TestClearScalersCache_PreservesMetricsCacheRecords(t *testing.T) {
	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(1)

	metricName := "survivor-metric"
	metricValue := scalers.GenerateMetricInMili(metricName, float64(42))

	closed := make(chan struct{}, 1)
	scaler := mock_scalers.NewMockScaler(ctrl)
	scaler.EXPECT().Close(gomock.Any()).DoAndReturn(func(context.Context) error {
		closed <- struct{}{}
		return nil
	})
	factory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler, &scalersconfig.ScalerConfig{}, nil
	}

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "clear-test", Namespace: "ns"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "target"},
		},
	}
	key := scaledObject.GenerateIdentifier()

	scalerCache := &cache.ScalersCache{
		ScaledObject: &scaledObject,
		Scalers:      []cache.ScalerBuilder{{Scaler: scaler, Factory: factory}},
		Recorder:     recorder,
	}

	metricCache := metricscache.NewMetricsCache()
	sh := scaleHandler{
		scalerCaches:             map[string]*cache.ScalersCache{key: scalerCache},
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricCache,
	}

	metricCache.StoreRecords(key, map[string]metricscache.MetricsRecord{
		metricName: {IsMetricActive: true, Metric: []external_metrics.ExternalMetricValue{metricValue}},
	})

	err := sh.ClearScalersCache(t.Context(), &scaledObject)
	assert.NoError(t, err)

	sh.scalerCachesLock.RLock()
	_, scalersCacheFound := sh.scalerCaches[key]
	sh.scalerCachesLock.RUnlock()
	assert.False(t, scalersCacheFound, "scalers cache entry must be removed")

	record, found := metricCache.ReadRecord(key, metricName)
	assert.True(t, found, "metric records must survive a scalers cache invalidation")
	if found {
		assert.Equal(t, metricValue, record.Metric[0])
	}

	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the scaler to be closed")
	}
}

func TestDeleteScalableObject_ClearsCaches(t *testing.T) {
	tests := []struct {
		name                 string
		withScaleLoopContext bool
	}{
		{name: "without scale loop context"},
		{name: "with scale loop context", withScaleLoopContext: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			recorder := events.NewFakeRecorder(2)

			metricName := "some-metric"
			scaledObject := kedav1alpha1.ScaledObject{
				ObjectMeta: metav1.ObjectMeta{Name: "delete-test", Namespace: "ns", Generation: 1},
				Spec: kedav1alpha1.ScaledObjectSpec{
					ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "target"},
				},
			}
			key := scaledObject.GenerateIdentifier()

			closed := make(chan struct{})
			scaler := mock_scalers.NewMockScaler(ctrl)
			scaler.EXPECT().Close(gomock.Any()).DoAndReturn(func(context.Context) error {
				close(closed)
				return nil
			})
			scalerCache := &cache.ScalersCache{
				ScaledObject:             &scaledObject,
				ScalableObjectGeneration: scaledObject.Generation,
				Scalers:                  []cache.ScalerBuilder{{Scaler: scaler}},
				Recorder:                 recorder,
			}

			metricCache := metricscache.NewMetricsCache()
			sh := scaleHandler{
				scaleLoopContexts:        &sync.Map{},
				recorder:                 recorder,
				scalerCaches:             map[string]*cache.ScalersCache{key: scalerCache},
				scalerCachesLock:         &sync.RWMutex{},
				scaledObjectsMetricCache: metricCache,
			}

			var scaleLoopCtx context.Context
			if test.withScaleLoopContext {
				var cancel context.CancelFunc
				scaleLoopCtx, cancel = context.WithCancel(t.Context())
				t.Cleanup(cancel)
				sh.scaleLoopContexts.Store(key, cancel)
			}
			metricCache.StoreRecords(key, map[string]metricscache.MetricsRecord{
				metricName: {IsMetricActive: true},
			})

			_, found := metricCache.ReadRecord(key, metricName)
			assert.True(t, found, "metric record must exist before deletion")
			sh.scalerCachesLock.RLock()
			_, found = sh.scalerCaches[key]
			sh.scalerCachesLock.RUnlock()
			assert.True(t, found, "scalers cache entry must exist before deletion")

			err := sh.DeleteScalableObject(t.Context(), &scaledObject)
			assert.NoError(t, err)

			sh.scalerCachesLock.RLock()
			_, found = sh.scalerCaches[key]
			sh.scalerCachesLock.RUnlock()
			assert.False(t, found, "scalers cache entry must be removed synchronously")
			_, found = metricCache.ReadRecord(key, metricName)
			assert.False(t, found, "metric records must be removed synchronously")
			_, found = sh.scaleLoopContexts.Load(key)
			assert.False(t, found, "scale loop context must be absent after deletion")

			if test.withScaleLoopContext {
				select {
				case <-scaleLoopCtx.Done():
				default:
					t.Fatal("scale loop context was not canceled")
				}
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, eventreason.KEDAScalersStopped)
				default:
					t.Fatal("expected a scalers stopped event")
				}
			} else {
				select {
				case event := <-recorder.Events:
					t.Fatalf("unexpected event: %s", event)
				default:
				}
			}

			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the scaler to be closed")
			}

			assert.NoError(t, sh.DeleteScalableObject(t.Context(), &scaledObject), "repeated deletion must be safe")
			select {
			case event := <-recorder.Events:
				t.Fatalf("unexpected event after repeated deletion: %s", event)
			default:
			}
		})
	}
}

func TestStartScaleLoop_DeletesMetricsCacheRecordsOnShutdown(t *testing.T) {
	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(1)
	mockClient := mock_client.NewMockClient(ctrl)

	metricName := "some-metric"
	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "shutdown-test", Namespace: "ns"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "target"},
		},
	}
	key := scaledObject.GenerateIdentifier()
	withTriggers, err := kedav1alpha1.AsDuckWithTriggers(&scaledObject)
	assert.NoError(t, err)

	metricCache := metricscache.NewMetricsCache()
	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		recorder:                 recorder,
		scalerCaches:             map[string]*cache.ScalersCache{},
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricCache,
	}

	metricCache.StoreRecords(key, map[string]metricscache.MetricsRecord{
		metricName: {IsMetricActive: true},
	})

	// canceled context makes the loop exit after one iteration, the client error short-circuits checkScalers
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("context canceled"))
	sh.startScaleLoop(ctx, withTriggers, &scaledObject, &sync.Mutex{})

	_, found := metricCache.ReadRecord(key, metricName)
	assert.False(t, found, "metric records must be deleted when the scale loop shuts down")
}

func TestGetScaledObjectMetrics_ErrorDoesNotClearOtherTriggersCachedRecord(t *testing.T) {
	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(10)
	mockClient := mock_client.NewMockClient(ctrl)

	cachedMetricName := "cached-metric"
	failingMetricName := "failing-metric"
	cachedMetricValue := scalers.GenerateMetricInMili(cachedMetricName, float64(10))

	closed := make(chan struct{}, 3)
	signalClose := func(context.Context) error {
		closed <- struct{}{}
		return nil
	}

	cachedScaler := mock_scalers.NewMockScaler(ctrl)
	cachedScalerConfig := scalersconfig.ScalerConfig{TriggerUseCachedMetrics: true}
	cachedFactory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return cachedScaler, &cachedScalerConfig, nil
	}
	failingScaler := mock_scalers.NewMockScaler(ctrl)
	failingScalerConfig := scalersconfig.ScalerConfig{}
	failingFactory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return failingScaler, &failingScalerConfig, nil
	}

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-trigger", Namespace: "ns"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "target"},
		},
	}
	key := scaledObject.GenerateIdentifier()

	scalerCache := &cache.ScalersCache{
		ScaledObject: &scaledObject,
		Scalers: []cache.ScalerBuilder{
			{Scaler: cachedScaler, ScalerConfig: cachedScalerConfig, Factory: cachedFactory},
			{Scaler: failingScaler, ScalerConfig: failingScalerConfig, Factory: failingFactory},
		},
		Recorder: recorder,
	}

	metricCache := metricscache.NewMetricsCache()
	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		globalHTTPTimeout:        time.Microsecond,
		recorder:                 recorder,
		scalerCaches:             map[string]*cache.ScalersCache{key: scalerCache},
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricCache,
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	metricCache.StoreRecords(key, map[string]metricscache.MetricsRecord{
		cachedMetricName: {IsMetricActive: true, Metric: []external_metrics.ExternalMetricValue{cachedMetricValue}},
	})

	cachedScaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{createMetricSpec(10, cachedMetricName)})
	failingScaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{createMetricSpec(10, failingMetricName)})
	// initial attempt plus the retry after refreshScaler
	failingScaler.EXPECT().GetMetricsAndActivity(gomock.Any(), failingMetricName).Return(nil, false, errors.New("scaler error")).Times(2)
	// refreshScaler close plus the async scalers cache close
	failingScaler.EXPECT().Close(gomock.Any()).DoAndReturn(signalClose).Times(2)
	cachedScaler.EXPECT().Close(gomock.Any()).DoAndReturn(signalClose)

	metrics, err := sh.GetScaledObjectMetrics(t.Context(), scaledObject.Name, scaledObject.Namespace, failingMetricName)
	assert.Nil(t, metrics)
	assert.Error(t, err)

	record, found := metricCache.ReadRecord(key, cachedMetricName)
	assert.True(t, found, "an error in one trigger must not clear the cached record of another trigger")
	if found {
		assert.Equal(t, cachedMetricValue, record.Metric[0])
	}

	// wait for the async scalers cache close
	for range 3 {
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for scalers to be closed")
		}
	}
}

func TestGetScaledObjectStateRecordsResourceScalerActiveMetric(t *testing.T) {
	promMetricsCollectorOnce.Do(func() {
		metricscollector.NewMetricsCollectors(metricscollector.Options{EnablePrometheusMetrics: true})
	})

	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(1)
	scaler := mock_scalers.NewMockScaler(ctrl)

	metricSpecs := []v2.MetricSpec{{
		Type: v2.ResourceMetricSourceType,
		Resource: &v2.ResourceMetricSource{
			Name: v1.ResourceCPU,
		},
	}}

	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricSpecs)
	scaler.EXPECT().Close(gomock.Any())

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "resource-metric-test",
			Namespace: "resource-metric-namespace",
		},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{
				Name: "test",
			},
			Triggers: []kedav1alpha1.ScaleTriggers{{
				Type: "cpu",
			}},
		},
	}

	scalerCache := cache.ScalersCache{
		Scalers: []cache.ScalerBuilder{{
			Scaler: scaler,
			ScalerConfig: scalersconfig.ScalerConfig{
				TriggerName: "cpu",
			},
		}},
		Recorder: recorder,
	}

	caches := map[string]*cache.ScalersCache{
		scaledObject.GenerateIdentifier(): &scalerCache,
	}

	sh := scaleHandler{
		scaleLoopContexts:        &sync.Map{},
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	isActive, isError, _, activeTriggers, _, err := sh.getScaledObjectState(context.Background(), &scaledObject)
	scalerCache.Close(context.Background())

	assert.NoError(t, err)
	assert.True(t, isActive)
	assert.False(t, isError)
	assert.Empty(t, activeTriggers)
	assertPromMetricWithLabels(t, "keda_scaler_active", map[string]string{
		"namespace":    "resource-metric-namespace",
		"scaledObject": "resource-metric-test",
		"scaler":       "cpu",
		"triggerIndex": "0",
		"metric":       "cpu",
		"type":         "scaledobject",
	}, 1)
}

func TestGetScaledObjectStateSkipsResourceScalerActiveMetricWithModifiers(t *testing.T) {
	promMetricsCollectorOnce.Do(func() {
		metricscollector.NewMetricsCollectors(metricscollector.Options{EnablePrometheusMetrics: true})
	})

	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(1)
	scaler := mock_scalers.NewMockScaler(ctrl)

	metricSpecs := []v2.MetricSpec{{
		Type: v2.ResourceMetricSourceType,
		Resource: &v2.ResourceMetricSource{
			Name: v1.ResourceCPU,
		},
	}}

	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricSpecs)
	scaler.EXPECT().Close(gomock.Any())

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "resource-modifier-metric-test",
			Namespace: "resource-modifier-metric-namespace",
		},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{
				Name: "test",
			},
			Advanced: &kedav1alpha1.AdvancedConfig{
				ScalingModifiers: kedav1alpha1.ScalingModifiers{
					Formula: "cpu",
					Target:  "1",
				},
			},
			Triggers: []kedav1alpha1.ScaleTriggers{{
				Type: "cpu",
				Name: "cpu",
			}},
		},
	}

	scalerCache := cache.ScalersCache{
		Scalers: []cache.ScalerBuilder{{
			Scaler: scaler,
			ScalerConfig: scalersconfig.ScalerConfig{
				TriggerName: "cpu",
			},
		}},
		Recorder: recorder,
	}

	caches := map[string]*cache.ScalersCache{
		scaledObject.GenerateIdentifier(): &scalerCache,
	}

	sh := scaleHandler{
		scaleLoopContexts:        &sync.Map{},
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	isActive, isError, _, activeTriggers, _, err := sh.getScaledObjectState(context.Background(), &scaledObject)
	scalerCache.Close(context.Background())

	assert.NoError(t, err)
	assert.True(t, isActive)
	assert.False(t, isError)
	assert.Empty(t, activeTriggers)
	assertPromMetricWithLabelsNotFound(t, "keda_scaler_active", map[string]string{
		"namespace":    "resource-modifier-metric-namespace",
		"scaledObject": "resource-modifier-metric-test",
		"scaler":       "cpu",
		"triggerIndex": "0",
		"metric":       "cpu",
		"type":         "scaledobject",
	})
}

func assertPromMetricWithLabels(t *testing.T, name string, labels map[string]string, value float64) {
	t.Helper()

	metricFamilies, err := metrics.Registry.Gather()
	assert.NoError(t, err)

	for _, family := range metricFamilies {
		if family.GetName() != name {
			continue
		}

		for _, metric := range family.GetMetric() {
			if metric.GetGauge().GetValue() == value && hasLabels(metric.GetLabel(), labels) {
				return
			}
		}
	}

	t.Fatalf("metric %q with labels %#v and value %v not found", name, labels, value)
}

func assertPromMetricWithLabelsNotFound(t *testing.T, name string, labels map[string]string) {
	t.Helper()

	metricFamilies, err := metrics.Registry.Gather()
	assert.NoError(t, err)

	for _, family := range metricFamilies {
		if family.GetName() != name {
			continue
		}

		for _, metric := range family.GetMetric() {
			if hasLabels(metric.GetLabel(), labels) {
				t.Fatalf("metric %q with labels %#v found", name, labels)
			}
		}
	}
}

func hasLabels(pairs []*dto.LabelPair, expected map[string]string) bool {
	found := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		found[pair.GetName()] = pair.GetValue()
	}

	for name, value := range expected {
		if found[name] != value {
			return false
		}
	}

	return true
}

func TestGetScaledJobState(t *testing.T) {
	metricName := "s0-queueLength"
	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(1)
	// Keep the current behavior
	// Assme 1 trigger only
	scaledJobSingle := createScaledJob(1, 100, "") // testing default = max
	scalerCache := cache.ScalersCache{
		Scalers: []cache.ScalerBuilder{{
			Scaler: createScaler(ctrl, int64(20), int64(2), true, metricName),
			Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
				return createScaler(ctrl, int64(20), int64(2), true, metricName), &scalersconfig.ScalerConfig{}, nil
			},
		}},
		Recorder: recorder,
	}

	caches := map[string]*cache.ScalersCache{}
	caches[scaledJobSingle.GenerateIdentifier()] = &scalerCache

	sh := scaleHandler{
		scaleLoopContexts:        &sync.Map{},
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}
	// nosemgrep: context-todo
	isActive, isError, queueLength, maxValue, _ := sh.getScaledJobState(context.TODO(), scaledJobSingle)
	assert.Equal(t, true, isActive)
	assert.Equal(t, false, isError)
	assert.Equal(t, int64(20), queueLength)
	assert.Equal(t, int64(10), maxValue)
	scalerCache.Close(context.Background())

	// Test the valiation
	scalerTestDatam := []scalerTestData{
		newScalerTestData("s0-queueLength", 100, "max", 20, 1, true, 10, 2, true, 5, 3, true, 7, 4, false, true, false, 20, 20),
		newScalerTestData("queueLength", 100, "min", 20, 1, true, 10, 2, true, 5, 3, true, 7, 4, false, true, false, 5, 2),
		newScalerTestData("messageCount", 100, "avg", 20, 1, true, 10, 2, true, 5, 3, true, 7, 4, false, true, false, 12, 9),
		newScalerTestData("s3-messageCount", 100, "sum", 20, 1, true, 10, 2, true, 5, 3, true, 7, 4, false, true, false, 35, 27),
		newScalerTestData("s10-messageCount", 25, "sum", 20, 1, true, 10, 2, true, 5, 3, true, 7, 4, false, true, false, 35, 25),
	}

	for index, scalerTestData := range scalerTestDatam {
		scaledJob := createScaledJob(scalerTestData.MinReplicaCount, scalerTestData.MaxReplicaCount, scalerTestData.MultipleScalersCalculation)
		scalersToTest := []cache.ScalerBuilder{{
			Scaler: createScaler(ctrl, scalerTestData.Scaler1QueueLength, scalerTestData.Scaler1AverageValue, scalerTestData.Scaler1IsActive, scalerTestData.MetricName),
			Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
				return createScaler(ctrl, scalerTestData.Scaler1QueueLength, scalerTestData.Scaler1AverageValue, scalerTestData.Scaler1IsActive, scalerTestData.MetricName), &scalersconfig.ScalerConfig{}, nil
			},
		}, {
			Scaler: createScaler(ctrl, scalerTestData.Scaler2QueueLength, scalerTestData.Scaler2AverageValue, scalerTestData.Scaler2IsActive, scalerTestData.MetricName),
			Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
				return createScaler(ctrl, scalerTestData.Scaler2QueueLength, scalerTestData.Scaler2AverageValue, scalerTestData.Scaler2IsActive, scalerTestData.MetricName), &scalersconfig.ScalerConfig{}, nil
			},
		}, {
			Scaler: createScaler(ctrl, scalerTestData.Scaler3QueueLength, scalerTestData.Scaler3AverageValue, scalerTestData.Scaler3IsActive, scalerTestData.MetricName),
			Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
				return createScaler(ctrl, scalerTestData.Scaler3QueueLength, scalerTestData.Scaler3AverageValue, scalerTestData.Scaler3IsActive, scalerTestData.MetricName), &scalersconfig.ScalerConfig{}, nil
			},
		}, {
			Scaler: createScaler(ctrl, scalerTestData.Scaler4QueueLength, scalerTestData.Scaler4AverageValue, scalerTestData.Scaler4IsActive, scalerTestData.MetricName),
			Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
				return createScaler(ctrl, scalerTestData.Scaler4QueueLength, scalerTestData.Scaler4AverageValue, scalerTestData.Scaler4IsActive, scalerTestData.MetricName), &scalersconfig.ScalerConfig{}, nil
			},
		}}

		scalerCache = cache.ScalersCache{
			Scalers:  scalersToTest,
			Recorder: recorder,
		}

		caches = map[string]*cache.ScalersCache{}
		caches[scaledJobSingle.GenerateIdentifier()] = &scalerCache

		sh = scaleHandler{
			scaleLoopContexts:        &sync.Map{},
			globalHTTPTimeout:        time.Duration(1000),
			recorder:                 recorder,
			scalerCaches:             caches,
			scalerCachesLock:         &sync.RWMutex{},
			scaledObjectsMetricCache: metricscache.NewMetricsCache(),
			rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
			metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
			subsLock:                 &sync.RWMutex{},
		}
		fmt.Printf("index: %d", index)
		// nosemgrep: context-todo
		isActive, isError, queueLength, maxValue, _ := sh.getScaledJobState(context.TODO(), scaledJob)
		//	assert.Equal(t, 5, index)
		assert.Equal(t, scalerTestData.ResultIsActive, isActive)
		assert.Equal(t, scalerTestData.ResultIsError, isError)
		assert.Equal(t, scalerTestData.ResultQueueLength, queueLength)
		assert.Equal(t, scalerTestData.ResultMaxValue, maxValue)
		scalerCache.Close(context.Background())
	}
}

func TestGetScaledJobStateIfQueueEmptyButMinReplicaCountGreaterZero(t *testing.T) {
	metricName := "s0-queueLength"
	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(1)
	// Keep the current behavior
	// Assme 1 trigger only
	scaledJobSingle := createScaledJob(1, 100, "") // testing default = max
	scalerSingle := []cache.ScalerBuilder{{
		Scaler: createScaler(ctrl, int64(0), int64(1), true, metricName),
		Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
			return createScaler(ctrl, int64(0), int64(1), true, metricName), &scalersconfig.ScalerConfig{}, nil
		},
	}}

	scalerCache := cache.ScalersCache{
		Scalers:  scalerSingle,
		Recorder: recorder,
	}

	caches := map[string]*cache.ScalersCache{}
	caches[scaledJobSingle.GenerateIdentifier()] = &scalerCache

	sh := scaleHandler{
		scaleLoopContexts:        &sync.Map{},
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	// nosemgrep: context-todo
	isActive, isError, queueLength, maxValue, _ := sh.getScaledJobState(context.TODO(), scaledJobSingle)
	assert.Equal(t, true, isActive)
	assert.Equal(t, false, isError)
	assert.Equal(t, int64(0), queueLength)
	assert.Equal(t, int64(0), maxValue)
	scalerCache.Close(context.Background())
}

func newScalerTestData(
	metricName string,
	maxReplicaCount int,
	multipleScalersCalculation string,
	scaler1QueueLength, //nolint:unparam
	scaler1AverageValue int, //nolint:unparam
	scaler1IsActive bool, //nolint:unparam
	scaler2QueueLength, //nolint:unparam
	scaler2AverageValue int, //nolint:unparam
	scaler2IsActive bool, //nolint:unparam
	scaler3QueueLength, //nolint:unparam
	scaler3AverageValue int, //nolint:unparam
	scaler3IsActive bool, //nolint:unparam
	scaler4QueueLength, //nolint:unparam
	scaler4AverageValue int, //nolint:unparam
	scaler4IsActive bool, //nolint:unparam
	resultIsActive bool, //nolint:unparam
	resultIsError bool, //nolint:unparam
	resultQueueLength,
	resultMaxLength int) scalerTestData {
	return scalerTestData{
		MetricName:                 metricName,
		MaxReplicaCount:            int32(maxReplicaCount),
		MultipleScalersCalculation: multipleScalersCalculation,
		Scaler1QueueLength:         int64(scaler1QueueLength),
		Scaler1AverageValue:        int64(scaler1AverageValue),
		Scaler1IsActive:            scaler1IsActive,
		Scaler2QueueLength:         int64(scaler2QueueLength),
		Scaler2AverageValue:        int64(scaler2AverageValue),
		Scaler2IsActive:            scaler2IsActive,
		Scaler3QueueLength:         int64(scaler3QueueLength),
		Scaler3AverageValue:        int64(scaler3AverageValue),
		Scaler3IsActive:            scaler3IsActive,
		Scaler4QueueLength:         int64(scaler4QueueLength),
		Scaler4AverageValue:        int64(scaler4AverageValue),
		Scaler4IsActive:            scaler4IsActive,
		ResultIsActive:             resultIsActive,
		ResultIsError:              resultIsError,
		ResultQueueLength:          int64(resultQueueLength),
		ResultMaxValue:             int64(resultMaxLength),
	}
}

type scalerTestData struct {
	MetricName                 string
	MaxReplicaCount            int32
	MultipleScalersCalculation string
	Scaler1QueueLength         int64
	Scaler1AverageValue        int64
	Scaler1IsActive            bool
	Scaler2QueueLength         int64
	Scaler2AverageValue        int64
	Scaler2IsActive            bool
	Scaler3QueueLength         int64
	Scaler3AverageValue        int64
	Scaler3IsActive            bool
	Scaler4QueueLength         int64
	Scaler4AverageValue        int64
	Scaler4IsActive            bool
	ResultIsActive             bool
	ResultIsError              bool
	ResultQueueLength          int64
	ResultMaxValue             int64
	MinReplicaCount            int32
}

func createScaledJob(minReplicaCount int32, maxReplicaCount int32, multipleScalersCalculation string) *kedav1alpha1.ScaledJob {
	if multipleScalersCalculation != "" {
		return &kedav1alpha1.ScaledJob{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: "test",
			},
			Spec: kedav1alpha1.ScaledJobSpec{
				MinReplicaCount: &minReplicaCount,
				MaxReplicaCount: &maxReplicaCount,
				ScalingStrategy: kedav1alpha1.ScalingStrategy{
					MultipleScalersCalculation: multipleScalersCalculation,
				},
				JobTargetRef: &batchv1.JobSpec{
					Template: v1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: "test",
						},
					},
				},
				EnvSourceContainerName: "test",
			},
		}
	}
	return &kedav1alpha1.ScaledJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Spec: kedav1alpha1.ScaledJobSpec{
			MinReplicaCount: &minReplicaCount,
			MaxReplicaCount: &maxReplicaCount,
			JobTargetRef: &batchv1.JobSpec{
				Template: v1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test",
						Namespace: "test",
					},
				},
			},
			EnvSourceContainerName: "test",
		},
	}
}

func createScaler(ctrl *gomock.Controller, queueLength int64, averageValue int64, isActive bool, metricName string) *mock_scalers.MockScaler {
	scaler := mock_scalers.NewMockScaler(ctrl)
	metricsSpecs := []v2.MetricSpec{createMetricSpec(averageValue, metricName)}

	metrics := []external_metrics.ExternalMetricValue{
		{
			MetricName: metricName,
			Value:      *resource.NewQuantity(queueLength, resource.DecimalSI),
		},
	}
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs)
	scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return(metrics, isActive, nil)
	scaler.EXPECT().Close(gomock.Any())
	return scaler
}

// -----------------------------------------------------------------------------
// test for scalingModifiers formula
// -----------------------------------------------------------------------------

const triggerName1 = "trigger_one"
const triggerName2 = "trigger_two"
const metricName1 = "metric_one"
const metricName2 = "metric_two"

func TestScalingModifiersFormula(t *testing.T) {
	scaledObjectName := testNameGlobal
	scaledObjectNamespace := testNamespaceGlobal
	compositeMetricName := compositeMetricNameGlobal

	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(1)
	mockClient := mock_client.NewMockClient(ctrl)
	mockExecutor := mock_executor.NewMockScaleExecutor(ctrl)

	metricsSpecs1 := []v2.MetricSpec{createMetricSpec(2, metricName1)}
	metricsSpecs2 := []v2.MetricSpec{createMetricSpec(5, metricName2)}
	metricValue1 := scalers.GenerateMetricInMili(metricName1, float64(2))
	metricValue2 := scalers.GenerateMetricInMili(metricName2, float64(5))

	scaler1 := mock_scalers.NewMockScaler(ctrl)
	scaler2 := mock_scalers.NewMockScaler(ctrl)
	// dont use cached metrics
	scalerConfig1 := scalersconfig.ScalerConfig{TriggerUseCachedMetrics: false, TriggerName: triggerName1, TriggerIndex: 0}
	scalerConfig2 := scalersconfig.ScalerConfig{TriggerUseCachedMetrics: false, TriggerName: triggerName2, TriggerIndex: 1}
	factory1 := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler1, &scalerConfig1, nil
	}
	factory2 := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler2, &scalerConfig2, nil
	}

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      scaledObjectName,
			Namespace: scaledObjectNamespace,
		},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{
				Name: "test",
			},
			Advanced: &kedav1alpha1.AdvancedConfig{
				ScalingModifiers: kedav1alpha1.ScalingModifiers{
					Target:  "2",
					Formula: fmt.Sprintf("%s + %s", triggerName1, triggerName2),
				},
			},
			Triggers: []kedav1alpha1.ScaleTriggers{
				{Name: triggerName1, Type: "fake_trig1"},
				{Name: triggerName2, Type: "fake_trig2"},
			},
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ScaleTargetGVKR: &kedav1alpha1.GroupVersionKindResource{
				Group: "apps",
				Kind:  "Deployment",
			},
			ExternalMetricNames: []string{metricName1, metricName2},
		},
	}

	// formula is compiled and cached
	compiledFormula, err := expr.Compile(scaledObject.Spec.Advanced.ScalingModifiers.Formula)
	assert.Equal(t, err, nil)

	scalerCache := cache.ScalersCache{
		ScaledObject: &scaledObject,
		Scalers: []cache.ScalerBuilder{{
			Scaler:       scaler1,
			ScalerConfig: scalerConfig1,
			Factory:      factory1,
		},
			{
				Scaler:       scaler2,
				ScalerConfig: scalerConfig2,
				Factory:      factory2,
			},
		},
		Recorder:        recorder,
		CompiledFormula: compiledFormula,
	}

	caches := map[string]*cache.ScalersCache{}
	caches[scaledObject.GenerateIdentifier()] = &scalerCache

	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		scaleExecutor:            mockExecutor,
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	scaler1.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs1)
	scaler2.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs2)
	scaler1.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{metricValue1, metricValue2}, true, nil)
	scaler2.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{metricValue1, metricValue2}, true, nil)
	mockExecutor.EXPECT().RequestScale(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
	expectHandleResult(mockClient)
	sh.checkScalers(context.TODO(), &scaledObject, &sync.RWMutex{})

	expectNoStatusPatch(ctrl)

	scaler1.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs1)
	scaler2.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs2)
	scaler1.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{metricValue1, metricValue2}, true, nil)
	scaler2.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).Return([]external_metrics.ExternalMetricValue{metricValue1, metricValue2}, true, nil)
	metrics, err := sh.GetScaledObjectMetrics(context.TODO(), scaledObjectName, scaledObjectNamespace, compositeMetricName)
	assert.Nil(t, err)
	assert.Equal(t, float64(7), metrics.Items[0].Value.AsApproximateFloat64())
}

// createMetricSpec creates MetricSpec for given metric name and target value.
func createMetricSpec(averageValue int64, metricName string) v2.MetricSpec {
	qty := resource.NewQuantity(averageValue, resource.DecimalSI)
	return v2.MetricSpec{
		External: &v2.ExternalMetricSource{
			Target: v2.MetricTarget{
				AverageValue: qty,
			},
			Metric: v2.MetricIdentifier{
				Name: metricName,
			},
		},
	}
}

func expectNoStatusPatch(ctrl *gomock.Controller) {
	statusWriter := mock_client.NewMockStatusWriter(ctrl)
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
}

// expectHandleResult sets up mock expectations for handleResult:
// a Get call to fetch the latest object. The status patch is only issued when the
// computed status differs from the fetched object, so we don't expect it here
// (mock executor returns a zero ScaleResult which causes no status changes).
func expectHandleResult(mockClient *mock_client.MockClient) {
	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
}

func TestHandleResult_PatchesWhenConditionsChange(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)

	sh := scaleHandler{client: mockClient}

	existingSO := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
		Status: kedav1alpha1.ScaledObjectStatus{
			Conditions: kedav1alpha1.Conditions{
				{Type: kedav1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "old"},
			},
		},
	}

	mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: "test", Namespace: "ns"}, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ types.NamespacedName, obj *kedav1alpha1.ScaledObject, _ ...any) error {
			*obj = *existingSO.DeepCopy()
			return nil
		})
	mockClient.EXPECT().Status().Return(statusWriter)
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)

	result := executor.ScaleResult{
		Conditions: kedav1alpha1.Conditions{},
	}
	result.Conditions.SetReadyCondition(metav1.ConditionFalse, "SomeError", "something went wrong")

	sh.handleResult(context.TODO(), &existingSO, result)
}

func TestHandleResult_SkipsPatchWhenUnchanged(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)

	sh := scaleHandler{client: mockClient}

	existingSO := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
	}

	mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: "test", Namespace: "ns"}, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ types.NamespacedName, obj *kedav1alpha1.ScaledObject, _ ...any) error {
			*obj = *existingSO.DeepCopy()
			return nil
		})
	// no Status().Patch expectation - if handleResult tries to patch, the test will fail

	result := executor.ScaleResult{}
	sh.handleResult(context.TODO(), &existingSO, result)
}

func TestHandleResult_SetsLastActiveTime(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)

	sh := scaleHandler{client: mockClient}

	existingSO := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
	}

	now := metav1.Now()
	var patchedObj *kedav1alpha1.ScaledObject

	mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: "test", Namespace: "ns"}, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ types.NamespacedName, obj *kedav1alpha1.ScaledObject, _ ...any) error {
			*obj = *existingSO.DeepCopy()
			return nil
		})
	mockClient.EXPECT().Status().Return(statusWriter)
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *kedav1alpha1.ScaledObject, _ any, _ ...any) error {
			patchedObj = obj
			return nil
		})

	result := executor.ScaleResult{
		LastActiveTime: &now,
	}
	sh.handleResult(context.TODO(), &existingSO, result)

	assert.NotNil(t, patchedObj)
	assert.Equal(t, &now, patchedObj.Status.LastActiveTime)
}

func TestHandleResult_KubernetesAPITimeout(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)

	const timeout = 20 * time.Millisecond
	sh := scaleHandler{client: mockClient, kubernetesAPITimeout: timeout}
	pollingInterval := int32(0)
	existingSO := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
		Spec:       kedav1alpha1.ScaledObjectSpec{PollingInterval: &pollingInterval},
	}

	mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: "test", Namespace: "ns"}, gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ types.NamespacedName, obj *kedav1alpha1.ScaledObject, _ ...any) error {
			deadline, ok := ctx.Deadline()
			assert.True(t, ok)
			assert.WithinDuration(t, time.Now().Add(timeout), deadline, 10*time.Millisecond)
			*obj = *existingSO.DeepCopy()
			return nil
		})
	mockClient.EXPECT().Status().Return(statusWriter)
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ *kedav1alpha1.ScaledObject, _ any, _ ...any) error {
			<-ctx.Done()
			return ctx.Err()
		})

	now := metav1.Now()
	result := executor.ScaleResult{LastActiveTime: &now}
	startedAt := time.Now()
	sh.handleResult(context.Background(), &existingSO, result)

	assert.Less(t, time.Since(startedAt), time.Second)
}

func TestHandleResult_TriggersActivityUpdatesAndRemovals(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)

	sh := scaleHandler{client: mockClient}

	// baseline object (obj) has triggers a, b, c - all active
	baselineSO := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
		Status: kedav1alpha1.ScaledObjectStatus{
			TriggersActivity: map[string]kedav1alpha1.TriggerActivityStatus{
				"trigger-a": {IsActive: true},
				"trigger-b": {IsActive: true},
				"trigger-c": {IsActive: true},
			},
		},
	}

	var patchedObj *kedav1alpha1.ScaledObject

	mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: "test", Namespace: "ns"}, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ types.NamespacedName, obj *kedav1alpha1.ScaledObject, _ ...any) error {
			*obj = *baselineSO.DeepCopy()
			return nil
		})
	mockClient.EXPECT().Status().Return(statusWriter)
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *kedav1alpha1.ScaledObject, _ any, _ ...any) error {
			patchedObj = obj
			return nil
		})

	// standard scaler result: trigger-c removed, trigger-b deactivated
	result := executor.ScaleResult{
		TriggersActivity: map[string]kedav1alpha1.TriggerActivityStatus{
			"trigger-a": {IsActive: true},
			"trigger-b": {IsActive: false},
		},
	}
	sh.handleResult(context.TODO(), &baselineSO, result)

	assert.NotNil(t, patchedObj)
	assert.Len(t, patchedObj.Status.TriggersActivity, 2)
	assert.True(t, patchedObj.Status.TriggersActivity["trigger-a"].IsActive)
	assert.False(t, patchedObj.Status.TriggersActivity["trigger-b"].IsActive)
	_, exists := patchedObj.Status.TriggersActivity["trigger-c"]
	assert.False(t, exists, "trigger-c should be removed")
}

func TestHandleResult_PushScalerDeltaMerge(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)

	sh := scaleHandler{client: mockClient}

	// baseline object: trigger-a active, trigger-b inactive, trigger-c active
	baselineSO := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
		Status: kedav1alpha1.ScaledObjectStatus{
			TriggersActivity: map[string]kedav1alpha1.TriggerActivityStatus{
				"trigger-a": {IsActive: true},
				"trigger-b": {IsActive: false},
				"trigger-c": {IsActive: true},
			},
		},
	}

	var patchedObj *kedav1alpha1.ScaledObject

	mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: "test", Namespace: "ns"}, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ types.NamespacedName, obj *kedav1alpha1.ScaledObject, _ ...any) error {
			*obj = *baselineSO.DeepCopy()
			return nil
		})
	mockClient.EXPECT().Status().Return(statusWriter)
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *kedav1alpha1.ScaledObject, _ any, _ ...any) error {
			patchedObj = obj
			return nil
		})

	// push scaler result: full map copied from baseline + trigger-b activated
	// (this is what getTriggersActivity produces for push scalers)
	result := executor.ScaleResult{
		TriggersActivity: map[string]kedav1alpha1.TriggerActivityStatus{
			"trigger-a": {IsActive: true},
			"trigger-b": {IsActive: true}, // changed by push scaler
			"trigger-c": {IsActive: true},
		},
	}
	sh.handleResult(context.TODO(), &baselineSO, result)

	assert.NotNil(t, patchedObj)
	assert.Len(t, patchedObj.Status.TriggersActivity, 3)
	assert.True(t, patchedObj.Status.TriggersActivity["trigger-a"].IsActive, "trigger-a preserved")
	assert.True(t, patchedObj.Status.TriggersActivity["trigger-b"].IsActive, "trigger-b updated by push scaler")
	assert.True(t, patchedObj.Status.TriggersActivity["trigger-c"].IsActive, "trigger-c preserved")
}

func startInFlightCloseRace(t *testing.T, scalerCache *cache.ScalersCache, scaler *mock_scalers.MockScaler) {
	t.Helper()

	release := make(chan struct{})
	entered := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)

	scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string) ([]external_metrics.ExternalMetricValue, bool, error) {
			close(entered)
			<-release
			return nil, false, nil
		},
	)
	scaler.EXPECT().Close(gomock.Any())

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		_, _, _, err := scalerCache.GetMetricsAndActivityForScaler(context.Background(), 0, "blocker")
		if err != nil {
			t.Errorf("blocking reader got unexpected error: %v", err)
		}
	}()
	t.Cleanup(func() {
		releaseFn()
		<-readerDone
	})

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("blocking reader did not enter the scaler")
	}

	closeReturned := make(chan struct{})
	go func() {
		defer close(closeReturned)
		scalerCache.Close(context.Background())
	}()
	t.Cleanup(func() {
		releaseFn()
		<-closeReturned
	})

	// -1 polls without invoking the scaler.
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, _, _, err := scalerCache.GetMetricsAndActivityForScaler(context.Background(), -1, "")
		if errors.Is(err, cache.ErrCacheClosed) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cache did not transition to closed state in time")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestGetScaledJobMetrics_CacheClosedIsBenign(t *testing.T) {
	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(10)
	metricName := "s0-queueLength"
	metricsSpecs := []v2.MetricSpec{createMetricSpec(10, metricName)}

	scaledJob := createScaledJob(1, 100, "")

	scaler := mock_scalers.NewMockScaler(ctrl)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs)
	factory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler, &scalersconfig.ScalerConfig{}, nil
	}

	scalerCache := &cache.ScalersCache{
		Scalers:  []cache.ScalerBuilder{{Scaler: scaler, Factory: factory}},
		Recorder: recorder,
	}

	startInFlightCloseRace(t, scalerCache, scaler)

	caches := map[string]*cache.ScalersCache{
		scaledJob.GenerateIdentifier(): scalerCache,
	}

	sh := scaleHandler{
		scaleLoopContexts:        &sync.Map{},
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	_, isError, activeTriggers := sh.getScaledJobMetrics(context.Background(), scaledJob)

	assert.False(t, isError)
	assert.Empty(t, activeTriggers)
	select {
	case ev := <-recorder.Events:
		t.Fatalf("unexpected event: %s", ev)
	default:
	}
}

func TestGetScaledObjectState_CacheClosedSkipsScaleDecision(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	mockExecutor := mock_executor.NewMockScaleExecutor(ctrl)
	recorder := events.NewFakeRecorder(10)

	scaler := mock_scalers.NewMockScaler(ctrl)
	factory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler, &scalersconfig.ScalerConfig{}, nil
	}

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "test"},
		},
	}

	scalerCache := &cache.ScalersCache{
		Scalers:  []cache.ScalerBuilder{{Scaler: scaler, Factory: factory}},
		Recorder: recorder,
	}

	startInFlightCloseRace(t, scalerCache, scaler)

	key := scaledObject.GenerateIdentifier()
	caches := map[string]*cache.ScalersCache{key: scalerCache}
	metricsCache := metricscache.NewMetricsCache()
	cachedRecord := metricscache.MetricsRecord{
		IsMetricActive: true,
		Metric:         []external_metrics.ExternalMetricValue{scalers.GenerateMetricInMili("cached-metric", float64(10))},
	}
	metricsCache.StoreRecord(key, "cached-metric", cachedRecord)

	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		scaleExecutor:            mockExecutor,
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricsCache,
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	isActive, isError, records, activeTriggers, isFallbackActive, err := sh.getScaledObjectState(context.Background(), &scaledObject)
	assert.ErrorIs(t, err, cache.ErrCacheClosed)
	assert.False(t, isActive)
	assert.True(t, isError)
	assert.Empty(t, records)
	assert.Empty(t, activeTriggers)
	assert.False(t, isFallbackActive)

	sh.scalerCachesLock.RLock()
	_, stillPresent := sh.scalerCaches[key]
	sh.scalerCachesLock.RUnlock()
	assert.True(t, stillPresent, "ClearScalersCache should not have run")

	// The mock executor has no RequestScale expectation: checkScalers must
	// discard this invalid observation before it can request any scale change.
	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	sh.checkScalers(context.Background(), &scaledObject, &sync.RWMutex{})
}

func TestGetScaledObjectState_ScalerErrorDuringCloseDiscardsTick(t *testing.T) {
	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(10)
	metricName := "race-metric"
	metricsSpecs := []v2.MetricSpec{createMetricSpec(10, metricName)}

	release := make(chan struct{})
	entered := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)

	scaler := mock_scalers.NewMockScaler(ctrl)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricsSpecs)
	// The scaler read blocks until the test releases it, then fails. The
	// cache is closed while the read is in flight, so the refresh that
	// follows the failure can only return ErrCacheClosed.
	scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), metricName).DoAndReturn(
		func(_ context.Context, _ string) ([]external_metrics.ExternalMetricValue, bool, error) {
			close(entered)
			<-release
			return nil, false, errors.New("scaler read failed")
		},
	)
	scaler.EXPECT().Close(gomock.Any())

	factory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler, &scalersconfig.ScalerConfig{}, nil
	}
	scalerCache := &cache.ScalersCache{
		Scalers:  []cache.ScalerBuilder{{Scaler: scaler, Factory: factory}},
		Recorder: recorder,
	}

	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "test"},
		},
	}
	key := scaledObject.GenerateIdentifier()
	sh := scaleHandler{
		scaleLoopContexts:        &sync.Map{},
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             map[string]*cache.ScalersCache{key: scalerCache},
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	type stateResult struct {
		isActive bool
		isError  bool
		records  map[string]metricscache.MetricsRecord
		err      error
	}
	stateDone := make(chan stateResult, 1)
	go func() {
		isActive, isError, records, _, _, err := sh.getScaledObjectState(context.Background(), &scaledObject)
		stateDone <- stateResult{isActive: isActive, isError: isError, records: records, err: err}
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("scaler read did not start")
	}

	closeReturned := make(chan struct{})
	go func() {
		defer close(closeReturned)
		scalerCache.Close(context.Background())
	}()
	t.Cleanup(func() {
		releaseFn()
		<-closeReturned
	})

	// Wait until Close has marked the cache as closed; polling with -1
	// doesn't invoke the scaler (same approach as startInFlightCloseRace).
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, _, _, err := scalerCache.GetMetricsAndActivityForScaler(context.Background(), -1, "")
		if errors.Is(err, cache.ErrCacheClosed) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cache did not transition to closed state in time")
		}
		time.Sleep(time.Millisecond)
	}

	// The in-flight read now fails and its refresh hits the closed cache,
	// so the whole tick is discarded as a closed-cache observation.
	releaseFn()

	result := <-stateDone
	assert.ErrorIs(t, result.err, cache.ErrCacheClosed)
	assert.False(t, result.isActive)
	assert.True(t, result.isError)
	assert.Empty(t, result.records)

	sh.scalerCachesLock.RLock()
	_, stillPresent := sh.scalerCaches[key]
	sh.scalerCachesLock.RUnlock()
	assert.True(t, stillPresent, "ClearScalersCache should not have run")

	<-closeReturned
}

func TestGetScalerState_CacheClosedMetricReadRecordsError(t *testing.T) {
	ctrl := gomock.NewController(t)
	metricName := "cache-closed-metric"
	metricSpecs := []v2.MetricSpec{createMetricSpec(10, metricName)}
	scalerConfig := scalersconfig.ScalerConfig{TriggerName: "cache-closed-trigger"}

	refreshedScaler := mock_scalers.NewMockScaler(ctrl)
	refreshedScaler.EXPECT().GetMetricsAndActivity(gomock.Any(), metricName).Return(nil, false, cache.ErrCacheClosed)
	refreshedScaler.EXPECT().Close(gomock.Any())

	scaler := mock_scalers.NewMockScaler(ctrl)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return(metricSpecs)
	scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), metricName).Return(nil, false, cache.ErrCacheClosed)
	scaler.EXPECT().Close(gomock.Any())

	factory := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return refreshedScaler, &scalerConfig, nil
	}
	scalerCache := &cache.ScalersCache{
		Scalers:  []cache.ScalerBuilder{{Scaler: scaler, ScalerConfig: scalerConfig, Factory: factory}},
		Recorder: events.NewFakeRecorder(10),
	}
	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "test"},
		},
	}

	sh := scaleHandler{}
	result := sh.getScalerState(context.Background(), scaler, 0, scalerConfig, scalerCache, log, &scaledObject, false)
	scalerCache.Close(context.Background())

	assert.ErrorIs(t, result.Err, cache.ErrCacheClosed)
	assert.False(t, result.IsActive)
	assert.Empty(t, result.Metrics)
	assert.Empty(t, result.Records)
}

func TestGetScaledObjectState_CacheClosedNotOverwrittenByLaterHPAError(t *testing.T) {
	ctrl := gomock.NewController(t)
	scaledObject := scaledObjectWithIrrelevantPolling()

	closedMetric := "cache-closed-metric"
	hpaMetric := "hpa-error-metric"

	scaler := mock_scalers.NewMockScaler(ctrl)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{
		createMetricSpec(10, closedMetric),
		createMetricSpec(10, hpaMetric),
	})
	// The closed-cache read is retried once on the refreshed scaler.
	scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), closedMetric).Return(nil, false, cache.ErrCacheClosed).Times(2)
	scaler.EXPECT().Close(gomock.Any()).AnyTimes()

	sh, scalerCache, mockClient := newHPAObservationsHandler(ctrl, scaledObject, scaler)
	expectHPAScalingActive(mockClient, v1.ConditionTrue)
	// The second spec reuses an HPA observation carrying a ScalerError.
	// Without the early return in getScalerState, that error overwrites
	// ErrCacheClosed and the tick is no longer discarded as closed-cache.
	sh.scaledObjectsMetricCache.StoreRecord(scaledObject.GenerateIdentifier(), hpaMetric, metricscache.MetricsRecord{
		IsMetricActive: false,
		ScalerError:    errors.New("hpa scaler error"),
	})

	isActive, isError, records, activeTriggers, isFallbackActive, err := sh.getScaledObjectState(t.Context(), scaledObject)

	scalerCache.Close(t.Context())

	assert.ErrorIs(t, err, cache.ErrCacheClosed)
	assert.False(t, isActive)
	assert.True(t, isError)
	assert.Empty(t, records)
	assert.Empty(t, activeTriggers)
	assert.False(t, isFallbackActive)

	sh.scalerCachesLock.RLock()
	_, stillPresent := sh.scalerCaches[scaledObject.GenerateIdentifier()]
	sh.scalerCachesLock.RUnlock()
	assert.True(t, stillPresent, "ClearScalersCache should not have run")
}

func TestGetScaledObjectState_EmptyScalerSnapshotIsError(t *testing.T) {
	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(10)
	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "test"},
			Triggers:       []kedav1alpha1.ScaleTriggers{{Type: "external"}},
		},
	}
	scaler := mock_scalers.NewMockScaler(ctrl)
	scaler.EXPECT().Close(gomock.Any())
	scalerCache := &cache.ScalersCache{
		Scalers:  []cache.ScalerBuilder{{Scaler: scaler}},
		Recorder: recorder,
	}
	// GetScalers returns an empty snapshot only once the cache has been
	// closed and its scalers cleared.
	scalerCache.Close(context.Background())
	sh := scaleHandler{
		scaleLoopContexts:        &sync.Map{},
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             map[string]*cache.ScalersCache{scaledObject.GenerateIdentifier(): scalerCache},
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	isActive, isError, records, activeTriggers, isFallbackActive, err := sh.getScaledObjectState(context.Background(), &scaledObject)

	assert.ErrorContains(t, err, "no scalers found in scalers cache")
	assert.ErrorIs(t, err, cache.ErrCacheClosed)
	assert.False(t, isActive)
	assert.True(t, isError)
	assert.Empty(t, records)
	assert.Empty(t, activeTriggers)
	assert.False(t, isFallbackActive)
}

func TestHandleResult_DeltaDoesNotOverwriteConcurrentChanges(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)

	sh := scaleHandler{client: mockClient}

	// baseline object (stale snapshot from before the lock, used by executor):
	// trigger-a=false, trigger-b=false
	baselineSO := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
		Status: kedav1alpha1.ScaledObjectStatus{
			TriggersActivity: map[string]kedav1alpha1.TriggerActivityStatus{
				"trigger-a": {IsActive: false},
				"trigger-b": {IsActive: false},
			},
		},
	}

	// the fresh object returned by Get (concurrent polling loop updated trigger-a to true)
	freshSO := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "ns"},
		Status: kedav1alpha1.ScaledObjectStatus{
			TriggersActivity: map[string]kedav1alpha1.TriggerActivityStatus{
				"trigger-a": {IsActive: true},
				"trigger-b": {IsActive: false},
			},
		},
	}

	var patchedObj *kedav1alpha1.ScaledObject

	mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: "test", Namespace: "ns"}, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ types.NamespacedName, obj *kedav1alpha1.ScaledObject, _ ...any) error {
			*obj = *freshSO.DeepCopy()
			return nil
		})
	mockClient.EXPECT().Status().Return(statusWriter)
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *kedav1alpha1.ScaledObject, _ any, _ ...any) error {
			patchedObj = obj
			return nil
		})

	// push scaler result: full map copied from baseline + trigger-b activated
	// trigger-a is false (stale), trigger-b is true (changed by push scaler)
	result := executor.ScaleResult{
		TriggersActivity: map[string]kedav1alpha1.TriggerActivityStatus{
			"trigger-a": {IsActive: false}, // stale copy from baseline
			"trigger-b": {IsActive: true},  // changed by push scaler
		},
	}
	sh.handleResult(context.TODO(), &baselineSO, result)

	assert.NotNil(t, patchedObj)
	// delta = diff(result, baseline) = {trigger-b: true} (trigger-a unchanged from baseline)
	// applied to fresh current: trigger-a stays true (concurrent update preserved), trigger-b set to true
	assert.True(t, patchedObj.Status.TriggersActivity["trigger-a"].IsActive, "concurrent update to trigger-a must be preserved")
	assert.True(t, patchedObj.Status.TriggersActivity["trigger-b"].IsActive, "trigger-b updated by push scaler")
}

type metricSpecWatcherTestPushScaler struct {
	specCh chan []v2.MetricSpec
}

func (s *metricSpecWatcherTestPushScaler) GetMetricsAndActivity(context.Context, string) ([]external_metrics.ExternalMetricValue, bool, error) {
	return nil, false, nil
}

func (s *metricSpecWatcherTestPushScaler) GetMetricSpecForScaling(context.Context) []v2.MetricSpec {
	return nil
}

func (s *metricSpecWatcherTestPushScaler) Close(context.Context) error {
	return nil
}

func (s *metricSpecWatcherTestPushScaler) Run(context.Context, chan<- bool) {}

func (s *metricSpecWatcherTestPushScaler) MetricSpecChan() <-chan []v2.MetricSpec {
	return s.specCh
}

func TestWatchMetricSpecUpdates_SkipsUnchangedSpecs(t *testing.T) {
	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNameGlobal, Namespace: testNamespaceGlobal,
			UID: types.UID("so-uid-1"), Generation: 1,
		},
	}
	streamer := &metricSpecWatcherTestPushScaler{specCh: make(chan []v2.MetricSpec, 3)}
	scalersCache := &cache.ScalersCache{
		ScaledObject:             scaledObject,
		ScalableObjectGeneration: scaledObject.Generation,
		Scalers:                  []cache.ScalerBuilder{{Scaler: streamer}},
	}
	h := &scaleHandler{
		scalerCaches:          map[string]*cache.ScalersCache{scaledObject.GenerateIdentifier(): scalersCache},
		scalerCachesLock:      &sync.RWMutex{},
		metricSpecReconcileCh: make(chan event.GenericEvent, 3),
	}
	streamer.specCh <- []v2.MetricSpec{createMetricSpec(42, "s0-streamed")}
	streamer.specCh <- []v2.MetricSpec{createMetricSpec(42, "s0-streamed")}
	streamer.specCh <- []v2.MetricSpec{createMetricSpec(43, "s0-streamed")}
	close(streamer.specCh)

	h.watchMetricSpecUpdates(t.Context(), scaledObject.Name, scaledObject.Namespace, 0, streamer, scaledObject.UID, scaledObject.Generation)

	assert.Len(t, h.metricSpecReconcileCh, 2, "only first and changed specs should enqueue reconciliation")
	assert.Equal(t, []v2.MetricSpec{createMetricSpec(43, "s0-streamed")}, scalersCache.GetMetricSpecForScaling(t.Context()))
}

func TestWatchMetricSpecUpdates_UsesLatestCacheAfterInvalidation(t *testing.T) {
	const generation = int64(3)
	uid := types.UID("so-uid-1")
	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:       testNameGlobal,
			Namespace:  testNamespaceGlobal,
			UID:        uid,
			Generation: generation,
		},
	}
	key := scaledObject.GenerateIdentifier()

	streamer := &metricSpecWatcherTestPushScaler{specCh: make(chan []v2.MetricSpec, 1)}
	oldCache := &cache.ScalersCache{
		ScaledObject:             scaledObject,
		ScalableObjectGeneration: generation,
		Scalers: []cache.ScalerBuilder{{
			Scaler:       streamer,
			ScalerConfig: scalersconfig.ScalerConfig{TriggerIndex: 0},
		}},
		Recorder: events.NewFakeRecorder(10),
	}
	// A scaler-error invalidation rebuilds the cache for the same object, so the
	// replacement keeps the same UID and generation.
	newCache := &cache.ScalersCache{
		ScaledObject:             scaledObject,
		ScalableObjectGeneration: generation,
		Scalers: []cache.ScalerBuilder{{
			Scaler:       &metricSpecWatcherTestPushScaler{specCh: make(chan []v2.MetricSpec)},
			ScalerConfig: scalersconfig.ScalerConfig{TriggerIndex: 0},
		}},
		Recorder: events.NewFakeRecorder(10),
	}

	h := &scaleHandler{
		scalerCaches:          map[string]*cache.ScalersCache{key: oldCache},
		scalerCachesLock:      &sync.RWMutex{},
		metricSpecReconcileCh: make(chan event.GenericEvent, 1),
	}

	ctx := t.Context()

	expectedSpecs := []v2.MetricSpec{createMetricSpec(42, "s0-updated")}
	assert.True(t, oldCache.UpdateMetricSpecForScaler(0, expectedSpecs, uid, generation))

	go h.watchMetricSpecUpdates(ctx, scaledObject.Name, scaledObject.Namespace, 0, streamer, uid, generation)

	oldCache.Close(context.Background())
	h.scalerCachesLock.Lock()
	h.scalerCaches[key] = newCache
	h.scalerCachesLock.Unlock()

	streamer.specCh <- expectedSpecs

	assert.Eventually(t, func() bool {
		specs := newCache.GetMetricSpecForScaling(context.Background())
		return len(specs) == 1 && specs[0].External != nil && specs[0].External.Metric.Name == "s0-updated"
	}, time.Second, 10*time.Millisecond)

	select {
	case evt := <-h.MetricSpecReconcileChan():
		assert.Equal(t, scaledObject.Name, evt.Object.GetName())
		assert.Equal(t, scaledObject.Namespace, evt.Object.GetNamespace())
	case <-time.After(time.Second):
		t.Fatal("expected a reconcile event for the replacement cache")
	}
}

// TestWatchMetricSpecUpdates_IgnoresStaleGeneration verifies that a watcher
// bound to an old ScaledObject generation cannot overwrite the metric spec of a
// cache installed for a newer generation, and does not enqueue a reconcile.
func TestWatchMetricSpecUpdates_IgnoresStaleGeneration(t *testing.T) {
	uid := types.UID("so-uid-1")
	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testNameGlobal,
			Namespace: testNamespaceGlobal,
			UID:       uid,
		},
	}
	key := scaledObject.GenerateIdentifier()

	streamer := &metricSpecWatcherTestPushScaler{specCh: make(chan []v2.MetricSpec, 1)}
	// The cache in the map belongs to generation 2, but the watcher was created
	// for generation 1.
	newGenCache := &cache.ScalersCache{
		ScaledObject:             scaledObject,
		ScalableObjectGeneration: 2,
		Scalers: []cache.ScalerBuilder{{
			Scaler:       &metricSpecWatcherTestPushScaler{specCh: make(chan []v2.MetricSpec)},
			ScalerConfig: scalersconfig.ScalerConfig{TriggerIndex: 0},
		}},
		Recorder: events.NewFakeRecorder(10),
	}

	h := &scaleHandler{
		scalerCaches:          map[string]*cache.ScalersCache{key: newGenCache},
		scalerCachesLock:      &sync.RWMutex{},
		metricSpecReconcileCh: make(chan event.GenericEvent, 1),
	}

	ctx := t.Context()

	go h.watchMetricSpecUpdates(ctx, scaledObject.Name, scaledObject.Namespace, 0, streamer, uid, 1)

	streamer.specCh <- []v2.MetricSpec{createMetricSpec(42, "s0-stale")}

	// The generation-2 cache must never receive the generation-1 update, and no
	// reconcile must be enqueued.
	assert.Never(t, func() bool {
		specs := newGenCache.GetMetricSpecForScaling(context.Background())
		return len(specs) == 1 && specs[0].External != nil && specs[0].External.Metric.Name == "s0-stale"
	}, 200*time.Millisecond, 10*time.Millisecond)

	select {
	case evt := <-h.MetricSpecReconcileChan():
		t.Fatalf("unexpected reconcile event for stale generation update: %s/%s", evt.Object.GetNamespace(), evt.Object.GetName())
	default:
	}
}

// TestWatchMetricSpecUpdates_IgnoresRecreatedObject verifies that a watcher for
// a deleted object cannot update the cache of a new object created under the
// same namespace and name but with a different UID.
func TestWatchMetricSpecUpdates_IgnoresRecreatedObject(t *testing.T) {
	oldUID := types.UID("so-uid-old")
	newUID := types.UID("so-uid-new")
	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testNameGlobal,
			Namespace: testNamespaceGlobal,
			UID:       newUID,
		},
	}
	key := scaledObject.GenerateIdentifier()

	streamer := &metricSpecWatcherTestPushScaler{specCh: make(chan []v2.MetricSpec, 1)}
	recreatedCache := &cache.ScalersCache{
		ScaledObject: scaledObject,
		Scalers: []cache.ScalerBuilder{{
			Scaler:       &metricSpecWatcherTestPushScaler{specCh: make(chan []v2.MetricSpec)},
			ScalerConfig: scalersconfig.ScalerConfig{TriggerIndex: 0},
		}},
		Recorder: events.NewFakeRecorder(10),
	}

	h := &scaleHandler{
		scalerCaches:          map[string]*cache.ScalersCache{key: recreatedCache},
		scalerCachesLock:      &sync.RWMutex{},
		metricSpecReconcileCh: make(chan event.GenericEvent, 1),
	}

	ctx := t.Context()

	// Watcher was created for the deleted object (oldUID).
	go h.watchMetricSpecUpdates(ctx, scaledObject.Name, scaledObject.Namespace, 0, streamer, oldUID, 0)

	streamer.specCh <- []v2.MetricSpec{createMetricSpec(42, "s0-stale")}

	assert.Never(t, func() bool {
		specs := recreatedCache.GetMetricSpecForScaling(context.Background())
		return len(specs) == 1 && specs[0].External != nil && specs[0].External.Metric.Name == "s0-stale"
	}, 200*time.Millisecond, 10*time.Millisecond)

	select {
	case evt := <-h.MetricSpecReconcileChan():
		t.Fatalf("unexpected reconcile event for recreated object update: %s/%s", evt.Object.GetNamespace(), evt.Object.GetName())
	default:
	}
}

func TestEnqueueMetricSpecReconcile(t *testing.T) {
	h := &scaleHandler{metricSpecReconcileCh: make(chan event.GenericEvent, 1)}

	h.enqueueMetricSpecReconcile(context.Background(), "test-so", "test-ns")

	select {
	case evt := <-h.MetricSpecReconcileChan():
		assert.Equal(t, "test-so", evt.Object.GetName())
		assert.Equal(t, "test-ns", evt.Object.GetNamespace())
	default:
		t.Fatal("expected a reconcile event to be enqueued")
	}
}

func TestEnqueueMetricSpecReconcile_WaitsForRoomWhenFull(t *testing.T) {
	h := &scaleHandler{metricSpecReconcileCh: make(chan event.GenericEvent, 1)}
	h.metricSpecReconcileCh <- event.GenericEvent{Object: &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "other-so", Namespace: "other-ns"},
	}}

	ctx := t.Context()

	done := make(chan struct{})
	go func() {
		h.enqueueMetricSpecReconcile(ctx, "test-so", "test-ns")
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("enqueueMetricSpecReconcile returned before channel space was available")
	case <-time.After(100 * time.Millisecond):
	}

	select {
	case evt := <-h.MetricSpecReconcileChan():
		assert.Equal(t, "other-so", evt.Object.GetName())
		assert.Equal(t, "other-ns", evt.Object.GetNamespace())
	case <-time.After(time.Second):
		t.Fatal("expected the preloaded event to be drained")
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("enqueueMetricSpecReconcile did not complete after channel space became available")
	}

	select {
	case evt := <-h.MetricSpecReconcileChan():
		assert.Equal(t, "test-so", evt.Object.GetName())
		assert.Equal(t, "test-ns", evt.Object.GetNamespace())
	case <-time.After(time.Second):
		t.Fatal("expected the waiting reconcile event to be enqueued")
	}
}

func TestEnqueueMetricSpecReconcile_RespectsContextCancellation(t *testing.T) {
	h := &scaleHandler{metricSpecReconcileCh: make(chan event.GenericEvent, 1)}
	h.metricSpecReconcileCh <- event.GenericEvent{Object: &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "other-so", Namespace: "other-ns"},
	}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.enqueueMetricSpecReconcile(ctx, "test-so", "test-ns")
		close(done)
	}()

	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("enqueueMetricSpecReconcile did not return after context cancellation")
	}

	select {
	case evt := <-h.MetricSpecReconcileChan():
		assert.Equal(t, "other-so", evt.Object.GetName())
	case <-time.After(time.Second):
		t.Fatal("expected only the preloaded event to remain in the channel")
	}

	select {
	case evt := <-h.MetricSpecReconcileChan():
		t.Fatalf("unexpected reconcile event after cancellation: %s/%s", evt.Object.GetNamespace(), evt.Object.GetName())
	default:
	}
}

// newHPAObservationsHandler builds a scaleHandler with a single mocked scaler for the
// given ScaledObject, wired the same way the production code wires it, for testing how
// getScaledObjectState combines live scaler queries with HPA-observed metric records.
func newHPAObservationsHandler(ctrl *gomock.Controller, scaledObject *kedav1alpha1.ScaledObject, scaler scalers.Scaler) (*scaleHandler, *cache.ScalersCache, *mock_client.MockClient) {
	scalerCache := &cache.ScalersCache{
		ScaledObject: scaledObject,
		Scalers: []cache.ScalerBuilder{{
			Scaler: scaler,
			Factory: func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
				return scaler, &scalersconfig.ScalerConfig{}, nil
			},
		}},
		Recorder: events.NewFakeRecorder(10),
	}

	mockClient := mock_client.NewMockClient(ctrl)
	sh := &scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		scaleExecutor:            mock_executor.NewMockScaleExecutor(ctrl),
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 events.NewFakeRecorder(10),
		scalerCaches:             map[string]*cache.ScalersCache{scaledObject.GenerateIdentifier(): scalerCache},
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}
	return sh, scalerCache, mockClient
}

// expectHPAScalingActive lets reads of the ScaledObject's HPA report the given ScalingActive
// condition status.
func expectHPAScalingActive(mockClient *mock_client.MockClient, status v1.ConditionStatus) {
	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&v2.HorizontalPodAutoscaler{})).DoAndReturn(
		func(_ context.Context, _ types.NamespacedName, hpa *v2.HorizontalPodAutoscaler, _ ...interface{}) error {
			hpa.Status.Conditions = []v2.HorizontalPodAutoscalerCondition{{Type: v2.ScalingActive, Status: status}}
			return nil
		}).AnyTimes()
}

// scaledObjectWithIrrelevantPolling returns a ScaledObject for which pollingInterval is not
// relevant (minReplicaCount > 0, no idleReplicaCount, no cached metrics), so its state may be
// derived from the observations of the HPA-driven metrics path.
func scaledObjectWithIrrelevantPolling() *kedav1alpha1.ScaledObject {
	minReplicas := int32(1)
	return &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: testNamespaceGlobal,
		},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef:  &kedav1alpha1.ScaleTarget{Name: "test"},
			MinReplicaCount: &minReplicas,
			Triggers:        []kedav1alpha1.ScaleTriggers{{Type: "some-trigger"}},
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			HpaName: "keda-hpa-test",
		},
	}
}

func TestGetScaledObjectState_UsesFreshHPAObservations(t *testing.T) {
	metricName := "state-from-cache-metric"

	tests := []struct {
		name                     string
		record                   metricscache.MetricsRecord
		expectedIsActive         bool
		expectedIsError          bool
		expectedIsFallbackActive bool
		expectedActiveTriggers   []string
	}{
		{
			name: "active observation",
			record: metricscache.MetricsRecord{
				IsMetricActive: true,
				Metric:         []external_metrics.ExternalMetricValue{scalers.GenerateMetricInMili(metricName, float64(10))},
			},
			expectedIsActive:       true,
			expectedActiveTriggers: []string{metricName},
		},
		{
			name:   "inactive observation",
			record: metricscache.MetricsRecord{IsMetricActive: false},
		},
		{
			name:            "observation with scaler error",
			record:          metricscache.MetricsRecord{IsMetricActive: false, ScalerError: errors.New("some error")},
			expectedIsError: true,
		},
		{
			name: "observation with active fallback",
			record: metricscache.MetricsRecord{
				IsMetricActive: false,
				Metric:         []external_metrics.ExternalMetricValue{scalers.GenerateMetricInMili(metricName, float64(3))},
				FallbackActive: true,
			},
			expectedIsActive:         true,
			expectedIsFallbackActive: true,
			expectedActiveTriggers:   []string{metricName},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			scaledObject := scaledObjectWithIrrelevantPolling()

			// no GetMetricsAndActivity expectation: the state must be derived from the observed
			// record without querying the scaler
			scaler := mock_scalers.NewMockScaler(ctrl)
			scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{createMetricSpec(10, metricName)})
			scaler.EXPECT().Close(gomock.Any()).AnyTimes()

			sh, scalerCache, mockClient := newHPAObservationsHandler(ctrl, scaledObject, scaler)
			expectHPAScalingActive(mockClient, v1.ConditionTrue)
			sh.scaledObjectsMetricCache.StoreRecord(scaledObject.GenerateIdentifier(), metricName, test.record)

			isActive, isError, _, activeTriggers, isFallbackActive, err := sh.getScaledObjectState(t.Context(), scaledObject)

			scalerCache.Close(t.Context())

			assert.NoError(t, err)
			assert.Equal(t, test.expectedIsActive, isActive)
			assert.Equal(t, test.expectedIsError, isError)
			assert.Equal(t, test.expectedIsFallbackActive, isFallbackActive)
			assert.Equal(t, test.expectedActiveTriggers, activeTriggers)
		})
	}
}

func TestGetScaledObjectState_PollsWithoutUsableHPAObservation(t *testing.T) {
	metricName := "state-from-cache-metric"
	record := &metricscache.MetricsRecord{IsMetricActive: true}

	tests := []struct {
		name      string
		record    *metricscache.MetricsRecord
		expectHPA func(mockClient *mock_client.MockClient)
	}{
		{
			name: "missing record",
			expectHPA: func(mockClient *mock_client.MockClient) {
				expectHPAScalingActive(mockClient, v1.ConditionTrue)
			},
		},
		{
			name:   "HPA not actively scaling",
			record: record,
			expectHPA: func(mockClient *mock_client.MockClient) {
				expectHPAScalingActive(mockClient, v1.ConditionFalse)
			},
		},
		{
			name:   "HPA cannot be read",
			record: record,
			expectHPA: func(mockClient *mock_client.MockClient) {
				mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&v2.HorizontalPodAutoscaler{})).Return(errors.New("hpa not found")).AnyTimes()
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			scaledObject := scaledObjectWithIrrelevantPolling()

			// without a usable observation the scale loop must query the trigger source itself
			scaler := mock_scalers.NewMockScaler(ctrl)
			scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{createMetricSpec(10, metricName)})
			scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), metricName).Return([]external_metrics.ExternalMetricValue{scalers.GenerateMetricInMili(metricName, float64(10))}, true, nil)
			scaler.EXPECT().Close(gomock.Any()).AnyTimes()

			sh, scalerCache, mockClient := newHPAObservationsHandler(ctrl, scaledObject, scaler)
			test.expectHPA(mockClient)
			if test.record != nil {
				sh.scaledObjectsMetricCache.StoreRecord(scaledObject.GenerateIdentifier(), metricName, *test.record)
			}

			isActive, isError, _, activeTriggers, _, err := sh.getScaledObjectState(t.Context(), scaledObject)

			scalerCache.Close(t.Context())

			assert.NoError(t, err)
			assert.True(t, isActive)
			assert.False(t, isError)
			assert.Equal(t, []string{metricName}, activeTriggers)
		})
	}
}

func TestGetScaledObjectState_PollsWhenPollingIsRelevant(t *testing.T) {
	metricName := "state-from-cache-metric"

	ctrl := gomock.NewController(t)
	scaledObject := scaledObjectWithIrrelevantPolling()
	minReplicas := int32(0)
	scaledObject.Spec.MinReplicaCount = &minReplicas

	// pollingInterval is relevant (minReplicaCount = 0), so even a fresh observation must not
	// stop the scale loop from querying the trigger source
	scaler := mock_scalers.NewMockScaler(ctrl)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{createMetricSpec(10, metricName)})
	scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), metricName).Return([]external_metrics.ExternalMetricValue{}, false, nil)
	scaler.EXPECT().Close(gomock.Any()).AnyTimes()

	sh, scalerCache, _ := newHPAObservationsHandler(ctrl, scaledObject, scaler)
	sh.scaledObjectsMetricCache.StoreRecord(scaledObject.GenerateIdentifier(), metricName, metricscache.MetricsRecord{IsMetricActive: true})

	isActive, isError, _, _, _, err := sh.getScaledObjectState(t.Context(), scaledObject)

	scalerCache.Close(t.Context())

	assert.NoError(t, err)
	assert.False(t, isActive)
	assert.False(t, isError)
}

func TestGetScaledObjectState_PushScalerUsesHPAObservation(t *testing.T) {
	metricName := "state-from-cache-metric"

	ctrl := gomock.NewController(t)
	scaledObject := scaledObjectWithIrrelevantPolling()

	// push scalers are not excluded: their activations reach the executor directly through
	// startPushScalers, so the scale loop reads the observation like any other scaler
	// (no GetMetricsAndActivity expectation)
	scaler := mock_scalers.NewMockPushScaler(ctrl)
	scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{createMetricSpec(10, metricName)})
	scaler.EXPECT().Close(gomock.Any()).AnyTimes()

	sh, scalerCache, mockClient := newHPAObservationsHandler(ctrl, scaledObject, scaler)
	expectHPAScalingActive(mockClient, v1.ConditionTrue)
	sh.scaledObjectsMetricCache.StoreRecord(scaledObject.GenerateIdentifier(), metricName, metricscache.MetricsRecord{
		IsMetricActive: true,
		Metric:         []external_metrics.ExternalMetricValue{scalers.GenerateMetricInMili(metricName, float64(10))},
	})

	isActive, isError, _, activeTriggers, _, err := sh.getScaledObjectState(t.Context(), scaledObject)

	scalerCache.Close(t.Context())

	assert.NoError(t, err)
	assert.True(t, isActive)
	assert.False(t, isError)
	assert.Equal(t, []string{metricName}, activeTriggers)
}

func TestGetScaledObjectMetrics_StoresRecordsForTheScaleLoop(t *testing.T) {
	metricName := "state-from-cache-metric"

	tests := []struct {
		name            string
		minReplicaCount int32
		expectStored    bool
	}{
		{
			name:            "pollingInterval not relevant, the observed state is stored for the scale loop",
			minReplicaCount: 1,
			expectStored:    true,
		},
		{
			name:            "pollingInterval relevant, the scale loop polls itself so nothing is stored",
			minReplicaCount: 0,
			expectStored:    false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			scaledObject := scaledObjectWithIrrelevantPolling()
			scaledObject.Spec.MinReplicaCount = &test.minReplicaCount

			scaler := mock_scalers.NewMockScaler(ctrl)
			scaler.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{createMetricSpec(10, metricName)})
			scaler.EXPECT().GetMetricsAndActivity(gomock.Any(), metricName).Return([]external_metrics.ExternalMetricValue{scalers.GenerateMetricInMili(metricName, float64(10))}, true, nil)

			sh, scalerCache, _ := newHPAObservationsHandler(ctrl, scaledObject, scaler)

			metrics, err := sh.GetScaledObjectMetrics(t.Context(), scaledObject.Name, scaledObject.Namespace, metricName)

			scaler.EXPECT().Close(gomock.Any())
			scalerCache.Close(t.Context())

			assert.NoError(t, err)
			assert.NotNil(t, metrics)

			record, found := sh.scaledObjectsMetricCache.ReadRecord(scaledObject.GenerateIdentifier(), metricName)
			assert.Equal(t, test.expectStored, found)
			if test.expectStored {
				assert.True(t, record.IsMetricActive)
				assert.NoError(t, record.ScalerError)
				assert.False(t, record.FallbackActive)
			}
		})
	}
}

func TestJitterOffsetUsesConfiguredWindow(t *testing.T) {
	tests := []struct {
		name            string
		uid             types.UID
		pollingInterval time.Duration
		jitterMax       time.Duration
		want            time.Duration
	}{
		{
			name:            "configured maximum caps the polling interval",
			uid:             "test-uid",
			pollingInterval: 30 * time.Second,
			jitterMax:       10 * time.Second,
			want:            7*time.Second + 960300218*time.Nanosecond,
		},
		{
			name:            "polling interval caps the configured maximum",
			uid:             "test-uid",
			pollingInterval: 5 * time.Second,
			jitterMax:       10 * time.Second,
			want:            2*time.Second + 960300218*time.Nanosecond,
		},
		{name: "zero maximum disables jitter", uid: "test-uid", pollingInterval: 30 * time.Second},
		{name: "zero polling interval disables jitter", uid: "test-uid", jitterMax: time.Second},
		{name: "negative maximum disables jitter", uid: "test-uid", pollingInterval: 30 * time.Second, jitterMax: -time.Second},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, jitterOffset(test.uid, test.pollingInterval, test.jitterMax))
		})
	}
}

func TestJitterOffsetDistribution(t *testing.T) {
	const (
		count        = 10000
		buckets      = 10
		interval     = 30 * time.Second
		minPerBucket = 700
		maxPerBucket = 1300
	)
	counts := make([]int, buckets)
	bucketWidth := interval / buckets
	for i := range count {
		uid := types.UID(fmt.Sprintf("scaledobject-uid-%d", i))
		offset := jitterOffset(uid, interval, interval)
		counts[int(offset/bucketWidth)]++
	}
	for bucket, inBucket := range counts {
		assert.GreaterOrEqual(t, inBucket, minPerBucket, "bucket %d counts: %v", bucket, counts)
		assert.LessOrEqual(t, inBucket, maxPerBucket, "bucket %d counts: %v", bucket, counts)
	}
}

func newScaleLoopTestHandler(mockClient client.Client, jitterMax time.Duration) *scaleHandler {
	return NewScaleHandler(mockClient, nil, nil, 0, 0, jitterMax, nil, nil).(*scaleHandler)
}

func TestStartScaleLoopDelaysFirstPollForScaledObjectsAndJobs(t *testing.T) {
	makeScaledObject := func() kedav1alpha1.ScalableObject {
		pollingInterval := int32(2)
		return &kedav1alpha1.ScaledObject{
			ObjectMeta: metav1.ObjectMeta{Name: "jitter-test", Namespace: "ns", UID: "test-uid"},
			Spec:       kedav1alpha1.ScaledObjectSpec{PollingInterval: &pollingInterval},
		}
	}
	makeScaledJob := func() kedav1alpha1.ScalableObject {
		pollingInterval := int32(2)
		return &kedav1alpha1.ScaledJob{
			ObjectMeta: metav1.ObjectMeta{Name: "jitter-test", Namespace: "ns", UID: "test-uid"},
			Spec:       kedav1alpha1.ScaledJobSpec{PollingInterval: &pollingInterval},
		}
	}

	for _, test := range []struct {
		name   string
		object func() kedav1alpha1.ScalableObject
	}{
		{name: "ScaledObject", object: makeScaledObject},
		{name: "ScaledJob", object: makeScaledJob},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mockClient := mock_client.NewMockClient(ctrl)
			firstPoll := make(chan time.Time, 1)
			mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
					firstPoll <- time.Now()
					return errors.New("stop after first poll")
				},
			).Times(1)

			object := test.object()
			withTriggers, err := kedav1alpha1.AsDuckWithTriggers(object)
			assert.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			handler := newScaleLoopTestHandler(mockClient, 250*time.Millisecond)
			done := make(chan struct{})
			startedAt := time.Now()
			go func() {
				handler.startScaleLoop(ctx, withTriggers, object, &sync.Mutex{})
				close(done)
			}()

			var polledAt time.Time
			select {
			case polledAt = <-firstPoll:
				assert.GreaterOrEqual(t, polledAt.Sub(startedAt), 150*time.Millisecond, "the initial UID-derived delay must postpone the first poll")
			case <-time.After(time.Second):
				cancel()
				t.Fatal("timed out waiting for the first scale poll")
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("scale loop did not stop after cancellation")
			}
		})
	}
}

func TestStartScaleLoopCancellationDuringInitialJitterSkipsPollAndCleansMetrics(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	pollingInterval := int32(30)
	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "cancel-jitter-test", Namespace: "ns", UID: "test-uid"},
		Spec:       kedav1alpha1.ScaledObjectSpec{PollingInterval: &pollingInterval},
	}
	withTriggers, err := kedav1alpha1.AsDuckWithTriggers(scaledObject)
	assert.NoError(t, err)
	metricCache := metricscache.NewMetricsCache()
	metricCache.StoreRecords(scaledObject.GenerateIdentifier(), map[string]metricscache.MetricsRecord{
		"metric": {IsMetricActive: true},
	})
	// The initial delay for this UID is 7.96s, so the test always cancels long before it elapses.
	handler := newScaleLoopTestHandler(mockClient, 10*time.Second)
	handler.scaledObjectsMetricCache = metricCache
	baseContext, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	ctx := &contextDoneObserver{Context: baseContext, doneObserved: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		handler.startScaleLoop(ctx, withTriggers, scaledObject, &sync.Mutex{})
		close(done)
	}()
	select {
	case <-ctx.doneObserved:
	case <-time.After(time.Second):
		t.Fatal("scale loop did not enter its initial delay")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scale loop did not stop after cancellation")
	}
	if _, found := metricCache.ReadRecord(scaledObject.GenerateIdentifier(), "metric"); found {
		t.Fatal("metric cache records must be cleared when cancellation interrupts the initial delay")
	}
}

func TestStartScaleLoopSteadyStateCadenceIsUnchangedByJitter(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	pollingInterval := int32(1)
	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "cadence-test", Namespace: "ns", UID: "test-uid"},
		Spec:       kedav1alpha1.ScaledObjectSpec{PollingInterval: &pollingInterval},
	}
	withTriggers, err := kedav1alpha1.AsDuckWithTriggers(scaledObject)
	assert.NoError(t, err)
	polls := make(chan time.Time, 2)
	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
			polls <- time.Now()
			return errors.New("stop after poll")
		},
	).Times(2)
	handler := newScaleLoopTestHandler(mockClient, time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		handler.startScaleLoop(ctx, withTriggers, scaledObject, &sync.Mutex{})
		close(done)
	}()
	var firstPoll, secondPoll time.Time
	select {
	case firstPoll = <-polls:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the first poll")
	}
	select {
	case secondPoll = <-polls:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the second poll")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scale loop did not stop after cancellation")
	}
	assert.InDelta(t, float64(time.Second), float64(secondPoll.Sub(firstPoll)), float64(350*time.Millisecond), "steady-state polls should remain one polling interval apart")
}

func TestStartScaleLoopWithoutJitterPollsImmediately(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	pollingInterval := int32(2)
	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "no-jitter-test", Namespace: "ns", UID: "test-uid"},
		Spec:       kedav1alpha1.ScaledObjectSpec{PollingInterval: &pollingInterval},
	}
	withTriggers, err := kedav1alpha1.AsDuckWithTriggers(scaledObject)
	assert.NoError(t, err)
	firstPoll := make(chan time.Time, 1)
	mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
			firstPoll <- time.Now()
			return errors.New("stop after first poll")
		},
	).Times(1)
	handler := newScaleLoopTestHandler(mockClient, 0)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan struct{})
	startedAt := time.Now()
	go func() {
		handler.startScaleLoop(ctx, withTriggers, scaledObject, &sync.Mutex{})
		close(done)
	}()
	select {
	case <-firstPoll:
		assert.Less(t, time.Since(startedAt), time.Second, "disabled jitter must leave the first poll immediate")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for the first scale poll")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scale loop did not stop after cancellation")
	}
}

type contextDoneObserver struct {
	context.Context
	doneObserved chan struct{}
	once         sync.Once
}

func (ctx *contextDoneObserver) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.doneObserved) })
	return ctx.Context.Done()
}

// TestFallbackForMetricSpecError is a regression test for #8056: when a scaler's metric
// spec cannot be retrieved (an unreachable external scaler), the per-metric fallback health
// counter must still increment and fallback must activate once the failure threshold is
// crossed. Before the fix the metric-spec failure path never touched the counter, so fallback
// could never fire for an unreachable scaler.
func TestFallbackForMetricSpecError(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)
	recorder := events.NewFakeRecorder(10)

	const triggerIndex = 0
	const metricName = "s0-test-metric"
	const failureThreshold = int32(3)

	startingFailures := int32(0)
	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "unreachable", Namespace: "ns"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "target"},
			Fallback: &kedav1alpha1.Fallback{
				FailureThreshold: failureThreshold,
				Replicas:         5,
				Behavior:         kedav1alpha1.FallbackBehaviorStatic,
			},
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ExternalMetricNames: []string{metricName},
			Health: map[string]kedav1alpha1.HealthStatus{
				metricName: {NumberOfFailures: &startingFailures, Status: kedav1alpha1.HealthStatusHappy},
			},
		},
	}

	// Each failure persists the mutated status back; keep the in-memory ScaledObject as the
	// source of truth so the failure counter accumulates across calls like it does at runtime.
	mockClient.EXPECT().Status().Return(statusWriter).AnyTimes()
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *kedav1alpha1.ScaledObject, _ any, _ ...any) error {
			scaledObject.Status = *obj.Status.DeepCopy()
			return nil
		}).AnyTimes()

	scalerCache := &cache.ScalersCache{ScaledObject: scaledObject, Recorder: recorder}
	key := scaledObject.GenerateIdentifier()
	sh := scaleHandler{
		client:           mockClient,
		scalerCaches:     map[string]*cache.ScalersCache{key: scalerCache},
		scalerCachesLock: &sync.RWMutex{},
	}

	specErr := errors.New("rpc error: code = Unavailable desc = connection refused")
	logger := logr.Discard()

	// Up to and including the threshold the counter rises but fallback stays inactive.
	for i := int32(1); i <= failureThreshold; i++ {
		fb := sh.fallbackForMetricSpecError(context.Background(), scaledObject, scalerCache, triggerIndex, "externalScaler", specErr, logger)
		assert.False(t, fb.fallbackActive, "fallback must not activate before the threshold is crossed (iteration %d)", i)
		assert.Equal(t, i, *scaledObject.Status.Health[metricName].NumberOfFailures)
	}

	// One more failure crosses the threshold and fallback activates with fallback metrics.
	fb := sh.fallbackForMetricSpecError(context.Background(), scaledObject, scalerCache, triggerIndex, "externalScaler", specErr, logger)
	assert.True(t, fb.fallbackActive, "fallback must activate once failures exceed the threshold")
	assert.NotEmpty(t, fb.metrics, "activated fallback must return fallback metrics")
	assert.Equal(t, failureThreshold+1, *scaledObject.Status.Health[metricName].NumberOfFailures)
	// The static fallback value must reflect fallback.replicas against the metric target,
	// not a synthetic unit target. With a synthesised AverageValue target of 1 and 5 replicas
	// the value is 5.
	assert.Equal(t, int64(5), fb.metrics[0].Value.Value(), "fallback value must derive from the metric target and fallback replicas")
	assert.Equal(t, "externalScaler", fb.triggerPairs[metricName], "fallback must pair the metric with its trigger")
}

// TestFallbackForMetricSpecErrorNoMetricName verifies the helper is a safe no-op when the
// metric name cannot be recovered from the ScaledObject status (nothing to key the counter on).
func TestFallbackForMetricSpecErrorNoMetricName(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	recorder := events.NewFakeRecorder(1)

	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "unreachable", Namespace: "ns"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "target"},
			Fallback:       &kedav1alpha1.Fallback{FailureThreshold: 3, Replicas: 5},
		},
		// No ExternalMetricNames: the trigger index cannot be resolved to a metric name.
	}
	scalerCache := &cache.ScalersCache{ScaledObject: scaledObject, Recorder: recorder}
	key := scaledObject.GenerateIdentifier()
	sh := scaleHandler{
		client:           mockClient,
		scalerCaches:     map[string]*cache.ScalersCache{key: scalerCache},
		scalerCachesLock: &sync.RWMutex{},
	}

	fb := sh.fallbackForMetricSpecError(context.Background(), scaledObject, scalerCache, 0, "externalScaler", errors.New("boom"), logr.Discard())
	assert.False(t, fb.fallbackActive)
	assert.False(t, fb.placeholderActive)
	assert.Nil(t, fb.metrics)
	assert.Empty(t, fb.triggerPairs)
}

// TestFallbackForMetricSpecErrorUsesCachedTarget verifies the fallback value is derived from the
// scaler's last-known cached metric target, not a synthetic unit target. With an AverageValue
// target of 10 and fallback.replicas of 5 the fallback value must be 50, so the HPA (applying its
// own target of 10) scales to five replicas.
func TestFallbackForMetricSpecErrorUsesCachedTarget(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)
	recorder := events.NewFakeRecorder(10)

	const triggerIndex = 0
	const metricName = "s0-test-metric"
	const failureThreshold = int32(0)

	startingFailures := int32(0)
	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "unreachable", Namespace: "ns"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "target"},
			Fallback: &kedav1alpha1.Fallback{
				FailureThreshold: failureThreshold,
				Replicas:         5,
				Behavior:         kedav1alpha1.FallbackBehaviorStatic,
			},
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ExternalMetricNames: []string{metricName},
			Health: map[string]kedav1alpha1.HealthStatus{
				metricName: {NumberOfFailures: &startingFailures, Status: kedav1alpha1.HealthStatusHappy},
			},
		},
	}

	mockClient.EXPECT().Status().Return(statusWriter).AnyTimes()
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *kedav1alpha1.ScaledObject, _ any, _ ...any) error {
			scaledObject.Status = *obj.Status.DeepCopy()
			return nil
		}).AnyTimes()

	// Seed the scaler with a cached metric spec carrying the real target (AverageValue 10).
	scalerCache := &cache.ScalersCache{
		ScaledObject: scaledObject,
		Recorder:     recorder,
		Scalers: []cache.ScalerBuilder{{
			CachedMetricSpecs: []v2.MetricSpec{{
				External: &v2.ExternalMetricSource{
					Metric: v2.MetricIdentifier{Name: metricName},
					Target: v2.MetricTarget{Type: v2.AverageValueMetricType, AverageValue: resource.NewQuantity(10, resource.DecimalSI)},
				},
			}},
		}},
	}
	key := scaledObject.GenerateIdentifier()
	sh := scaleHandler{
		client:           mockClient,
		scalerCaches:     map[string]*cache.ScalersCache{key: scalerCache},
		scalerCachesLock: &sync.RWMutex{},
	}

	fb := sh.fallbackForMetricSpecError(context.Background(), scaledObject, scalerCache, triggerIndex, "externalScaler", errors.New("connection refused"), logr.Discard())
	assert.True(t, fb.fallbackActive)
	assert.Len(t, fb.metrics, 1)
	assert.Equal(t, int64(50), fb.metrics[0].Value.Value(), "fallback value must be target(10) * replicas(5)")
}

// TestFallbackForMetricSpecErrorMultipleMetrics verifies every external metric owned by a failed
// scaler is driven through fallback, each with its own health key and fallback value, rather than
// only the first match.
func TestFallbackForMetricSpecErrorMultipleMetrics(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)
	recorder := events.NewFakeRecorder(10)

	const triggerIndex = 0
	metricA := "s0-metric-a"
	metricB := "s0-metric-b"
	// A metric owned by a different trigger must be left untouched.
	otherMetric := "s1-metric-c"

	zeroA := int32(0)
	zeroB := int32(0)
	scaledObject := &kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: "unreachable", Namespace: "ns"},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "target"},
			Fallback: &kedav1alpha1.Fallback{
				FailureThreshold: 0,
				Replicas:         3,
				Behavior:         kedav1alpha1.FallbackBehaviorStatic,
			},
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ExternalMetricNames: []string{metricA, metricB, otherMetric},
			Health: map[string]kedav1alpha1.HealthStatus{
				metricA: {NumberOfFailures: &zeroA, Status: kedav1alpha1.HealthStatusHappy},
				metricB: {NumberOfFailures: &zeroB, Status: kedav1alpha1.HealthStatusHappy},
			},
		},
	}

	mockClient.EXPECT().Status().Return(statusWriter).AnyTimes()
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *kedav1alpha1.ScaledObject, _ any, _ ...any) error {
			scaledObject.Status = *obj.Status.DeepCopy()
			return nil
		}).AnyTimes()

	scalerCache := &cache.ScalersCache{ScaledObject: scaledObject, Recorder: recorder}
	key := scaledObject.GenerateIdentifier()
	sh := scaleHandler{
		client:           mockClient,
		scalerCaches:     map[string]*cache.ScalersCache{key: scalerCache},
		scalerCachesLock: &sync.RWMutex{},
	}

	fb := sh.fallbackForMetricSpecError(context.Background(), scaledObject, scalerCache, triggerIndex, "externalScaler", errors.New("boom"), logr.Discard())
	assert.True(t, fb.fallbackActive)
	assert.Len(t, fb.metrics, 2, "both metrics owned by the failed trigger must get a fallback value")
	assert.Equal(t, "externalScaler", fb.triggerPairs[metricA])
	assert.Equal(t, "externalScaler", fb.triggerPairs[metricB])
	// Both owned metrics incremented their own health counter; the other trigger's metric did not.
	assert.Equal(t, int32(1), *scaledObject.Status.Health[metricA].NumberOfFailures)
	assert.Equal(t, int32(1), *scaledObject.Status.Health[metricB].NumberOfFailures)
	_, tracked := scaledObject.Status.Health[otherMetric]
	assert.False(t, tracked, "a metric owned by another trigger must not be touched")
}

// TestGetScaledObjectMetricsScalingModifiersPlaceholderOnSpecError is a regression test for the
// review follow-up on #8056: when a scaler's metric spec lookup fails under a scalingModifiers
// fallback, GetScaledObjectMetrics must not short-circuit with the "scaler error under threshold"
// error. The placeholder has to reach HandleScalingModifiers so the formula evaluates the failed
// trigger as nil; with the formula then evaluating to nil, the scalingModifiers fallback target is
// returned (replicas * target) rather than an error.
func TestGetScaledObjectMetricsScalingModifiersPlaceholderOnSpecError(t *testing.T) {
	scaledObjectName := testNameGlobal
	scaledObjectNamespace := testNamespaceGlobal
	compositeMetricName := compositeMetricNameGlobal

	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(10)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)

	failingMetric := "s0-metric_one"

	// A single scalingModifiers trigger whose spec lookup fails. Empty specs on the initial and
	// refreshed scaler make GetMetricSpecForScalingForScaler return the "got empty metric spec"
	// error that drives the placeholder path.
	scaler1 := mock_scalers.NewMockScaler(ctrl)
	scaler1Refreshed := mock_scalers.NewMockScaler(ctrl)

	scalerConfig1 := scalersconfig.ScalerConfig{TriggerName: triggerName1, TriggerIndex: 0}
	factory1 := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler1Refreshed, &scalerConfig1, nil
	}

	zeroFailures := int32(0)
	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: scaledObjectName, Namespace: scaledObjectNamespace},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "test"},
			Advanced: &kedav1alpha1.AdvancedConfig{
				ScalingModifiers: kedav1alpha1.ScalingModifiers{
					Target:  "2",
					Formula: triggerName1,
				},
			},
			// scalingModifiers fallback: past the (zero) threshold GetMetricsWithFallback returns a
			// placeholder with fallbackActive=false, which the formula consumes as nil.
			Fallback: &kedav1alpha1.Fallback{
				FailureThreshold: 0,
				Replicas:         5,
				Behavior:         kedav1alpha1.FallbackBehaviorScalingModifiers,
			},
			Triggers: []kedav1alpha1.ScaleTriggers{
				{Name: triggerName1, Type: "fake_trig1"},
			},
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ScaleTargetGVKR:     &kedav1alpha1.GroupVersionKindResource{Group: "apps", Kind: "Deployment"},
			ExternalMetricNames: []string{failingMetric},
			Health: map[string]kedav1alpha1.HealthStatus{
				failingMetric: {NumberOfFailures: &zeroFailures, Status: kedav1alpha1.HealthStatusHappy},
			},
		},
	}

	compiledFormula, err := expr.Compile(scaledObject.Spec.Advanced.ScalingModifiers.Formula)
	assert.NoError(t, err)

	scalerCache := cache.ScalersCache{
		ScaledObject: &scaledObject,
		Scalers: []cache.ScalerBuilder{
			{Scaler: scaler1, ScalerConfig: scalerConfig1, Factory: factory1},
		},
		Recorder:        recorder,
		CompiledFormula: compiledFormula,
	}
	caches := map[string]*cache.ScalersCache{scaledObject.GenerateIdentifier(): &scalerCache}

	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	// Persist health status writes so the failure counter crosses the zero threshold.
	mockClient.EXPECT().Status().Return(statusWriter).AnyTimes()
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *kedav1alpha1.ScaledObject, _ any, _ ...any) error {
			scaledObject.Status = *obj.Status.DeepCopy()
			return nil
		}).AnyTimes()

	// scaler1 fails its spec lookup on both the initial and the refreshed scaler, and both get
	// closed during the refresh/cache-clear path.
	scaler1.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{}).AnyTimes()
	scaler1Refreshed.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{}).AnyTimes()
	scaler1.EXPECT().Close(gomock.Any()).Return(nil).AnyTimes()
	scaler1Refreshed.EXPECT().Close(gomock.Any()).Return(nil).AnyTimes()

	metrics, err := sh.GetScaledObjectMetrics(t.Context(), scaledObjectName, scaledObjectNamespace, compositeMetricName)
	// The spec failure must not short-circuit with the "scaler error under threshold" error. The
	// placeholder reaches HandleScalingModifiers, the formula evaluates the failed trigger as nil,
	// and the scalingModifiers fallback target (replicas 5 * target 2 = 10) is returned.
	assert.NoError(t, err)
	assert.NotNil(t, metrics)
	assert.NotEmpty(t, metrics.Items)
	assert.Equal(t, float64(10), metrics.Items[0].Value.AsApproximateFloat64())
}

// TestGetScaledObjectMetricsPlaceholderDoesNotMaskUnhandledError is a regression test for the
// review follow-up: a scalingModifiers placeholder on one trigger must not suppress a genuine
// below-threshold failure on another trigger. The unhandled failure has to be reported to the HPA
// rather than being hidden behind a formula result. isPlaceholderActive used to be a single
// function-scoped flag, so any placeholder bypassed the error return for every trigger; the fix
// tracks unhandled errors per trigger.
func TestGetScaledObjectMetricsPlaceholderDoesNotMaskUnhandledError(t *testing.T) {
	scaledObjectName := testNameGlobal
	scaledObjectNamespace := testNamespaceGlobal
	compositeMetricName := compositeMetricNameGlobal

	ctrl := gomock.NewController(t)
	recorder := events.NewFakeRecorder(10)
	mockClient := mock_client.NewMockClient(ctrl)
	statusWriter := mock_client.NewMockStatusWriter(ctrl)

	placeholderMetric := "s0-metric_one" // trigger 0: past threshold -> placeholder (handled)
	unhandledMetric := "s1-metric_two"   // trigger 1: below threshold -> unhandled error

	scaler1 := mock_scalers.NewMockScaler(ctrl)
	scaler1Refreshed := mock_scalers.NewMockScaler(ctrl)
	scaler2 := mock_scalers.NewMockScaler(ctrl)
	scaler2Refreshed := mock_scalers.NewMockScaler(ctrl)

	scalerConfig1 := scalersconfig.ScalerConfig{TriggerName: triggerName1, TriggerIndex: 0}
	scalerConfig2 := scalersconfig.ScalerConfig{TriggerName: triggerName2, TriggerIndex: 1}
	factory1 := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler1Refreshed, &scalerConfig1, nil
	}
	factory2 := func(context.Context) (scalers.Scaler, *scalersconfig.ScalerConfig, error) {
		return scaler2Refreshed, &scalerConfig2, nil
	}

	// Shared threshold of 2. Trigger 0 is pre-seeded at 2 failures, so the next increment (3)
	// crosses the threshold and yields a placeholder. Trigger 1 starts at 0, so its increment (1)
	// stays below the threshold and is an unhandled error.
	placeholderStart := int32(2)
	unhandledStart := int32(0)
	scaledObject := kedav1alpha1.ScaledObject{
		ObjectMeta: metav1.ObjectMeta{Name: scaledObjectName, Namespace: scaledObjectNamespace},
		Spec: kedav1alpha1.ScaledObjectSpec{
			ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: "test"},
			Advanced: &kedav1alpha1.AdvancedConfig{
				ScalingModifiers: kedav1alpha1.ScalingModifiers{
					Target:  "2",
					Formula: fmt.Sprintf("%s + %s", triggerName1, triggerName2),
				},
			},
			Fallback: &kedav1alpha1.Fallback{
				FailureThreshold: 2,
				Replicas:         5,
				Behavior:         kedav1alpha1.FallbackBehaviorScalingModifiers,
			},
			Triggers: []kedav1alpha1.ScaleTriggers{
				{Name: triggerName1, Type: "fake_trig1"},
				{Name: triggerName2, Type: "fake_trig2"},
			},
		},
		Status: kedav1alpha1.ScaledObjectStatus{
			ScaleTargetGVKR:     &kedav1alpha1.GroupVersionKindResource{Group: "apps", Kind: "Deployment"},
			ExternalMetricNames: []string{placeholderMetric, unhandledMetric},
			Health: map[string]kedav1alpha1.HealthStatus{
				placeholderMetric: {NumberOfFailures: &placeholderStart, Status: kedav1alpha1.HealthStatusFailing},
				unhandledMetric:   {NumberOfFailures: &unhandledStart, Status: kedav1alpha1.HealthStatusHappy},
			},
		},
	}

	compiledFormula, err := expr.Compile(scaledObject.Spec.Advanced.ScalingModifiers.Formula)
	assert.NoError(t, err)

	scalerCache := cache.ScalersCache{
		ScaledObject: &scaledObject,
		Scalers: []cache.ScalerBuilder{
			{Scaler: scaler1, ScalerConfig: scalerConfig1, Factory: factory1},
			{Scaler: scaler2, ScalerConfig: scalerConfig2, Factory: factory2},
		},
		Recorder:        recorder,
		CompiledFormula: compiledFormula,
	}
	caches := map[string]*cache.ScalersCache{scaledObject.GenerateIdentifier(): &scalerCache}

	sh := scaleHandler{
		client:                   mockClient,
		scaleLoopContexts:        &sync.Map{},
		globalHTTPTimeout:        time.Duration(1000),
		recorder:                 recorder,
		scalerCaches:             caches,
		scalerCachesLock:         &sync.RWMutex{},
		scaledObjectsMetricCache: metricscache.NewMetricsCache(),
		rawMetricsSubscriptions:  map[string]*RawMetricSubscriptions{},
		metricToSubscriptions:    map[metricMeta][]*RawMetricSubscriptions{},
		subsLock:                 &sync.RWMutex{},
	}

	mockClient.EXPECT().Status().Return(statusWriter).AnyTimes()
	statusWriter.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *kedav1alpha1.ScaledObject, _ any, _ ...any) error {
			scaledObject.Status = *obj.Status.DeepCopy()
			return nil
		}).AnyTimes()

	// Both triggers fail their spec lookup (empty specs on initial and refreshed scalers).
	scaler1.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{}).AnyTimes()
	scaler1Refreshed.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{}).AnyTimes()
	scaler2.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{}).AnyTimes()
	scaler2Refreshed.EXPECT().GetMetricSpecForScaling(gomock.Any()).Return([]v2.MetricSpec{}).AnyTimes()
	scaler1.EXPECT().Close(gomock.Any()).Return(nil).AnyTimes()
	scaler1Refreshed.EXPECT().Close(gomock.Any()).Return(nil).AnyTimes()
	scaler2.EXPECT().Close(gomock.Any()).Return(nil).AnyTimes()
	scaler2Refreshed.EXPECT().Close(gomock.Any()).Return(nil).AnyTimes()

	metrics, err := sh.GetScaledObjectMetrics(t.Context(), scaledObjectName, scaledObjectNamespace, compositeMetricName)
	// Trigger 1's below-threshold failure is unhandled, so the call must surface an error rather
	// than returning a formula result that silently hides it, even though trigger 0 produced a
	// placeholder.
	assert.Error(t, err)
	assert.Nil(t, metrics)
}
