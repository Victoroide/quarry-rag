package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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

	t.Run("mcp listener", func(t *testing.T) {
		// The garbage collector closes a listener that nothing uses any more,
		// which would hide one that the start left open.
		defer debug.SetGCPercent(debug.SetGCPercent(-1))
		held, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, held.Close()) })
		apiAddr, apiPort := freeAddr(t)
		metricsAddr, _ := freeAddr(t)
		t.Setenv("SERVER_HOST", "127.0.0.1")
		t.Setenv("SERVER_PORT", apiPort)
		t.Setenv("METRICS_ADDR", metricsAddr)
		t.Setenv("MCP_HTTP_ENABLED", "true")
		t.Setenv("MCP_HTTP_ADDR", held.Addr().String())

		require.EqualError(t, run(), "mcp: listen: operation failed")
		for _, addr := range []string{apiAddr, metricsAddr} {
			rebound, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
			require.NoError(t, err, "the failed MCP bind must close the listeners that are open")
			require.NoError(t, rebound.Close())
		}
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

func TestStartupNamesTheVectorDimensionSetting(t *testing.T) {
	configureListenFailureTest(t)
	client, err := pgstore.NewClient(t.Context(), os.Getenv("DATABASE_URL"))
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	require.NoError(t, client.RunMigrations(t.Context()))
	_, err = pgstore.NewVectorStore(t.Context(), client, 256)
	require.NoError(t, err)
	_, err = pgstore.CreateGenerationVectorStore(t.Context(), client, 256, "small")
	require.NoError(t, err)
	t.Setenv("EMBEDDING_DIMENSIONS", "1024")

	const advice = "EMBEDDING_DIMENSIONS is 1024, but the vectors in this database have 256 dimensions; set EMBEDDING_DIMENSIONS=256, or reindex to change the size"
	for _, generation := range []string{"", "small"} {
		t.Setenv("VECTOR_GENERATION", generation)
		require.EqualError(t, run(), "startup: postgres vectors: "+advice)
	}

	t.Setenv("AUTHZ_MODE", "service")
	for _, generation := range []string{"", "small"} {
		t.Setenv("VECTOR_GENERATION", generation)
		require.EqualError(t, run(), "startup: postgres vectors: embedding dimension mismatch: "+advice)
	}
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

func TestRunStopsOnBrokenFileStoreProfile(t *testing.T) {
	configureListenFailureTest(t)
	busy, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, busy.Close()) })
	t.Setenv("SERVER_HOST", "127.0.0.1")
	t.Setenv("SERVER_PORT", strconv.Itoa(busy.Addr().(*net.TCPAddr).Port))

	awsDir := t.TempDir()
	for _, key := range []string{
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(awsDir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(awsDir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	t.Setenv("S3_BUCKET", "configured-bucket")

	t.Run("service mode broken profile stops startup", func(t *testing.T) {
		t.Setenv("AUTHZ_MODE", "service")
		t.Setenv("AWS_PROFILE", "missing-profile-873")
		err := run()
		require.ErrorContains(t, err, "startup: s3:")
		require.ErrorContains(t, err, "missing-profile-873")
	})

	t.Run("grants mode broken profile stops startup without leaking profile", func(t *testing.T) {
		t.Setenv("AUTHZ_MODE", "grants")
		t.Setenv("AWS_PROFILE", "missing-profile-873")
		err := run()
		require.EqualError(t, err, "startup: s3: operation failed")
		require.NotContains(t, err.Error(), "missing-profile-873")
	})

	t.Run("transient bucket error warns and continues startup", func(t *testing.T) {
		transientS3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(transientS3.Close)
		t.Setenv("AUTHZ_MODE", "grants")
		t.Setenv("AWS_PROFILE", "")
		t.Setenv("AWS_ACCESS_KEY_ID", "synthetic-access-key")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic-secret-key")
		t.Setenv("AWS_ENDPOINT_URL_S3", transientS3.URL)

		require.EqualError(t, run(), "server: listen: operation failed")
	})
}

func TestRunLogsStopSignalAndStoppedOnCleanShutdown(t *testing.T) {
	const child = "QUARRY_TEST_CLEAN_SHUTDOWN_CHILD"
	if os.Getenv(child) == "1" {
		startWithoutArguments()
		return
	}

	configureListenFailureTest(t)
	probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := strconv.Itoa(probe.Addr().(*net.TCPAddr).Port)
	require.NoError(t, probe.Close())

	t.Setenv("SERVER_HOST", "127.0.0.1")
	t.Setenv("SERVER_PORT", port)
	t.Setenv("SHUTDOWN_DRAIN_DELAY", "0s")

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := testBinaryCommand(ctx, t, "TestRunLogsStopSignalAndStoppedOnCleanShutdown")
	cmd.Env = append(os.Environ(), child+"=1")
	stderrPipe, err := cmd.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())

	var allLines []string
	started := make(chan struct{})
	scanDone := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stderrPipe)
		var signaled bool
		for scanner.Scan() {
			line := scanner.Text()
			allLines = append(allLines, line)
			if !signaled && strings.Contains(line, `"msg":"starting server"`) {
				signaled = true
				close(started)
			}
		}
		scanDone <- scanner.Err()
	}()

	select {
	case <-started:
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		t.Fatalf("server did not start before deadline")
	}

	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	// Wait closes the pipe, so the log has to be read to its end first.
	require.NoError(t, <-scanDone)
	waitErr := cmd.Wait()
	require.NoError(t, waitErr, "stderr:\n%s", strings.Join(allLines, "\n"))

	var sawSignal, sawStopped bool
	var buf bytes.Buffer
	for _, line := range allLines {
		buf.WriteString(line)
		buf.WriteByte('\n')
		var rec struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "non-JSON stderr line: %q", line)
		if strings.Contains(strings.ToLower(rec.Msg), "shutdown") {
			sawSignal = true
		}
		if rec.Msg == "server stopped" {
			sawStopped = true
		}
	}
	require.True(t, sawSignal, "expected shutdown signal log line, got:\n%s", buf.String())
	require.True(t, sawStopped, "expected server stopped log line, got:\n%s", buf.String())
}
