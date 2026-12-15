package api

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	probeUser     = "fixture_probe_user_marker"
	probePassword = "fixture_probe_password_marker"
	probeDatabase = "fixture_probe_database_marker"
	probeHost     = "127.0.0.1"
)

// probeLog sends the readiness probe of client through the router, in service
// mode, and returns the response and everything that was logged.
func probeLog(t *testing.T, client *pgstore.Client) (response *httptest.ResponseRecorder, logged string) {
	t.Helper()
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	probes := handler.NewProbes(memory.NewFakeVectorStore(), client, nil, time.Minute)
	router := NewRouter(&RouterDeps{Config: &config.Config{ServiceToken: "secret"}, Probes: probes})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", http.NoBody))
	return rec, logs.String()
}

func requireProbeFailure(t *testing.T, rec *httptest.ResponseRecorder, logs, want string, values ...string) {
	t.Helper()
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.JSONEq(t, `{"status":"unavailable"}`, rec.Body.String())
	require.Contains(t, logs, "health probe failed")
	require.Contains(t, logs, "dependency=postgres")
	require.Contains(t, logs, `error="`+want+`"`)
	for _, value := range append([]string{probeUser, probePassword, probeDatabase}, values...) {
		require.NotContains(t, logs, value)
		require.NotContains(t, rec.Body.String(), value)
	}
}

func TestReadinessProbeLogOmitsPostgresValues(t *testing.T) {
	t.Run("refused connection", func(t *testing.T) {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(probeHost, "0"))
		require.NoError(t, err)
		_, port, err := net.SplitHostPort(listener.Addr().String())
		require.NoError(t, err)
		require.NoError(t, listener.Close())

		dsn := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable connect_timeout=5",
			probeHost, port, probeUser, probePassword, probeDatabase)
		poolConfig, err := pgxpool.ParseConfig(dsn)
		require.NoError(t, err)
		pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
		require.NoError(t, err)
		t.Cleanup(pool.Close)

		rec, logs := probeLog(t, &pgstore.Client{Pool: &pgstore.Pool{Pool: pool}})
		requireProbeFailure(t, rec, logs, "postgres: ping: connection refused", port, probeHost)
	})

	t.Run("rejected login", func(t *testing.T) {
		url := pgtest.Start(t)
		ctx := t.Context()
		owner, err := pgstore.NewClient(ctx, url)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, owner.Close(context.Background())) })

		role := pgtest.Role(t, url, "probe_login")
		var database string
		require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT current_database()`).Scan(&database))
		_, err = owner.Pool.Exec(ctx, "CREATE ROLE "+pgx.Identifier{role}.Sanitize()+" LOGIN PASSWORD '"+probePassword+"'")
		require.NoError(t, err)
		_, err = owner.Pool.Exec(ctx, "GRANT CONNECT ON DATABASE "+pgx.Identifier{database}.Sanitize()+" TO "+pgx.Identifier{role}.Sanitize())
		require.NoError(t, err)
		base := owner.Pool.Config().ConnConfig
		dsn := fmt.Sprintf("host=%s port=%d dbname=%s user=%s password=%s sslmode=disable", base.Host, base.Port, database, role, probePassword)
		login, err := pgstore.NewClient(ctx, dsn)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, login.Close(context.Background())) })

		// The outage: the server now refuses this login on every new connection.
		_, err = owner.Pool.Exec(ctx, "ALTER ROLE "+pgx.Identifier{role}.Sanitize()+" NOLOGIN")
		require.NoError(t, err)
		_, err = owner.Pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1`, role)
		require.NoError(t, err)
		login.Pool.Reset()

		rec, logs := probeLog(t, login)
		requireProbeFailure(t, rec, logs, "postgres: ping: server error SQLSTATE 28000",
			role, database, base.Host, fmt.Sprint(base.Port))
		require.False(t, strings.Contains(logs, "failed to connect"))
	})
}
