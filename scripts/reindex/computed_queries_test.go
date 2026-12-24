package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

const noQueryVectorsText = "the live vectors come from another or an unknown model: pass -max-embed-calls with at least -sample-size, or -query-fixtures"

// meaningModel is a stand-in for one embedding model. It gives texts of one topic
// near vectors, as every model does, but in a space of its own, so that two of
// them agree on rankings and never on vectors.
type meaningModel struct {
	name  string
	dims  int
	calls atomic.Int32
}

const meaningSize = 32

// spread returns n values between -1 and 1 that depend only on the seed.
func spread(seed string, n int) []float64 {
	out := make([]float64, 0, n+3)
	for block := 0; len(out) < n; block++ {
		sum := sha256.Sum256(fmt.Appendf(nil, "%s|%d", seed, block))
		for i := 0; i < len(sum); i += 8 {
			out = append(out, float64(binary.BigEndian.Uint64(sum[i:]))/(1<<63)-1)
		}
	}
	return out[:n]
}

func (m *meaningModel) Embed(_ context.Context, text string) ([]float32, error) {
	m.calls.Add(1)
	topic, _, _ := strings.Cut(text, ":")
	shared, own := spread("topic "+topic, meaningSize), spread("text "+text, meaningSize)
	space := spread("model "+m.name, m.dims*meaningSize)
	out := make([]float32, m.dims)
	for i := range out {
		sum := 0.0
		for j := range meaningSize {
			sum += space[i*meaningSize+j] * (0.7*shared[j] + own[j])
		}
		out[i] = float32(sum)
	}
	return out, nil
}

func modelSettings(cfg *config.Config, model string, dims int) *config.Config {
	changed := *cfg
	changed.OpenAIEmbeddingModel, changed.EmbeddingDimensions = model, dims
	return &changed
}

const (
	liveModel, nextModel = "old", "new"
	liveDims, nextDims   = 64, 96
	liveIndex            = "quarry"
	stagedIndex          = "quarry-g2"
)

// newModelChange stores 240 chunks with vectors of the old model and configures
// only the new one, as an operator does who follows the reindex procedure.
func newModelChange(t *testing.T, liveStore string, dims int) *harness {
	t.Helper()
	sizes := slices.Repeat([]int{8}, 30)
	return newModelChangeOf(t, liveStore, dims, sizes...)
}

// newModelChangeOf does the same for documents with the given numbers of chunks.
func newModelChangeOf(t *testing.T, liveStore string, dims int, sizes ...int) *harness {
	t.Helper()
	pg := vectorDB(t)
	legacy, err := pgstore.NewVectorStore(t.Context(), pg, liveDims)
	require.NoError(t, err)
	f := &fixture{pg: pg, legacy: legacy, chunks: map[string][]domain.Chunk{}}
	h := &harness{t: t, f: f, dir: t.TempDir()}
	h.stores = &stores{pg: pg, indexes: map[string]*pcstore.MemoryIndex{}, dims: map[string]int{liveIndex: liveDims, stagedIndex: dims}}
	h.deps = deps{cfg: modelSettings(liveConfig(liveStore), nextModel, dims), pg: pg, open: h.stores.open, readProfile: readProfileFile}
	h.useModel(nextModel, dims)

	live, closeLive, host, err := h.stores.open(t.Context(), targetSpec{Store: liveStore, Target: liveIndex, Generation: domain.LegacyGeneration, Dimensions: liveDims})
	require.NoError(t, err)
	defer closeLive()
	old := &meaningModel{name: liveModel, dims: liveDims}
	for i, size := range sizes {
		var texts []string
		for j := range size {
			texts = append(texts, fmt.Sprintf("topic%d: sentence %d of document %d about archives", j%4, j, i))
		}
		doc := newDoc("alpha", "report", texts...)
		chunks := insertDoc(t, pg, doc)
		f.docs, f.chunks[doc.ID] = append(f.docs, doc), chunks
		rows := sourceChunks(doc, chunks, sourceModel)
		for k := range rows {
			rows[k].Embedding, err = old.Embed(t.Context(), rows[k].Text)
			require.NoError(t, err)
		}
		require.NoError(t, live.Upsert(t.Context(), "", rows))
	}
	store, target := h.deps.cfg.VectorTarget()
	require.NoError(t, pg.PinVectorGeneration(t.Context(), domain.LegacyGeneration, store, target, host, h.deps.cfg.EmbeddingSettings()))
	return h
}

// useModel lets the configured provider answer with the vectors of a model and
// returns it, so that a test can count the calls from here on.
func (h *harness) useModel(name string, dims int) *meaningModel {
	m := &meaningModel{name: name, dims: dims}
	h.deps.newEmbedder = func(context.Context, domain.EmbeddingProfile) (domain.EmbeddingProvider, error) { return m, nil }
	return m
}

// stageNewModel stages g2 under the configured profile and freezes the writers.
func (h *harness) stageNewModel(store, index string) {
	h.t.Helper()
	profile := h.profileFile("target.json", h.deps.cfg.EmbeddingSettings())
	report, err := h.run(options{Generation: "g2", Profile: profile, TargetStore: store, TargetIndex: index, Apply: true, MaxEmbedCalls: 1000})
	require.NoError(h.t, err)
	require.Equal(h.t, true, report["complete"])
	require.NoError(h.t, h.f.pg.FreezeWriters(h.t.Context(), "g2"))
}

func computedOptions() options {
	return options{Generation: "g2", Verify: true, Apply: true, SampleSize: 50, TopK: 10, ScopeDocuments: 5, MinRecall: 0.5, MaxP95: time.Minute, MaxEmbedCalls: 50}
}

func TestVerifyComputesTheQueriesOfANewModel(t *testing.T) {
	for _, tc := range []struct {
		name, live, target, index string
		dims                      int
	}{
		{name: "other length", live: "postgres", target: "postgres", dims: nextDims},
		{name: "same length", live: "postgres", target: "postgres", dims: liveDims},
		{name: "Pinecone as source", live: "pinecone", target: "postgres", dims: nextDims},
		{name: "Pinecone as target", live: "postgres", target: "pinecone", index: stagedIndex, dims: nextDims},
		{name: "Pinecone on both sides", live: "pinecone", target: "pinecone", index: stagedIndex, dims: nextDims},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newModelChange(t, tc.live, tc.dims)
			h.stageNewModel(tc.target, tc.index)
			model := h.useModel(nextModel, tc.dims)

			report, err := h.run(computedOptions())
			require.NoError(t, err, "%v", report["failures"])
			require.Equal(t, true, report["recorded"])
			require.EqualValues(t, 50, model.calls.Load())
			sample := report["sample"].(map[string]any)
			require.Equal(t, "computed", sample["query_vectors"])
			require.EqualValues(t, 50, sample["embedding_calls"])
			require.EqualValues(t, 50, sample["queries"])
			require.Equal(t, 1.0, sample["self_hit_rate"])
			require.Equal(t, true, sample["source_profile_query_only"])
			require.NotContains(t, sample, "source_profile_hash", "the settings of the new model did not write the live vectors")
			require.NotContains(t, sample, "chunk_ids")

			activated, err := h.run(options{Generation: "g2", Activate: true, Apply: true})
			require.NoError(t, err)
			require.Equal(t, "g2", activated["active_generation"])
		})
	}
}

func TestVerifyRefusesATargetOfAnotherModel(t *testing.T) {
	h := newModelChange(t, "postgres", liveDims)
	h.useModel("wrong", liveDims)
	h.stageNewModel("postgres", "")
	h.useModel(nextModel, liveDims)

	opts := computedOptions()
	opts.MinRecall = 0.01
	report, err := h.run(opts)
	require.ErrorIs(t, err, errNotVerified)
	require.Equal(t, []any{"50 of 50 sampled chunks were staged with another model"}, report["failures"], "nothing else shows the wrong model at this recall")
	require.Equal(t, false, report["recorded"])
	requireApprovalCleared(t, h.f, pgstore.StateStaging)
	_, err = h.run(options{Generation: "g2", Activate: true, Apply: true})
	require.ErrorContains(t, err, "must be verified")
}

func TestVerifyComputesQueriesForARecordedSource(t *testing.T) {
	h := newModelChange(t, "postgres", nextDims)
	target := h.deps.cfg
	h.deps.cfg = modelSettings(target, liveModel, liveDims)
	_, err := h.run(options{Attest: true, Apply: true, Profile: h.profileFile("source.json", h.deps.cfg.EmbeddingSettings())})
	require.NoError(t, err)
	h.deps.cfg = target
	h.stageNewModel("postgres", "")
	model := h.useModel(nextModel, nextDims)

	report, err := h.run(computedOptions())
	require.NoError(t, err, "%v", report["failures"])
	require.EqualValues(t, 50, model.calls.Load())
	require.NotContains(t, report["sample"], "source_profile_query_only")
	before := approvalEvidence(t, h.f)

	// Neither calls nor a file: the approval above has to survive.
	opts := computedOptions()
	opts.MaxEmbedCalls = 0
	var out bytes.Buffer
	require.EqualError(t, h.runTo(opts, &out), noQueryVectorsText)
	require.Empty(t, out.String())
	requireStillApproved(t, h.f, before)
}

func TestVerifyWithoutQueryVectorsKeepsTheApproval(t *testing.T) {
	h, f, apply := approvedQueryOnlyGeneration(t)
	before := approvalEvidence(t, f)
	active, err := f.pg.VectorState(t.Context())
	require.NoError(t, err)
	opened := h.stores.opened
	apply.QueryFixtures = ""
	var out bytes.Buffer

	err = h.runTo(apply, &out)
	requireBareApplyError(t, err, out.String())
	require.EqualError(t, err, noQueryVectorsText)
	require.Equal(t, opened, h.stores.opened, "no store was opened")
	requireStillApproved(t, f, before)
	require.Equal(t, before, approvalEvidence(t, f), "the generation is unchanged")
	after, err := f.pg.VectorState(t.Context())
	require.NoError(t, err)
	require.Equal(t, active, after)
}

// TestVerifyPreviewWithoutQueryVectors covers the call that a writer of a fixture
// file makes first: it names the chunks, the source profile and both flags.
func TestVerifyPreviewWithoutQueryVectors(t *testing.T) {
	h := newModelChange(t, "postgres", liveDims)
	h.stageNewModel("postgres", "")
	model := h.useModel(nextModel, liveDims)
	opts := computedOptions()
	opts.Apply, opts.MaxEmbedCalls = false, 0
	report, err := h.run(opts)
	require.ErrorIs(t, err, errNotVerified)
	require.Contains(t, report["failures"], noQueryVectorsText)
	sample := report["sample"].(map[string]any)
	require.Len(t, sample["chunk_ids"], 50)
	require.NotEmpty(t, sample["source_profile_hash"])
	require.NotContains(t, sample, "query_vectors")
	require.Zero(t, model.calls.Load())

	// The settings of the new model cannot open the live index of another length.
	h.deps.cfg = modelSettings(h.deps.cfg, nextModel, nextDims)
	err = h.runTo(opts, io.Discard)
	require.ErrorContains(t, err, noQueryVectorsText)
	require.ErrorContains(t, err, "embedding dimension mismatch: existing 64, configured 96")
}

func TestVerifyOfTheSameModelNeedsNoCalls(t *testing.T) {
	h, _, apply := approvedGeneration(t)
	h.deps.newEmbedder = func(context.Context, domain.EmbeddingProfile) (domain.EmbeddingProvider, error) {
		t.Fatal("the stored vectors serve both sides")
		return nil, nil
	}
	apply.MaxEmbedCalls = 50
	report, err := h.run(apply)
	require.NoError(t, err)
	require.Equal(t, true, report["recorded"])
	sample := report["sample"].(map[string]any)
	require.Equal(t, "stored", sample["query_vectors"])
	require.EqualValues(t, 0, sample["embedding_calls"])
}

func TestVerifyComputedQueriesAndTheApproval(t *testing.T) {
	h := newModelChange(t, "postgres", nextDims)
	h.stageNewModel("postgres", "")
	h.useModel(nextModel, nextDims)
	_, err := h.run(computedOptions())
	require.NoError(t, err)

	t.Run("other settings than the recorded profile", func(t *testing.T) {
		before := approvalEvidence(t, h.f)
		configured, embedder := h.deps.cfg, h.deps.newEmbedder
		defer func() { h.deps.cfg, h.deps.newEmbedder = configured, embedder }()
		h.deps.cfg = modelSettings(configured, liveModel, liveDims)
		h.deps.newEmbedder = newDeps(h.deps.cfg, h.f.pg).newEmbedder
		var out bytes.Buffer
		runErr := h.runTo(computedOptions(), &out)
		requireBareApplyError(t, runErr, out.String())
		require.ErrorIs(t, runErr, pgstore.ErrGenerationDrift)
		require.ErrorContains(t, runErr, "configure the embedding model of the target for verification")
		requireStillApproved(t, h.f, before)
	})

	t.Run("the live index cannot be opened", func(t *testing.T) {
		before := approvalEvidence(t, h.f)
		open := h.deps.open
		defer func() { h.deps.open = open }()
		withOpenFault(h, func(spec targetSpec) error {
			if spec.Generation == domain.LegacyGeneration {
				return errInjected
			}
			return nil
		})
		var out bytes.Buffer
		runErr := h.runTo(computedOptions(), &out)
		requireBareApplyError(t, runErr, out.String())
		require.EqualError(t, runErr, "open the current target as the baseline: "+errInjected.Error())
		requireStillApproved(t, h.f, before)
	})

	t.Run("the model fails during the sample", func(t *testing.T) {
		h.deps.newEmbedder = func(context.Context, domain.EmbeddingProfile) (domain.EmbeddingProvider, error) {
			return embedFunc(func(context.Context, string) ([]float32, error) { return nil, errors.New("model is gone") }), nil
		}
		var out bytes.Buffer
		runErr := h.runTo(computedOptions(), &out)
		requireVerifyUnfinished(t, runErr, out.String())
		require.ErrorContains(t, runErr, "model is gone")
		requireApprovalCleared(t, h.f, pgstore.StateStaging)
	})
}

// computedVerifier compares two chunks of a live index of one model with a target
// whose vectors come from the model "m", which also embed answers with.
func computedVerifier(t *testing.T, embed domain.EmbeddingProvider, calls int) (v *verifier, staged []domain.Chunk) {
	t.Helper()
	doc, snap := matchedQuerySnapshot()
	src, _ := memoryPinecone()
	dst, _ := memoryPinecone()
	staged = sourceChunks(doc, snap.Chunks, "m")
	require.NoError(t, src.Upsert(t.Context(), "", sourceChunks(doc, snap.Chunks, sourceModel)))
	require.NoError(t, dst.Upsert(t.Context(), "", staged))
	opts := defaultOptions()
	opts.SampleSize, opts.TopK, opts.ScopeDocuments, opts.MinRecall, opts.MaxP95, opts.MaxEmbedCalls = 2, 1, 1, 1, time.Minute, calls
	return &verifier{
		corpus: snapshotCorpus{snap}, ledger: currentCheckpointLedger{doc: doc.ID, incarnation: doc.ID, revision: snap.Revision},
		target: dst, source: src, generation: "g2", profile: testProfile("m"), sourceProfile: testProfile(sourceModel), embed: embed, opts: opts, now: time.Now,
	}, staged
}

func TestVerifyWaitsForTheRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		calls int
		want  string
	}{
		{name: "a call is left for the refused request", calls: 3},
		{name: "no call is left", calls: 2, want: "the provider limits the rate and the calls left do not cover the sample after 2 calls: pass a higher -max-embed-calls"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := &limitedEmbedder{limit: 1, window: time.Minute, header: true}
				v, _ := computedVerifier(t, l, tc.calls)
				rep, err := v.run(t.Context())
				require.Equal(t, 1, l.refused)
				if tc.want != "" {
					require.EqualError(t, err, tc.want)
					return
				}
				require.NoError(t, err)
				require.True(t, rep.Passed, "%v", rep.Failures)
				require.Equal(t, 3, rep.Sample.EmbeddingCalls, "a refused request is charged as in staging")
				require.Equal(t, 1, l.maxInflight)
			})
		})
	}
}

func TestVerifyNamesPartlyForeignVectors(t *testing.T) {
	embed := embedFunc(func(_ context.Context, text string) ([]float32, error) { return embedWith("m", text), nil })
	v, staged := computedVerifier(t, embed, 2)
	staged[1].Embedding = []float32{-1, 1, -1, 1}
	v.opts.TopK, v.opts.AcceptUnprovenRecall = 2, true
	require.NoError(t, v.target.(*pcstore.Client).Upsert(t.Context(), "", staged))
	rep, err := v.run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1.0, rep.Sample.MeanRecall, "both chunks fit into the results, so the recall shows nothing")
	require.Equal(t, []string{"1 of 2 sampled chunks were staged with another model"}, rep.Failures)
}

// TestVerifyQueriesTheTargetWithNewVectors stages vectors that differ a little from
// the ones the model gives now, so that a query with a staged vector is noticed.
func TestVerifyQueriesTheTargetWithNewVectors(t *testing.T) {
	var texts []string
	embed := embedFunc(func(_ context.Context, text string) ([]float32, error) {
		texts = append(texts, text)
		return embedWith("m", text), nil
	})
	v, staged := computedVerifier(t, embed, 2)
	var stored, live, computed [][]float32
	var want []string
	for i := range staged {
		computed = append(computed, embedWith("m", staged[i].Text))
		live = append(live, embedWith(sourceModel, staged[i].Text))
		want = append(want, staged[i].Text)
		staged[i].Embedding[0] += 0.01
		stored = append(stored, staged[i].Embedding)
	}
	require.NoError(t, v.target.(*pcstore.Client).Upsert(t.Context(), "", staged))
	target, source := &seedQueryReader{vectorReader: v.target}, &seedQueryReader{vectorReader: v.source}
	v.target, v.source = target, source

	rep, err := v.run(t.Context())
	require.NoError(t, err)
	require.True(t, rep.Passed, "%v", rep.Failures)
	require.ElementsMatch(t, want, texts, "only the sampled chunks go to the model, each once")
	require.ElementsMatch(t, computed, target.embeddings)
	require.NotSubset(t, target.embeddings, stored)
	require.ElementsMatch(t, live, source.embeddings)
}

func TestVerifyDoesNotBlameTheModelForAMissingRecord(t *testing.T) {
	embed := embedFunc(func(_ context.Context, text string) ([]float32, error) { return embedWith("m", text), nil })
	v, staged := computedVerifier(t, embed, 2)
	partial, _ := memoryPinecone()
	require.NoError(t, partial.Upsert(t.Context(), "", staged[:1]))
	v.target = partial
	rep, err := v.run(t.Context())
	require.NoError(t, err)
	require.Contains(t, rep.Failures, "1 expected keys are missing from the target")
	for _, failure := range rep.Failures {
		require.NotContains(t, failure, "another model")
	}
}
