package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

// pineconeMetadataLimit is the limit of the hosted index, stated here on its own
// so that a change of the client's constant cannot move the tests with it.
const pineconeMetadataLimit = 40960

// docsFixture holds only the given documents, so that every embedding call of a
// run belongs to one of them.
func docsFixture(t *testing.T, docs ...docSpec) *fixture {
	t.Helper()
	pg := vectorDB(t)
	legacy, err := pgstore.NewVectorStore(t.Context(), pg, testDims)
	require.NoError(t, err)
	f := &fixture{pg: pg, legacy: legacy, chunks: map[string][]domain.Chunk{}}
	for _, d := range docs {
		f.add(t, d)
	}
	return f
}

func stageTo(h *harness, generation, index, model string, calls int) options {
	return options{Generation: generation, TargetStore: "pinecone", TargetIndex: index, Apply: true, MaxEmbedCalls: calls, Profile: h.profileFile(generation+".json", testProfile(model))}
}

func docID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func TestOversizedDocumentIsFoundBeforeItIsEmbedded(t *testing.T) {
	big := newDoc("alpha", "report", "A short first chunk.", strings.Repeat("oversized ", 5000), "A short third chunk.")
	f := docsFixture(t, big)
	h := newHarness(t, f, "postgres")
	stage := stageTo(h, "g2", "quarry-g2", newModel, 100)
	for run := 1; run <= 3; run++ {
		report, err := h.run(stage)
		require.Zero(t, h.embedCalls(), "run %d: a document that cannot be written costs no embedding call", run)
		require.ErrorContains(t, err, "1 documents have a vector record that the target cannot store")
		require.Equal(t, []any{big.ID}, report["oversized_documents"])
		require.Equal(t, false, report["complete"])
		require.Zero(t, report["embedded_chunks"])
		requireNoPendingWrite(t, f, "g2")
	}
}

func TestEveryOversizedDocumentIsNamedAndNoneCompletesTheGeneration(t *testing.T) {
	huge := strings.Repeat("oversized ", 5000)
	docs := []docSpec{
		newDoc("alpha", "report", "first of a", "second of a"),
		newDoc("alpha", "report", "first of b", huge),
		newDoc("alpha", "report", "only chunk of c"),
		newDoc("alpha", "report", huge),
	}
	for i := range docs {
		docs[i].ID = docID(i + 1)
	}
	f := docsFixture(t, docs...)
	h := newHarness(t, f, "postgres")
	stage := stageTo(h, "g2", "quarry-g2", newModel, 100)

	report, err := h.run(stage)
	require.Equal(t, 3, h.embedCalls(), "only the two documents that fit are paid for")
	require.ErrorContains(t, err, "2 documents have a vector record that the target cannot store")
	require.Equal(t, []any{docs[1].ID, docs[3].ID}, report["oversized_documents"], "the run names every oversized document, not the first")
	require.EqualValues(t, 2, report["staged_documents"], "the run goes on past an oversized document")
	require.EqualValues(t, 3, report["embedded_chunks"])
	require.Equal(t, false, report["complete"])
	requireNoPendingWrite(t, f, "g2")
	checkpoints, err := f.pg.GenerationCheckpoints(t.Context(), "g2", []string{docs[0].ID, docs[1].ID, docs[2].ID, docs[3].ID})
	require.NoError(t, err)
	require.True(t, checkpoints[docs[0].ID].Complete)
	require.True(t, checkpoints[docs[2].ID].Complete)
	require.False(t, checkpoints[docs[1].ID].Complete, "a skipped document has no completed checkpoint")
	require.False(t, checkpoints[docs[3].ID].Complete)

	require.NoError(t, f.pg.FreezeWriters(t.Context(), "g2"))
	verify, err := h.run(verifyOptions("g2"))
	require.ErrorIs(t, err, errNotVerified)
	require.Contains(t, fmt.Sprint(verify["failures"]), "2 documents lack a current checkpoint")

	replaceDocument(t, f.pg, docs[1], "first of b", "second of b")
	replaceDocument(t, f.pg, docs[3], "the only chunk of d")
	report, err = h.run(stage)
	require.NoError(t, err)
	require.Equal(t, true, report["complete"])
	require.Empty(t, report["oversized_documents"])
	require.EqualValues(t, 2, report["staged_documents"])
	require.EqualValues(t, 2, report["current_documents"])
	require.Equal(t, 3, h.embedCalls(), "once the documents fit, they are embedded")
}

// storedMetadataBytes is the size of the metadata the index holds for a key.
func storedMetadataBytes(t *testing.T, index *pcstore.MemoryIndex, key string) int {
	t.Helper()
	response, err := index.FetchVectors(t.Context(), []string{key})
	require.NoError(t, err)
	require.NotNil(t, response.Vectors[key])
	encoded, err := json.Marshal(response.Vectors[key].Metadata.AsMap())
	require.NoError(t, err)
	return len(encoded)
}

// limitText returns the text length at which a record of one chunk reaches the
// limit exactly. It is measured on a record that the real write produced. The
// probe is long enough to have the same number of token digits as the result,
// because the token count is part of the record.
func limitText(t *testing.T, tagged bool) int {
	t.Helper()
	const probe = 40000
	d := newDoc("alpha", "report", strings.Repeat("x", probe))
	if tagged {
		d = newTaggedDoc("alpha", "report", strings.Repeat("x", probe))
	}
	f := docsFixture(t, d)
	h := newHarness(t, f, "postgres")
	h.attestSource()
	_, err := h.run(stageTo(h, "g2", "quarry-g2", sourceModel, 0))
	require.NoError(t, err)
	index := h.stores.index("quarry-g2")
	require.Len(t, index.IDs(), 1)
	return probe + pineconeMetadataLimit - storedMetadataBytes(t, index, index.IDs()[0])
}

func TestTheSizeCheckAgreesWithTheRealWriteAtTheLimit(t *testing.T) {
	limits := map[bool]int{}
	t.Cleanup(func() {
		if !t.Failed() && len(limits) == 2 {
			require.Less(t, limits[true], limits[false], "the tags of a document are part of its record")
		}
	})
	for _, tagged := range []bool{false, true} {
		t.Run(fmt.Sprintf("tagged=%v", tagged), func(t *testing.T) {
			n := limitText(t, tagged)
			limits[tagged] = n
			spec := func(id int, length int) docSpec {
				text := strings.Repeat("x", length)
				d := newDoc("alpha", "report", text)
				if tagged {
					d = newTaggedDoc("alpha", "report", text)
				}
				d.ID = docID(id)
				return d
			}
			fits, over := spec(1, n), spec(2, n+1)
			f := docsFixture(t, fits, over)
			h := newHarness(t, f, "postgres")
			h.attestSource()

			// A run that only copies has no embedding to save, so the write itself decides.
			_, err := h.run(stageTo(h, "g2", "quarry-g2", sourceModel, 0))
			require.ErrorIs(t, err, pcstore.ErrMetadataTooLarge)
			require.ErrorContains(t, err, over.ID)
			require.Len(t, h.stores.index("quarry-g2").IDs(), 1, "the record at the limit was written, the next one was refused")

			report, err := h.run(stageTo(h, "g3", "quarry-g3", newModel, 100))
			require.ErrorContains(t, err, "1 documents have a vector record that the target cannot store")
			require.Equal(t, []any{over.ID}, report["oversized_documents"])
			require.EqualValues(t, 1, report["staged_documents"])
			require.Equal(t, 1, h.embedCalls(), "the document at the limit is embedded, the one above it is not")
		})
	}
}

func TestACopiedChunkCountsInTheSizeCheck(t *testing.T) {
	d := newDoc("alpha", "report", strings.Repeat("oversized ", 5000), "a small chunk that has no source vector")
	f := docsFixture(t)
	chunks := insertDoc(t, f.pg, d)
	require.NoError(t, f.legacy.Upsert(t.Context(), "", sourceChunks(d, chunks[:1], sourceModel)))
	h := newHarness(t, f, "postgres")
	h.attestSource()
	report, err := h.run(stageTo(h, "g2", "quarry-g2", sourceModel, 100))
	require.Zero(t, h.embedCalls(), "the second chunk would be paid for, but the document cannot be written")
	require.ErrorContains(t, err, "1 documents have a vector record that the target cannot store")
	require.Equal(t, []any{d.ID}, report["oversized_documents"])
}

func TestWithoutAnEmbeddingBudgetTheRunStopsAsBefore(t *testing.T) {
	big := newDoc("alpha", "report", strings.Repeat("oversized ", 5000))
	f := docsFixture(t, big)
	h := newHarness(t, f, "postgres")
	report, err := h.run(stageTo(h, "g2", "quarry-g2", newModel, 0))
	require.NoError(t, err)
	require.Equal(t, "embedding call budget", report["stopped"])
	require.Empty(t, report["oversized_documents"])
	require.Zero(t, h.embedCalls())
}

func TestAStoreWithoutALimitTakesTheSameDocument(t *testing.T) {
	big := newDoc("alpha", "report", "A short first chunk.", strings.Repeat("oversized ", 5000))
	f := docsFixture(t, big)
	h := newHarness(t, f, "postgres")
	stage := options{Generation: "g2", TargetStore: "postgres", Apply: true, MaxEmbedCalls: 100, Profile: h.profileFile("g2.json", testProfile(newModel))}
	report, err := h.run(stage)
	require.NoError(t, err)
	require.Equal(t, true, report["complete"])
	require.Empty(t, report["oversized_documents"])
	require.Equal(t, 2, h.embedCalls())
}

func TestSkippedDocumentsUseUpTheLoadBounds(t *testing.T) {
	for name, bound := range map[string]func(*options){
		"chunks": func(o *options) { o.MaxChunks = 3 },
		"bytes":  func(o *options) { o.MaxBytes = 50002 },
	} {
		t.Run(name, func(t *testing.T) {
			big := newDoc("alpha", "report", "a", strings.Repeat("oversized ", 5000))
			fits := newDoc("alpha", "report", "b", "c")
			big.ID, fits.ID = docID(1), docID(2)
			h := newHarness(t, docsFixture(t, big, fits), "postgres")
			stage := defaultOptions()
			stage.Generation, stage.TargetStore, stage.TargetIndex, stage.Apply, stage.MaxEmbedCalls = "g2", "pinecone", "quarry-g2", true, 100
			stage.Profile = h.profileFile("g2.json", testProfile(newModel))
			bound(&stage)
			report, err := h.run(stage)
			require.ErrorContains(t, err, "1 documents have a vector record that the target cannot store")
			require.NotContains(t, err.Error(), "document alone exceeds")
			require.Equal(t, "chunk or byte limit", report["stopped"])
			require.Equal(t, big.ID, report["next_after"])

			stage.After = big.ID
			report, err = h.run(stage)
			require.NoError(t, err)
			require.Equal(t, false, report["complete"], "the run passed the skipped document at its cursor")
			require.EqualValues(t, 1, report["missing_documents"])
			require.EqualValues(t, 1, report["staged_documents"], "the next document fits on its own")
		})
	}
}
