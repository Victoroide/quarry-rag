package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/mcphttp"
	"github.com/Victoroide/quarry-rag/internal/subjectauth"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/stretchr/testify/require"
)

const (
	discoverySubject = "discovery-subject"
	discoveryKeyID   = "discovery-key"
	discoveryClient  = "discovery-client"
)

func secureAddress(host, path string) string {
	return (&url.URL{Scheme: "https", Host: host, Path: path}).String()
}

// discoverySigner issues tokens that meet the rules for subject tokens.
type discoverySigner struct {
	key    *rsa.PrivateKey
	issuer string
}

func (s discoverySigner) sign(audience, subject string, lifetime time.Duration) (string, error) {
	now := time.Now()
	claims, err := json.Marshal(map[string]any{
		"iss": s.issuer, "aud": audience, "sub": subject, "client_id": discoveryClient, "jti": uuid.NewString(),
		"iat": now.Unix(), "exp": now.Add(lifetime).Unix(),
	})
	if err != nil {
		return "", err
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: s.key},
		(&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", discoveryKeyID))
	if err != nil {
		return "", err
	}
	signed, err := signer.Sign(claims)
	if err != nil {
		return "", err
	}
	return signed.CompactSerialize()
}

// newDiscoveryDeps returns a service in grants mode that trusts the returned
// signer and knows one subject.
func newDiscoveryDeps(t *testing.T, issuer, audience string) (*RouterDeps, *grantsMemoryStore, discoverySigner) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	trust, err := json.Marshal(map[string]any{"expires_at": time.Now().Add(time.Hour),
		"keys": []jose.JSONWebKey{{Key: key.Public(), KeyID: discoveryKeyID}}})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "jwks.json")
	require.NoError(t, os.WriteFile(path, trust, 0o600))
	verifier, err := subjectauth.NewVerifier(issuer, audience, path)
	require.NoError(t, err)
	store := newGrantsMemoryStore()
	store.principals[issuer+"\x00"+discoverySubject] = domain.Principal{ID: grantsOwnerA, TenantID: grantsTenantA}
	return &RouterDeps{
		Config: &config.Config{AuthzMode: config.AuthzModeGrants, ServiceTokens: []string{mcpToken},
			SubjectAuthority: config.SubjectAuthorityConfig{Issuer: issuer, Audience: audience, JWKSFile: path}},
		ChunkStore: store, SubjectVerifier: verifier, SubjectResolver: store, ReadAuthority: store, AuditRecorder: store,
	}, store, discoverySigner{key, issuer}
}

type discoveryRequest struct {
	name, method, path, service, authorization, body string
	host                                             string
	header                                           http.Header
}

func discoveryRequests(t *testing.T, signer discoverySigner, audience string) []discoveryRequest {
	t.Helper()
	bearer := func(audience, subject string, lifetime time.Duration) string {
		token, err := signer.sign(audience, subject, lifetime)
		require.NoError(t, err)
		return "Bearer " + token
	}
	valid := bearer(audience, discoverySubject, time.Minute)
	const list = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	return []discoveryRequest{
		{name: "no credential", method: http.MethodPost, path: "/mcp", body: list},
		{name: "no service token", method: http.MethodPost, path: "/mcp", authorization: valid, body: list},
		{name: "wrong service token", method: http.MethodPost, path: "/mcp", service: "wrong", authorization: valid, body: list},
		{name: "no subject token", method: http.MethodPost, path: "/mcp", service: mcpToken, body: list},
		{name: "malformed subject token", method: http.MethodPost, path: "/mcp", service: mcpToken, authorization: "Bearer a.b.c", body: list},
		{name: "expired subject token", method: http.MethodPost, path: "/mcp", service: mcpToken, authorization: bearer(audience, discoverySubject, -time.Second), body: list},
		{name: "token for another audience", method: http.MethodPost, path: "/mcp", service: mcpToken, authorization: bearer("other", discoverySubject, time.Minute), body: list},
		{name: "unknown subject", method: http.MethodPost, path: "/mcp", service: mcpToken, authorization: bearer(audience, "unknown", time.Minute), body: list},
		{name: "origin not allowed", method: http.MethodPost, path: "/mcp", service: mcpToken, authorization: valid, body: list, header: http.Header{"Origin": {"null"}}},
		{name: "accepted", method: http.MethodPost, path: "/mcp", service: mcpToken, authorization: valid, body: list},
		{name: "tool call", method: http.MethodPost, path: "/mcp", service: mcpToken, authorization: valid, body: mcpList},
		{name: "malformed message", method: http.MethodPost, path: "/mcp", service: mcpToken, authorization: valid, body: `{`},
		{name: "batch", method: http.MethodPost, path: "/mcp", service: mcpToken, authorization: valid, body: `[]`},
		{name: "GET of the endpoint", method: http.MethodGet, path: "/mcp"},
		{name: "OPTIONS of the endpoint", method: http.MethodOptions, path: "/mcp"},
		{name: "metadata", method: http.MethodGet, path: "/.well-known/oauth-protected-resource"},
		{name: "metadata of the path", method: http.MethodGet, path: "/.well-known/oauth-protected-resource/mcp"},
		{name: "HEAD of the metadata", method: http.MethodHead, path: "/.well-known/oauth-protected-resource"},
		{name: "POST to the metadata", method: http.MethodPost, path: "/.well-known/oauth-protected-resource"},
		{name: "authorization server metadata", method: http.MethodGet, path: "/.well-known/oauth-authorization-server"},
		{name: "other path", method: http.MethodGet, path: "/documents"},
	}
}

func answerOf(t *testing.T, handler http.Handler, r discoveryRequest) *httptest.ResponseRecorder {
	t.Helper()
	request := mcpRequest(t.Context(), r.method, r.path, r.body)
	request.Header.Del("X-Service-Token")
	request.Header.Set("X-Request-ID", "discovery-request")
	for name, value := range map[string]string{"X-Service-Token": r.service, "Authorization": r.authorization} {
		if value != "" {
			request.Header.Set(name, value)
		}
	}
	for name, values := range r.header {
		request.Header[name] = values
	}
	if r.host != "" {
		request.Host = r.host
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request)
	return w
}

// send returns the whole answer as text.
func (r discoveryRequest) send(t *testing.T, handler http.Handler) string {
	t.Helper()
	w := answerOf(t, handler, r)
	var answer strings.Builder
	fmt.Fprintf(&answer, "%d\n", w.Code)
	require.NoError(t, w.Header().Write(&answer))
	return strings.ReplaceAll(answer.String()+"\n"+w.Body.String(), "\r\n", "\n")
}

func newDiscoveryHandler(t *testing.T, deps *RouterDeps, discovery bool) http.Handler {
	t.Helper()
	deps.Config.MCPHTTP.OAuthDiscovery = discovery
	handler, err := NewMCPHandler(deps, NewRouter(deps), mcphttp.Options{Concurrency: 1, CallTimeout: 5 * time.Second})
	require.NoError(t, err)
	return handler
}

// The file holds the answers from before the endpoint could publish anything.
func TestMCPAnswersWithoutDiscoveryAreUnchanged(t *testing.T) {
	audience := secureAddress("mcp.example.com", "/mcp")
	deps, _, signer := newDiscoveryDeps(t, secureAddress("login.example.com", "/tenant"), audience)
	handler := newDiscoveryHandler(t, deps, false)
	var answers strings.Builder
	for _, request := range discoveryRequests(t, signer, audience) {
		fmt.Fprintf(&answers, "== %s\n%s\n", request.name, request.send(t, handler))
	}
	want, err := os.ReadFile(filepath.Join("testdata", "mcp_answers_without_discovery.txt"))
	require.NoError(t, err)
	require.Equal(t, strings.ReplaceAll(string(want), "\r\n", "\n"), answers.String())
}

func TestMCPDiscoveryChangesOnlyTheMetadataAndThe401(t *testing.T) {
	issuer, audience := secureAddress("login.example.com", "/tenant"), secureAddress("mcp.example.com", "/mcp")
	deps, _, signer := newDiscoveryDeps(t, issuer, audience)
	off, on := newDiscoveryHandler(t, deps, false), newDiscoveryHandler(t, deps, true)
	document := `{"resource":"` + audience + `","authorization_servers":["` + issuer + `"],"bearer_methods_supported":["header"]}`
	headers := fmt.Sprintf("200\nCache-Control: public, max-age=300\nContent-Length: %d\nContent-Type: application/json\nX-Request-Id: discovery-request\n\n", len(document))
	challenge := `Www-Authenticate: Bearer resource_metadata="` + secureAddress("mcp.example.com", "/.well-known/oauth-protected-resource/mcp") + "\"\n"
	refused := 0
	for _, request := range discoveryRequests(t, signer, audience) {
		t.Run(request.name, func(t *testing.T) {
			want := request.send(t, off)
			switch {
			case strings.HasPrefix(want, "401"):
				refused++
				want = strings.Replace(want, "X-Request-Id", challenge+"X-Request-Id", 1)
			case request.name == "metadata" || request.name == "metadata of the path":
				want = headers + document
			case request.name == "HEAD of the metadata":
				want = headers
			case request.name == "POST to the metadata":
				want = strings.Replace(strings.Replace(want, "404", "405", 1), "404 page not found", "Method Not Allowed", 1)
				want = strings.Replace(want, "\n", "\nAllow: GET, HEAD\n", 1)
			}
			require.Equal(t, want, request.send(t, on))
		})
	}
	require.Equal(t, 7, refused)

	api := NewRouter(deps)
	for _, path := range []string{resourceMetadataPath, resourceMetadataPath + "/mcp"} {
		require.True(t, strings.HasPrefix(discoveryRequest{method: http.MethodGet, path: path}.send(t, api), "404"), "the API publishes nothing")
	}
	require.NotContains(t, discoveryRequest{method: http.MethodGet, path: "/documents"}.send(t, api), "Www-Authenticate")
}

// The address in the 401 answer has the document, and the document names the
// configured address, whatever its path is.
func TestMCPDiscoveryAddressFollowsTheAudience(t *testing.T) {
	const host = "mcp.example.com:8443"
	for _, tc := range []struct{ path, metadata string }{
		{"", resourceMetadataPath},
		{"/", resourceMetadataPath},
		{"/mcp", resourceMetadataPath + "/mcp"},
		{"/mcp/", resourceMetadataPath + "/mcp/"},
		{"/tenants/a/mcp", resourceMetadataPath + "/tenants/a/mcp"},
		{"/a%2Fb/%7Bc%7D", resourceMetadataPath + "/a%2Fb/%7Bc%7D"},
		{"/a'(b),c", resourceMetadataPath + "/a'(b),c"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			audience := secureAddress(host, "") + tc.path
			deps, _, _ := newDiscoveryDeps(t, secureAddress("login.example.com", ""), audience)
			handler := newDiscoveryHandler(t, deps, true)
			challenges, err := oauthex.ParseWWWAuthenticate([]string{answerOf(t, handler, discoveryRequest{method: http.MethodPost, path: "/mcp"}).Header().Get("WWW-Authenticate")})
			require.NoError(t, err)
			require.Equal(t, []oauthex.Challenge{{Scheme: "bearer", Params: map[string]string{"resource_metadata": secureAddress(host, "") + tc.metadata}}}, challenges)
			for _, path := range []string{resourceMetadataPath, tc.metadata} {
				w := answerOf(t, handler, discoveryRequest{method: http.MethodGet, path: path})
				require.Equal(t, http.StatusOK, w.Code, path)
				var document map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &document))
				require.Equal(t, map[string]any{"resource": audience, "authorization_servers": []any{secureAddress("login.example.com", "")},
					"bearer_methods_supported": []any{"header"}}, document)
			}
			for _, path := range []string{resourceMetadataPath + "/other", resourceMetadataPath + "/mcp/more", resourceMetadataPath + "s"} {
				require.Equal(t, http.StatusNotFound, answerOf(t, handler, discoveryRequest{method: http.MethodGet, path: path}).Code, path)
			}
		})
	}
}

func TestMCPDiscoveryIgnoresWhatTheRequestSays(t *testing.T) {
	audience := secureAddress("mcp.example.com", "/mcp")
	deps, store, _ := newDiscoveryDeps(t, secureAddress("login.example.com", ""), audience)
	handler := newDiscoveryHandler(t, deps, true)
	const other = "other.example.net"
	for _, request := range []discoveryRequest{
		{method: http.MethodGet, path: resourceMetadataPath},
		{method: http.MethodGet, path: resourceMetadataPath + "/mcp"},
		{method: http.MethodPost, path: "/mcp"},
	} {
		want := request.send(t, handler)
		require.NotContains(t, want, other)
		request.header = http.Header{"Forwarded": {"host=" + other + ";proto=http"}}
		for _, name := range []string{"X-Forwarded-Host", "X-Forwarded-Server", "X-Original-Host", "X-Forwarded-Prefix", "X-Original-Url", "X-Rewrite-Url", "Referer"} {
			request.header[name] = []string{other}
		}
		request.header["X-Forwarded-Proto"], request.header["X-Forwarded-Port"] = []string{"http"}, []string{"81"}
		request.host = other
		require.Equal(t, want, request.send(t, handler))
		request.path += "?resource=" + other
		require.Equal(t, want, request.send(t, handler))
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.auditEvents, "a caller without a service token leaves no record")
	require.Zero(t, store.modeReads.Load())
}

func TestMCPDiscoveryLeavesTheConnectionReachable(t *testing.T) {
	recorder := httptest.NewRecorder()
	require.NoError(t, http.NewResponseController(challengeWriter{recorder, ""}).Flush())
	require.True(t, recorder.Flushed)
}

// waitingStore keeps a tool call running until release is closed.
type waitingStore struct {
	*grantsMemoryStore
	entered, release chan struct{}
}

func (s waitingStore) CorpusAuthzMode(ctx context.Context) (string, error) {
	// The endpoint reads the mode first, then the API for the tool call.
	if s.modeReads.Load() == 1 {
		close(s.entered)
		<-s.release
	}
	return s.grantsMemoryStore.CorpusAuthzMode(ctx)
}

func TestMCPDiscoveryNeedsNoSlot(t *testing.T) {
	audience := secureAddress("mcp.example.com", "/mcp")
	deps, store, signer := newDiscoveryDeps(t, secureAddress("login.example.com", ""), audience)
	waiting := waitingStore{store, make(chan struct{}), make(chan struct{})}
	deps.ChunkStore = waiting
	handler := newDiscoveryHandler(t, deps, true)
	token, err := signer.sign(audience, discoverySubject, time.Minute)
	require.NoError(t, err)
	call := discoveryRequest{method: http.MethodPost, path: "/mcp", service: mcpToken, authorization: "Bearer " + token, body: mcpList}
	answered := make(chan string, 1)
	go func() { answered <- call.send(t, handler) }()
	<-waiting.entered
	require.Equal(t, http.StatusOK, answerOf(t, handler, discoveryRequest{method: http.MethodGet, path: resourceMetadataPath}).Code)
	require.Equal(t, http.StatusUnauthorized, answerOf(t, handler, discoveryRequest{method: http.MethodPost, path: "/mcp"}).Code)
	close(waiting.release)
	require.True(t, strings.HasPrefix(<-answered, "200"))
}

func TestMCPDiscoveryNeedsGrantsModeAndAnAddress(t *testing.T) {
	audience := secureAddress("mcp.example.com", "/mcp")
	for _, cfg := range []*config.Config{
		{ServiceToken: mcpToken, SubjectAuthority: config.SubjectAuthorityConfig{Audience: audience}},
		{ServiceToken: mcpToken, AuthzMode: config.AuthzModeGrants, SubjectAuthority: config.SubjectAuthorityConfig{Audience: "quarry"}},
		{ServiceToken: mcpToken, AuthzMode: config.AuthzModeGrants},
	} {
		cfg.MCPHTTP.OAuthDiscovery = true
		deps := &RouterDeps{Config: cfg}
		handler, err := NewMCPHandler(deps, NewRouter(deps), mcphttp.Options{Concurrency: 1, CallTimeout: time.Second})
		require.ErrorContains(t, err, "authorization discovery")
		require.Nil(t, handler)
	}
}
