package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

const (
	storeUnavailableBody = `{"error":"unavailable","message":"document store unavailable"}`
	authzUnavailableBody = `{"error":"unavailable","message":"authorization unavailable"}`
	modeMismatchBody     = `{"error":"unavailable","message":"authorization mode mismatch"}`
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(logctx.NewHandler(slog.NewJSONHandler(&buf, nil))))
	return &buf
}

func logEntries(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal(line, &entry))
		entries = append(entries, entry)
	}
	return entries
}

func TestRequireAuthzModeAnswersForTheConfiguredMode(t *testing.T) {
	const detail = "dial tcp 10.0.0.7:5432: connection refused"
	unreadable := errors.New(detail)
	for _, tc := range []struct {
		name, expected, actual string
		err                    error
		body, retryAfter       string
		logged                 any
	}{
		{"service, store down", "service", "", unreadable, storeUnavailableBody, "30", detail},
		{"service, error beside a matching mode", "service", "service", unreadable, storeUnavailableBody, "30", detail},
		{"service, error beside the other mode", "service", "grants", unreadable, storeUnavailableBody, "30", detail},
		{"service, mismatch", "service", "grants", nil, modeMismatchBody, "", nil},
		{"service, empty mode", "service", "", nil, modeMismatchBody, "", nil},
		{"grants, store down", "grants", "", unreadable, authzUnavailableBody, "", "operation failed"},
		{"grants, error beside a matching mode", "grants", "grants", unreadable, authzUnavailableBody, "", "operation failed"},
		{"grants, error beside the other mode", "grants", "service", unreadable, authzUnavailableBody, "", "operation failed"},
		{"grants, timeout", "grants", "", context.DeadlineExceeded, authzUnavailableBody, "", "operation timed out"},
		{"grants, mismatch", "grants", "service", nil, modeMismatchBody, "", nil},
		{"unknown configuration, store down", "", "service", unreadable, authzUnavailableBody, "", "operation failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			reader := corpusModeFunc(func(context.Context) (string, error) { return tc.actual, tc.err })
			gate := RequireAuthzMode(tc.expected, reader, func(http.ResponseWriter, *http.Request) {
				t.Error("a request passed the gate")
			})
			rec := httptest.NewRecorder()
			ctx := logctx.WithRequestID(t.Context(), "request-7")
			gate(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/documents", http.NoBody))

			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.JSONEq(t, tc.body, rec.Body.String())
			// The recorder's own map also shows headers set after the body.
			sent := rec.Result().Header
			require.Equal(t, tc.retryAfter, sent.Get("Retry-After"))
			require.Equal(t, "private, no-store", sent.Get("Cache-Control"))
			entries := logEntries(t, logs)
			if tc.logged == nil {
				require.Empty(t, entries)
				return
			}
			require.Len(t, entries, 1)
			require.Equal(t, "WARN", entries[0]["level"])
			require.Equal(t, "read corpus authorization mode", entries[0]["msg"])
			require.Equal(t, tc.logged, entries[0]["error"])
			require.Equal(t, "request-7", entries[0]["request_id"])
		})
	}
}

func TestRequireAuthzModeBoundsTheOutageLog(t *testing.T) {
	for _, mode := range []string{"service", "grants"} {
		t.Run(mode, func(t *testing.T) {
			logs := captureLog(t)
			synctest.Test(t, func(t *testing.T) {
				gate := RequireAuthzMode(mode, corpusModeFunc(func(context.Context) (string, error) {
					return "", errors.New("store down")
				}), func(http.ResponseWriter, *http.Request) { t.Error("a request passed the gate") })
				// Ten requests at once every second, for one minute.
				for range 60 {
					var wg sync.WaitGroup
					for range 10 {
						wg.Go(func() {
							rec := httptest.NewRecorder()
							gate(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/documents", http.NoBody))
							if rec.Code != http.StatusServiceUnavailable {
								t.Errorf("status %d", rec.Code)
							}
						})
					}
					wg.Wait()
					time.Sleep(time.Second)
				}
			})
			entries := logEntries(t, logs)
			require.Len(t, entries, 6)
			require.EqualValues(t, 0, entries[0]["suppressed"])
			for _, entry := range entries[1:] {
				require.EqualValues(t, 99, entry["suppressed"])
			}
		})
	}
}

func TestRequireAuthzModeRefusesDepartedCallers(t *testing.T) {
	for _, tc := range []struct {
		mode, body, canceled, down string
	}{
		{"service", storeUnavailableBody, "context canceled", "store down"},
		{"grants", authzUnavailableBody, "operation canceled", "operation failed"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			logs := captureLog(t)
			reader := corpusModeFunc(func(ctx context.Context) (string, error) {
				if ctx.Err() != nil {
					return tc.mode, ctx.Err()
				}
				return "", errors.New("store down")
			})
			gate := RequireAuthzMode(tc.mode, reader, func(http.ResponseWriter, *http.Request) {
				t.Error("a request passed the gate")
			})
			departed, cancel := context.WithCancel(t.Context())
			cancel()
			// The outage starts right after the departed caller and is still named.
			for _, ctx := range []context.Context{departed, t.Context(), departed, t.Context()} {
				rec := httptest.NewRecorder()
				gate(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/documents", http.NoBody))
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
				require.JSONEq(t, tc.body, rec.Body.String())
			}
			entries := logEntries(t, logs)
			require.Len(t, entries, 2)
			require.Equal(t, tc.canceled, entries[0]["error"])
			require.Equal(t, tc.down, entries[1]["error"])
		})
	}
}
