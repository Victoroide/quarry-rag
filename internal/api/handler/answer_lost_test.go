package handler

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/api/middleware"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// endingScopedList is a store that reads a page while the request ends.
type endingScopedList struct {
	*scopedMockStore
	end func()
	err error
}

func (s endingScopedList) ListScopedDocumentsPage(context.Context, domain.Principal, string, int, string, bool) (domain.ScopedDocumentPage, error) {
	s.end()
	return domain.ScopedDocumentPage{}, s.err
}

func TestAScopedListingThatEndsWhileAPageIsRead(t *testing.T) {
	owner := domain.Principal{ID: uuid.NewString(), TenantID: uuid.NewString()}
	for _, tc := range []struct {
		name  string
		cause error
		err   error
		level string
	}{
		{"the caller left", nil, context.Canceled, "INFO"},
		{"the service stopped", errServiceStopping, context.Canceled, "ERROR"},
		{"the store failed as the caller left", nil, errors.New("database unavailable"), "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLeveledLogs(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			store := endingScopedList{newScopedMockStore(owner), func() { cancel(tc.cause) }, tc.err}
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/documents", http.NoBody)
			req = req.WithContext(middleware.ContextWithSubject(ctx, middleware.VerifiedSubject{Principal: owner, ExpiresAt: time.Now().Add(time.Minute)}))
			ListDocumentsHandler(store, WithScopedListing())(httptest.NewRecorder(), req)
			require.Equal(t, []string{tc.level}, logLevels(t, logs), logs.String())
		})
	}
}

// TestAStreamThatCannotBeWritten uses real connections: a write that fails
// ends the request context in net/http, whatever the reason of the failure.
func TestAStreamThatCannotBeWritten(t *testing.T) {
	for _, tc := range []struct {
		name         string
		writeTimeout time.Duration
		leave        bool
		level        string
	}{
		{"the caller left", 0, true, `"level":"INFO","msg":"query canceled by the caller"`},
		{"the write time limit passed", 200 * time.Millisecond, false, `"level":"ERROR","msg":"query processing failed"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 10 {
				logs := &lockedBuffer{}
				testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(logs, nil)))
				part := strings.Repeat("a", 20_000)
				converse := &queryStreamConverser{call: func(_ context.Context, publish func(string) error) (*bedrockruntime.ConverseOutput, error) {
					for {
						if err := publish(part); err != nil {
							return nil, err
						}
					}
				}}
				ended := make(chan struct{})
				h := streamQueryHandler(streamQueryConfig(), true, converse)
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(ended)
					h(w, r)
				}))
				srv.Config.WriteTimeout = tc.writeTimeout
				srv.Start()
				conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
				require.NoError(t, err)
				body := `{"query":"archive","mode":"global"}`
				_, err = fmt.Fprintf(conn, "POST /query HTTP/1.1\r\nHost: service\r\nAccept: text/event-stream\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
				require.NoError(t, err)
				if tc.leave {
					_, err = bufio.NewReader(conn).ReadString('\n')
					require.NoError(t, err)
					require.NoError(t, conn.Close())
				}
				<-ended
				_ = conn.Close()
				srv.Close()
				require.Contains(t, logs.String(), tc.level)
				require.Equal(t, 1, strings.Count(logs.String(), "\n"), logs.String())
			}
		})
	}
}

// TestAStreamAsksTheRequestWhetherTheCallerLeft holds the moment in which the request
// has ended and the context of the query, which comes from it, has not yet.
func TestAStreamAsksTheRequestWhetherTheCallerLeft(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		line  string
	}{
		{"the caller left", nil, `"level":"INFO","msg":"query canceled by the caller"`},
		{"the service stopped", errServiceStopping, `"level":"ERROR","msg":"query processing failed"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLeveledLogs(t)
			ended, end := context.WithCancelCause(t.Context())
			end(tc.cause)
			req := httptest.NewRequestWithContext(ended, http.MethodPost, "/query", http.NoBody)
			stream := newQueryStream(t.Context(), httptest.NewRecorder(), req, &pipeline.QueryContext{})
			stream.started = true
			err := stream.event(t.Context(), "delta", QueryStreamDelta{Text: "a"})
			require.ErrorIs(t, err, context.Canceled)
			stream.finish(t.Context(), fmt.Errorf("synthesis_stage: %w", err))
			require.Contains(t, logs.String(), tc.line)
			require.Equal(t, 1, strings.Count(logs.String(), "\n"), logs.String())
		})
	}
}
