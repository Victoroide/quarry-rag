package handler

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// credentialEndpoint is a local AWS credential service configured in the
// process environment. An unreachable metadata case keeps its listener bound
// until closeAfter runs, so another server started in the same test cannot
// receive its port.
type credentialEndpoint struct {
	requests    *atomic.Int32
	server      *httptest.Server
	unreachable bool
}

// closeAfter closes an unreachable credential server only after peer is
// already listening, checking that the credential listener was still bound to
// a different address when peer started.
func (e *credentialEndpoint) closeAfter(t *testing.T, peer *httptest.Server) {
	t.Helper()
	if !e.unreachable {
		return
	}
	require.NotEmpty(t, peer.URL, "peer server must be listening before closing the credential service")
	require.NotEqual(t, e.server.URL, peer.URL, "credential service and peer server must not share an address")
	requireListenerBound(t, e.server.Listener.Addr().String())
	e.server.Close()
}

// requireListenerBound fails if addr is no longer held by a live listener.
func requireListenerBound(t *testing.T, addr string) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	if err == nil {
		_ = ln.Close()
		require.Failf(t, "listener closed early", "address %s could be bound again before peer started", addr)
	}
}

// credentialService starts a local credential service that answers with the
// failure and points the default credential chain at it. Unreachable metadata
// services stay bound until the caller invokes closeAfter with the test's
// other server.
func credentialService(t *testing.T, failure awsCredentialFailure) *credentialEndpoint {
	t.Helper()
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_ENDPOINT_URL_STS", "AWS_EC2_METADATA_SERVICE_ENDPOINT"} {
		t.Setenv(name, "")
	}
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch failure.source {
		case "metadata":
			switch r.URL.Path {
			case "/latest/api/token":
				w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
				_, _ = io.WriteString(w, "token")
			case "/latest/meta-data/iam/security-credentials/":
				w.WriteHeader(failure.status)
				if failure.status == http.StatusOK {
					_, _ = io.WriteString(w, "role")
				}
			case "/latest/meta-data/iam/security-credentials/role":
				_, _ = fmt.Fprintf(w, `{"Code":%q,"Message":%q}`, failure.code, privateProviderDetail)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "sts":
			w.Header().Set("Content-Type", "text/xml")
			w.WriteHeader(failure.status)
			_, _ = fmt.Fprintf(w, `<ErrorResponse><Error><Type>Sender</Type><Code>%s</Code><Message>%s</Message></Error><RequestId>1</RequestId></ErrorResponse>`, failure.code, privateProviderDetail)
		default:
			if failure.code != "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(failure.status)
				_, _ = fmt.Fprintf(w, `{"code":%q,"message":%q}`, failure.code, privateProviderDetail)
				return
			}
			w.WriteHeader(failure.status)
			_, _ = io.WriteString(w, privateProviderDetail)
		}
	}))
	t.Cleanup(server.Close)
	switch failure.source {
	case "metadata":
		t.Setenv("AWS_EC2_METADATA_DISABLED", "false")
		t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", server.URL)
	case "container":
		t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", server.URL+"/credentials")
	case "sts":
		token := filepath.Join(t.TempDir(), "token")
		require.NoError(t, os.WriteFile(token, []byte("token"), 0o600))
		t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", token)
		t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::123456789012:role/role")
		t.Setenv("AWS_ENDPOINT_URL_STS", server.URL)
	}
	return &credentialEndpoint{
		requests:    &requests,
		server:      server,
		unreachable: failure.source == "metadata" && failure.status == 0,
	}
}

func TestUnreachableCredentialServiceKeepsPortUntilModelStarts(t *testing.T) {
	t.Run("unreachable metadata stays bound until model listens", func(t *testing.T) {
		credentials := credentialService(t, awsCredentialFailure{source: "metadata", status: 0, logged: "ec2imds"})
		require.Equal(t, "false", os.Getenv("AWS_EC2_METADATA_DISABLED"))
		require.Equal(t, credentials.server.URL, os.Getenv("AWS_EC2_METADATA_SERVICE_ENDPOINT"))

		model := httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(model.Close)

		require.NotEqual(t, credentials.server.URL, model.URL)
		requireListenerBound(t, credentials.server.Listener.Addr().String())
		requireListenerBound(t, model.Listener.Addr().String())

		credentials.closeAfter(t, model)
		requireListenerBound(t, model.Listener.Addr().String())
	})

	t.Run("reachable metadata stays bound after closeAfter", func(t *testing.T) {
		credentials := credentialService(t, awsCredentialFailure{source: "metadata", status: http.StatusServiceUnavailable, logged: "StatusCode: 503"})
		model := httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(model.Close)

		credentials.closeAfter(t, model)

		require.NotEqual(t, credentials.server.URL, model.URL)
		requireListenerBound(t, credentials.server.Listener.Addr().String())
	})
}
