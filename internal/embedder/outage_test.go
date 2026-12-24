package embedder

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/stretchr/testify/require"
)

func openAIEmbedderAt(t *testing.T, address string, timeout time.Duration) *OpenAIEmbedder {
	t.Helper()
	e, err := NewOpenAIEmbedder(&config.Config{OpenAIBaseURL: address, OpenAIEmbeddingModel: "embed", EmbeddingDimensions: 1, EmbedConcurrency: 1, EmbedTimeout: timeout})
	require.NoError(t, err)
	return e
}

func TestOpenAIEmbedderTellsThatItsServerIsAway(t *testing.T) {
	for _, tt := range []struct {
		status int
		away   bool
	}{{400, false}, {401, false}, {403, false}, {404, false}, {408, false}, {413, false}, {422, false}, {429, false}, {500, false}, {502, true}, {503, true}, {504, true}} {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(tt.status)
			}))
			defer server.Close()
			e := openAIEmbedderAt(t, server.URL, 5*time.Second)
			_, err := e.Embed(t.Context(), "text")
			require.Error(t, err)
			require.Equal(t, tt.away, outage.Away(err), err)
			e.profile = &embeddinginput.Profile{}
			require.Equal(t, tt.away, outage.Away(e.http.DecodeEmbedding(t.Context(), nil, nil, true)), "with an input profile")
		})
	}

	t.Run("refused connection", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()
		_, err := openAIEmbedderAt(t, server.URL, 5*time.Second).Embed(t.Context(), "text")
		require.EqualError(t, err, "openai: HTTP request failed: connection refused")
		require.True(t, outage.Away(err))
	})
	t.Run("unknown name", func(t *testing.T) {
		_, err := openAIEmbedderAt(t, "http://server.invalid", 5*time.Second).Embed(t.Context(), "text")
		require.True(t, outage.Away(err), err)
	})
	t.Run("untrusted certificate", func(t *testing.T) {
		server := httptest.NewTLSServer(http.NotFoundHandler())
		defer server.Close()
		_, err := openAIEmbedderAt(t, server.URL, 5*time.Second).Embed(t.Context(), "text")
		require.ErrorContains(t, err, "TLS failure")
		require.False(t, outage.Away(err))
	})
	t.Run("connection lost during the answer", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Length", "1000")
			_, _ = io.WriteString(w, `{"data":`)
		}))
		defer server.Close()
		_, err := openAIEmbedderAt(t, server.URL, 5*time.Second).Embed(t.Context(), "text")
		require.EqualError(t, err, "openai: response read failed")
		require.True(t, outage.Away(err))
	})
	t.Run("connection without an answer", func(t *testing.T) {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = listener.Close() }()
		e := openAIEmbedderAt(t, "http://"+listener.Addr().String(), 100*time.Millisecond)
		_, err = e.Embed(t.Context(), "text")
		require.EqualError(t, err, context.DeadlineExceeded.Error())
		require.True(t, outage.Away(err), "no answer within EMBED_TIMEOUT")

		e.timeout = 5 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err = e.Embed(ctx, "text")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, outage.Away(err), "the time of the caller ended")
	})
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestBedrockEmbedderTellsThatItsServerIsAway(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	for name, tt := range map[string]struct {
		answer transportFunc
		away   bool
	}{
		"429":                {always(throttled).Do, false},
		"503":                {always(unavailable).Do, true},
		"502":                {always(answer{status: 502, body: "{}"}).Do, true},
		"500":                {always(answer{status: 500, code: "InternalServerException", body: "{}"}).Do, false},
		"403":                {always(answer{status: 403, code: "AccessDeniedException", body: "{}"}).Do, false},
		"404":                {always(answer{status: 404, code: "ResourceNotFoundException", body: "{}"}).Do, false},
		"400":                {always(answer{status: 400, code: "ValidationException", body: "{}"}).Do, false},
		"refused connection": {func(*http.Request) (*http.Response, error) { return nil, refused }, true},
		"no answer": {func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := limitTestEmbedder(t, 4, nil)
				e.rt = bedrockruntime.New(e.rt.Options(), func(o *bedrockruntime.Options) { o.HTTPClient = tt.answer })
				_, err := e.Embed(t.Context(), "text")
				require.Error(t, err)
				require.Equal(t, tt.away, outage.Away(err), err)
			})
		})
	}
}
