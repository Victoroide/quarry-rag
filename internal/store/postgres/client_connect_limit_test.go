package postgres

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestLaterConnectionsHaveALimit(t *testing.T) {
	const poolLimit = 2 * time.Minute // pgxpool applies it when none is set
	for _, tc := range []struct {
		name, setting, env, service string
		first, later                time.Duration
	}{
		{"default", "", "", "", poolLimit, 10 * time.Second},
		{"longer in the URL", " connect_timeout=45", "", "", 45 * time.Second, 45 * time.Second},
		{"shorter in the URL", " connect_timeout=3", "", "", 3 * time.Second, 3 * time.Second},
		{"zero in the URL", " connect_timeout=0", "", "", poolLimit, poolLimit},
		{"environment", "", "45", "", 45 * time.Second, 45 * time.Second},
		{"service file", "", "", "[slow]\nconnect_timeout=45\n", 45 * time.Second, 45 * time.Second},
		{"zero in the environment", "", "0", "", poolLimit, poolLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolatePostgresEnv(t)
			t.Setenv("PGCONNECT_TIMEOUT", tc.env)
			if tc.service != "" {
				path := filepath.Join(t.TempDir(), "services.conf")
				require.NoError(t, os.WriteFile(path, []byte(tc.service), 0o600))
				t.Setenv("PGSERVICEFILE", path)
				t.Setenv("PGSERVICE", "slow")
			}
			fake := newEncodingFake(t, sessionParam{"client_encoding", "UTF8"})
			var limits []time.Duration
			client, err := NewClient(t.Context(), fake.dsn()+tc.setting, func(config *pgxpool.Config) {
				config.BeforeConnect = func(_ context.Context, connection *pgx.ConnConfig) error {
					limits = append(limits, connection.ConnectTimeout)
					return nil
				}
			})
			require.NoError(t, err)
			t.Cleanup(client.Pool.Close)
			require.Equal(t, []time.Duration{tc.first}, limits)
			first, err := client.Pool.Acquire(t.Context())
			require.NoError(t, err)
			defer first.Release()
			second, err := client.Pool.Acquire(t.Context())
			require.NoError(t, err)
			defer second.Release()
			require.Equal(t, []time.Duration{tc.first, tc.later}, limits)
		})
	}
}

// A handshake outlives the caller that asked for it, so only its own limit
// gives the pool slot back while the server stays silent.
func TestSilentServerGivesPoolSlotsBack(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the connection limit")
	}
	isolatePostgresEnv(t)
	var silent atomic.Bool
	answering := newEncodingFake(t, sessionParam{"client_encoding", "UTF8"})
	server := newConnectFake(t, func(conn net.Conn) {
		// The fake's own deadline would end the handshake in place of the limit.
		if err := conn.SetDeadline(time.Time{}); err != nil {
			return
		}
		if silent.Load() {
			silentServer(conn)
			return
		}
		upstream, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", net.JoinHostPort(connectLoopback, answering.port))
		if err != nil {
			return
		}
		defer func() { _ = upstream.Close() }()
		go func() { _, _ = io.Copy(upstream, conn) }()
		_, _ = io.Copy(conn, upstream)
	})
	client, err := NewClient(t.Context(), connectDSN(connectLoopback, server.port, "sslmode=disable pool_max_conns=2"))
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	held, err := client.Pool.Acquire(t.Context())
	require.NoError(t, err)
	defer held.Release()

	silent.Store(true)
	abandoned, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = client.Pool.Acquire(abandoned)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 1, client.Pool.Stat().ConstructingConns(), "the handshake still holds the slot")

	silent.Store(false)
	ctx, cancelWait := context.WithTimeout(t.Context(), laterConnectTimeout+5*time.Second)
	defer cancelWait()
	conn, err := client.Pool.Acquire(ctx)
	require.NoError(t, err, "the slot must come back")
	conn.Release()
}

func TestLimitHoldsAfterThePoolIsEmpty(t *testing.T) {
	isolatePostgresEnv(t)
	fake := newEncodingFake(t, sessionParam{"client_encoding", "UTF8"})
	var limits []time.Duration
	client, err := NewClient(t.Context(), fake.dsn(), func(config *pgxpool.Config) {
		config.BeforeConnect = func(_ context.Context, connection *pgx.ConnConfig) error {
			limits = append(limits, connection.ConnectTimeout)
			return nil
		}
	})
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	for range 2 {
		client.Pool.Reset()
		conn, err := client.Pool.Acquire(t.Context())
		require.NoError(t, err)
		conn.Release()
	}
	require.Equal(t, []time.Duration{2 * time.Minute, laterConnectTimeout, laterConnectTimeout}, limits)
}
