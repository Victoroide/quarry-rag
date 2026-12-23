package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
)

// indexAnswer is what opening one index returns. The zero value opens it.
type indexAnswer struct {
	err  error
	host string
}

func (h *harness) answering(index string) *indexAnswer {
	answer, open := &indexAnswer{}, h.deps.open
	h.deps.open = func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
		if spec.Store == "pinecone" && spec.Target == index {
			if answer.err != nil {
				return nil, nil, "", fmt.Errorf("pinecone: describe index %q: %w", index, answer.err)
			}
			if answer.host != "" {
				store, closeStore, _, err := open(ctx, spec)
				return store, closeStore, answer.host, err
			}
		}
		return open(ctx, spec)
	}
	return answer
}

func controlPlaneAnswer(status int, code string) error {
	return &pinecone.PineconeError{Code: status, Msg: fmt.Errorf(`{"status_code":%d,"error_code":%q}`, status, code)}
}

var errIndexGone = controlPlaneAnswer(404, "NOT_FOUND")

// rebuilt returns a harness whose active index "quarry" answers with the result
// and whose frozen generation g2 was computed again from PostgreSQL.
func rebuilt(t *testing.T) (*harness, *indexAnswer) {
	t.Helper()
	f := newFixture(t)
	h := newHarness(t, f, "pinecone")
	h.attestSource()
	old := h.answering("quarry")
	old.err = errIndexGone
	staged := h.stagePinecone("g2", "quarry-g2", sourceModel, 1000)
	require.Equal(t, true, staged["complete"])
	require.EqualValues(t, f.completedChunks(), staged["embedded_chunks"])
	_, err := h.run(options{Generation: "g2", Freeze: true, Apply: true})
	require.NoError(t, err)
	return h, old
}

func (h *harness) verifyLost(extra ...string) (map[string]any, error) {
	h.t.Helper()
	return h.command(append([]string{"-verify", "-source-lost", "-generation", "g2", "-sample-size", "6", "-max-p95", "1m"}, extra...)...)
}

func (h *harness) activateG2() (map[string]any, error) {
	h.t.Helper()
	return h.run(options{Generation: "g2", Activate: true, Apply: true})
}

func TestRebuiltIndexIsActivatedAfterTheOldOneIsLost(t *testing.T) {
	h, _ := rebuilt(t)
	ctx := t.Context()

	// Without the flag nothing changes: no baseline, no approval.
	compared := verifyOptions("g2")
	compared.Apply = true
	_, err := h.run(compared)
	require.ErrorContains(t, err, "open the current target as the baseline")
	_, err = h.activateG2()
	require.ErrorContains(t, err, "must be verified")

	preview, err := h.verifyLost()
	require.NoError(t, err)
	require.Equal(t, false, preview["recorded"])
	report, err := h.verifyLost("-apply")
	require.NoError(t, err)
	require.Equal(t, true, report["recorded"])
	loss := map[string]any{"index": "quarry", "host": "quarry-host", "answer": "not found"}
	require.Equal(t, false, report["baseline_compared"])
	require.Equal(t, loss, report["source_lost"])
	sample := report["sample"].(map[string]any)
	require.EqualValues(t, 6, sample["queries"])
	require.EqualValues(t, 1, sample["self_hit_rate"])

	row, err := h.f.pg.Generation(ctx, "g2")
	require.NoError(t, err)
	var approval map[string]any
	require.NoError(t, json.Unmarshal(row.Verification, &approval))
	require.Equal(t, false, approval["baseline_compared"])
	require.Equal(t, loss, approval["source_lost"])

	activated, err := h.activateG2()
	require.NoError(t, err)
	require.Equal(t, true, activated["applied"])
	require.Equal(t, "g2", activated["active_generation"])
	require.Equal(t, false, activated["baseline_compared"])
	require.Equal(t, loss, activated["source_lost"])
	_, err = h.run(options{Thaw: true, Apply: true})
	require.NoError(t, err)

	// A replica on the new index is accepted, and the check finds every vector.
	h.deps.cfg.VectorGeneration, h.deps.cfg.PineconeIndexName = "g2", "quarry-g2"
	require.NoError(t, h.f.pg.PinVectorGeneration(ctx, "g2", "pinecone", "quarry-g2", "quarry-g2-host", h.deps.cfg.EmbeddingSettings()))
	checked, err := h.command("-check-active")
	require.NoError(t, err)
	require.EqualValues(t, h.f.completedChunks(), checked["checked_chunks"])
}

func TestAnUnattestedLostIndexCanBeReplaced(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "pinecone")
	h.answering("quarry").err = errIndexGone
	require.Equal(t, true, h.stagePinecone("g2", "quarry-g2", sourceModel, 1000)["complete"])
	_, err := h.run(options{Generation: "g2", Freeze: true, Apply: true})
	require.NoError(t, err)
	_, err = h.verifyLost("-apply")
	require.NoError(t, err)
	_, err = h.activateG2()
	require.NoError(t, err)
}

// Only Pinecone's own statement about the recorded project proves a loss.
// Everything else is refused before the earlier approval is touched.
func TestSourceLostNeedsProof(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "pinecone")
	h.attestSource()
	old, target := h.answering("quarry"), h.answering("quarry-g2")
	h.stagePinecone("g2", "quarry-g2", sourceModel, 0)
	_, err := h.run(options{Generation: "g2", Freeze: true, Apply: true})
	require.NoError(t, err)
	compared := verifyOptions("g2")
	compared.Apply = true
	report, err := h.run(compared)
	require.NoError(t, err)
	require.Equal(t, true, report["baseline_compared"])
	require.NotContains(t, report, "source_lost")
	approved, err := f.pg.Generation(t.Context(), "g2")
	require.NoError(t, err)

	refused := func(t *testing.T, want error) error {
		t.Helper()
		for _, extra := range [][]string{nil, {"-apply"}} {
			rep, err := h.verifyLost(extra...)
			require.Error(t, err)
			if want != nil {
				require.ErrorIs(t, err, want)
			}
			require.Nil(t, rep)
			row, readErr := f.pg.Generation(t.Context(), "g2")
			require.NoError(t, readErr)
			require.Equal(t, approved, row, "the earlier approval stays")
			if len(extra) > 0 {
				return err
			}
		}
		return nil
	}

	t.Run("the old index can be opened", func(t *testing.T) { require.Error(t, refused(t, errSourceAvailable)) })
	for name, answer := range map[string]error{
		"timeout":              context.DeadlineExceeded,
		"no connection":        errors.New("dial tcp: connection refused"),
		"refused key":          controlPlaneAnswer(401, "UNAUTHENTICATED"),
		"forbidden":            controlPlaneAnswer(403, "FORBIDDEN"),
		"rate limit":           controlPlaneAnswer(429, "RESOURCE_EXHAUSTED"),
		"server error":         controlPlaneAnswer(500, "INTERNAL"),
		"404 of a proxy":       controlPlaneAnswer(404, ""),
		"other dimension":      errors.Join(pgstore.ErrGenerationDrift, pcstore.ErrIndexShape),
		"index is not ready":   errors.New("pinecone: index is not ready"),
		"code without the 404": controlPlaneAnswer(500, "NOT_FOUND"),
	} {
		t.Run(name, func(t *testing.T) {
			*old = indexAnswer{err: answer}
			require.ErrorIs(t, refused(t, errSourceLossUnsure), answer)
		})
	}
	t.Run("same name in another project", func(t *testing.T) {
		*old = indexAnswer{host: "quarry-other"}
		require.ErrorContains(t, refused(t, errSourceLossUnsure), `belongs to project "other"`)
	})
	t.Run("key of another project", func(t *testing.T) {
		// The target cannot be read with such a key either.
		*old, *target = indexAnswer{err: errIndexGone}, indexAnswer{err: errIndexGone}
		defer func() { *target = indexAnswer{} }()
		require.ErrorContains(t, refused(t, nil), "open the target")
		*target = indexAnswer{host: "quarry-g2-other"}
		require.ErrorIs(t, refused(t, nil), pgstore.ErrGenerationDrift)
	})
	t.Run("rebuilt in another project", func(t *testing.T) {
		*old = indexAnswer{err: errIndexGone}
		row := *approved
		row.Host = "quarry-g2-other"
		_, err := h.deps.proveSourceLoss(t.Context(), h.deps.resolve(options{}).live, "quarry-host", testDims, &row)
		require.ErrorIs(t, err, errSourceLossUnsure)
		_, err = h.deps.proveSourceLoss(t.Context(), h.deps.resolve(options{}).live, "10.0.0.1:443", testDims, approved)
		require.ErrorContains(t, err, "does not name its project")
	})
	t.Run("rebuilt in PostgreSQL", func(t *testing.T) {
		row := *approved
		row.Store = "postgres"
		_, err := h.deps.proveSourceLoss(t.Context(), h.deps.resolve(options{}).live, "quarry-host", testDims, &row)
		require.ErrorContains(t, err, "applies only to a lost Pinecone index")
	})
	t.Run("mistyped name", func(t *testing.T) {
		h.deps.cfg.PineconeIndexName = "quarri"
		defer func() { h.deps.cfg.PineconeIndexName = "quarry" }()
		require.Error(t, refused(t, pgstore.ErrGenerationDrift))
	})
}

// Pinecone does not say that an index keeps its host, so an index of the
// recorded name is never taken for lost, however its host is written.
func TestAnIndexOfTheRecordedNameIsNotLost(t *testing.T) {
	const recorded = "quarry-4zo0ijk.svc.us-east1-aws.pinecone.io"
	target := &pgstore.Generation{Name: "g2", Store: "pinecone", Target: "rebuilt", Host: "rebuilt-4zo0ijk.svc.us-east1-aws.pinecone.io"}
	for host, want := range map[string]string{
		recorded:              "can be opened",
		"https://" + recorded: "exists at another host",
		recorded + ":443":     "exists at another host",
		"quarry-4zo0ijk.svc.aped-4627-b74a.pinecone.io": "exists at another host",
		"quarry-govk0nt.svc.us-east1-aws.pinecone.io":   `belongs to project "govk0nt"`,
	} {
		d := deps{open: func(context.Context, targetSpec) (vectorTarget, func(), string, error) {
			return nil, func() {}, host, nil
		}}
		loss, err := d.proveSourceLoss(t.Context(), liveTarget{store: "pinecone", target: "quarry", generation: "legacy"}, recorded, testDims, target)
		require.ErrorContains(t, err, want, host)
		require.Nil(t, loss, host)
	}
}

// Somebody creates an index with the old name after the loss. It can get the
// recorded host, so replicas accept it and fill it with new uploads. The number
// of its records then says nothing: only the check shows that it is not the old
// index. The rebuilt one stays usable.
func TestARecreatedIndexIsNotTheOldOne(t *testing.T) {
	h, old := rebuilt(t)
	*old = indexAnswer{}
	h.stores.indexes["quarry"] = pcstore.NewMemoryIndex(testDims)
	require.NoError(t, h.f.pg.PinVectorGeneration(t.Context(), "legacy", "pinecone", "quarry", "quarry-host", h.deps.cfg.EmbeddingSettings()))
	uploaded := newDoc("alpha", "note", "Uploaded after the index was created again.")
	chunks := insertDoc(t, h.f.pg, uploaded)
	require.NoError(t, h.oldTarget("pinecone").Upsert(t.Context(), "", sourceChunks(uploaded, chunks, sourceModel)))

	_, err := h.verifyLost("-apply")
	require.ErrorIs(t, err, errSourceAvailable)
	report, err := h.command("-check-active")
	require.Error(t, err)
	require.EqualValues(t, 5, report["scanned_documents"])
	require.EqualValues(t, 4, report["affected_documents"])

	// The operator deletes that index and goes on with the rebuilt one.
	old.err = errIndexGone
	require.Equal(t, true, h.stagePinecone("g2", "quarry-g2", sourceModel, 1)["complete"])
	_, err = h.verifyLost("-apply")
	require.NoError(t, err)
	_, err = h.activateG2()
	require.NoError(t, err)
}

func TestAnIncompleteRebuiltIndexIsRefused(t *testing.T) {
	h, _ := rebuilt(t)
	key := string(h.f.chunks[h.f.docs[0].ID][0].ID)
	require.NoError(t, h.stores.index("quarry-g2").DeleteVectorsByID(t.Context(), []string{key}))
	report, err := h.verifyLost("-apply")
	require.ErrorIs(t, err, errNotVerified)
	require.Contains(t, report["failures"], "1 expected keys are missing from the target")
	_, err = h.activateG2()
	require.ErrorContains(t, err, "must be verified")
}

// blindTarget holds every record, but its queries miss one chunk.
type blindTarget struct {
	vectorTarget
	missed string
}

func (b blindTarget) QueryFiltered(ctx context.Context, v []float32, k int, f domain.VectorFilter) ([]domain.ScoredChunk, error) {
	hits, err := b.vectorTarget.QueryFiltered(ctx, v, k, f)
	kept := hits[:0]
	for _, hit := range hits {
		if string(hit.Chunk.ID) != b.missed {
			kept = append(kept, hit)
		}
	}
	return kept, err
}

func TestASampledQueryMustFindItsOwnChunk(t *testing.T) {
	h, _ := rebuilt(t)
	doc := h.f.docs[0]
	missed := string(h.f.chunks[doc.ID][0].ID)
	open := h.deps.open
	h.deps.open = func(ctx context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
		store, closeStore, host, err := open(ctx, spec)
		if err == nil && spec.Target == "quarry-g2" {
			store = blindTarget{store, missed}
		}
		return store, closeStore, host, err
	}
	report, err := h.command("-verify", "-source-lost", "-apply", "-generation", "g2", "-sample-size", "8", "-max-p95", "1m")
	require.ErrorIs(t, err, errNotVerified)
	require.Contains(t, fmt.Sprint(report["failures"]), "did not find that chunk")
	require.Equal(t, []any{map[string]any{"document_id": doc.ID, "chunk_id": missed}}, report["sample"].(map[string]any)["chunks_not_found"])

	report, err = h.command("-verify", "-source-lost", "-apply", "-generation", "g2", "-sample-size", "9", "-max-p95", "1m")
	require.ErrorIs(t, err, errNotVerified)
	require.Contains(t, report["failures"], "only 8 of 9 sample queries ran (0 unmeasurable)")
}

func TestActivationConfirmsTheLossAgain(t *testing.T) {
	h, old := rebuilt(t)
	_, err := h.verifyLost("-apply")
	require.NoError(t, err)
	for _, answer := range []indexAnswer{{}, {err: context.DeadlineExceeded}, {err: controlPlaneAnswer(401, "UNAUTHENTICATED")}} {
		*old = answer
		report, activateErr := h.activateG2()
		require.ErrorIs(t, activateErr, errActivationNotReady)
		require.ErrorContains(t, activateErr, "the loss of the old index is not confirmed")
		require.Equal(t, false, report["ready"])
		require.Equal(t, false, report["applied"])
		require.Equal(t, "legacy", report["active_generation"])
	}
	old.err = errIndexGone
	_, err = h.activateG2()
	require.NoError(t, err)
}

// The operator follows the guide after an outage, so its commands must parse
// and come in the order that the database accepts.
func TestTheGuideForALostIndexGivesValidCommands(t *testing.T) {
	body, err := os.ReadFile("../../docs/backup-restore.md")
	require.NoError(t, err)
	_, section, found := strings.Cut(string(body), "\n### Lost index\n")
	require.True(t, found)
	section, _, found = strings.Cut(section, "\n### ")
	require.True(t, found)
	values := strings.NewReplacer("${GENERATION:?}", "rebuilt", "${NEW_INDEX:?}", "quarry-rebuilt", "<calls>", "100", "<chunks>", "100")
	var steps []string
	for _, match := range regexp.MustCompile(`make reindex ARGS="([^"]*)"`).FindAllStringSubmatch(section, -1) {
		opts, parseErr := parse(t, strings.Fields(values.Replace(match[1]))...)
		require.NoError(t, parseErr, match[1])
		steps = append(steps, fmt.Sprintf("%s apply=%t", opts.action(), opts.Apply))
		require.Equal(t, opts.Verify, opts.SourceLost)
	}
	require.Equal(t, []string{
		"check-active apply=false", "inventory apply=false", "stage apply=true", "freeze apply=true",
		"verify apply=false", "verify apply=true", "activate apply=true", "check-active apply=false", "thaw apply=true",
	}, steps)
}

func TestSourceLostFlags(t *testing.T) {
	base := []string{"-generation", "g2", "-source-lost"}
	verify := append([]string{"-verify", "-sample-size", "5", "-max-p95", "1s"}, base...)
	opts, err := parse(t, verify...)
	require.NoError(t, err)
	require.True(t, opts.SourceLost)
	require.Equal(t, time.Second, opts.MaxP95)
	for _, mode := range [][]string{{"-freeze"}, {"-activate"}, {"-apply", "-profile", "p.json"}, {"-profile", "p.json"}} {
		_, err = parse(t, append(mode, base...)...)
		require.ErrorContains(t, err, "-source-lost applies only to -verify")
	}
	for _, extra := range [][]string{{"-min-recall", "0.9"}, {"-query-fixtures", "q.json"}} {
		_, err = parse(t, append(extra, verify...)...)
		require.ErrorContains(t, err, extra[0]+" compares with the old index")
	}
	_, err = parse(t, append([]string{"-verify", "-max-p95", "1s"}, base...)...)
	require.ErrorContains(t, err, "-sample-size must be declared")
	_, err = parse(t, append([]string{"-verify", "-sample-size", "5"}, base...)...)
	require.ErrorContains(t, err, "-max-p95 must be declared")
}

// completedLedger reports every document of a corpus as staged.
type completedLedger struct {
	ledger
	corpus *memoryCorpus
}

func (l completedLedger) GenerationCheckpoints(context.Context, string, []string) (map[string]pgstore.Checkpoint, error) {
	out := map[string]pgstore.Checkpoint{}
	for _, d := range l.corpus.docs {
		out[d.ID] = pgstore.Checkpoint{DocumentID: d.ID, Complete: true, SourceRevision: d.Revision, Incarnation: d.Incarnation}
	}
	return out, nil
}

// Chunks with equal text have equal vectors. More of them than -top-k must not
// keep a complete index from being approved.
func TestRepeatedTextDoesNotBlockARebuiltIndex(t *testing.T) {
	source, _ := checkFixture(1)
	doc := source.docs[0]
	for i := range 20 {
		doc.Chunks = append(doc.Chunks, domain.Chunk{ID: domain.ChunkID(hexChunkID(doc.ID, i+2)), DocumentID: domain.DocumentID(doc.ID), Index: i + 2, Text: "This page is intentionally left blank."})
	}
	doc.DeclaredChunks, doc.DocumentRevision.Chunks = len(doc.Chunks), len(doc.Chunks)
	target, _ := memoryPinecone()
	records := make([]domain.Chunk, len(doc.Chunks))
	for i, c := range doc.Chunks {
		c.Metadata, c.VectorIncarnation, c.Embedding = chunkMetadata(true, doc, c), doc.Incarnation, embedWith(sourceModel, c.Text)
		records[i] = c
	}
	require.NoError(t, target.Upsert(t.Context(), "", records))
	opts := defaultOptions()
	opts.Generation, opts.SampleSize, opts.TopK, opts.ScopeDocuments, opts.MaxP95 = "g2", len(records), 10, 5, time.Minute
	verify := func(target vectorReader) verifyReport {
		v := &verifier{corpus: source, ledger: completedLedger{corpus: source}, target: target, sourceLost: &sourceLoss{Index: "quarry", Answer: "not found"}, generation: "g2",
			taggedTarget: true, sourceTagged: true, profile: testProfile(sourceModel), sourceProfile: testProfile(sourceModel), opts: opts, now: time.Now}
		rep, err := v.run(t.Context())
		require.NoError(t, err)
		return rep
	}
	rep := verify(target)
	require.True(t, rep.Passed, "%v", rep.Failures)
	require.Less(t, rep.Sample.HitRate, 1.0, "some chunks were found only through their equals")

	rep = verify(scriptedReader{vectorReader: target, results: func([]float32, domain.VectorFilter) []domain.ScoredChunk { return nil }})
	require.False(t, rep.Passed)
	require.Len(t, rep.Sample.NotFoundChunks, maxNamed)
}
