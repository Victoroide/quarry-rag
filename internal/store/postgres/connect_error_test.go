package postgres

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	connectLoopback = "127.0.0.1"
	pingPrefix      = "postgres: ping: "
	corpusPrefix    = "postgres: check the metadata corpus: "
	// connectDeadline bounds a whole connection test; every row finishes well inside it.
	connectDeadline = 10 * time.Second
)

// connectFake is a loopback listener whose handler plays the server side of
// each accepted connection. Cleanup closes the listener and every connection,
// then waits for the handlers.
type connectFake struct {
	listener net.Listener
	port     string
	mu       sync.Mutex
	conns    []net.Conn
	wg       sync.WaitGroup
}

func newConnectFake(t *testing.T, handle func(conn net.Conn)) *connectFake {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(connectLoopback, "0"))
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	fake := &connectFake{listener: listener, port: port}
	t.Cleanup(func() {
		_ = listener.Close()
		fake.mu.Lock()
		for _, conn := range fake.conns {
			_ = conn.Close()
		}
		fake.mu.Unlock()
		fake.wg.Wait()
	})
	fake.wg.Add(1)
	go func() {
		defer fake.wg.Done()
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			fake.mu.Lock()
			fake.conns = append(fake.conns, conn)
			fake.mu.Unlock()
			fake.wg.Add(1)
			go func() {
				defer fake.wg.Done()
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(connectDeadline))
				handle(conn)
			}()
		}
	}()
	return fake
}

// closedPort returns a loopback port that nothing listens on. Any listener
// that stays open during the test must be started first so it cannot bind the
// freed port.
func closedPort(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(connectLoopback, "0"))
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, listener.Close())
	return port
}

// silentServer accepts a connection and never answers it.
func silentServer(conn net.Conn) { _, _ = io.Copy(io.Discard, conn) }

// answerSSLRequest reads the SSLRequest packet and replies with one byte.
func answerSSLRequest(conn net.Conn, reply byte) bool {
	request := make([]byte, 8)
	if _, err := io.ReadFull(conn, request); err != nil {
		return false
	}
	_, err := conn.Write([]byte{reply})
	return err == nil
}

// startupError answers the startup message with a server error.
func startupError(fields pgproto3.ErrorResponse) func(net.Conn) {
	return func(conn net.Conn) {
		backend := pgproto3.NewBackend(conn, conn)
		if _, err := backend.ReceiveStartupMessage(); err != nil {
			return
		}
		backend.Send(&fields)
		_ = backend.Flush()
	}
}

func selfSignedCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fixture"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.ParseIP(connectLoopback)},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// connectDSN names the connection markers that no failure text may repeat.
func connectDSN(host, port, extra string) string {
	dsn := "host=" + host + " port=" + port +
		" user=" + configTestUser +
		" password=" + configTestPassword +
		" dbname=" + configTestDatabase
	if extra != "" {
		dsn += " " + extra
	}
	return dsn
}

// requireValueFreeFailure asserts the exact text of a failed connection and that
// neither the text nor any formatting of the error carries a connection value.
func requireValueFreeFailure(t *testing.T, err error, want string, ports ...string) {
	t.Helper()
	requireValueFreeStepFailure(t, err, pingPrefix, want, ports...)
}

// requireValueFreeStepFailure is requireValueFreeFailure for the operation whose
// error text begins with prefix.
func requireValueFreeStepFailure(t *testing.T, err error, prefix, want string, extra ...string) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, prefix+want, err.Error())
	forbidden := append([]string{
		configTestUser, configTestPassword, configTestDatabase, configTestHost, connectLoopback,
	}, extra...)
	for _, rendered := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%v", err)} {
		for _, value := range forbidden {
			require.NotContains(t, rendered, value)
		}
	}
	require.ErrorIs(t, err, ErrConnect)
	require.NotErrorAs(t, err, new(*pgconn.ConnectError))
	require.NotErrorAs(t, err, new(*pgconn.ParseConfigError))
}

func connectClient(t *testing.T, dsn string) error {
	t.Helper()
	isolatePostgresEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	client, err := NewClient(ctx, dsn)
	if err == nil {
		_ = client.Close(ctx)
		t.Fatal("the connection unexpectedly succeeded")
	}
	return err
}

func TestConnectionFailure(t *testing.T) {
	isolatePostgresEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), connectDeadline)
	defer cancel()
	require.NoError(t, ConnectionFailure(ctx, "read", nil))

	const port = "1"
	_, dialErr := pgconn.Connect(ctx, connectDSN(connectLoopback, port, "sslmode=disable"))
	require.ErrorAs(t, dialErr, new(*pgconn.ConnectError))
	safeErr := ConnectionFailure(ctx, "read", dialErr)
	require.EqualError(t, safeErr, "postgres: read: connection refused")
	require.ErrorIs(t, safeErr, ErrConnect)
	require.NotErrorAs(t, safeErr, new(*pgconn.ConnectError))
	for _, rendered := range []string{safeErr.Error(), fmt.Sprintf("%+v", safeErr), fmt.Sprintf("%v", safeErr)} {
		for _, value := range []string{configTestUser, configTestPassword, configTestDatabase, configTestHost, connectLoopback} {
			require.NotContains(t, rendered, value)
		}
		require.NotContains(t, rendered, net.JoinHostPort(connectLoopback, port))
	}

	canceledCtx, stop := context.WithCancel(ctx)
	stop()
	canceledErr := ConnectionFailure(canceledCtx, "read", dialErr)
	require.EqualError(t, canceledErr, "postgres: read: connection refused; canceled")
	require.ErrorIs(t, canceledErr, context.Canceled)
}

func TestConnectFailureClasses(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		port := closedPort(t)
		err := connectClient(t, connectDSN(connectLoopback, port, "sslmode=disable"))
		requireValueFreeFailure(t, err, "connection refused", port)
	})

	t.Run("dns", func(t *testing.T) {
		err := connectClient(t, connectDSN(configTestHost, "1", "sslmode=disable"))
		requireValueFreeFailure(t, err, "host name lookup failed")
	})

	t.Run("tls refused", func(t *testing.T) {
		fake := newConnectFake(t, func(conn net.Conn) { answerSSLRequest(conn, 'N') })
		err := connectClient(t, connectDSN(connectLoopback, fake.port, "sslmode=require"))
		requireValueFreeFailure(t, err, "TLS failure", fake.port)
	})

	t.Run("tls handshake", func(t *testing.T) {
		fake := newConnectFake(t, func(conn net.Conn) {
			if answerSSLRequest(conn, 'S') {
				_, _ = conn.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\nnot a TLS server"))
				_, _ = io.Copy(io.Discard, conn)
			}
		})
		err := connectClient(t, connectDSN(connectLoopback, fake.port, "sslmode=require"))
		requireValueFreeFailure(t, err, "TLS failure", fake.port)
	})

	t.Run("tls verify", func(t *testing.T) {
		certificate := selfSignedCertificate(t)
		fake := newConnectFake(t, func(conn net.Conn) {
			if !answerSSLRequest(conn, 'S') {
				return
			}
			server := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
			_ = server.HandshakeContext(t.Context())
		})
		err := connectClient(t, connectDSN(connectLoopback, fake.port, "sslmode=verify-full"))
		requireValueFreeFailure(t, err, "TLS failure", fake.port)
	})

	t.Run("server error", func(t *testing.T) {
		fake := newConnectFake(t, startupError(pgproto3.ErrorResponse{
			Severity: "FATAL", Code: "28P01",
			Message: "password authentication failed for user \"" + configTestUser + "\"",
		}))
		err := connectClient(t, connectDSN(connectLoopback, fake.port, "sslmode=disable"))
		requireValueFreeFailure(t, err, "server error SQLSTATE 28P01", fake.port)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "28P01", pgErr.Code)
		require.Equal(t, "FATAL", pgErr.Severity)
		require.Empty(t, pgErr.Message)
		require.Empty(t, pgErr.Detail)
		require.Empty(t, pgErr.Hint)
	})

	t.Run("bad code", func(t *testing.T) {
		fake := newConnectFake(t, startupError(pgproto3.ErrorResponse{
			Severity: "FATAL", Code: "28P01\n<script>", Message: configTestUser,
		}))
		err := connectClient(t, connectDSN(connectLoopback, fake.port, "sslmode=disable"))
		requireValueFreeFailure(t, err, "server error", fake.port)
		var pgErr *pgconn.PgError
		require.NotErrorAs(t, err, &pgErr)
	})

	t.Run("eof", func(t *testing.T) {
		fake := newConnectFake(t, func(conn net.Conn) {
			_, _ = pgproto3.NewBackend(conn, conn).ReceiveStartupMessage()
		})
		err := connectClient(t, connectDSN(connectLoopback, fake.port, "sslmode=disable"))
		requireValueFreeFailure(t, err, "connection closed by the server", fake.port)
	})

	t.Run("two refused", func(t *testing.T) {
		first, second := closedPort(t), closedPort(t)
		err := connectClient(t, connectDSN(connectLoopback+","+connectLoopback, first+","+second, "sslmode=disable"))
		requireValueFreeFailure(t, err, "connection refused", first, second)
	})

	t.Run("mixed", func(t *testing.T) {
		fake := newConnectFake(t, startupError(pgproto3.ErrorResponse{
			Severity: "FATAL", Code: "28P01", Message: "password authentication failed for user \"" + configTestUser + "\"",
		}))
		refused := closedPort(t)
		require.NotEqual(t, refused, fake.port)
		err := connectClient(t, connectDSN(connectLoopback+","+connectLoopback, refused+","+fake.port, "sslmode=disable"))
		requireValueFreeFailure(t, err, "connection refused; server error SQLSTATE 28P01", refused, fake.port)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "28P01", pgErr.Code)
		require.Empty(t, pgErr.Message)
	})
}

// hangGuard only ends a call that never returns. The tests judge the error of
// the call, never how long it took.
const hangGuard = 30 * time.Second

// newClientWithin returns the error of NewClient, and fails the test when the
// call has not returned after hangGuard.
func newClientWithin(ctx context.Context, t *testing.T, dsn string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := NewClient(ctx, dsn)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(hangGuard):
		t.Fatalf("NewClient did not return within %s", hangGuard)
		return nil
	}
}

func TestConnectFailureContext(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		isolatePostgresEnv(t)
		fake := newConnectFake(t, silentServer)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(150*time.Millisecond, cancel)
		err := newClientWithin(ctx, t, connectDSN(connectLoopback, fake.port, "sslmode=disable"))
		requireValueFreeFailure(t, err, "canceled", fake.port)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("deadline", func(t *testing.T) {
		isolatePostgresEnv(t)
		fake := newConnectFake(t, silentServer)
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		err := newClientWithin(ctx, t, connectDSN(connectLoopback, fake.port, "sslmode=disable"))
		requireValueFreeFailure(t, err, "timed out", fake.port)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, context.Canceled)
	})

	t.Run("connect_timeout", func(t *testing.T) {
		fake := newConnectFake(t, silentServer)
		err := connectClient(t, connectDSN(connectLoopback, fake.port, "sslmode=disable connect_timeout=1"))
		requireValueFreeFailure(t, err, "timed out", fake.port)
	})
}

func TestConnectFailureKeepsSchemaRefusal(t *testing.T) {
	isolatePostgresEnv(t)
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
	_, err := NewClient(ctx, connectDSN(connectLoopback, fake.port, "sslmode=disable"), hook)
	require.ErrorIs(t, err, ErrMetadataSchema)
	require.NotErrorIs(t, err, ErrConnect)
	require.NotErrorAs(t, err, new(*pgconn.ConnectError))
	for _, value := range []string{configTestUser, configTestPassword, configTestDatabase, connectLoopback, fake.port} {
		require.NotContains(t, err.Error(), value)
	}
}

// stagedError reproduces the shape of one pgx dial failure: the address and
// host first, then the stage message wrapping the cause.
type stagedError struct {
	address, stage string
	err            error
}

func (e *stagedError) Error() string { return e.address + " (host): " + e.Unwrap().Error() }

func (e *stagedError) Unwrap() error { return fmt.Errorf("%s: %w", e.stage, e.err) }

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return false }

func TestConnectFailureClassifiesDriverErrors(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	staged := func(stage string, err error) error {
		return &stagedError{address: "10.0.0.1:5432", stage: stage, err: err}
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"canceled", context.Canceled, "canceled"},
		{"deadline", context.DeadlineExceeded, "timed out"},
		{"wrapped deadline", fmt.Errorf("dial: %w", context.DeadlineExceeded), "timed out"},
		{"server error", &pgconn.PgError{Code: "3D000", Message: "database \"" + configTestDatabase + "\" does not exist"}, "server error SQLSTATE 3D000"},
		{"lowercase code", &pgconn.PgError{Code: "3d000"}, "server error"},
		{"short code", &pgconn.PgError{Code: "3D00"}, "server error"},
		{"empty code", &pgconn.PgError{}, "server error"},
		{"sasl code first", staged("failed SASL auth", &pgconn.PgError{Code: "28P01"}), "server error SQLSTATE 28P01"},
		{"tls stage", staged("tls error", errors.New("server refused TLS connection")), "TLS failure"},
		{"sasl", staged("failed SASL auth", errors.New("scram: bad proof")), "authentication failed"},
		{"gss", staged("failed GSS auth", errors.New("no ticket")), "authentication failed"},
		{"password write", staged("failed to write password message", io.ErrClosedPipe), "authentication failed"},
		{"require_auth", staged("require_auth check failed", errors.New("server did not offer md5")), "authentication failed"},
		{"channel binding", staged("channel binding check failed", errors.New("channel binding required")), "authentication failed"},
		{"sslcertmode", staged("sslcertmode check failed", errors.New("certificate was not requested")), "authentication failed"},
		{"validate connect", staged("ValidateConnect failed", errors.New("server is not in hot standby mode")), "server rejected by target_session_attrs"},
		{"old protocol", staged("server protocol version too low", nil), "protocol failure"},
		{"unexpected message", staged("received unexpected message", errors.New("*pgproto3.Bind")), "protocol failure"},
		{"protocol error", staged("protocol error", errors.New("received ReadyForQuery before AuthenticationOk")), "protocol failure"},
		{"stage prefix needs the separator", staged("tls errors", errors.New("x")), "connection failed"},
		{"dns", &net.DNSError{Err: "no such host", Name: configTestHost, IsNotFound: true}, "host name lookup failed"},
		{"record header", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, "TLS failure"},
		{"alert", tls.AlertError(42), "TLS failure"},
		{"certificate verification", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, "TLS failure"},
		{"unknown authority", x509.UnknownAuthorityError{}, "TLS failure"},
		{"hostname", x509.HostnameError{Host: configTestHost}, "TLS failure"},
		{"invalid certificate", x509.CertificateInvalidError{Reason: x509.Expired}, "TLS failure"},
		{"refused", staged("dial error", refused), "connection refused"},
		{"reset", staged("failed to receive message", &net.OpError{Op: "read", Err: syscall.ECONNRESET}), "connection closed by the server"},
		{"eof", staged("failed to receive message", io.EOF), "connection closed by the server"},
		{"unexpected eof", staged("failed to receive message", io.ErrUnexpectedEOF), "connection closed by the server"},
		{"net timeout", &net.OpError{Op: "read", Err: timeoutError{}}, "timed out"},
		{"other network", &net.OpError{Op: "dial", Err: errors.New("network is unreachable")}, "network error"},
		{"unknown", errors.New("something " + configTestUser), "connection failed"},
		{"two hosts", errors.Join(staged("dial error", refused), staged("dial error", refused)), "connection refused"},
		{"ordered", errors.Join(&net.DNSError{Name: configTestHost}, staged("dial error", refused), &pgconn.PgError{Code: "28P01"}), "host name lookup failed; connection refused; server error SQLSTATE 28P01"},
		{"distinct codes", errors.Join(&pgconn.PgError{Code: "28P01"}, &pgconn.PgError{Code: "3D000"}), "server error SQLSTATE 28P01; server error SQLSTATE 3D000"},
		{"nested join", fmt.Errorf("hostname resolving error: %w", errors.Join(&net.DNSError{Name: configTestHost}, refused)), "host name lookup failed; connection refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := connectFailure(t.Context(), "ping", tc.err)
			require.Equal(t, pingPrefix+tc.want, err.Error())
			require.ErrorIs(t, err, ErrConnect)
			require.NotContains(t, err.Error(), configTestUser)
			require.NotContains(t, err.Error(), configTestDatabase)
			require.NotContains(t, err.Error(), configTestHost)
		})
	}
}

func TestConnectFailureContextIdentity(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()

	t.Run("canceled context with an unrelated error", func(t *testing.T) {
		err := connectFailure(canceled, "ping", errors.New("broken"))
		require.Equal(t, pingPrefix+"connection failed; canceled", err.Error())
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	})
	t.Run("expired context with an unrelated error", func(t *testing.T) {
		err := connectFailure(expired, "ping", errors.New("broken"))
		require.Equal(t, pingPrefix+"connection failed; timed out", err.Error())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, context.Canceled)
	})
	t.Run("context class is not repeated", func(t *testing.T) {
		err := connectFailure(canceled, "ping", fmt.Errorf("dial: %w", context.Canceled))
		require.Equal(t, pingPrefix+"canceled", err.Error())
		require.ErrorIs(t, err, context.Canceled)
	})
	t.Run("driver deadline on a live context", func(t *testing.T) {
		err := connectFailure(t.Context(), "ping", context.DeadlineExceeded)
		require.Equal(t, pingPrefix+"timed out", err.Error())
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
	t.Run("a server error keeps its code and loses its text", func(t *testing.T) {
		source := &pgconn.PgError{
			Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "28P01",
			Message: configTestUser, Detail: configTestDatabase, Hint: configTestPassword,
			Where: configTestHost, SchemaName: "s", TableName: "t", ColumnName: "c",
			DataTypeName: "d", ConstraintName: "n", File: "f", Routine: "r", Position: 7,
		}
		err := connectFailure(t.Context(), "ping", source)
		var got *pgconn.PgError
		require.ErrorAs(t, err, &got)
		require.NotSame(t, source, got)
		require.Equal(t, &pgconn.PgError{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "28P01"}, got)
		require.Equal(t, configTestUser, source.Message, "the driver error is left untouched")
	})
	t.Run("nil", func(t *testing.T) {
		require.NoError(t, connectFailure(t.Context(), "ping", nil))
	})
}

func TestConnectFailureBranchCap(t *testing.T) {
	const total = 200
	dns := &net.DNSError{Name: configTestHost}
	refused := &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}

	t.Run("every branch classified", func(t *testing.T) {
		branches := make([]error, 0, 10)
		for range 10 {
			branches = append(branches, dns)
		}
		err := connectFailure(t.Context(), "ping", errors.Join(branches...))
		require.Equal(t, pingPrefix+"host name lookup failed", err.Error())
	})
	t.Run("the rest folds into one class", func(t *testing.T) {
		branches := make([]error, 0, total)
		for range total {
			branches = append(branches, dns)
		}
		err := connectFailure(t.Context(), "ping", errors.Join(branches...))
		require.Equal(t, pingPrefix+"host name lookup failed; connection failed", err.Error())
	})
	t.Run("classes past the cap are not reported", func(t *testing.T) {
		branches := make([]error, 0, total)
		for range 10 {
			branches = append(branches, dns)
		}
		for len(branches) < total {
			branches = append(branches, refused)
		}
		branches = append(branches, &pgconn.PgError{Code: "28P01"})
		err := connectFailure(t.Context(), "ping", errors.Join(branches...))
		require.Equal(t, pingPrefix+"host name lookup failed; connection refused; connection failed", err.Error())
		var pgErr *pgconn.PgError
		require.NotErrorAs(t, err, &pgErr)
	})
	t.Run("deep nesting is bounded", func(t *testing.T) {
		var nested error = dns
		for range 10_000 {
			nested = errors.Join(nested, refused)
		}
		err := connectFailure(t.Context(), "ping", nested)
		require.Equal(t, pingPrefix+"connection failed", err.Error())
	})
}

func TestConnectFailureStepLabel(t *testing.T) {
	err := connectFailure(t.Context(), "open writer session", syscall.ECONNREFUSED)
	require.Equal(t, "postgres: open writer session: connection refused", err.Error())
	require.ErrorIs(t, err, ErrConnect)
	require.Equal(t, "postgres: connection failed", ErrConnect.Error())
	require.False(t, strings.Contains(ErrConnect.Error(), "ping"))
}

func TestConnectFailureIsAnUnreachableStoreForOtherPackages(t *testing.T) {
	err := connectFailure(t.Context(), pooledConnectStep, syscall.ECONNREFUSED)
	require.ErrorIs(t, err, domain.ErrStoreUnreachable)
	refusal := connectFailure(t.Context(), pooledConnectStep, &metadataSchemaError{detail: "the schema is not usable"})
	require.NotErrorIs(t, refusal, domain.ErrStoreUnreachable, "a schema refusal is not an unreachable database")
}

func TestConnectFailurePreservesMetadataSchemaRefusal(t *testing.T) {
	refusal := &metadataSchemaError{detail: "the schema is not usable"}
	wrapped := fmt.Errorf("failed to connect to `user=%s database=%s`: %w", configTestUser, configTestDatabase, refusal)

	got := connectFailure(t.Context(), "ping", wrapped)
	require.ErrorIs(t, got, ErrMetadataSchema)
	require.NotErrorIs(t, got, ErrConnect)
	require.Equal(t, refusal.Error(), got.Error())
	require.NotContains(t, got.Error(), configTestUser)
	require.NotContains(t, got.Error(), configTestDatabase)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	gotCanceled := connectFailure(canceled, "ping", fmt.Errorf("connect %s: %w", configTestHost, ErrMetadataSchema))
	require.ErrorIs(t, gotCanceled, ErrMetadataSchema)
	require.ErrorIs(t, gotCanceled, context.Canceled)
	require.NotErrorIs(t, gotCanceled, ErrConnect)
	require.NotContains(t, gotCanceled.Error(), configTestHost)
}

// retryableFailure is a driver error that reports whether it is safe to retry.
type retryableFailure struct{ retry bool }

func (retryableFailure) Error() string       { return "synthetic failure" }
func (r retryableFailure) SafeToRetry() bool { return r.retry }
func (r retryableFailure) Unwrap() error     { return syscall.ECONNREFUSED }

func TestConnectFailureKeepsRetrySemantics(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"retryable", retryableFailure{retry: true}},
		{"not retryable", retryableFailure{retry: false}},
		{"wrapped retryable", fmt.Errorf("dial: %w", retryableFailure{retry: true})},
		{"joined retryable", errors.Join(syscall.ECONNRESET, retryableFailure{retry: true})},
		{"no report", syscall.ECONNREFUSED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := connectFailure(t.Context(), "ping", tc.err)
			require.Equal(t, pgconn.SafeToRetry(tc.err), pgconn.SafeToRetry(failure))
		})
	}
	require.True(t, pgconn.SafeToRetry(connectFailure(t.Context(), "ping", retryableFailure{retry: true})))
	require.False(t, pgconn.SafeToRetry(connectFailure(t.Context(), "ping", retryableFailure{retry: false})))
}

func TestConnectFailureKeepsClassesOfARedactedFailure(t *testing.T) {
	server := &pgconn.PgError{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "28000", Message: "role " + configTestUser}
	for _, tc := range []struct {
		name  string
		first error
		want  string
	}{
		{"refused", syscall.ECONNREFUSED, "postgres: read: connection refused"},
		{"several classes", errors.Join(syscall.ECONNREFUSED, io.EOF), "postgres: read: connection refused; connection closed by the server"},
		{"server error", server, "postgres: read: server error SQLSTATE 28000"},
		{"retryable", retryableFailure{retry: true}, "postgres: read: connection refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redacted := connectFailure(t.Context(), "connect", tc.first)
			wrapped := fmt.Errorf("postgres: read vector state: %w", redacted)
			for _, err := range []error{redacted, wrapped, errors.Join(wrapped, redacted)} {
				again := connectFailure(t.Context(), "read", err)
				requireValueFreeStepFailure(t, again, "postgres: read: ", strings.TrimPrefix(tc.want, "postgres: read: "))
				require.Equal(t, pgconn.SafeToRetry(tc.first), pgconn.SafeToRetry(again))
			}
		})
	}

	t.Run("keeps the server error", func(t *testing.T) {
		again := connectFailure(t.Context(), "read", connectFailure(t.Context(), "connect", server))
		var kept *pgconn.PgError
		require.ErrorAs(t, again, &kept)
		require.Equal(t, "28000", kept.Code)
		require.Empty(t, kept.Message)
	})

	t.Run("keeps the context error", func(t *testing.T) {
		first := connectFailure(t.Context(), "connect", context.DeadlineExceeded)
		again := connectFailure(t.Context(), "read", first)
		require.ErrorIs(t, again, context.DeadlineExceeded)
		require.NotErrorIs(t, again, context.Canceled)
		require.Equal(t, "postgres: read: timed out", again.Error())

		firstCanceled := connectFailure(t.Context(), "connect", context.Canceled)
		againCanceled := connectFailure(t.Context(), "read", firstCanceled)
		require.ErrorIs(t, againCanceled, context.Canceled)
		require.NotErrorIs(t, againCanceled, context.DeadlineExceeded)
		require.Equal(t, "postgres: read: canceled", againCanceled.Error())
	})

	t.Run("adds a context that ended since", func(t *testing.T) {
		first := connectFailure(t.Context(), "connect", syscall.ECONNREFUSED)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		again := connectFailure(ctx, "read", first)
		require.ErrorIs(t, again, context.Canceled)
		require.Equal(t, "postgres: read: connection refused; canceled", again.Error())
	})
}
