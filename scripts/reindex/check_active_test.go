package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// command runs the arguments as the command line would and returns the report.
func (h *harness) command(args ...string) (map[string]any, error) {
	h.t.Helper()
	opts, err := parseOptions(args, io.Discard)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	err = execute(h.t.Context(), h.deps, opts, &out, 10*time.Millisecond)
	var report map[string]any
	if out.Len() > 0 {
		require.NoError(h.t, json.Unmarshal(out.Bytes(), &report), out.String())
	}
	return report, err
}

func chunkKeys(chunks []domain.Chunk) []string {
	keys := make([]string, len(chunks))
	for i, c := range chunks {
		keys[i] = string(c.ID)
	}
	return keys
}

func TestCheckActiveNamesTheDocumentWhoseVectorsAreMissing(t *testing.T) {
	for _, store := range []string{"pinecone", "postgres"} {
		t.Run(store, func(t *testing.T) {
			f := newFixture(t)
			h := newHarness(t, f, store)
			report, err := h.command("-check-active")
			require.NoError(t, err, "a complete index passes, with a failed document and one in work beside it")
			require.Equal(t, true, report["complete"])
			require.EqualValues(t, 4, report["scanned_documents"])
			require.EqualValues(t, f.completedChunks(), report["checked_chunks"])
			require.Equal(t, []any{}, report["affected_document_ids"])

			lost := f.docs[0]
			keys := chunkKeys(f.chunks[lost.ID])
			if store == "pinecone" {
				require.NoError(t, h.stores.index("quarry").DeleteVectorsByID(t.Context(), keys))
			} else {
				require.NoError(t, f.legacy.DeleteIDs(t.Context(), keys))
			}
			before, state := writeTableCounts(t, f.pg), relationalState(t, f.pg)
			report, err = h.command("-check-active")
			require.ErrorContains(t, err, "1 completed documents have missing or unusable vectors")
			require.Equal(t, true, report["complete"])
			require.EqualValues(t, 1, report["affected_documents"])
			require.Equal(t, []any{lost.ID}, report["affected_document_ids"])
			require.EqualValues(t, len(keys), report["missing_vectors"])
			require.EqualValues(t, 0, report["unusable_vectors"])
			require.Equal(t, before, writeTableCounts(t, f.pg))
			require.Equal(t, state, relationalState(t, f.pg))
		})
	}
}

// The published grants are enough, in sessions that refuse every write.
func TestCheckActiveReadsWithTheDocumentedGrants(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "pinecone")
	seedManifestedPineconeDoc(t, f.pg, h.stores.index("quarry"), "Manifested role fixture.")
	ctx, dsn := t.Context(), f.pg.Pool.Config().ConnString()
	role := pgtest.Role(t, dsn, "quarry_check_reindex")
	_, err := f.pg.Pool.Exec(ctx, `CREATE ROLE `+pgx.Identifier{role}.Sanitize()+` LOGIN PASSWORD 'fixture-password'`)
	require.NoError(t, err)
	_, err = f.pg.Pool.Exec(ctx, replaceReindexRoleSQL(publishedDeploymentSQL(t, "GRANT USAGE ON SCHEMA public TO quarry_reindex"), role, ""))
	require.NoError(t, err)
	restricted, err := pgstore.NewClient(ctx, dsn, func(cfg *pgxpool.Config) {
		cfg.ConnConfig.User, cfg.ConnConfig.Password = role, "fixture-password"
		cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restricted.Close(context.Background())) })
	_, err = restricted.Pool.Exec(ctx, `UPDATE vector_state SET frozen=frozen`)
	require.ErrorContains(t, err, "read-only")
	h.deps.pg = restricted

	report, err := h.command("-check-active")
	require.NoError(t, err)
	require.EqualValues(t, 5, report["scanned_documents"])
	require.EqualValues(t, f.completedChunks()+1, report["checked_chunks"])
}

func TestCheckActiveRefusesAnotherIndex(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "pinecone")
	h.deps.cfg.PineconeIndexName = "quarry-typo"
	report, err := h.command("-check-active")
	require.ErrorIs(t, err, pgstore.ErrGenerationDrift)
	require.Nil(t, report)
	require.Zero(t, h.stores.opened)
}

// memoryCorpus serves snapshots in order. changed replaces the snapshot of a
// document from its second read on; nil means that the document is gone.
type memoryCorpus struct {
	docs    []*pgstore.DocumentSnapshot
	changed map[string]*pgstore.DocumentSnapshot
	reads   map[string]int
}

func (m *memoryCorpus) DocumentRevisions(_ context.Context, after string, limit int) ([]pgstore.DocumentRevision, error) {
	var out []pgstore.DocumentRevision
	for _, d := range m.docs {
		if d.ID > after && len(out) < limit {
			out = append(out, d.DocumentRevision)
		}
	}
	return out, nil
}

func (m *memoryCorpus) HasDocumentsAfter(_ context.Context, after string) (bool, error) {
	return m.docs[len(m.docs)-1].ID > after, nil
}

func (m *memoryCorpus) LoadDocumentSnapshotBounded(_ context.Context, id string, maxChunks int, maxBytes int64) (*pgstore.DocumentSnapshot, error) {
	m.reads[id]++
	for _, d := range m.docs {
		if d.ID != id {
			continue
		}
		if next, ok := m.changed[id]; ok && m.reads[id] > 1 {
			d = next
		}
		if d != nil && (len(d.Chunks) > maxChunks || d.TextBytes > maxBytes) {
			return nil, pgstore.ErrSnapshotLimit
		}
		return d, nil
	}
	return nil, nil
}

// checkFixture holds documents of two chunks each and an index with all their vectors.
func checkFixture(documents int) (*memoryCorpus, stubReader) {
	source, index := &memoryCorpus{changed: map[string]*pgstore.DocumentSnapshot{}, reads: map[string]int{}}, stubReader{chunks: map[string]domain.Chunk{}}
	for n := range documents {
		doc := newDoc("alpha", "note", fmt.Sprintf("First text %d.", n), fmt.Sprintf("Second text %d.", n))
		doc.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", n+1)
		snap := &pgstore.DocumentSnapshot{DocumentRevision: pgstore.DocumentRevision{ID: doc.ID, Incarnation: doc.ID, DocType: doc.DocType, Collection: doc.Collection, DeclaredChunks: 2, Chunks: 2, Revision: "one"}}
		for i, text := range doc.Texts {
			snap.Chunks = append(snap.Chunks, domain.Chunk{ID: domain.ChunkID(hexChunkID(doc.ID, i)), DocumentID: domain.DocumentID(doc.ID), Index: i, Text: text})
			snap.TextBytes += int64(len(text))
		}
		for _, c := range sourceChunks(doc, snap.Chunks, sourceModel) {
			index.chunks[string(c.ID)] = c
		}
		source.docs = append(source.docs, snap)
	}
	return source, index
}

func runCheck(t *testing.T, source corpus, active vectorReader, change func(*options)) (rep checkReport, err error) {
	t.Helper()
	opts := defaultOptions()
	if change != nil {
		change(&opts)
	}
	c := &activeChecker{corpus: source, active: active, tagged: true, dimensions: testDims, opts: opts}
	runErr := c.run(t.Context(), &rep)
	return rep, errors.Join(runErr, rep.outcome())
}

func TestCheckActiveNamesAtMostTwentyDocuments(t *testing.T) {
	source, _ := checkFixture(23)
	rep, err := runCheck(t, source, stubReader{}, nil)
	require.ErrorContains(t, err, "23 completed documents")
	require.Equal(t, 23, rep.Affected)
	require.Equal(t, 46, rep.Missing)
	require.Len(t, rep.AffectedIDs, 20)
	require.Equal(t, source.docs[0].ID, rep.AffectedIDs[0])

	for _, d := range source.docs {
		d.DeclaredChunks = 3
	}
	rep, err = runCheck(t, source, stubReader{}, nil)
	require.ErrorContains(t, err, "23 completed documents could not be checked")
	require.Equal(t, 23, rep.Unchecked)
	require.Len(t, rep.UncheckedIDs, 20)
}

// A run that stops at a bound never looks like a passed check, and the runs
// that follow its cursor cover every document once.
func TestCheckActiveStopsAtItsBoundsAndContinues(t *testing.T) {
	for name, tc := range map[string]struct {
		bound   func(*options)
		stopped string
	}{
		"documents": {func(o *options) { o.MaxDocuments, o.Page = 2, 1 }, "document limit"},
		"chunks":    {func(o *options) { o.MaxChunks = 4 }, "chunk or byte limit"},
		"bytes":     {func(o *options) { o.MaxBytes = 60 }, "chunk or byte limit"},
	} {
		t.Run(name, func(t *testing.T) {
			source, index := checkFixture(5)
			delete(index.chunks, string(source.docs[4].Chunks[1].ID))
			after, scanned := "", 0
			for range 2 {
				rep, err := runCheck(t, source, index, func(o *options) { tc.bound(o); o.After = after })
				require.ErrorContains(t, err, "stopped at the "+tc.stopped+"; continue with -after "+rep.NextAfter)
				require.False(t, rep.Complete)
				require.Zero(t, rep.Affected)
				require.Equal(t, 2, rep.Scanned)
				after = rep.NextAfter
				scanned += rep.Scanned
			}
			rep, err := runCheck(t, source, index, func(o *options) { tc.bound(o); o.After = after })
			require.ErrorContains(t, err, "1 completed documents have missing")
			require.True(t, rep.Complete)
			require.Empty(t, rep.NextAfter)
			require.Equal(t, []string{source.docs[4].ID}, rep.AffectedIDs)
			require.Equal(t, 5, scanned+rep.Scanned)
		})
	}
	source, index := checkFixture(2)
	rep, err := runCheck(t, source, index, func(o *options) { o.MaxDocuments = 2 })
	require.NoError(t, err, "the last document at the limit ends the check")
	require.True(t, rep.Complete)
	_, err = runCheck(t, source, index, func(o *options) { o.MaxChunks = 1 })
	require.ErrorContains(t, err, "document alone exceeds")
}

// The run after a cursor can pass although the run before it named a document,
// so its report has to say where it began.
func TestCheckActiveReportNamesItsCursor(t *testing.T) {
	source, index := checkFixture(3)
	delete(index.chunks, string(source.docs[0].Chunks[0].ID))
	first, err := runCheck(t, source, index, func(o *options) { o.MaxDocuments = 1 })
	require.ErrorContains(t, err, "1 completed documents have missing")
	require.Empty(t, first.After)
	rest, err := runCheck(t, source, index, func(o *options) { o.After = first.NextAfter })
	require.NoError(t, err)
	require.True(t, rest.Complete)
	printed, err := json.Marshal(rest)
	require.NoError(t, err)
	require.Contains(t, string(printed), fmt.Sprintf(`"after":%q`, source.docs[0].ID))
}

type failingReader struct {
	stubReader
	after string
	err   error
}

func (r failingReader) Fetch(ctx context.Context, ids []string) (map[string]domain.Chunk, error) {
	if ids[0] == r.after {
		return nil, r.err
	}
	return r.stubReader.Fetch(ctx, ids)
}

func TestCheckActiveDoesNotCountAFailedReadAsMissing(t *testing.T) {
	source, index := checkFixture(3)
	rep, err := runCheck(t, source, failingReader{index, string(source.docs[1].Chunks[0].ID), context.DeadlineExceeded}, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, source.docs[1].ID)
	require.Zero(t, rep.Affected)
	require.False(t, rep.Complete)
	require.Equal(t, source.docs[0].ID, rep.NextAfter)
}

func TestCheckActiveReportsVectorsThatQueriesCannotUse(t *testing.T) {
	for name, damage := range map[string]func(*domain.Chunk){
		"other incarnation": func(c *domain.Chunk) { c.VectorIncarnation = "00000000-0000-4000-8000-00000000ffff" },
		"other text":        func(c *domain.Chunk) { c.Text = "newer than the restored database" },
		"other document":    func(c *domain.Chunk) { c.DocumentID = "00000000-0000-4000-8000-00000000ffff" },
		"zero vector":       func(c *domain.Chunk) { c.Embedding = make([]float32, testDims) },
		"wrong dimension":   func(c *domain.Chunk) { c.Embedding = c.Embedding[:1] },
	} {
		t.Run(name, func(t *testing.T) {
			source, index := checkFixture(2)
			key := string(source.docs[1].Chunks[1].ID)
			record := index.chunks[key]
			damage(&record)
			index.chunks[key] = record
			rep, err := runCheck(t, source, index, nil)
			require.ErrorContains(t, err, "1 completed documents have missing or unusable vectors")
			require.Zero(t, rep.Missing)
			require.Equal(t, 1, rep.Unusable)
			require.Equal(t, []string{source.docs[1].ID}, rep.AffectedIDs)
		})
	}
}

// The service keeps running during the check, so a document can be deleted or
// replaced between the read of its chunks and the read of its vectors.
func TestCheckActiveDoesNotBlameADocumentThatChanged(t *testing.T) {
	source, _ := checkFixture(1)
	id := source.docs[0].ID
	source.changed[id] = nil
	rep, err := runCheck(t, source, stubReader{}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, rep.Vanished)
	require.Zero(t, rep.Affected)

	replaced := *source.docs[0]
	replaced.Revision = "two"
	source.changed[id], source.reads[id] = &replaced, 0
	rep, err = runCheck(t, source, stubReader{}, nil)
	require.ErrorContains(t, err, "1 completed documents could not be checked")
	require.Zero(t, rep.Affected)
	require.Equal(t, []string{id}, rep.UncheckedIDs)
}

func TestCheckActiveLooksUpTheKeysOfTheHostedFormats(t *testing.T) {
	source, index := checkFixture(1)
	doc := source.docs[0]
	doc.ScopedVectors, doc.VectorAttempt = true, "00000000-0000-4000-8000-00000000aaaa"
	rep, err := runCheck(t, source, index, nil)
	require.Error(t, err, "records under the plain keys do not serve a tagged document")
	require.Equal(t, 2, rep.Missing)
	doc.MutationPending = true
	rep, err = runCheck(t, source, index, nil)
	require.ErrorContains(t, err, "could not be checked")
	require.Equal(t, []string{doc.ID}, rep.UncheckedIDs)
}

func TestCheckActiveTakesOnlyItsOwnFlags(t *testing.T) {
	opts, err := parse(t, "-check-active", "-after", "8a3e792c-5df6-4b6e-a612-4f7db4959db2", "-max-documents", "5", "-max-chunks", "6", "-max-bytes", "7", "-page", "2", "-timeout", "1m")
	require.NoError(t, err)
	require.Equal(t, actionCheckActive, opts.action())
	for _, extra := range [][]string{
		{"-apply"}, {"-apply=false"}, {"-generation", "g2"}, {"-profile", "p.json"}, {"-target-store", "pinecone"}, {"-target-index", "other"},
		{"-max-embed-calls", "5"}, {"-sample-size", "5"}, {"-batch", "5"},
	} {
		_, err = parse(t, append([]string{"-check-active"}, extra...)...)
		require.ErrorContains(t, err, "does not take "+strings.TrimSuffix(extra[0], "=false"))
	}
	_, err = parse(t, "-check-active", "-verify")
	require.ErrorContains(t, err, "at most one of")
}

func TestCheckActiveReportWriteErrorKeepsTheOutcome(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "pinecone")
	require.NoError(t, h.stores.index("quarry").DeleteVectorsByID(t.Context(), chunkKeys(f.chunks[f.docs[0].ID])))
	opts, err := parse(t, "-check-active")
	require.NoError(t, err)
	reader, writer := io.Pipe()
	require.NoError(t, reader.Close())
	err = h.runTo(opts, writer)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.ErrorContains(t, err, "1 completed documents have missing")
}

func TestVerifyNamesTheChunksWithoutABaseline(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "pinecone")
	h.attestSource()
	lost := f.docs[3]
	require.NoError(t, h.stores.index("quarry").DeleteVectorsByID(t.Context(), chunkKeys(f.chunks[lost.ID])))
	require.Equal(t, true, h.stagePinecone("g2", "quarry-g2", sourceModel, 1)["complete"])
	opts := verifyOptions("g2")
	opts.SampleSize = f.completedChunks()
	report, err := h.run(opts)
	require.ErrorIs(t, err, errNotVerified)
	require.Contains(t, report["failures"], "only 7 of 8 sample queries ran with a usable baseline (1 unmeasurable)")
	require.Equal(t, []any{map[string]any{"document_id": lost.ID, "chunk_id": string(f.chunks[lost.ID][0].ID)}}, report["sample"].(map[string]any)["skipped_chunks"])

	rep := sampleReport{}
	for range 25 {
		rep.skip(sampleChunk{})
	}
	require.Equal(t, 25, rep.Skipped)
	require.Len(t, rep.SkippedChunks, 20)
}
