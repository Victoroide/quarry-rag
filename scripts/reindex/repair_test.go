package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/google/uuid"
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

// switchToNewModel stages g2 with another model, makes it active and returns the
// options that stage the old target again under its freeze. liveStore holds the
// old target.
func switchToNewModel(t *testing.T, h *harness, liveStore string) options {
	t.Helper()
	ctx, f := t.Context(), h.f
	h.attestSource()
	report := h.stagePinecone("g2", "quarry-g2", newModel, f.completedChunks())
	require.Equal(t, true, report["complete"])
	require.NoError(t, f.pg.FreezeWriters(ctx, "g2"))
	require.NoError(t, f.pg.RecordVerification(ctx, "g2", "digest", json.RawMessage(`{}`)))
	require.NoError(t, f.pg.ActivateGeneration(ctx, "g2", "digest", 0))
	require.NoError(t, f.pg.ThawWriters(ctx))
	h.deps.cfg.VectorStore, h.deps.cfg.PineconeIndexName, h.deps.cfg.VectorGeneration = "pinecone", "quarry-g2", "g2"
	h.deps.cfg.OpenAIEmbeddingModel = newModel
	f.pg.SetVectorGeneration("g2")
	h.embed = nil // Count only the calls made for the way back.

	back := options{Generation: "legacy", TargetStore: liveStore, Apply: true, Profile: h.profileFile("back.json", testProfile(sourceModel))}
	if liveStore == "pinecone" {
		back.TargetIndex = "quarry"
	}
	return back
}

// ingestWhileActive adds a document whose vectors only the active g2 receives.
func ingestWhileActive(t *testing.T, h *harness, d docSpec) {
	t.Helper()
	chunks := insertDoc(t, h.f.pg, d)
	h.f.docs = append(h.f.docs, d)
	h.f.chunks[d.ID] = chunks
	require.NoError(t, pcstore.NewClientForIndex(h.stores.index("quarry-g2"), testConfig(), "").Upsert(t.Context(), "", sourceChunks(d, chunks, newModel)))
}

func (h *harness) oldTarget(liveStore string) vectorTarget {
	if liveStore == "pinecone" {
		return pineconeStore{pcstore.NewClientForIndex(h.stores.index("quarry"), testConfig(), "")}
	}
	return h.f.legacy
}

func TestSwitchBackEmbedsOnlyTheChunksTheOldTargetLacks(t *testing.T) {
	for _, liveStore := range []string{"postgres", "pinecone"} {
		t.Run(liveStore, func(t *testing.T) {
			f := newFixture(t)
			h := newHarness(t, f, liveStore)
			back := switchToNewModel(t, h, liveStore)
			held := f.completedChunks()
			ingestWhileActive(t, h, newDoc("alpha", "note", "Written after the switch to the new model."))
			require.NoError(t, f.pg.FreezeWriters(t.Context(), "legacy"))

			back.MaxEmbedCalls = 1
			report, err := h.run(back)
			require.NoError(t, err)
			require.Equal(t, true, report["complete"], "%v", report)
			require.EqualValues(t, held, report["copied_chunks"])
			require.EqualValues(t, 1, report["embedded_chunks"])
			require.Equal(t, 1, h.embedCalls())
			requireTargetMatches(t, f.pg, h.oldTarget(liveStore), sourceModel)
		})
	}
}

func TestSwitchBackReusesTaggedDocuments(t *testing.T) {
	for _, liveStore := range []string{"postgres", "pinecone"} {
		t.Run(liveStore, func(t *testing.T) {
			f := newFixture(t)
			f.add(t, newTaggedDoc("alpha", "note", "A tagged document of the old target.", "Its second chunk."))
			h := newHarness(t, f, liveStore)
			back := switchToNewModel(t, h, liveStore)
			require.NoError(t, f.pg.FreezeWriters(t.Context(), "legacy"))

			report, err := h.run(back)
			require.NoError(t, err)
			require.Equal(t, true, report["complete"], "each store has its own keys for tagged documents: %v", report)
			require.EqualValues(t, f.completedChunks(), report["copied_chunks"])
			require.Zero(t, h.embedCalls())
		})
	}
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

// TestIDUsedAgainDuringStagingKeepsNoEarlierText deletes a document while its vectors are computed, and stores another
// one under its ID.
func TestIDUsedAgainDuringStagingKeepsNoEarlierText(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	replaced := f.docs[0]
	replace := sync.OnceFunc(func() { replaceDocument(t, f.pg, replaced, "a text of another document") })
	h.deps.newEmbedder = func(context.Context, domain.EmbeddingProfile) (domain.EmbeddingProvider, error) {
		return embedFunc(func(_ context.Context, text string) ([]float32, error) {
			if text == replaced.Texts[0] {
				replace()
			}
			return embedWith(newModel, text), nil
		}), nil
	}
	stage := options{Generation: "g2", TargetStore: "postgres", Apply: true, MaxEmbedCalls: 100, Profile: h.profileFile("g2.json", testProfile(newModel))}
	report, err := h.run(stage)
	require.NoError(t, err)
	requireNoPendingWrite(t, f, "g2")
	var earlier int
	require.NoError(t, f.pg.Pool.QueryRow(t.Context(), `SELECT count(*) FROM chunk_vectors_g2 WHERE text=ANY($1)`, replaced.Texts).Scan(&earlier))
	require.Zero(t, earlier, "no text of a deleted document stays")
	require.EqualValues(t, 1, report["vanished_documents"])
	require.EqualValues(t, 1, report["missing_documents"], "the next run stages the document that has the ID now")
	require.Equal(t, false, report["complete"])

	report, err = h.run(stage)
	require.NoError(t, err)
	require.EqualValues(t, 1, report["staged_documents"])
	require.Equal(t, true, report["complete"])
	target, err := pgstore.OpenGenerationVectorStore(t.Context(), f.pg, testDims, "g2")
	require.NoError(t, err)
	requireTargetMatches(t, f.pg, target, newModel)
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

func TestSwitchBackEmbedsRecordsItCannotTrust(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "pinecone")
	index := h.stores.index("quarry")
	doc := f.docs[0]
	key := func(i int) string { return string(f.chunks[doc.ID][i].ID) }
	back := switchToNewModel(t, h, "pinecone")
	updateHostedRecord(t, index, key(0), func(record *pinecone.Vector) {
		record.Metadata.Fields["text"] = structpb.NewStringValue("an earlier text of this chunk")
	})
	updateHostedRecord(t, index, key(1), func(record *pinecone.Vector) {
		record.Metadata.Fields[domain.VectorIncarnationKey] = structpb.NewStringValue(uuid.NewString())
	})
	// A record with a proven vector and a label that PostgreSQL does not confirm.
	updateHostedRecord(t, index, key(2), func(record *pinecone.Vector) {
		record.Metadata.Fields[domain.LayoutPagesKey] = structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("3")}})
	})
	zero, invalid := make([]float32, testDims), string(f.chunks[f.docs[1].ID][0].ID)
	updateHostedRecord(t, index, invalid, func(record *pinecone.Vector) { record.Values = &zero })
	require.NoError(t, f.pg.FreezeWriters(t.Context(), "legacy"))

	report, err := h.run(back)
	require.NoError(t, err)
	require.Equal(t, "embedding call budget", report["stopped"])
	require.Zero(t, h.embedCalls(), "no call is made without a budget")

	back.MaxEmbedCalls = 3
	report, err = h.run(back)
	require.NoError(t, err)
	require.Equal(t, true, report["complete"], "%v", report)
	require.Equal(t, 3, h.embedCalls(), "the other text, the other incarnation and the zero vector")
	target := h.oldTarget("pinecone")
	requireTargetMatches(t, f.pg, target, sourceModel)
	got, err := target.Fetch(t.Context(), []string{key(2)})
	require.NoError(t, err)
	require.NotContains(t, got[key(2)].Metadata, domain.LayoutPagesKey, "labels come from PostgreSQL, so verification can pass")
}

func TestVectorsOfATargetThatWasNeverActiveAreNotReused(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	// The index was used before: it holds the same keys and texts with another model.
	client := pcstore.NewClientForIndex(h.stores.index("quarry-g2"), testConfig(), "")
	for _, d := range f.docs {
		if d.Status == "completed" {
			require.NoError(t, client.Upsert(t.Context(), "", sourceChunks(d, f.chunks[d.ID], sourceModel)))
		}
	}
	report := h.stagePinecone("g2", "quarry-g2", newModel, f.completedChunks())
	require.Equal(t, true, report["complete"])
	require.EqualValues(t, f.completedChunks(), report["embedded_chunks"])
	requireTargetMatches(t, f.pg, pineconeStore{client}, newModel)
}

func TestTargetVectorsReusable(t *testing.T) {
	profile := testProfile(sourceModel)
	revised := profile
	revised.ModelRevision = "rev-2"
	wider := profile
	wider.Dimensions = 8
	require.True(t, targetVectorsReusable(&pgstore.Generation{EverActive: true, Profile: profile}, profile))
	require.False(t, targetVectorsReusable(nil, profile))
	require.False(t, targetVectorsReusable(&pgstore.Generation{Profile: profile}, profile), "never active")
	for name, recorded := range map[string]domain.EmbeddingProfile{"model": testProfile(newModel), "revision": revised, "dimensions": wider} {
		require.False(t, targetVectorsReusable(&pgstore.Generation{EverActive: true, Profile: recorded}, profile), name)
	}
}

// unreadableTarget cannot return its own records.
type unreadableTarget struct{ vectorTarget }

func (unreadableTarget) Fetch(context.Context, []string) (map[string]domain.Chunk, error) {
	return nil, errInjected
}

func TestUnreadableOldTargetCostsNoEmbeddingCall(t *testing.T) {
	f := newFixture(t)
	target := pgTarget(t, f.pg, "g2")
	embedder := &countingEmbedder{model: sourceModel}
	s := f.stager(t, "g2", unreadableTarget{target}, sourceModel, nil, embedder)
	s.reuseTarget = true
	_, err := s.run(t.Context())
	require.ErrorIs(t, err, errInjected)
	require.Zero(t, embedder.calls.Load())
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

// refusingTarget refuses every write for certain.
type refusingTarget struct{ vectorTarget }

func (refusingTarget) Upsert(context.Context, string, []domain.Chunk) error {
	return pgstore.ErrTargetWriteRefused
}

// uncheckableCorpus cannot tell whether a document still exists.
type uncheckableCorpus struct{ corpus }

func (c uncheckableCorpus) LoadDocumentSnapshotBounded(ctx context.Context, id string, maxChunks int, maxBytes int64) (*pgstore.DocumentSnapshot, error) {
	if maxChunks == 0 {
		return nil, errInjected
	}
	return c.corpus.LoadDocumentSnapshotBounded(ctx, id, maxChunks, maxBytes)
}

func TestRefusedWriteIsNotSkippedWhenTheDocumentCannotBeChecked(t *testing.T) {
	f := newFixture(t)
	s := f.stager(t, "g2", refusingTarget{pgTarget(t, f.pg, "g2")}, sourceModel, nil, &countingEmbedder{model: sourceModel})
	s.corpus = uncheckableCorpus{s.corpus}
	report, err := s.run(t.Context())
	require.ErrorIs(t, err, pgstore.ErrTargetWriteRefused)
	require.ErrorIs(t, err, errInjected)
	require.Zero(t, report.Vanished)
	require.False(t, report.Complete)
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
