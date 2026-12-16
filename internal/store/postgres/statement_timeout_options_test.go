package postgres

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// databaseStatementTimeout is a database default that no case below sets, so a
// session that reports it took statement_timeout from no switch in options.
const databaseStatementTimeout = "41s"

func showStatementTimeout(t *testing.T, q queryRower) string {
	t.Helper()
	var timeout string
	require.NoError(t, q.QueryRow(t.Context(), `SHOW statement_timeout`).Scan(&timeout))
	return timeout
}

// withConnectionOptions adds options to a fixture URI. Spaces are sent as %20
// so the value does not depend on how the query decodes "+".
func withConnectionOptions(t *testing.T, address, options string) string {
	t.Helper()
	return withFixtureOptions(t, address, "options="+strings.ReplaceAll(url.QueryEscape(options), "+", "%20"))
}

// connectWithoutDefaults opens a session with only the connection settings of
// dsn, without the defaults the client adds.
func connectWithoutDefaults(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	return conn
}

func execAsAdmin(t *testing.T, address, sql string) {
	t.Helper()
	_, err := connectWithoutDefaults(t, address).Exec(t.Context(), sql)
	require.NoError(t, err)
}

// TestStatementTimeoutFromConnectionOptions lets the server decide whether
// options set statement_timeout, and checks that the parser and the client
// agree with it for every options value the server accepts.
func TestStatementTimeoutFromConnectionOptions(t *testing.T) {
	parallelDatabaseTest(t)
	address := startTestDatabase(t)
	admin := connectWithoutDefaults(t, address)
	var database string
	require.NoError(t, admin.QueryRow(t.Context(), `SELECT current_database()`).Scan(&database))
	_, err := admin.Exec(t.Context(), `ALTER DATABASE `+pgx.Identifier{database}.Sanitize()+
		` SET statement_timeout = '`+databaseStatementTimeout+`'`)
	require.NoError(t, err)

	for _, tc := range []struct{ options, want string }{
		{"-c statement_timeout=0", "0"},
		{"-c statement_timeout=1s", "1s"},
		{"-cstatement_timeout=2s", "2s"},
		{"--statement_timeout=3s", "3s"},
		{"--statement-timeout=4s", "4s"},
		{"-c Statement_Timeout=5s", "5s"},
		{"-c STATEMENT-TIMEOUT=6s", "6s"},
		{"-ec statement_timeout=7s", "7s"},
		{"-ecstatement_timeout=8s", "8s"},
		{"-C statement_timeout=9s", "30s"},
		{`-c statement\_timeout=10s`, "10s"},
		{"-d 1 -c statement_timeout=15s", "15s"},
		{"-S 1024 -c statement_timeout=17s", "17s"},
		{"-c myext.statement_timeout=18s", "30s"},
		{"\t-c\vstatement_timeout=19s", "19s"},
		{"-c statement_timeout=5s -c statement_timeout=7s", "7s"},
		{"-c lock_timeout=1 -c statement_timeout=2", "2ms"},
		{"-c work_mem=4MB", "30s"},
	} {
		t.Run(tc.options, func(t *testing.T) {
			dsn := withConnectionOptions(t, address, tc.options)
			server := showStatementTimeout(t, connectWithoutDefaults(t, dsn))
			set := server != databaseStatementTimeout
			require.Equal(t, set, serverOptionsSet(tc.options, statementTimeoutSetting),
				"the server reports %s for these options", server)

			client := openEncodingClient(t, dsn)
			got := showStatementTimeout(t, client.Pool)
			if set {
				require.Equal(t, server, got, "the options value must apply")
			} else {
				require.Equal(t, "30s", got, "the default must apply")
			}
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("explicit setting wins over options", func(t *testing.T) {
		dsn := withFixtureOptions(t, withConnectionOptions(t, address, "-c statement_timeout=0"), "statement_timeout=1200")
		client := openEncodingClient(t, dsn)
		require.Equal(t, "1200ms", showStatementTimeout(t, client.Pool))
	})

	t.Run("dedicated session", func(t *testing.T) {
		client := openEncodingClient(t, withConnectionOptions(t, address, "-c statement_timeout=0"))
		require.Equal(t, "0", showStatementTimeout(t, client.Pool))
		dedicated := connectDedicatedConfig(t, client)
		require.Equal(t, "0", showStatementTimeout(t, dedicated))
	})

	t.Run("bound metadata schema", func(t *testing.T) {
		const schema = "quarry_bound"
		execAsAdmin(t, address, `CREATE SCHEMA `+schema)
		dsn := withConnectionOptions(t, address, "-c search_path=a,public -c statement_timeout=0")
		client, err := NewClientWithSchema(t.Context(), dsn, schema)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })
		require.Equal(t, "0", showStatementTimeout(t, client.Pool))
		var searchPath string
		require.NoError(t, client.Pool.QueryRow(t.Context(), `SHOW search_path`).Scan(&searchPath))
		var schemas []string
		for _, name := range strings.Split(searchPath, ",") {
			schemas = append(schemas, strings.Trim(strings.TrimSpace(name), `"`))
		}
		require.Equal(t, []string{schema, "a", "public"}, schemas, "search_path = %s", searchPath)
		require.Equal(t, "0", showStatementTimeout(t, connectDedicatedConfig(t, client)))
	})
}

// TestStatementTimeoutFromConnectionOptionsEnvironment covers PGOPTIONS, which
// pgx reads only when the connection settings have no options.
func TestStatementTimeoutFromConnectionOptionsEnvironment(t *testing.T) {
	address := startTestDatabase(t)
	isolatePostgresEnv(t)
	t.Setenv("PGOPTIONS", "-c statement_timeout=0")

	client := openEncodingClient(t, address)
	require.Equal(t, "0", showStatementTimeout(t, client.Pool))
	require.Equal(t, "0", showStatementTimeout(t, connectDedicatedConfig(t, client)))

	replaced := openEncodingClient(t, withConnectionOptions(t, address, "-c work_mem=1MB"))
	require.Equal(t, "30s", showStatementTimeout(t, replaced.Pool))
}

// connectDedicatedConfig opens a session from the configuration that dedicated
// sessions copy.
func connectDedicatedConfig(t *testing.T, client *Client) *pgx.Conn {
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), client.Pool.Config().ConnConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	return conn
}
