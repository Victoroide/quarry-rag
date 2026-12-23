package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	discoverySecret   = "discovery-client-secret"
	discoveryRedirect = "http://127.0.0.1/callback"
)

// authorizationServer is a small OAuth 2.1 server: the authorization code flow
// with PKCE and a resource indicator, and optional refresh tokens. The lifetime
// of its first token is chosen by the test, which waits for the next one.
type authorizationServer struct {
	*httptest.Server
	signer        discoverySigner
	refresh       bool
	firstLifetime time.Duration

	mu         sync.Mutex
	challenges map[string]url.Values // By authorization code.
	refreshing map[string]string     // Resource by refresh token.
	grants     []string
	resources  []string
	discovered int
}

func newAuthorizationServer(t *testing.T, refresh bool, firstLifetime time.Duration) *authorizationServer {
	t.Helper()
	s := &authorizationServer{refresh: refresh, firstLifetime: firstLifetime,
		challenges: map[string]url.Values{}, refreshing: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server/tenant", s.metadata)
	mux.HandleFunc("GET /tenant/authorize", s.authorize)
	mux.HandleFunc("POST /tenant/token", s.token)
	s.Server = httptest.NewTLSServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *authorizationServer) issuer() string { return s.URL + "/tenant" }

func (s *authorizationServer) metadata(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	s.discovered++
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer": s.issuer(), "authorization_endpoint": s.issuer() + "/authorize", "token_endpoint": s.issuer() + "/token",
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"client_secret_post"},
		"authorization_response_iss_parameter_supported": true,
	})
}

// authorize stands for a user who is signed in and agrees.
func (s *authorizationServer) authorize(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Get("response_type") != "code" || query.Get("client_id") != discoveryClient || query.Get("redirect_uri") != discoveryRedirect ||
		query.Get("code_challenge_method") != "S256" || query.Get("code_challenge") == "" || query.Get("resource") == "" {
		http.Error(w, "invalid_request", http.StatusBadRequest)
		return
	}
	code := uuid.NewString()
	s.mu.Lock()
	s.challenges[code] = query
	s.mu.Unlock()
	w.Header().Set("Location", discoveryRedirect+"?"+url.Values{"code": {code}, "state": {query.Get("state")}, "iss": {s.issuer()}}.Encode())
	w.WriteHeader(http.StatusFound)
}

func (s *authorizationServer) token(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.PostFormValue("client_id") != discoveryClient || r.PostFormValue("client_secret") != discoverySecret {
		http.Error(w, "invalid_client", http.StatusUnauthorized)
		return
	}
	var resource string
	grant := r.PostFormValue("grant_type")
	switch grant {
	case "authorization_code":
		asked, known := s.challenges[r.PostFormValue("code")]
		delete(s.challenges, r.PostFormValue("code"))
		verifier := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if known && asked.Get("code_challenge") == base64.RawURLEncoding.EncodeToString(verifier[:]) && asked.Get("resource") == r.PostFormValue("resource") {
			resource = asked.Get("resource")
		}
	case "refresh_token":
		resource = s.refreshing[r.PostFormValue("refresh_token")]
		delete(s.refreshing, r.PostFormValue("refresh_token"))
	}
	if resource == "" {
		http.Error(w, "invalid_grant", http.StatusBadRequest)
		return
	}
	lifetime := time.Minute
	if len(s.grants) == 0 {
		lifetime = s.firstLifetime
	}
	access, err := s.signer.sign(resource, discoverySubject, lifetime)
	if err != nil {
		http.Error(w, "server_error", http.StatusInternalServerError)
		return
	}
	answer := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": int(lifetime.Seconds())}
	if s.refresh {
		next := uuid.NewString()
		s.refreshing[next] = resource
		answer["refresh_token"] = next
	}
	s.grants = append(s.grants, grant)
	s.resources = append(s.resources, resource)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(answer)
}

// observedEndpoint records the status and the credential of every MCP request.
type observedEndpoint struct {
	http.Handler
	mu       sync.Mutex
	statuses []int
	accepted []string
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (o *observedEndpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	o.Handler.ServeHTTP(recorder, r)
	if r.URL.Path != "/mcp" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.statuses = append(o.statuses, recorder.status)
	if recorder.status < http.StatusBadRequest {
		o.accepted = append(o.accepted, r.Header.Get("Authorization"))
	}
}

func (o *observedEndpoint) refusals() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	refused := 0
	for _, status := range o.statuses {
		if status == http.StatusUnauthorized {
			refused++
		}
	}
	return refused
}

// serviceTokenTransport adds the service token, as the settings of a client or a
// proxy do. The authorization server never gets it.
type serviceTokenTransport struct{ next http.RoundTripper }

func (t serviceTokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Service-Token", mcpToken)
	return t.next.RoundTrip(r)
}

func TestMCPClientFindsTheAuthorizationServerAndRenewsItsToken(t *testing.T) {
	for _, tc := range []struct {
		name     string
		refresh  bool
		lifetime time.Duration
		grants   []string
		refusals int
	}{
		// The client refreshes a token in its last ten seconds, so it is not refused again.
		{"before the end with a refresh token", true, 12 * time.Second, []string{"authorization_code", "refresh_token"}, 1},
		{"after the end with a new authorization", false, 3 * time.Second, []string{"authorization_code", "authorization_code"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			login := newAuthorizationServer(t, tc.refresh, tc.lifetime)
			observed := &observedEndpoint{}
			server := httptest.NewUnstartedServer(observed)
			address := secureAddress(server.Listener.Addr().String(), "/mcp")
			deps, _, signer := newDiscoveryDeps(t, login.issuer(), address)
			login.signer = signer
			observed.Handler = newDiscoveryHandler(t, deps, true)
			server.StartTLS()
			t.Cleanup(server.Close)

			browser := &http.Client{Transport: server.Client().Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			handler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
				PreregisteredClient: &oauthex.ClientCredentials{ClientID: discoveryClient, ClientSecretAuth: &oauthex.ClientSecretAuth{ClientSecret: discoverySecret}},
				RedirectURL:         discoveryRedirect, Client: server.Client(),
				AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
					request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, args.URL, http.NoBody)
					if requestErr != nil {
						return nil, requestErr
					}
					response, requestErr := browser.Do(request)
					if requestErr != nil {
						return nil, requestErr
					}
					defer func() { _ = response.Body.Close() }()
					location, requestErr := response.Location()
					if requestErr != nil {
						return nil, requestErr
					}
					query := location.Query()
					return &auth.AuthorizationResult{Code: query.Get("code"), State: query.Get("state"), Iss: query.Get("iss")}, nil
				},
			})
			require.NoError(t, err)
			session, err := mcp.NewClient(&mcp.Implementation{Name: "discovery-test"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{
				Endpoint: address, HTTPClient: &http.Client{Transport: serviceTokenTransport{server.Client().Transport}}, OAuthHandler: handler, DisableStandaloneSSE: true,
			}, nil)
			require.NoError(t, err)
			defer func() { assert.NoError(t, session.Close()) }()
			list := func() {
				t.Helper()
				result, callErr := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_list_documents", Arguments: map[string]any{}})
				require.NoError(t, callErr)
				require.False(t, result.IsError, "%v", result.Content)
			}
			list()
			time.Sleep(3 * time.Second)
			list()

			login.mu.Lock()
			defer login.mu.Unlock()
			require.Equal(t, tc.grants, login.grants)
			require.Equal(t, []string{address, address}, login.resources, "each token is for this endpoint")
			require.Equal(t, tc.refusals, observed.refusals())
			observed.mu.Lock()
			defer observed.mu.Unlock()
			require.NotEqual(t, observed.accepted[0], observed.accepted[len(observed.accepted)-1])
			require.Positive(t, login.discovered)
		})
	}
}
