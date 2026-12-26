package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/stretchr/testify/require"
)

// fakePostgres is a server that speaks just enough of the PostgreSQL protocol to
// refuse a login. What it says holds the password, as the message of a server can.
type fakePostgres struct {
	address string
}

// refuse says what the server does after the start message: an error that repeats the
// password, no answer at all, or garbage.
func startFakePostgres(t *testing.T, how string) *fakePostgres {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var open sync.WaitGroup
	conns := make(chan net.Conn, 16)
	t.Cleanup(func() {
		_ = listener.Close()
		close(conns)
		for conn := range conns {
			_ = conn.Close()
		}
		open.Wait()
	})
	open.Go(func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			conns <- conn
			open.Go(func() { serveFakePostgres(conn, how) })
		}
	})
	return &fakePostgres{address: listener.Addr().String()}
}

func serveFakePostgres(conn net.Conn, how string) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	for {
		var size [4]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			return
		}
		body := make([]byte, binary.BigEndian.Uint32(size[:])-4)
		if _, err := io.ReadFull(conn, body); err != nil {
			return
		}
		if len(body) == 4 && binary.BigEndian.Uint32(body) == 80877103 {
			_, _ = conn.Write([]byte("N"))
			continue
		}
		break
	}
	switch how {
	case "error":
		message := "password authentication failed for user \"rag\" (password " + testDBSecret + ", postgres://rag:" + testDBSecret + "@db.internal/rag)"
		var fields []byte
		for _, field := range [][2]string{{"S", "FATAL"}, {"C", "28P01"}, {"M", message}} {
			fields = append(append(fields, field[0][0]), append([]byte(field[1]), 0)...)
		}
		fields = append(fields, 0)
		if size := len(fields) + 4; size <= math.MaxUint16 {
			packet := append([]byte{'E', 0, 0, 0, 0}, fields...)
			binary.BigEndian.PutUint32(packet[1:5], uint32(size))
			_, _ = conn.Write(packet)
		}
	case "garbage":
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\n\r\n" + testDBSecret))
	case "silent":
		time.Sleep(5 * time.Second)
	}
}

// Whatever fails, no line holds a secret: not the key that the server echoes, not
// the password of the database, not the password of an address.
func TestCheckPrintsNoSecretForAnyKindOfFailure(t *testing.T) {
	secrets := []string{testKey, testRerankKey, testDBSecret, testAddrToken, "The pump needs 3 bar.", "token-for-callers-9001"}
	hang := func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}
	garbage := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "not json: "+testKey+" "+testAddrToken)
	}
	cut := func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, _ := hijacker.Hijack()
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: 500\r\nX-Echo: %s\r\n\r\npartial", r.Header.Get("Authorization"))
		_ = conn.Close()
	}
	kinds := map[string]http.HandlerFunc{
		"key refused":   echoed(401),
		"forbidden":     echoed(403),
		"unknown model": echoed(404),
		"throttled":     echoed(429),
		"server fault":  echoed(500),
		"bad gateway":   echoed(502),
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://admin:"+testAddrToken+"@10.9.8.7/"+testKey, http.StatusFound)
		},
		"answer not JSON":  garbage,
		"answer cut short": cut,
		"slow server":      hang,
	}
	for kind, answer := range kinds {
		t.Run(kind, func(t *testing.T) {
			s := newStandIn(t)
			for _, route := range []string{"POST /embeddings", "POST /chat/completions", "POST /rerank", "GET /version", "GET /models"} {
				s.on(route, answer)
			}
			checkSettings(t, s, map[string]string{"EMBED_TIMEOUT": "1s", "SYNTHESIS_TIMEOUT": "1s", "RERANK_TIMEOUT": "1s"})
			deps := testDeps(healthyDatabase())
			deps.limits.recognition = time.Second
			status, lines := report(t, deps)
			require.Equal(t, 1, status, strings.Join(lines, "\n"))
			for _, line := range lines {
				for _, secret := range secrets {
					require.NotContains(t, line, secret)
				}
				require.NotRegexp(t, `://`, line, "no address")
			}
		})
	}

	t.Run("an address with a password", func(t *testing.T) {
		for _, setting := range []string{"OPENAI_BASE_URL", "OPENAI_EMBEDDING_BASE_URL", "RERANK_BASE_URL", "OCR_BASE_URL"} {
			s := newStandIn(t)
			checkSettings(t, s, map[string]string{setting: "http://admin:" + testAddrToken + "@" + strings.TrimPrefix(s.URL, "http://")})
			status, lines := report(t, testDeps(healthyDatabase()))
			require.Equal(t, 1, status, setting)
			require.Len(t, lines, 1)
			require.Contains(t, lines[0], "FAILED   settings")
			require.Contains(t, lines[0], setting)
			require.NotContains(t, lines[0], testAddrToken)
			require.NotContains(t, lines[0], "admin")
		}
	})

	// The client of the database is the one of the server, on its own network
	// failures and on a server that repeats the password in its message.
	for _, how := range []string{"error", "garbage", "silent", "closed", "refused"} {
		t.Run("database "+how, func(t *testing.T) {
			s := newStandIn(t)
			address := "127.0.0.1:1"
			if how != "refused" {
				address = startFakePostgres(t, how).address
			}
			checkSettings(t, s, map[string]string{"DATABASE_URL": "postgres://rag:" + testDBSecret + "@" + address + "/rag?sslmode=disable&connect_timeout=1"})
			deps := defaultCheckDeps()
			deps.limits.database = 1500 * time.Millisecond
			status, lines := report(t, deps)
			require.Equal(t, 1, status, strings.Join(lines, "\n"))
			line := find(t, lines, "database")
			require.True(t, strings.HasPrefix(line, "FAILED   database"), line)
			switch how {
			case "error":
				require.Equal(t, "FAILED   database   the database refused the user or the password; check DATABASE_URL", line)
			case "refused":
				require.Equal(t, "FAILED   database   the database cannot be used (connection refused); is it running, and is DATABASE_URL right?", line)
			}
			for _, line := range lines {
				for _, secret := range secrets {
					require.NotContains(t, line, secret)
				}
				require.NotContains(t, line, "@")
				require.NotContains(t, line, address)
			}
		})
	}
}

// A hand-made failure of the database client with a secret in every field that a
// driver error has still prints none.
func TestCheckPrintsNoSecretOfADatabaseError(t *testing.T) {
	for name, err := range map[string]error{
		"text":    fmt.Errorf("postgres: connect: failed to connect to host=db.internal user=rag password=%s: %w", testDBSecret, context.Canceled),
		"address": fmt.Errorf("parse postgres://rag:%s@db.internal/rag: invalid port", testDBSecret),
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			checkSettings(t, s, nil)
			deps := defaultCheckDeps()
			deps.openDatabase = func(context.Context, *config.Config) (setupDatabase, error) { return nil, err }
			_, lines := report(t, deps)
			for _, line := range lines {
				require.NotContains(t, line, testDBSecret)
				require.NotContains(t, line, "db.internal")
			}
		})
	}
}
