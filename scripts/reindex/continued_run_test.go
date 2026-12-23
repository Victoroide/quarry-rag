package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

// bounded limits the documents of one run and keeps the other bounds of the tests.
func bounded(opts options, documents int) options {
	base := defaultOptions()
	base.Generation, base.Profile, base.TargetStore, base.TargetIndex = opts.Generation, opts.Profile, opts.TargetStore, opts.TargetIndex
	base.Apply, base.MaxEmbedCalls, base.After = opts.Apply, opts.MaxEmbedCalls, opts.After
	base.MaxDocuments = documents
	return base
}

// stagedInPieces has three documents, and the first cannot be written to the
// target. It returns the options of a staging run that reads two documents.
func stagedInPieces(t *testing.T) (*harness, *fixture, []docSpec, options) {
	t.Helper()
	huge := strings.Repeat("oversized ", 5000)
	docs := []docSpec{
		newDoc("alpha", "report", "first of a", huge),
		newDoc("alpha", "report", "first of b", "second of b"),
		newDoc("alpha", "report", "only chunk of c"),
	}
	for i := range docs {
		docs[i].ID = docID(i + 1)
	}
	f := docsFixture(t, docs...)
	h := newHarness(t, f, "postgres")
	return h, f, docs, bounded(stageTo(h, "g2", "quarry-g2", newModel, 100), 2)
}

func TestContinuedRunNamesTheDocumentsThatAreMissing(t *testing.T) {
	h, f, docs, stage := stagedInPieces(t)

	first, err := h.run(stage)
	require.ErrorContains(t, err, "1 documents have a vector record that the target cannot store")
	require.Equal(t, []any{docs[0].ID}, first["oversized_documents"])
	require.Equal(t, false, first["complete"])
	require.Equal(t, "document limit", first["stopped"])
	require.Equal(t, docs[1].ID, first["next_after"])
	require.NotContains(t, first, "missing_documents", "a run that stops at a bound has not counted")

	stage.After = fmt.Sprint(first["next_after"])
	second, err := h.run(stage)
	require.Equal(t, false, second["complete"], "a document before the cursor has no current checkpoint")
	require.Empty(t, second["oversized_documents"])
	require.EqualValues(t, 1, second["missing_documents"])
	require.Contains(t, fmt.Sprint(second["next_step"]), "freeze the writers")
	require.NoError(t, err, "a service that accepts documents can always leave one missing")
	require.Empty(t, second["next_after"], "the run reached the end of the corpus")
	requireNoPendingWrite(t, f, "g2")

	_, err = h.run(options{Generation: "g2", Freeze: true, Apply: true})
	require.NoError(t, err)
	frozen, err := h.run(stage)
	require.ErrorContains(t, err, "1 documents have no current checkpoint; run the command again without -after")
	require.Equal(t, false, frozen["complete"])
	require.EqualValues(t, 1, frozen["missing_documents"])
	require.NotContains(t, fmt.Sprint(frozen["next_step"]), "freeze")

	replaceDocument(t, f.pg, docs[0], "first of a", "second of a")
	stage.After, stage.MaxDocuments = "", 100
	third, err := h.run(stage)
	require.NoError(t, err)
	require.Equal(t, true, third["complete"])
	require.NotContains(t, third, "missing_documents", "a run with nothing missing leaves the field out")
	require.NotContains(t, third, "next_step")
}

func TestRunsThatStopAtABoundDoNotCountAndAreNotComplete(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limit   func(options) options
		stopped string
	}{
		{"document limit", func(o options) options { return bounded(o, 1) }, "document limit"},
		{"copy only", func(o options) options { o.MaxEmbedCalls = 0; return bounded(o, 10) }, "embedding call budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := docsFixture(t,
				docSpec{ID: docID(1), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"one"}},
				docSpec{ID: docID(2), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"two"}})
			h := newHarness(t, f, "postgres")
			report, err := h.run(tc.limit(stageTo(h, "g2", "quarry-g2", newModel, 100)))
			require.NoError(t, err)
			require.Equal(t, tc.stopped, report["stopped"])
			require.Equal(t, false, report["complete"])
			require.NotContains(t, report, "missing_documents", "a run that has not reached the end has not counted")
			require.NotContains(t, report, "next_step")
		})
	}
}

func TestRunThatStopsBeforeTheOrphansAreGoneDoesNotCount(t *testing.T) {
	f := docsFixture(t,
		docSpec{ID: docID(1), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"one"}},
		docSpec{ID: docID(2), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"two"}})
	h := newHarness(t, f, "postgres")
	stage := stageTo(h, "g2", "quarry-g2", newModel, 100)
	_, err := h.run(stage)
	require.NoError(t, err)
	for _, id := range []string{docID(1), docID(2)} {
		_, err = f.pg.Pool.Exec(t.Context(), `DELETE FROM documents WHERE id=$1`, id)
		require.NoError(t, err)
	}
	report, err := h.run(bounded(stage, 1))
	require.NoError(t, err)
	require.Equal(t, "orphan document limit", report["stopped"])
	require.Equal(t, false, report["complete"])
	require.NotContains(t, report, "missing_documents")
}

func TestDryRunDoesNotClaimACompleteGeneration(t *testing.T) {
	f := docsFixture(t, docSpec{ID: docID(1), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"one"}})
	h := newHarness(t, f, "postgres")
	stage := stageTo(h, "g2", "quarry-g2", newModel, 100)
	stage.Apply = false
	report, err := h.run(stage)
	require.NoError(t, err)
	require.NotContains(t, report, "complete")
	require.NotContains(t, report, "missing_documents")
	require.Zero(t, h.embedCalls())
}

// changingCorpus lets a writer act at two moments of a run that reads two
// documents a page: after the first page has been read, before its documents
// are staged, and when the second page is asked for, after they were staged.
type changingCorpus struct {
	corpus
	afterPage, afterStaging func()
	pages                   int
}

func (c *changingCorpus) DocumentRevisions(ctx context.Context, after string, limit int) ([]pgstore.DocumentRevision, error) {
	c.pages++
	if c.pages == 2 && c.afterStaging != nil {
		c.afterStaging()
	}
	page, err := c.corpus.DocumentRevisions(ctx, after, limit)
	if c.pages == 1 && c.afterPage != nil {
		c.afterPage()
	}
	return page, err
}

func TestMissingDocumentsCountEveryChangeToTheCorpus(t *testing.T) {
	texts := func(n int) []string { return []string{fmt.Sprintf("first of %d", n), fmt.Sprintf("second of %d", n)} }
	const documents = 4
	setup := func(t *testing.T) (*fixture, []docSpec, *stager) {
		t.Helper()
		docs := make([]docSpec, documents)
		for i := range docs {
			docs[i] = docSpec{ID: docID(i + 1), Collection: "alpha", DocType: "report", Status: "completed", Texts: texts(i + 1)}
		}
		f := docsFixture(t, docs...)
		client, _ := memoryPinecone()
		registerGeneration(t, f.pg, "g2", "pinecone", "quarry-g2", newModel)
		s := f.stager(t, "g2", pineconeStore{client}, newModel, nil, &countingEmbedder{model: newModel})
		return f, docs, s
	}
	// The first run stops after two documents, then the corpus changes and the
	// run continues past the cursor.
	continued := func(t *testing.T, change func(*fixture, []docSpec)) stageReport {
		t.Helper()
		f, docs, s := setup(t)
		s.opts.MaxDocuments = 2
		first, err := s.run(t.Context())
		require.NoError(t, err)
		require.Equal(t, "document limit", first.Stopped)
		require.Zero(t, first.Missing)
		change(f, docs)
		s.opts.MaxDocuments, s.opts.After = 100, first.NextAfter
		rep, err := s.run(t.Context())
		require.NoError(t, err)
		return rep
	}
	// One run reads all documents, two to a page, and a writer acts while it runs.
	whileReading := func(afterStaging bool) func(*testing.T, func(*fixture, []docSpec)) stageReport {
		return func(t *testing.T, change func(*fixture, []docSpec)) stageReport {
			t.Helper()
			f, docs, s := setup(t)
			s.opts.Page = 2
			c := &changingCorpus{corpus: f.pg}
			if afterStaging {
				c.afterStaging = func() { change(f, docs) }
			} else {
				c.afterPage = func() { change(f, docs) }
			}
			s.corpus = c
			rep, err := s.run(t.Context())
			require.NoError(t, err)
			return rep
		}
	}
	add := func(f *fixture, _ []docSpec) {
		insertDoc(t, f.pg, docSpec{ID: docID(0), Collection: "alpha", DocType: "report", Status: "completed", Texts: texts(0)})
	}
	replace := func(f *fixture, docs []docSpec) { replaceDocument(t, f.pg, docs[0], "a replaced text", "and its end") }
	remove := func(f *fixture, docs []docSpec) {
		_, err := f.pg.Pool.Exec(t.Context(), `DELETE FROM documents WHERE id=$1`, docs[0].ID)
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		name    string
		run     func(*testing.T, func(*fixture, []docSpec)) stageReport
		change  func(*fixture, []docSpec)
		missing int
	}{
		{"added before the cursor", continued, add, 1},
		{"replaced before the cursor", continued, replace, 1},
		{"deleted before the cursor", continued, remove, 0},
		{"unchanged", continued, func(*fixture, []docSpec) {}, 0},
		{"added after the run read its documents", whileReading(true), add, 1},
		{"replaced after it was staged", whileReading(true), replace, 1},
		{"deleted after it was staged", whileReading(true), remove, 0},
		{"replaced before it is staged", whileReading(false), replace, 0},
		{"deleted before it is staged", whileReading(false), remove, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := tc.run(t, tc.change)
			require.Empty(t, rep.Stopped, "the run reached the end of the corpus")
			require.Equal(t, tc.missing, rep.Missing)
			require.Equal(t, tc.missing == 0, rep.Complete)
			require.Equal(t, tc.missing > 0, rep.NextStep != "")
			require.Empty(t, rep.NextAfter)
			require.NoError(t, stageOutcome(rep, nil), "the writers are not frozen")
			rep.frozen = true
			if tc.missing > 0 {
				require.ErrorContains(t, stageOutcome(rep, nil), fmt.Sprintf("%d documents have no current checkpoint", tc.missing))
			} else {
				require.NoError(t, stageOutcome(rep, nil))
			}
		})
	}
}

func TestMissingDocumentsThatAreStagedAgainAreNotMissing(t *testing.T) {
	f := docsFixture(t,
		docSpec{ID: docID(1), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"one"}},
		docSpec{ID: docID(2), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"two"}})
	h := newHarness(t, f, "postgres")
	stage := stageTo(h, "g2", "quarry-g2", newModel, 100)
	_, err := h.run(bounded(stage, 1))
	require.NoError(t, err)
	replaceDocument(t, f.pg, docSpec{ID: docID(1), Collection: "alpha", DocType: "report", Status: "completed"}, "one, replaced")
	stage.After = docID(1)
	report, err := h.run(bounded(stage, 10))
	require.NoError(t, err)
	require.Equal(t, false, report["complete"])
	require.EqualValues(t, 1, report["missing_documents"])
	require.Contains(t, fmt.Sprint(report["next_step"]), "without -after")

	stage.After = ""
	report, err = h.run(bounded(stage, 10))
	require.NoError(t, err)
	require.Equal(t, true, report["complete"])
	require.NotContains(t, report, "missing_documents")
	require.EqualValues(t, 1, report["staged_documents"], "the run from the start stages the replaced document")
	require.EqualValues(t, 1, report["current_documents"])
	require.NotContains(t, report, "next_step")
}

func TestRunFailsWhenTheLedgerCannotBeCounted(t *testing.T) {
	doc := newDoc("alpha", "report", "A stored chunk of the document.")
	counted := errors.New("count refused")
	led := &recordingLedger{countError: counted}
	target, _ := memoryPinecone()
	opts := defaultOptions()
	opts.MaxEmbedCalls = 10
	s := &stager{corpus: snapshotCorpus{incarnationSnapshot(doc)}, ledger: led, target: pineconeStore{target}, generation: "g2", taggedTarget: true, copyFromTagged: true, profile: testProfile(sourceModel), opts: opts, embed: &countingEmbedder{model: sourceModel}}
	rep, err := s.run(t.Context())
	require.ErrorIs(t, err, counted)
	require.False(t, rep.Complete, "a run that cannot count does not claim completion")
	require.Zero(t, rep.Missing)
	require.Equal(t, doc.ID, rep.NextAfter, "the cursor stays, so that the run can be repeated")
}

// arrivals completes a document behind the cursor when the run embeds its first chunk.
type arrivals struct {
	domain.EmbeddingProvider
	arrive func()
}

func (a *arrivals) Embed(ctx context.Context, text string) ([]float32, error) {
	if a.arrive != nil {
		a.arrive()
		a.arrive = nil
	}
	return a.EmbeddingProvider.Embed(ctx, text)
}

func TestStagingWhileTheServiceAcceptsDocuments(t *testing.T) {
	f := docsFixture(t, docSpec{ID: docID(500), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"one"}})
	h := newHarness(t, f, "postgres")
	stage := stageTo(h, "g2", "quarry-g2", newModel, 100)
	embedder, next := h.deps.newEmbedder, 400
	arrive := func() {
		next--
		insertDoc(t, f.pg, docSpec{ID: docID(next), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"arrived"}})
	}
	h.deps.newEmbedder = func(ctx context.Context, profile domain.EmbeddingProfile) (domain.EmbeddingProvider, error) {
		e, err := embedder(ctx, profile)
		return &arrivals{e, arrive}, err
	}
	for range 2 {
		report, err := h.run(stage)
		require.NoError(t, err, "a document that arrives during the run is no failure of the run")
		require.Equal(t, false, report["complete"])
		require.EqualValues(t, 1, report["missing_documents"])
		require.Contains(t, fmt.Sprint(report["next_step"]), "freeze the writers")
	}
	h.deps.newEmbedder = embedder
	_, err := h.run(options{Generation: "g2", Freeze: true, Apply: true})
	require.NoError(t, err)
	report, err := h.run(stage)
	require.NoError(t, err)
	require.Equal(t, true, report["complete"], "the catch-up stages the last arrival")
	require.EqualValues(t, 1, report["staged_documents"])
}

func TestAListedDocumentLosesTheCheckpointOfAnEarlierRun(t *testing.T) {
	for name, change := range map[string]string{
		"inconsistent": `UPDATE documents SET chunk_count=chunk_count+1 WHERE id=$1`,
		"oversized":    `UPDATE chunks SET text=repeat('oversized ',5000) WHERE document_id=$1`,
	} {
		t.Run(name, func(t *testing.T) {
			f := docsFixture(t,
				docSpec{ID: docID(1), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"one"}},
				docSpec{ID: docID(2), Collection: "alpha", DocType: "report", Status: "completed", Texts: []string{"two"}})
			h := newHarness(t, f, "postgres")
			stage := stageTo(h, "g2", "quarry-g2", newModel, 100)
			report, err := h.run(stage)
			require.NoError(t, err)
			require.Equal(t, true, report["complete"])
			recorded, err := f.pg.GenerationCheckpoints(t.Context(), "g2", []string{docID(1)})
			require.NoError(t, err)
			_, err = f.pg.Pool.Exec(t.Context(), change, docID(1))
			require.NoError(t, err)

			report, err = h.run(bounded(stage, 1))
			require.Error(t, err)
			require.Equal(t, []any{docID(1)}, report[name+"_documents"])
			stage.After = docID(1)
			report, err = h.run(stage)
			require.NoError(t, err)
			require.Equal(t, false, report["complete"], "the skipped document is before the cursor")
			require.EqualValues(t, 1, report["missing_documents"])
			opened, err := f.pg.GenerationCheckpoints(t.Context(), "g2", []string{docID(1)})
			require.NoError(t, err)
			require.Equal(t, recorded[docID(1)].ChunkIDs, opened[docID(1)].ChunkIDs, "the recorded keys stay for the cleanup")

			stage.After = ""
			report, err = h.run(stage)
			require.Error(t, err)
			require.Contains(t, fmt.Sprint(report["next_step"]), "documents that this report lists")
		})
	}
}
