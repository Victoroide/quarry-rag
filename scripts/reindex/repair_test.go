package main

import (
	"testing"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

const newModel = "model-b"

// replaceDocument stores d again under its ID with other texts.
func replaceDocument(t *testing.T, pg *pgstore.Client, d docSpec, texts ...string) {
	t.Helper()
	_, err := pg.Pool.Exec(t.Context(), `DELETE FROM documents WHERE id=$1`, d.ID)
	require.NoError(t, err)
	d.Texts = texts
	insertDoc(t, pg, d)
}

func TestOldKeysCountInTheLimitBeforeAnythingIsEmbedded(t *testing.T) {
	setup := func(t *testing.T, docs ...docSpec) (*harness, options) {
		t.Helper()
		f := &fixture{pg: vectorDB(t)}
		for _, d := range docs {
			insertDoc(t, f.pg, d)
		}
		h := newHarness(t, f, "postgres")
		stage := defaultOptions()
		stage.Generation, stage.TargetStore, stage.TargetIndex, stage.Apply, stage.MaxEmbedCalls = "g2", "pinecone", "quarry-g2", true, 100
		stage.Profile = h.profileFile("g2.json", testProfile(newModel))
		_, err := h.run(stage)
		require.NoError(t, err)
		return h, stage
	}
	t.Run("document alone", func(t *testing.T) {
		d := newDoc("alpha", "report", "one", "two", "three", "four", "five", "six")
		h, stage := setup(t, d)
		replaceDocument(t, h.f.pg, d, "new one", "new two")
		stage.MaxChunks = 5
		for range 2 {
			_, err := h.run(stage)
			require.ErrorContains(t, err, "document and its stale keys alone exceed -max-chunks")
			require.Zero(t, h.embedCalls(), "a document that does not fit costs nothing")
		}
		stage.MaxChunks = 6
		report, err := h.run(stage)
		require.NoError(t, err)
		require.Equal(t, true, report["complete"])
		require.EqualValues(t, 4, report["pruned_keys"])
		require.Equal(t, 2, h.embedCalls())
	})
	t.Run("after another document", func(t *testing.T) {
		first, second := newDoc("alpha", "report", "first"), newDoc("alpha", "report", "one", "two", "three", "four", "five", "six")
		first.ID, second.ID = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
		h, stage := setup(t, first, second)
		replaceDocument(t, h.f.pg, first, "first, changed")
		replaceDocument(t, h.f.pg, second, "new one", "new two")
		stage.MaxChunks = 6
		report, err := h.run(stage)
		require.NoError(t, err)
		require.Equal(t, "chunk or byte limit", report["stopped"])
		require.EqualValues(t, 1, report["staged_documents"])
		require.Equal(t, 1, h.embedCalls(), "only the staged document is paid for")
	})
}
