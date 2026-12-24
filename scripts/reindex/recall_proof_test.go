package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

const unprovenText = "no matched query can show a wrong index, because the documents of each query hold at most -top-k %d chunks and every index returns all of them: %s, or accept this with -accept-unproven-recall"

// captureStderr returns what the run logs.
func captureStderr(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&out, nil)))
	return &out
}

// follow applies the flags that an advice names.
func follow(t *testing.T, opts options, advice string) options {
	t.Helper()
	found := regexp.MustCompile(`(-scope-documents|-top-k) (\d+)`).FindAllStringSubmatch(advice, -1)
	require.NotEmpty(t, found, advice)
	for _, flag := range found {
		value, err := strconv.Atoi(flag[2])
		require.NoError(t, err)
		if flag[1] == "-top-k" {
			opts.TopK = value
		} else {
			opts.ScopeDocuments = value
		}
	}
	return opts
}

// TestVerifyRefusesQueriesThatProveNothing stages with a model that gives every
// text the same vector. It answers the same way again, so only the recall shows it.
func TestVerifyRefusesQueriesThatProveNothing(t *testing.T) {
	h := newModelChangeOf(t, "postgres", liveDims, slices.Repeat([]int{2}, 60)...)
	h.deps.newEmbedder = func(context.Context, domain.EmbeddingProfile) (domain.EmbeddingProvider, error) {
		return embedFunc(func(context.Context, string) ([]float32, error) {
			return slices.Repeat([]float32{1}, liveDims), nil
		}), nil
	}
	h.stageNewModel("postgres", "")
	want := fmt.Sprintf(unprovenText, 10, "pass -scope-documents 20")
	opts := computedOptions()
	opts.MinRecall = 1

	var out bytes.Buffer
	require.EqualError(t, h.runTo(opts, &out), want)
	require.Empty(t, out.String())

	stderr := captureStderr(t)
	opts.Apply = false
	report, err := h.run(opts)
	require.ErrorIs(t, err, errNotVerified)
	require.Equal(t, []any{want}, report["failures"])
	sample := report["sample"].(map[string]any)
	require.EqualValues(t, 50, sample["queries"])
	require.EqualValues(t, 0, sample["conclusive_queries"])
	require.EqualValues(t, 1, sample["lowest_possible_recall"])
	require.EqualValues(t, 1, sample["mean_recall"], "a useless index has a perfect recall")
	require.Contains(t, stderr.String(), "level=WARN")
	require.Contains(t, stderr.String(), `conclusive_queries=0 lowest_possible_recall=1 min_recall=1 advice="pass -scope-documents 20"`)

	report, err = h.run(follow(t, computedOptions(), want))
	require.ErrorIs(t, err, errNotVerified)
	require.Len(t, report["failures"], 1)
	require.Contains(t, report["failures"].([]any)[0], "mean recall")
}

func TestVerifyOfASmallStore(t *testing.T) {
	h := newModelChangeOf(t, "postgres", nextDims, 2, 1, 3)
	h.stageNewModel("postgres", "")
	want := fmt.Sprintf(unprovenText, 10, "pass -top-k 1")
	opts := computedOptions()
	opts.SampleSize, opts.MaxEmbedCalls = 6, 6
	require.EqualError(t, h.runTo(opts, &bytes.Buffer{}), want)

	stderr := captureStderr(t)
	report, err := h.run(follow(t, opts, want))
	require.NoError(t, err, "%v", report["failures"])
	require.Equal(t, true, report["recorded"])
	sample := report["sample"].(map[string]any)
	require.EqualValues(t, 6, sample["conclusive_queries"])
	require.EqualValues(t, 0, sample["lowest_possible_recall"])
	require.NotContains(t, sample, "unproven_recall_accepted")
	require.Contains(t, stderr.String(), "level=INFO")
	require.Contains(t, stderr.String(), "queries=6 conclusive_queries=6 lowest_possible_recall=0")

	// The same command with values that prove nothing must not cost the approval.
	before := approvalEvidence(t, h.f)
	require.EqualError(t, h.runTo(opts, &bytes.Buffer{}), want)
	requireStillApproved(t, h.f, before)

	opts.AcceptUnprovenRecall = true
	report, err = h.run(opts)
	require.NoError(t, err, "%v", report["failures"])
	require.Equal(t, true, report["recorded"])
	var recorded verifyReport
	require.NoError(t, json.Unmarshal(approvalEvidence(t, h.f).Verification, &recorded))
	require.True(t, recorded.Sample.Unproven, "the approval says what it rests on")
	require.Zero(t, recorded.Sample.Conclusive)
}

func TestVerifyOfASingleChunk(t *testing.T) {
	h := newModelChangeOf(t, "postgres", nextDims, 1)
	h.stageNewModel("postgres", "")
	opts := computedOptions()
	opts.SampleSize, opts.MaxEmbedCalls = 1, 1
	require.EqualError(t, h.runTo(opts, &bytes.Buffer{}), fmt.Sprintf(unprovenText, 10, "no other value of -scope-documents or -top-k helps, because no sampled collection holds two chunks"))
	opts.AcceptUnprovenRecall = true
	report, err := h.run(opts)
	require.NoError(t, err, "%v", report["failures"])
	require.Equal(t, true, report["recorded"])
}

// TestVerifyFindsAnUnprovenSample covers a corpus in which another sample could
// prove something, so that only the drawn sample shows that this one does not.
func TestVerifyFindsAnUnprovenSample(t *testing.T) {
	opts := computedOptions()
	opts.ScopeDocuments = 1
	verify := func(h *harness, size int, apply bool) (map[string]any, map[string]any, error) {
		t.Helper()
		opts.SampleSize, opts.MaxEmbedCalls, opts.Apply = size, size, apply
		report, err := h.run(opts)
		require.NotNil(t, report, "%v", err)
		return report, report["sample"].(map[string]any), err
	}
	// The order of the sample depends on random IDs. In one corpus of five its first
	// chunk belongs to the large document, and then no sample is unproven.
	var h *harness
	for try := 0; ; try++ {
		require.Less(t, try, 12, "every sample begins with the large document")
		h = newModelChangeOf(t, "postgres", nextDims, append(slices.Repeat([]int{1}, 40), 11)...)
		h.stageNewModel("postgres", "")
		if _, sample, _ := verify(h, 1, false); sample["conclusive_queries"].(float64) == 0 {
			break
		}
	}
	for size := 1; ; size++ {
		require.LessOrEqual(t, size, 41, "a sample of 41 of the 51 chunks reaches the large document")
		report, sample, err := verify(h, size, true)
		if sample["conclusive_queries"].(float64) == 0 {
			require.ErrorContains(t, err, "any earlier approval was revoked")
			require.Equal(t, []any{fmt.Sprintf(unprovenText, 10, "pass -scope-documents 40")}, report["failures"])
			requireApprovalCleared(t, h.f, pgstore.StateStaging)
			continue
		}
		require.NoError(t, err, "one conclusive query is enough, and the report names the share")
		require.EqualValues(t, 1, sample["conclusive_queries"])
		break
	}
}

func TestLowestRecall(t *testing.T) {
	for _, tc := range []struct {
		baseline, inScope, topK int
		want                    float64
	}{
		{10, 10, 10, 1}, {3, 3, 10, 1}, {10, 11, 10, 0.9}, {10, 15, 10, 0.5}, {10, 20, 10, 0}, {10, 500, 10, 0}, {1, 2, 1, 0},
		{4, 12, 10, 0.5}, // the live index returned fewer results than asked for
	} {
		require.InDelta(t, tc.want, lowestRecall(tc.baseline, tc.inScope, tc.topK), 1e-12, "%+v", tc)
	}
}

func TestRecallAdvice(t *testing.T) {
	for _, tc := range []struct {
		name        string
		topK, scope int
		minRecall   float64
		collections [][]int
		want        string
	}{
		{"more documents", 10, 5, 0.5, [][]int{slices.Repeat([]int{2}, 60)}, "pass -scope-documents 20"},
		{"the smallest documents count", 10, 5, 0.5, [][]int{{1, 1, 1, 1, 1, 40, 90}}, "pass -scope-documents 6"},
		{"fewer results", 10, 5, 0.5, [][]int{{12, 9}}, "pass -top-k 5"},
		{"both", 10, 1, 0.5, [][]int{{1, 1, 1, 1}}, "pass -scope-documents 2 and -top-k 1"},
		{"small collections do not count if the others suffice", 10, 5, 0.5, [][]int{slices.Repeat([]int{2}, 60), {3}}, "pass -scope-documents 20"},
		{"small collections count if the others do not", 10, 5, 0.01, [][]int{slices.Repeat([]int{2}, 60), {3}}, "pass -top-k 1"},
		{"one chunk", 10, 5, 0.5, [][]int{{1}, {1}}, ""},
		{"nothing better than now", 1, 5, 0.1, [][]int{{2}, {1}, {1}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var docs []scopeDoc
			for c, sizes := range tc.collections {
				for _, size := range sizes {
					docs = append(docs, scopeDoc{collection: strconv.Itoa(c), chunks: size})
				}
			}
			sets := collectionSets(docs)
			for _, set := range sets {
				set.weight = sum(set.sizes)
			}
			require.Equal(t, tc.want, recallAdvice(sets, options{TopK: tc.topK, ScopeDocuments: tc.scope, MinRecall: tc.minRecall}))
		})
	}
}

// TestRecallAdviceHelps draws corpora and checks the advice against the scopes that
// the queries really get.
func TestRecallAdviceHelps(t *testing.T) {
	values := spread("stores", 300*110)
	draw := func(n int) int {
		value := values[0]
		values = values[1:]
		return min(n-1, int((value+1)/2*float64(n)))
	}
	advised := 0
	for range 300 {
		var docs []scopeDoc
		byCollection := map[string][]string{}
		chunks := map[string]int{}
		for c := range 1 + draw(3) {
			collection, most := strconv.Itoa(c), 1+draw(6)
			for range 1 + draw(30) {
				id := strconv.Itoa(len(docs))
				docs = append(docs, scopeDoc{id: id, collection: collection, chunks: 1 + draw(most)})
				byCollection[collection] = append(byCollection[collection], id)
				chunks[id] = docs[len(docs)-1].chunks
			}
		}
		opts := options{TopK: 1 + draw(20), ScopeDocuments: 1 + draw(6), MinRecall: 0.05 * float64(1+draw(20))}
		sets := collectionSets(docs)
		// measure returns the conclusive queries and the lowest mean recall when every chunk is sampled.
		measure := func(opts options) (conclusive int, lowest float64) {
			queries := 0
			for _, d := range docs {
				for i := range d.chunks {
					sample := sampleChunk{id: d.id + "#" + strconv.Itoa(i), collection: d.collection}
					sample.sourceIdentity.documentID = domain.DocumentID(d.id)
					inScope := 0
					for _, id := range scopeFor(sample, byCollection[d.collection], opts.ScopeDocuments) {
						inScope += chunks[id]
					}
					queries++
					if inScope > opts.TopK {
						conclusive++
					}
					lowest += lowestRecall(min(inScope, opts.TopK), inScope, opts.TopK)
				}
			}
			return conclusive, lowest / float64(queries)
		}
		able := false
		for _, set := range sets {
			set.weight = sum(set.sizes)
			able = able || set.weight > 1
		}
		conclusive, lowest := measure(opts)
		if conclusive > 0 && lowest < opts.MinRecall {
			continue
		}
		advice := recallAdvice(sets, opts)
		if !able {
			require.Empty(t, advice)
			continue
		}
		if advice == "" {
			require.Positive(t, conclusive, "%+v", opts)
			continue
		}
		advised++
		conclusive, _ = measure(follow(t, opts, advice))
		require.Positive(t, conclusive, "%s for %+v", advice, opts)
		if len(sets) == 1 {
			_, lowest = measure(follow(t, opts, advice))
			require.Zero(t, lowest, "%s for %+v", advice, opts)
		}
	}
	require.Greater(t, advised, 50)
}
