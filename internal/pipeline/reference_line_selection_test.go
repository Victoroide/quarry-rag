package pipeline

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// chunkWithLines turns a line view into chunk text and the sidecar ingestion
// stores for it: a lone newline becomes a space marked as a line break, and
// the first newline of a blank line stays and is marked as a paragraph break.
func chunkWithLines(view string) (string, []domain.SourceLineBoundary) {
	text := []byte(view)
	marks := []domain.SourceLineBoundary{}
	for i := 0; i < len(text); i++ {
		if text[i] != '\n' {
			continue
		}
		if i+1 < len(text) && text[i+1] == '\n' {
			marks = append(marks, domain.SourceLineBoundary{Offset: i, Kind: domain.SourceParagraphBreak})
			i++
			continue
		}
		text[i] = ' '
		marks = append(marks, domain.SourceLineBoundary{Offset: i, Kind: domain.SourceLineBreak})
	}
	return string(text), marks
}

const referenceLinePrefix = "Inspectors reviewed the intake logs and confirmed that the shipment met the handling requirements."
const referenceLineSuffix = "Keep this copy with the files in the records office."

func referenceLineChunks(first, variant string, withLines bool) []domain.ScoredChunk {
	build := func(id, doc domain.ChunkID, view string, score float64) domain.ScoredChunk {
		text, marks := chunkWithLines(view)
		sc := domain.ScoredChunk{Chunk: domain.Chunk{ID: id, DocumentID: domain.DocumentID(doc), Text: text, VectorIncarnation: "written"}, Score: score}
		if withLines {
			sc.Chunk.SourceLineBoundaries = marks
		}
		return sc
	}
	return []domain.ScoredChunk{
		build("first", "doc-a", first, .99),
		build("variant", "doc-b", variant, .95),
		{Chunk: domain.Chunk{ID: "other", DocumentID: "doc-c", Text: "Only rail deliveries require a signed receipt."}, Score: .70},
	}
}

func selectedIDs(out []domain.ScoredChunk) []domain.ChunkID {
	ids := make([]domain.ChunkID, len(out))
	for i, sc := range out {
		ids[i] = sc.Chunk.ID
	}
	return ids
}

func trimWithViews(t *testing.T, in []domain.ScoredChunk) []domain.ChunkID {
	t.Helper()
	out, _, err := trimChunksForSynthesis(t.Context(), in, 1000, .55, config.SynthesisContextPolicyDiverse, buildLineViews(in))
	require.NoError(t, err)
	return selectedIDs(out)
}

var (
	idsWhenDuplicate = []domain.ChunkID{"first", "other", "variant"}
	idsWhenDistinct  = []domain.ChunkID{"first", "variant", "other"}
)

func TestTrimChunksForSynthesisUsesReferenceLines(t *testing.T) {
	layouts := []struct {
		name, a, b string
	}{
		{"spaced range", "Pages 20 – 24", "Pages 20 – 25"},
		{"word total", "Page 3 of 48, continued", "Page 3 of 49, continued"},
		{"spaced slash total", "Page 3 / 10", "Page 3 / 11"},
		{"framed footer", "— 3 —", "— 4 —"},
		{"bare CJK count", "3页", "4页"},
		{"spaced copyright range", "Copyright 2019 – 2024", "Copyright 2019 – 2025"},
	}
	for _, layout := range layouts {
		t.Run(layout.name, func(t *testing.T) {
			isolated := func(line string) string {
				return referenceLinePrefix + "\n" + line + "\n" + referenceLineSuffix
			}
			assert.Equal(t, idsWhenDuplicate, trimWithViews(t, referenceLineChunks(isolated(layout.a), isolated(layout.b), true)),
				"an isolated, closed line is incidental")
			assert.Equal(t, idsWhenDistinct, trimWithViews(t, referenceLineChunks(isolated(layout.a), isolated(layout.b), false)),
				"without a sidecar both stay")
			inline := func(line string) string { return referenceLinePrefix + " " + line + " " + referenceLineSuffix }
			assert.Equal(t, idsWhenDistinct, trimWithViews(t, referenceLineChunks(inline(layout.a), inline(layout.b), true)),
				"inline in prose both stay")
			assert.Equal(t, idsWhenDistinct, trimWithViews(t, referenceLineChunks(
				referenceLinePrefix+"\n"+layout.a+" and 48 pallets\n"+referenceLineSuffix,
				referenceLinePrefix+"\n"+layout.b+" and 48 pallets\n"+referenceLineSuffix, true)),
				"a quantity on the line keeps it meaning-bearing")
		})
	}
}

func TestTrimChunksForSynthesisReferenceLineCut(t *testing.T) {
	// A prefix of the view covers a cut body, and the cut line is unproven.
	text, marks := chunkWithLines(referenceLinePrefix + "\nPage 3 of 48\n" + referenceLineSuffix)
	view, ok := buildLineView(text, marks)
	require.True(t, ok)
	for n := 0; n <= len(view); n++ {
		require.Equal(t, view[:n], lineViewPrefix(view, text[:n]))
	}
	require.Empty(t, lineViewPrefix(view, text+"x"), "a body longer than the view has no view")

	interior := len(referenceLinePrefix + " Page 3 of 48 Keep")
	signals := extractViewSignals(text[:interior], view)
	class, found := tokenClassOf(signals, "3", "48")
	require.True(t, found)
	assert.Equal(t, numberPage, class, "the reference line is proven when the cut falls on a later line")
	atLine := len(referenceLinePrefix + " Page 3 of 48")
	signals = extractViewSignals(text[:atLine], view)
	_, found = tokenClassOf(signals, "3", "48")
	assert.False(t, found, "a reference line at the cut edge is unproven")
}

func TestReferenceLinesRequireBothSettings(t *testing.T) {
	isolated := func(line string) string { return referenceLinePrefix + "\n" + line + "\n" + referenceLineSuffix }
	marks := map[domain.ChunkID][]domain.SourceLineBoundary{}
	hits := referenceLineChunks(isolated("Page 3 of 48"), isolated("Page 3 of 49"), true)
	for i := range hits {
		marks[hits[i].Chunk.ID] = hits[i].Chunk.SourceLineBoundaries
		hits[i].Chunk.SourceLineBoundaries = nil
	}
	run := func(policy string, preserve bool) []domain.ChunkID {
		qc := QueryContext{AnswerMode: domain.AnswerModeEvidence, RetrievedChunks: slices.Clone(hits)}
		qc.EvidenceVisibility = lineBoundaryReader{lookup: func(_ context.Context, rows []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
			for i := range rows {
				rows[i].Chunk.SourceLineBoundaries = slices.Clone(marks[rows[i].Chunk.ID])
			}
			return rows, nil
		}}
		cfg := &config.Config{SynthesisContextPolicy: policy, SynthesisContextTokens: 1000, PreserveSourceLineBoundaries: preserve}
		require.NoError(t, NewSynthesisStage(nil, cfg).Run(t.Context(), &qc))
		return selectedIDs(qc.Excerpts)
	}
	assert.Equal(t, idsWhenDuplicate, run(config.SynthesisContextPolicyDiverse, true))
	assert.Equal(t, idsWhenDistinct, run(config.SynthesisContextPolicyDiverse, false))
	assert.Equal(t, idsWhenDistinct, run(config.SynthesisContextPolicyRanked, true))
	assert.Equal(t, idsWhenDistinct, run(config.SynthesisContextPolicyRanked, false))

	// Without views the selection is the one the compact forms alone give.
	plain, _, err := trimChunksForSynthesis(t.Context(), hits, 1000, .55, config.SynthesisContextPolicyDiverse, nil)
	require.NoError(t, err)
	assert.Equal(t, idsWhenDistinct, selectedIDs(plain))
}

func TestDiverseSelectionWithoutBoundaryLookup(t *testing.T) {
	isolated := func(line string) string { return referenceLinePrefix + "\n" + line + "\n" + referenceLineSuffix }
	hits := referenceLineChunks(isolated("Page 3 of 48"), isolated("Page 3 of 49"), true)
	marks := map[domain.ChunkID][]domain.SourceLineBoundary{}
	for i := range hits {
		marks[hits[i].Chunk.ID] = hits[i].Chunk.SourceLineBoundaries
		hits[i].Chunk.SourceLineBoundaries = nil
	}
	cfg := &config.Config{SynthesisContextPolicy: config.SynthesisContextPolicyDiverse, SynthesisContextTokens: 1000, SynthesisTimeout: 200 * time.Millisecond}
	baseline := QueryContext{AnswerMode: domain.AnswerModeEvidence, RetrievedChunks: slices.Clone(hits)}
	require.NoError(t, NewSynthesisStage(nil, cfg).Run(t.Context(), &baseline))
	require.Equal(t, idsWhenDistinct, selectedIDs(baseline.Excerpts))

	for _, mode := range []string{"no capability", "query error", "lookup timeout", "row unavailable", "body changed", "lifetime changed"} {
		t.Run(mode, func(t *testing.T) {
			qc := QueryContext{AnswerMode: domain.AnswerModeEvidence, RetrievedChunks: slices.Clone(hits)}
			if mode != "no capability" {
				qc.EvidenceVisibility = lineBoundaryReader{lookup: func(ctx context.Context, rows []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
					switch mode {
					case "query error":
						return nil, errors.New("database unavailable")
					case "lookup timeout":
						<-ctx.Done()
						return nil, ctx.Err()
					case "row unavailable":
						return nil, nil
					}
					for i := range rows {
						rows[i].Chunk.SourceLineBoundaries = slices.Clone(marks[rows[i].Chunk.ID])
						switch mode {
						case "body changed":
							rows[i].Chunk.Text += "!"
						case "lifetime changed":
							rows[i].ObservedIncarnation = "replacement"
						}
					}
					return rows, nil
				}}
			}
			if mode == "lifetime changed" {
				for i := range qc.RetrievedChunks {
					qc.RetrievedChunks[i].ObservedIncarnation = "observed"
				}
			}
			cfg := *cfg
			cfg.PreserveSourceLineBoundaries = true
			require.NoError(t, NewSynthesisStage(nil, &cfg).Run(t.Context(), &qc))
			assert.Equal(t, selectedIDs(baseline.Excerpts), selectedIDs(qc.Excerpts))
			assert.Equal(t, baseline.Truncated, qc.Truncated)
			assert.Nil(t, buildLineViews(qc.RetrievedChunks))
		})
	}

	t.Run("credential expired during the lookup", func(t *testing.T) {
		now := time.Now()
		auth := &ReadAuthorization{ExpiresAt: now.Add(time.Second), Now: func() time.Time { return now }}
		qc := &QueryContext{Authorization: auth, RetrievedChunks: slices.Clone(hits)}
		qc.EvidenceVisibility = lineBoundaryReader{lookup: func(_ context.Context, rows []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
			now = now.Add(time.Second)
			for i := range rows {
				rows[i].Chunk.SourceLineBoundaries = slices.Clone(marks[rows[i].Chunk.ID])
			}
			return rows, nil
		}}
		require.NoError(t, hydrateSourceLineBoundaries(t.Context(), qc, qc.RetrievedChunks))
		assert.Nil(t, buildLineViews(qc.RetrievedChunks))
	})
	t.Run("deadline below the lookup minimum", func(t *testing.T) {
		qc := &QueryContext{RetrievedChunks: slices.Clone(hits)}
		qc.EvidenceVisibility = lineBoundaryReader{lookup: func(context.Context, []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
			t.Fatal("the lookup must not start")
			return nil, nil
		}}
		ctx, cancel := context.WithTimeout(t.Context(), minSourceLineBoundaryStageTime/2)
		defer cancel()
		_ = hydrateSourceLineBoundaries(ctx, qc, qc.RetrievedChunks)
		assert.Nil(t, buildLineViews(qc.RetrievedChunks))
	})
}

func TestReferenceLineViewsAreSharedByDuplicateText(t *testing.T) {
	// The same document text in two candidates builds equal views.
	text, marks := chunkWithLines(referenceLinePrefix + "\nPage 3 of 48\n" + referenceLineSuffix)
	in := []domain.ScoredChunk{
		{Chunk: domain.Chunk{ID: "a", Text: text, SourceLineBoundaries: marks}},
		{Chunk: domain.Chunk{ID: "b", Text: text}},
		{Chunk: domain.Chunk{ID: "c", Text: text, SourceLineBoundaries: marks}},
	}
	views := buildLineViews(in)
	require.Len(t, views, 3)
	assert.Equal(t, views[0], views[2])
	assert.Empty(t, views[1])
	assert.True(t, strings.Contains(views[0], "\nPage 3 of 48\n"))
}

func TestTrimChunksForSynthesisSplitQuantity(t *testing.T) {
	// A proven line break between a number and what the joined text attaches
	// to it is not a line end: selection matches the one made without views.
	// The rows where the joined text reads the number as a quantity must keep
	// both variants.
	kept := 0
	for _, layout := range splitQuantityLayouts {
		for _, continuation := range splitQuantityContinuations {
			t.Run(layout.name+"/"+continuation, func(t *testing.T) {
				view := func(line string) string {
					return referenceLinePrefix + "\n" + line + "\n" + continuation + "\n" + referenceLineSuffix
				}
				without := trimWithViews(t, referenceLineChunks(view(layout.a), view(layout.b), false))
				assert.Equal(t, without, trimWithViews(t, referenceLineChunks(view(layout.a), view(layout.b), true)))
				if slices.Equal(without, idsWhenDistinct) {
					kept++
				}
			})
		}
	}
	assert.Positive(t, kept)
	t.Run("control", func(t *testing.T) {
		view := func(line string) string {
			return referenceLinePrefix + "\n" + line + "\nNext section\n" + referenceLineSuffix
		}
		assert.Equal(t, idsWhenDuplicate, trimWithViews(t, referenceLineChunks(view("Page 3 of 48"), view("Page 3 of 49"), true)))
	})
	// A capitalized word that opens a sentence after the footer is not a unit,
	// so the footers are incidental and the near-duplicates are deduplicated.
	for _, start := range []string{"A new section begins here.", "Ms. Rivera signed the intake logs."} {
		t.Run("sentence start/"+start, func(t *testing.T) {
			view := func(line string) string {
				return referenceLinePrefix + "\n" + line + "\n" + start + "\n" + referenceLineSuffix
			}
			assert.Equal(t, idsWhenDistinct, trimWithViews(t, referenceLineChunks(view("Page 3 of 48"), view("Page 3 of 49"), false)))
			assert.Equal(t, idsWhenDuplicate, trimWithViews(t, referenceLineChunks(view("Page 3 of 48"), view("Page 3 of 49"), true)))
		})
	}
}
