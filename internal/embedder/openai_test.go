package embedder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
)

// cardinalityText is the stored reason of an answer with another number of vectors.
const cardinalityText = "embedder: invalid embedding: unexpected response cardinality"

func TestOpenAIEmbedding(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		invalid        bool
		// failed is an answer without a usable embedding. A vector of another
		// length is a wrong EMBEDDING_DIMENSIONS and does not count as one.
		failed bool
		// text is the error text that ingestion stores.
		text string
	}{
		{"valid", `{"data":[{"index":0,"embedding":[0.1,0.2,0.3]}]}`, false, false, ""},
		{"dimension mismatch", `{"data":[{"index":0,"embedding":[0.1]}]}`, true, false, "embedder: invalid embedding: got 1 dimensions, want 3"},
		{"longer vector", `{"data":[{"index":0,"embedding":[0.1,0.2,0.3,0.4,0.5]}]}`, true, false, "embedder: invalid embedding: got 5 dimensions, want 3"},
		{"missing data", `{"data":[]}`, true, true, cardinalityText},
		{"error object", `{"error":{"message":"private"}}`, true, true, cardinalityText},
		{"empty object", `{}`, true, true, cardinalityText},
		{"empty vector", `{"data":[{"index":0,"embedding":[]}]}`, true, true, "embedder: invalid embedding: got 0 dimensions, want 3"},
		{"null vector", `{"data":[{"index":0,"embedding":null}]}`, true, true, "embedder: invalid embedding: got 0 dimensions, want 3"},
		{"wrong index", `{"data":[{"index":1,"embedding":[0.1,0.2,0.3]}]}`, true, true, cardinalityText},
		{"null element", `{"data":[{"index":0,"embedding":[0.1,null,0.3]}]}`, true, true, "embedder: invalid embedding: non-finite or missing value"},
		{"multiple embeddings", `{"data":[{"index":0,"embedding":[0.1,0.2,0.3]},{"index":1,"embedding":[0.1,0.2,0.3]}]}`, true, true, cardinalityText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/embeddings" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer synthetic-key" {
					t.Error("incorrect embedding request")
				}
				var body struct {
					Model, Input, EncodingFormat string
				}
				var raw map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
					t.Error(err)
				}
				if err := json.Unmarshal(raw["model"], &body.Model); err != nil {
					t.Error(err)
				}
				if err := json.Unmarshal(raw["input"], &body.Input); err != nil {
					t.Error(err)
				}
				if _, ok := raw["dimensions"]; ok {
					t.Error("dimensions must not be requested")
				}
				if err := json.Unmarshal(raw["encoding_format"], &body.EncodingFormat); err != nil {
					t.Error(err)
				}
				if body.Model != "embed" || body.Input != "synthetic document" || body.EncodingFormat != "float" {
					t.Error("incorrect embedding body")
				}
				_, _ = fmt.Fprint(w, tc.response)
			}))
			defer server.Close()
			client, err := NewOpenAIEmbedder(&config.Config{OpenAIBaseURL: server.URL + "/v1", OpenAIAPIKey: "synthetic-key", OpenAIEmbeddingModel: "embed", EmbeddingDimensions: 3, EmbedConcurrency: 1, EmbedTimeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			vector, err := client.Embed(context.Background(), "synthetic document")
			if tc.invalid {
				if !errors.Is(err, ErrInvalidEmbedding) {
					t.Fatalf("expected invalid embedding, got %v", err)
				}
				if errors.Is(err, domain.ErrModelFailed) != tc.failed {
					t.Fatalf("model failure mark = %v, want %v: %v", !tc.failed, tc.failed, err)
				}
				if err.Error() != tc.text {
					t.Fatalf("error text changed: %q", err)
				}
				if strings.Contains(err.Error(), "private") {
					t.Fatalf("text of the provider in the error: %q", err)
				}
				return
			}
			if err != nil || len(vector) != 3 || vector[1] != float32(.2) {
				t.Fatalf("unexpected embedding: %v %v", vector, err)
			}
		})
	}
}

func TestOpenAIEmbeddingThrottling(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(429); _, _ = fmt.Fprint(w, "private") }))
	defer server.Close()
	client, err := NewOpenAIEmbedder(&config.Config{OpenAIBaseURL: server.URL, OpenAIEmbeddingModel: "embed", EmbeddingDimensions: 3, EmbedConcurrency: 1, EmbedTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Embed(context.Background(), "synthetic")
	if !errors.Is(err, domain.ErrUpstreamThrottled) || strings.Contains(err.Error(), "private") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestOpenAIEmbeddingProviderTimeout(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusGatewayTimeout, http.StatusBadGateway, http.StatusConflict} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status); _, _ = fmt.Fprint(w, "private") }))
			defer server.Close()
			client, err := NewOpenAIEmbedder(&config.Config{OpenAIBaseURL: server.URL, OpenAIEmbeddingModel: "embed", EmbeddingDimensions: 3, EmbedConcurrency: 1, EmbedTimeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Embed(context.Background(), "synthetic")
			timedOut := status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout
			if errors.Is(err, domain.ErrUpstreamTimeout) != timedOut || errors.Is(err, domain.ErrUpstreamThrottled) || strings.Contains(err.Error(), "private") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestOpenAIEmbeddingConcurrencyAndCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	client, err := NewOpenAIEmbedder(&config.Config{OpenAIBaseURL: server.URL, OpenAIEmbeddingModel: "embed", EmbeddingDimensions: 1, EmbedConcurrency: 1, EmbedTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	firstCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, callErr := client.Embed(firstCtx, "synthetic"); result <- callErr }()
	select {
	case <-started:
	case <-time.After(hangGuard):
		t.Fatal("embedding did not start")
	}
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer waitCancel()
	_, err = client.Embed(waitCtx, "synthetic")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting call ignored cancellation: %v", err)
	}
	cancel()
	select {
	case err = <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("active call ignored cancellation: %v", err)
		}
	case <-time.After(hangGuard):
		t.Fatal("active call did not cancel")
	}
}
