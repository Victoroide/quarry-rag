package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil"
)

const limitedLatency = 100 * time.Millisecond

// limitedEmbedder accepts limit requests in each window of virtual time and
// refuses the others as an OpenAI-compatible server does, with the rest of the
// window in whole seconds as Retry-After when header is set. Each request takes
// limitedLatency, and the vector of a text is a function of the text.
type limitedEmbedder struct {
	limit  int
	window time.Duration
	header bool

	start    time.Time
	used     map[int64]int
	inflight int
	// maxInflight is the most requests that were in flight at once.
	maxInflight int
	requests    int
	accepted    int
	refused     int
	// lastRefusal is when the latest refused request was answered.
	lastRefusal time.Time
	// shortestWait is the shortest time between a refusal and the next request.
	shortestWait time.Duration
}

func (l *limitedEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	now := time.Now()
	if l.used == nil {
		l.used, l.start, l.shortestWait = map[int64]int{}, now, time.Duration(1<<62)
	}
	if !l.lastRefusal.IsZero() {
		l.shortestWait = min(l.shortestWait, now.Sub(l.lastRefusal))
		l.lastRefusal = time.Time{}
	}
	l.inflight++
	l.maxInflight = max(l.maxInflight, l.inflight)
	defer func() { l.inflight-- }()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(limitedLatency):
	}
	l.requests++
	elapsed := time.Since(l.start)
	w := int64(elapsed / l.window)
	if l.used[w] >= l.limit {
		l.refused++
		l.lastRefusal = time.Now()
		var wait time.Duration
		if l.header {
			wait = l.window - elapsed%l.window
			wait = (wait + time.Second - 1) / time.Second * time.Second
		}
		return nil, fmt.Errorf("openai: HTTP status 429: %w", domain.UpstreamThrottled(wait))
	}
	l.used[w]++
	l.accepted++
	return embedWith("m", text), nil
}

// embedFunc adapts a function to domain.EmbeddingProvider.
type embedFunc func(ctx context.Context, text string) ([]float32, error)

func (f embedFunc) Embed(ctx context.Context, text string) ([]float32, error) { return f(ctx, text) }

func waitDocument(chunks int) *pgstore.DocumentSnapshot {
	snap := &pgstore.DocumentSnapshot{}
	snap.ID = "d1"
	for i := range chunks {
		snap.Chunks = append(snap.Chunks, domain.Chunk{ID: domain.ChunkID(fmt.Sprint("c", i)), Index: i, Text: fmt.Sprint("plain text ", i)})
	}
	return snap
}

func waitStager(embed domain.EmbeddingProvider, budget int) *stager {
	return &stager{profile: domain.EmbeddingProfile{Dimensions: testDims}, opts: options{MaxEmbedCalls: budget}, embed: embed}
}

// staged is what stager.vectors reported, with the virtual time it took.
type staged struct {
	chunks   []domain.Chunk
	embedded int
	err      error
	elapsed  time.Duration
}

// stageIn runs stager.vectors for a document of chunks inside a bubble of virtual time.
func stageIn(t *testing.T, timeout time.Duration, s *stager, chunks int) staged {
	t.Helper()
	var out staged
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		start := time.Now()
		out.chunks, _, out.embedded, out.err = s.vectors(ctx, waitDocument(chunks))
		out.elapsed = time.Since(start)
	})
	return out
}

func requireOwnVectors(t *testing.T, chunks []domain.Chunk) {
	t.Helper()
	for _, c := range chunks {
		require.Equal(t, embedWith("m", c.Text), c.Embedding, "chunk %s holds the vector of another text", c.ID)
	}
}

func TestStagingWaitsForTheRateLimit(t *testing.T) {
	for _, header := range []bool{true, false} {
		t.Run(fmt.Sprintf("retry after %t", header), func(t *testing.T) {
			l := &limitedEmbedder{limit: 100, window: time.Minute, header: header}
			s := waitStager(l, 50000)
			got := stageIn(t, 30*time.Minute, s, 300)
			require.NoError(t, got.err)
			require.Len(t, got.chunks, 300)
			require.Equal(t, 300, got.embedded)
			requireOwnVectors(t, got.chunks)
			require.Equal(t, 300, l.accepted)
			require.Positive(t, l.refused)
			require.Equal(t, 300+l.refused, l.requests)
			require.Equal(t, l.requests, s.calls, "every request, also a refused one, is charged")
			require.Equal(t, 1, l.maxInflight)
			require.GreaterOrEqual(t, l.shortestWait, time.Second, "a request was sent during a wait")
			require.Less(t, got.elapsed, 3*time.Minute)
		})
	}
}

func TestStagingTheIssueCase(t *testing.T) {
	// 20 chunks against 15 requests for each minute: the first run of the report
	// ended with the 16th request and kept nothing.
	for _, header := range []bool{true, false} {
		l := &limitedEmbedder{limit: 15, window: time.Minute, header: header}
		s := waitStager(l, 50000)
		got := stageIn(t, 30*time.Minute, s, 20)
		require.NoError(t, got.err)
		require.Equal(t, 20, got.embedded)
		requireOwnVectors(t, got.chunks)
		require.Equal(t, 20+l.refused, s.calls)
	}
}

func TestStagingEndsTheWait(t *testing.T) {
	t.Run("a server that refuses everything", func(t *testing.T) {
		l := &limitedEmbedder{limit: 0, window: time.Hour}
		s := waitStager(l, 50000)
		got := stageIn(t, 30*time.Minute, s, 20)
		require.ErrorIs(t, got.err, domain.ErrUpstreamThrottled)
		require.EqualError(t, got.err, "embed chunk c0: openai: HTTP status 429: upstream service is busy")
		require.Equal(t, 7, s.calls, "one request, then six waits that each end with one request")
		// 1+2+4+8+16+32 seconds, each with up to one second of jitter, and the latency of seven requests.
		require.GreaterOrEqual(t, got.elapsed, 63*time.Second)
		require.Less(t, got.elapsed, 70*time.Second)
		require.Nil(t, got.chunks)
	})

	for _, tc := range []struct {
		name   string
		header time.Duration
		waits  bool
	}{
		{"retry after of exactly two minutes", 2 * time.Minute, true},
		{"retry after of two minutes and one second", 2*time.Minute + time.Second, false},
		{"retry after of a day", 24 * time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			s := waitStager(embedFunc(func(_ context.Context, text string) ([]float32, error) {
				calls++
				if calls == 1 {
					return nil, fmt.Errorf("openai: HTTP status 429: %w", domain.UpstreamThrottled(tc.header))
				}
				return embedWith("m", text), nil
			}), 50000)
			got := stageIn(t, time.Hour, s, 2)
			if !tc.waits {
				require.ErrorIs(t, got.err, domain.ErrUpstreamThrottled)
				require.Equal(t, 1, s.calls)
				require.Zero(t, got.elapsed, "the run waited for a limit it cannot outlast")
				return
			}
			require.NoError(t, got.err)
			require.Equal(t, 3, s.calls)
			require.GreaterOrEqual(t, got.elapsed, tc.header)
			require.Less(t, got.elapsed, tc.header+2*time.Second)
		})
	}

	t.Run("a wait that would pass the deadline does not start", func(t *testing.T) {
		var calls int
		s := waitStager(embedFunc(func(_ context.Context, text string) ([]float32, error) {
			calls++
			if calls == 1 {
				return nil, fmt.Errorf("openai: HTTP status 429: %w", domain.UpstreamThrottled(30*time.Second))
			}
			return embedWith("m", text), nil
		}), 50000)
		got := stageIn(t, 20*time.Second, s, 2)
		require.ErrorIs(t, got.err, domain.ErrUpstreamThrottled)
		require.NotErrorIs(t, got.err, context.DeadlineExceeded)
		require.Equal(t, 1, s.calls)
		require.Zero(t, got.elapsed)
	})

	t.Run("cancellation ends a wait at once", func(t *testing.T) {
		s := waitStager(embedFunc(func(context.Context, string) ([]float32, error) {
			return nil, fmt.Errorf("openai: HTTP status 429: %w", domain.UpstreamThrottled(time.Minute))
		}), 50000)
		var got staged
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			time.AfterFunc(5*time.Second, cancel)
			start := time.Now()
			_, _, _, got.err = s.vectors(ctx, waitDocument(2))
			got.elapsed = time.Since(start)
		})
		require.ErrorIs(t, got.err, context.Canceled)
		require.Equal(t, 5*time.Second, got.elapsed)
		require.Equal(t, 1, s.calls)
	})

	t.Run("an accepted request resets the count of idle waits", func(t *testing.T) {
		// Each chunk is refused twice, so the document sees 20 refusals, more than
		// the six that end a run, but never more than two in a row.
		var calls int
		s := waitStager(embedFunc(func(_ context.Context, text string) ([]float32, error) {
			calls++
			if calls%3 != 0 {
				return nil, fmt.Errorf("openai: HTTP status 429: %w", domain.UpstreamThrottled(0))
			}
			return embedWith("m", text), nil
		}), 50000)
		got := stageIn(t, time.Hour, s, 10)
		require.NoError(t, got.err)
		require.Equal(t, 10, got.embedded)
		require.Equal(t, 30, s.calls)
	})
}

func TestStagingBudgetCountsRefusals(t *testing.T) {
	t.Run("the chunks left no longer fit", func(t *testing.T) {
		l := &limitedEmbedder{limit: 100, window: time.Minute, header: true}
		s := waitStager(l, 300)
		got := stageIn(t, 30*time.Minute, s, 300)
		require.Equal(t, errStop("embedding call budget"), got.err)
		require.Equal(t, 101, s.calls, "the run stops at the first refusal")
		require.Equal(t, 101, l.requests)
		require.Equal(t, 1, l.refused)
		require.Equal(t, 101*limitedLatency, got.elapsed, "the run stopped before it waited")
		require.Zero(t, got.embedded)
		require.Nil(t, got.chunks)
	})

	t.Run("the chunks left still fit", func(t *testing.T) {
		l := &limitedEmbedder{limit: 100, window: time.Minute, header: true}
		s := waitStager(l, 305)
		got := stageIn(t, 30*time.Minute, s, 300)
		require.NoError(t, got.err)
		require.Equal(t, 300, got.embedded)
		require.Equal(t, 300+l.refused, s.calls)
		require.LessOrEqual(t, s.calls, 305)
	})

	t.Run("the chunks left fit exactly", func(t *testing.T) {
		l := &limitedEmbedder{limit: 5, window: time.Minute, header: true}
		s := waitStager(l, 7)
		got := stageIn(t, time.Hour, s, 6)
		require.NoError(t, got.err)
		require.Equal(t, 6, got.embedded)
		require.Equal(t, 7, s.calls, "six accepted and one refused request were charged")
	})

	t.Run("the budget of the whole run is shared by documents", func(t *testing.T) {
		l := &limitedEmbedder{limit: 5, window: time.Minute, header: true}
		s := waitStager(l, 12)
		s.calls = 4
		got := stageIn(t, time.Hour, s, 8)
		require.Equal(t, errStop("embedding call budget"), got.err)
		require.Equal(t, 4+6, s.calls, "five accepted and one refused request were charged")
	})

	t.Run("a document that does not fit is refused before any request", func(t *testing.T) {
		l := &limitedEmbedder{limit: 100, window: time.Minute, header: true}
		s := waitStager(l, 299)
		got := stageIn(t, 30*time.Minute, s, 300)
		require.Equal(t, errStop("embedding call budget"), got.err)
		require.Zero(t, l.requests)
	})

	t.Run("an error that waiting cannot help is not hidden by the budget", func(t *testing.T) {
		s := waitStager(embedFunc(func(context.Context, string) ([]float32, error) {
			return nil, fmt.Errorf("openai: HTTP status 429: %w", domain.UpstreamThrottled(24*time.Hour))
		}), 2)
		got := stageIn(t, time.Hour, s, 2)
		require.ErrorIs(t, got.err, domain.ErrUpstreamThrottled)
	})
}

func TestStagingOtherErrorsStopAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		text string
	}{
		{"refused input", domain.RefusedEmbeddingInput(errors.New("openai: HTTP status 400: input is too long")), "embed chunk c0: openai: HTTP status 400: input is too long"},
		{"rejected request", domain.RejectedEmbedding(errors.New("openai: HTTP status 422: unprocessable")), "embed chunk c0: openai: HTTP status 422: unprocessable"},
		{"throttling the client does not classify", errors.New("operation error Bedrock Runtime: InvokeModel, ThrottlingException: Too many requests"), "embed chunk c0: operation error Bedrock Runtime: InvokeModel, ThrottlingException: Too many requests"},
		{"server error", errors.New("openai: HTTP status 500: failure"), "embed chunk c0: openai: HTTP status 500: failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := waitStager(embedFunc(func(context.Context, string) ([]float32, error) { return nil, tc.err }), 50000)
			got := stageIn(t, time.Hour, s, 3)
			require.EqualError(t, got.err, tc.text)
			require.ErrorIs(t, got.err, tc.err)
			require.Equal(t, 1, s.calls)
			require.Zero(t, got.elapsed)
		})
	}

	t.Run("an invalid vector", func(t *testing.T) {
		s := waitStager(embedFunc(func(context.Context, string) ([]float32, error) { return []float32{1}, nil }), 50000)
		got := stageIn(t, time.Hour, s, 3)
		require.ErrorContains(t, got.err, "embed chunk c0: vector has 1 dimensions, want 4")
		require.Equal(t, 1, s.calls)
	})

	t.Run("an error after a wait", func(t *testing.T) {
		var calls int
		s := waitStager(embedFunc(func(_ context.Context, text string) ([]float32, error) {
			calls++
			switch calls {
			case 1:
				return nil, fmt.Errorf("openai: HTTP status 429: %w", domain.UpstreamThrottled(0))
			case 2:
				return nil, errors.New("openai: HTTP status 500: failure")
			}
			return embedWith("m", text), nil
		}), 50000)
		got := stageIn(t, time.Hour, s, 3)
		require.EqualError(t, got.err, "embed chunk c0: openai: HTTP status 500: failure")
		require.Equal(t, 2, s.calls)
	})
}

func TestStagingWaitLog(t *testing.T) {
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logs, nil)))
	l := &limitedEmbedder{limit: 15, window: time.Minute, header: true}
	s := waitStager(l, 50000)
	got := stageIn(t, 30*time.Minute, s, 20)
	require.NoError(t, got.err)
	require.Equal(t, 1, l.refused)

	var warnings []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		require.NotEmpty(t, line)
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		if entry["level"] == "WARN" {
			warnings = append(warnings, entry)
		}
	}
	require.Len(t, warnings, l.refused, "one warning for each refused request")
	w := warnings[0]
	require.Equal(t, "embedding provider limits the rate", w["msg"])
	require.Equal(t, "d1", w["document_id"])
	require.InDelta(t, 5, w["chunks_left"], 0)
	wait, ok := w["wait_ms"].(float64)
	require.True(t, ok)
	require.GreaterOrEqual(t, wait, float64(time.Second/time.Millisecond))
	require.Less(t, wait, float64(61*time.Second/time.Millisecond))
	require.NotContains(t, logs.String(), "plain text", "the log must not carry chunk text")
}

// TestStagingRealClientWaits is the issue's case with the real client and a local
// endpoint that accepts 15 requests in each second.
func TestStagingRealClientWaits(t *testing.T) {
	for _, header := range []bool{true, false} {
		t.Run(fmt.Sprintf("retry after %t", header), func(t *testing.T) {
			var mu sync.Mutex
			var windowStart time.Time
			var used int
			var requests, accepted atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				requests.Add(1)
				mu.Lock()
				if now := time.Now(); windowStart.IsZero() || now.Sub(windowStart) >= time.Second {
					windowStart, used = now, 0
				}
				used++
				over := used > 15
				mu.Unlock()
				if over {
					if header {
						w.Header().Set("Retry-After", "1")
					}
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				accepted.Add(1)
				_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,0,0,0]}]}`)
			}))
			t.Cleanup(server.Close)
			cfg := &config.Config{
				EmbeddingProvider: "openai", OpenAIBaseURL: server.URL, OpenAIEmbeddingModel: "embed",
				EmbeddingDimensions: testDims, EmbeddingModelRevision: "r1", ExtractionChunkVersion: "v1",
				EmbedConcurrency: 1, EmbedTimeout: 5 * time.Second,
			}
			e, err := newDeps(cfg, nil).newEmbedder(t.Context(), cfg.EmbeddingSettings())
			require.NoError(t, err)
			s := &stager{profile: cfg.EmbeddingSettings(), opts: options{MaxEmbedCalls: 1000}, embed: e}
			chunks, _, embedded, err := s.vectors(t.Context(), waitDocument(20))
			require.NoError(t, err)
			require.Len(t, chunks, 20)
			require.Equal(t, 20, embedded)
			require.EqualValues(t, 20, accepted.Load())
			require.EqualValues(t, 21, requests.Load())
			require.Equal(t, 21, s.calls)
		})
	}
}
