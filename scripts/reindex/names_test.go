package main

import (
	"context"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

const pumpName = "pump-7\nManual"

// nameAware gives a text with the name a vector that is far from the one of the text alone.
var nameAware = embedFunc(func(_ context.Context, text string) ([]float32, error) {
	vector := embedWith("m", text)
	if strings.HasPrefix(text, pumpName+"\n") {
		vector[0], vector[2] = -vector[0], -vector[2]
	}
	return vector, nil
})

func TestStagingEmbedsWithTheStoredName(t *testing.T) {
	var sent []string
	s := waitStager(embedFunc(func(_ context.Context, text string) ([]float32, error) {
		sent = append(sent, text)
		return embedWith("m", text), nil
	}), 10)
	snap := waitDocument(2)
	_, _, _, err := s.vectors(t.Context(), snap)
	require.NoError(t, err)
	snap.EmbeddedName = pumpName
	chunks, _, embedded, err := s.vectors(t.Context(), snap)
	require.NoError(t, err)
	require.Equal(t, 2, embedded)
	require.Equal(t, []string{"plain text 0", "plain text 1", pumpName + "\nplain text 0", pumpName + "\nplain text 1"}, sent)
	require.Equal(t, "plain text 0", chunks[0].Text, "the stored text has no name")
}

func TestVerifyComputesTheQueriesWithTheStoredName(t *testing.T) {
	for name, passes := range map[string]bool{pumpName: true, "": false} {
		v, staged := computedVerifier(t, nameAware, 2)
		corpus := v.corpus.(snapshotCorpus)
		corpus.snapshot.EmbeddedName = pumpName
		v.corpus = corpus
		for i := range staged {
			vector, err := nameAware(t.Context(), domain.EmbeddingInput(name, staged[i].Text))
			require.NoError(t, err)
			staged[i].Embedding = vector
		}
		require.NoError(t, v.target.(*pcstore.Client).Upsert(t.Context(), "", staged))
		rep, err := v.run(t.Context())
		require.NoError(t, err)
		require.Equal(t, passes, rep.Passed, "%q: %v", name, rep.Failures)
		if !passes {
			require.Contains(t, rep.Failures, "2 of 2 sampled chunks were staged with another model")
		}
	}
}

// A document can get its name after the run has begun, so each one is asked.
func TestPineconeTakesNoDocumentWithAName(t *testing.T) {
	v, _ := computedVerifier(t, nameAware, 2)
	snap := v.corpus.(snapshotCorpus).snapshot
	require.Empty(t, taggedRefusal(true, snap.DocumentRevision))
	snap.EmbeddedName = pumpName
	require.Empty(t, taggedRefusal(false, snap.DocumentRevision))
	require.NotEmpty(t, taggedRefusal(true, snap.DocumentRevision))

	v.corpus, v.taggedTarget = snapshotCorpus{snap}, true
	rep, err := v.run(t.Context())
	require.NoError(t, err)
	require.False(t, rep.Passed)
	require.Equal(t, 1, rep.Coverage.NamedVectors)
	require.Contains(t, rep.Failures, namedRefusal(1))
	require.NotContains(t, strings.Join(rep.Failures, " "), "pump-7")

	var inventory inventoryReport
	require.NoError(t, scanPlan(t.Context(), inventoryCorpus{snapshotCorpus{snap}}, defaultOptions(), targetPlan{store: "pinecone"}, false, &inventory))
	require.Equal(t, []int{1, 0, 0}, []int{inventory.Documents.NamedVectors, inventory.Documents.TaggedVectors, inventory.Plan.DocumentsToStage})
}

type inventoryCorpus struct{ snapshotCorpus }

func (inventoryCorpus) GenerationCheckpoints(context.Context, string, []string) (map[string]pgstore.Checkpoint, error) {
	return nil, nil
}
func (inventoryCorpus) CountOrphanedGenerationDocuments(context.Context, string) (int, error) {
	return 0, nil
}

// setName gives a completed document vectors with a name in PostgreSQL.
func (h *harness) setName(documentID, name string) {
	h.t.Helper()
	_, err := h.f.pg.Pool.Exec(h.t.Context(), `UPDATE documents SET embedded_name=$2 WHERE id=$1`, documentID, name)
	require.NoError(h.t, err)
}

func TestReindexToAnotherModelKeepsTheNames(t *testing.T) {
	h := newModelChange(t, "postgres", nextDims)
	named := h.f.docs[0]
	h.setName(named.ID, pumpName)
	h.stageNewModel("postgres", "")
	target, closeTarget, _, err := h.stores.open(t.Context(), targetSpec{Store: "postgres", Generation: "g2", Dimensions: nextDims})
	require.NoError(t, err)
	defer closeTarget()
	model := &meaningModel{name: nextModel, dims: nextDims}
	for i, doc := range h.f.docs[:2] {
		name := []string{pumpName, ""}[i]
		for _, chunk := range h.f.chunks[doc.ID] {
			want, embedErr := model.Embed(t.Context(), domain.EmbeddingInput(name, chunk.Text))
			require.NoError(t, embedErr)
			records, fetchErr := target.Fetch(t.Context(), []string{string(chunk.ID)})
			require.NoError(t, fetchErr)
			require.Equal(t, want, records[string(chunk.ID)].Embedding)
			require.Equal(t, chunk.Text, records[string(chunk.ID)].Text)
		}
	}
	report, err := h.run(computedOptions())
	require.NoError(t, err, "%v", report["failures"])
	_, err = h.run(options{Generation: "g2", Activate: true, Apply: true})
	require.NoError(t, err)
	names, err := h.f.pg.EmbeddedNames(t.Context(), []domain.DocumentID{domain.DocumentID(named.ID)})
	require.NoError(t, err)
	require.Equal(t, pumpName, names[domain.DocumentID(named.ID)])
}

func TestReindexToPineconeIsRefusedBeforeItCosts(t *testing.T) {
	h := newModelChange(t, "postgres", nextDims)
	h.setName(h.f.docs[0].ID, pumpName)
	model := h.useModel(nextModel, nextDims)
	opts := options{Generation: "g2", Profile: h.profileFile("target.json", h.deps.cfg.EmbeddingSettings()), TargetStore: "pinecone", TargetIndex: stagedIndex, MaxEmbedCalls: 1000}
	report, err := h.run(opts)
	require.NoError(t, err)
	require.Contains(t, report["blockers"], namedRefusal(1))
	opts.Apply = true
	_, err = h.run(opts)
	require.ErrorContains(t, err, namedRefusal(1))
	require.Zero(t, model.calls.Load())
	require.Empty(t, h.stores.indexes[stagedIndex])
	row, err := h.f.pg.Generation(t.Context(), "g2")
	require.NoError(t, err)
	require.Nil(t, row, "nothing is registered")
}
