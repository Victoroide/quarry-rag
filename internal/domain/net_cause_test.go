package domain

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// dial opens a connection to address.
func dial(t *testing.T, address string) (net.Conn, error) {
	t.Helper()
	return (&net.Dialer{}).DialContext(t.Context(), "tcp", address)
}

// listen returns a listener that runs serve for each connection.
func listen(t *testing.T, serve func(net.Conn)) net.Listener {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return listener
}

func TestClassifyNetErrorRealFaults(t *testing.T) {
	closed, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddress := closed.Addr().String()
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	silent := listen(t, func(conn net.Conn) { <-hold; _ = conn.Close() })
	dropping := listen(t, func(conn net.Conn) { _ = conn.Close() })
	selfSigned := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(selfSigned.Close)

	for _, tc := range []struct {
		name string
		fail func() error
		want NetCause
	}{
		{"closed port", func() error { _, err := dial(t, closedAddress); return err }, NetCauseRefused},
		{"unknown name", func() error { _, err := dial(t, "quarry-host.invalid:80"); return err }, NetCauseDNS},
		{"self-signed certificate", func() error {
			conn, err := (&tls.Dialer{Config: &tls.Config{ServerName: "example.test"}}).DialContext(t.Context(), "tcp", selfSigned.Listener.Addr().String())
			if conn != nil {
				_ = conn.Close()
			}
			return err
		}, NetCauseTLS},
		{"server that never answers", func() error {
			conn, err := dial(t, silent.Addr().String())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			if deadlineErr := conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); deadlineErr != nil {
				return deadlineErr
			}
			_, err = conn.Read(make([]byte, 1))
			return err
		}, NetCauseTimeout},
		{"connection closed", func() error {
			conn, err := dial(t, dropping.Addr().String())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			_, err = io.ReadAll(conn)
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return err
		}, NetCauseClosed},
		{"wrapped", func() error { _, err := dial(t, closedAddress); return fmt.Errorf("outer: %w", err) }, NetCauseRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.fail()
			if err == nil {
				t.Fatal("the operation did not fail")
			}
			if got := ClassifyNetError(err); got != tc.want {
				t.Fatalf("ClassifyNetError(%v) = %q, want %q", err, got, tc.want)
			}
		})
	}
}

func TestClassifyNetErrorOtherErrors(t *testing.T) {
	for _, err := range []error{nil, errors.New("connection refused"), fmt.Errorf("wrapped: %w", errors.New("x"))} {
		if got := ClassifyNetError(err); got != NetCauseNone || got.String() != "" {
			t.Errorf("ClassifyNetError(%v) = %q, want none", err, got)
		}
	}
	for _, op := range []string{"remote error", "local error"} {
		if got := ClassifyNetError(fmt.Errorf("post: %w", &net.OpError{Op: op, Err: errors.New("tls: handshake failure")})); got != NetCauseTLS {
			t.Errorf("a TLS alert (%s) is %q", op, got)
		}
	}
	if got := ClassifyNetError(&net.OpError{Op: "dial", Err: errors.New("unreachable")}); got != NetCauseNetwork {
		t.Errorf("a network operation error is %q", got)
	}
}

func TestNetCauseTextsDiffer(t *testing.T) {
	seen := map[string]NetCause{}
	for _, cause := range []NetCause{NetCauseDNS, NetCauseTLS, NetCauseRefused, NetCauseClosed, NetCauseTimeout, NetCauseNetwork} {
		text := cause.String()
		if text == "" || seen[text] != NetCauseNone {
			t.Fatalf("cause %d has the text %q of another cause or none", cause, text)
		}
		seen[text] = cause
	}
}
