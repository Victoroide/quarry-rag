package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/pinecone-io/go-pinecone/v5/pinecone"
)

const testDimensions = 1024

// modelVector is the vector that a model gives to a text. Two models, or two
// texts, give independent directions. noise is the relative error of a copy.
func modelVector(model, text string, noise float64) []float32 {
	source := func(name string) *rand.Rand {
		h := fnv.New64a()
		_, _ = h.Write([]byte(name))
		return rand.New(rand.NewPCG(h.Sum64(), 7)) // #nosec G404 -- a repeatable test vector.
	}
	values, errs := source(model+"\x00"+text), source("noise\x00"+text)
	out := make([]float32, testDimensions)
	for i := range out {
		out[i] = float32(values.NormFloat64() + noise*errs.NormFloat64())
	}
	return out
}

// fakeModel answers with the vectors of one model, or with the error of fail.
type fakeModel struct {
	model string
	noise float64
	fail  func(text string) error
	calls atomic.Int64
}

func (m *fakeModel) Embed(_ context.Context, text string) ([]float32, error) {
	m.calls.Add(1)
	if m.fail != nil {
		if err := m.fail(text); err != nil {
			return nil, err
		}
	}
	return modelVector(m.model, text, m.noise), nil
}

// memoryVectors keeps stored chunks and lists them in pages of at most page keys.
type memoryVectors struct {
	mu       sync.Mutex
	chunks   map[string]domain.Chunk
	page     int
	listErr  error
	fetchErr error
	lists    int
}

func storedBy(models ...string) *memoryVectors {
	s := &memoryVectors{chunks: map[string]domain.Chunk{}, page: embeddingSampleKeys}
	for i, model := range models {
		s.put(fmt.Sprintf("chunk-%04d", i), model)
	}
	return s
}

func (s *memoryVectors) put(id, model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	text := "text of " + id
	s.chunks[id] = domain.Chunk{ID: domain.ChunkID(id), DocumentID: "document", Text: text, Embedding: modelVector(model, text, 0)}
}

func (s *memoryVectors) ListIDs(_ context.Context, after string, limit int) (ids []string, next string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists++
	if s.listErr != nil {
		return nil, "", s.listErr
	}
	for id := range s.chunks {
		if id > after {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if limit = min(limit, s.page); len(ids) > limit {
		ids = ids[:limit]
		next = ids[limit-1]
	}
	return ids, next, nil
}

func (s *memoryVectors) Fetch(_ context.Context, ids []string) (map[string]domain.Chunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]domain.Chunk{}
	for _, id := range ids {
		if chunk, ok := s.chunks[id]; ok {
			out[id] = chunk
		}
	}
	return out, s.fetchErr
}

type logLine struct {
	Level     string  `json:"level"`
	Msg       string  `json:"msg"`
	Error     string  `json:"error"`
	Checked   int     `json:"checked"`
	Different int     `json:"different"`
	Lowest    float64 `json:"lowest_similarity"`
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog collects the lines from info level on.
func captureLog(t *testing.T) (lines func() []logLine) {
	t.Helper()
	var buf syncBuffer
	testutil.SetDefaultLogger(t, newJSONLogger(&buf, slog.LevelInfo))
	return func() []logLine {
		var out []logLine
		for text := range strings.Lines(buf.String()) {
			var line logLine
			require.NoError(t, json.Unmarshal([]byte(text), &line))
			out = append(out, line)
		}
		return out
	}
}

func levels(lines []logLine) []string {
	out := []string{}
	for _, line := range lines {
		out = append(out, line.Level)
	}
	return out
}

func testCheck(store storedVectors, model domain.EmbeddingProvider) *embeddingCheck {
	return &embeddingCheck{store: store, embedder: model, timeout: 10 * time.Second, interval: 10 * time.Millisecond}
}

const foreignText = "startup: embedding model: the configured embedding model did not write the stored vectors: 5 of 5 sampled chunks differ (highest similarity 0.%02d, the same model gives about 1). Configure the model that wrote them, or change the model with a reindex"

func eight(model string) []string { return slices.Repeat([]string{model}, 8) }

func TestEmbeddingCheckReactions(t *testing.T) {
	for _, tc := range []struct {
		name               string
		stored             []string
		noise              float64
		level              string
		checked, different int
	}{
		{"same model", eight("old"), 0, "INFO", 5, 0},
		{"ten percent error", eight("old"), 0.1, "INFO", 5, 0},
		{"another version", eight("old"), 0.8, "WARN", 5, 0},
		{"two of five foreign", []string{"old", "new", "old", "new", "old"}, 0, "WARN", 5, 2},
		{"four of five foreign", []string{"new", "new", "old", "new", "new"}, 0, "WARN", 5, 4},
		{"one stored chunk", []string{"old"}, 0, "INFO", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := captureLog(t)
			model := &fakeModel{model: "old", noise: tc.noise}
			check := testCheck(storedBy(tc.stored...), model)
			require.NoError(t, check.start(t.Context()))
			require.False(t, check.pending)
			require.EqualValues(t, tc.checked, model.calls.Load())
			got := lines()
			require.Len(t, got, 1)
			require.Equal(t, tc.level, got[0].Level)
			require.Equal(t, tc.checked, got[0].Checked)
			require.Equal(t, tc.different, got[0].Different)
		})
	}
}

func TestEmbeddingCheckRefusesAnotherModel(t *testing.T) {
	lines := captureLog(t)
	model := &fakeModel{model: "new"}
	err := testCheck(storedBy(eight("old")...), model).start(t.Context())
	require.Regexp(t, `^startup: embedding model: the configured embedding model did not write the stored vectors: 5 of 5 sampled chunks differ \(highest similarity 0\.0\d, the same model gives about 1\)\. Configure the model that wrote them, or change the model with a reindex$`, err)
	require.EqualValues(t, 5, model.calls.Load())
	require.Empty(t, lines(), "the caller reports the refusal")
	grants := tracing.WithRedactIdentifiers(t.Context(), true)
	require.EqualError(t, fatalErrorForTelemetry(grants, fatalEmbeddingModel, err), err.Error(), "the text is the same in grants mode")
}

func TestEmbeddingResultText(t *testing.T) {
	for _, tc := range []struct {
		highest float64
		want    int
	}{{0.0249, 2}, {-0.003, 0}, {0.004, 0}, {0.449, 45}} {
		result := embeddingResult{checked: 5, different: 5, highest: tc.highest}
		require.EqualError(t, result.report(t.Context()), fmt.Sprintf(foreignText, tc.want))
	}
}

func TestEmbeddingResultLimits(t *testing.T) {
	for _, tc := range []struct {
		similarities []float64
		level        string
		different    int
	}{
		{[]float64{0.9, 1}, "INFO", 0},
		{[]float64{0.8999, 1}, "WARN", 0},
		{[]float64{0.5, 1}, "WARN", 0},
		{[]float64{0.4999, 1}, "WARN", 1},
	} {
		lines := captureLog(t)
		var result embeddingResult
		for _, similarity := range tc.similarities {
			result.add(similarity)
		}
		require.NoError(t, result.report(t.Context()))
		got := lines()
		require.Len(t, got, 1)
		require.Equal(t, tc.level, got[0].Level)
		require.Equal(t, tc.different, got[0].Different)
	}
}

func TestEmbeddingCheckMakesNoCalls(t *testing.T) {
	on := &config.Config{EmbeddingModelCheck: true}
	for _, tc := range []struct {
		name  string
		cfg   *config.Config
		store *memoryVectors
	}{
		{"empty store", on, storedBy()},
		{"offline mode", &config.Config{EmbeddingModelCheck: true, FakeMode: true}, storedBy(eight("old")...)},
		{"setting is false", &config.Config{}, storedBy(eight("old")...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := captureLog(t)
			model := &fakeModel{model: "new"}
			check := newEmbeddingCheck(tc.cfg, tc.store, nil, model)
			require.NoError(t, check.start(t.Context()))
			check.repeat(t.Context(), func(error) { t.Error("nothing to refuse") })()
			require.Zero(t, model.calls.Load())
			require.Empty(t, lines())
		})
	}
}

func TestEmbeddingCheckWithoutAnyComparableRecordWarnsOnce(t *testing.T) {
	unusable := storedBy()
	unusable.chunks["no text"] = domain.Chunk{DocumentID: "document", Embedding: []float32{1}}
	unusable.chunks["no vector"] = domain.Chunk{DocumentID: "document", Text: "text"}
	unusable.chunks["zero vector"] = domain.Chunk{DocumentID: "document", Text: "text", Embedding: []float32{0, 0}}
	unusable.chunks["of another application"] = domain.Chunk{Text: "text", Embedding: []float32{1, 1}}
	noListing := storedBy(eight("old")...)
	noListing.listErr = fmt.Errorf("%w: pod index", pcstore.ErrListingUnsupported)
	for name, store := range map[string]*memoryVectors{"no usable record": unusable, "no listing": noListing} {
		t.Run(name, func(t *testing.T) {
			lines := captureLog(t)
			model := &fakeModel{model: "new"}
			check := testCheck(store, model)
			require.NoError(t, check.start(t.Context()))
			require.False(t, check.pending)
			require.Zero(t, model.calls.Load())
			require.Equal(t, []string{"WARN"}, levels(lines()))
		})
	}
}

func TestEmbeddingCheckLeavesOutRefusedSamples(t *testing.T) {
	refused := domain.RefusedEmbeddingInput(errors.New("too long"))
	overloaded := domain.ModelFailed(errors.New("openai: HTTP status 500"))
	for _, failure := range []error{refused, domain.ErrEmbeddingModelLimit, overloaded} {
		lines := captureLog(t)
		model := &fakeModel{model: "old", fail: func(text string) error {
			if text == "text of chunk-0000" || text == "text of chunk-0003" {
				return failure
			}
			return nil
		}}
		require.NoError(t, testCheck(storedBy(slices.Repeat([]string{"old"}, 5)...), model).start(t.Context()))
		got := lines()
		require.Len(t, got, 1)
		require.Equal(t, "INFO", got[0].Level)
		require.Equal(t, 3, got[0].Checked)
		require.EqualValues(t, 5, model.calls.Load())
	}
}

func TestEmbeddingCheckDoesNotRefuseWithUnansweredSamples(t *testing.T) {
	refused := domain.RefusedEmbeddingInput(errors.New("too long"))
	for name, tc := range map[string]struct {
		stored         []string
		failure        error
		pending, stops bool
	}{
		"the others could fit":       {[]string{"new", "old", "old", "old", "old"}, domain.UpstreamThrottled(0), true, false},
		"the model server went away": {[]string{"new", "old", "old", "old", "old"}, llm.ErrConnectionFailed, true, false},
		"the first one fits":         {slices.Repeat([]string{"old"}, 5), domain.UpstreamThrottled(0), false, false},
		"the others are refused":     {slices.Repeat([]string{"new"}, 5), refused, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			lines := captureLog(t)
			model := &fakeModel{model: "old", fail: func(text string) error {
				if text == "text of chunk-0000" {
					return nil
				}
				return tc.failure
			}}
			check := testCheck(storedBy(tc.stored...), model)
			err := check.start(t.Context())
			require.Equal(t, tc.pending, check.pending)
			if tc.stops {
				require.ErrorContains(t, err, "1 of 1 sampled chunks differ")
				return
			}
			require.NoError(t, err)
			got := lines()
			require.Len(t, got, 1)
			if tc.pending {
				require.Equal(t, tc.failure.Error(), got[0].Error)
				model.fail = nil
				result, attemptErr := check.attempt(t.Context())
				require.NoError(t, attemptErr)
				require.Equal(t, 5, result.checked)
				require.NoError(t, result.report(t.Context()), "four of five fit")
			}
		})
	}
}

func TestEmbeddingCheckStopsAskingAModelThatCannotAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		err   error
		calls int64
	}{
		"rate limit":         {domain.UpstreamThrottled(0), 1},
		"timeout":            {domain.ErrUpstreamTimeout, 1},
		"no connection":      {fmt.Errorf("openai: %w", llm.ErrConnectionFailed), 1},
		"no credentials":     {domain.CredentialsUnavailable(errors.New("expired")), 1},
		"no permission":      {domain.ErrEmbeddingDenied, 1},
		"other length":       {fmt.Errorf("%w: got 768 dimensions, want 1024", embedder.ErrInvalidEmbedding), 1},
		"wrong key":          {domain.RejectedEmbedding(errors.New("openai: HTTP status 401")), 1},
		"Bedrock denied":     {domain.RejectedEmbedding(&smithy.GenericAPIError{Code: "AccessDeniedException"}), 1},
		"Bedrock too long":   {domain.RejectedEmbedding(&smithy.GenericAPIError{Code: "ValidationException"}), 5},
		"limit of the model": {domain.RejectedEmbedding(domain.ErrEmbeddingModelLimit), 5},
		"every text failed":  {domain.RefusedEmbeddingInput(errors.New("too long")), 5},
	} {
		t.Run(name, func(t *testing.T) {
			lines := captureLog(t)
			model := &fakeModel{fail: func(string) error { return tc.err }}
			check := testCheck(storedBy(eight("old")...), model)
			require.NoError(t, check.start(t.Context()))
			require.True(t, check.pending)
			require.Equal(t, tc.calls, model.calls.Load())
			got := lines()
			require.Equal(t, []string{"WARN"}, levels(got))
			require.Equal(t, tc.err.Error(), got[0].Error)
		})
	}
}

func TestEmbeddingCheckWarningIsSafeInGrantsMode(t *testing.T) {
	lines := captureLog(t)
	model := &fakeModel{fail: func(string) error { return errors.New("model-canary at host-canary") }}
	require.NoError(t, testCheck(storedBy("old"), model).start(tracing.WithRedactIdentifiers(t.Context(), true)))
	require.Equal(t, "operation failed", lines()[0].Error)
}

func TestEmbeddingCheckEndsAtItsTimeLimit(t *testing.T) {
	lines := captureLog(t)
	check := testCheck(storedBy(eight("old")...), waitingModel{})
	check.timeout = 50 * time.Millisecond
	began := time.Now()
	require.NoError(t, check.start(t.Context()))
	require.Less(t, time.Since(began), 5*time.Second)
	require.True(t, check.pending)
	require.Equal(t, context.DeadlineExceeded.Error(), lines()[0].Error)
}

type waitingModel struct{}

func (waitingModel) Embed(ctx context.Context, _ string) ([]float32, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// waitForAttempts lets the first failing attempts of a running server pass.
func waitForAttempts(t *testing.T, model *fakeModel, calls int64) {
	t.Helper()
	require.Eventually(t, func() bool { return model.calls.Load() >= calls }, 10*time.Second, time.Millisecond)
}

func TestEmbeddingCheckRepeatsUntilTheModelAnswers(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		levels      []string
		refused     bool
	}{
		{"the right model", "old", []string{"WARN", "INFO"}, false},
		{"a wrong model", "new", []string{"WARN", "ERROR"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := captureLog(t)
			var up atomic.Bool
			model := &fakeModel{model: tc.model, fail: func(string) error {
				if up.Load() {
					return nil
				}
				return domain.UpstreamThrottled(0)
			}}
			store := storedBy(eight("old")...)
			check := testCheck(store, model)
			require.NoError(t, check.start(t.Context()))
			// The running server writes vectors of its model before the next attempt.
			for i := range 20 {
				store.put(fmt.Sprintf("chunk-0000-%d", i), tc.model)
			}
			refusals := make(chan error, 2)
			stop := check.repeat(t.Context(), func(err error) { refusals <- err })
			defer stop()
			waitForAttempts(t, model, 4)
			require.Equal(t, []string{"WARN"}, levels(lines()), "a failed repetition is silent")
			up.Store(true)
			require.Eventually(t, func() bool { return len(lines()) == 2 }, 10*time.Second, time.Millisecond)
			stop()
			require.Equal(t, tc.levels, levels(lines()))
			if tc.refused {
				require.Len(t, refusals, 1)
				require.Regexp(t, "^startup: embedding model: .*: 5 of 5 sampled chunks differ", <-refusals, "only the vectors of the first attempt count")
			}
			require.Empty(t, refusals)
			calls := model.calls.Load()
			time.Sleep(5 * check.interval)
			require.Equal(t, calls, model.calls.Load(), "a result ends the repetition")
		})
	}
}

func TestEmbeddingCheckRepetitionStopsWithTheServer(t *testing.T) {
	captureLog(t)
	model := &fakeModel{fail: func(string) error { return domain.UpstreamThrottled(0) }}
	check := testCheck(storedBy("old"), model)
	require.NoError(t, check.start(t.Context()))
	stop := check.repeat(t.Context(), func(error) { t.Error("a stopped check must not refuse") })
	waitForAttempts(t, model, 2)
	stop()
	calls := model.calls.Load()
	time.Sleep(5 * check.interval)
	require.Equal(t, calls, model.calls.Load())
}

func TestEmbeddingCheckDoesNotRefuseWhileTheServerStops(t *testing.T) {
	lines := captureLog(t)
	ctx, stopServer := context.WithCancel(t.Context())
	model := &fakeModel{model: "new"}
	model.fail = func(string) error {
		if model.calls.Load() == 1 {
			return domain.UpstreamThrottled(0)
		}
		stopServer()
		return nil
	}
	check := testCheck(storedBy(eight("old")...), model)
	require.NoError(t, check.start(ctx))
	stop := check.repeat(ctx, func(error) { t.Error("the server was asked to stop, which is no failure") })
	waitForAttempts(t, model, 6)
	stop()
	require.Equal(t, []string{"WARN"}, levels(lines()))
}

func TestEmbeddingCheckTakesNewSamplesWhenTheFirstAreDeleted(t *testing.T) {
	captureLog(t)
	var up atomic.Bool
	model := &fakeModel{model: "old", fail: func(string) error {
		if up.Load() {
			return nil
		}
		return domain.UpstreamThrottled(0)
	}}
	store := storedBy("old")
	check := testCheck(store, model)
	require.NoError(t, check.start(t.Context()))
	delete(store.chunks, "chunk-0000")
	store.put("later", "old")
	up.Store(true)
	result, err := check.attempt(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, result.checked)
	delete(store.chunks, "later")
	_, err = check.attempt(t.Context())
	require.ErrorIs(t, err, errNoStoredVectors)
}

func TestEmbeddingCheckRepeatsAfterAStoreError(t *testing.T) {
	captureLog(t)
	for _, set := range []func(*memoryVectors, error){
		func(s *memoryVectors, err error) { s.listErr = err },
		func(s *memoryVectors, err error) { s.fetchErr = err },
	} {
		store := storedBy(eight("old")...)
		set(store, errors.New("connection reset"))
		check := testCheck(store, &fakeModel{model: "old"})
		require.NoError(t, check.start(t.Context()))
		require.True(t, check.pending)
		set(store, nil)
		result, err := check.attempt(t.Context())
		require.NoError(t, err)
		require.Equal(t, 5, result.checked)
	}
}

func TestEmbeddingCheckSpreadsItsSamples(t *testing.T) {
	store := storedBy(slices.Repeat([]string{"old"}, 100)...)
	check := testCheck(store, &fakeModel{model: "old"})
	_, err := check.samples(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"chunk-0000", "chunk-0020", "chunk-0040", "chunk-0060", "chunk-0080"}, check.sampled)
	require.Equal(t, 1, store.lists)

	store.page = 2
	check = testCheck(store, &fakeModel{model: "old"})
	_, err = check.samples(t.Context())
	require.NoError(t, err)
	require.Len(t, check.sampled, embeddingSamples, "short pages are joined")
}

// podIndex cannot list its keys, like a Pinecone index that is not serverless.
type podIndex struct{ *pcstore.MemoryIndex }

func (podIndex) ListVectors(context.Context, *pinecone.ListVectorsRequest) (*pinecone.ListVectorsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "not supported")
}

func TestEmbeddingCheckWithPinecone(t *testing.T) {
	cfg := &config.Config{EmbeddingDimensions: testDimensions, PineconeUpsertBatchSize: 100, PineconeTimeout: 5 * time.Second, PineconeMaxAttempts: 1}
	index := pcstore.NewMemoryIndex(testDimensions)
	var chunks []domain.Chunk
	for i := range 8 {
		id := fmt.Sprintf("chunk-%d", i)
		chunks = append(chunks, domain.Chunk{ID: domain.ChunkID(id), DocumentID: "document", Index: i, Text: "text of " + id, Embedding: modelVector("old", "text of "+id, 0), Metadata: map[string]any{}})
	}
	require.NoError(t, pcstore.NewClientForIndex(index, cfg, "host").Upsert(t.Context(), "", chunks))
	for _, tc := range []struct {
		name, model string
		index       pcstore.IndexConn
		calls       int64
		levels      []string
		refused     bool
	}{
		{"same model", "old", index, 5, []string{"INFO"}, false},
		{"foreign model", "new", index, 5, []string{}, true},
		{"no listing", "new", podIndex{index}, 0, []string{"WARN"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := captureLog(t)
			model := &fakeModel{model: tc.model}
			check := testCheck(pcstore.NewClientForIndex(tc.index, cfg, "host"), model)
			err := check.start(t.Context())
			if tc.refused {
				require.ErrorContains(t, err, "5 of 5 sampled chunks differ")
			} else {
				require.NoError(t, err)
			}
			require.False(t, check.pending)
			require.Equal(t, tc.calls, model.calls.Load())
			require.Equal(t, tc.levels, levels(lines()))
		})
	}
}
