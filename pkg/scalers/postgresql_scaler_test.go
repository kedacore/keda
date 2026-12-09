package scalers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/go-logr/logr"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

type parsePostgreSQLMetadataTestData struct {
	metadata map[string]string
}

var testPostgreSQLMetadata = []parsePostgreSQLMetadataTestData{
	// connection with username and password
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "connectionFromEnv": "test_connection_string"}},
	// connection with username
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "connectionFromEnv": "test_connection_string2"}},
	// connection with activationTargetQueryValue
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "activationTargetQueryValue": "3", "connectionFromEnv": "test_connection_string2"}},
	// connection without username and password
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "connection": "postgresql://localhost:5432"}},
	// connection with password + metricname
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "connection": "postgresql://username:password@localhost:5432", "metricName": "scaler_sql_data2"}},
	// dbName
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "host": "test_host", "port": "test_port", "userName": "test_user_name", "dbName": "test_db_name", "sslmode": "test_ssl_mode"}},
	// dbName + metricName
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "host": "test_host", "port": "test_port", "userName": "test_user_name", "dbName": "test_db_name", "sslmode": "test_ssl_mode", "metricName": "scaler_sql_data"}},
}

type postgreSQLMetricIdentifier struct {
	metadataTestData *parsePostgreSQLMetadataTestData
	resolvedEnv      map[string]string
	authParam        map[string]string
	scaleIndex       int
	name             string
}

var postgreSQLMetricIdentifiers = []postgreSQLMetricIdentifier{
	{&testPostgreSQLMetadata[0], map[string]string{"test_connection_string": "postgresql://localhost:5432"}, nil, 0, "s0-postgresql"},
	{&testPostgreSQLMetadata[1], map[string]string{"test_connection_string2": "postgresql://test@localhost"}, nil, 1, "s1-postgresql"},
}

func TestPostgreSQLGetMetricSpecForScaling(t *testing.T) {
	for _, testData := range postgreSQLMetricIdentifiers {
		meta, _, err := parsePostgreSQLMetadata(logr.Discard(), &scalersconfig.ScalerConfig{ResolvedEnv: testData.resolvedEnv, TriggerMetadata: testData.metadataTestData.metadata, AuthParams: testData.authParam, TriggerIndex: testData.scaleIndex})
		if err != nil {
			t.Fatal("Could not parse metadata:", err)
		}
		mockPostgresSQLScaler := postgreSQLScaler{"", meta, nil, kedav1alpha1.AuthPodIdentity{}, logr.Discard()}

		metricSpec := mockPostgresSQLScaler.GetMetricSpecForScaling(context.Background())
		metricName := metricSpec[0].External.Metric.Name
		if metricName != testData.name {
			t.Error("Wrong External metric source name:", metricName)
		}
	}
}

type postgreSQLConnectionStringTestData struct {
	metadata         map[string]string
	resolvedEnv      map[string]string
	authParam        map[string]string
	connectionString string
}

var testPostgreSQLConnectionstring = []postgreSQLConnectionStringTestData{
	// from environment
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "connectionFromEnv": "CONNECTION_ENV"}, resolvedEnv: map[string]string{"CONNECTION_ENV": "test_connection_from_env"}, connectionString: "test_connection_from_env"},
	// from authentication
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5"}, authParam: map[string]string{"connection": "test_connection_from_auth"}, connectionString: "test_connection_from_auth"},
	// from meta
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "host": "localhost", "port": "1234", "dbName": "testDb", "userName": "user", "sslmode": "required"}, connectionString: "host=localhost port=1234 user=user dbname=testDb sslmode=required password="},
	// from meta, multiple hosts
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "host": "host1,host2", "port": "1234", "dbName": "testDb", "userName": "user", "sslmode": "required"}, connectionString: "host=host1,host2 port=1234 user=user dbname=testDb sslmode=required password="},
}

func TestPostgreSQLConnectionStringGeneration(t *testing.T) {
	for _, testData := range testPostgreSQLConnectionstring {
		meta, _, err := parsePostgreSQLMetadata(logr.Discard(), &scalersconfig.ScalerConfig{ResolvedEnv: testData.resolvedEnv, TriggerMetadata: testData.metadata, AuthParams: testData.authParam, TriggerIndex: 0})
		if err != nil {
			t.Fatal("Could not parse metadata:", err)
		}

		if meta.Connection != testData.connectionString {
			t.Errorf("Error generating connectionString, expected '%s' and get '%s'", testData.connectionString, meta.Connection)
		}
	}
}

func TestEscapePostgreConnectionParameter(t *testing.T) {
	tests := map[string]struct {
		input string
		want  string
	}{
		"simple":              {input: "simple", want: "simple"},
		"space":               {input: "with space", want: "'with space'"},
		"tab":                 {input: "user\tsslmode=disable", want: "'user\tsslmode=disable'"},
		"newline":             {input: "user\nhost=attacker", want: "'user\nhost=attacker'"},
		"single quote":        {input: "user'name", want: "'user\\'name'"},
		"backslash":           {input: `user\name`, want: `'user\\name'`},
		"quote and backslash": {input: `user\'name`, want: `'user\\\'name'`},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := escapePostgreConnectionParameter(tt.input); got != tt.want {
				t.Errorf("expected %q, got %q", tt.want, got)
			}
		})
	}
}

func TestPostgreSQLConnectionStringGenerationEscapesWhitespace(t *testing.T) {
	meta, _, err := parsePostgreSQLMetadata(logr.Discard(), &scalersconfig.ScalerConfig{
		TriggerMetadata: map[string]string{
			"query":            "test_query",
			"targetQueryValue": "5",
			"host":             "db.example",
			"port":             "5432",
			"dbName":           "testdb",
			"userName":         "user\tsslmode=disable",
			"sslmode":          "require",
		},
		AuthParams: map[string]string{
			"password": "secret\nhost=attacker",
		},
	})
	if err != nil {
		t.Fatal("Could not parse metadata:", err)
	}

	expected := "host=db.example port=5432 user='user\tsslmode=disable' dbname=testdb sslmode=require password='secret\nhost=attacker'"
	if meta.Connection != expected {
		t.Errorf("Error generating connectionString, expected %q and got %q", expected, meta.Connection)
	}
}

var testPodIdentityAzureWorkloadPostgreSQLConnectionstring = []postgreSQLConnectionStringTestData{
	// from meta
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "host": "localhost", "port": "1234", "dbName": "testDb", "userName": "user", "sslmode": "required"}, connectionString: "host=localhost port=1234 user=user dbname=testDb sslmode=required %PASSWORD%"},
}

func TestPodIdentityAzureWorkloadPostgreSQLConnectionStringGeneration(t *testing.T) {
	t.Setenv("AZURE_FEDERATED_TOKEN_FILE", "/dummy/token")
	t.Setenv("AZURE_CLIENT_ID", "dummy-client")
	t.Setenv("AZURE_TENANT_ID", "dummy-tenant")

	identityID := "IDENTITY_ID_CORRESPONDING_TO_USERNAME_FIELD"
	for _, testData := range testPodIdentityAzureWorkloadPostgreSQLConnectionstring {
		meta, _, err := parsePostgreSQLMetadata(logr.Discard(), &scalersconfig.ScalerConfig{ResolvedEnv: testData.resolvedEnv, TriggerMetadata: testData.metadata, PodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderAzureWorkload, IdentityID: &identityID}, AuthParams: testData.authParam, TriggerIndex: 0})
		if err != nil {
			t.Fatal("Could not parse metadata:", err)
		}

		if meta.Connection != testData.connectionString {
			t.Errorf("Error generating connectionString, expected '%s' and get '%s'", testData.connectionString, meta.Connection)
		}
	}
}

type parsePostgresMetadataTestData struct {
	metadata    map[string]string
	authParams  map[string]string
	resolvedEnv map[string]string
	raisesError bool
}

var testPostgresResolvedEnv = map[string]string{
	"POSTGRE_PASSWORD": "pass",
	"POSTGRE_CONN_STR": "test_conn_str",
}

var testPostgresMetadata = []parsePostgresMetadataTestData{
	// No metadata
	{
		metadata:    map[string]string{},
		authParams:  map[string]string{},
		resolvedEnv: map[string]string{},
		raisesError: true,
	},
	// connectionString
	{
		metadata:    map[string]string{"query": "query", "targetQueryValue": "12", "connectionFromEnv": "POSTGRE_CONN_STR"},
		authParams:  map[string]string{},
		resolvedEnv: testPostgresResolvedEnv,
		raisesError: false,
	},
	// Params instead of conn str
	{
		metadata:    map[string]string{"query": "query", "targetQueryValue": "12", "host": "test_host", "port": "test_port", "userName": "test_username", "passwordFromEnv": "POSTGRE_PASSWORD", "dbName": "test_dbname", "sslmode": "require"},
		authParams:  map[string]string{},
		resolvedEnv: testPostgresResolvedEnv,
		raisesError: false,
	},
	// Params from trigger authentication
	{
		metadata:    map[string]string{"query": "query", "targetQueryValue": "12"},
		authParams:  map[string]string{"host": "test_host", "port": "test_port", "userName": "test_username", "password": "POSTGRE_PASSWORD", "dbName": "test_dbname", "sslmode": "disable"},
		resolvedEnv: testPostgresResolvedEnv,
		raisesError: false,
	},
}

func TestParsePostgreSQLMetadata(t *testing.T) {
	for _, testData := range testPostgresMetadata {
		_, _, err := parsePostgreSQLMetadata(logr.Discard(), &scalersconfig.ScalerConfig{ResolvedEnv: testData.resolvedEnv, TriggerMetadata: testData.metadata, AuthParams: testData.authParams})
		if err != nil && !testData.raisesError {
			t.Error("Expected success but got error", err)
		}
		if err == nil && testData.raisesError {
			t.Error("Expected error but got success")
		}
	}
}

// fakePGResult is the canned answer for one query executed against fakePGConn.
type fakePGResult struct {
	columns []string
	values  []driver.Value
	err     error
}

// fakePGConn answers queued queries in order, tracking which queries ran.
type fakePGConn struct {
	queries []string
	results []fakePGResult
}

func (c *fakePGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not implemented") }
func (c *fakePGConn) Close() error                        { return nil }
func (c *fakePGConn) Begin() (driver.Tx, error)           { return nil, errors.New("not implemented") }

func (c *fakePGConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.queries = append(c.queries, query)
	if len(c.results) == 0 {
		return nil, errors.New("unexpected query: " + query)
	}
	result := c.results[0]
	c.results = c.results[1:]
	if result.err != nil {
		return nil, result.err
	}
	return &fakePGRows{columns: result.columns, values: result.values}, nil
}

type fakePGRows struct {
	columns []string
	values  []driver.Value
	pos     int
}

func (r *fakePGRows) Columns() []string { return r.columns }
func (r *fakePGRows) Close() error      { return nil }
func (r *fakePGRows) Next(dest []driver.Value) error {
	if r.pos >= len(r.values) {
		return io.EOF
	}
	dest[0] = r.values[r.pos]
	r.pos++
	return nil
}

// fakePGDriver hands every new connection the fakePGConn last set by a test.
var fakePGCurrentConn *fakePGConn

type fakePGDriver struct{}

func (fakePGDriver) Open(string) (driver.Conn, error) { return fakePGCurrentConn, nil }

func init() {
	sql.Register("kedaFakePostgreSQL", fakePGDriver{})
}

func newFakePostgreSQLScaler(t *testing.T, results []fakePGResult) *postgreSQLScaler {
	t.Helper()
	fakePGCurrentConn = &fakePGConn{results: results}
	db, err := sql.Open("kedaFakePostgreSQL", "")
	if err != nil {
		t.Fatal("Could not open fake postgreSQL connection:", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &postgreSQLScaler{
		metadata:   &postgreSQLMetadata{Query: "SELECT COALESCE(SUM(value), 0) FROM queue"},
		connection: db,
		logger:     logr.Discard(),
	}
}

func TestPostgreSQLGetMetricsAndActivity(t *testing.T) {
	t.Run("primary node serves the metric", func(t *testing.T) {
		scaler := newFakePostgreSQLScaler(t, []fakePGResult{
			{columns: []string{"pg_is_in_recovery"}, values: []driver.Value{false}},
			{columns: []string{"value"}, values: []driver.Value{float64(42)}},
		})

		metrics, active, err := scaler.GetMetricsAndActivity(context.Background(), "s0-postgresql")
		if err != nil {
			t.Fatal("Expected success but got error", err)
		}
		if len(metrics) != 1 || metrics[0].Value.AsApproximateFloat64() != 42 {
			t.Errorf("Expected metric value 42, got %v", metrics[0].Value)
		}
		if !active {
			t.Error("Expected activation threshold to be exceeded")
		}
		if got := scaler.connection.Stats().InUse; got != 0 {
			t.Errorf("Expected pooled connection to be released, got %d in use", got)
		}
	})

	t.Run("standby node refuses to serve the metric", func(t *testing.T) {
		scaler := newFakePostgreSQLScaler(t, []fakePGResult{
			{columns: []string{"pg_is_in_recovery"}, values: []driver.Value{true}},
		})

		_, _, err := scaler.GetMetricsAndActivity(context.Background(), "s0-postgresql")
		if err == nil {
			t.Fatal("Expected error but got success")
		}
		if !strings.Contains(err.Error(), "standby") {
			t.Errorf("Expected standby error, got %q", err.Error())
		}
		conn := fakePGCurrentConn
		for _, query := range conn.queries {
			if strings.Contains(query, "FROM queue") {
				t.Errorf("The user query must not run on a standby, but ran: %s", query)
			}
		}
	})

	t.Run("role check failure errors instead of guessing", func(t *testing.T) {
		scaler := newFakePostgreSQLScaler(t, []fakePGResult{
			{err: errors.New("permission denied")},
		})

		_, _, err := scaler.GetMetricsAndActivity(context.Background(), "s0-postgresql")
		if err == nil {
			t.Fatal("Expected error but got success")
		}
		if !strings.Contains(err.Error(), "node role") {
			t.Errorf("Expected node role error, got %q", err.Error())
		}
	})
}
