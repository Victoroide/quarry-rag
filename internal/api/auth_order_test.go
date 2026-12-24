package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

// TestDataRoutesAuthenticateBeforeAnyDatabaseAccess proves that a request
// without a valid service token is refused before the corpus mode is read and
// before any audit row is written, in both authorization modes.
func TestDataRoutesAuthenticateBeforeAnyDatabaseAccess(t *testing.T) {
	const serviceToken = "order-service-token"
	routes := []struct{ method, path string }{
		{http.MethodPost, "/ingest"},
		{http.MethodPost, "/query"},
		{http.MethodGet, "/documents"},
		{http.MethodPost, "/documents/search"},
		{http.MethodGet, "/documents/" + grantsQuarantineID},
		{http.MethodGet, "/documents/" + grantsQuarantineID + "/file"},
		{http.MethodGet, "/documents/" + grantsQuarantineID + "/text"},
		{http.MethodPatch, "/documents/" + grantsQuarantineID},
		{http.MethodDelete, "/documents/" + grantsQuarantineID},
	}
	credentials := []struct {
		name       string
		tokens     []string
		grantsOnly bool
	}{
		{name: "missing"},
		{name: "wrong", tokens: []string{"another-token"}},
		{name: "empty", tokens: []string{""}},
		{name: "duplicated", tokens: []string{serviceToken, serviceToken}, grantsOnly: true},
		{name: "comma joined", tokens: []string{serviceToken + "," + serviceToken}},
	}
	for _, mode := range []string{config.AuthzModeService, config.AuthzModeGrants} {
		t.Run(mode, func(t *testing.T) {
			store := newGrantsMemoryStore()
			if mode == config.AuthzModeService {
				store.corpusMode = config.AuthzModeService
			}
			router := NewRouter(&RouterDeps{
				Config:          &config.Config{AuthzMode: mode, ServiceTokens: []string{serviceToken}, HealthCacheTTL: 1},
				ChunkStore:      store,
				VectorStore:     newGrantsVectorStore(store),
				SubjectResolver: store,
				AuditRecorder:   store,
			})
			for _, route := range routes {
				for _, credential := range credentials {
					if credential.grantsOnly && mode != config.AuthzModeGrants {
						continue
					}
					req := httptest.NewRequestWithContext(t.Context(), route.method, route.path, strings.NewReader("{}"))
					for _, token := range credential.tokens {
						req.Header.Add("X-Service-Token", token)
					}
					req.Header.Set("Authorization", "Bearer not-a-real-credential")
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s %s", route.method, route.path, credential.name)
				}
			}
			require.Zero(t, store.modeReads.Load(), "corpus mode read before authentication")
			require.Empty(t, store.auditEvents, "audit written before authentication")
		})
	}
}

// Every request is logged, also one without a credential.
func TestAccessLogLineLimit(t *testing.T) {
	path := func(unit string, size int) string { return "/" + strings.Repeat(unit, size/len(unit)) }
	routes := []struct{ name, method, path, loggedMethod, loggedPath string }{
		{name: "normal", method: "GET", path: "/documents/" + grantsQuarantineID + "/file"},
		{name: "extension method", method: "VERSION-CONTROL", path: "/documents"},
		{name: "at the limits", method: strings.Repeat("M", 32), path: path("a", 511)},
		{name: "over the limits", method: strings.Repeat("M", 33), path: path("a", 512), loggedMethod: strings.Repeat("M", 32) + "...[33 bytes]", loggedPath: path("a", 511) + "...[513 bytes]"},
		{name: "cut between characters", method: "GET", path: path("語", 900), loggedPath: path("語", 510) + "...[901 bytes]"},
		{name: "control characters", method: "GET", path: path("\x01", 300_000), loggedPath: path("\x01", 511) + "...[300001 bytes]"},
		{name: "invalid UTF-8", method: "GET", path: path("\xff", 300_000), loggedPath: path("\ufffd", 511*3) + "...[300001 bytes]"},
		{name: "continuation bytes", method: "GET", path: path("\x80", 300_000), loggedPath: path("\ufffd", 508*3) + "...[300001 bytes]"},
		{name: "long method", method: strings.Repeat("M", 900_000), path: "/ingest", loggedMethod: strings.Repeat("M", 32) + "...[900000 bytes]"},
	}
	for _, mode := range []string{config.AuthzModeService, config.AuthzModeGrants} {
		var output bytes.Buffer
		testutil.SetDefaultLogger(t, slog.New(logctx.NewHandler(slog.NewJSONHandler(&output, nil))))
		store := newGrantsMemoryStore()
		store.corpusMode = mode
		router := NewRouter(&RouterDeps{
			Config:     &config.Config{AuthzMode: mode, ServiceTokens: []string{"service-token"}, HealthCacheTTL: 1},
			ChunkStore: store, VectorStore: newGrantsVectorStore(store), SubjectResolver: store, AuditRecorder: store,
		})
		for _, tc := range routes {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
				req.Method, req.URL.Path = tc.method, tc.path
				req.Header.Set("X-Request-ID", strings.Repeat("r", 128))
				output.Reset()
				router.ServeHTTP(httptest.NewRecorder(), req)
				require.Less(t, output.Len(), 4096)
				var line struct{ Msg, Method, Path string }
				require.NoError(t, json.Unmarshal(output.Bytes(), &line))
				require.Equal(t, "http request", line.Msg)
				if tc.loggedMethod == "" {
					tc.loggedMethod = tc.method
				}
				require.Equal(t, tc.loggedMethod, line.Method)
				switch {
				case mode == config.AuthzModeGrants:
					require.Contains(t, []string{"unmatched", "/documents/{doc_id}/file"}, line.Path)
				case tc.loggedPath != "":
					require.Equal(t, tc.loggedPath, line.Path)
				default:
					require.Equal(t, tc.path, line.Path)
				}
			})
		}
	}
}
