package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestMetadataSearchPathValue(t *testing.T) {
	for _, test := range []struct {
		name, schema, probed, want string
	}{
		{name: "empty login path", schema: "meta", probed: "", want: `"meta"`},
		{name: "whitespace only", schema: "meta", probed: "  ", want: `"meta"`},
		{name: "empty path as reported by the server", schema: "meta", probed: `""`, want: `"meta"`},
		{name: "default path", schema: "meta", probed: `"$user", public`, want: `"meta", "$user", public`},
		{name: "login path already starting with the schema", schema: "meta", probed: `"meta", public`, want: `"meta", "meta", public`},
		{name: "quote in the schema", schema: `Quote"d`, probed: "public", want: `"Quote""d", public`},
		{name: "mixed case and space", schema: "Mixed Metadata", probed: `"$user", public`, want: `"Mixed Metadata", "$user", public`},
		{name: "quote in the login path", schema: "meta", probed: `"odd""name", public`, want: `"meta", "odd""name", public`},
		{name: "surrounding whitespace is trimmed", schema: "meta", probed: " public ", want: `"meta", public`},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, metadataSearchPathValue(test.schema, test.probed))
		})
	}
}

func TestNewClientWithSchemaRejectsInvalidSchemaWithoutValue(t *testing.T) {
	const invalidName = "pg_reserved_schema"
	_, err := NewClientWithSchema(t.Context(), "host=127.0.0.1 port=1 connect_timeout=1", invalidName)
	require.ErrorIs(t, err, ErrInvalidConfig)
	require.NotContains(t, err.Error(), invalidName)
	require.ErrorContains(t, err, "DATABASE_SCHEMA")
}

func TestNewClientWithSchemaErrorsOmitValues(t *testing.T) {
	isolatePostgresEnv(t)
	const (
		schema   = "Secret Schema"
		user     = "secret-user"
		password = "secret-password"
		database = "secret-database"
	)
	port := closedPort(t)
	dsn := "postgres://" + user + ":" + password + "@" + connectLoopback + ":" + port + "/" + database + "?sslmode=disable&connect_timeout=1"
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	_, err := NewClientWithSchema(ctx, dsn, schema)
	require.EqualError(t, err, pingPrefix+"connection refused")
	require.ErrorIs(t, err, ErrConnect)
	require.NotErrorIs(t, err, ErrMetadataSchema)
	require.NotErrorAs(t, err, new(*pgconn.ConnectError))
	for _, rendered := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%v", err)} {
		for _, value := range []string{schema, user, password, database, connectLoopback, port, "Secret"} {
			require.NotContains(t, rendered, value)
		}
	}
}

func TestMetadataSchemaErrorMatchesSentinelOnly(t *testing.T) {
	err := &metadataSchemaError{detail: "detail"}
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.NotErrorIs(t, err, ErrInvalidConfig)
	require.NotErrorIs(t, err, ErrConnect)
	require.Equal(t, ErrMetadataSchema.Error()+": detail", err.Error())
	require.False(t, strings.Contains(ErrMetadataSchema.Error(), "detail"))
}

func TestMetadataSchemaReadErrorMapsMissingSchemaCodes(t *testing.T) {
	for _, code := range []string{"42501", "3F000", "42883", "42P01"} {
		mapped := metadataSchemaReadError(&pgconn.PgError{Code: code, Message: `permission denied for schema "Secret Schema"`})
		require.ErrorIs(t, mapped, ErrMetadataSchema, code)
		require.NotContains(t, mapped.Error(), "Secret", code)
	}
	other := &pgconn.PgError{Code: "57014", Message: "canceling statement"}
	require.Same(t, other, metadataSchemaReadError(other))
	plain := errors.New("plain")
	require.Equal(t, plain, metadataSchemaReadError(plain))
}

func TestWrapGateReadKeepsBindingRefusals(t *testing.T) {
	refusal := &metadataSchemaError{detail: "refused"}
	require.Same(t, error(refusal), wrapGateRead(refusal))
	wrapped := wrapGateRead(errors.New("boom"))
	require.ErrorContains(t, wrapped, "postgres: read vector state: boom")
	require.NotErrorIs(t, wrapped, ErrMetadataSchema)
}

func TestResolvesMetadataSchema(t *testing.T) {
	client := &Client{metadataSchema: "Mixed Metadata"}
	same, other := "Mixed Metadata", "mixed metadata"
	require.True(t, client.resolvesMetadataSchema(&same, &same))
	require.False(t, client.resolvesMetadataSchema(&same, &other), "state in another schema")
	require.False(t, client.resolvesMetadataSchema(&other, &same), "gate in another schema")
	require.False(t, client.resolvesMetadataSchema(nil, &same), "unresolved gate")
	require.False(t, client.resolvesMetadataSchema(&same, nil), "unresolved state")
	require.False(t, client.resolvesMetadataSchema(nil, nil), "neither resolves")
}

func TestRequireCurrentSchemaRunsExistingHookFirst(t *testing.T) {
	var order []string
	hookErr := errors.New("existing hook refused")
	hook := requireCurrentSchema("meta", func(context.Context, *pgconn.PgConn) error {
		order = append(order, "existing")
		return hookErr
	})
	// The existing hook's failure ends the chain before the schema is read, so
	// no connection is needed.
	require.ErrorIs(t, hook(t.Context(), nil), hookErr)
	require.Equal(t, []string{"existing"}, order)
}

func TestMetadataNameQualifiesOnlyWhenBound(t *testing.T) {
	require.Equal(t, "vector_state", (&Client{}).metadataName("vector_state"))
	bound := &Client{GenerationLedger: GenerationLedger{prefix: `"Mixed Metadata".`}, metadataSchema: "Mixed Metadata"}
	require.Equal(t, `"Mixed Metadata".vector_state`, bound.metadataName("vector_state"))
	require.Equal(t, "Mixed Metadata", bound.MetadataSchema())
	require.Empty(t, (&Client{}).MetadataSchema())
	require.NoError(t, (&Client{}).CheckMetadataCorpus(t.Context()), "an unbound client needs no query")
}

func TestNewClientWithSchemaKeepsPoolOptionValidation(t *testing.T) {
	_, err := NewClientWithSchema(t.Context(), "host=127.0.0.1 port=1", "meta", func(config *pgxpool.Config) {
		config.HealthCheckPeriod = 0
	})
	require.ErrorIs(t, err, ErrInvalidConfig)
}

func TestSchemaModesReportSameConnectFailure(t *testing.T) {
	const schema = "Secret Schema"

	type failureSetup struct {
		dsn      string
		port     string
		startCtx func(t *testing.T) (context.Context, context.CancelFunc)
		want     string
		wantCtx  error
		wantCode string
	}
	defaultCtx := func(t *testing.T) (context.Context, context.CancelFunc) {
		t.Helper()
		return context.WithTimeout(t.Context(), connectDeadline)
	}

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) failureSetup
	}{
		{
			name: "refused",
			setup: func(t *testing.T) failureSetup {
				port := closedPort(t)
				return failureSetup{
					dsn:      connectDSN(connectLoopback, port, "sslmode=disable"),
					port:     port,
					startCtx: defaultCtx,
					want:     "connection refused",
				}
			},
		},
		{
			name: "dns",
			setup: func(*testing.T) failureSetup {
				return failureSetup{
					dsn:      connectDSN(configTestHost, "1", "sslmode=disable"),
					startCtx: defaultCtx,
					want:     "host name lookup failed",
				}
			},
		},
		{
			name: "tls refused",
			setup: func(t *testing.T) failureSetup {
				fake := newConnectFake(t, func(conn net.Conn) { answerSSLRequest(conn, 'N') })
				return failureSetup{
					dsn:      connectDSN(connectLoopback, fake.port, "sslmode=require"),
					port:     fake.port,
					startCtx: defaultCtx,
					want:     "TLS failure",
				}
			},
		},
		{
			name: "server auth error",
			setup: func(t *testing.T) failureSetup {
				fake := newConnectFake(t, startupError(pgproto3.ErrorResponse{
					Severity: "FATAL", Code: "28P01",
					Message: `password authentication failed for user "` + configTestUser + `"`,
				}))
				return failureSetup{
					dsn:      connectDSN(connectLoopback, fake.port, "sslmode=disable"),
					port:     fake.port,
					startCtx: defaultCtx,
					want:     "server error SQLSTATE 28P01",
					wantCode: "28P01",
				}
			},
		},
		{
			name: "canceled",
			setup: func(t *testing.T) failureSetup {
				received := make(chan struct{}, 2)
				fake := newConnectFake(t, func(conn net.Conn) {
					if _, err := pgproto3.NewBackend(conn, conn).ReceiveStartupMessage(); err == nil {
						received <- struct{}{}
					}
					_, _ = io.Copy(io.Discard, conn)
				})
				return failureSetup{
					dsn:  connectDSN(connectLoopback, fake.port, "sslmode=disable"),
					port: fake.port,
					startCtx: func(t *testing.T) (context.Context, context.CancelFunc) {
						t.Helper()
						ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
						go func() {
							select {
							case <-received:
								cancel()
							case <-ctx.Done():
							}
						}()
						return ctx, cancel
					},
					want:    "canceled",
					wantCtx: context.Canceled,
				}
			},
		},
		{
			name: "deadline",
			setup: func(t *testing.T) failureSetup {
				fake := newConnectFake(t, silentServer)
				return failureSetup{
					dsn:  connectDSN(connectLoopback, fake.port, "sslmode=disable"),
					port: fake.port,
					startCtx: func(t *testing.T) (context.Context, context.CancelFunc) {
						t.Helper()
						return context.WithTimeout(t.Context(), 300*time.Millisecond)
					},
					want:    "timed out",
					wantCtx: context.DeadlineExceeded,
				}
			},
		},
		{
			name: "hook server error",
			setup: func(t *testing.T) failureSetup {
				fake := newConnectFake(t, probeThenFault(hookFatal))
				return failureSetup{
					dsn:      connectDSN(connectLoopback, fake.port, "sslmode=disable default_query_exec_mode=exec"),
					port:     fake.port,
					startCtx: defaultCtx,
					want:     "server error SQLSTATE 57P01",
					wantCode: "57P01",
				}
			},
		},
		{
			name: "hook connection closed",
			setup: func(t *testing.T) failureSetup {
				fake := newConnectFake(t, probeThenFault(hookClose))
				return failureSetup{
					dsn:      connectDSN(connectLoopback, fake.port, "sslmode=disable default_query_exec_mode=exec"),
					port:     fake.port,
					startCtx: defaultCtx,
					want:     "connection closed by the server",
				}
			},
		},
		{
			name: "hook deadline",
			setup: func(t *testing.T) failureSetup {
				fake := newConnectFake(t, probeThenFault(hookSilent))
				return failureSetup{
					dsn:  connectDSN(connectLoopback, fake.port, "sslmode=disable default_query_exec_mode=exec"),
					port: fake.port,
					startCtx: func(t *testing.T) (context.Context, context.CancelFunc) {
						t.Helper()
						return context.WithTimeout(t.Context(), 300*time.Millisecond)
					},
					want:    "timed out",
					wantCtx: context.DeadlineExceeded,
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolatePostgresEnv(t)
			s := tc.setup(t)

			unsetCtx, unsetCancel := s.startCtx(t)
			defer unsetCancel()
			unsetClient, unsetErr := NewClient(unsetCtx, s.dsn)
			require.Nil(t, unsetClient)
			require.Error(t, unsetErr)

			setCtx, setCancel := s.startCtx(t)
			defer setCancel()
			setClient, setErr := NewClientWithSchema(setCtx, s.dsn, schema)
			require.Nil(t, setClient)
			require.Error(t, setErr)

			require.Equal(t, unsetErr.Error(), setErr.Error())
			var ports []string
			if s.port != "" {
				ports = []string{s.port}
			}
			requireValueFreeFailure(t, setErr, s.want, append(ports, schema, "Secret")...)
			require.Equal(t, errors.Is(unsetErr, ErrConnect), errors.Is(setErr, ErrConnect))
			require.Equal(t, errors.Is(unsetErr, context.Canceled), errors.Is(setErr, context.Canceled))
			require.Equal(t, errors.Is(unsetErr, context.DeadlineExceeded), errors.Is(setErr, context.DeadlineExceeded))
			require.Equal(t, errors.Is(unsetErr, ErrMetadataSchema), errors.Is(setErr, ErrMetadataSchema))
			require.NotErrorIs(t, unsetErr, ErrMetadataSchema)
			require.NotErrorIs(t, setErr, ErrMetadataSchema)
			if s.wantCtx != nil {
				require.ErrorIs(t, setErr, s.wantCtx)
			}
			if s.wantCode != "" {
				var pgErr *pgconn.PgError
				require.ErrorAs(t, setErr, &pgErr)
				require.Equal(t, s.wantCode, pgErr.Code)
				require.Empty(t, pgErr.Message)
			}
		})
	}
}

// authThenHandle accepts a startup handshake, completes authentication, and
// hands the authenticated backend to onReady.
//
// The session reports the UTF8 client encoding, which the client requires.
func authThenHandle(onReady func(conn net.Conn, backend *pgproto3.Backend)) func(net.Conn) {
	return authWithParams([]sessionParam{utf8Session}, onReady)
}

// utf8Session is the startup report of a session that uses the UTF8 client
// encoding.
var utf8Session = sessionParam{name: "client_encoding", value: "UTF8"}

// authWithParams is authThenHandle for a session that reports exactly params
// before it is ready: one ParameterStatus each, in order.
func authWithParams(params []sessionParam, onReady func(conn net.Conn, backend *pgproto3.Backend)) func(net.Conn) {
	return func(conn net.Conn) {
		backend := pgproto3.NewBackend(conn, conn)
		if _, err := backend.ReceiveStartupMessage(); err != nil {
			return
		}
		backend.Send(&pgproto3.AuthenticationOk{})
		for _, param := range params {
			backend.Send(&pgproto3.ParameterStatus{Name: param.name, Value: param.value})
		}
		backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if backend.Flush() != nil {
			return
		}
		onReady(conn, backend)
	}
}

// hookFault is what probeThenFault does to the first statement that is not
// the search path probe.
type hookFault int

const (
	hookFatal  hookFault = iota // ErrorResponse FATAL 57P01, then close
	hookClose                   // close without answering
	hookSilent                  // never answer
)

// probeThenFault authenticates, answers the search path probe with "$user", public
// and applies fault to the first other statement on the connection: the
// connection check in set mode and the liveness ping in unset mode.
func probeThenFault(fault hookFault) func(net.Conn) {
	return probeThenFaultNotify(fault, nil)
}

func probeThenFaultNotify(fault hookFault, reached chan<- struct{}) func(net.Conn) {
	return authThenHandle(func(_ net.Conn, backend *pgproto3.Backend) {
		var isProbe bool
		applyFault := func() {
			if reached != nil {
				select {
				case reached <- struct{}{}:
				default:
				}
			}
			switch fault {
			case hookFatal:
				backend.Send(&pgproto3.ErrorResponse{
					Severity:            "FATAL",
					SeverityUnlocalized: "FATAL",
					Code:                "57P01",
					Message:             `terminating connection due to administrator command for ` + configTestUser + ` in "Secret Schema"`,
				})
				_ = backend.Flush()
			case hookClose:
			case hookSilent:
				for {
					next, recvErr := backend.Receive()
					if recvErr != nil {
						return
					}
					if _, ok := next.(*pgproto3.Terminate); ok {
						return
					}
				}
			}
		}
		for {
			msg, err := backend.Receive()
			if err != nil {
				return
			}
			switch msg := msg.(type) {
			case *pgproto3.Parse:
				isProbe = strings.Contains(msg.Query, "current_setting('search_path')")
			case *pgproto3.Sync:
				if !isProbe {
					applyFault()
					return
				}
				isProbe = false
				backend.Send(&pgproto3.ParseComplete{})
				backend.Send(&pgproto3.BindComplete{})
				backend.Send(&pgproto3.RowDescription{
					Fields: []pgproto3.FieldDescription{{
						Name:         []byte("current_setting"),
						DataTypeOID:  25,
						DataTypeSize: -1,
						TypeModifier: -1,
					}},
				})
				backend.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(`"$user", public`)}})
				backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
				backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
				if backend.Flush() != nil {
					return
				}
			case *pgproto3.Query:
				applyFault()
				return
			case *pgproto3.Terminate:
				return
			}
		}
	})
}

func TestProbeSearchPathQueryFailure(t *testing.T) {
	const schema = "Secret Schema"

	t.Run("server error", func(t *testing.T) {
		isolatePostgresEnv(t)
		fake := newConnectFake(t, authThenHandle(func(_ net.Conn, backend *pgproto3.Backend) {
			for {
				msg, err := backend.Receive()
				if err != nil {
					return
				}
				switch msg.(type) {
				case *pgproto3.Sync, *pgproto3.Query:
					backend.Send(&pgproto3.ErrorResponse{
						Severity: "FATAL",
						Code:     "57P01",
						Message:  "terminating connection due to administrator command for " + configTestUser,
					})
					backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
					_ = backend.Flush()
					return
				}
			}
		}))
		ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
		defer cancel()
		client, err := NewClientWithSchema(ctx, connectDSN(connectLoopback, fake.port, "sslmode=disable"), schema)
		require.Nil(t, client)
		requireValueFreeFailure(t, err, "server error SQLSTATE 57P01", fake.port, schema, "Secret")
		require.NotErrorIs(t, err, ErrMetadataSchema)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "57P01", pgErr.Code)
		require.Empty(t, pgErr.Message)
	})

	t.Run("connection closed", func(t *testing.T) {
		isolatePostgresEnv(t)
		fake := newConnectFake(t, authThenHandle(func(_ net.Conn, backend *pgproto3.Backend) {
			_, _ = backend.Receive()
		}))
		ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
		defer cancel()
		client, err := NewClientWithSchema(ctx, connectDSN(connectLoopback, fake.port, "sslmode=disable"), schema)
		require.Nil(t, client)
		requireValueFreeFailure(t, err, "connection closed by the server", fake.port, schema, "Secret")
		require.NotErrorIs(t, err, ErrMetadataSchema)
	})

	t.Run("deadline during query", func(t *testing.T) {
		isolatePostgresEnv(t)
		fake := newConnectFake(t, authThenHandle(func(conn net.Conn, _ *pgproto3.Backend) {
			_, _ = io.Copy(io.Discard, conn)
		}))
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		client, err := NewClientWithSchema(ctx, connectDSN(connectLoopback, fake.port, "sslmode=disable"), schema)
		require.Nil(t, client)
		requireValueFreeFailure(t, err, "timed out", fake.port, schema, "Secret")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, ErrMetadataSchema)
	})
}

func TestNewClientWithSchemaKeepsHookSchemaRefusal(t *testing.T) {
	isolatePostgresEnv(t)
	const schema = "Secret Schema"
	fake := newConnectFake(t, authThenHandle(func(conn net.Conn, _ *pgproto3.Backend) {
		_, _ = io.Copy(io.Discard, conn)
	}))
	hook := func(config *pgxpool.Config) {
		config.ConnConfig.AfterConnect = func(context.Context, *pgconn.PgConn) error {
			return &metadataSchemaError{detail: "the schema is not usable"}
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	_, err := NewClientWithSchema(ctx, connectDSN(connectLoopback, fake.port, "sslmode=disable"), schema, hook)
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.NotErrorIs(t, err, ErrConnect)
	require.NotErrorAs(t, err, new(*pgconn.ConnectError))
	for _, value := range []string{schema, "Secret", configTestUser, configTestPassword, configTestDatabase, connectLoopback, fake.port} {
		require.NotContains(t, err.Error(), value)
	}
}

func TestCorpusCheckFailure(t *testing.T) {
	const (
		secret   = "Secret Schema"
		hostPort = "db.example.test:5432"
		prefix   = corpusPrefix
	)
	refusalText := prefix + "postgres: metadata schema binding refused: the metadata schema is missing, not migrated or not granted to the login; check its existence, USAGE and EXECUTE"
	canceledCtx := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	reset := fmt.Errorf("failed to receive message: %w", &net.OpError{
		Op: "read", Net: "tcp",
		Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 5432},
		Err:  syscall.ECONNRESET,
	})
	connectTo := func(t *testing.T, dsn string, hook pgconn.AfterConnectFunc) error {
		t.Helper()
		isolatePostgresEnv(t)
		ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
		defer cancel()
		config, err := pgconn.ParseConfig(dsn)
		require.NoError(t, err)
		config.AfterConnect = hook
		_, err = pgconn.ConnectConfig(ctx, config)
		require.Error(t, err)
		var connectErr *pgconn.ConnectError
		require.ErrorAs(t, err, &connectErr, "the fixture must be a failed connection")
		return err
	}

	type row struct {
		name    string
		ctx     context.Context
		err     func(t *testing.T) error
		want    string
		schema  bool // reports ErrMetadataSchema, not ErrConnect
		code    string
		wantCtx error
	}
	fixed := func(err error) func(*testing.T) error { return func(*testing.T) error { return err } }
	for _, tc := range []row{
		{name: "nil", err: fixed(nil)},
		{name: "refused", err: func(t *testing.T) error {
			return connectTo(t, connectDSN(connectLoopback, closedPort(t), "sslmode=disable"), nil)
		}, want: prefix + "connection refused"},
		{name: "connect-time permission denied is a server error", err: func(t *testing.T) error {
			fake := newConnectFake(t, startupError(pgproto3.ErrorResponse{
				Severity: "FATAL", Code: "42501", Message: "permission denied for database " + configTestDatabase,
			}))
			return connectTo(t, connectDSN(connectLoopback, fake.port, "sslmode=disable"), nil)
		}, want: prefix + "server error SQLSTATE 42501", code: "42501"},
		{name: "binding refusal on a replacement connection", err: func(t *testing.T) error {
			fake := newConnectFake(t, authThenHandle(func(conn net.Conn, _ *pgproto3.Backend) { _, _ = io.Copy(io.Discard, conn) }))
			return connectTo(t, connectDSN(connectLoopback, fake.port, "sslmode=disable"), func(context.Context, *pgconn.PgConn) error {
				return &metadataSchemaError{detail: "the schema is not usable"}
			})
		}, want: "postgres: metadata schema binding refused: the schema is not usable", schema: true},
		{name: "server error with a host", err: fixed(&pgconn.PgError{
			Severity: "ERROR", Code: "57P01", Message: "terminating connection for " + configTestHost + ` in "` + secret + `"`,
		}), want: prefix + "server error SQLSTATE 57P01", code: "57P01"},
		{name: "server error carrying an address", err: fixed(&pgconn.PgError{Code: "08006", Message: hostPort}),
			want: prefix + "server error SQLSTATE 08006", code: "08006"},
		{name: "invalid code", err: fixed(&pgconn.PgError{Code: "x'; 9", Message: hostPort}), want: prefix + "server error", code: "-"},
		{name: "network reset", err: fixed(reset), want: prefix + "connection closed by the server"},
		{name: "network reset after cancellation", ctx: canceledCtx(), err: fixed(reset),
			want: prefix + "connection closed by the server; canceled", wantCtx: context.Canceled},
		{name: "scan error", err: fixed(pgx.ScanArgError{ColumnIndex: 1, Err: errors.New("cannot scan")}), want: prefix + "connection failed"},
		{name: "missing relation", err: fixed(&pgconn.PgError{Code: "42P01", Message: `relation "` + secret + `".schema_migrations`}), want: refusalText, schema: true},
		{name: "permission denied", err: fixed(&pgconn.PgError{Code: "42501", Message: `permission denied for schema "` + secret + `"`}), want: refusalText, schema: true},
		{name: "missing schema", err: fixed(&pgconn.PgError{Code: "3F000", Message: `schema "` + secret + `" does not exist`}), want: refusalText, schema: true},
		{name: "missing function", err: fixed(&pgconn.PgError{Code: "42883", Message: `function ` + secret + `.f() does not exist`}), want: refusalText, schema: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			err := corpusCheckFailure(ctx, tc.err(t))
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.want)
			if tc.schema {
				require.ErrorIs(t, err, ErrMetadataSchema)
				require.NotErrorIs(t, err, ErrConnect)
			} else {
				require.ErrorIs(t, err, ErrConnect)
				require.NotErrorIs(t, err, ErrMetadataSchema)
			}
			require.NotErrorAs(t, err, new(*pgconn.ConnectError))
			var pgErr *pgconn.PgError
			switch tc.code {
			case "":
			case "-":
				require.NotErrorAs(t, err, &pgErr)
			default:
				require.ErrorAs(t, err, &pgErr)
				require.Equal(t, tc.code, pgErr.Code)
				require.Empty(t, pgErr.Message)
			}
			if tc.wantCtx != nil {
				require.ErrorIs(t, err, tc.wantCtx)
			}
			for _, rendered := range []string{err.Error(), fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err)} {
				for _, value := range []string{
					"Secret", configTestHost, configTestUser, configTestPassword, configTestDatabase,
					"db.example.test", "192.0.2.10", connectLoopback, "SQLSTATE x",
				} {
					require.NotContains(t, rendered, value)
				}
			}
		})
	}
}
