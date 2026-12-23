package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const newModel = "model-b"

// requireNoPendingWrite proves that nothing is left for an operator to confirm.
func requireNoPendingWrite(t *testing.T, f *fixture, generation string) {
	t.Helper()
	row, err := f.pg.Generation(t.Context(), generation)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.False(t, row.PendingWrite, "a refused write leaves nothing to confirm")
}

func TestDocumentDeletedDuringStagingIsSkipped(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	deleted := f.docs[0]
	h.deps.newEmbedder = func(context.Context, domain.EmbeddingProfile) (domain.EmbeddingProvider, error) {
		return embedFunc(func(ctx context.Context, text string) ([]float32, error) {
			if text == deleted.Texts[0] {
				if _, err := f.pg.Pool.Exec(ctx, `DELETE FROM documents WHERE id=$1`, deleted.ID); err != nil {
					return nil, err
				}
			}
			return embedWith(newModel, text), nil
		}), nil
	}
	stage := options{Generation: "g2", TargetStore: "postgres", Apply: true, MaxEmbedCalls: 100, Profile: h.profileFile("g2.json", testProfile(newModel))}
	report, err := h.run(stage)
	require.NoError(t, err)
	requireNoPendingWrite(t, f, "g2")
	require.EqualValues(t, 1, report["vanished_documents"])
	require.EqualValues(t, 3, report["staged_documents"], "the run goes on with the next document")
	require.Equal(t, true, report["complete"])
	target, err := pgstore.OpenGenerationVectorStore(t.Context(), f.pg, testDims, "g2")
	require.NoError(t, err)
	requireTargetMatches(t, f.pg, target, newModel)

	report, err = h.run(stage)
	require.NoError(t, err)
	require.EqualValues(t, 3, report["current_documents"])
}

func TestOversizedRecordIsReportedAndLeavesNothingToConfirm(t *testing.T) {
	f := newFixture(t)
	big := newDoc("alpha", "report", strings.Repeat("oversized ", 5000))
	f.add(t, big)
	h := newHarness(t, f, "postgres")
	h.attestSource()
	stage := options{Generation: "g2", TargetStore: "pinecone", TargetIndex: "quarry-g2", Apply: true, Profile: h.profileFile("g2.json", testProfile(sourceModel))}
	for range 2 {
		_, err := h.run(stage)
		require.ErrorIs(t, err, pcstore.ErrMetadataTooLarge)
		require.ErrorContains(t, err, big.ID)
		requireNoPendingWrite(t, f, "g2")
	}
}

func TestFailedVerificationOpensTheDamagedDocumentsAgain(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	h.attestSource()
	stage := options{Generation: "g2", TargetStore: "pinecone", TargetIndex: "quarry-g2", Apply: true, Profile: h.profileFile("g2.json", testProfile(sourceModel))}
	_, err := h.run(stage)
	require.NoError(t, err)
	index := h.stores.index("quarry-g2")
	require.NoError(t, index.DeleteVectorsByID(t.Context(), []string{string(f.chunks[f.docs[0].ID][1].ID)}))
	require.NoError(t, f.pg.FreezeWriters(t.Context(), "g2"))

	apply := verifyOptions("g2")
	apply.Apply = true
	report, err := h.run(apply)
	require.ErrorIs(t, err, errNotVerified)
	require.Contains(t, fmt.Sprint(report["failures"]), "1 expected keys are missing from the target")

	report, err = h.run(stage)
	require.NoError(t, err)
	require.Equal(t, true, report["complete"])
	require.EqualValues(t, 1, report["staged_documents"], "exactly the damaged document is staged again")
	require.EqualValues(t, 3, report["current_documents"])
	requireTargetMatches(t, f.pg, pineconeStore{pcstore.NewClientForIndex(index, testConfig(), "")}, sourceModel)
	report, err = h.run(apply)
	require.NoError(t, err, "%v", report["failures"])
	require.Equal(t, true, report["recorded"])
}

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

// answeringIndex answers every upsert with a fixed error.
type answeringIndex struct {
	*pcstore.MemoryIndex
	answers []error
	calls   int
}

func (a *answeringIndex) UpsertVectors(context.Context, []*pinecone.Vector) (uint32, error) {
	err := a.answers[min(a.calls, len(a.answers)-1)]
	a.calls++
	return 0, err
}

func TestOnlyAnAnsweredRefusalClearsTheTargetWrite(t *testing.T) {
	refused := status.Error(codes.InvalidArgument, "record rejected")
	for name, tc := range map[string]struct {
		answers []error
		pending bool
	}{
		"refused":                    {[]error{refused}, false},
		"timeout":                    {[]error{status.Error(codes.DeadlineExceeded, "no answer")}, true},
		"connection lost":            {[]error{status.Error(codes.Unavailable, "connection reset")}, true},
		"timeout, then a refusal":    {[]error{status.Error(codes.DeadlineExceeded, "no answer"), refused}, true},
		"fewer records than sent":    {[]error{nil}, true},
		"unknown error of the index": {[]error{errInjected}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			h := newHarness(t, f, "postgres")
			h.attestSource()
			index := &answeringIndex{MemoryIndex: h.stores.index("quarry-g2"), answers: tc.answers}
			open := h.deps.open
			h.deps.open = func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
				if spec.Generation != "g2" {
					return open(ctx, spec)
				}
				cfg := testConfig()
				cfg.PineconeMaxAttempts = 3
				return pineconeStore{pcstore.NewClientForIndex(index, cfg, spec.Target+"-host")}, func() {}, spec.Target + "-host", nil
			}
			_, err := h.run(options{Generation: "g2", TargetStore: "pinecone", TargetIndex: "quarry-g2", Apply: true, Profile: h.profileFile("g2.json", testProfile(sourceModel))})
			require.Error(t, err)
			require.Equal(t, 1, index.calls, "a write is never repeated behind the journal")
			if tc.pending {
				require.NotErrorIs(t, err, pgstore.ErrTargetWriteRefused)
				require.ErrorContains(t, err, pendingTargetWrite(t, f, "g2").String())
				return
			}
			require.ErrorIs(t, err, pgstore.ErrTargetWriteRefused)
			requireNoPendingWrite(t, f, "g2")
		})
	}
}

func TestLostAnswerForADeletedDocumentStopsTheRun(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	h.attestSource()
	h.deps = trapTargetResponse(h.deps, "g2", lostTargetResponse{upsert: func(chunks []domain.Chunk) {
		_, err := f.pg.Pool.Exec(t.Context(), `DELETE FROM documents WHERE id=$1`, string(chunks[0].DocumentID))
		require.NoError(t, err)
	}})
	_, err := h.run(options{Generation: "g2", TargetStore: "pinecone", TargetIndex: "quarry-g2", Apply: true, Profile: h.profileFile("g2.json", testProfile(sourceModel))})
	require.ErrorIs(t, err, errTargetResponseLost)
	pendingTargetWrite(t, f, "g2")
}

func TestOnlyAppliedVerificationOpensDocumentsAgain(t *testing.T) {
	zero := make([]float32, testDims)
	for name, damage := range map[string]func(*pinecone.Vector){
		"invalid vector": func(record *pinecone.Vector) { record.Values = &zero },
		"different record": func(record *pinecone.Vector) {
			record.Metadata.Fields["collection"] = structpb.NewStringValue("another")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, f, apply := approvedGeneration(t)
			index := h.stores.index("quarry-g2")
			updateHostedRecord(t, index, string(f.chunks[f.docs[1].ID][0].ID), damage)
			ids := []string{f.docs[0].ID, f.docs[1].ID, f.docs[2].ID, f.docs[3].ID}
			before, err := f.pg.GenerationCheckpoints(t.Context(), "g2", ids)
			require.NoError(t, err)

			preview := apply
			preview.Apply = false
			report, err := h.run(preview)
			require.ErrorIs(t, err, errNotVerified)
			require.NotContains(t, report, "reopened_documents")
			after, err := f.pg.GenerationCheckpoints(t.Context(), "g2", ids)
			require.NoError(t, err)
			require.Equal(t, before, after, "a verification without -apply changes nothing")

			report, err = h.run(apply)
			require.ErrorIs(t, err, errNotVerified)
			require.EqualValues(t, 1, report["reopened_documents"])
			require.Contains(t, fmt.Sprint(report["failures"]), "stage from the beginning, then verify again")
			after, err = f.pg.GenerationCheckpoints(t.Context(), "g2", ids)
			require.NoError(t, err)
			for id, cp := range after {
				require.Equal(t, id != f.docs[1].ID, cp.Complete, id)
			}
			h.stagePinecone("g2", "quarry-g2", sourceModel, 0)
			requireTargetMatches(t, f.pg, pineconeStore{pcstore.NewClientForIndex(index, testConfig(), "")}, sourceModel)
			_, err = h.run(apply)
			require.NoError(t, err)
		})
	}
}
