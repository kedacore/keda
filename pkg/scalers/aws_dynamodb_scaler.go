package scalers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/go-logr/logr"
	"go.mongodb.org/mongo-driver/v2/bson"
	v2 "k8s.io/api/autoscaling/v2"
	"k8s.io/metrics/pkg/apis/external_metrics"

	awsutils "github.com/kedacore/keda/v2/pkg/scalers/aws"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
	kedautil "github.com/kedacore/keda/v2/pkg/util"
)

type awsDynamoDBScaler struct {
	metricType v2.MetricTargetType
	metadata   *awsDynamoDBMetadata
	dbClient   dynamodb.QueryAPIClient
	httpClient *http.Client
	logger     logr.Logger
}

type awsDynamoDBMetadata struct {
	awsAuthorization          awsutils.AuthorizationMetadata
	expressionAttributeValues map[string]types.AttributeValue
	expressionAttributeNames  map[string]string
	triggerIndex              int
	metricName                string
	TableName                 string `keda:"name=tableName, order=triggerMetadata"`
	AwsRegion                 string `keda:"name=awsRegion, order=triggerMetadata;authParams"`
	AwsEndpoint               string `keda:"name=awsEndpoint, order=triggerMetadata, optional"`
	KeyConditionExpression    string `keda:"name=keyConditionExpression, order=triggerMetadata"`
	IndexName                 string `keda:"name=indexName, order=triggerMetadata, optional"`
	TargetValue               int64  `keda:"name=targetValue, order=triggerMetadata, optional, default=-1"`
	ActivationTargetValue     int64  `keda:"name=activationTargetValue, order=triggerMetadata, default=0"`
	FilterExpression          string `keda:"name=filterExpression, order=triggerMetadata, optional"`

	IdentityOwner string `keda:"name=identityOwner, order=triggerMetadata, optional"`

	ExpressionAttributeNames  string `keda:"name=expressionAttributeNames, order=triggerMetadata"`
	ExpressionAttributeValues string `keda:"name=expressionAttributeValues, order=triggerMetadata"`
}

func NewAwsDynamoDBScaler(ctx context.Context, config *scalersconfig.ScalerConfig) (Scaler, error) {
	metricType, err := GetMetricTargetType(config)
	if err != nil {
		return nil, fmt.Errorf("error getting scaler metric type: %w", err)
	}

	meta, err := parseAwsDynamoDBMetadata(config)
	if err != nil {
		return nil, fmt.Errorf("error parsing DynamoDb metadata: %w", err)
	}
	httpClient := awsutils.NewHTTPClient()
	dbClient, err := createDynamoDBClient(ctx, meta, httpClient)
	if err != nil {
		return nil, fmt.Errorf("error when creating dynamodb client: %w", err)
	}
	return &awsDynamoDBScaler{
		metricType: metricType,
		metadata:   meta,
		dbClient:   dbClient,
		httpClient: httpClient,
		logger:     InitializeLogger(config, "aws_dynamodb_scaler"),
	}, nil
}

var (
	ErrAwsDynamoNoTargetValue = errors.New("no targetValue given")
	// ErrAwsDynamoInvalidExpressionAttributeValues is returned when "expressionAttributeNames" is missing an invalid JSON.
	ErrAwsDynamoInvalidExpressionAttributeValues = errors.New("invalid expressionAttributeValues")
	// ErrAwsDynamoNoExpressionAttributeValues is returned when "expressionAttributeValues" is missing from the config.
	ErrAwsDynamoNoExpressionAttributeValues = errors.New("no expressionAttributeValues given")
	// ErrAwsDynamoInvalidExpressionAttributeNames is returned when "expressionAttributeNames" is an invalid JSON.
	ErrAwsDynamoInvalidExpressionAttributeNames = errors.New("invalid expressionAttributeNames")
	// ErrAwsDynamoEmptyExpressionAttributeNames is returned when "expressionAttributeNames" is empty.
	ErrAwsDynamoEmptyExpressionAttributeNames = errors.New("empty map")
	// ErrAwsDynamoNoExpressionAttributeNames is returned when "expressionAttributeNames" is missing from the config.
	ErrAwsDynamoNoExpressionAttributeNames = errors.New("no expressionAttributeNames given")
)

func parseAwsDynamoDBMetadata(config *scalersconfig.ScalerConfig) (*awsDynamoDBMetadata, error) {
	meta := &awsDynamoDBMetadata{}
	if err := config.TypedConfig(meta); err != nil {
		return nil, fmt.Errorf("error parsing DynamoDb metadata: %w", err)
	}

	if meta.ExpressionAttributeNames != "" {
		names, err := json2Map(meta.ExpressionAttributeNames)
		if err != nil {
			return nil, fmt.Errorf("error parsing expressionAttributeNames: %w", err)
		}
		meta.expressionAttributeNames = names
	} else {
		return nil, ErrAwsDynamoNoExpressionAttributeNames
	}

	if meta.ExpressionAttributeValues != "" {
		values, err := json2DynamoMap(meta.ExpressionAttributeValues)
		if err != nil {
			return nil, fmt.Errorf("error parsing expressionAttributeValues: %w", err)
		}
		meta.expressionAttributeValues = values
	} else {
		return nil, ErrAwsDynamoNoExpressionAttributeValues
	}

	if meta.TargetValue == -1 && config.AsMetricSource {
		meta.TargetValue = 0
	} else if meta.TargetValue == -1 && !config.AsMetricSource {
		return nil, ErrAwsDynamoNoTargetValue
	}

	auth, err := awsutils.GetAwsAuthorization(config.TriggerUniqueKey, meta.AwsRegion, config.PodIdentity, config.TriggerMetadata, config.AuthParams, config.ResolvedEnv, config.ServiceAccountTokenProvider)
	if err != nil {
		return nil, err
	}

	meta.awsAuthorization = auth
	meta.triggerIndex = config.TriggerIndex

	meta.metricName = GenerateMetricNameWithIndex(config.TriggerIndex,
		kedautil.NormalizeString(fmt.Sprintf("aws-dynamodb-%s", meta.TableName)))

	return meta, nil
}

func createDynamoDBClient(ctx context.Context, metadata *awsDynamoDBMetadata, httpClient *http.Client) (*dynamodb.Client, error) {
	cfg, err := awsutils.GetAwsConfig(ctx, metadata.awsAuthorization)
	if err != nil {
		return nil, err
	}

	return dynamodb.NewFromConfig(*cfg, func(options *dynamodb.Options) {
		if metadata.AwsEndpoint != "" {
			options.BaseEndpoint = aws.String(metadata.AwsEndpoint)
		}
		if httpClient != nil {
			options.HTTPClient = httpClient
		}
	}), nil
}

func (s *awsDynamoDBScaler) GetMetricsAndActivity(ctx context.Context, metricName string) ([]external_metrics.ExternalMetricValue, bool, error) {
	metricValue, err := s.GetQueryMetrics(ctx)
	if err != nil {
		s.logger.Error(err, "Error getting metric value")
		return []external_metrics.ExternalMetricValue{}, false, err
	}

	metric := GenerateMetricInMili(metricName, metricValue)

	return []external_metrics.ExternalMetricValue{metric}, metricValue > float64(s.metadata.ActivationTargetValue), nil
}

func (s *awsDynamoDBScaler) GetMetricSpecForScaling(context.Context) []v2.MetricSpec {
	externalMetric := &v2.ExternalMetricSource{
		Metric: v2.MetricIdentifier{
			Name: s.metadata.metricName,
		},
		Target: GetMetricTarget(s.metricType, s.metadata.TargetValue),
	}
	metricSpec := v2.MetricSpec{External: externalMetric, Type: externalMetricType}

	return []v2.MetricSpec{
		metricSpec,
	}
}

func (s *awsDynamoDBScaler) Close(context.Context) error {
	awsutils.ClearAwsConfig(s.metadata.awsAuthorization)
	if s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
	return nil
}

func (s *awsDynamoDBScaler) GetQueryMetrics(ctx context.Context) (float64, error) {
	dimensions := dynamodb.QueryInput{
		TableName:                 aws.String(s.metadata.TableName),
		KeyConditionExpression:    aws.String(s.metadata.KeyConditionExpression),
		ExpressionAttributeNames:  s.metadata.expressionAttributeNames,
		ExpressionAttributeValues: s.metadata.expressionAttributeValues,
	}

	if len(s.metadata.FilterExpression) > 0 {
		dimensions.FilterExpression = aws.String(s.metadata.FilterExpression)
	}

	if s.metadata.IndexName != "" {
		dimensions.IndexName = aws.String(s.metadata.IndexName)
	}

	// A DynamoDB Query returns at most 1 MB of data per call, so the result set
	// can span multiple pages. Follow LastEvaluatedKey and sum the per-page
	// counts, otherwise the scaler only sees the first page and undercounts the
	// matching items, leading to under-scaling.
	// Only the count is used, so ask DynamoDB to omit the item payloads.
	dimensions.Select = types.SelectCount
	// Each page's Count fits in an int32, but the total across pages may not.
	var itemCount int64
	paginator := dynamodb.NewQueryPaginator(s.dbClient, &dimensions)
	for paginator.HasMorePages() {
		res, err := paginator.NextPage(ctx)
		if err != nil {
			s.logger.Error(err, "Failed to get output")
			return 0, err
		}
		itemCount += int64(res.Count)
	}

	return float64(itemCount), nil
}

// json2Map convert Json to map[string]string
func json2Map(js string) (m map[string]string, err error) {
	err = bson.UnmarshalExtJSON([]byte(js), true, &m)
	if err != nil {
		return nil, errors.Join(ErrAwsDynamoInvalidExpressionAttributeNames, err)
	}

	if len(m) == 0 {
		return nil, ErrAwsDynamoEmptyExpressionAttributeNames
	}
	return m, err
}

// json2DynamoMap converts Json to map[string]types.AttributeValue
func json2DynamoMap(js string) (map[string]types.AttributeValue, error) {
	var valueMap map[string]any
	err := json.Unmarshal([]byte(js), &valueMap)
	if err != nil {
		return nil, err
	}
	attributeValues := make(map[string]types.AttributeValue)

	// Iterate through the input map and convert values to AttributeValues
	for k, v := range valueMap {
		av, err := attributeValueFromInterface(v)
		if err != nil {
			return nil, err
		}
		attributeValues[k] = av
	}
	return attributeValues, nil
}

func attributeValueFromInterface(value any) (types.AttributeValue, error) {
	var err error
	switch v := value.(type) {
	case map[string]any:
		// Check the nested map to determine the data type
		for dataType, val := range v {
			switch dataType {
			case "S":
				s, ok := val.(string)
				if !ok {
					return nil, ErrAwsDynamoInvalidExpressionAttributeValues
				}
				return &types.AttributeValueMemberS{Value: s}, nil
			case "N":
				switch av := val.(type) {
				case string:
					return &types.AttributeValueMemberN{Value: av}, nil
				default:
					return nil, ErrAwsDynamoInvalidExpressionAttributeValues
				}
			case "BOOL":
				b, ok := val.(bool)
				if !ok {
					return nil, ErrAwsDynamoInvalidExpressionAttributeValues
				}
				return &types.AttributeValueMemberBOOL{Value: b}, nil
			case "B":
				s, ok := val.(string)
				if !ok {
					return nil, ErrAwsDynamoInvalidExpressionAttributeValues
				}
				return &types.AttributeValueMemberB{Value: []byte(s)}, nil
			case "L":
				listValues, ok := val.([]any)
				if !ok {
					return nil, ErrAwsDynamoInvalidExpressionAttributeValues
				}
				list := make([]types.AttributeValue, len(listValues))
				for i, listVal := range listValues {
					list[i], err = attributeValueFromInterface(listVal)
					if err != nil {
						return nil, err
					}
				}
				return &types.AttributeValueMemberL{Value: list}, nil
			case "M":
				mapValues, ok := val.(map[string]any)
				if !ok {
					return nil, ErrAwsDynamoInvalidExpressionAttributeValues
				}
				m := make(map[string]types.AttributeValue)
				for mapKey, mapVal := range mapValues {
					mapAttr, err := attributeValueFromInterface(mapVal)
					if err != nil {
						return nil, err
					}
					m[mapKey] = mapAttr
				}
				return &types.AttributeValueMemberM{Value: m}, nil
			case "NULL":
				return &types.AttributeValueMemberNULL{Value: true}, nil
			default:
				return nil, fmt.Errorf("unsupported data type for attribute value: %s", dataType)
			}
		}
	default:
		return nil, fmt.Errorf("unsupported data type for attribute value")
	}
	return nil, ErrAwsDynamoInvalidExpressionAttributeValues
}
