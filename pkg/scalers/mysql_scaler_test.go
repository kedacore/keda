package scalers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-sql-driver/mysql"
	"go.uber.org/atomic"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

var testMySQLResolvedEnv = map[string]string{
	"MYSQL_USERNAME": "test_username",
	"MYSQL_PASSWORD": "pass",
	"MYSQL_CONN_STR": "user@tcp(http://my.mysql.dev:3306)/stats_db",
}

type parseMySQLMetadataTestData struct {
	metadata    map[string]string
	resolvedEnv map[string]string
	authParams  map[string]string
	raisesError bool
}

type mySQLMetricIdentifier struct {
	metadataTestData *parseMySQLMetadataTestData
	triggerIndex     int
	metricName       string
}

var testMySQLMetadata = []parseMySQLMetadataTestData{
	// No metadata
	{
		metadata:    map[string]string{},
		authParams:  map[string]string{},
		resolvedEnv: testMySQLResolvedEnv,
		raisesError: true,
	},
	// connectionString
	{
		metadata:    map[string]string{"query": "query", "queryValue": "12", "connectionStringFromEnv": "MYSQL_CONN_STR"},
		authParams:  map[string]string{},
		resolvedEnv: testMySQLResolvedEnv,
		raisesError: false,
	},
	// Params instead of conn str
	{
		metadata:    map[string]string{"query": "query", "queryValue": "12", "host": "test_host", "port": "test_port", "username": "test_username", "passwordFromEnv": "MYSQL_PASSWORD", "dbName": "test_dbname"},
		authParams:  map[string]string{},
		resolvedEnv: testMySQLResolvedEnv,
		raisesError: false,
	},
	// Params instead of conn str with userFromEnv
	{
		metadata:    map[string]string{"query": "query", "queryValue": "12", "host": "test_host", "port": "test_port", "usernameFromEnv": "MYSQL_USERNAME", "passwordFromEnv": "MYSQL_PASSWORD", "dbName": "test_dbname"},
		authParams:  map[string]string{},
		resolvedEnv: testMySQLResolvedEnv,
		raisesError: false,
	},
	// Params from trigger authentication
	{
		metadata:    map[string]string{"query": "query", "queryValue": "12"},
		authParams:  map[string]string{"host": "test_host", "port": "test_port", "username": "test_username", "password": "MYSQL_PASSWORD", "dbName": "test_dbname"},
		resolvedEnv: testMySQLResolvedEnv,
		raisesError: false,
	},
	// Invalid activationQueryValue
	{
		metadata:    map[string]string{"query": "query", "queryValue": "12", "activationQueryValue": "AA"},
		authParams:  map[string]string{"host": "test_host", "port": "test_port", "username": "test_username", "password": "MYSQL_PASSWORD", "dbName": "test_dbname"},
		resolvedEnv: testMySQLResolvedEnv,
		raisesError: true,
	},
	// No username provided in authParams, metadata, resolvedEnv
	{
		metadata:    map[string]string{"query": "query", "queryValue": "12", "activationQueryValue": "AA"},
		authParams:  map[string]string{"host": "test_host", "port": "test_port", "password": "MYSQL_PASSWORD", "dbName": "test_dbname"},
		resolvedEnv: map[string]string{},
		raisesError: true,
	},
}

var mySQLMetricIdentifiers = []mySQLMetricIdentifier{
	{metadataTestData: &testMySQLMetadata[1], triggerIndex: 0, metricName: "s0-mysql-stats_db"},
	{metadataTestData: &testMySQLMetadata[2], triggerIndex: 1, metricName: "s1-mysql-test_dbname"},
}

func TestParseMySQLMetadata(t *testing.T) {
	for _, testData := range testMySQLMetadata {
		_, err := parseMySQLMetadata(&scalersconfig.ScalerConfig{ResolvedEnv: testMySQLResolvedEnv, TriggerMetadata: testData.metadata, AuthParams: testData.authParams})
		if err != nil && !testData.raisesError {
			t.Error("Expected success but got error", err)
		}
		if err == nil && testData.raisesError {
			t.Error("Expected error but got success")
		}
	}
}

func TestMySQLConnectionStringValidation(t *testing.T) {
	for _, tt := range []struct {
		name    string
		dsn     string
		fromEnv bool
		wantErr string
	}{
		{name: "default", dsn: "/metrics"},
		{name: "disabled", dsn: "/metrics?allowAllFiles=false"},
		{name: "disabled from environment", dsn: "/metrics?allowAllFiles=0", fromEnv: true},
		{name: "enabled", dsn: "/metrics?allowAllFiles=true", wantErr: "mysql connectionString must not set 'allowAllFiles': local file access is not permitted"},
		{name: "enabled from environment", dsn: "/metrics?allowAllFiles=1", fromEnv: true, wantErr: "mysql connectionString must not set 'allowAllFiles': local file access is not permitted"},
		{name: "malformed", dsn: "/metrics?timeout=not-a-duration", wantErr: "invalid mysql DSN"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := &scalersconfig.ScalerConfig{TriggerMetadata: map[string]string{"query": "SELECT 1", "queryValue": "1"}}
			if tt.fromEnv {
				config.TriggerMetadata["connectionStringFromEnv"] = "MYSQL_DSN"
				config.ResolvedEnv = map[string]string{"MYSQL_DSN": tt.dsn}
			} else {
				config.AuthParams = map[string]string{"connectionString": tt.dsn}
			}
			meta, err := parseMySQLMetadata(config)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Errorf("got %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if meta.ConnectionString != tt.dsn {
				t.Error("valid connection string was changed")
			}
		})
	}
}

func TestNewMySQLScalerRejectsAllowAllFilesBeforeDial(t *testing.T) {
	network := t.Name()
	dialErr := errors.New("test dial reached")
	var dials atomic.Int32
	mysql.RegisterDialContext(network, func(context.Context, string) (net.Conn, error) {
		dials.Add(1)
		return nil, dialErr
	})
	t.Cleanup(func() { mysql.DeregisterDialContext(network) })

	dsn := network + "(unused)/metrics"
	config := &scalersconfig.ScalerConfig{
		TriggerMetadata: map[string]string{"query": "SELECT 1", "queryValue": "1", "connectionStringFromEnv": "MYSQL_DSN"},
		ResolvedEnv:     map[string]string{"MYSQL_DSN": dsn + "?allowAllFiles=false"},
	}
	// First prove that the permitted fallback reaches the recording dialer.
	if _, err := NewMySQLScaler(config); !errors.Is(err, dialErr) {
		t.Fatalf("permitted configuration: got %v, want the test dial error", err)
	}
	if dials.Swap(0) == 0 {
		t.Fatal("permitted configuration made no dial attempts")
	}

	config.AuthParams = map[string]string{"connectionString": dsn + "?allowAllFiles=true"}
	scaler, err := NewMySQLScaler(config)
	if scaler != nil {
		t.Error("rejected configuration returned a scaler")
	}
	const wantErr = "error parsing MySQL metadata: mysql connectionString must not set 'allowAllFiles': local file access is not permitted"
	if err == nil || err.Error() != wantErr {
		t.Errorf("got %v, want %q", err, wantErr)
	}
	if got := dials.Load(); got != 0 {
		t.Errorf("rejected configuration made %d dial attempts, want 0", got)
	}
}

func TestMySQLOpenErrorRedaction(t *testing.T) {
	var logs bytes.Buffer
	logger := logr.FromSlogHandler(slog.NewTextHandler(&logs, nil))
	_, err := newMySQLConnection(&mySQLMetadata{ConnectionString: "/metrics?timeout=not-a-duration"}, logger)
	if err == nil || err.Error() != "invalid mysql DSN" {
		t.Errorf("expected a value-free parse error, got %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "invalid mysql DSN") || strings.Contains(got, "not-a-duration") {
		t.Error("expected the log to contain a value-free parse error")
	}
}

func TestMetadataToConnectionStrUseConnStr(t *testing.T) {
	// Use existing ConnStr
	testMeta := map[string]string{"query": "query", "queryValue": "12", "connectionStringFromEnv": "MYSQL_CONN_STR"}
	meta, _ := parseMySQLMetadata(&scalersconfig.ScalerConfig{ResolvedEnv: testMySQLResolvedEnv, TriggerMetadata: testMeta, AuthParams: map[string]string{}})
	connStr := metadataToConnectionStr(meta)
	if connStr != testMySQLResolvedEnv["MYSQL_CONN_STR"] {
		t.Error("Expected success")
	}
}

func TestMetadataToConnectionStrBuildNew(t *testing.T) {
	// Build new ConnStr
	expected := "test_username:pass@tcp(test_host:test_port)/test_dbname"
	testMeta := map[string]string{"query": "query", "queryValue": "12", "host": "test_host", "port": "test_port", "username": "test_username", "passwordFromEnv": "MYSQL_PASSWORD", "dbName": "test_dbname"}
	meta, _ := parseMySQLMetadata(&scalersconfig.ScalerConfig{ResolvedEnv: testMySQLResolvedEnv, TriggerMetadata: testMeta, AuthParams: map[string]string{}})
	connStr := metadataToConnectionStr(meta)
	if connStr != expected {
		t.Errorf("%s != %s", expected, connStr)
	}
}

func TestMySQLGetMetricSpecForScaling(t *testing.T) {
	for _, testData := range mySQLMetricIdentifiers {
		meta, err := parseMySQLMetadata(&scalersconfig.ScalerConfig{ResolvedEnv: testData.metadataTestData.resolvedEnv, TriggerMetadata: testData.metadataTestData.metadata, AuthParams: nil, TriggerIndex: testData.triggerIndex})
		if err != nil {
			t.Fatal("Could not parse metadata:", err)
		}
		if meta.MetricName != testData.metricName {
			t.Error("Wrong External metric source name:", meta.MetricName)
		}
	}
}
