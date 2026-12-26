package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
)

// fakeCorpus keeps documents in the order of their IDs.
type fakeCorpus struct {
	ids       []string
	docs      map[string]*pgstore.StoredDocument
	exchanged []string
	marked    []string
	refuse    map[string]bool
	// lost is a chunk text without a vector.
	lost string
	open func() error
	live int64
	dead int64
}

func (c *fakeCorpus) RecutDocumentIDs(_ context.Context, collection *string, outdated bool, after string, limit int) ([]string, error) {
	var ids []string
	for _, id := range c.ids {
		if (!outdated || c.docs[id].Outdated) && id > after && len(ids) < limit && (collection == nil || c.docs[id].Collection == *collection) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (c *fakeCorpus) CountUnfinishedDocuments(ctx context.Context, _ *string) (int, error) {
	return 2, ctx.Err()
}

func (c *fakeCorpus) LoadStoredDocument(_ context.Context, id string) (*pgstore.StoredDocument, error) {
	return c.docs[id], nil
}

func (c *fakeCorpus) StoredVectors(_ context.Context, id domain.DocumentID, positions []int) (map[int]domain.Chunk, error) {
	vectors := map[int]domain.Chunk{}
	for _, position := range positions {
		if chunk := c.docs[string(id)].Chunks[position]; chunk.Text != c.lost {
			if chunk.Embedding == nil {
				chunk.Embedding = []float32{9}
			}
			vectors[position] = domain.Chunk{Index: position, Text: chunk.Text, Embedding: chunk.Embedding}
		}
	}
	return vectors, nil
}

func (c *fakeCorpus) ExchangeChunks(_ context.Context, doc *pgstore.StoredDocument, name string, chunks []domain.Chunk) (bool, error) {
	for _, ch := range chunks {
		if len(ch.Embedding) == 0 {
			return false, fmt.Errorf("chunk %d has no vector", ch.Index)
		}
	}
	if c.refuse[string(doc.ID)] {
		return false, nil
	}
	c.exchanged = append(c.exchanged, string(doc.ID))
	doc.Chunks, doc.EmbeddedName = chunks, name
	doc.Outdated = doc.TextOutdated
	return true, nil
}

func (c *fakeCorpus) MarkCurrent(_ context.Context, doc *pgstore.StoredDocument) (bool, error) {
	if c.open != nil {
		if err := c.open(); err != nil {
			return false, err
		}
	}
	if c.refuse[string(doc.ID)] {
		return false, nil
	}
	c.marked = append(c.marked, string(doc.ID))
	doc.Outdated = false
	return true, nil
}

func (c *fakeCorpus) WritersOpen(context.Context) error {
	if c.open != nil {
		return c.open()
	}
	return nil
}

func (c *fakeCorpus) VectorRows(context.Context) (live, dead int64, err error) {
	return c.live, c.dead, nil
}

type embedderFunc func(context.Context, string) ([]float32, error)

func (f embedderFunc) Embed(ctx context.Context, text string) ([]float32, error) { return f(ctx, text) }

func documentID(n int) string { return fmt.Sprintf("10000000-0000-4000-8000-%012d", n) }

// article is a text of the given number of sentences, of ten tokens or more each.
func article(name string, sentences int) string {
	var b strings.Builder
	for i := range sentences {
		fmt.Fprintf(&b, "Sentence %d of the article about %s has a few more words. ", i, name)
	}
	return b.String()
}

// newCorpus stores each text with the chunks of size 40.
func newCorpus(texts ...string) *fakeCorpus {
	c := &fakeCorpus{docs: map[string]*pgstore.StoredDocument{}, refuse: map[string]bool{}, live: 100}
	for i, text := range texts {
		id := documentID(i + 1)
		c.ids = append(c.ids, id)
		c.docs[id] = &pgstore.StoredDocument{ID: domain.DocumentID(id), Text: text, Chunks: chunker.NewChunker(40, 0).Chunk(domain.DocumentID(id), text)}
	}
	return c
}

func cutter(size int) pipeline.Stage {
	return pipeline.NewConfiguredChunkStage(&config.Config{ChunkTokenSize: size})
}

func applied(calls int) options {
	return options{Apply: true, MaxDocuments: 1000, MaxEmbedCalls: calls}
}

func newRecutter(c corpus, size int, opts options, embed embedderFunc) *recutter {
	r := &recutter{corpus: c, cut: cutter(size), opts: opts}
	r.report.Applied, r.report.Settings.Size, r.report.Generation = opts.Apply, size, domain.LegacyGeneration
	if opts.Apply && opts.MaxEmbedCalls > 0 {
		if embed == nil {
			embed = func(context.Context, string) ([]float32, error) { return []float32{1}, nil }
		}
		r.meter = &meteredEmbedder{provider: embed, limit: int64(opts.MaxEmbedCalls)}
		r.embed = pipeline.NewEmbedStage(r.meter, 2)
	}
	return r
}

func chunksOf(c *fakeCorpus, size int) (chunks int) {
	for _, doc := range c.docs {
		chunks += len(chunker.NewChunker(size, 0).Chunk(doc.ID, doc.Text))
	}
	return chunks
}

func TestDryRunNamesTheCostAndWritesNothing(t *testing.T) {
	c := newCorpus(article("a", 40), "One sentence.", article("b", 20))
	want := chunksOf(c, 80) - 1
	r := newRecutter(c, 80, options{MaxDocuments: 1000}, nil)
	require.NoError(t, r.run(t.Context()))
	require.Empty(t, c.exchanged)
	rep := r.report
	require.Equal(t, []int{3, 1, 2, want}, []int{rep.Scanned, rep.Equal, rep.Cut, rep.ChunksAfter})
	require.EqualValues(t, want, rep.EmbeddingCalls)
	require.Positive(t, rep.EstimatedTokens)
	require.Equal(t, 2, rep.NotCompleted)
	require.False(t, rep.Complete, "two documents are left")
	require.Contains(t, rep.NextStep, fmt.Sprintf("-max-embed-calls with at least %d", want))
}

func TestSecondRunFindsNothingToDo(t *testing.T) {
	c := newCorpus(article("a", 40), article("b", 20))
	first := newRecutter(c, 80, applied(1000), nil)
	require.NoError(t, first.run(t.Context()))
	require.True(t, first.report.Complete)
	require.Empty(t, first.report.NextAfter)
	require.Len(t, c.exchanged, 2)

	for _, opts := range []options{applied(1000), {MaxDocuments: 1000}} {
		again := newRecutter(c, 80, opts, nil)
		require.NoError(t, again.run(t.Context()))
		require.Equal(t, 2, again.report.Equal)
		require.Zero(t, again.report.EmbeddingCalls)
		require.True(t, again.report.Complete)
		require.Empty(t, again.report.NextStep)
	}
	require.Len(t, c.exchanged, 2)
}

func TestStoppedRunsCostAsMuchAsOne(t *testing.T) {
	texts := []string{article("a", 30), article("b", 30), article("c", 30), article("d", 30)}
	whole := newRecutter(newCorpus(texts...), 80, applied(1000), nil)
	require.NoError(t, whole.run(t.Context()))
	perDocument := int(whole.report.EmbeddingCalls) / len(texts)

	c, calls, after := newCorpus(texts...), int64(0), ""
	for n := range 2 {
		opts := applied(2*perDocument + 1)
		opts.After = after
		r := newRecutter(c, 80, opts, nil)
		require.NoError(t, r.run(t.Context()))
		calls += r.report.EmbeddingCalls
		if after = r.report.NextAfter; n == 0 {
			require.Equal(t, stoppedCalls, r.report.Stopped)
			require.Equal(t, documentID(2), after)
			require.Contains(t, r.report.NextStep, "-after "+after)
		} else {
			require.Empty(t, r.report.Stopped)
		}
		require.False(t, r.report.Complete, "a continued run has not seen the documents before it")
	}
	require.Equal(t, whole.report.EmbeddingCalls, calls)
	require.Len(t, c.exchanged, len(texts))
}

func TestDocumentAboveTheWholeLimitIsAnError(t *testing.T) {
	for _, calls := range []int{0, 2} {
		c := newCorpus(article("a", 60))
		r := newRecutter(c, 80, applied(calls), nil)
		require.ErrorContains(t, r.run(t.Context()), "alone needs")
		require.Zero(t, r.report.EmbeddingCalls)
		require.Empty(t, c.exchanged)
	}
}

func TestLimitIsExact(t *testing.T) {
	needed := chunksOf(newCorpus(article("a", 40)), 80)
	for missing := range 2 {
		c := newCorpus(article("a", 40))
		r := newRecutter(c, 80, applied(needed-missing), nil)
		require.Equal(t, missing == 1, r.run(t.Context()) != nil)
		require.Len(t, c.exchanged, 1-missing)
	}
}

// TestLimitHoldsAtARateLimit refuses every second request. The repeated ones count too, so the limit ends the
// document that it would have covered otherwise.
func TestLimitHoldsAtARateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCorpus(article("a", 40))
		limit := chunksOf(c, 80)
		var sent atomic.Int64
		r := newRecutter(c, 80, applied(limit), func(context.Context, string) ([]float32, error) {
			if sent.Add(1)%2 == 0 {
				return nil, domain.UpstreamThrottled(0)
			}
			return []float32{1}, nil
		})
		require.NoError(t, r.run(t.Context()))
		require.Equal(t, stoppedCalls, r.report.Stopped)
		require.EqualValues(t, limit, sent.Load())
		require.EqualValues(t, limit, r.report.EmbeddingCalls)
		require.Empty(t, c.exchanged)
	})
}

func TestDocumentLimit(t *testing.T) {
	c := newCorpus(article("a", 20), article("b", 20))
	for limit, want := range map[int]report{1: {Stopped: stoppedDocuments, NextAfter: documentID(1)}, 2: {Complete: false}} {
		r := newRecutter(c, 80, options{MaxDocuments: limit}, nil)
		require.NoError(t, r.run(t.Context()))
		require.Equal(t, limit, r.report.Scanned)
		require.Equal(t, want.Stopped, r.report.Stopped)
		require.Equal(t, want.NextAfter, r.report.NextAfter)
	}
}

func TestKnownTextsKeepTheirVectors(t *testing.T) {
	c := newCorpus(article("a", 40))
	doc := c.docs[documentID(1)]
	doc.Chunks[2].Text = "made by an older rule"
	r := newRecutter(c, 40, applied(1), nil)
	require.NoError(t, r.run(t.Context()))
	require.EqualValues(t, 1, r.report.EmbeddingCalls)
	require.Equal(t, len(doc.Chunks)-1, r.report.Reused)
	for i, ch := range doc.Chunks {
		require.Equal(t, i == 2, ch.Embedding[0] == 1, "chunk %d", i)
	}
}

// A new vector comes from the text alone, so a document gets no vectors of both kinds.
func TestVectorsWithANameAreNotKept(t *testing.T) {
	c := newCorpus(article("a", 40))
	doc := c.docs[documentID(1)]
	doc.EmbeddedName = "pump-7"
	doc.Chunks[2].Text = "made by an older rule"
	calls := len(doc.Chunks)
	unnamed := applied(calls)
	unnamed.Context = config.EmbeddingContextNone
	for _, opts := range []options{{MaxDocuments: 1000}, unnamed} {
		r := newRecutter(c, 40, opts, nil)
		require.NoError(t, r.run(t.Context()))
		require.EqualValues(t, calls, r.report.EmbeddingCalls)
		require.Zero(t, r.report.Reused)
	}
	require.Empty(t, doc.EmbeddedName)
	for i, ch := range doc.Chunks {
		require.Equal(t, []float32{1}, ch.Embedding, "chunk %d", i)
	}
}

func TestKnownTextWithoutAVectorIsEmbedded(t *testing.T) {
	c := newCorpus(article("a", 40))
	doc := c.docs[documentID(1)]
	doc.Chunks[2].Text = "made by an older rule"
	preview := newRecutter(c, 40, options{MaxDocuments: 1000}, nil)
	require.NoError(t, preview.run(t.Context()))
	require.EqualValues(t, 1, preview.report.EmbeddingCalls)
	require.Equal(t, len(doc.Chunks)-1, preview.report.Reused)
	c.lost = doc.Chunks[0].Text
	r := newRecutter(c, 40, applied(2), nil)
	require.NoError(t, r.run(t.Context()))
	require.EqualValues(t, 2, r.report.EmbeddingCalls)
	require.Len(t, c.exchanged, 1)
}

// TestAnotherModelWritesNothing runs the command with a model that did not make the stored vectors.
func TestAnotherModelWritesNothing(t *testing.T) {
	texts := []string{article("a", 20), article("b", 20)}
	needed := chunksOf(newCorpus(texts...), 80)
	preview := newRecutter(newCorpus(texts...), 80, options{MaxDocuments: 1000}, nil)
	preview.compareModel = true
	require.NoError(t, preview.run(t.Context()))
	require.EqualValues(t, needed+1, preview.report.EmbeddingCalls)
	for _, value := range []float32{-1, 1} {
		c := newCorpus(texts...)
		r := newRecutter(c, 80, applied(needed+1), func(context.Context, string) ([]float32, error) { return []float32{value}, nil })
		r.compareModel = true
		err := r.run(t.Context())
		if value < 0 {
			require.ErrorContains(t, err, "another embedding model wrote the stored vectors")
			require.EqualValues(t, 1, r.report.EmbeddingCalls)
			require.Empty(t, c.exchanged)
			continue
		}
		require.NoError(t, err)
		require.EqualValues(t, needed+1, r.report.EmbeddingCalls, "one request for the whole run")
		require.Len(t, c.exchanged, 2)
	}
}

// TestValidationFailureIsAboutTheTextOnceTheModelAnswered lists a document whose text Bedrock refuses. Without the
// comparison, the same answer can mean a wrong model name, so it ends the run and names the document.
func TestValidationFailureIsAboutTheTextOnceTheModelAnswered(t *testing.T) {
	for _, compare := range []bool{true, false} {
		c := newCorpus(article("a", 20), article("long", 20), article("c", 20))
		r := newRecutter(c, 80, applied(1000), func(_ context.Context, text string) ([]float32, error) {
			if strings.Contains(text, "long") {
				return nil, domain.RejectedEmbedding(&smithy.GenericAPIError{Code: "ValidationException", Message: "Too many input tokens."})
			}
			return []float32{1}, nil
		})
		r.compareModel = compare
		err := r.run(t.Context())
		if !compare {
			require.ErrorContains(t, err, documentID(2))
			continue
		}
		require.NoError(t, err)
		require.Equal(t, []string{documentID(1), documentID(3)}, c.exchanged)
		require.Equal(t, documentID(2), r.report.Failed[0].ID)
	}
}

func TestFreezeStopsBeforeTheFirstCall(t *testing.T) {
	c := newCorpus(article("a", 20), article("b", 20))
	opened := 0
	c.open = func() error {
		opened++
		if opened > 1 {
			return domain.ErrWritersFrozen
		}
		return nil
	}
	first := chunker.NewChunker(80, 0).Chunk("x", article("a", 20))
	r := newRecutter(c, 80, applied(1000), nil)
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, stoppedFrozen, r.report.Stopped)
	require.Equal(t, documentID(1), r.report.NextAfter)
	require.EqualValues(t, len(first), r.report.EmbeddingCalls)
	require.Contains(t, r.report.NextStep, "thaw")
}

func TestDocumentsThatCannotBeCutAreListed(t *testing.T) {
	c := newCorpus(article("a", 20), article("refused", 20), "", article("long", 20), article("b", 20))
	r := newRecutter(c, 80, applied(1000), func(_ context.Context, text string) ([]float32, error) {
		switch {
		case strings.Contains(text, "refused"):
			return nil, domain.RefusedEmbeddingInput(errors.New("content filter"))
		case strings.Contains(text, "long"):
			return nil, domain.ErrEmbeddingModelLimit
		}
		return []float32{1}, nil
	})
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, []string{documentID(1), documentID(5)}, c.exchanged)
	require.Equal(t, []failedDocument{
		{ID: documentID(2), Reason: "the embedding provider refuses the text of a chunk"},
		{ID: documentID(3), Reason: "the stored text gives no chunk"},
		{ID: documentID(4), Reason: "a chunk exceeds the limit of the embedding model"},
	}, r.report.Failed)
	require.Empty(t, r.report.Stopped)
	require.False(t, r.report.Complete)
	require.Contains(t, r.report.NextStep, "keep their earlier chunks")
}

func TestOtherErrorsEndTheRunWithAReport(t *testing.T) {
	c := newCorpus(article("a", 20), article("b", 20))
	outage := errors.New("provider unavailable")
	r := newRecutter(c, 80, applied(1000), func(_ context.Context, text string) ([]float32, error) {
		if strings.Contains(text, "about b") {
			return nil, outage
		}
		return []float32{1}, nil
	})
	require.ErrorIs(t, r.run(t.Context()), outage)
	require.Equal(t, stoppedError, r.report.Stopped)
	require.Equal(t, documentID(1), r.report.NextAfter)
	require.Equal(t, 1, r.report.Cut)
}

func TestTimeLimitAndSignal(t *testing.T) {
	for want, end := range map[string]func(context.Context) (context.Context, context.CancelFunc){
		stoppedTime: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, time.Nanosecond)
		},
		stoppedSignal: context.WithCancel,
	} {
		ctx, cancel := end(t.Context())
		if want == stoppedSignal {
			cancel()
		}
		<-ctx.Done()
		r := newRecutter(newCorpus(article("a", 20)), 80, applied(1000), nil)
		err := r.run(ctx)
		cancel()
		require.Equal(t, want, r.report.Stopped)
		require.Equal(t, want == stoppedSignal, err != nil)
	}
}

func TestChangedDocumentIsCountedAndNotCut(t *testing.T) {
	c := newCorpus(article("a", 20), article("b", 20))
	c.refuse[documentID(1)] = true
	r := newRecutter(c, 80, applied(1000), nil)
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, 1, r.report.Changed)
	require.Equal(t, 1, r.report.Cut)
	require.False(t, r.report.Complete)
	require.Contains(t, r.report.NextStep, "without -apply and -after")
}

func TestCollectionSelection(t *testing.T) {
	c := newCorpus(article("a", 20), article("b", 20))
	c.docs[documentID(2)].Collection = "manuals"
	for _, tc := range []struct {
		args []string
		want int
	}{{nil, 2}, {[]string{"-collection", "manuals"}, 1}, {[]string{"-collection", ""}, 1}, {[]string{"-collection", "other"}, 0}} {
		opts, err := parseOptions(tc.args, io.Discard)
		require.NoError(t, err)
		r := newRecutter(c, 80, opts, nil)
		require.NoError(t, r.run(t.Context()))
		require.Equal(t, tc.want, r.report.Scanned, tc.args)
	}
}

func TestRebuildAdvice(t *testing.T) {
	for dead, want := range map[int64]bool{10: false, 11: true} {
		c := newCorpus(article("a", 20))
		c.dead = dead
		r := newRecutter(c, 80, applied(1000), nil)
		require.NoError(t, r.run(t.Context()))
		require.Equal(t, want, strings.Contains(r.report.NextStep, "REINDEX INDEX CONCURRENTLY"))
		require.True(t, r.report.Complete)
	}
}

func TestOptions(t *testing.T) {
	for _, tc := range []struct{ args, want string }{
		{"", ""},
		{"-apply -size 256 -overlap 0", ""},
		{"-apply -size 256 -overlap 0 -context name", ""},
		{"-context none", ""},
		{"-context title", "-context must be none or name"},
		{"-context=", "-context must be none or name"},
		{"-apply", "-apply needs -size and -overlap"},
		{"-apply -size 256", "-apply needs -size and -overlap"},
		{"-after 7", "canonical document UUID"},
		{"-max-documents 0", "greater than zero"},
		{"-max-embed-calls -1", "greater than zero"},
		{"-timeout 0s", "greater than zero"},
		{"document", "no positional arguments"},
	} {
		_, err := parseOptions(strings.Fields(tc.args), io.Discard)
		if tc.want == "" {
			require.NoError(t, err, tc.args)
		} else {
			require.ErrorContains(t, err, tc.want, tc.args)
		}
	}
}

func TestSettingsThatDifferFromTheServersAreRefused(t *testing.T) {
	cfg := config.Config{VectorStore: "postgres", ChunkTokenSize: 512, ChunkOverlap: 64}
	apply := options{Apply: true, Size: 512, Overlap: 64}
	require.NoError(t, validateSettings(apply, &cfg))
	require.NoError(t, validateSettings(options{}, &cfg))
	require.NoError(t, validateSettings(options{Context: "none"}, &cfg))
	for want, change := range map[string]func(*options, *config.Config){
		"differ from CHUNK_TOKEN_SIZE=512":                  func(o *options, _ *config.Config) { o.Size = 256 },
		"CHUNK_OVERLAP=64":                                  func(o *options, _ *config.Config) { o.Overlap = 0 },
		"-context name differs from EMBEDDING_CONTEXT=none": func(o *options, _ *config.Config) { o.Context = "name" },
		"-context none differs from EMBEDDING_CONTEXT=name": func(o *options, c *config.Config) {
			o.Context, c.EmbeddingContext = "none", "name"
		},
		"INDEX_VISIBILITY_TIMEOUT": func(_ *options, c *config.Config) { c.VectorStore = "pinecone" },
		"offline fake mode":        func(_ *options, c *config.Config) { c.FakeMode = true },
	} {
		opts, changed := apply, cfg
		change(&opts, &changed)
		require.ErrorContains(t, validateSettings(opts, &changed), want)
	}
}

// outdatedCorpus holds two documents that stay equal at size 80 and two that do not. The text of one of each is outdated.
func outdatedCorpus() *fakeCorpus {
	c := newCorpus("One sentence.", "Another sentence.", article("c", 20), article("d", 20), "A current sentence.")
	for i, id := range c.ids[:4] {
		c.docs[id].Outdated, c.docs[id].TextOutdated = true, i%2 == 1
	}
	return c
}

func TestOutdatedDocumentsGetTheCurrentNumber(t *testing.T) {
	c := outdatedCorpus()
	opts := applied(1000)
	preview := newRecutter(c, 80, options{MaxDocuments: 1000}, nil)
	require.NoError(t, preview.run(t.Context()))
	require.Empty(t, c.marked)
	require.Equal(t, []int{3, 2, 1, 2}, []int{preview.report.Equal, preview.report.Cut, preview.report.Renumbered, preview.report.TextOutdated})
	require.False(t, preview.report.Complete)

	r := newRecutter(c, 80, opts, nil)
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, []int{3, 2, 1, 2}, []int{r.report.Equal, r.report.Cut, r.report.Renumbered, r.report.TextOutdated})
	require.Equal(t, []string{documentID(1)}, c.marked, "a current document and one with an outdated text get no number")
	require.Equal(t, []string{documentID(3), documentID(4)}, c.exchanged)
	require.True(t, r.report.Complete, "a new cut can do nothing more for an outdated text")
	require.Contains(t, r.report.NextStep, "upload the 2 documents in text_outdated again")

	opts, err := parseOptions(strings.Fields("-outdated -apply -size 80 -overlap 0"), io.Discard)
	require.NoError(t, err)
	again := newRecutter(c, 80, opts, nil)
	require.NoError(t, again.run(t.Context()))
	require.Equal(t, []int{2, 2, 0, 2}, []int{again.report.Scanned, again.report.Equal, again.report.Renumbered, again.report.TextOutdated})
	require.True(t, again.report.Complete)
	require.Zero(t, again.report.EmbeddingCalls)
	require.Len(t, c.marked, 1)
	require.Len(t, c.exchanged, 2)
}

// TestTypeOfALaterReleaseKeepsItsChunks runs after a way back to a release that does not know the type of a document.
func TestTypeOfALaterReleaseKeepsItsChunks(t *testing.T) {
	c := newCorpus("One sentence.", article("b", 20), "Another sentence.")
	for _, id := range c.ids {
		c.docs[id].Outdated, c.docs[id].UnknownType = true, id != documentID(3)
	}
	r := newRecutter(c, 80, applied(1000), nil)
	require.NoError(t, r.run(t.Context()))
	require.Len(t, r.report.Failed, 2)
	require.Empty(t, c.exchanged)
	require.Equal(t, []string{documentID(3)}, c.marked)
	require.False(t, r.report.Complete)
	require.Contains(t, r.report.NextStep, "correct the reason in failed")
	require.NotContains(t, r.report.NextStep, "upload them again")
}

// TestTableWithoutTheRightsOnItsRowNumbersKeepsItsChunks has a table between two documents that are cut.
func TestTableWithoutTheRightsOnItsRowNumbersKeepsItsChunks(t *testing.T) {
	c := newCorpus(article("a", 20), "Article\tPrice\nA17\t16,50", article("b", 20))
	fileType := "csv"
	c.docs[documentID(2)].FileType = &fileType
	for _, id := range c.ids {
		c.docs[id].RowNumbersDenied = true
	}
	embedded := 0
	r := newRecutter(c, 80, applied(1000), func(_ context.Context, text string) ([]float32, error) {
		if strings.Contains(text, "A17") {
			embedded++
		}
		return []float32{1}, nil
	})
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, []string{documentID(1), documentID(3)}, c.exchanged)
	require.Equal(t, []failedDocument{{ID: documentID(2), Reason: rowNumbersDenied}}, r.report.Failed)
	require.Contains(t, r.report.NextStep, "correct the reason in failed and run the command again")
	require.Zero(t, embedded)

	c.docs[documentID(2)].RowNumbersDenied = false
	require.NoError(t, newRecutter(c, 80, applied(1000), func(context.Context, string) ([]float32, error) { return []float32{1}, nil }).run(t.Context()))
	require.Contains(t, c.exchanged, documentID(2))
}

func TestNewNumberNeedsNoEmbeddingCall(t *testing.T) {
	c := newCorpus("One sentence.", "Another sentence.")
	c.docs[documentID(1)].Outdated, c.docs[documentID(2)].Outdated = true, true
	preview := newRecutter(c, 80, options{MaxDocuments: 1000, Outdated: true}, nil)
	preview.compareModel = true
	require.NoError(t, preview.run(t.Context()))
	require.Zero(t, preview.report.EmbeddingCalls)
	require.False(t, preview.report.Complete, "a run would change the numbers")
	require.Equal(t, "add -apply -size 80 -overlap 0", preview.report.NextStep)

	opts := applied(0)
	opts.Outdated = true
	r := newRecutter(c, 80, opts, nil)
	r.compareModel = true
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, c.ids, c.marked)
	require.Equal(t, 2, r.report.Renumbered)
	require.True(t, r.report.Complete)
	require.Empty(t, r.report.NextStep)
}

// TestOutdatedRunsReachTheEnd continues with -after while each run takes documents out of the selection.
func TestOutdatedRunsReachTheEnd(t *testing.T) {
	c := outdatedCorpus()
	after, scanned := "", 0
	for runs := 1; ; runs++ {
		opts := applied(1000)
		opts.Outdated, opts.After, opts.MaxDocuments = true, after, 1
		r := newRecutter(c, 80, opts, nil)
		require.NoError(t, r.run(t.Context()))
		scanned += r.report.Scanned
		if after = r.report.NextAfter; after == "" {
			require.Equal(t, 4, runs)
			break
		}
		require.Equal(t, stoppedDocuments, r.report.Stopped)
	}
	require.Equal(t, 4, scanned)
	require.Equal(t, []string{documentID(1)}, c.marked)
	require.Equal(t, []string{documentID(3), documentID(4)}, c.exchanged)
}

func TestNumberOfAChangedOrFrozenDocument(t *testing.T) {
	c := newCorpus("One sentence.")
	c.docs[documentID(1)].Outdated, c.refuse[documentID(1)] = true, true
	r := newRecutter(c, 80, applied(0), nil)
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, []int{0, 0, 1}, []int{r.report.Equal, r.report.Renumbered, r.report.Changed})
	require.False(t, r.report.Complete)

	c.open = func() error { return domain.ErrWritersFrozen }
	r = newRecutter(c, 80, applied(0), nil)
	require.NoError(t, r.run(t.Context()))
	require.Equal(t, stoppedFrozen, r.report.Stopped)
	require.Zero(t, r.report.Scanned)
}
