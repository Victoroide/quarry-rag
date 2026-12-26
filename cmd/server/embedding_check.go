package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/aws/smithy-go"
)

const (
	// embeddingSamples is the number of stored chunks that a check embeds again.
	embeddingSamples = 5
	// embeddingSampleKeys is the number of keys from which the samples are taken.
	// Pinecone lists the chunks of a document one after another, so its first few
	// keys would all belong to one document.
	embeddingSampleKeys = 1000
	// embeddingCheckTimeout bounds one attempt, and with it the delay of the start.
	embeddingCheckTimeout = 10 * time.Second
)

// embeddingCheckInterval is the time between two attempts of a running server.
var embeddingCheckInterval = 30 * time.Second

var (
	errNoStoredVectors = errors.New("the vector store is empty")
	errNoUsableSample  = errors.New("no listed vector has both a text and a value to compare")
)

// storedVectors reads stored chunks with their text and their vector.
type storedVectors interface {
	ListIDs(ctx context.Context, after string, limit int) (ids []string, next string, err error)
	Fetch(ctx context.Context, ids []string) (map[string]domain.Chunk, error)
}

// embeddedNames reads the names that the vectors of documents hold beside the text of their chunks.
type embeddedNames interface {
	EmbeddedNames(ctx context.Context, ids []domain.DocumentID) (map[domain.DocumentID]string, error)
}

// sheetLineChunks finds the chunk with the sheet and the titles for each chunk with rows whose
// vector holds them too.
type sheetLineChunks interface {
	SheetLineChunks(ctx context.Context, ids []string) (map[string]string, error)
}

// embeddingCheck embeds a few stored chunks again. The similarity to the stored
// vectors tells whether the configured model wrote them, whatever its name is.
type embeddingCheck struct {
	store storedVectors
	// names is nil where no vector can hold a name.
	names    embeddedNames
	embedder domain.EmbeddingProvider
	timeout  time.Duration
	interval time.Duration
	// sampled keeps the keys of the first attempt, so that vectors written since
	// then do not take part in a later one.
	sampled []string
	// pending is set while an attempt has to follow.
	pending bool
}

// newEmbeddingCheck returns nil when there is nothing to check: the setting turns
// the check off, or offline mode keeps the vectors in memory. Names need vectors in
// PostgreSQL and do not go with grants, so names is only asked there.
func newEmbeddingCheck(cfg *config.Config, store storedVectors, names embeddedNames, emb domain.EmbeddingProvider) *embeddingCheck {
	if !cfg.EmbeddingModelCheck || cfg.FakeMode {
		return nil
	}
	if cfg.VectorStore != "postgres" || cfg.AuthzMode == config.AuthzModeGrants {
		names = nil
	}
	return &embeddingCheck{store: store, names: names, embedder: emb, timeout: embeddingCheckTimeout, interval: embeddingCheckInterval}
}

// start makes the first attempt. An error means that another model wrote the
// stored vectors. Every other result lets the server start.
func (c *embeddingCheck) start(ctx context.Context) error {
	if c == nil {
		return nil
	}
	result, err := c.attempt(ctx)
	if again, refused := c.conclude(ctx, result, err); !again {
		return refused
	}
	c.pending = true
	slog.WarnContext(ctx, "the embedding model is not compared with the stored vectors yet; the server starts and tries again",
		"retry_interval", c.interval.String(), "error", tracing.ErrorForTelemetry(ctx, err))
	return nil
}

// repeat tries again in the background until there is a result, and calls refuse
// when another model wrote the stored vectors. The returned function ends the
// attempts and waits for the last one, so it must run before the store closes.
func (c *embeddingCheck) repeat(ctx context.Context, refuse func(error)) (stop func()) {
	if c == nil || !c.pending {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() {
		ticker := time.NewTicker(c.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			result, err := c.attempt(ctx)
			if ctx.Err() != nil {
				return
			}
			again, refused := c.conclude(ctx, result, err)
			if refused != nil {
				slog.ErrorContext(ctx, "the server stops: another embedding model wrote the stored vectors")
				refuse(refused)
			}
			if !again {
				return
			}
			slog.DebugContext(ctx, "the embedding model is still not compared with the stored vectors", "error", tracing.ErrorForTelemetry(ctx, err))
		}
	})
	return func() {
		cancel()
		running.Wait()
	}
}

// conclude logs the result of an attempt and tells whether another attempt can
// bring one, or returns the error that must stop the server.
func (c *embeddingCheck) conclude(ctx context.Context, result embeddingResult, err error) (again bool, refused error) {
	switch {
	case err == nil:
		return false, result.report(ctx)
	case errors.Is(err, errNoStoredVectors):
		return false, nil
	case errors.Is(err, errNoUsableSample), errors.Is(err, pcstore.ErrListingUnsupported):
		slog.WarnContext(ctx, "the embedding model cannot be compared with the stored vectors", "error", tracing.ErrorForTelemetry(ctx, err))
		return false, nil
	}
	return true, nil
}

// attempt compares the samples within the time limit. Its error says why there is
// no result.
func (c *embeddingCheck) attempt(ctx context.Context) (embeddingResult, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	chunks, err := c.samples(ctx)
	if err != nil {
		return embeddingResult{}, err
	}
	names, err := c.namesOf(ctx, chunks)
	denied := errors.Is(err, pgstore.ErrEmbeddedNameDenied)
	if err != nil && !denied {
		return embeddingResult{}, err
	}
	for i := range chunks {
		chunks[i].Text = domain.EmbeddingInput(names[chunks[i].DocumentID], chunks[i].Text)
	}
	result, err := c.compare(ctx, chunks)
	result.namesUnknown = denied
	return result, err
}

// namesOf returns the names in the vectors of chunks.
func (c *embeddingCheck) namesOf(ctx context.Context, chunks []domain.Chunk) (map[domain.DocumentID]string, error) {
	if c.names == nil {
		return nil, nil
	}
	ids := make([]domain.DocumentID, len(chunks))
	for i, chunk := range chunks {
		ids[i] = chunk.DocumentID
	}
	return c.names.EmbeddedNames(ctx, ids)
}

// samples returns the chunks of the first attempt that still exist, or new ones.
func (c *embeddingCheck) samples(ctx context.Context) ([]domain.Chunk, error) {
	if chunks, err := c.fetch(ctx, c.sampled); err != nil || len(chunks) > 0 {
		return chunks, err
	}
	var keys []string
	for after := ""; ; {
		page, next, listErr := c.store.ListIDs(ctx, after, embeddingSampleKeys)
		if listErr != nil {
			return nil, listErr
		}
		keys = append(keys, page...)
		if next == "" || len(keys) >= embeddingSamples {
			break
		}
		after = next
	}
	if len(keys) == 0 {
		return nil, errNoStoredVectors
	}
	count := min(embeddingSamples, len(keys))
	c.sampled = make([]string, count)
	for i := range c.sampled {
		c.sampled[i] = keys[i*len(keys)/count]
	}
	if err := c.leaveOutLines(ctx); err != nil {
		return nil, err
	}
	chunks, err := c.fetch(ctx, c.sampled)
	if err == nil && len(chunks) == 0 {
		err = errNoUsableSample
	}
	return chunks, err
}

// leaveOutLines samples the sheet and the titles of a workbook in place of its rows, because the
// vector of the rows also holds their line. Where the store does not tell, the rows are compared
// as they are: the line alone leaves a similarity of at least 0.95.
func (c *embeddingCheck) leaveOutLines(ctx context.Context) error {
	store, ok := c.names.(sheetLineChunks)
	if !ok {
		return nil
	}
	lines, err := store.SheetLineChunks(ctx, c.sampled)
	if err != nil {
		return err
	}
	for i, key := range c.sampled {
		c.sampled[i] = cmp.Or(lines[key], key)
	}
	slices.Sort(c.sampled)
	c.sampled = slices.Compact(c.sampled)
	return nil
}

// fetch returns the chunks of keys that have a text and a vector to compare. A
// record without a document is not from this server: a Pinecone index can also hold
// the vectors of another application.
func (c *embeddingCheck) fetch(ctx context.Context, keys []string) ([]domain.Chunk, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	stored, err := c.store.Fetch(ctx, keys)
	if err != nil {
		return nil, err
	}
	var chunks []domain.Chunk
	for _, key := range keys {
		chunk := stored[key]
		if _, usable := domain.CosineSimilarity(chunk.Embedding, chunk.Embedding); usable && chunk.Text != "" && chunk.DocumentID != "" {
			chunks = append(chunks, chunk)
		}
	}
	return chunks, nil
}

// compare embeds the texts of the chunks again. One that the model refuses is left out. Without
// any vector the error is that of the first request. A sample that got no answer,
// for example at a rate limit, could still fit, so only another attempt can tell
// that all of them differ.
func (c *embeddingCheck) compare(ctx context.Context, chunks []domain.Chunk) (embeddingResult, error) {
	var result embeddingResult
	var firstErr error
	// The first vector shows that the model answers. Until then there is one
	// request at a time, so that a server that is away or at its limit gets one.
	for result.checked == 0 && len(chunks) > 0 {
		similarity, err := c.similarity(ctx, chunks[0])
		chunks = chunks[1:]
		if err == nil {
			result.add(similarity)
			continue
		}
		firstErr = cmp.Or(firstErr, err)
		if ctx.Err() != nil || failsForEveryText(err) {
			break
		}
	}
	if result.checked == 0 {
		return result, firstErr
	}
	var mu sync.Mutex
	var unanswered error
	var requests sync.WaitGroup
	for _, chunk := range chunks {
		requests.Go(func() {
			similarity, err := c.similarity(ctx, chunk)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if ctx.Err() != nil || failsForEveryText(err) {
					unanswered = cmp.Or(unanswered, err)
				}
				slog.DebugContext(ctx, "a stored chunk is left out of the check of the embedding model", "error", tracing.ErrorForTelemetry(ctx, err))
				return
			}
			result.add(similarity)
		})
	}
	requests.Wait()
	if unanswered != nil && result.different == result.checked {
		return result, unanswered
	}
	return result, nil
}

func (c *embeddingCheck) similarity(ctx context.Context, chunk domain.Chunk) (float64, error) {
	vector, err := c.embedder.Embed(ctx, chunk.Text)
	if err != nil {
		return 0, err
	}
	similarity, ok := domain.CosineSimilarity(vector, chunk.Embedding)
	if !ok {
		return 0, fmt.Errorf("%w: it cannot be compared with the stored vector", embedder.ErrInvalidEmbedding)
	}
	return similarity, nil
}

// failsForEveryText reports whether err does not depend on the text, so that a
// request with another chunk would fail in the same way.
func failsForEveryText(err error) bool {
	for _, target := range []error{
		domain.ErrUpstreamThrottled, domain.ErrUpstreamTimeout, domain.ErrCredentialsUnavailable,
		domain.ErrEmbeddingDenied, llm.ErrConnectionFailed, embedder.ErrInvalidEmbedding,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return errors.Is(err, domain.ErrEmbeddingRejected) && !refusesText(err)
}

// refusesText reports whether the provider did not accept the text of a request. It
// can also reject the key, the permission or the name of the model.
func refusesText(err error) bool {
	if errors.Is(err, domain.ErrEmbeddingInputRefused) || errors.Is(err, domain.ErrEmbeddingModelLimit) {
		return true
	}
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "ValidationException"
}

// embeddingResult sums up the similarities of the samples that were compared.
type embeddingResult struct {
	checked, different int
	lowest, highest    float64
	// namesUnknown is set when the login may not read which names the vectors hold.
	namesUnknown bool
}

func (r *embeddingResult) add(similarity float64) {
	if r.checked == 0 {
		r.lowest, r.highest = similarity, similarity
	}
	r.checked++
	r.lowest, r.highest = min(r.lowest, similarity), max(r.highest, similarity)
	if similarity < domain.OtherModelSimilarity {
		r.different++
	}
}

// verdict is what the samples say about the embedding model.
type verdict uint8

const (
	// verdictMatches: every sample is as similar as the same model would give.
	verdictMatches verdict = iota
	// verdictVersion: the samples are close, but not as close as the same model gives.
	verdictVersion
	// verdictMixed: some samples differ and some do not.
	verdictMixed
	// verdictOther: no sample fits the configured model.
	verdictOther
	// verdictUnknown: some samples differ or all a little, perhaps only because of names that the login may not read.
	verdictUnknown
)

// assess tells the verdict and the sentence that goes with it. The sentences name no
// document, no text and no model, so they are safe in grants mode.
func (r embeddingResult) assess() (kind verdict, text string) {
	switch {
	case r.different == r.checked:
		text = fmt.Sprintf("the configured embedding model did not write the stored vectors: %d of %d sampled chunks differ (highest similarity %.2f, the same model gives about 1). Configure the model that wrote them, or change the model with a reindex",
			r.different, r.checked, hundredths(r.highest))
		if r.namesUnknown {
			// Names alone hardly make every sample differ, so a wrong model stays refused.
			text += ". Less likely, the vectors hold the names of their documents, which the login may not read; allow it with GRANT SELECT (embedded_name) ON documents"
		}
		return verdictOther, text
	case r.namesUnknown && r.lowest < domain.SameModelSimilarity:
		return verdictUnknown, "the embedding model cannot be compared well with the stored vectors: some differ from the text alone. They hold the names of their documents, or another model or version wrote them; the login may not read which. Allow it with GRANT SELECT (embedded_name) ON documents"
	case r.different > 0:
		return verdictMixed, "vectors of two embedding models are mixed in the vector store; a reindex with one model corrects the search"
	case r.lowest < domain.SameModelSimilarity:
		return verdictVersion, "the stored vectors come from another version of the embedding model or from a strong quantization"
	}
	return verdictMatches, "the embedding model matches the stored vectors"
}

// report logs the result, or returns an error when no sample fits the model.
func (r embeddingResult) report(ctx context.Context) error {
	attrs := []any{"checked", r.checked, "different", r.different, "lowest_similarity", hundredths(r.lowest)}
	kind, text := r.assess()
	switch kind {
	case verdictOther:
		return fmt.Errorf("startup: embedding model: %w", &config.Error{Safe: text, Full: text})
	case verdictMixed, verdictVersion, verdictUnknown:
		slog.WarnContext(ctx, text, attrs...)
	default:
		slog.InfoContext(ctx, text, attrs...)
	}
	return nil
}

// hundredths rounds to two decimals, without a sign for zero.
func hundredths(value float64) float64 { return math.Round(value*100)/100 + 0 }
