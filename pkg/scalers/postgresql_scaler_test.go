package scalers

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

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
	// from meta, targetSessionAttrs
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "host": "localhost", "port": "1234", "dbName": "testDb", "userName": "user", "sslmode": "required", "targetSessionAttrs": "read-write"}, connectionString: "host=localhost port=1234 user=user dbname=testDb sslmode=required target_session_attrs=read-write password="},
	// from meta, multiple hosts and targetSessionAttrs
	{metadata: map[string]string{"query": "test_query", "targetQueryValue": "5", "host": "host1,host2", "port": "1234", "dbName": "testDb", "userName": "user", "sslmode": "required", "targetSessionAttrs": "read-write"}, connectionString: "host=host1,host2 port=1234 user=user dbname=testDb sslmode=required target_session_attrs=read-write password="},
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

func TestPostgreSQLTargetSessionAttrsMultiHostParsing(t *testing.T) {
	meta, _, err := parsePostgreSQLMetadata(logr.Discard(), &scalersconfig.ScalerConfig{
		TriggerMetadata: map[string]string{
			"query":              "test_query",
			"targetQueryValue":   "5",
			"host":               "host1,host2",
			"port":               "1234",
			"dbName":             "testDb",
			"userName":           "user",
			"sslmode":            "require",
			"targetSessionAttrs": "read-write",
		},
	})
	if err != nil {
		t.Fatal("Could not parse metadata:", err)
	}

	config, err := pgconn.ParseConfig(meta.Connection)
	if err != nil {
		t.Fatalf("generated connection string is not valid for pgx: %v", err)
	}
	if config.Host != "host1" {
		t.Errorf("expected primary host host1, got %q", config.Host)
	}
	if len(config.Fallbacks) != 1 || config.Fallbacks[0].Host != "host2" {
		t.Errorf("expected fallback hosts [host2], got %v", config.Fallbacks)
	}
	if config.ValidateConnect == nil {
		t.Error("expected target_session_attrs=read-write to set a connection validator, got none")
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

func TestPostgreSQLGetConnectionInvalidSettingsDoNotLeakPassword(t *testing.T) {
	meta := &postgreSQLMetadata{
		Connection: "host=127.0.0.1 port=5432 user=test_user password=" +
			escapePostgreConnectionParameter("pa'ss word") +
			" dbname=test_db sslmode=disable target_session_attrs=bogus",
	}

	// Capture the handle getConnection opens so the test can verify it is
	// closed again when the ping fails; a leaked handle keeps the pool's
	// background goroutine alive. The wrapper still runs the real ping, so
	// the parse error below comes from the real connection-string parser.
	var captured *sql.DB
	originalPing := pingDatabase
	pingDatabase = func(db *sql.DB) error {
		captured = db
		return originalPing(db)
	}
	defer func() { pingDatabase = originalPing }()

	assertClosed := func() {
		t.Helper()
		if captured == nil {
			t.Fatal("expected the ping to capture the database handle")
		}
		if err := captured.Ping(); err == nil || !strings.Contains(err.Error(), "database is closed") {
			t.Errorf("expected the database handle to be closed after a failed ping, got: %v", err)
		}
		captured = nil
	}

	db, err := getConnection(context.Background(), meta, kedav1alpha1.AuthPodIdentity{}, logr.Discard())
	if err == nil {
		t.Fatal("expected an error for an invalid target_session_attrs value")
	}
	if db != nil {
		t.Fatal("expected no database handle for an invalid connection")
	}
	if strings.Contains(err.Error(), "word") {
		t.Errorf("returned error leaks part of the password: %v", err)
	}
	if err.Error() != "invalid postgreSQL connection settings" {
		t.Errorf("expected the static settings error, got: %v", err)
	}
	assertClosed()

	// A ping failure that is not a parse error must be returned unchanged,
	// so real connection failures stay diagnosable. Stub the ping instead
	// of dialing an address that is merely expected to be unreachable.
	sentinelErr := errors.New("stubbed ping failure")
	pingDatabase = func(db *sql.DB) error {
		captured = db
		return sentinelErr
	}

	meta.Connection = "host=127.0.0.1 port=5432 user=test_user password=<redacted> dbname=test_db sslmode=disable"
	_, err = getConnection(context.Background(), meta, kedav1alpha1.AuthPodIdentity{}, logr.Discard())
	if err == nil {
		t.Fatal("expected an error when the ping fails")
	}
	if !errors.Is(err, sentinelErr) {
		t.Errorf("expected the ping error to be returned unchanged, got: %v", err)
	}
	assertClosed()
}

func TestPostgreSQLAzureBeforeConnectFetchesFreshTokenPerConnection(t *testing.T) {
	previous := getAzureAccessToken
	t.Cleanup(func() { getAzureAccessToken = previous })

	tokens := []string{"initial-token", "refreshed-token"}
	fetches := 0
	getAzureAccessToken = func(context.Context, *postgreSQLMetadata, string) (string, error) {
		token := tokens[fetches]
		fetches++
		return token, nil
	}

	hook := azureBeforeConnect(&postgreSQLMetadata{})

	first := &pgx.ConnConfig{}
	if err := hook(context.Background(), first); err != nil {
		t.Fatal("Could not run the BeforeConnect hook:", err)
	}
	if first.Password != "initial-token" {
		t.Errorf("expected the first connection to carry %q, got %q", "initial-token", first.Password)
	}

	// The first token has expired by the time the pool opens its next connection,
	// so that connection has to carry a freshly fetched token instead
	second := &pgx.ConnConfig{}
	if err := hook(context.Background(), second); err != nil {
		t.Fatal("Could not run the BeforeConnect hook:", err)
	}
	if second.Password != "refreshed-token" {
		t.Errorf("expected the new connection to carry %q, got %q", "refreshed-token", second.Password)
	}
	if fetches != 2 {
		t.Errorf("expected one token fetch per connection, got %d", fetches)
	}
}

func TestPostgreSQLAzureBeforeConnectPropagatesTokenError(t *testing.T) {
	previous := getAzureAccessToken
	t.Cleanup(func() { getAzureAccessToken = previous })

	getAzureAccessToken = func(context.Context, *postgreSQLMetadata, string) (string, error) {
		return "", errors.New("token fetch failed")
	}

	hook := azureBeforeConnect(&postgreSQLMetadata{})
	if err := hook(context.Background(), &pgx.ConnConfig{}); err == nil {
		t.Fatal("expected opening a connection to fail when the token cannot be fetched")
	}
}

func TestPostgreSQLAzureWorkloadFetchesTokenPerConnection(t *testing.T) {
	previous := getAzureAccessToken
	t.Cleanup(func() { getAzureAccessToken = previous })

	fetches := 0
	getAzureAccessToken = func(context.Context, *postgreSQLMetadata, string) (string, error) {
		fetches++
		return "access-token", nil
	}

	meta := &postgreSQLMetadata{
		Connection: "host=/nonexistent port=5432 user=keda_user dbname=keda sslmode=disable %PASSWORD%",
	}
	db, err := openAzureWorkloadConnection(meta)
	if err != nil {
		t.Fatal("Could not open connection:", err)
	}
	defer db.Close()

	for range 2 {
		if err := db.PingContext(context.Background()); err == nil {
			t.Fatal("expected ping to fail when the connection is refused")
		}
	}
	if fetches != 2 {
		t.Fatalf("expected a token to be fetched for each of 2 connection attempts, got %d", fetches)
	}
}
