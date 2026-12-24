package llm

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// closedAddress returns the address of a port that nothing listens at.
func closedAddress(t *testing.T) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

// TestRequestFailureNamesItsCause sends requests that fail for real reasons and
// reads the text that the log line carries.
func TestRequestFailureNamesItsCause(t *testing.T) {
	const prefix = "openai: HTTP request failed"
	hung := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hung }))
	// Cleanups run last in, first out: the handler is released before the server waits for it.
	t.Cleanup(silent.Close)
	t.Cleanup(func() { close(hung) })
	selfSigned := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(selfSigned.Close)
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(plain.Close)
	askingCertificate := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	askingCertificate.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	askingCertificate.StartTLS()
	t.Cleanup(askingCertificate.Close)
	trusting := askingCertificate.Client().Transport
	dropping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(dropping.Close)

	for _, tc := range []struct {
		name, base, cause string
		wait              time.Duration
		transport         http.RoundTripper
	}{
		{name: "closed port", base: "http://" + closedAddress(t), cause: "connection refused"},
		{name: "unknown name", base: "http://quarry-model-host.invalid:11434", cause: "host name lookup failed"},
		{name: "self-signed certificate", base: selfSigned.URL, cause: "TLS failure"},
		{name: "client certificate required", base: askingCertificate.URL, cause: "TLS failure", transport: trusting},
		{name: "https address of an http server", base: strings.Replace(plain.URL, "http://", "https://", 1), cause: "TLS failure"},
		{name: "server that never answers", base: silent.URL, cause: "timed out", wait: 100 * time.Millisecond},
		{name: "connection closed", base: dropping.URL, cause: "connection closed by the server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := NewOpenAIHTTPClient(tc.base, "", 1)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wait > 0 {
				client.client.Transport = &http.Transport{ResponseHeaderTimeout: tc.wait}
			}
			if tc.transport != nil {
				client.client.Transport = tc.transport
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			err = client.Decode(ctx, "/chat/completions", map[string]string{}, &struct{}{})
			if err == nil {
				t.Fatal("the request did not fail")
			}
			if got, want := err.Error(), prefix+": "+tc.cause; got != want {
				t.Fatalf("error text = %q, want %q", got, want)
			}
			if !errors.Is(err, ErrConnectionFailed) || !errors.Is(err, domain.ErrModelFailed) {
				t.Fatalf("the failure lost its kind: %v", err)
			}
			address, parseErr := url.Parse(tc.base)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			for _, private := range []string{address.Host, address.Hostname(), address.Port(), "127.0.0.1"} {
				if private != "" && strings.Contains(err.Error(), private) {
					t.Fatalf("the text %q holds %q", err.Error(), private)
				}
			}
		})
	}
}

func TestRequestFailureWithoutKnownCauseKeepsItsText(t *testing.T) {
	if got := transportFailureText(errors.New("unrelated")); got != "openai: HTTP request failed" {
		t.Fatalf("text = %q", got)
	}
}
