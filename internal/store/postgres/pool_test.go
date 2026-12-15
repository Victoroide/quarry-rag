package postgres

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	refusedClass = "connection refused"
	timedOutText = "timed out"
)

// lazyPool returns a pool that dials only when a caller needs a connection.
func lazyPool(t *testing.T, dsn string, tune ...func(*pgxpool.Config)) *pgxpool.Pool {
	t.Helper()
	isolatePostgresEnv(t)
	config, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	for _, apply := range tune {
		apply(config)
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// refusedPool is a lazy pool whose every dial is refused. ports names the
// loopback ports that were closed.
func refusedPool(t *testing.T, hosts int) (pool *Pool, ports []string) {
	t.Helper()
	ports = make([]string, hosts)
	dsn := "host="
	portList := ""
	for i := range ports {
		ports[i] = closedPort(t)
		if i > 0 {
			dsn += ","
			portList += ","
		}
		dsn += connectLoopback
		portList += ports[i]
	}
	dsn += " port=" + portList +
		" user=" + configTestUser +
		" password=" + configTestPassword +
		" dbname=" + configTestDatabase +
		" sslmode=disable connect_timeout=5"
	return &Pool{Pool: lazyPool(t, dsn)}, ports
}

// poolOp runs one pool method and returns the error the caller sees.
type poolOp struct {
	name string
	step string
	run  func(ctx context.Context, pool *Pool) error
}

func poolOps(t *testing.T) []poolOp {
	t.Helper()
	failedBatch := func(read func(pgx.BatchResults) error) func(context.Context, *Pool) error {
		return func(ctx context.Context, pool *Pool) error {
			batch := &pgx.Batch{}
			batch.Queue("SELECT 1")
			results := pool.SendBatch(ctx, batch)
			err := read(results)
			_ = results.Close()
			return err
		}
	}
	return []poolOp{
		{"Exec", "connect", func(ctx context.Context, pool *Pool) error {
			_, err := pool.Exec(ctx, "SELECT 1")
			return err
		}},
		{"Query", "connect", func(ctx context.Context, pool *Pool) error {
			rows, err := pool.Query(ctx, "SELECT 1")
			if rows != nil {
				defer rows.Close()
			}
			return err
		}},
		{"QueryRows.Err", "connect", func(ctx context.Context, pool *Pool) error {
			rows, _ := pool.Query(ctx, "SELECT 1")
			defer rows.Close()
			if rows.Next() {
				t.Error("rows from a failed connection advanced")
			}
			return rows.Err()
		}},
		{"QueryRows.Scan", "connect", func(ctx context.Context, pool *Pool) error {
			rows, _ := pool.Query(ctx, "SELECT 1")
			defer rows.Close()
			var n int
			return rows.Scan(&n)
		}},
		{"QueryRows.Values", "connect", func(ctx context.Context, pool *Pool) error {
			rows, _ := pool.Query(ctx, "SELECT 1")
			defer rows.Close()
			_, err := rows.Values()
			return err
		}},
		{"QueryRow", "connect", func(ctx context.Context, pool *Pool) error {
			var n int
			return pool.QueryRow(ctx, "SELECT 1").Scan(&n)
		}},
		{"Begin", "connect", func(ctx context.Context, pool *Pool) error {
			tx, err := pool.Begin(ctx)
			if tx != nil {
				_ = tx.Rollback(ctx)
			}
			return err
		}},
		{"BeginTx", "connect", func(ctx context.Context, pool *Pool) error {
			tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
			if tx != nil {
				_ = tx.Rollback(ctx)
			}
			return err
		}},
		{"CopyFrom", "connect", func(ctx context.Context, pool *Pool) error {
			_, err := pool.CopyFrom(ctx, pgx.Identifier{"t"}, []string{"a"}, pgx.CopyFromRows([][]any{{1}}))
			return err
		}},
		{"Acquire", "connect", func(ctx context.Context, pool *Pool) error {
			conn, err := pool.Acquire(ctx)
			if conn != nil {
				conn.Release()
			}
			return err
		}},
		{"AcquireFunc", "connect", func(ctx context.Context, pool *Pool) error {
			return pool.AcquireFunc(ctx, func(*pgxpool.Conn) error {
				t.Error("the callback ran without a connection")
				return nil
			})
		}},
		{"SendBatch.Exec", "connect", failedBatch(func(r pgx.BatchResults) error {
			_, err := r.Exec()
			return err
		})},
		{"SendBatch.Query", "connect", failedBatch(func(r pgx.BatchResults) error {
			rows, err := r.Query()
			if err != nil {
				return err
			}
			defer rows.Close()
			return rows.Err()
		})},
		{"SendBatch.QueryRow", "connect", failedBatch(func(r pgx.BatchResults) error {
			var n int
			return r.QueryRow().Scan(&n)
		})},
		{"SendBatch.Close", "connect", func(ctx context.Context, pool *Pool) error {
			batch := &pgx.Batch{}
			batch.Queue("SELECT 1")
			return pool.SendBatch(ctx, batch).Close()
		}},
		{"Ping", "ping", func(ctx context.Context, pool *Pool) error { return pool.Ping(ctx) }},
	}
}

func requirePoolFailure(t *testing.T, err error, step string, ports []string) {
	t.Helper()
	prefix := "postgres: " + step + ": "
	if runtime.GOOS == "windows" && err != nil && err.Error() == prefix+timedOutText {
		// A refused loopback connection can take seconds to report on Windows.
		requireValueFreeStepFailure(t, err, prefix, timedOutText, ports...)
		return
	}
	requireValueFreeStepFailure(t, err, prefix, refusedClass, ports...)
}

func TestPoolRedactsConnectFailures(t *testing.T) {
	for _, hosts := range []int{1, 2} {
		name := "one host"
		if hosts == 2 {
			// Two refused hosts read as one class, as at startup.
			name = "two hosts"
		}
		t.Run(name, func(t *testing.T) {
			pool, ports := refusedPool(t, hosts)
			ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
			defer cancel()
			for _, op := range poolOps(t) {
				t.Run(op.name, func(t *testing.T) {
					requirePoolFailure(t, op.run(ctx, pool), op.step, ports)
				})
			}
		})
	}

	t.Run("concurrent", func(t *testing.T) {
		pool, ports := refusedPool(t, 1)
		ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
		defer cancel()
		ops := poolOps(t)
		const callers = 8
		errs := make([][]error, len(ops))
		for i := range errs {
			errs[i] = make([]error, callers)
		}
		var wg sync.WaitGroup
		for i, op := range ops {
			for caller := range callers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs[i][caller] = op.run(ctx, pool)
				}()
			}
		}
		wg.Wait()
		for i, op := range ops {
			for _, err := range errs[i] {
				requirePoolFailure(t, err, op.step, ports)
			}
		}
	})
}

func TestPoolRowsOfAFailedConnection(t *testing.T) {
	pool, ports := refusedPool(t, 1)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	rows, err := pool.Query(ctx, "SELECT 1")
	require.NotNil(t, rows)
	requirePoolFailure(t, err, "connect", ports)
	require.False(t, rows.Next())
	requirePoolFailure(t, rows.Err(), "connect", ports)
	_, err = rows.Values()
	requirePoolFailure(t, err, "connect", ports)
	require.Nil(t, rows.RawValues())
	require.Nil(t, rows.FieldDescriptions())
	require.Nil(t, rows.Conn())
	require.True(t, rows.CommandTag().String() == "")
	rows.Close()
	requirePoolFailure(t, rows.Err(), "connect", ports)
}

func TestClientPooledConnectFailureOmitsValues(t *testing.T) {
	pool, ports := refusedPool(t, 1)
	client := &Client{Pool: pool, GenerationLedger: GenerationLedger{db: pool}}
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()

	_, err := client.VectorState(ctx)
	requireValueFreeStepFailure(t, err, "postgres: read vector state: postgres: connect: ", refusedClass, ports...)
	requireValueFreeStepFailure(t, client.Ping(ctx), "postgres: ping: ", refusedClass, ports...)
}

func TestPoolKeepsContextErrors(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		pool, ports := refusedPool(t, 1)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, rawErr := pool.Pool.Acquire(ctx)
		for _, op := range poolOps(t) {
			err := op.run(ctx, pool)
			require.ErrorIs(t, err, context.Canceled, op.name)
			require.NotErrorAs(t, err, new(*pgconn.ConnectError), op.name)
			require.NotContains(t, err.Error(), ports[0], op.name)
			require.NotContains(t, err.Error(), configTestUser, op.name)
		}
		require.ErrorIs(t, rawErr, context.Canceled)
	})

	t.Run("closed", func(t *testing.T) {
		pool, _ := refusedPool(t, 1)
		pool.Close()
		_, rawErr := pool.Pool.Exec(t.Context(), "SELECT 1")
		require.Error(t, rawErr)
		_, err := pool.Exec(t.Context(), "SELECT 1")
		require.Equal(t, rawErr, err)
		require.NotErrorIs(t, err, ErrConnect)
	})
}

func TestPoolRedactedConnectErrorUnwrapChain(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dialErr    error
		class      string
		wantCause  error
		otherCause error
	}{
		{
			name:       "canceled dial",
			dialErr:    context.Canceled,
			class:      classCanceled,
			wantCause:  context.Canceled,
			otherCause: context.DeadlineExceeded,
		},
		{
			name:       "wrapped canceled dial",
			dialErr:    fmt.Errorf("dial aborted: %w", context.Canceled),
			class:      classCanceled,
			wantCause:  context.Canceled,
			otherCause: context.DeadlineExceeded,
		},
		{
			name:       "deadline exceeded dial",
			dialErr:    context.DeadlineExceeded,
			class:      timedOutText,
			wantCause:  context.DeadlineExceeded,
			otherCause: context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := closedPort(t)
			dsn := connectDSN(connectLoopback, port, "sslmode=disable")
			tune := func(config *pgxpool.Config) {
				config.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
					return nil, tc.dialErr
				}
			}
			pool := &Pool{Pool: lazyPool(t, dsn, tune)}
			raw := lazyPool(t, dsn, tune)

			rawErr := raw.Ping(t.Context())
			require.ErrorAs(t, rawErr, new(*pgconn.ConnectError), "the driver wraps the dial error in a ConnectError")
			require.ErrorIs(t, rawErr, tc.wantCause)

			for _, op := range poolOps(t) {
				t.Run(op.name, func(t *testing.T) {
					err := op.run(t.Context(), pool)
					requireValueFreeStepFailure(t, err, "postgres: "+op.step+": ", tc.class, port)
					require.ErrorIs(t, err, tc.wantCause)
					require.NotErrorIs(t, err, tc.otherCause)
					require.Equal(t, pgconn.SafeToRetry(rawErr), pgconn.SafeToRetry(err))
				})
			}

			client := &Client{Pool: pool, GenerationLedger: GenerationLedger{db: pool}}
			_, err := client.VectorState(t.Context())
			requireValueFreeStepFailure(t, err, "postgres: read vector state: postgres: connect: ", tc.class, port)
			require.ErrorIs(t, err, tc.wantCause)
			require.NotErrorIs(t, err, tc.otherCause)
		})
	}
}

// stalledDial blocks until the dial's context ends, like a host that drops
// packets.
func stalledDial(ctx context.Context, _, _ string) (net.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// stalledConnectTimeout is how long a stalled dial waits before the driver
// gives up on its own, inside the caller's longer deadline.
const stalledConnectTimeout = 50 * time.Millisecond

// stalledPool returns a wrapped pool and a raw pool with the same stalled dial.
func stalledPool(t *testing.T) (wrapped *Pool, raw *pgxpool.Pool) {
	t.Helper()
	dsn := connectDSN(connectLoopback, closedPort(t), "sslmode=disable")
	tune := func(config *pgxpool.Config) {
		config.ConnConfig.DialFunc = stalledDial
		config.ConnConfig.ConnectTimeout = stalledConnectTimeout
	}
	return &Pool{Pool: lazyPool(t, dsn, tune)}, lazyPool(t, dsn, tune)
}

func TestPoolConnectTimeoutKeepsRetrySemantics(t *testing.T) {
	wrapped, raw := stalledPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	rawErr := raw.Ping(ctx)
	require.ErrorAs(t, rawErr, new(*pgconn.ConnectError), "the driver gives up on the dial before the caller does")

	err := wrapped.Ping(ctx)
	requireValueFreeStepFailure(t, err, "postgres: ping: ", timedOutText)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, pgconn.SafeToRetry(rawErr), pgconn.SafeToRetry(err))

	t.Run("caller deadline", func(t *testing.T) {
		// The pool reports the caller's own expired deadline as a plain
		// context error, which has no connection values to redact.
		short, cancelShort := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancelShort()
		<-short.Done()
		_, rawErr := raw.Exec(short, "SELECT 1")
		_, err := wrapped.Exec(short, "SELECT 1")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, rawErr, err)
	})
}

func TestPoolConnectFailureKeepsRetrySemantics(t *testing.T) {
	pool, _ := refusedPool(t, 1)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	rawErr := pool.Pool.Ping(ctx)
	var driver *pgconn.ConnectError
	require.ErrorAs(t, rawErr, &driver, "the raw pool reports a driver connection error")

	err := pool.Ping(ctx)
	require.Equal(t, pgconn.SafeToRetry(rawErr), pgconn.SafeToRetry(err))
}

func TestPoolRedactionKeepsWriterSettlement(t *testing.T) {
	refused, _ := refusedPool(t, 1)
	stalled, rawStalled := stalledPool(t)
	for _, tc := range []struct {
		name  string
		wrap  *Pool
		raw   *pgxpool.Pool
		limit time.Duration
	}{
		{"refused", refused, refused.Pool, connectDeadline},
		{"timed out", stalled, rawStalled, connectDeadline},
		{"already expired", stalled, rawStalled, -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), tc.limit)
			defer cancel()
			_, rawErr := tc.raw.Exec(ctx, "SELECT 1")
			_, err := tc.wrap.Exec(ctx, "SELECT 1")
			require.Error(t, rawErr)
			require.Error(t, err)
			require.Equal(t, sqlMutationUnconfirmed(rawErr), sqlMutationUnconfirmed(err))
		})
	}
}

// rejectedLoginClient returns an owner client and a client that logs in as a
// new role. The role's connection values are returned for absence checks.
func rejectedLoginClient(t *testing.T) (owner, login *Client, values []string) {
	t.Helper()
	url := startTestDatabase(t)
	ctx := t.Context()
	owner, err := NewClient(ctx, url)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close(context.Background())) })

	role := pgtest.Role(t, url, "pool_login")
	var database string
	require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT current_database()`).Scan(&database))
	_, err = owner.Pool.Exec(ctx, "CREATE ROLE "+pgx.Identifier{role}.Sanitize()+" LOGIN PASSWORD '"+configTestPassword+"'")
	require.NoError(t, err)
	_, err = owner.Pool.Exec(ctx, "GRANT CONNECT ON DATABASE "+pgx.Identifier{database}.Sanitize()+" TO "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)

	base := owner.Pool.Config().ConnConfig
	dsn := fmt.Sprintf("host=%s port=%d dbname=%s user=%s password=%s sslmode=disable", base.Host, base.Port, database, role, configTestPassword)
	login, err = NewClient(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, login.Close(context.Background())) })
	return owner, login, []string{role, database, base.Host, fmt.Sprint(base.Port), configTestPassword}
}

func TestPooledReconnectRejectedOmitsValues(t *testing.T) {
	owner, login, values := rejectedLoginClient(t)
	ctx := t.Context()
	require.NoError(t, login.Ping(ctx))

	role := values[0]
	_, err := owner.Pool.Exec(ctx, "ALTER ROLE "+pgx.Identifier{role}.Sanitize()+" NOLOGIN")
	require.NoError(t, err)
	_, err = owner.Pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1`, role)
	require.NoError(t, err)
	login.Pool.Reset()

	err = login.Ping(ctx)
	requireValueFreeStepFailure(t, err, "postgres: ping: ", "server error SQLSTATE 28000", values...)
	var server *pgconn.PgError
	require.ErrorAs(t, err, &server)
	require.Equal(t, "28000", server.Code)
	require.Empty(t, server.Message)

	_, err = login.VectorState(ctx)
	requireValueFreeStepFailure(t, err, "postgres: read vector state: postgres: connect: ", "server error SQLSTATE 28000", values...)
}

func TestPoolKeepsStatementErrors(t *testing.T) {
	owner, _, _ := rejectedLoginClient(t)
	ctx := t.Context()

	_, err := owner.Pool.Exec(ctx, "SELECT 1/0")
	var server *pgconn.PgError
	require.ErrorAs(t, err, &server)
	require.Equal(t, "22012", server.Code)
	require.Equal(t, "division by zero", server.Message)
	require.NotErrorIs(t, err, ErrConnect)

	var n int
	require.ErrorIs(t, owner.Pool.QueryRow(ctx, "SELECT 1 WHERE false").Scan(&n), pgx.ErrNoRows)

	rows, err := owner.Pool.Query(ctx, "SELECT 1/0")
	require.NoError(t, err)
	require.False(t, rows.Next())
	require.ErrorAs(t, rows.Err(), &server)
	require.Equal(t, "22012", server.Code)
	rows.Close()

	batch := &pgx.Batch{}
	batch.Queue("SELECT 1/0")
	results := owner.Pool.SendBatch(ctx, batch)
	_, err = results.Exec()
	require.ErrorAs(t, err, &server)
	require.Equal(t, "22012", server.Code)
	require.ErrorAs(t, results.Close(), &server)

	require.NoError(t, owner.Pool.QueryRow(ctx, "SELECT 7").Scan(&n))
	require.Equal(t, 7, n)
}
