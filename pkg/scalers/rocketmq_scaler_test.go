package scalers

import (
	"testing"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

type parseRocketMQMetadataTestData struct {
	metadata      map[string]string
	isError       bool
	endpoints     []string
	topic         string
	consumerGroup string
	msgLag        int64
}

var parseRocketMQMetadataTestDataset = []parseRocketMQMetadataTestData{
	// failure, no endpoints
	{map[string]string{}, true, nil, "", "", 0},
	// failure, no topic
	{map[string]string{"endpoints": "localhost:9876"}, true, nil, "", "", 0},
	// failure, no consumerGroup
	{map[string]string{"endpoints": "localhost:9876", "topic": "test-topic"}, true, nil, "test-topic", "", 0},
	// success
	{map[string]string{"endpoints": "localhost:9876", "topic": "test-topic", "consumerGroup": "test-group"}, false, []string{"localhost:9876"}, "test-topic", "test-group", 10},
	// success with custom lag threshold
	{map[string]string{"endpoints": "localhost:9876", "topic": "test-topic", "consumerGroup": "test-group", "msgLagThreshold": "50"}, false, []string{"localhost:9876"}, "test-topic", "test-group", 50},
	// success with auth params
	{map[string]string{"endpoints": "localhost:9876", "topic": "test-topic", "consumerGroup": "test-group", "accessKey": "ak", "secretKey": "sk"}, false, []string{"localhost:9876"}, "test-topic", "test-group", 10},
}

func TestParseRocketMQMetadata(t *testing.T) {
	for _, testData := range parseRocketMQMetadataTestDataset {
		config := &scalersconfig.ScalerConfig{
			TriggerMetadata: testData.metadata,
			AuthParams:      map[string]string{},
		}

		meta, err := parseRocketMQMetadata(config)

		if testData.isError {
			if err == nil {
				t.Errorf("Expected error but got nil for metadata: %v", testData.metadata)
			}
			continue
		}

		if err != nil {
			t.Errorf("Unexpected error for metadata %v: %v", testData.metadata, err)
			continue
		}

		if meta.Topic != testData.topic {
			t.Errorf("Expected topic %q, got %q", testData.topic, meta.Topic)
		}
		if meta.ConsumerGroup != testData.consumerGroup {
			t.Errorf("Expected consumerGroup %q, got %q", testData.consumerGroup, meta.ConsumerGroup)
		}
		if len(meta.Endpoints) != len(testData.endpoints) {
			t.Errorf("Expected %d endpoints, got %d", len(testData.endpoints), len(meta.Endpoints))
		}
		for i, ep := range testData.endpoints {
			if meta.Endpoints[i] != ep {
				t.Errorf("Expected endpoint %q at index %d, got %q", ep, i, meta.Endpoints[i])
			}
		}
		if meta.MsgLagThreshold != testData.msgLag {
			t.Errorf("Expected msgLagThreshold %d, got %d", testData.msgLag, meta.MsgLagThreshold)
		}
	}
}
