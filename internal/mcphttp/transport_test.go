package mcphttp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testTransport(api http.HandlerFunc) *transport {
	caller := (&http.Request{RemoteAddr: "192.0.2.7:4711"}).WithContext(logctx.WithRequestID(context.Background(), "outer-request"))
	return newTransport(api, caller)
}

func toolRequest(ctx context.Context, t *testing.T, method, path, body string) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(ctx, method, apiURL+path, strings.NewReader(body))
	require.NoError(t, err)
	return r
}

type valueKey struct{}

func TestTransportHandsOverOnlyWhatTheClientSet(t *testing.T) {
	var seen *http.Request
	var body string
	api := func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		seen, body = r, string(data)
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusAccepted)
		w.Header().Set("Too-Late", "1")
		_, _ = io.WriteString(w, "stored")
	}
	req := toolRequest(context.WithValue(t.Context(), valueKey{}, "trace"), t, http.MethodPost, "/documents/a%2Fb?limit=2", "content")
	req.Header.Set("X-Service-Token", "callers-own")
	req.Header.Set("X-Request-ID", "chosen-by-a-tool")
	resp, err := testTransport(api).RoundTrip(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	answer, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	assert.Equal(t, "stored", string(answer))
	assert.Equal(t, "7", resp.Header.Get("Retry-After"))
	assert.Empty(t, resp.Header.Get("Too-Late"), "a header set after the status is not sent")
	assert.Equal(t, "content", body)
	assert.Equal(t, http.Header{"X-Service-Token": {"callers-own"}, "X-Request-Id": {"outer-request"}}, seen.Header)
	assert.Equal(t, "/documents/a%2Fb?limit=2", seen.RequestURI)
	assert.Equal(t, "/documents/a/b", seen.URL.Path)
	assert.Equal(t, "/documents/a%2Fb", seen.URL.RawPath)
	assert.Equal(t, "192.0.2.7:4711", seen.RemoteAddr)
	assert.Equal(t, int64(len("content")), seen.ContentLength)
	assert.Equal(t, "trace", seen.Context().Value(valueKey{}))
}

func TestTransportReturnsAFixedErrorForAPanic(t *testing.T) {
	var logs strings.Builder
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))
	for name, reason := range map[string]any{
		"abort":         http.ErrAbortHandler,
		"error":         errors.New("password=private at 10.0.0.1"),
		"text":          "password=private at 10.0.0.1",
		"after a write": 1,
	} {
		t.Run(name, func(t *testing.T) {
			api := func(w http.ResponseWriter, _ *http.Request) {
				if reason == 1 {
					_, _ = io.WriteString(w, "half an answer")
				}
				panic(reason)
			}
			resp, err := testTransport(api).RoundTrip(toolRequest(t.Context(), t, http.MethodGet, "/", ""))
			if resp != nil {
				require.NoError(t, resp.Body.Close())
			}
			require.Nil(t, resp)
			require.Equal(t, errNoAnswer, err)
		})
	}
	assert.Equal(t, 3, strings.Count(logs.String(), "panicked"), "an aborted request is not a fault")
	assert.NotContains(t, logs.String(), "private")
}

func TestTransportDoesNotStartARequestThatHasEnded(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	api := func(http.ResponseWriter, *http.Request) { t.Error("the API was called") }
	resp, err := testTransport(api).RoundTrip(toolRequest(ended, t, http.MethodPost, "/ingest", ""))
	if resp != nil {
		require.NoError(t, resp.Body.Close())
	}
	require.ErrorIs(t, err, context.Canceled)
	var refused *net.OpError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, "dial", refused.Op, "nothing was accepted")
}

// A client that stops waiting, for whatever reason, has left for the API.
func TestTransportEndsTheRequestWithItsTool(t *testing.T) {
	for name, tc := range map[string]struct {
		limit time.Duration
		want  error
	}{"left": {time.Hour, context.Canceled}, "time limit": {20 * time.Millisecond, context.DeadlineExceeded}} {
		t.Run(name, func(t *testing.T) {
			ctx, leave := context.WithTimeout(t.Context(), tc.limit)
			defer leave()
			var cause error
			api := func(_ http.ResponseWriter, r *http.Request) {
				if name == "left" {
					leave()
				}
				_, limited := r.Context().Deadline()
				assert.False(t, limited)
				<-r.Context().Done()
				cause = context.Cause(r.Context())
			}
			resp, err := testTransport(api).RoundTrip(toolRequest(ctx, t, http.MethodGet, "/", ""))
			if resp != nil {
				require.NoError(t, resp.Body.Close())
			}
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, context.Canceled, cause)
			var refused *net.OpError
			require.NotErrorAs(t, err, &refused, "the API may have accepted the request")
		})
	}
}

func TestResponseBufferCannotReachTheConnection(t *testing.T) {
	w := &responseBuffer{}
	controller := http.NewResponseController(w)
	require.ErrorIs(t, controller.SetWriteDeadline(time.Now()), http.ErrNotSupported)
	require.ErrorIs(t, controller.SetReadDeadline(time.Now()), http.ErrNotSupported)
	w.WriteHeader(http.StatusEarlyHints)
	require.Zero(t, w.status)
	w.WriteHeader(http.StatusTeapot)
	w.WriteHeader(http.StatusOK)
	require.Equal(t, http.StatusTeapot, w.status)
}

func TestTransportAnswersOKWhenTheAPIWritesNothing(t *testing.T) {
	api := func(http.ResponseWriter, *http.Request) {}
	resp, err := testTransport(api).RoundTrip(toolRequest(t.Context(), t, http.MethodGet, "/", ""))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
}
