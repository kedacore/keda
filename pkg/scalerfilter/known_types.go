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

package scalerfilter

// KnownTriggerTypes lists every trigger type the operator can build. It must
// stay in sync with the switch in pkg/scaling/scalers_builder.go, which a test
// in that package enforces.
var KnownTriggerTypes = []string{
	"activemq",
	"apache-kafka",
	"arangodb",
	"artemis-queue",
	"aws-cloudwatch",
	"aws-dynamodb",
	"aws-dynamodb-streams",
	"aws-kinesis-stream",
	"aws-sqs-queue",
	"azure-app-insights",
	"azure-blob",
	"azure-cosmosdb",
	"azure-data-explorer",
	"azure-eventhub",
	"azure-log-analytics",
	"azure-monitor",
	"azure-pipelines",
	"azure-queue",
	"azure-servicebus",
	"beanstalkd",
	"cassandra",
	"clickhouse",
	"couchdb",
	"cpu",
	"cron",
	"datadog",
	"dynatrace",
	"elastic-forecast",
	"elasticsearch",
	"etcd",
	"external",
	"external-mock",
	"external-push",
	"forgejo-runner",
	"gcp-cloudtasks",
	"gcp-pubsub",
	"gcp-spanner",
	"gcp-stackdriver",
	"gcp-storage",
	"github-runner",
	"graphite",
	"huawei-cloudeye",
	"ibmmq",
	"influxdb",
	"kafka",
	"kubernetes-resource",
	"kubernetes-workload",
	"liiklus",
	"loki",
	"memory",
	"metrics-api",
	"mongodb",
	"mssql",
	"mysql",
	"nats-jetstream",
	"new-relic",
	"nsq",
	"opensearch",
	"openstack-metric",
	"openstack-swift",
	"postgresql",
	"predictkube",
	"prometheus",
	"pulsar",
	"rabbitmq",
	"redis",
	"redis-cluster",
	"redis-cluster-streams",
	"redis-sentinel",
	"redis-sentinel-streams",
	"redis-streams",
	"selenium-grid",
	"solace-direct-messaging",
	"solace-event-queue",
	"solarwinds",
	"solr",
	"splunk",
	"splunk-observability",
	"sumologic",
	"temporal",
}
