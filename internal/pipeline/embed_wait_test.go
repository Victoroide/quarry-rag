package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/stretchr/testify/require"
)

const waitMessage = "embedding provider limits the rate"

// logRecorder keeps every log record, rendered as text, and the waits the stage logs.
type logRecorder struct {
	mu    sync.Mutex
	lines []string
	waits []loggedWait
	attrs []slog.Attr
}

type loggedWait struct {
	at       time.Time
	wait     time.Duration
	document string
}

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *logRecorder) Handle(_ context.Context, record slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	line := []string{record.Message}
	entry := loggedWait{at: record.Time}
	visit := func(a slog.Attr) bool {
		line = append(line, a.String())
		switch a.Key {
		case "wait_ms":
			entry.wait = time.Duration(a.Value.Float64() * float64(time.Millisecond))
		case "document_id":
			entry.document = a.Value.String()
		}
		return true
	}
	for _, a := range r.attrs {
		visit(a)
	}
	record.Attrs(visit)
	r.lines = append(r.lines, strings.Join(line, " "))
	if record.Message == waitMessage {
		r.waits = append(r.waits, entry)
	}
	return nil
}

func (r *logRecorder) WithAttrs(attrs []slog.Attr) slog.Handler {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attrs = append(r.attrs, attrs...)
	return r
}

func (r *logRecorder) WithGroup(string) slog.Handler { return r }

func (r *logRecorder) waitsOf(document string) []loggedWait {
	r.mu.Lock()
	defer r.mu.Unlock()
	var waits []loggedWait
	for _, w := range r.waits {
		if document == "" || w.document == document {
			waits = append(waits, w)
		}
	}
	return waits
}

func (r *logRecorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

func captureLogs(t *testing.T) *logRecorder {
	t.Helper()
	recorder := &logRecorder{}
	testutil.SetDefaultLogger(t, slog.New(recorder))
	return recorder
}

// sent is one embedding request as the provider saw it.
type sent struct {
	text       string
	start, end time.Time
	accepted   bool
}

// requestLog records the requests of a fake provider.
type requestLog struct {
	mu       sync.Mutex
	requests []sent
	counts   map[string]int
}

func (l *requestLog) begin(text string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts == nil {
		l.counts = map[string]int{}
	}
	l.counts[text]++
	return l.counts[text]
}

func (l *requestLog) add(request sent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, request)
}

func (l *requestLog) all() []sent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]sent(nil), l.requests...)
}

func (l *requestLog) sentFor(text string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[text]
}

// requireEmbeddedOnce checks that each text was accepted exactly once.
func (l *requestLog) requireEmbeddedOnce(t *testing.T, texts int) {
	t.Helper()
	accepted := map[string]int{}
	for _, r := range l.all() {
		if r.accepted {
			accepted[r.text]++
		}
	}
	require.Len(t, accepted, texts)
	for text, n := range accepted {
		require.Equal(t, 1, n, "%s was embedded %d times", text, n)
	}
}

// requireQuietWaits checks that no request is open during a wait and that the
// first request after a wait runs alone.
func (l *requestLog) requireQuietWaits(t *testing.T, waits []loggedWait) {
	t.Helper()
	requests := l.all()
	for _, w := range waits {
		end := w.at.Add(w.wait)
		var first *sent
		for i, r := range requests {
			// The logged wait is rounded to a nanosecond fraction of a millisecond.
			require.True(t, !r.end.After(w.at) || !r.start.Before(end.Add(-time.Microsecond)),
				"a request from %s to %s is open during the wait from %s to %s", r.start, r.end, w.at, end)
			if !r.start.Before(w.at) && (first == nil || r.start.Before(first.start)) {
				first = &requests[i]
			}
		}
		if first == nil {
			continue
		}
		for _, r := range requests {
			if r != *first && !r.start.Before(first.start) {
				require.False(t, r.start.Before(first.end), "a request started at %s before the one after the wait ended at %s", r.start, first.end)
			}
		}
	}
}

func vectorOf(text string) []float32 {
	n, _ := strconv.Atoi(strings.TrimPrefix(text, "text "))
	return []float32{float32(n), 1}
}

func documentOf(id domain.DocumentID, chunks int) *IngestContext {
	ic := NewIngestContext(id, "", nil)
	for i := range chunks {
		ic.Chunks = append(ic.Chunks, domain.Chunk{ID: domain.ChunkID(fmt.Sprintf("%s-chunk-%d", id, i)), Index: i, Text: fmt.Sprint("text ", i)})
	}
	return ic
}

func requireVectors(t *testing.T, ic *IngestContext) {
	t.Helper()
	for _, ch := range ic.Chunks {
		require.Equal(t, vectorOf(ch.Text), ch.Embedding, "chunk %s", ch.ID)
	}
}

// rateLimitedEmbedder accepts limit requests in each window and refuses the rest,
// with a Retry-After until the next window when header is set.
type rateLimitedEmbedder struct {
	requestLog
	limit   int
	window  time.Duration
	header  bool
	latency time.Duration
	origin  time.Time
	used    map[int64]int
}

func newRateLimitedEmbedder(limit int, window time.Duration, header bool) *rateLimitedEmbedder {
	return &rateLimitedEmbedder{limit: limit, window: window, header: header, latency: 100 * time.Millisecond, origin: time.Now(), used: map[int64]int{}}
}

func (e *rateLimitedEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	e.begin(text)
	start := time.Now()
	select {
	case <-ctx.Done():
		e.add(sent{text: text, start: start, end: time.Now()})
		return nil, ctx.Err()
	case <-time.After(e.latency):
	}
	e.mu.Lock()
	now := time.Now()
	window := int64(now.Sub(e.origin) / e.window)
	accepted := e.used[window] < e.limit
	if accepted {
		e.used[window]++
	}
	e.mu.Unlock()
	e.add(sent{text: text, start: start, end: now, accepted: accepted})
	if accepted {
		return vectorOf(text), nil
	}
	var wait time.Duration
	if e.header {
		next := e.origin.Add(time.Duration(window+1) * e.window)
		wait = (next.Sub(now) + time.Second - 1).Truncate(time.Second)
	}
	return nil, fmt.Errorf("fake: %w", domain.UpstreamThrottled(wait))
}

// scriptedEmbedder answers the nth request for a text as answer says.
type scriptedEmbedder struct {
	requestLog
	answer func(text string, n int) (time.Duration, error)
}

func (e *scriptedEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	n := e.begin(text)
	start := time.Now()
	latency, err := e.answer(text, n)
	select {
	case <-ctx.Done():
		e.add(sent{text: text, start: start, end: time.Now()})
		return nil, ctx.Err()
	case <-time.After(latency):
	}
	e.add(sent{text: text, start: start, end: time.Now(), accepted: err == nil})
	if err != nil {
		return nil, err
	}
	return vectorOf(text), nil
}

func TestEmbedStageWaitsForTheRateLimit(t *testing.T) {
	for _, header := range []bool{true, false} {
		t.Run(fmt.Sprintf("retry-after=%t", header), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureLogs(t)
				provider := newRateLimitedEmbedder(100, time.Minute, header)
				ic := documentOf("doc", 300)
				require.NoError(t, NewEmbedStage(provider, 10).Run(t.Context(), ic))
				requireVectors(t, ic)
				provider.requireEmbeddedOnce(t, 300)
				waits := logs.waitsOf("doc")
				require.NotEmpty(t, waits)
				provider.requireQuietWaits(t, waits)
			})
		})
	}
}

func TestEmbedStageKeepsRequestsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureLogs(t)
		provider := &scriptedEmbedder{answer: func(text string, n int) (time.Duration, error) {
			if text == "text 0" && n == 1 {
				// The refusal arrives once all four requests are open.
				return 5 * time.Millisecond, domain.UpstreamThrottled(time.Second)
			}
			return 100 * time.Millisecond, nil
		}}
		ic := documentOf("doc", 4)
		start := time.Now()
		require.NoError(t, NewEmbedStage(provider, 4).Run(t.Context(), ic))
		requireVectors(t, ic)
		require.Equal(t, 2, provider.sentFor("text 0"))
		for _, text := range []string{"text 1", "text 2", "text 3"} {
			require.Equal(t, 1, provider.sentFor(text), "%s was repeated", text)
		}
		waits := logs.waitsOf("doc")
		require.Len(t, waits, 1)
		require.Equal(t, start.Add(100*time.Millisecond), waits[0].at, "the wait starts when the requests in flight have finished")
		provider.requireQuietWaits(t, waits)
	})
}

// The next attempt uses the answers, so one refused connection does not cost the requests beside it.
func TestEmbedStageKeepsRequestsInFlightWhenTheServerIsAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		away := outage.KeepStatus(errors.New("connection refused"), http.StatusServiceUnavailable)
		provider := &scriptedEmbedder{answer: func(text string, _ int) (time.Duration, error) {
			if text == "text 0" {
				return 5 * time.Millisecond, away
			}
			return 100 * time.Millisecond, nil
		}}
		ic := documentOf("doc", 8)
		require.ErrorIs(t, NewEmbedStage(provider, 4).Run(t.Context(), ic), away)
		require.Len(t, provider.all(), 4, "no request starts after the refusal")
		for i, chunk := range ic.Chunks {
			require.Equal(t, i >= 1 && i <= 3, len(chunk.Embedding) > 0, "chunk %d", i)
		}
	})
}

// Without a cancellation, each of the others could need the whole time limit of a request too.
func TestEmbedStageCancelsTheOthersWhenNoAnswerCame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unanswered := outage.Unanswered(t.Context(), context.DeadlineExceeded)
		provider := &scriptedEmbedder{answer: func(text string, _ int) (time.Duration, error) {
			if text == "text 0" {
				return 15 * time.Second, unanswered
			}
			return time.Minute, nil
		}}
		start := time.Now()
		err := NewEmbedStage(provider, 4).Run(t.Context(), documentOf("doc", 8))
		require.ErrorIs(t, err, unanswered)
		require.True(t, outage.Away(err))
		require.Equal(t, 15*time.Second, time.Since(start))
	})
}

func alwaysThrottled(string, int) (time.Duration, error) { return 0, domain.UpstreamThrottled(0) }

func TestEmbedStageEndsTheWait(t *testing.T) {
	t.Run("refuses everything", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := captureLogs(t)
			provider := &scriptedEmbedder{answer: alwaysThrottled}
			start := time.Now()
			err := NewEmbedStage(provider, 4).Run(t.Context(), documentOf("doc", 8))
			elapsed := time.Since(start)
			require.ErrorIs(t, err, domain.ErrUpstreamThrottled)
			waits := logs.waitsOf("doc")
			require.Len(t, waits, 6)
			for i, w := range waits {
				require.GreaterOrEqual(t, w.wait, time.Second<<i)
				require.Less(t, w.wait, time.Second<<i+time.Second)
			}
			require.GreaterOrEqual(t, elapsed, 63*time.Second)
			require.Less(t, elapsed, 69*time.Second)
			requests := provider.all()
			require.LessOrEqual(t, len(requests), 4+6, "one request after each wait")
			provider.requireQuietWaits(t, waits)
		})
	})
	t.Run("a success resets the count", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := captureLogs(t)
			var mu sync.Mutex
			var total int
			provider := &scriptedEmbedder{answer: func(string, int) (time.Duration, error) {
				mu.Lock()
				defer mu.Unlock()
				total++
				if total == 5 {
					return 0, nil
				}
				return 0, domain.UpstreamThrottled(0)
			}}
			err := NewEmbedStage(provider, 1).Run(t.Context(), documentOf("doc", 3))
			require.ErrorIs(t, err, domain.ErrUpstreamThrottled)
			require.Len(t, logs.waitsOf("doc"), 4+6)
		})
	})
	t.Run("a success of another document resets the count", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := captureLogs(t)
			provider := &scriptedEmbedder{answer: func(text string, _ int) (time.Duration, error) {
				if text == "other" {
					return 0, nil
				}
				return 0, domain.UpstreamThrottled(0)
			}}
			stage := NewEmbedStage(provider, 1)
			other := NewIngestContext("other-doc", "", nil)
			other.Chunks = []domain.Chunk{{ID: "other-chunk", Text: "other"}}
			done := make(chan error, 1)
			go func() {
				// The third wait of the first document runs from 3 to 5 seconds until 7 to 10.
				time.Sleep(5 * time.Second)
				done <- stage.Run(t.Context(), other)
			}()
			err := stage.Run(t.Context(), documentOf("doc", 1))
			require.ErrorIs(t, err, domain.ErrUpstreamThrottled)
			require.NoError(t, <-done)
			require.Len(t, logs.waitsOf("doc"), 3+6)
		})
	})
	for _, tc := range []struct {
		name       string
		retryAfter time.Duration
		deadline   time.Duration
		waits      int
	}{
		{"two minutes", 2 * time.Minute, 0, 1},
		{"over two minutes", 2*time.Minute + time.Second, 0, 0},
		{"within the deadline", time.Minute, time.Minute + time.Second, 1},
		{"past the deadline", time.Minute, time.Minute, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureLogs(t)
				provider := &scriptedEmbedder{answer: func(_ string, n int) (time.Duration, error) {
					if n == 1 {
						return 0, domain.UpstreamThrottled(tc.retryAfter)
					}
					return 0, nil
				}}
				ctx := t.Context()
				if tc.deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.deadline)
					defer cancel()
				}
				start := time.Now()
				err := NewEmbedStage(provider, 1).Run(ctx, documentOf("doc", 1))
				elapsed := time.Since(start)
				waits := logs.waitsOf("doc")
				require.Len(t, waits, tc.waits)
				if tc.waits == 0 {
					require.ErrorIs(t, err, domain.ErrUpstreamThrottled)
					require.NotErrorIs(t, err, context.DeadlineExceeded, "the provider's status is the reason")
					require.Zero(t, elapsed)
					require.Equal(t, 1, provider.sentFor("text 0"))
					return
				}
				require.NoError(t, err)
				require.GreaterOrEqual(t, waits[0].wait, tc.retryAfter)
				require.Less(t, waits[0].wait, tc.retryAfter+time.Second)
				require.Equal(t, waits[0].wait.Round(time.Microsecond), elapsed.Round(time.Microsecond))
			})
		})
	}
	t.Run("cancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			captureLogs(t)
			provider := &scriptedEmbedder{answer: func(string, int) (time.Duration, error) {
				return 0, domain.UpstreamThrottled(time.Minute)
			}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				time.Sleep(5 * time.Second)
				cancel()
			}()
			start := time.Now()
			err := NewEmbedStage(provider, 1).Run(ctx, documentOf("doc", 1))
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, 5*time.Second, time.Since(start))
			require.Equal(t, 1, provider.sentFor("text 0"))
		})
	})
}

func TestEmbedStageOtherErrorWins(t *testing.T) {
	refused := domain.RefusedEmbeddingInput(errors.New("fake: refused input"))
	for _, tc := range []struct {
		name    string
		answers map[string]func() (time.Duration, error)
	}{
		{"throttled first", map[string]func() (time.Duration, error){
			// The throttled answer arrives while the refused request is open.
			"text 0": func() (time.Duration, error) { return 5 * time.Millisecond, domain.UpstreamThrottled(time.Second) },
			"text 1": func() (time.Duration, error) { return 10 * time.Millisecond, refused },
		}},
		{"refused first", map[string]func() (time.Duration, error){
			"text 0": func() (time.Duration, error) { return 0, refused },
			"text 1": func() (time.Duration, error) { return 10 * time.Millisecond, domain.UpstreamThrottled(time.Second) },
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureLogs(t)
				provider := &scriptedEmbedder{answer: func(text string, _ int) (time.Duration, error) { return tc.answers[text]() }}
				start := time.Now()
				err := NewEmbedStage(provider, 2).Run(t.Context(), documentOf("doc", 2))
				require.ErrorIs(t, err, domain.ErrEmbeddingInputRefused)
				require.NotErrorIs(t, err, domain.ErrUpstreamThrottled)
				require.Empty(t, logs.waitsOf(""))
				require.LessOrEqual(t, time.Since(start), 10*time.Millisecond)
				require.Equal(t, 1, provider.sentFor("text 0"))
				require.LessOrEqual(t, provider.sentFor("text 1"), 1)
			})
		})
	}
}

func TestEmbedStageDocumentsShareALimit(t *testing.T) {
	for run := range 5 {
		t.Run(fmt.Sprint(run), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				captureLogs(t)
				provider := newRateLimitedEmbedder(100, time.Minute, false)
				stage := NewEmbedStage(provider, 10)
				documents := []*IngestContext{documentOf("doc-a", 150), documentOf("doc-b", 150)}
				errs := make([]error, len(documents))
				var wg sync.WaitGroup
				for i, ic := range documents {
					wg.Go(func() { errs[i] = stage.Run(t.Context(), ic) })
				}
				wg.Wait()
				for i, ic := range documents {
					require.NoError(t, errs[i], "document %s", ic.DocumentID)
					requireVectors(t, ic)
				}
			})
		})
	}
}

func TestEmbedStageWaitKeepsIdentifiersPrivate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tenant string
		redact bool
	}{
		{"tenant", "tenant-a", false},
		{"redacted", "", true},
		{"visible", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureLogs(t)
				provider := &scriptedEmbedder{answer: func(_ string, n int) (time.Duration, error) {
					if n == 1 {
						return 0, domain.UpstreamThrottled(time.Second)
					}
					return 0, domain.UpstreamThrottled(time.Hour)
				}}
				ic := documentOf("secret-doc", 1)
				ic.Tenant = tc.tenant
				ctx := tracing.WithRedactIdentifiers(t.Context(), tc.redact)
				err := NewEmbedStage(provider, 1).Run(ctx, ic)
				require.ErrorIs(t, err, domain.ErrUpstreamThrottled)
				require.Len(t, logs.waitsOf(""), 1)
				private := tc.tenant != "" || tc.redact
				for _, text := range []string{err.Error(), logs.text()} {
					require.Equal(t, !private, strings.Contains(text, "secret-doc"), text)
				}
				require.Equal(t, !private, strings.Contains(err.Error(), "secret-doc-chunk-0"), err.Error())
				require.NotContains(t, logs.text(), "secret-doc-chunk-0")
			})
		})
	}
}

type providerFunc func(ctx context.Context, text string) ([]float32, error)

func (f providerFunc) Embed(ctx context.Context, text string) ([]float32, error) { return f(ctx, text) }

// A server that is busy or still loads its model can answer 503. The document waits, and a line has to say so at once,
// but not one for each document that waits.
func TestAWaitAfterAnAnswer503IsLogged(t *testing.T) {
	var buffer strings.Builder
	var mu sync.Mutex
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buffer.Write(p)
	}), nil)))
	lines := func() int {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buffer.String(), waitMessage)
	}
	synctest.Test(t, func(t *testing.T) {
		loaded := time.Now().Add(20 * time.Second)
		stage := NewEmbedStage(providerFunc(func(context.Context, string) ([]float32, error) {
			if time.Now().Before(loaded) {
				return nil, outage.KeepStatus(fmt.Errorf("openai: HTTP status 503: %w", domain.UpstreamThrottled(0)), 503)
			}
			return []float32{1}, nil
		}), 1)
		var group sync.WaitGroup
		for i := range 10 {
			group.Go(func() {
				ic := NewIngestContext(domain.DocumentID(strconv.Itoa(i)), "text", nil)
				ic.Chunks = []domain.Chunk{{ID: "c", Text: "text"}}
				if err := stage.Run(t.Context(), ic); err != nil {
					t.Error(err)
				}
			})
		}
		time.Sleep(time.Second / 2)
		if n := lines(); n != 1 {
			t.Errorf("%d lines after half a second, want one for all documents", n)
		}
		group.Wait()
	})
	require.GreaterOrEqual(t, lines(), 2)
	require.LessOrEqual(t, lines(), 4, "at most one line in 10 seconds")
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
