package postgres

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// requireNoSocketAddress fails when text names any of the addresses, the host
// of a TCP address or its port after a separator.
func requireNoSocketAddress(t *testing.T, text string, addrs ...net.Addr) {
	t.Helper()
	for _, addr := range addrs {
		require.NotContains(t, text, addr.String())
		host, port, err := net.SplitHostPort(addr.String())
		if err != nil {
			continue
		}
		require.NotContains(t, text, host)
		require.NotContains(t, text, ":"+port)
	}
}

// tcpPair returns a client connection dialed through addressFreeDial and the
// server side of the same TCP connection.
func tcpPair(t *testing.T) (net.Conn, *net.TCPConn) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			close(accepted)
			return
		}
		accepted <- conn
	}()
	client, err := addressFreeDial((&net.Dialer{}).DialContext)(t.Context(), "tcp", listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	server, ok := (<-accepted).(*net.TCPConn)
	require.True(t, ok)
	t.Cleanup(func() { _ = server.Close() })
	return client, server
}

// resetByPeer closes server so that the client receives a TCP reset, and
// returns the client's read error.
func resetByPeer(t *testing.T, client net.Conn, server *net.TCPConn) error {
	t.Helper()
	require.NoError(t, server.SetLinger(0))
	require.NoError(t, server.Close())
	require.NoError(t, client.SetReadDeadline(time.Now().Add(10*time.Second)))
	_, err := client.Read(make([]byte, 1))
	require.Error(t, err)
	return err
}

func TestAddressFreeConnReadReset(t *testing.T) {
	client, server := tcpPair(t)
	local, remote := client.LocalAddr(), client.RemoteAddr()
	require.Equal(t, server.RemoteAddr().String(), local.String())
	require.Equal(t, server.LocalAddr().String(), remote.String())

	err := resetByPeer(t, client, server)

	requireNoSocketAddress(t, err.Error(), local, remote)
	require.ErrorIs(t, err, syscall.ECONNRESET)
	var op *net.OpError
	require.ErrorAs(t, err, &op)
	require.Equal(t, "read", op.Op)
	require.Equal(t, "tcp", op.Net)
	require.Nil(t, op.Source)
	require.Nil(t, op.Addr)
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		require.Equal(t, "read tcp: read: connection reset by peer", err.Error())
	}
}

func TestAddressFreeConnWriteAfterReset(t *testing.T) {
	client, server := tcpPair(t)
	local, remote := client.LocalAddr(), client.RemoteAddr()
	_ = resetByPeer(t, client, server)

	_, err := client.Write([]byte("after reset"))

	require.Error(t, err)
	requireNoSocketAddress(t, err.Error(), local, remote)
	require.True(t, errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET), "write error: %v", err)
	var op *net.OpError
	require.ErrorAs(t, err, &op)
	require.Equal(t, "write", op.Op)
	require.Nil(t, op.Source)
	require.Nil(t, op.Addr)
}

func TestAddressFreeConnClosed(t *testing.T) {
	cases := map[string]func(net.Conn) error{
		"read": func(conn net.Conn) error {
			_, err := conn.Read(make([]byte, 1))
			return err
		},
		"write": func(conn net.Conn) error {
			_, err := conn.Write([]byte("x"))
			return err
		},
		"second close":       func(conn net.Conn) error { return conn.Close() },
		"set deadline":       func(conn net.Conn) error { return conn.SetDeadline(time.Now()) },
		"set read deadline":  func(conn net.Conn) error { return conn.SetReadDeadline(time.Now()) },
		"set write deadline": func(conn net.Conn) error { return conn.SetWriteDeadline(time.Now()) },
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			client, _ := tcpPair(t)
			local, remote := client.LocalAddr(), client.RemoteAddr()
			require.NoError(t, client.Close())

			err := call(client)

			require.ErrorIs(t, err, net.ErrClosed)
			requireNoSocketAddress(t, err.Error(), local, remote)
			var op *net.OpError
			require.ErrorAs(t, err, &op)
			require.Nil(t, op.Source)
			require.Nil(t, op.Addr)
		})
	}
}

func TestAddressFreeConnTimeout(t *testing.T) {
	client, _ := tcpPair(t)
	local, remote := client.LocalAddr(), client.RemoteAddr()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(-time.Second)))

	_, err := client.Read(make([]byte, 1))

	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout())
	requireNoSocketAddress(t, err.Error(), local, remote)
}

func TestAddressFreeConnUnixSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PostgreSQL clients on windows do not connect over unix sockets")
	}
	path := filepath.Join(t.TempDir(), "s")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			close(accepted)
			return
		}
		accepted <- conn
	}()
	client, err := addressFreeDial((&net.Dialer{}).DialContext)(t.Context(), "unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	server := <-accepted
	require.NotNil(t, server)
	require.NoError(t, server.Close())
	require.NoError(t, client.SetReadDeadline(time.Now().Add(10*time.Second)))
	_, readErr := client.Read(make([]byte, 1))
	require.Error(t, readErr)
	require.NotContains(t, readErr.Error(), path)

	// The peer is gone, so the write fails with the socket path in the
	// standard library's error.
	_, err = client.Write([]byte("after close"))

	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET), "write error: %v", err)
	require.NotContains(t, err.Error(), path)
	var op *net.OpError
	require.ErrorAs(t, err, &op)
	require.Equal(t, "unix", op.Net)
	require.Nil(t, op.Source)
	require.Nil(t, op.Addr)
}

func TestWithoutAddressesKeepsOtherErrors(t *testing.T) {
	bare := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	cases := map[string]error{
		"nil":                         nil,
		"end of file":                 io.EOF,
		"unexpected end":              io.ErrUnexpectedEOF,
		"canceled":                    context.Canceled,
		"operation without addresses": bare,
	}
	for name, err := range cases {
		t.Run(name, func(t *testing.T) {
			got := withoutAddresses(err)
			if err == nil {
				require.NoError(t, got)
				return
			}
			require.Equal(t, err, got)
			require.ErrorIs(t, got, err)
		})
	}
	require.Same(t, bare, withoutAddresses(bare))
}

func TestWithoutAddressesStripsEitherAddress(t *testing.T) {
	addr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 6543}
	cases := map[string]*net.OpError{
		"source only": {Op: "write", Net: "tcp", Source: addr, Err: syscall.EPIPE},
		"addr only":   {Op: "read", Net: "tcp", Addr: addr, Err: syscall.ECONNRESET},
	}
	for name, err := range cases {
		t.Run(name, func(t *testing.T) {
			got := withoutAddresses(err)
			requireNoSocketAddress(t, got.Error(), addr)
			var op *net.OpError
			require.ErrorAs(t, got, &op)
			require.Equal(t, err.Op, op.Op)
			require.Equal(t, err.Net, op.Net)
			require.Nil(t, op.Source)
			require.Nil(t, op.Addr)
			require.ErrorIs(t, got, err.Err)
		})
	}
}

func TestAddressFreeDialKeepsDialErrors(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 5432}, Err: syscall.ECONNREFUSED}
	dial := addressFreeDial(func(context.Context, string, string) (net.Conn, error) {
		return nil, refused
	})

	conn, err := dial(t.Context(), "tcp", "192.0.2.7:5432")

	require.Nil(t, conn)
	require.Same(t, refused, err)
}

func TestPoolConfigDialsAddressFreeConnections(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	for name, dsn := range map[string]string{
		"keyword": "host=127.0.0.1 port=" + port + " user=quarry dbname=quarry sslmode=disable",
		"uri":     "postgres://quarry@127.0.0.1:" + port + "/quarry?sslmode=disable",
	} {
		t.Run(name, func(t *testing.T) {
			config, configErr := poolConfig(dsn)
			require.NoError(t, configErr)

			conn, dialErr := config.ConnConfig.DialFunc(t.Context(), "tcp", listener.Addr().String())

			require.NoError(t, dialErr)
			t.Cleanup(func() { _ = conn.Close() })
			wrapped, ok := conn.(addressFreeConn)
			require.True(t, ok, "dialed %T", conn)
			require.Equal(t, listener.Addr().String(), wrapped.RemoteAddr().String())
		})
	}
}

// What the reset server does with a statement it does not answer itself.
const (
	statementReset = iota
	statementError
)

// resetServer completes PostgreSQL startup, answers liveness pings, BEGIN and
// ROLLBACK, and handles any other statement by resetting the TCP connection or
// by reporting a division by zero.
type resetServer struct {
	listener net.Listener
	failure  int
	mu       sync.Mutex
	peers    []net.Addr
}

func startResetServer(t *testing.T, failure int) *resetServer {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &resetServer{listener: listener, failure: failure}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			s.mu.Lock()
			s.peers = append(s.peers, conn.RemoteAddr())
			s.mu.Unlock()
			go s.serve(conn)
		}
	}()
	return s
}

func (s *resetServer) dsn() string {
	_, port, _ := net.SplitHostPort(s.listener.Addr().String())
	return "host=127.0.0.1 port=" + port + " user=quarry dbname=quarry sslmode=disable"
}

// addresses returns the server address and the address of every client that
// connected so far.
func (s *resetServer) addresses() []net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]net.Addr{s.listener.Addr()}, s.peers...)
}

func (s *resetServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	backend := pgproto3.NewBackend(conn, conn)
	start, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := start.(*pgproto3.StartupMessage); !ok {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "17.0"})
	backend.Send(&pgproto3.ParameterStatus{Name: utf8Session.name, Value: utf8Session.value})
	backend.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if backend.Flush() != nil {
		return
	}
	status := byte('I')
	failed := false
	for {
		message, receiveErr := backend.Receive()
		if receiveErr != nil {
			return
		}
		switch msg := message.(type) {
		case *pgproto3.Query:
			switch strings.ToLower(msg.String) {
			case "-- ping":
				backend.Send(&pgproto3.EmptyQueryResponse{})
			case "begin":
				status = 'T'
				backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
			case "rollback":
				status = 'I'
				backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")})
			default:
				if s.failure == statementReset {
					s.reset(conn)
					return
				}
				backend.Send(divisionByZero())
			}
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: status})
		case *pgproto3.Parse:
			if s.failure == statementReset {
				s.reset(conn)
				return
			}
			failed = true
		case *pgproto3.Sync:
			if failed {
				backend.Send(divisionByZero())
				failed = false
			}
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: status})
		case *pgproto3.Terminate:
			return
		}
		if backend.Flush() != nil {
			return
		}
	}
}

func (s *resetServer) reset(conn net.Conn) {
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
}

func divisionByZero() *pgproto3.ErrorResponse {
	return &pgproto3.ErrorResponse{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: "22012", Message: "division by zero"}
}

// pooledOperations is what the reset test calls on both the client's pool and
// a raw pgx pool.
type pooledOperations interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
	BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error)
	Acquire(ctx context.Context) (*pgxpool.Conn, error)
}

var pooledResetOperations = map[string]func(context.Context, pooledOperations) error{
	"exec": func(ctx context.Context, db pooledOperations) error {
		_, err := db.Exec(ctx, "select $1::int/0", 1)
		return err
	},
	"query row": func(ctx context.Context, db pooledOperations) error {
		var n int
		return db.QueryRow(ctx, "select $1::int/0", 1).Scan(&n)
	},
	"query rows": func(ctx context.Context, db pooledOperations) error {
		rows, err := db.Query(ctx, "select $1::int/0", 1)
		if err != nil {
			return err
		}
		for rows.Next() {
		}
		rows.Close()
		return rows.Err()
	},
	"transaction": func(ctx context.Context, db pooledOperations) error {
		tx, err := db.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		_, err = tx.Exec(ctx, "select $1::int/0", 1)
		return err
	},
	"acquired connection": func(ctx context.Context, db pooledOperations) error {
		conn, err := db.Acquire(ctx)
		if err != nil {
			return err
		}
		defer conn.Release()
		_, err = conn.Exec(ctx, "select $1::int/0", 1)
		return err
	},
	"batch": func(ctx context.Context, db pooledOperations) error {
		batch := &pgx.Batch{}
		batch.Queue("select $1::int/0", 1)
		results := db.SendBatch(ctx, batch)
		_, err := results.Exec()
		closeErr := results.Close()
		if err == nil {
			return closeErr
		}
		return err
	},
}

// resetTestPools returns the client's pool for dsn and a raw pgx pool built
// from the same configuration with the driver's own dial function.
func resetTestPools(t *testing.T, dsn string) (client *Pool, raw *pgxpool.Pool) {
	t.Helper()
	config, err := poolConfig(dsn)
	require.NoError(t, err)
	config.MinConns = 0
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	rawConfig, err := poolConfig(dsn)
	require.NoError(t, err)
	driver, err := pgconn.ParseConfig(dsn)
	require.NoError(t, err)
	rawConfig.ConnConfig.DialFunc = driver.DialFunc
	rawConfig.MinConns = 0
	raw, err = pgxpool.NewWithConfig(t.Context(), rawConfig)
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	return &Pool{Pool: pool}, raw
}

func TestPoolOpenConnectionResetOmitsAddresses(t *testing.T) {
	for name, operation := range pooledResetOperations {
		t.Run(name, func(t *testing.T) {
			server := startResetServer(t, statementReset)
			pool, raw := resetTestPools(t, server.dsn())

			err := operation(t.Context(), pool)
			rawErr := operation(t.Context(), raw)

			require.Error(t, err)
			require.Error(t, rawErr)
			// Without the wrapper the same failure names the endpoints.
			require.Contains(t, rawErr.Error(), "127.0.0.1:")
			require.NotContains(t, err.Error(), "127.0.0.1")
			requireNoSocketAddress(t, err.Error(), server.addresses()...)
			require.True(t, errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.ErrUnexpectedEOF), "error: %v", err)
			require.Equal(t, pgconn.SafeToRetry(rawErr), pgconn.SafeToRetry(err))
			require.Equal(t, sqlMutationUnconfirmed(rawErr), sqlMutationUnconfirmed(err))
			require.Equal(t, sessionLost(rawErr), sessionLost(err))
		})
	}
}

func TestPoolOpenConnectionCanceledBeforeCall(t *testing.T) {
	for name, operation := range pooledResetOperations {
		t.Run(name, func(t *testing.T) {
			server := startResetServer(t, statementReset)
			pool, _ := resetTestPools(t, server.dsn())
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			err := operation(ctx, pool)

			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestPoolOpenConnectionKeepsServerErrors(t *testing.T) {
	for name, operation := range pooledResetOperations {
		t.Run(name, func(t *testing.T) {
			server := startResetServer(t, statementError)
			pool, _ := resetTestPools(t, server.dsn())

			err := operation(t.Context(), pool)

			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "22012", pgErr.Code)
			require.Equal(t, "division by zero", pgErr.Message)
		})
	}
}

func TestDedicatedSessionsDialAddressFree(t *testing.T) {
	server := startResetServer(t, statementReset)
	client, err := NewClient(t.Context(), server.dsn())
	require.NoError(t, err)
	t.Cleanup(client.Pool.Close)

	conn, err := pgx.ConnectConfig(t.Context(), client.Pool.Config().ConnConfig)

	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	_, ok := conn.PgConn().Conn().(addressFreeConn)
	require.True(t, ok, "dedicated session transport is %T", conn.PgConn().Conn())
}
