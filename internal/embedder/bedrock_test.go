package embedder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
)

func bedrockTestEmbedder(t *testing.T, handler http.HandlerFunc) *BedrockEmbedder {
	t.Helper()
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	t.Setenv("DATABASE_URL", "host=localhost dbname=rag")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "test-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	t.Setenv("EMBED_TIMEOUT", "1s")
	t.Setenv("EMBEDDING_DIMENSIONS", "256")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewBedrockEmbedder(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	e.rt = bedrockruntime.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("test-key", "test-secret", ""),
		Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
	}, func(o *bedrockruntime.Options) { o.BaseEndpoint = aws.String(server.URL) })
	return e
}

// hangGuard only ends a call that never returns. The tests judge what the call
// returns, never how long it took.
const hangGuard = 30 * time.Second

// embedWithin returns the error of e.Embed, and fails the test when the call
// has not returned after limit.
func embedWithin(ctx context.Context, t *testing.T, e *BedrockEmbedder, limit time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := e.Embed(ctx, "text")
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("the call did not return within %s", limit)
		return nil
	}
}

func TestEmbeddingDimensionMismatchFails(t *testing.T) {
	// A vector of another length is a wrong EMBEDDING_DIMENSIONS; no vector is no usable answer.
	for _, tc := range []struct {
		name   string
		body   string
		failed bool
		text   string
	}{
		{"254 values", encodedVector(t, 254), false, "embedder: invalid embedding: got 254 dimensions, want 256"},
		{"255 values", encodedVector(t, 255), false, "embedder: invalid embedding: got 255 dimensions, want 256"},
		{"257 values", encodedVector(t, 257), false, "embedder: invalid embedding: got 257 dimensions, want 256"},
		{"empty vector", `{"embedding":[]}`, true, "embedder: invalid embedding: got 0 dimensions, want 256"},
		{"empty object", `{}`, true, "embedder: invalid embedding: got 0 dimensions, want 256"},
		{"error message", `{"message":"private"}`, true, "embedder: invalid embedding: got 0 dimensions, want 256"},
		{"null vector", `{"embedding":null}`, true, "embedder: invalid embedding: got 0 dimensions, want 256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := bedrockTestEmbedder(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			})
			vector, err := e.Embed(t.Context(), "text")
			if !errors.Is(err, ErrInvalidEmbedding) || vector != nil {
				t.Fatalf("invalid embedding accepted: length=%d error=%v", len(vector), err)
			}
			if errors.Is(err, domain.ErrModelFailed) != tc.failed {
				t.Fatalf("model failure mark = %v, want %v: %v", !tc.failed, tc.failed, err)
			}
			if err.Error() != tc.text {
				t.Fatalf("error text changed: %q", err)
			}
		})
	}
}

func encodedVector(t *testing.T, size int) string {
	t.Helper()
	encoded, err := json.Marshal(titanEmbedResponse{Embedding: make([]float32, size)})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestEmbeddingReturnsValidVector(t *testing.T) {
	e := bedrockTestEmbedder(t, func(w http.ResponseWriter, r *http.Request) {
		var request titanEmbedRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if request.InputText != "text" || request.Dimensions != 256 || !request.Normalize {
			t.Errorf("unexpected embedding request: %+v", request)
		}
		vector := make([]float32, 256)
		vector[0], vector[255] = 0.25, -0.5
		if err := json.NewEncoder(w).Encode(titanEmbedResponse{Embedding: vector}); err != nil {
			t.Error(err)
		}
	})
	vector, err := e.Embed(t.Context(), "text")
	if err != nil || len(vector) != 256 || vector[0] != 0.25 || vector[255] != -0.5 {
		t.Fatalf("valid embedding rejected or changed: length=%d error=%v", len(vector), err)
	}
}

func TestEmbeddingPreservesCallerDeadline(t *testing.T) {
	e := bedrockTestEmbedder(t, func(_ http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		<-r.Context().Done()
	})
	// Only the caller's deadline can end the call in time: the call limit of the
	// embedder is a minute, far beyond the wait for the result below.
	e.timeout = time.Minute
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := embedWithin(ctx, t, e, hangGuard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller deadline not enforced: %v", err)
	}
}

func TestEmbeddingCallTimesOut(t *testing.T) {
	// The server holds the request until the test ends, far beyond the wait for
	// the result below, so only the call limit of the embedder can end the call
	// in time.
	release := make(chan struct{})
	var requests atomic.Int32
	e := bedrockTestEmbedder(t, func(_ http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	t.Cleanup(func() { close(release) })
	err := embedWithin(t.Context(), t, e, hangGuard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("embedding timeout not enforced: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("the call sent %d requests, want 1", got)
	}
}
