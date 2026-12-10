package postgres

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// How the schema server answers a query.
const (
	answerSchema int32 = iota
	answerNull
	answerError
	answerClose
	answerNothing
)

type sessionParam struct {
	name  string
	value string
}

// schemaServer speaks just enough of the PostgreSQL wire protocol to accept
// connections, answer extended-protocol unnamed-statement checks with one name
// value, and answer simple-protocol liveness pings, so that the pooled schema
// check can be tested without a database. By default it reports neither
// standard_conforming_strings nor client_encoding.
type schemaServer struct {
	listener         net.Listener
	params           []sessionParam
	schema           atomic.Pointer[string]
	mode             atomic.Int32
	once             atomic.Int32 // answers the next query only, then falls back to mode
	queries          chan string
	reached          chan struct{} // signals a query that the server leaves unanswered
	opened           atomic.Int32
	closed           atomic.Int32
	pings            atomic.Int32
	namedStatements  atomic.Int32
	unexpectedSimple atomic.Int32
	syncs            atomic.Int32 // extended-protocol round trips; one check is exactly one
}

func startSchemaServer(t *testing.T, schema string, params ...sessionParam) *schemaServer {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &schemaServer{
		listener: listener,
		params:   append([]sessionParam(nil), params...),
		queries:  make(chan string, 64),
		reached:  make(chan struct{}, 8),
	}
	s.setSchema(schema)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *schemaServer) setSchema(schema string) { s.schema.Store(&schema) }

func (s *schemaServer) dsn() string {
	_, port, _ := net.SplitHostPort(s.listener.Addr().String())
	return "host=127.0.0.1 port=" + port + " user=quarry database=quarry sslmode=disable"
}

func (s *schemaServer) connect(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), s.dsn())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	return conn
}

func (s *schemaServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	backend := pgproto3.NewBackend(conn, conn)
	start, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := start.(*pgproto3.StartupMessage); !ok {
		return
	}
	s.opened.Add(1)
	defer s.closed.Add(1)
	backend.Send(&pgproto3.AuthenticationOk{})
	for _, param := range s.params {
		backend.Send(&pgproto3.ParameterStatus{Name: param.name, Value: param.value})
	}
	backend.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if backend.Flush() != nil {
		return
	}
	var parsed bool
	for {
		message, receiveErr := backend.Receive()
		if receiveErr != nil {
			return
		}
		switch msg := message.(type) {
		case *pgproto3.Query:
			if msg.String != "-- ping" {
				s.unexpectedSimple.Add(1)
				return
			}
			s.pings.Add(1)
			backend.Send(&pgproto3.EmptyQueryResponse{})
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if backend.Flush() != nil {
				return
			}
		case *pgproto3.Parse:
			if msg.Name != "" {
				s.namedStatements.Add(1)
				return
			}
			s.queries <- msg.Query
			parsed = true
		case *pgproto3.Bind:
			if msg.PreparedStatement != "" {
				s.namedStatements.Add(1)
				return
			}
		case *pgproto3.Describe, *pgproto3.Execute:
		case *pgproto3.Sync:
			s.syncs.Add(1)
			if !parsed {
				return
			}
			parsed = false
			mode := s.mode.Load()
			if once := s.once.Swap(answerSchema); once != answerSchema {
				mode = once
			}
			switch mode {
			case answerClose:
				return
			case answerNothing:
				s.reached <- struct{}{}
				continue
			case answerError:
				backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "57P01", Message: `terminating connection for "Secret Schema"`})
			default:
				var value []byte
				if mode == answerSchema {
					value = []byte(*s.schema.Load())
				}
				backend.Send(&pgproto3.ParseComplete{})
				backend.Send(&pgproto3.BindComplete{})
				backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("current_schema"), DataTypeOID: 19, DataTypeSize: 64, TypeModifier: -1}}})
				backend.Send(&pgproto3.DataRow{Values: [][]byte{value}})
				backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			}
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if backend.Flush() != nil {
				return
			}
		case *pgproto3.Terminate:
			return
		default:
			return
		}
	}
}

func TestRequirePooledSchemaAcceptsTheBoundSchema(t *testing.T) {
	server := startSchemaServer(t, "Bound Corpus")
	conn := server.connect(t)
	var calls int
	for _, next := range []func(context.Context, *pgx.Conn) (bool, error){
		nil,
		func(context.Context, *pgx.Conn) (bool, error) { calls++; return true, nil },
	} {
		ok, err := requirePooledSchema("Bound Corpus", next)(t.Context(), conn)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, currentSchemaQuery, <-server.queries, "one statement, with the extended protocol and unnamed statement, per check")
	}
	require.Equal(t, 1, calls)
	require.Zero(t, server.namedStatements.Load())
	require.Zero(t, server.unexpectedSimple.Load())
	require.Equal(t, int32(2), server.syncs.Load(), "one round trip per check, not a describe followed by an execute")
}

func TestRequirePooledSchemaRefusesAnotherSchemaWithoutRunningNext(t *testing.T) {
	for _, test := range []struct {
		name string
		mode int32
		set  string
	}{
		{name: "another schema", mode: answerSchema, set: "Secret Schema"},
		{name: "case differs", mode: answerSchema, set: "BOUND CORPUS"},
		{name: "empty name", mode: answerSchema, set: ""},
		{name: "no usable schema", mode: answerNull},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := startSchemaServer(t, test.set)
			server.mode.Store(test.mode)
			conn := server.connect(t)
			var calls int
			ok, err := requirePooledSchema("Bound Corpus", func(context.Context, *pgx.Conn) (bool, error) {
				calls++
				return true, nil
			})(t.Context(), conn)
			require.False(t, ok)
			require.ErrorIs(t, err, ErrMetadataSchema)
			require.Zero(t, calls, "the next hook must never see a wrong-schema connection")
			require.Equal(t, int32(1), server.syncs.Load(), "one round trip per check")
			for _, value := range []string{"Secret", "Bound", "BOUND", "quarry", "127.0.0.1"} {
				require.NotContains(t, err.Error(), value)
			}
		})
	}
}

func TestRequirePooledSchemaReturnsTheNextResultUnchanged(t *testing.T) {
	server := startSchemaServer(t, "Bound Corpus")
	conn := server.connect(t)
	failure := errors.New("prepare failed")
	for _, test := range []struct {
		name string
		ok   bool
		err  error
	}{
		{name: "accepted", ok: true},
		{name: "accepted with an error", ok: true, err: failure},
		{name: "replaced", ok: false},
		{name: "refused", ok: false, err: failure},
	} {
		t.Run(test.name, func(t *testing.T) {
			ok, err := requirePooledSchema("Bound Corpus", func(context.Context, *pgx.Conn) (bool, error) {
				return test.ok, test.err
			})(t.Context(), conn)
			require.Equal(t, test.ok, ok)
			require.Equal(t, test.err, err)
		})
	}
}

func TestRequirePooledSchemaReplacesAConnectionItCannotCheck(t *testing.T) {
	for name, mode := range map[string]int32{"server error": answerError, "closed connection": answerClose} {
		t.Run(name, func(t *testing.T) {
			server := startSchemaServer(t, "Bound Corpus")
			server.mode.Store(mode)
			conn := server.connect(t)
			var calls int
			ok, err := requirePooledSchema("Bound Corpus", func(context.Context, *pgx.Conn) (bool, error) {
				calls++
				return true, nil
			})(t.Context(), conn)
			require.NoError(t, err, "the caller is not refused; the pool opens another connection")
			require.False(t, ok)
			require.Zero(t, calls)
		})
	}
}

func TestRequirePooledSchemaKeepsCallerContextIdentity(t *testing.T) {
	for name, newContext := range map[string]func() (context.Context, context.CancelFunc){
		"canceled": func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		},
		"deadline": func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 100*time.Millisecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := startSchemaServer(t, "Bound Corpus")
			server.mode.Store(answerNothing)
			conn := server.connect(t)
			ctx, cancel := newContext()
			defer cancel()
			go func() {
				select {
				case <-server.reached:
					cancel()
				case <-ctx.Done():
				}
			}()
			ok, err := requirePooledSchema("Bound Corpus", nil)(ctx, conn)
			require.False(t, ok)
			require.Error(t, err)
			require.ErrorIs(t, err, ctx.Err())
			require.NotErrorIs(t, err, ErrMetadataSchema)
			require.True(t, conn.IsClosed(), "an interrupted connection is closed")
		})
	}
}

// poolOnSchemaServer builds a pool bound to schema, as NewClientWithSchema does,
// against a server that answers the schema check. Liveness pings are disabled so
// slow runners do not affect statement counts unless a test calls Ping directly.
func poolOnSchemaServer(t *testing.T, server *schemaServer, schema string, opts ...Option) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig(server.dsn())
	require.NoError(t, err)
	config.MaxConns = 2
	config.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	for _, opt := range opts {
		opt(config)
	}
	config.ConnConfig.RuntimeParams["search_path"] = "unused"
	config.PrepareConn = requirePooledSchema(schema, config.PrepareConn)
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func TestPooledSchemaCheckClosesAndRefusesAStaleConnection(t *testing.T) {
	server := startSchemaServer(t, "Bound Corpus")
	tracer := &metadataStatementTracer{}
	pool := poolOnSchemaServer(t, server, "Bound Corpus", WithQueryTracer(tracer))
	for range 3 {
		conn, err := pool.Acquire(t.Context())
		require.NoError(t, err)
		conn.Release()
	}
	require.Equal(t, int32(1), server.opened.Load(), "a healthy connection is reused")
	require.Len(t, server.queries, 3, "one check per acquisition")
	require.Equal(t, []string{currentSchemaQuery, currentSchemaQuery, currentSchemaQuery}, tracer.snapshot(), "query tracers see the extended-protocol check")

	server.setSchema("Secret Schema")
	conn, err := pool.Acquire(t.Context())
	require.Nil(t, conn)
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.NotContains(t, err.Error(), "Secret")
	require.Eventually(t, func() bool { return server.closed.Load() == 1 }, 5*time.Second, 5*time.Millisecond, "the stale connection is closed")
	require.Eventually(t, func() bool { return pool.Stat().TotalConns() == 0 }, 5*time.Second, 5*time.Millisecond)

	server.setSchema("Bound Corpus")
	conn, err = pool.Acquire(t.Context())
	require.NoError(t, err, "a connection opened after the schema is restored is handed out")
	conn.Release()
	require.Equal(t, int32(2), server.opened.Load())
}

func TestPooledSchemaCheckKeepsOptionHookBehindTheCheck(t *testing.T) {
	server := startSchemaServer(t, "Bound Corpus")
	var calls atomic.Int32
	pool := poolOnSchemaServer(t, server, "Bound Corpus", func(config *pgxpool.Config) {
		config.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
			calls.Add(1)
			return true, nil
		}
	})
	for range 3 {
		conn, err := pool.Acquire(t.Context())
		require.NoError(t, err)
		conn.Release()
	}
	require.Equal(t, int32(3), calls.Load())

	server.setSchema("Secret Schema")
	_, err := pool.Acquire(t.Context())
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.Equal(t, int32(3), calls.Load(), "the option hook never sees the stale connection")
}

func TestPooledSchemaCheckReplacesABrokenConnection(t *testing.T) {
	server := startSchemaServer(t, "Bound Corpus")
	pool := poolOnSchemaServer(t, server, "Bound Corpus")
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	conn.Release()

	// The first connection hangs up when asked, so the pool must replace it
	// and the caller must see no error.
	server.once.Store(answerClose)
	conn, err = pool.Acquire(t.Context())
	require.NoError(t, err)
	conn.Release()
	require.Equal(t, int32(2), server.opened.Load())
}

func TestPooledSchemaCheckHonorsCancellationInThePool(t *testing.T) {
	server := startSchemaServer(t, "Bound Corpus")
	pool := poolOnSchemaServer(t, server, "Bound Corpus")
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	conn.Release()

	server.once.Store(answerNothing)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		<-server.reached
		cancel()
	}()
	_, err = pool.Acquire(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrMetadataSchema)
	require.Eventually(t, func() bool { return pool.Stat().TotalConns() == 0 }, 5*time.Second, 5*time.Millisecond, "the interrupted connection is destroyed")
	require.Equal(t, int32(1), server.opened.Load(), "the caller's cancellation opens no replacement")
}

func TestPooledSchemaCheckAcceptsSessionEncodingAndConformingStrings(t *testing.T) {
	for _, test := range []struct {
		name   string
		params []sessionParam
	}{
		{
			name: "UTF8 and standard_conforming_strings on",
			params: []sessionParam{
				{name: "client_encoding", value: "UTF8"},
				{name: "standard_conforming_strings", value: "on"},
			},
		},
		{
			name: "SQL_ASCII and standard_conforming_strings on",
			params: []sessionParam{
				{name: "client_encoding", value: "SQL_ASCII"},
				{name: "standard_conforming_strings", value: "on"},
			},
		},
		{
			name: "LATIN1 and standard_conforming_strings on",
			params: []sessionParam{
				{name: "client_encoding", value: "LATIN1"},
				{name: "standard_conforming_strings", value: "on"},
			},
		},
		{
			name: "UTF8 and standard_conforming_strings off",
			params: []sessionParam{
				{name: "client_encoding", value: "UTF8"},
				{name: "standard_conforming_strings", value: "off"},
			},
		},
		{
			name: "nothing reported",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			directServer := startSchemaServer(t, "Bound Corpus", test.params...)
			conn := directServer.connect(t)
			ok, err := requirePooledSchema("Bound Corpus", nil)(t.Context(), conn)
			require.NoError(t, err)
			require.True(t, ok)

			directServer.setSchema("Secret Schema")
			ok, err = requirePooledSchema("Bound Corpus", nil)(t.Context(), conn)
			require.False(t, ok)
			require.ErrorIs(t, err, ErrMetadataSchema)
			require.Zero(t, directServer.namedStatements.Load())
			require.Zero(t, directServer.unexpectedSimple.Load())

			poolServer := startSchemaServer(t, "Bound Corpus", test.params...)
			pool := poolOnSchemaServer(t, poolServer, "Bound Corpus",
				maxConnsOption(4),
				func(config *pgxpool.Config) {
					config.ConnConfig.AfterConnect = requireCurrentSchema("Bound Corpus", config.ConnConfig.AfterConnect)
				},
			)
			require.NoError(t, pool.Ping(t.Context()), "startup ping succeeds on this session")
			require.Equal(t, int32(1), poolServer.opened.Load())
			require.Equal(t, int32(1), poolServer.pings.Load())

			for range 3 {
				pooled, acquireErr := pool.Acquire(t.Context())
				require.NoError(t, acquireErr)
				pooled.Release()
			}
			require.Equal(t, int32(1), poolServer.opened.Load(), "the pool reuses the connection without replacing it")

			poolServer.setSchema("Secret Schema")
			pooled, acquireErr := pool.Acquire(t.Context())
			require.Nil(t, pooled)
			require.ErrorIs(t, acquireErr, ErrMetadataSchema)
			require.Eventually(t, func() bool { return poolServer.closed.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
			require.Zero(t, poolServer.namedStatements.Load())
			require.Zero(t, poolServer.unexpectedSimple.Load())
		})
	}
}
