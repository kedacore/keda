package scalers

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

const (
	testOCIQueueID     = "ocid1.queue.oc1.iad.amaaaaaaexamplequeue"
	testOCIQueueRegion = "us-ashburn-1"
	testOCIChannelID   = "channel-1"
)

type parseOCIQueueMetadataTestData struct {
	name       string
	metadata   map[string]string
	authParams map[string]string
	expected   *ociQueueMetadata
	isError    bool
}

var testOCIQueueMetadata = []parseOCIQueueMetadataTestData{
	{
		name:     "minimal metadata uses defaults",
		metadata: map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion},
		expected: &ociQueueMetadata{
			QueueID:               testOCIQueueID,
			Region:                testOCIQueueRegion,
			QueueLength:           5,
			ActivationQueueLength: 0,
			IncludeInFlight:       false,
		},
	},
	{
		name: "all optional metadata",
		metadata: map[string]string{
			"queueId":               testOCIQueueID,
			"region":                testOCIQueueRegion,
			"messagesEndpoint":      "https://cell-1.queue.messaging.us-ashburn-1.oci.oraclecloud.com",
			"channelId":             testOCIChannelID,
			"queueLength":           "10",
			"activationQueueLength": "3",
			"includeInFlight":       "true",
		},
		expected: &ociQueueMetadata{
			QueueID:               testOCIQueueID,
			Region:                testOCIQueueRegion,
			MessagesEndpoint:      "https://cell-1.queue.messaging.us-ashburn-1.oci.oraclecloud.com",
			ChannelID:             testOCIChannelID,
			QueueLength:           10,
			ActivationQueueLength: 3,
			IncludeInFlight:       true,
		},
	},
	{
		name:       "region from authParams",
		metadata:   map[string]string{"queueId": testOCIQueueID},
		authParams: map[string]string{"region": testOCIQueueRegion},
		expected: &ociQueueMetadata{
			QueueID:     testOCIQueueID,
			Region:      testOCIQueueRegion,
			QueueLength: 5,
		},
	},
	{
		name:     "missing queueId",
		metadata: map[string]string{"region": testOCIQueueRegion},
		isError:  true,
	},
	{
		name:     "missing region",
		metadata: map[string]string{"queueId": testOCIQueueID},
		isError:  true,
	},
	{
		name:     "invalid queueLength",
		metadata: map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "queueLength": "a"},
		isError:  true,
	},
	{
		name:     "zero queueLength",
		metadata: map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "queueLength": "0"},
		isError:  true,
	},
	{
		name:     "negative activationQueueLength",
		metadata: map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "activationQueueLength": "-1"},
		isError:  true,
	},
	{
		name:     "invalid includeInFlight",
		metadata: map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "includeInFlight": "maybe"},
		isError:  true,
	},
}

func TestOCIQueueParseMetadata(t *testing.T) {
	for _, testData := range testOCIQueueMetadata {
		t.Run(testData.name, func(t *testing.T) {
			meta, err := parseOCIQueueMetadata(&scalersconfig.ScalerConfig{
				TriggerMetadata: testData.metadata,
				AuthParams:      testData.authParams,
			})
			if testData.isError {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, testData.expected, meta)
		})
	}
}

func TestOCIQueueGetMetricSpecForScaling(t *testing.T) {
	testCases := []struct {
		name         string
		metadata     map[string]string
		triggerIndex int
		expected     string
	}{
		{
			name:         "queue only",
			metadata:     map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion},
			triggerIndex: 0,
			expected:     "s0-oci-queue-ocid1-queue-oc1-iad-amaaaaaaexamplequeue",
		},
		{
			name:         "queue with channel",
			metadata:     map[string]string{"queueId": testOCIQueueID, "region": testOCIQueueRegion, "channelId": testOCIChannelID},
			triggerIndex: 1,
			expected:     "s1-oci-queue-ocid1-queue-oc1-iad-amaaaaaaexamplequeue-channel-1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := parseOCIQueueMetadata(&scalersconfig.ScalerConfig{TriggerMetadata: tc.metadata, TriggerIndex: tc.triggerIndex})
			assert.NoError(t, err)

			scaler := ociQueueScaler{metadata: meta, logger: logr.Discard()}
			metricSpec := scaler.GetMetricSpecForScaling(context.Background())
			assert.Equal(t, tc.expected, metricSpec[0].External.Metric.Name)
		})
	}
}
