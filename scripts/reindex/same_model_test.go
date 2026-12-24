package main

import (
	"context"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

// embedMissing stages g2 under the recorded profile of the live index, which lacks
// the vectors of 60 chunks at that time, while the provider serves the given model.
func embedMissing(t *testing.T, store, index, served string) *harness {
	t.Helper()
	h := newModelChange(t, "postgres", liveDims)
	h.deps.cfg = modelSettings(h.deps.cfg, liveModel, liveDims)
	profile := h.profileFile("source.json", h.deps.cfg.EmbeddingSettings())
	_, err := h.run(options{Attest: true, Apply: true, Profile: profile})
	require.NoError(t, err)
	exec := func(sql string) {
		t.Helper()
		_, execErr := h.f.pg.Pool.Exec(t.Context(), sql)
		require.NoError(t, execErr)
	}
	exec(`CREATE TABLE away AS SELECT * FROM chunk_vectors ORDER BY chunk_id LIMIT 60`)
	exec(`DELETE FROM chunk_vectors WHERE chunk_id IN (SELECT chunk_id FROM away)`)
	h.useModel(served, liveDims)
	report, err := h.run(options{Generation: "g2", Profile: profile, TargetStore: store, TargetIndex: index, Apply: true, MaxEmbedCalls: 60})
	require.NoError(t, err)
	require.EqualValues(t, 60, report["embedded_chunks"])
	require.EqualValues(t, 180, report["copied_chunks"])
	exec(`INSERT INTO chunk_vectors SELECT * FROM away`)
	require.NoError(t, h.f.pg.FreezeWriters(t.Context(), "g2"))
	h.deps.newEmbedder = func(context.Context, domain.EmbeddingProfile) (domain.EmbeddingProvider, error) {
		t.Error("the comparison needs no call")
		return nil, nil
	}
	return h
}

func TestVerifyComparesStagedAndLiveVectorsOfOneModel(t *testing.T) {
	const changed = " of 50 sampled chunks have a staged vector of another model than their live vector, although both indexes record the same model: if the provider changed the model under its name, stage a new generation whose profile has another model_revision"
	opts := computedOptions()
	opts.MaxEmbedCalls = 0
	for _, tc := range []struct{ name, store, index string }{{"PostgreSQL", "postgres", ""}, {"Pinecone", "pinecone", stagedIndex}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("the provider changed the model under its name", func(t *testing.T) {
				h := embedMissing(t, tc.store, tc.index, "changed")
				report, err := h.run(opts)
				require.ErrorIs(t, err, errNotVerified)
				require.Len(t, report["failures"], 1, "nothing else shows it at this recall")
				require.Regexp(t, `^[1-9]\d*`+changed+`$`, report["failures"].([]any)[0])
				requireApprovalCleared(t, h.f, pgstore.StateStaging)
			})
			t.Run("the model is the same", func(t *testing.T) {
				h := embedMissing(t, tc.store, tc.index, liveModel)
				report, err := h.run(opts)
				require.NoError(t, err, "%v", report["failures"])
				require.Equal(t, true, report["recorded"])
				require.EqualValues(t, 0, report["sample"].(map[string]any)["embedding_calls"])
			})
		})
	}
}

// TestAnotherRevisionReplacesAChangedModel follows the advice of the failure.
func TestAnotherRevisionReplacesAChangedModel(t *testing.T) {
	h := embedMissing(t, "postgres", "", "changed")
	require.NoError(t, h.f.pg.ThawWriters(t.Context()))
	settings := *h.deps.cfg
	settings.EmbeddingModelRevision = "rev-2"
	h.deps.cfg = &settings
	h.useModel("changed", liveDims)
	report, err := h.run(options{Generation: "g3", Profile: h.profileFile("changed.json", settings.EmbeddingSettings()), Apply: true, MaxEmbedCalls: 1000})
	require.NoError(t, err)
	require.EqualValues(t, 240, report["embedded_chunks"])
	require.NoError(t, h.f.pg.FreezeWriters(t.Context(), "g3"))
	opts := computedOptions()
	opts.Generation = "g3"
	report, err = h.run(opts)
	require.NoError(t, err, "%v", report["failures"])
	require.Equal(t, true, report["recorded"])
}

func TestForeignVectorsLeavesOtherFaultsToTheCoverage(t *testing.T) {
	v, staged := computedVerifier(t, nil, 0)
	v.profile = v.sourceProfile
	inputs := []embedInput{{text: staged[0].Text}, {text: staged[1].Text}}
	ids := []string{string(staged[0].ID), string(staged[1].ID)}
	count := func(first []float32, text string) int {
		t.Helper()
		changed := staged[0]
		changed.Embedding, changed.Text = first, text
		v.target = scriptedFetch{records: map[string]domain.Chunk{ids[0]: changed}}
		foreign, err := v.foreignVectors(t.Context(), ids, inputs, [][]float32{{1, 0, 0, 0}, {1, 0, 0, 0}})
		require.NoError(t, err)
		return foreign
	}
	text := staged[0].Text
	require.Equal(t, 0, count([]float32{1, 0.48, 0, 0}, text), "similarity 0.901")
	require.Equal(t, 1, count([]float32{1, 0.49, 0, 0}, text), "similarity 0.898")
	require.Equal(t, 0, count([]float32{0, 0, 0, 0}, text), "invalid")
	require.Equal(t, 0, count([]float32{0, 1, 0, 0}, "another text"), "different")
}

type scriptedFetch struct {
	vectorReader
	records map[string]domain.Chunk
}

func (s scriptedFetch) Fetch(context.Context, []string) (map[string]domain.Chunk, error) {
	return s.records, nil
}
