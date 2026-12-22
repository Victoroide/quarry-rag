package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/stretchr/testify/require"
)

func TestRunBoundsListenFailures(t *testing.T) {
	configureListenFailureTest(t)

	t.Run("api listener", func(t *testing.T) {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", ":0")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, listener.Close()) })
		t.Setenv("SERVER_PORT", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))

		require.EqualError(t, run(), "server: listen: operation failed")
	})

	t.Run("unbindable server host", func(t *testing.T) {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
		require.NoError(t, listener.Close())
		t.Setenv("SERVER_HOST", "198.51.100.1")
		t.Setenv("SERVER_PORT", port)

		require.EqualError(t, run(), "server: listen: operation failed")
	})

	t.Run("metrics listener", func(t *testing.T) {
		cfg := &net.ListenConfig{}
		metrics, err := cfg.Listen(t.Context(), "tcp", ":0")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, metrics.Close()) })
		metricsPort := strconv.Itoa(metrics.Addr().(*net.TCPAddr).Port)
		t.Setenv("METRICS_ADDR", ":"+metricsPort)

		api, err := cfg.Listen(t.Context(), "tcp", ":0")
		require.NoError(t, err)
		apiPort := strconv.Itoa(api.Addr().(*net.TCPAddr).Port)
		t.Setenv("SERVER_PORT", apiPort)
		require.NoError(t, api.Close())

		require.EqualError(t, run(), "metrics: listen: operation failed")
		rebound, err := cfg.Listen(t.Context(), "tcp", ":"+apiPort)
		require.NoError(t, err, "the failed metrics bind must close the API listener")
		require.NoError(t, rebound.Close())
	})
}

func configureListenFailureTest(t *testing.T) {
	t.Helper()
	dsn := pgtest.StartVector(t)
	configureFatalStartupTest(t)
	t.Setenv("DATABASE_URL", dsn)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected provider request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(provider.Close)
	t.Setenv("OPENAI_BASE_URL", provider.URL)

	testutil.RestoreDefaultLogger(t)
}

func TestServerChecksMetadataCorpusAfterMigrations(t *testing.T) {
	configureListenFailureTest(t)
	admin, err := pgstore.NewClient(t.Context(), os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	t.Cleanup(admin.Pool.Close)
	_, err = admin.Pool.Exec(t.Context(), `CREATE SCHEMA "Server Corpus"`)
	require.NoError(t, err)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", ":0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	t.Setenv("SERVER_PORT", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))

	t.Setenv("DATABASE_SCHEMA", "Absent Corpus")
	require.EqualError(t, run(), "startup: postgres: operation failed", "a missing schema stops startup before any migration")
	var anywhere bool
	require.NoError(t, admin.Pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_class WHERE relname='schema_migrations')`).Scan(&anywhere))
	require.False(t, anywhere)

	t.Setenv("DATABASE_SCHEMA", "Server Corpus")
	require.EqualError(t, run(), "server: listen: operation failed", "startup must pass migration and the corpus check, then reach the listener")
	var named, resolved bool
	require.NoError(t, admin.Pool.QueryRow(t.Context(), `SELECT to_regclass('"Server Corpus".schema_migrations') IS NOT NULL,
		to_regclass('public.schema_migrations') IS NOT NULL`).Scan(&named, &resolved))
	require.True(t, named, "migrations must land in the configured schema")
	require.False(t, resolved, "the default schema must stay untouched")
}
