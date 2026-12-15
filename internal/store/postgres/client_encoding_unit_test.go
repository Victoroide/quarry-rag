package postgres

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const clientEncodingError = configErrorPrefix + clientEncodingDetail

// encodingFake plays a server whose session reports the given parameters. It
// answers liveness pings and counts every message that follows the startup
// handshake, except the Terminate that ends a session.
type encodingFake struct {
	*connectFake
	messages atomic.Int32
	pings    atomic.Int32
	sessions sync.WaitGroup
}

func newEncodingFake(t *testing.T, params ...sessionParam) *encodingFake {
	t.Helper()
	fake := &encodingFake{}
	fake.connectFake = newConnectFake(t, func(conn net.Conn) {
		fake.sessions.Add(1)
		defer fake.sessions.Done()
		authWithParams(params, func(_ net.Conn, backend *pgproto3.Backend) {
			for {
				msg, err := backend.Receive()
				if err != nil {
					return
				}
				switch msg.(type) {
				case *pgproto3.Terminate:
					return
				case *pgproto3.Query:
					fake.messages.Add(1)
					fake.pings.Add(1)
					backend.Send(&pgproto3.EmptyQueryResponse{})
					backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
					if backend.Flush() != nil {
						return
					}
				default:
					fake.messages.Add(1)
				}
			}
		})(conn)
	})
	return fake
}

func (f *encodingFake) dsn() string {
	return connectDSN(connectLoopback, f.port, "sslmode=disable")
}

// requireEncodingRefusal asserts the fixed configuration error and that
// nothing but the setting name is in it.
func requireEncodingRefusal(t *testing.T, err error, port string) {
	t.Helper()
	require.EqualError(t, err, clientEncodingError)
	require.ErrorIs(t, err, ErrInvalidConfig)
	require.NotErrorIs(t, err, ErrConnect)
	require.NotErrorIs(t, err, ErrMetadataSchema)
	require.NotErrorAs(t, err, new(*pgconn.ConnectError))
	for _, rendered := range []string{err.Error(), fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err)} {
		for _, value := range []string{configTestUser, configTestPassword, configTestDatabase, configTestHost, connectLoopback, port} {
			require.NotContains(t, rendered, value)
		}
	}
}

func TestPoolConfigDefaultsClientEncoding(t *testing.T) {
	isolatePostgresEnv(t)
	tests := []struct {
		name string
		dsn  string
		want string
	}{
		{"keyword absent", "host=localhost user=u dbname=d", "UTF8"},
		{"keyword empty", "host=localhost user=u dbname=d client_encoding=''", "UTF8"},
		{"keyword latin1", "host=localhost user=u dbname=d client_encoding=LATIN1", "LATIN1"},
		{"keyword alias", "host=localhost user=u dbname=d client_encoding=utf-8", "utf-8"},
		{"uri absent", "postgres://u@localhost/d", "UTF8"},
		{"uri empty", "postgres://u@localhost/d?client_encoding=", "UTF8"},
		{"uri latin1", "postgres://u@localhost/d?client_encoding=LATIN1", "LATIN1"},
		{"uri alias", "postgres://u@localhost/d?client_encoding=utf-8", "utf-8"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config, err := poolConfig(test.dsn)
			require.NoError(t, err)
			require.Equal(t, test.want, config.ConnConfig.RuntimeParams["client_encoding"])
		})
	}
}

func TestPoolConfigKeepsOtherDefaults(t *testing.T) {
	isolatePostgresEnv(t)
	config, err := poolConfig("host=localhost user=u dbname=d statement_timeout=0")
	require.NoError(t, err)
	require.Equal(t, "0", config.ConnConfig.RuntimeParams["statement_timeout"])
	require.Equal(t, "UTF8", config.ConnConfig.RuntimeParams["client_encoding"])
	require.EqualValues(t, 16, config.MaxConns)
}

func TestNewClientRefusesNonUTF8Session(t *testing.T) {
	tests := []struct {
		name   string
		params []sessionParam
	}{
		{"latin1", []sessionParam{{"client_encoding", "LATIN1"}}},
		{"sql_ascii", []sessionParam{{"client_encoding", "SQL_ASCII"}}},
		{"euc_jp", []sessionParam{{"client_encoding", "EUC_JP"}}},
		{"wrong case", []sessionParam{{"client_encoding", "utf8"}}},
		{"alias", []sessionParam{{"client_encoding", "UNICODE"}}},
		{"empty", []sessionParam{{"client_encoding", ""}}},
		{"unreported", nil},
		{"other parameters only", []sessionParam{{"server_encoding", "UTF8"}, {"standard_conforming_strings", "on"}}},
	}
	modes := []struct {
		name string
		open func(context.Context, string) (*Client, error)
	}{
		{"unset", func(ctx context.Context, dsn string) (*Client, error) { return NewClient(ctx, dsn) }},
		{"set", func(ctx context.Context, dsn string) (*Client, error) {
			return NewClientWithSchema(ctx, dsn, "Secret Schema")
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var texts []string
			for _, mode := range modes {
				isolatePostgresEnv(t)
				fake := newEncodingFake(t, test.params...)
				ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
				client, err := mode.open(ctx, fake.dsn())
				cancel()
				require.Nil(t, client, mode.name)
				requireEncodingRefusal(t, err, fake.port)
				texts = append(texts, err.Error())
				fake.sessions.Wait()
				require.Zero(t, fake.messages.Load(), "%s mode sent a statement on a refused session", mode.name)
			}
			require.Equal(t, texts[0], texts[1])
		})
	}
}

func TestNewClientAcceptsUTF8Session(t *testing.T) {
	isolatePostgresEnv(t)
	fake := newEncodingFake(t, utf8Session)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	client, err := NewClient(ctx, fake.dsn())
	require.NoError(t, err)
	require.NoError(t, client.Close(ctx))
	require.Positive(t, fake.pings.Load())
}

func TestStartupSendsUTF8ClientEncoding(t *testing.T) {
	isolatePostgresEnv(t)
	startup := make(chan map[string]string, 4)
	fake := newConnectFake(t, func(conn net.Conn) {
		backend := pgproto3.NewBackend(conn, conn)
		msg, err := backend.ReceiveStartupMessage()
		if err != nil {
			return
		}
		if start, ok := msg.(*pgproto3.StartupMessage); ok {
			select {
			case startup <- start.Parameters:
			default:
			}
		}
	})
	for _, test := range []struct{ name, extra, want string }{
		{"default", "", "UTF8"},
		{"empty value", "client_encoding=''", "UTF8"},
		{"explicit", "client_encoding=utf-8", "utf-8"},
		{"options cannot override", "options='-c client_encoding=LATIN1'", "UTF8"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
			defer cancel()
			_, err := NewClient(ctx, connectDSN(connectLoopback, fake.port, "sslmode=disable "+test.extra))
			require.Error(t, err)
			params := <-startup
			require.Equal(t, test.want, params["client_encoding"])
		})
	}
}

func TestUTF8CheckRunsBeforeOptionHook(t *testing.T) {
	var calls atomic.Int32
	option := func(config *pgxpool.Config) {
		config.ConnConfig.AfterConnect = func(context.Context, *pgconn.PgConn) error {
			calls.Add(1)
			return nil
		}
	}
	for _, test := range []struct {
		name   string
		params []sessionParam
		calls  int32
	}{
		{"latin1 session", []sessionParam{{"client_encoding", "LATIN1"}}, 0},
		{"utf8 session", []sessionParam{utf8Session}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			isolatePostgresEnv(t)
			calls.Store(0)
			fake := newEncodingFake(t, test.params...)
			ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
			defer cancel()
			client, err := NewClient(ctx, fake.dsn(), option)
			if test.calls == 0 {
				require.Nil(t, client)
				requireEncodingRefusal(t, err, fake.port)
			} else {
				require.NoError(t, err)
				require.NoError(t, client.Close(ctx))
			}
			require.Equal(t, test.calls, calls.Load())
		})
	}
}

func TestRequireUTF8SessionReportsOptionHookFailure(t *testing.T) {
	isolatePostgresEnv(t)
	fake := newEncodingFake(t, utf8Session)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	failure := &metadataSchemaError{detail: "the schema is not usable"}
	option := func(config *pgxpool.Config) {
		config.ConnConfig.AfterConnect = func(context.Context, *pgconn.PgConn) error { return failure }
	}
	_, err := NewClient(ctx, fake.dsn(), option)
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.NotErrorIs(t, err, ErrInvalidConfig)
}

// A pooler can rewrite the encoding after startup, so every session opened
// outside the pool is checked too and refused with the same value-free error.
func TestDedicatedSessionsRefuseNonUTF8Session(t *testing.T) {
	isolatePostgresEnv(t)
	var rewritten atomic.Bool
	fake := newConnectFake(t, func(conn net.Conn) {
		params := []sessionParam{utf8Session}
		if rewritten.Load() {
			params = []sessionParam{{"client_encoding", "LATIN1"}}
		}
		authWithParams(params, func(_ net.Conn, backend *pgproto3.Backend) {
			for {
				msg, err := backend.Receive()
				if err != nil {
					return
				}
				if _, ok := msg.(*pgproto3.Query); ok {
					backend.Send(&pgproto3.EmptyQueryResponse{})
					backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
					if backend.Flush() != nil {
						return
					}
				}
			}
		})(conn)
	})
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	client, err := NewClient(ctx, connectDSN(connectLoopback, fake.port, "sslmode=disable"))
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)
	rewritten.Store(true)

	for _, entry := range dedicatedEntries() {
		t.Run(entry.name, func(t *testing.T) {
			want := strings.TrimSuffix(entry.prefix, dedicatedPrefix) + clientEncodingError
			// The second call shows that the first returned its writer or
			// legacy slot.
			for attempt := range 2 {
				var called bool
				err := entry.run(ctx, client, &called)
				require.EqualError(t, err, want)
				require.ErrorIs(t, err, ErrInvalidConfig)
				require.NotErrorAs(t, err, new(*pgconn.ConnectError))
				require.False(t, called, "attempt %d reached the work", attempt)
				require.Empty(t, client.writerSlots)
				require.Zero(t, client.legacy.active)
			}
		})
	}
}

func TestConnectFailurePassesConfigurationRefusal(t *testing.T) {
	isolatePostgresEnv(t)
	fake := newEncodingFake(t, sessionParam{"client_encoding", "LATIN1"})
	config, err := pgx.ParseConfig(fake.dsn())
	require.NoError(t, err)
	config.AfterConnect = requireUTF8Session(nil)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	_, dialErr := pgx.ConnectConfig(ctx, config)
	require.ErrorAs(t, dialErr, new(*pgconn.ConnectError), "the driver wraps the refusal with connection values")

	t.Run("live context", func(t *testing.T) {
		err := connectFailure(ctx, "ping", dialErr)
		requireEncodingRefusal(t, err, fake.port)
		var refusal *configError
		require.ErrorAs(t, err, &refusal)
		require.NotErrorIs(t, err, context.Canceled)
	})

	t.Run("canceled context", func(t *testing.T) {
		canceled, stop := context.WithCancel(ctx)
		stop()
		err := connectFailure(canceled, "ping", dialErr)
		require.EqualError(t, err, clientEncodingError+"\ncontext canceled")
		require.ErrorIs(t, err, ErrInvalidConfig)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorAs(t, err, new(*pgconn.ConnectError))
	})

	t.Run("exported report", func(t *testing.T) {
		err := ConnectionFailure(ctx, "read", dialErr)
		require.EqualError(t, err, clientEncodingError)
		require.ErrorIs(t, err, ErrInvalidConfig)
	})
}
