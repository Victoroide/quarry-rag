package pipeline

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

type lineBoundaryReader struct {
	domain.EvidenceVisibility
	lookup func(context.Context, []domain.ScoredChunk) ([]domain.ScoredChunk, error)
}

func (r lineBoundaryReader) VisibleEvidenceWithLineBoundaries(ctx context.Context, hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	return r.lookup(ctx, hits)
}

func TestSynthesisSourceLineBoundariesParity(t *testing.T) {
	marked := []domain.SourceLineBoundary{{Offset: 6, Kind: domain.SourceLineBreak}}
	body := "Page 3 " + strings.Repeat("pallet positions marked ", 200)
	hits := []domain.ScoredChunk{
		{Chunk: domain.Chunk{ID: "first", DocumentID: "doc", Text: body, Metadata: map[string]any{"collection": "archive"}}, Score: 0.9, ObservedIncarnation: "lifetime", ObservedSnapshot: "presearch"},
		{Chunk: domain.Chunk{ID: "wrong-collection", DocumentID: "other", Text: "Other text", VectorIncarnation: "write"}, Score: 0.8},
		{Chunk: domain.Chunk{ID: "post-only", DocumentID: "doc", Text: "Historical", Metadata: map[string]any{"collection": "archive"}}, Score: 0.7, ObservedIncarnation: "lifetime"},
	}
	for _, policy := range []string{config.SynthesisContextPolicyRanked, config.SynthesisContextPolicyDiverse} {
		t.Run(policy, func(t *testing.T) {
			cfg := &config.Config{SynthesisContextPolicy: policy, SynthesisContextTokens: 96}
			initial := QueryContext{AnswerMode: domain.AnswerModeEvidence, RetrievedChunks: hits, Collection: "archive"}
			disabled := initial
			calls := 0
			reader := lineBoundaryReader{lookup: func(_ context.Context, candidates []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
				calls++
				require.Len(t, candidates, 1)
				require.Equal(t, "presearch", candidates[0].ObservedSnapshot)
				require.Empty(t, candidates[0].ObservedIncarnation)
				require.Equal(t, body, candidates[0].Chunk.Text)
				candidates[0].ObservedIncarnation = "lifetime"
				candidates[0].Chunk.SourceLineBoundaries = marked
				return candidates, nil
			}}
			disabled.EvidenceVisibility = reader
			require.NoError(t, NewSynthesisStage(nil, cfg).Run(t.Context(), &disabled))
			require.Zero(t, calls)
			require.True(t, disabled.Truncated[0])
			enabled := initial
			enabled.EvidenceVisibility = reader
			cfg.PreserveSourceLineBoundaries = true
			require.NoError(t, NewSynthesisStage(nil, cfg).Run(t.Context(), &enabled))
			require.Equal(t, 1, calls)
			require.Equal(t, disabled.Excerpts, enabled.Excerpts)
			require.Equal(t, disabled.Truncated, enabled.Truncated)
			require.Equal(t, disabled.ContextTokens, enabled.ContextTokens)
			require.Equal(t, marked, enabled.RetrievedChunks[0].Chunk.SourceLineBoundaries)
			require.Nil(t, hits[0].Chunk.SourceLineBoundaries)
			require.Nil(t, enabled.RetrievedChunks[1].Chunk.SourceLineBoundaries)
			require.Nil(t, enabled.RetrievedChunks[2].Chunk.SourceLineBoundaries)
			enabled.RetrievedChunks[0].Chunk.SourceLineBoundaries[0].Offset++
			require.Equal(t, 6, marked[0].Offset)
		})
	}
}

func TestSynthesisSourceLineBoundariesLookupTimeout(t *testing.T) {
	for _, mode := range []string{"pool acquisition", "SQL stall", "reader deadline", "caller cancellation"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			hit := domain.ScoredChunk{Chunk: domain.Chunk{ID: "chunk", DocumentID: "doc", Text: "a b", VectorIncarnation: "write"}, Score: .9}
			disabled := QueryContext{AnswerMode: domain.AnswerModeEvidence, RetrievedChunks: []domain.ScoredChunk{hit}}
			// A quarter of the time left bounds the lookup, so each stage that waits for it takes 100 ms.
			cfg := &config.Config{SynthesisTimeout: 400 * time.Millisecond}
			require.NoError(t, NewSynthesisStage(nil, cfg).Run(ctx, &disabled))
			qc := QueryContext{AnswerMode: domain.AnswerModeEvidence, RetrievedChunks: []domain.ScoredChunk{hit}}
			connection := make(chan struct{}, 1)
			if mode != "pool acquisition" {
				connection <- struct{}{}
			}
			calls := 0
			qc.EvidenceVisibility = lineBoundaryReader{lookup: func(lookupCtx context.Context, _ []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
				calls++
				select {
				case <-lookupCtx.Done():
					return nil, lookupCtx.Err()
				case <-connection:
				}
				switch mode {
				case "reader deadline":
					readerCtx, stop := context.WithTimeout(lookupCtx, 0)
					defer stop()
					return nil, readerCtx.Err()
				case "caller cancellation":
					cancel()
				}
				<-lookupCtx.Done()
				return nil, lookupCtx.Err()
			}}
			cfg.PreserveSourceLineBoundaries = true
			err := NewSynthesisStage(nil, cfg).Run(ctx, &qc)
			require.Equal(t, 1, calls)
			if mode == "caller cancellation" {
				require.ErrorIs(t, err, context.Canceled)
				require.Empty(t, qc.Excerpts)
				return
			}
			require.NoError(t, ctx.Err())
			require.NoError(t, err)
			require.Equal(t, disabled.Excerpts, qc.Excerpts)
			require.Equal(t, disabled.FinishReason, qc.FinishReason)
			require.Nil(t, qc.RetrievedChunks[0].Chunk.SourceLineBoundaries)
		})
	}
}

func TestHydrateSourceLineBoundariesSkipsOnLowBudget(t *testing.T) {
	hit := domain.ScoredChunk{Chunk: domain.Chunk{ID: "chunk", DocumentID: "doc", Text: "a b", VectorIncarnation: "write"}}
	qc := &QueryContext{RetrievedChunks: []domain.ScoredChunk{hit}}
	qc.EvidenceVisibility = lineBoundaryReader{lookup: func(context.Context, []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		t.Fatal("optional lookup started with less than 10 ms left")
		return nil, nil
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
	defer cancel()
	if err := hydrateSourceLineBoundaries(ctx, qc, qc.RetrievedChunks); err != nil {
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	}
}

func TestHydrateSourceLineBoundariesLifetimeAndFailures(t *testing.T) {
	for _, mode := range []string{"no capability", "query error", "canceled", "expired", "missing", "body changed", "lifetime changed", "postgres observation", "write identity", "tagged attempt", "manifest"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			hit := domain.ScoredChunk{Chunk: domain.Chunk{ID: "chunk", DocumentID: "doc", Text: "a b"}, ObservedIncarnation: "observed", ObservedSnapshot: "presearch"}
			qc := &QueryContext{}
			switch mode {
			case "postgres observation":
				qc.vectorObservesIncarnation = true
				hit.ObservedSnapshot = ""
			case "write identity":
				hit.Chunk.VectorIncarnation = "write"
				hit.ObservedSnapshot = ""
			case "tagged attempt":
				hit.Chunk.Metadata = map[string]any{domain.VectorRevisionKey: "rev", domain.VectorAttemptKey: "attempt"}
				hit.ObservedSnapshot = ""
			case "manifest":
				hit.Chunk.RevisionID = "manifest"
				hit.ObservedSnapshot = ""
			}
			qc.RetrievedChunks = []domain.ScoredChunk{hit}
			if mode != "no capability" {
				qc.EvidenceVisibility = lineBoundaryReader{lookup: func(_ context.Context, hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
					require.Len(t, hits, 1)
					hits[0].ObservedIncarnation = "observed"
					hits[0].Chunk.SourceLineBoundaries = []domain.SourceLineBoundary{{Offset: 1, Kind: domain.SourceLineBreak}}
					switch mode {
					case "query error":
						return nil, errors.New("db unavailable")
					case "canceled":
						cancel()
					case "expired":
						return nil, context.DeadlineExceeded
					case "missing":
						return nil, nil
					case "body changed":
						hits[0].Chunk.Text = "a c"
					case "lifetime changed":
						hits[0].ObservedIncarnation = "replacement"
					}
					return hits, nil
				}}
			}
			err := hydrateSourceLineBoundaries(ctx, qc, []domain.ScoredChunk{hit})
			if mode == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
			}
			switch mode {
			case "postgres observation", "write identity", "tagged attempt", "manifest":
				require.Len(t, qc.RetrievedChunks[0].Chunk.SourceLineBoundaries, 1)
			default:
				require.Nil(t, qc.RetrievedChunks[0].Chunk.SourceLineBoundaries)
			}
		})
	}
}

func TestHydrateSourceLineBoundariesCapsOneScopedBatch(t *testing.T) {
	now := time.Now()
	auth := &ReadAuthorization{ExpiresAt: now.Add(time.Second), Now: func() time.Time { return now }}
	qc := &QueryContext{Authorization: auth}
	for i := range maxSynthesisExcerpts + 2 {
		id := strconv.Itoa(i)
		qc.RetrievedChunks = append(qc.RetrievedChunks, domain.ScoredChunk{Chunk: domain.Chunk{
			ID: domain.ChunkID(id), DocumentID: domain.DocumentID(id), Text: "Page 3", VectorIncarnation: "written",
		}})
	}
	calls := 0
	qc.EvidenceVisibility = lineBoundaryReader{lookup: func(_ context.Context, hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		calls++
		require.Len(t, hits, maxSynthesisExcerpts)
		require.Equal(t, domain.ChunkID("0"), hits[0].Chunk.ID)
		require.Equal(t, domain.ChunkID(strconv.Itoa(maxSynthesisExcerpts-1)), hits[len(hits)-1].Chunk.ID)
		// The credential expires while the batch is in flight.
		now = now.Add(time.Second)
		for i := range hits {
			hits[i].Chunk.SourceLineBoundaries = []domain.SourceLineBoundary{}
		}
		return hits, nil
	}}
	qc.AllowedDocumentIDs = []string{}
	require.NoError(t, hydrateSourceLineBoundaries(t.Context(), qc, qc.RetrievedChunks))
	require.Zero(t, calls)
	qc.AllowedDocumentIDs = nil
	require.NoError(t, hydrateSourceLineBoundaries(t.Context(), qc, qc.RetrievedChunks))
	require.Equal(t, 1, calls)
	for _, hit := range qc.RetrievedChunks {
		require.Nil(t, hit.Chunk.SourceLineBoundaries)
	}
	require.NoError(t, hydrateSourceLineBoundaries(t.Context(), qc, qc.RetrievedChunks))
	require.Equal(t, 1, calls)
}

func TestBuildLineView(t *testing.T) {
	line := func(offset int) domain.SourceLineBoundary {
		return domain.SourceLineBoundary{Offset: offset, Kind: domain.SourceLineBreak}
	}
	paragraph := func(offset int) domain.SourceLineBoundary {
		return domain.SourceLineBoundary{Offset: offset, Kind: domain.SourceParagraphBreak}
	}
	for _, tt := range []struct {
		name       string
		text       string
		boundaries []domain.SourceLineBoundary
		want       string
		ok         bool
	}{
		{"line breaks become newlines", "Intro line Page 3 of 48 Next line", []domain.SourceLineBoundary{line(10), line(23)}, "Intro line\nPage 3 of 48\nNext line", true},
		{"paragraph entries keep both newlines", "Intro\n\nPage 3 Next", []domain.SourceLineBoundary{paragraph(5), line(13)}, "Intro\n\nPage 3\nNext", true},
		{"unknown sidecar", "Intro line Page 3", nil, "", false},
		{"empty sidecar and no newline carries no evidence", "Intro line Page 3", []domain.SourceLineBoundary{}, "", false},
		{"offset not on a space", "Intro line Page 3", []domain.SourceLineBoundary{line(3)}, "", false},
		{"paragraph offset not on a pair", "Intro line Page 3", []domain.SourceLineBoundary{paragraph(5)}, "", false},
		{"offset out of range", "Intro line Page 3", []domain.SourceLineBoundary{line(40)}, "", false},
		{"offsets out of order", "a b c", []domain.SourceLineBoundary{line(3), line(1)}, "", false},
		{"newline beside a line break", "ab \n\ncd", []domain.SourceLineBoundary{line(2)}, "", false},
		{"newline after a stripped control", "Done. Page 3 of 48 \x00\nnext words", []domain.SourceLineBoundary{line(5), line(18)}, "", false},
		{"line separator beside a break", "Done. Page 3 of 48 \u2028next words", []domain.SourceLineBoundary{line(5), line(18)}, "", false},
		{"paragraph separator beside a break", "Done. Page 3 of 48 \u2029next words", []domain.SourceLineBoundary{line(5), line(18)}, "", false},
		{"stripped control between two breaks", "a \x00 b", []domain.SourceLineBoundary{line(1), line(3)}, "", false},
		{"controls vanish with their bytes", "Page\x003 \x00of\x0048 Next", []domain.SourceLineBoundary{line(6), line(13)}, "Page3\nof48\nNext", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := buildLineView(tt.text, tt.boundaries)
			require.Equal(t, tt.ok, ok)
			require.Equal(t, tt.want, got)
			if ok {
				require.True(t, lineViewMatches(sanitizeExcerpt(tt.text), got))
			}
		})
	}
}

func TestBuildLineViewRejectsSanitizerDivergence(t *testing.T) {
	for _, tt := range []struct {
		name       string
		body, view string
		want       bool
	}{
		{"space shown as newline", "a b c", "a\nb c", true},
		{"identical", "a b", "a b", true},
		{"newline shown as space", "a\n\nb", "a\n b", false},
		{"other byte changed", "a b", "a\nc", false},
		{"length differs", "a b", "a\nb ", false},
		{"marker rewrite changes length", "a <excerpt-1", "a\n‹excerpt-1", false},
		{"tab is not a line break", "a\tb", "a\nb", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, lineViewMatches(tt.body, tt.view))
		})
	}
	// Excerpt markers and controls beside a break sanitize identically in both
	// copies, so the view stays valid and the same length as the body.
	text := "Page 3 <excerpt-1 of\x0048 ‹/excerpt-1 next"
	marks := []domain.SourceLineBoundary{{Offset: 6, Kind: domain.SourceLineBreak}, {Offset: 17, Kind: domain.SourceLineBreak}}
	view, ok := buildLineView(text, marks)
	require.True(t, ok)
	require.Len(t, view, len(sanitizeExcerpt(text)))
	require.Equal(t, 2, strings.Count(view, "\n"))
}

type boundaryCalls struct {
	calls   int
	batches [][]domain.ChunkID
}

func recordingBoundaryReader(record *boundaryCalls, marks []domain.SourceLineBoundary) lineBoundaryReader {
	return lineBoundaryReader{lookup: func(_ context.Context, hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		record.calls++
		ids := make([]domain.ChunkID, 0, len(hits))
		for _, hit := range hits {
			ids = append(ids, hit.Chunk.ID)
		}
		record.batches = append(record.batches, ids)
		for i := range hits {
			hits[i].Chunk.SourceLineBoundaries = slices.Clone(marks)
		}
		return hits, nil
	}}
}

func boundaryCandidates(n int, text string) []domain.ScoredChunk {
	hits := make([]domain.ScoredChunk, n)
	for i := range hits {
		id := "chunk-" + strconv.Itoa(i)
		hits[i] = domain.ScoredChunk{
			Chunk: domain.Chunk{ID: domain.ChunkID(id), DocumentID: domain.DocumentID("doc-" + strconv.Itoa(i)), Text: text + " " + strconv.Itoa(i), VectorIncarnation: "written"},
			Score: .9 - float64(i)/1000,
		}
	}
	return hits
}

func TestDiverseSelectionHydratesBeforeTrim(t *testing.T) {
	marks := []domain.SourceLineBoundary{{Offset: 5, Kind: domain.SourceLineBreak}}
	run := func(t *testing.T, policy string) (QueryContext, *boundaryCalls) {
		t.Helper()
		record := &boundaryCalls{}
		qc := QueryContext{
			AnswerMode:      domain.AnswerModeEvidence,
			RetrievedChunks: boundaryCandidates(3, "Intro line"),
		}
		qc.EvidenceVisibility = recordingBoundaryReader(record, marks)
		cfg := &config.Config{SynthesisContextPolicy: policy, SynthesisContextTokens: 400, PreserveSourceLineBoundaries: true}
		require.NoError(t, NewSynthesisStage(nil, cfg).Run(t.Context(), &qc))
		return qc, record
	}

	diverse, diverseCalls := run(t, config.SynthesisContextPolicyDiverse)
	require.Equal(t, 1, diverseCalls.calls)
	require.Equal(t, []domain.ChunkID{"chunk-0", "chunk-1", "chunk-2"}, diverseCalls.batches[0],
		"the lookup covers every candidate that trimming receives, not only the selected ones")
	for _, hit := range diverse.RetrievedChunks {
		require.Equal(t, marks, hit.Chunk.SourceLineBoundaries)
	}

	// Selected chunks carry what a lookup after trimming would attach.
	after := QueryContext{RetrievedChunks: boundaryCandidates(3, "Intro line")}
	after.EvidenceVisibility = recordingBoundaryReader(&boundaryCalls{}, marks)
	require.NoError(t, hydrateSourceLineBoundaries(t.Context(), &after, diverse.Excerpts))
	for _, excerpt := range diverse.Excerpts {
		for i, hit := range diverse.RetrievedChunks {
			if hit.Chunk.ID == excerpt.Chunk.ID {
				require.Equal(t, after.RetrievedChunks[i].Chunk.SourceLineBoundaries, hit.Chunk.SourceLineBoundaries)
			}
		}
	}

	// The ranked policy keeps the lookup after trimming, over selected chunks.
	ranked, rankedCalls := run(t, config.SynthesisContextPolicyRanked)
	require.Equal(t, 1, rankedCalls.calls)
	selected := make([]domain.ChunkID, 0, len(ranked.Excerpts))
	for _, excerpt := range ranked.Excerpts {
		selected = append(selected, excerpt.Chunk.ID)
	}
	require.Equal(t, selected, rankedCalls.batches[0])
}

func TestDiverseSelectionBoundaryCap(t *testing.T) {
	marks := []domain.SourceLineBoundary{{Offset: 5, Kind: domain.SourceLineBreak}}
	record := &boundaryCalls{}
	qc := QueryContext{
		AnswerMode:      domain.AnswerModeEvidence,
		RetrievedChunks: boundaryCandidates(maxSynthesisExcerpts+20, "Intro line"),
	}
	qc.EvidenceVisibility = recordingBoundaryReader(record, marks)
	cfg := &config.Config{SynthesisContextPolicy: config.SynthesisContextPolicyDiverse, PreserveSourceLineBoundaries: true}
	require.NoError(t, NewSynthesisStage(nil, cfg).Run(t.Context(), &qc))
	require.Equal(t, 1, record.calls)
	require.Len(t, record.batches[0], maxSynthesisExcerpts)
	for i, hit := range qc.RetrievedChunks {
		if i < maxSynthesisExcerpts {
			require.Equal(t, marks, hit.Chunk.SourceLineBoundaries, "candidate %d", i)
		} else {
			require.Nil(t, hit.Chunk.SourceLineBoundaries, "candidate %d", i)
		}
	}
	views := buildLineViews(qc.RetrievedChunks)
	require.Len(t, views, len(qc.RetrievedChunks))
	for i, view := range views {
		require.Equal(t, i < maxSynthesisExcerpts, view != "", "candidate %d", i)
	}
}

func TestSettingsGateSourceLineLookup(t *testing.T) {
	for _, tt := range []struct {
		name     string
		policy   string
		preserve bool
		calls    int
	}{
		{"diverse with the flag", config.SynthesisContextPolicyDiverse, true, 1},
		{"diverse without the flag", config.SynthesisContextPolicyDiverse, false, 0},
		{"ranked with the flag", config.SynthesisContextPolicyRanked, true, 1},
		{"ranked without the flag", config.SynthesisContextPolicyRanked, false, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			record := &boundaryCalls{}
			qc := QueryContext{AnswerMode: domain.AnswerModeEvidence, RetrievedChunks: boundaryCandidates(2, "Intro line")}
			qc.EvidenceVisibility = recordingBoundaryReader(record, []domain.SourceLineBoundary{{Offset: 5, Kind: domain.SourceLineBreak}})
			cfg := &config.Config{SynthesisContextPolicy: tt.policy, PreserveSourceLineBoundaries: tt.preserve}
			require.NoError(t, NewSynthesisStage(nil, cfg).Run(t.Context(), &qc))
			require.Equal(t, tt.calls, record.calls)
		})
	}
}

func FuzzBuildLineView(f *testing.F) {
	f.Add("Intro line Page 3 of 48 Next line", uint64(0b11), uint8(1), uint16(10), uint8(1))
	f.Add("Intro\n\nPage 3 Next", uint64(0b1), uint8(2), uint16(5), uint8(2))
	f.Add("Page\x003 \x00of\x0048 <excerpt-1 Next", uint64(0xff), uint8(1), uint16(3), uint8(1))
	f.Add("", uint64(0), uint8(0), uint16(0), uint8(0))
	f.Fuzz(func(t *testing.T, text string, mask uint64, kind uint8, offset uint16, rawKind uint8) {
		if len(text) > 4<<10 {
			t.Skip()
		}
		// Boundaries marking each selected space, plus one arbitrary entry that
		// is usually invalid.
		var marks []domain.SourceLineBoundary
		spaces := 0
		for i := 0; i < len(text); i++ {
			if text[i] == ' ' {
				if mask>>(spaces%64)&1 == 1 {
					marks = append(marks, domain.SourceLineBoundary{Offset: i, Kind: domain.SourceLineBreak})
				}
				spaces++
			}
		}
		for _, candidate := range [][]domain.SourceLineBoundary{
			nil,
			marks,
			append(slices.Clone(marks), domain.SourceLineBoundary{Offset: int(offset), Kind: domain.SourceLineBoundaryKind(rawKind)}),
			{{Offset: int(offset), Kind: domain.SourceLineBoundaryKind(kind)}},
		} {
			view, ok := buildLineView(text, candidate)
			if !ok {
				require.Empty(t, view)
				continue
			}
			require.NotNil(t, candidate)
			require.True(t, domain.ValidateSourceLineBoundaries(text, candidate))
			body := sanitizeExcerpt(text)
			require.True(t, lineViewMatches(body, view))
			differing := 0
			for i := range body {
				if body[i] != view[i] {
					differing++
				}
			}
			lineBreaks := 0
			for _, mark := range candidate {
				if mark.Kind == domain.SourceLineBreak {
					lineBreaks++
				}
			}
			require.Equal(t, lineBreaks, differing)
			require.Equal(t, view[:len(view)/2], lineViewPrefix(view, body[:len(view)/2]))
		}
	})
}
