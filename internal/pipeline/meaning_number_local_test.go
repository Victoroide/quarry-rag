package pipeline

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalNumberReplacement(t *testing.T) {
	const swapA = "Section 4.2 requires signoff. Appendix 5.1 remains in force."
	const swapB = "Section 5.1 requires signoff. Appendix 4.2 remains in force."
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"section and appendix swap", swapA, swapB, true},
		{"swap with unchanged text", swapA, swapA, false},
		{"ordered dotted components", "Section 4.2 requires signoff.", "Section 2.4 requires signoff.", true},
		{"same dotted value", "Section 4.2 requires signoff.", "Section 4.2 requires signoff.", false},
		{"value repeated in an incidental footer", "Section 4.2 requires signoff. Page 5.1", "Section 5.1 requires signoff. Page 4.2", true},
		{"equal value only in an incidental footer", "Section 4.2 requires signoff. Page 5.1", "Section 4.2 requires signoff. Page 4.2", false},
		{"value repeated in another clause", "Section 4.2 requires signoff. Appendix 4.2 remains in force.", "Section 5.1 requires signoff. Appendix 4.2 remains in force.", true},
		{"different local numbers beside an equal occurrence",
			"Section 4.2 requires signoff. Section 5.1 requires signoff.",
			"Section 4.2 requires signoff. Section 1.5 requires signoff.", true},
		{"equal duplicate rows", "Row 4.2 applies. Row 4.2 applies.", "Row 4.2 applies.", false},
		{"identical anchors reordered", "Row 4.2 applies. Row 5.1 applies.", "Row 5.1 applies. Row 4.2 applies.", false},
		{"matched clauses reordered", swapA, "Appendix 5.1 remains in force. Section 4.2 requires signoff.", false},
		{"dates swapped", "Opens on 2026-03-15. Closes on 2026-04-15.", "Opens on 2026-04-15. Closes on 2026-03-15.", true},
		{"versions swapped", "Use v1.2 for staging. Run v1.3 for production.", "Use v1.3 for staging. Run v1.2 for production.", true},
		{"quantities swapped", "Send 12 kg north. Haul 30 kg south.", "Send 30 kg north. Haul 12 kg south.", true},
		{"quantities in identical rows", "Send 12 kg north. Send 30 kg north.", "Send 30 kg north. Send 12 kg north.", false},
		{"unmatched labels", "Alpha 4.2 beta gamma", "Gamma 2.4 delta alpha", false},
		{"value at another anchor", "Section 4.2 requires signoff. Appendix 5.1 remains in force.", "Section 4.2 requires signoff. Appendix 5.1 remains in force, ok.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertNumberReferenceDifference(t, tt.a, tt.b, tt.want)
		})
	}
}

func TestLocalNumberReplacementBoundaries(t *testing.T) {
	// A number whose anchor reaches a text edge is not compared locally.
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"empty bodies", "", "", false},
		{"empty against text", "", "Section 4.2 applies", false},
		{"all numeric bodies", "4.2", "2.4", false},
		{"all numeric lines", "4.2\n5.1", "5.1\n4.2", false},
		{"shared start boundary", "4.2 applies to staff", "2.4 applies to staff", false},
		{"shared end boundary", "Applies to staff 4.2", "Applies to staff 2.4", false},
		{"short boundary against longer context", "ab 4.2 cdefg", "xab 2.4 cdefg", false},
		{"short boundary against suffix of longer context", "b 4.2 cdefg", "ab 2.4 cdefg", false},
		{"shared short boundary", "ab 4.2 cdefg", "ab 2.4 cdefg", false},
		{"left only context", "Staff 4.2", "Staff 2.4", false},
		{"right only context", "4.2 staff only", "2.4 staff only", false},
		{"unmatched single sided context", "Staff 4.2 staff", "Staff 2.4 crew", false},
		{"line breaks read as spaces", "Section\n4.2 requires\nsignoff.", "Section 2.4 requires signoff.", true},
		{"leading zeroes are values", "Section 04.2 requires signoff.", "Section 4.2 requires signoff.", true},
		{"grouping is part of the value", "Send 1,200 units to depot.", "Send 12,00 units to depot.", true},
		{"thousands separators swapped", "Send 1,000 units. Keep 2,000 units. Done.", "Send 2,000 units. Keep 1,000 units. Done.", true},
		{"script digits are not folded", "Section ४.२ requires signoff.", "Section २.४ requires signoff.", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := sanitizeExcerpt(tt.a), sanitizeExcerpt(tt.b)
			assert.Equal(t, tt.want, meaningBearingDifference(a, b, false), "uncut")
			assert.Equal(t, tt.want, meaningBearingDifference(b, a, false), "uncut reversed")
		})
	}
}

func TestLocalNumberReplacementCutAndIncidental(t *testing.T) {
	const full = "Section 5.1 requires signoff. Appendix 4.2 remains in force."
	for _, tt := range []struct {
		name, cut, excerpt string
		wantCut, wantFull  bool
	}{
		{"retained change", "Section 4.2 requires signoff.", full, true, true},
		{"absence only in the cut tail", "Section 4.2 requires signoff.", "Section 4.2 requires signoff. Section 5.1 requires signoff.", false, true},
		{"both differences beyond the cut", "Section 4.2 requires signoff.", "Section 4.2 requires signoff. Appendix 5.1 remains in force.", false, false},
		{"cut right after a full anchor", "Section 4.2 requires", "Section 5.1 requires signoff.", true, true},
		{"cut inside a short right anchor", "Section 4.2 re", "Section 5.1 requires signoff.", false, false},
		{"cut inside the right anchor", "Section 4.2 req", "Section 5.1 requires signoff.", false, false},
		{"sentence-final number before the cut", "Opened in 2019.", "Opened in 2019. Closed in 2024.", false, true},
		{"shared label before the cut", "The fee is 10.", "The fee is 10. The rate is 20.", false, true},
		{"identical row label before the cut", "Fee 10.", "Fee 10. Fee 20.", false, true},
		{"cut at a decimal point", "Limit is 4.", "Limit is 4.2 units. The unit limit is 9.", false, true},
		{"cut after a line", "Fee 10\n", "Fee 10\nFee 20\n", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cut, excerpt := sanitizeExcerpt(numberPairPrefix+tt.cut), sanitizeExcerpt(numberPairPrefix+tt.excerpt)
			assert.Equal(t, tt.wantCut, meaningBearingDifference(cut, excerpt, true), "cut")
			assert.Equal(t, tt.wantFull, meaningBearingDifference(cut, excerpt, false), "complete")
		})
	}

	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"page range swapped", "See pages 20–24 in Appendix A.", "See pages 24–20 in Appendix A.", false},
		{"page label swapped", "Opens at Page 3 of the file.", "Opens at Page 5 of the file.", false},
		{"copyright years swapped", "© 2019–2024 Example Company", "© 2024–2019 Example Company", false},
		{"copyright notice", "Copyright 2024 Example Company", "Copyright 2025 Example Company", false},
		{"ratio spacing", "Mix at a ratio of 1 / 2 by volume.", "Mix at a ratio of 1/2 by volume.", false},
		{"hyphen against en dash", "Allowed range 10-20 units.", "Allowed range 10–20 units.", false},
		{"hyphen against em dash", "Allowed range 10-20 units.", "Allowed range 10—20 units.", false},
		{"en dash against em dash", "Allowed range 10–20 units.", "Allowed range 10—20 units.", false},
		{"range endpoints swapped", "Allowed range 10-20 units.", "Allowed range 20-10 units.", true},
		{"fullwidth digits match ascii", "Section ４.２ requires signoff.", "Section 4.2 requires signoff.", false},
		{"fullwidth digits swapped", "Ｓｅｃｔｉｏｎ ４.２ requires signoff.", "Section 2.4 requires signoff.", true},
		{"decomposed context matches composed", "Café 4.2 requires signoff.", "Café 4.2 requires signoff.", false},
		{"decomposed context swapped", "Café 4.2 requires signoff.", "Café 2.4 requires signoff.", true},
		{"bare caption number", "Figure 4.2 shows the dock. Table 5.1 lists the bays.", "Figure 5.1 shows the dock. Table 4.2 lists the bays.", true},
		{"dotted initial before a number", "See U.S. p. 4.2 for the rule. Section 5.1 applies.", "See U.S. p. 5.1 for the rule. Section 4.2 applies.", true},
		{"german page abbreviation", "Siehe S. 4.2 im Handbuch.", "Siehe S. 5.1 im Handbuch.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertNumberReferenceDifference(t, tt.a, tt.b, tt.want)
		})
	}
}

func TestLocalNumberReplacementDirections(t *testing.T) {
	a := extractMeaningSignals("Section 4.2 requires signoff. Section 5.1 requires signoff.", false)
	b := extractMeaningSignals("Section 4.2 requires signoff.", false)
	assert.False(t, localNumberReplacement(&a, &b), "a removed row replaces nothing")
	assert.False(t, localNumberReplacement(&b, &a), "every value of x is in y")
	c := extractMeaningSignals("Section 4.2 requires signoff. Section 6.3 requires signoff.", false)
	assert.True(t, localNumberReplacement(&a, &c), "each text holds a value the other lacks")
	assert.True(t, localNumberReplacement(&c, &a), "each text holds a value the other lacks")
	assert.False(t, localNumberReplacement(&a, &a))
	var zero meaningSignals
	assert.False(t, localNumberReplacement(&zero, &a))
	assert.False(t, localNumberReplacement(&a, &zero))
}

// TestLocalNumberReplacementContextEdits covers edits that change the words
// beside a number while every value keeps its row. Other rows still hold the
// old anchors, so only one text has a surplus there and nothing was replaced.
func TestLocalNumberReplacementContextEdits(t *testing.T) {
	const zones = "Zone 1 is open. Zone 2 is open. Zone 3 is open."
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"inserted word in the right window", zones, "Zone 1 is open. Zone 2 is open. Zone 3 is now open.", false},
		{"punctuation in the right window", zones, "Zone 1 is open. Zone 2 is open. Zone 3, is open.", false},
		{"typo fixed in the right window", "Fee 10 aplies. Fee 20 applies.", "Fee 10 applies. Fee 20 applies.", false},
		{"label changed in the left window", zones, "Zone 1 is open. Zone 2 is open. Area 3 is open.", false},
		{"removed row whose value appears elsewhere",
			"Fee 10 applies. Fee 20 applies. Fee 30 applies. Then 20 days.",
			"Fee 10 applies. Fee 30 applies. Then 20 days.", false},
		{"replacement by a value repeated at the same anchors",
			"Fee 10 applies. Fee 20 applies. Fee 30 applies.",
			"Fee 10 applies. Fee 10 applies. Fee 30 applies. Then 20 days.", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertNumberReferenceDifference(t, tt.a, tt.b, tt.want)
			x, y := extractMeaningSignals(sanitizeExcerpt(tt.a), false), extractMeaningSignals(sanitizeExcerpt(tt.b), false)
			assert.Equal(t, tt.want, localNumberReplacement(&x, &y), "local")
			assert.Equal(t, tt.want, localNumberReplacement(&y, &x), "local reversed")
		})
	}
}

// TestLocalNumberReplacementNegatorBesideNumber removes a negator beside one
// numbered row while the other rows keep it. The negation detector reports
// the change; the number check does not, because every value keeps its row.
func TestLocalNumberReplacementNegatorBesideNumber(t *testing.T) {
	for _, tt := range []struct {
		name, row, plain string
	}{
		{"korean", "구역%d에 안 간다. ", "구역%d에 간다. "},
		{"japanese", "区画%dには行かない。", "区画%dには行く。"},
	} {
		for _, n := range []int{2, 3} {
			t.Run(fmt.Sprint(tt.name, "/", n), func(t *testing.T) {
				var negated, plain strings.Builder
				for i := range n {
					fmt.Fprintf(&negated, tt.row, i)
					if i == n-1 {
						fmt.Fprintf(&plain, tt.plain, i)
						continue
					}
					fmt.Fprintf(&plain, tt.row, i)
				}
				a, b := negated.String(), plain.String()
				assert.True(t, meaningBearingDifference(a, b, false), "uncut")
				assert.True(t, meaningBearingDifference(b, a, false), "uncut reversed")
				x, y := extractMeaningSignals(a, false), extractMeaningSignals(b, false)
				assert.False(t, localNumberReplacement(&x, &y), "local")
				assert.False(t, localNumberReplacement(&y, &x), "local reversed")
			})
		}
	}
}

func TestDiverseSelectionLocalNumberReplacement(t *testing.T) {
	const swapA = "Section 4.2 requires signoff. Appendix 5.1 remains in force."
	const swapB = "Section 5.1 requires signoff. Appendix 4.2 remains in force."
	for _, tt := range []struct {
		name, a, b string
		wantSecond domain.ChunkID
	}{
		{"swapped section identifiers", swapA, swapB, "variant"},
		{"reordered equivalent clauses", swapA, "Appendix 5.1 remains in force. Section 4.2 requires signoff.", "other"},
		{"incidental page edit", swapA + " Page 3", swapA + " Page 4", "other"},
		{"incidental copyright edit", swapA + " © 2019–2024 Example", swapA + " © 2019–2025 Example", "other"},
		{"identical anchors reordered", "Row 4.2 applies. Row 5.1 applies.", "Row 5.1 applies. Row 4.2 applies.", "other"},
		{"format only edit", "Mix at a ratio of 1 / 2 by volume.", "Mix at a ratio of 1/2 by volume.", "other"},
		{"word inserted beside a number", "Zone 1 is open. Zone 2 is open. Zone 3 is open.", "Zone 1 is open. Zone 2 is open. Zone 3 is now open.", "other"},
		{"typo fixed beside a number", "Fee 10 aplies. Fee 20 applies.", "Fee 10 applies. Fee 20 applies.", "other"},
		{"value replaced by a repeated value", "Fee 10 applies. Fee 20 applies. Fee 30 applies.", "Fee 10 applies. Fee 10 applies. Fee 30 applies. Then 20 days.", "variant"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertNormalizedNumberSelection(t, tt.a, tt.b, tt.wantSecond)
		})
	}
}

func TestDiverseSelectionLocalNumberReplacementCap(t *testing.T) {
	chunks := func(a, b string) []domain.ScoredChunk {
		return []domain.ScoredChunk{
			{Chunk: domain.Chunk{ID: "first", DocumentID: "doc-a", Text: sanitizeExcerpt(textutil.NormalizeForIngest(numberPairPrefix + a))}, Score: .99},
			{Chunk: domain.Chunk{ID: "variant", DocumentID: "doc-b", Text: sanitizeExcerpt(textutil.NormalizeForIngest(numberPairPrefix + b))}, Score: .95},
			{Chunk: domain.Chunk{ID: "other", DocumentID: "doc-c", Text: "Only rail deliveries require a signed receipt."}, Score: .70},
		}
	}
	const budget, maxBytes = 1000, 1 << 20
	selectIDs := func(ctx context.Context, in []domain.ScoredChunk, maxExcerpts int) ([]domain.ChunkID, error) {
		out, _, err := selectDiverseChunks(ctx, in, nil, budget, .99, .99*.55, maxExcerpts, maxBytes)
		ids := make([]domain.ChunkID, len(out))
		for i, sc := range out {
			ids[i] = sc.Chunk.ID
		}
		return ids, err
	}

	const a, b = "Section 4.2 requires signoff. Appendix 5.1 remains in force.", "Section 5.1 requires signoff. Appendix 4.2 remains in force."
	ids, err := selectIDs(t.Context(), chunks(a, b), 2)
	require.NoError(t, err)
	assert.Equal(t, []domain.ChunkID{"first", "variant"}, ids, "the changed variant wins the last slot")

	ids, err = selectIDs(t.Context(), chunks(a, "Appendix 5.1 remains in force. Section 4.2 requires signoff."), 2)
	require.NoError(t, err)
	assert.Equal(t, []domain.ChunkID{"first", "other"}, ids, "an equivalent reordering loses the slot")

	ids, err = selectIDs(t.Context(), chunks(a+" Page 3", a+" Page 4"), 2)
	require.NoError(t, err)
	assert.Equal(t, []domain.ChunkID{"first", "other"}, ids, "an incidental edit loses the slot")

	ids, err = selectIDs(t.Context(), chunks(a, b), 1)
	require.NoError(t, err)
	assert.Equal(t, []domain.ChunkID{"first"}, ids)

	var wg sync.WaitGroup
	results := make([][]domain.ChunkID, 8)
	for i := range results {
		wg.Go(func() {
			got, selectErr := selectIDs(t.Context(), chunks(a, b), 2)
			assert.NoError(t, selectErr)
			results[i] = got
		})
	}
	wg.Wait()
	for _, got := range results {
		assert.Equal(t, []domain.ChunkID{"first", "variant"}, got)
	}

	ranked, _, err := trimChunksForSynthesis(t.Context(), chunks(a, b), budget, .55, config.SynthesisContextPolicyRanked, nil)
	require.NoError(t, err)
	require.Len(t, ranked, 3)
	assert.Equal(t, []domain.ChunkID{"first", "variant", "other"}, []domain.ChunkID{ranked[0].Chunk.ID, ranked[1].Chunk.ID, ranked[2].Chunk.ID})

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = selectIDs(canceled, chunks(a, b), 2)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = trimChunksForSynthesis(canceled, chunks(a, b), budget, .55, config.SynthesisContextPolicyDiverse, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestDiverseSelectionLocalNumberReplacementCutCopy(t *testing.T) {
	lead := strings.Repeat(numberPairPrefix, 3)
	for _, body := range []string{"Opened in 2019. Closed in 2024.", "The fee is 10. The rate is 20."} {
		text := textutil.NormalizeForIngest(lead + body)
		in := []domain.ScoredChunk{
			{Chunk: domain.Chunk{ID: "first", DocumentID: "doc-a", Text: text}, Score: .99},
			{Chunk: domain.Chunk{ID: "variant", DocumentID: "doc-b", Text: text}, Score: .95},
			{Chunk: domain.Chunk{ID: "other", DocumentID: "doc-c", Text: "Only rail deliveries require a signed receipt."}, Score: .70},
		}
		for _, extra := range []int{16, 22, 29} {
			out, truncated, err := selectDiverseChunks(t.Context(), in, nil, 1000, .99, .99*.55, 2, len(text)+len(lead)+extra)
			require.NoError(t, err)
			ids := make([]domain.ChunkID, len(out))
			for i, sc := range out {
				ids[i] = sc.Chunk.ID
			}
			assert.Equal(t, []domain.ChunkID{"first", "other"}, ids, "body %q, extra %d", body, extra)
			assert.Equal(t, []bool{false, false}, truncated, "body %q, extra %d", body, extra)
		}
	}
}

// repeatedAnchorBodies builds two passages that hold the same digit runs
// with the same anchors repeated n times. The change, when set, replaces the
// value of the last occurrence in the second passage.
func repeatedAnchorBodies(n int, change bool) (first, second string) {
	var x, y strings.Builder
	for i := range n {
		x.WriteString("Section 4.2 requires signoff. Appendix 5.1 remains in force. ")
		if change && i == n-1 {
			y.WriteString("Section 5.1 requires signoff. Appendix 4.2 remains in force. ")
			continue
		}
		y.WriteString("Section 4.2 requires signoff. Appendix 5.1 remains in force. ")
	}
	return x.String(), y.String()
}

func TestLocalNumberReplacementRepeatedAnchors(t *testing.T) {
	for _, n := range []int{1, 256, 512} {
		x, y := repeatedAnchorBodies(n, false)
		assert.False(t, meaningBearingDifference(x, y, false), "equal repeated rows, n=%d", n)
		x, y = repeatedAnchorBodies(n, true)
		assert.True(t, meaningBearingDifference(x, y, false), "late change, n=%d", n)
	}
}

func TestLocalNumberReplacementAllocationsScaleLinearly(t *testing.T) {
	for _, change := range []bool{false, true} {
		allocs := make(map[int]float64)
		for _, n := range []int{256, 512} {
			a, b := repeatedAnchorBodies(n, change)
			x, y := extractMeaningSignals(a, false), extractMeaningSignals(b, false)
			allocs[n] = testing.AllocsPerRun(5, func() {
				x.anchors, x.anchorsDone, y.anchors, y.anchorsDone = nil, false, nil, false
				localNumberReplacement(&x, &y)
				localNumberReplacement(&y, &x)
			})
		}
		assert.Less(t, allocs[512], 3*allocs[256], "doubling the occurrences stays under 3x, change=%v (%v -> %v)", change, allocs[256], allocs[512])
	}
}

func BenchmarkLocalNumberReplacementRepeatedAnchors(b *testing.B) {
	for _, change := range []bool{false, true} {
		for _, n := range []int{256, 512} {
			name := "equal"
			if change {
				name = "late change"
			}
			a, c := repeatedAnchorBodies(n, change)
			b.Run(fmt.Sprintf("%s/%d", name, n), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					x, y := extractMeaningSignals(a, false), extractMeaningSignals(c, false)
					if (localNumberReplacement(&x, &y) || localNumberReplacement(&y, &x)) != change {
						b.Fatal("unexpected comparison result")
					}
				}
			})
		}
	}
}

// edgeRowBodies returns two texts whose n numbers have no text on either side,
// in opposite orders, so every number is an edge row.
func edgeRowBodies(n int) (first, second string) {
	var x, y strings.Builder
	x.WriteString("Lead text here. Fee ")
	y.WriteString("Lead text here. Fee ")
	for i := range n {
		fmt.Fprintf(&x, "%d;", i+1)
		fmt.Fprintf(&y, "%d;", n-i)
	}
	x.WriteString(" end of list.")
	y.WriteString(" end of list.")
	return x.String(), y.String()
}

func TestLocalNumberReplacementEdgeRowsScaleLinearly(t *testing.T) {
	allocs := make(map[int]float64)
	for _, n := range []int{256, 512} {
		a, b := edgeRowBodies(n)
		x, y := extractMeaningSignals(a, false), extractMeaningSignals(b, false)
		assert.False(t, localNumberReplacement(&x, &y), "reordered rows, n=%d", n)
		assert.False(t, localNumberReplacement(&y, &x), "reordered rows, n=%d", n)
		allocs[n] = testing.AllocsPerRun(5, func() {
			x.anchors, x.anchorsDone, y.anchors, y.anchorsDone = nil, false, nil, false
			localNumberReplacement(&x, &y)
			localNumberReplacement(&y, &x)
		})
	}
	assert.Less(t, allocs[512], 3*allocs[256], "doubling the edge rows stays under 3x (%v -> %v)", allocs[256], allocs[512])
}

func BenchmarkLocalNumberReplacementEdgeRows(b *testing.B) {
	for _, n := range []int{256, 1024, 4096} {
		first, second := edgeRowBodies(n)
		x, y := extractMeaningSignals(first, false), extractMeaningSignals(second, false)
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				x.anchors, x.anchorsDone, y.anchors, y.anchorsDone = nil, false, nil, false
				if localNumberReplacement(&x, &y) || localNumberReplacement(&y, &x) {
					b.Fatal("unexpected comparison result")
				}
			}
		})
	}
}

// TestLocalNumberReplacementClauses covers anchors that stay inside the
// number's clause, so rows that only change order share their anchors.
func TestLocalNumberReplacementClauses(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"short rows reordered", "Row 4.2. Row 5.1. End of list.", "Row 5.1. Row 4.2. End of list.", false},
		{"semicolon rows reordered", "Fee 10; Fee 20; Tax 30; end", "Fee 20; Fee 10; Tax 30; end", false},
		{"comma rows reordered", "Fee 10, Fee 20, Tax 30, end", "Fee 20, Fee 10, Tax 30, end", false},
		{"one-letter rows reordered", "R 4.2. R 5.1. End.", "R 5.1. R 4.2. End.", false},
		{"long rows reordered", "Row 4.2 applies. Row 5.1 applies.", "Row 5.1 applies. Row 4.2 applies.", false},
		{"clause punctuation edited", "Fee 10; Fee 20.", "Fee 10. Fee 20.", false},
		{"different labels swapped", "A 4.2. B 5.1. End.", "A 5.1. B 4.2. End.", true},
		{"clause-final values swapped", "The fee is 10. The rate is 20. Done.", "The fee is 20. The rate is 10. Done.", true},
		{"dates at clause ends swapped", "Opens on 2026-03-15. Closes on 2026-04-15.", "Opens on 2026-04-15. Closes on 2026-03-15.", true},
		{"colon labels swapped", "Fee: 10; Tax: 20; end", "Fee: 20; Tax: 10; end", true},
		{"abbreviated labels swapped", "No. 5 and No. 6 apply.", "No. 6 and No. 5 apply.", true},
		{"ideographic sentences swapped", "価格は10円。税は20円。以上。", "価格は20円。税は10円。以上。", true},
		{"ideographic list swapped", "A10、B20、C30。", "A20、B10、C30。", true},
		{"value moved between flattened rows", "Fee 10 Fee 20 Tax 30 end", "Fee 10 Tax 20 Fee 30 end", true},
		{"list items reordered", "See sections 4, 5 and 6 first. End.", "See sections 5, 4 and 6 first. End.", false},
		{"pair items reordered", "Fees 10, 20. End.", "Fees 20, 10. End.", false},
		{"pair items reordered beside another pair", "Fees 10, 20. Taxes 30, 40. End.", "Fees 20, 10. Taxes 30, 40. End.", false},
		{"signed list items reordered", "Range -5, 10 and 15 here. End.", "Range 10, -5 and 15 here. End.", false},
		{"value moved to another labeled list", "Fees 10, 20. Taxes 30, 40. End.", "Fees 10, 40. Taxes 30, 20. End.", true},
		{"unspaced unlabeled items reordered", "Fee 10;20;30; end", "Fee 20;10;30; end", false},
		{"tight semicolon rows reordered", "Fee 77;Fee 96;Fee 31; Done.", "Fee 96;Fee 77;Fee 31; Done.", false},
		{"tight comma rows reordered", "Fee 77,Fee 96,Fee 31, Done.", "Fee 96,Fee 77,Fee 31, Done.", false},
		{"four-letter tight semicolon rows reordered", "Rate 77;Rate 96; Rate 31; Done.", "Rate 96;Rate 77; Rate 31; Done.", false},
		{"two-letter tight semicolon rows reordered", "No 7;No 9; No 3; Done.", "No 9;No 7; No 3; Done.", false},
		{"space before semicolon rows reordered", "Fee 77 ; Fee 96; Fee 31 ; Done.", "Fee 96 ; Fee 77; Fee 31 ; Done.", false},
		{"mixed tight and spaced marks reordered", "Fee 77;Fee 96. Fee 31; Done.", "Fee 96;Fee 77. Fee 31; Done.", false},
		{"ideographic comma rows reordered", "料金10円、料金20円、料金30円、以上。", "料金20円、料金10円、料金30円、以上。", false},
		{"ideographic sentence rows reordered", "料金10円。料金20円。料金30円。以上。", "料金20円。料金10円。料金30円。以上。", false},
		{"spaced unlabeled items reordered", "Fee 10; 20; 30; end", "Fee 20; 10; 30; end", false},
		{"tight semicolon rows swapped", "Fee 77;Tax 96;Fee 31; Done.", "Fee 96;Tax 77;Fee 31; Done.", true},
		{"tight comma rows swapped", "Fee 77,Tax 96,Fee 31, Done.", "Fee 96,Tax 77,Fee 31, Done.", true},
		{"space before semicolon rows swapped", "Fee 77 ; Tax 96; Fee 31 ; Done.", "Fee 96 ; Tax 77; Fee 31 ; Done.", true},
		{"list item swapped with another label", "Fee 10; 20; 30; Tax 40. End.", "Fee 10; 40; 30; Tax 20. End.", true},
		{"tight list item swapped with another label", "Fee 10;20;30;Tax 40. End.", "Fee 10;40;30;Tax 20. End.", true},
		{"sentence list item swapped with another label", "Fee 10. 20. 30. Tax 40. End.", "Fee 10. 40. 30. Tax 20. End.", true},
		{"items swapped between two lists", "Fee 10; 20; Tax 30; 40. End.", "Fee 10; 40; Tax 30; 20. End.", false},
		{"labeled lists with items reordered", "Fee 10; 20; Tax 30; 40. End.", "Tax 30; 40; Fee 10; 20. End.", false},
		{"unheaded list item swapped with a label", "Lead text here. 20; 30; Tax 40. End.", "Lead text here. 40; 30; Tax 20. End.", false},
		{"list item swapped with same label", "Fee 10; 20; 30; Fee 40. End.", "Fee 10; 40; 30; Fee 20. End.", false},
		{"repeated values reordered within two lists", "Fee 10; 20; Tax 30; 20; 10. End.", "Fee 20; 10; Tax 30; 10; 20. End.", false},
		{"repeated values reordered within longer lists", "Fee 10; 20; 30; Tax 40; 20; 10. End.", "Fee 20; 10; 30; Tax 40; 10; 20. End.", false},
		{"lists that share values reordered", "Lead text here. Fee 30; 10; 30; 10; Tax 20; 10; 30; 20; Rent 20; 40; 10; Levy 40; 20; 20", "Lead text here. Fee 10; 10; 30; 30; Tax 30; 10; 20; 20; Rent 10; 20; 40; Levy 20; 20; 40", false},
		{"lists whose heads trade values reordered", "Lead text here. Fee 20; 30; 10; Tax 30; 20. End.", "Lead text here. Fee 30; 10; 20; Tax 20; 30. End.", false},
		{"two lists with the same values reordered", "Fee 10; 20; Tax 20; 10. End.", "Fee 20; 10; Tax 10; 20. End.", false},
		{"labels swapped with their lists", "Fee 30. 10. 20. Tax 20. 40; end", "Tax 30. 10. 20. Fee 20. 40; end", true},
		{"labels swapped with their lists and a value changed", "Fee 10; 20; 30; Tax 40; 50. End.", "Tax 10; 20; 30; Fee 40; 60. End.", true},
		{"renamed list reordered", "Fee 10; 20; 30; Tax 40. End.", "Charge 20; 10; 30; Tax 40. End.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertNumberReferenceDifference(t, tt.a, tt.b, tt.want)
		})
	}
	const tail = " Keep this copy with the files in the records office."
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"start-edge list item swapped with another label", "Fee 10; 20; 30; Tax 40. End.", "Fee 10; 40; 30; Tax 20. End.", true},
		{"start-edge tight list item swapped with another label", "Fee 10;20;30;Tax 40. End.", "Fee 10;40;30;Tax 20. End.", true},
		{"start-edge list items reordered", "Fee 10; 20; 30;", "Fee 20; 10; 30;", false},
		{"start-edge list items reordered with trailer", "Fee 10; 20; 30; end", "Fee 20; 10; 30; end", false},
		{"start-edge lists whose heads trade values reordered", "Fee 20; 30; 10; Tax 30; 20. End.", "Fee 30; 10; 20; Tax 20; 30. End.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := sanitizeExcerpt(tt.a), sanitizeExcerpt(tt.b)
			assert.Equal(t, tt.want, meaningBearingDifference(a, b, false), "uncut")
			assert.Equal(t, tt.want, meaningBearingDifference(b, a, false), "uncut reversed")
			assert.Equal(t, tt.want, meaningBearingDifference(a, b+tail, true), "cut")
			assert.Equal(t, tt.want, meaningBearingDifference(b, a+tail, true), "cut reversed")
		})
	}
}

// TestLocalNumberReplacementLineView covers stored source lines, which bound
// anchors like clauses. A line that starts with a number continues the line
// before it.
func TestLocalNumberReplacementLineView(t *testing.T) {
	lines := func(rows string) string { return numberPairPrefix + "\n" + rows + "\nEnd of table." }
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"rows reordered", lines("Fee 10\nFee 20\nTax 30"), lines("Fee 20\nFee 10\nTax 30"), false},
		{"value moved to another label", lines("Fee 10\nFee 20\nTax 30"), lines("Fee 10\nTax 20\nFee 30"), true},
		{"wrapped number keeps its label", numberPairPrefix + "Section\n4.2 requires signoff.", numberPairPrefix + "Section\n2.4 requires signoff.", true},
		{"wrapped signed number keeps its label", numberPairPrefix + "Store at\n-5 degrees now.", numberPairPrefix + "Store at\n5 degrees now.", true},
		{"bullet rows reordered", lines("- Fee 10\n- Fee 20\n- Tax 30"), lines("- Fee 20\n- Fee 10\n- Tax 30"), false},
		{"first row shares lead line", numberPairPrefix + "Fee 10\nFee 20\nTax 30\nEnd of table.", numberPairPrefix + "Fee 20\nFee 10\nTax 30\nEnd of table.", false},
		{"repeated label rows reordered", lines("Fee 10\nFee 20\nFee 30"), lines("Fee 20\nFee 10\nFee 30"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, meaningBearingViewDifference(tt.a, tt.b, false))
			assert.Equal(t, tt.want, meaningBearingViewDifference(tt.b, tt.a, false))
		})
	}
	rows := func(rows string) string { return referenceLinePrefix + "\n" + rows + "\n" + referenceLineSuffix }
	assert.Equal(t, idsWhenDuplicate, trimWithViews(t, referenceLineChunks(rows("Fee 10\nFee 20\nTax 30"), rows("Fee 20\nFee 10\nTax 30"), true)))
	assert.Equal(t, idsWhenDistinct, trimWithViews(t, referenceLineChunks(rows("Fee 10\nFee 20\nTax 30"), rows("Fee 10\nTax 20\nFee 30"), true)))
}

// TestLocalNumberReplacementTextEdges covers numbers whose anchor reaches a
// text edge. They are not compared locally, while the aligned check still
// sees a new value there.
func TestLocalNumberReplacementTextEdges(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
	}{
		{"chunk start numbers", "3. The vendor shall deliver the goods. 4. The buyer shall pay within 30 days of delivery.", "4. The buyer shall pay within 30 days of delivery. The agent countersigns the receipt under clause 3 ok."},
		{"start edge", "4.2 applies to staff", "2.4 applies to staff"},
		{"end edge", "Applies to staff 4.2", "Applies to staff 2.4"},
		{"short start edge", "ab 4.2 cdefg", "ab 2.4 cdefg"},
		{"left context only", "Staff 4.2", "Staff 2.4"},
		{"right context only", "4.2 staff only", "2.4 staff only"},
		{"end value with its digits elsewhere", "Lead text here. We stock 20 crates. The fee is 10.", "Lead text here. We ship 10 boxes. The fee is 20."},
		{"start value with its digits elsewhere", "10 units ship today. We stock 20 crates here.", "20 units ship today. We ship 10 boxes here."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := sanitizeExcerpt(tt.a), sanitizeExcerpt(tt.b)
			assert.False(t, meaningBearingDifference(a, b, false), "uncut")
			assert.False(t, meaningBearingDifference(b, a, false), "uncut reversed")
			assert.False(t, meaningBearingDifference(a, b, true), "cut")
			assert.False(t, meaningBearingDifference(b, a, true), "cut reversed")
		})
	}
	// First and last rows that swap values at matching windows on each edge
	// count as a local replacement.
	t.Run("first and last rows swapped", func(t *testing.T) {
		t.Run("borrowed window reaches the start", func(t *testing.T) {
			a, b := sanitizeExcerpt("Fee is 10. Rate is 20."), sanitizeExcerpt("Fee is 20. Rate is 10.")
			assert.True(t, meaningBearingDifference(a, b, false), "uncut")
			assert.True(t, meaningBearingDifference(b, a, false), "uncut reversed")
			assert.True(t, meaningBearingDifference(a, b, true), "cut")
			assert.True(t, meaningBearingDifference(b, a, true), "cut reversed")
			x, y := extractMeaningSignals(a, false), extractMeaningSignals(b, false)
			assert.True(t, localNumberReplacement(&x, &y), "local")
			assert.True(t, localNumberReplacement(&y, &x), "local reversed")
		})
		for _, tt := range []struct{ name, a, b string }{
			{"sentences swapped at edges", "fee 92 a b. tax 91 a b. rate 18 a b.", "fee 18 a b. tax 91 a b. rate 92 a b."},
			{"colon rows swapped at edges", "fee: 18. tax: 45.", "fee: 45. tax: 18."},
			{"line rows swapped at edges", "fee 39\ntax 34", "fee 34\ntax 39"},
			{"paired rows swapped at edges", "Fees 10, 20. Taxes 30, 40.", "Fees 30, 20. Taxes 10, 40."},
		} {
			t.Run(tt.name, func(t *testing.T) {
				a, b := sanitizeExcerpt(tt.a), sanitizeExcerpt(tt.b)
				assert.True(t, meaningBearingDifference(a, b, false), "uncut")
				assert.True(t, meaningBearingDifference(b, a, false), "uncut reversed")
				x, y := extractMeaningSignals(a, false), extractMeaningSignals(b, false)
				assert.True(t, localNumberReplacement(&x, &y), "local")
				assert.True(t, localNumberReplacement(&y, &x), "local reversed")
			})
		}
	})
	// Reordered rows and non-swaps at text edges keep the overlap penalty.
	t.Run("edge rows kept", func(t *testing.T) {
		const tail = " Keep this copy with the files in the records office."
		for _, tt := range []struct{ name, a, b string }{
			{"same label swapped at edges", "Fee 10. Tax 5. Fee 20.", "Fee 20. Tax 5. Fee 10."},
			{"same label semicolon rows reordered at edges", "Fee 10; Tax 5; Fee 20;", "Fee 20; Tax 5; Fee 10;"},
			{"paired rows reordered at edges", "Fees 10, 20. Taxes 30, 40.", "Fees 30, 40. Taxes 10, 20."},
			{"borrowed rows reordered at edges", "Fee is 10. Rate is 20.", "Rate is 20. Fee is 10."},
			{"edge to middle swap", "4.2 applies here. Rule 5.1 applies there.", "5.1 applies here. Rule 4.2 applies there."},
		} {
			t.Run(tt.name, func(t *testing.T) {
				a, b := sanitizeExcerpt(tt.a), sanitizeExcerpt(tt.b)
				assert.False(t, meaningBearingDifference(a, b, false), "uncut")
				assert.False(t, meaningBearingDifference(b, a, false), "uncut reversed")
				assert.False(t, meaningBearingDifference(a, b+tail, true), "cut")
				assert.False(t, meaningBearingDifference(b, a+tail, true), "cut reversed")
				assert.False(t, meaningBearingDifference(a, b, true), "cut same")
				assert.False(t, meaningBearingDifference(b, a, true), "cut same reversed")
			})
		}
	})
	// The same swaps after a lead and before a following clause are inside
	// the text and still count.
	for _, tt := range []struct{ name, a, b string }{
		{"start of a clause", "4.2 applies to staff today.", "2.4 applies to staff today."},
		{"end of a clause", "Applies to staff 4.2. Done.", "Applies to staff 2.4. Done."},
		{"short context inside a clause", "ab 4.2 cdefg", "ab 2.4 cdefg"},
		{"left context inside a clause", "Staff 4.2. Done.", "Staff 2.4. Done."},
		{"right context inside a clause", "4.2 staff only. Done.", "2.4 staff only. Done."},
		{"borrowed window inside the text", "Fee is 10. Rate is 20. Done.", "Fee is 20. Rate is 10. Done."},
	} {
		t.Run(tt.name, func(t *testing.T) { assertNumberReferenceDifference(t, tt.a, tt.b, true) })
	}
	// A new value at an edge is still an aligned edit.
	for _, tt := range []struct{ name, a, b string }{
		{"aligned edit at the start", "4.2 applies to staff", "4.3 applies to staff"},
		{"aligned edit at the end", "Applies to staff 4.2", "Applies to staff 4.3"},
		{"aligned edit in the last sentence", "Lead text here. The fee is 10.", "Lead text here. The fee is 20."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := sanitizeExcerpt(tt.a), sanitizeExcerpt(tt.b)
			assert.True(t, meaningBearingDifference(a, b, false), "uncut")
			assert.True(t, meaningBearingDifference(b, a, false), "uncut reversed")
			assert.True(t, meaningBearingDifference(a, b, true), "cut")
			assert.True(t, meaningBearingDifference(b, a, true), "cut reversed")
		})
	}
}

// TestLocalNumberReplacementEdgeRows covers rows reordered into or out of a
// text edge. The edge number is not compared at its own window, but its value
// still counts as held at a compatible anchor pair in the other text.
func TestLocalNumberReplacementEdgeRows(t *testing.T) {
	const tail = " Keep this copy with the files in the records office."
	for _, tt := range []struct{ name, a, b string }{
		{"labeled pairs reordered", "Lead text here. Fees 10, 20. Taxes 30, 40.", "Lead text here. Taxes 30, 40. Fees 10, 20."},
		{"rows reordered at the start", "Row 4.2. Row 5.1. Row 6.3. End of list.", "Row 5.1. Row 4.2. Row 6.3. End of list."},
		{"semicolon rows reordered at the start", "Fee 10; Fee 20; Tax 30; end", "Fee 20; Fee 10; Tax 30; end"},
		{"line rows reordered at the start", "Fee 10\nFee 20\nFee 25\nTax 30\nend", "Fee 20\nFee 10\nFee 25\nTax 30\nend"},
		{"rows reordered at the end", "Intro text for the list. Row 4.2. Row 5.1. Row 6.3.", "Intro text for the list. Row 4.2. Row 6.3. Row 5.1."},
		{"unlabeled rows reordered", "Fee;10;Tax;20;30;", "Fee;10;Tax;30;20;"},
		{"sentences ending at the window limit", "Lead text here. Fee 10 a b. Fee 20 a b.", "Lead text here. Fee 20 a b. Fee 10 a b."},
		{"list sentences ending at the window limit", "Lead text here. Fees 10, 30. Fees 20, 30.", "Lead text here. Fees 20, 30. Fees 10, 30."},
		{"signed list sentences ending at the window limit", "Lead text here. Taxs 10, -5. Taxs 20, -5.", "Lead text here. Taxs 20, -5. Taxs 10, -5."},
		{"comma rows ending at the window limit", "Lead text here. Fee 10 a b, Fee 20 a b,", "Lead text here. Fee 20 a b, Fee 10 a b,"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := sanitizeExcerpt(tt.a), sanitizeExcerpt(tt.b)
			assert.False(t, meaningBearingDifference(a, b, false), "uncut")
			assert.False(t, meaningBearingDifference(b, a, false), "uncut reversed")
			assert.False(t, meaningBearingDifference(a, b+tail, true), "cut")
			assert.False(t, meaningBearingDifference(b, a+tail, true), "cut reversed")
			x, y := extractMeaningSignals(a, false), extractMeaningSignals(b, false)
			assert.False(t, localNumberReplacement(&x, &y), "local")
			assert.False(t, localNumberReplacement(&y, &x), "local reversed")
		})
	}
	// A value moved to another label still counts when the last row ends on
	// the window limit.
	for _, tt := range []struct{ name, a, b string }{
		{"sentences", "Lead text here. Fee 10 a b. Tax 20 a b.", "Lead text here. Fee 20 a b. Tax 10 a b."},
		{"comma rows", "Lead text here. Fee 10 a b, Tax 20 a b,", "Lead text here. Fee 20 a b, Tax 10 a b,"},
	} {
		t.Run(tt.name+" moved to another label", func(t *testing.T) {
			a, b := sanitizeExcerpt(tt.a), sanitizeExcerpt(tt.b)
			assert.True(t, meaningBearingDifference(a, b, false), "uncut")
			assert.True(t, meaningBearingDifference(b, a, false), "uncut reversed")
			assert.True(t, meaningBearingDifference(a, b+tail, true), "cut")
			assert.True(t, meaningBearingDifference(b, a+tail, true), "cut reversed")
			x, y := extractMeaningSignals(a, false), extractMeaningSignals(b, false)
			assert.True(t, localNumberReplacement(&x, &y), "local")
			assert.True(t, localNumberReplacement(&y, &x), "local reversed")
		})
	}
	// A swap between different labels still counts when the cut text holds
	// one of the values at its edge.
	a := sanitizeExcerpt(numberPairPrefix + "Opens on 2026-03-15. Closes on 2026-04-15.")
	b := sanitizeExcerpt(numberPairPrefix + "Opens on 2026-04-15. Closes on 2026-03-15." + tail)
	x, y := extractMeaningSignals(a, true), extractMeaningSignals(b, false)
	assert.True(t, localNumberReplacement(&x, &y))
	assert.True(t, localNumberReplacement(&y, &x))
	assert.NotEmpty(t, x.edgeRows, "the cut text holds an edge row")
	assert.True(t, meaningBearingDifference(a, b, true))
}

// TestCompatibleAnchorKeys pins the check that lets an edge row stand for a
// row whose window it truncates.
func TestCompatibleAnchorKeys(t *testing.T) {
	key := numberAnchorKey{" fee is ", " per day"}
	for _, tt := range []struct {
		name string
		edge numberAnchorKey
		want bool
	}{
		{"same key", key, true},
		{"empty key", numberAnchorKey{}, true},
		{"left truncated at the start", numberAnchorKey{"is ", " per day"}, true},
		{"right truncated at the end", numberAnchorKey{" fee is ", " per"}, true},
		{"longer known side", numberAnchorKey{"the fee is ", " per day today"}, true},
		{"other left words", numberAnchorKey{" tax is ", " per day"}, false},
		{"other right words", numberAnchorKey{" fee is ", " a day"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, compatibleKeys(key, tt.edge))
			assert.Equal(t, tt.want, compatibleKeys(tt.edge, key))
		})
	}
}

// TestEdgeWindowHolds pins where an edge row counts as held.
func TestEdgeWindowHolds(t *testing.T) {
	for _, tt := range []struct {
		name string
		row  edgeWindow
		key  numberAnchorKey
		want bool
	}{
		{"empty key with list at same key", edgeWindow{key: numberAnchorKey{left: " fee "}, bare: true}, numberAnchorKey{left: " fee "}, true},
		{"empty key with list at compatible key", edgeWindow{key: numberAnchorKey{left: " fee "}, bare: true}, numberAnchorKey{left: "a fee "}, true},
		{"empty key with list at other key", edgeWindow{key: numberAnchorKey{left: " fee "}, bare: true}, numberAnchorKey{left: " tax "}, false},
		{"empty key with no list at fee", edgeWindow{}, numberAnchorKey{left: " fee "}, true},
		{"empty key with no list at tax", edgeWindow{}, numberAnchorKey{left: " tax "}, true},
		{"empty key with no list at empty key", edgeWindow{}, numberAnchorKey{}, true},
		{"non-empty key at compatible key", edgeWindow{key: numberAnchorKey{left: "fee "}}, numberAnchorKey{left: " fee "}, true},
		{"non-empty key at extended key", edgeWindow{key: numberAnchorKey{left: "fee "}}, numberAnchorKey{left: "a fee "}, true},
		{"non-empty key at other key", edgeWindow{key: numberAnchorKey{left: "fee "}}, numberAnchorKey{left: " tax "}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.row.holds(tt.key))
		})
	}
}

// TestUnmatchedEdgeRows pins which of the edge rows that both texts hold
// cancel: rows of the same list first, then rows of lists that moved with
// their values, then rows whose list keys are compatible.
func TestUnmatchedEdgeRows(t *testing.T) {
	fee, tax := numberAnchorKey{left: " fee "}, numberAnchorKey{left: " tax "}
	item := func(list numberAnchorKey, n int) edgeWindow { return edgeWindow{key: list, bare: true, n: n} }
	row := func(key numberAnchorKey, n int) edgeWindow { return edgeWindow{key: key, at: edgeStart, n: n} }
	labeled := func(key numberAnchorKey, values ...string) map[numberAnchorKey]map[string]int {
		counts := map[string]int{}
		for _, v := range values {
			counts[v]++
		}
		return map[numberAnchorKey]map[string]int{key: counts}
	}
	none := []edgeWindow{}
	for _, tt := range []struct {
		name               string
		xAnchors, yAnchors map[numberAnchorKey]map[string]int
		x, y, wantX, wantY []edgeWindow
	}{
		{
			"same list before an earlier window of another list", nil, nil,
			[]edgeWindow{item(fee, 1), item(tax, 1)}, []edgeWindow{item(tax, 1)},
			[]edgeWindow{item(fee, 1)}, none,
		},
		{
			"same list with repeated rows", nil, nil,
			[]edgeWindow{item(fee, 1), item(tax, 2)}, []edgeWindow{item(tax, 2)},
			[]edgeWindow{item(fee, 1)}, none,
		},
		{
			"rows left after their own list cancel a list that moved", nil, nil,
			[]edgeWindow{item(fee, 1), item(tax, 2)}, []edgeWindow{item(tax, 1), item(fee, 2)},
			none, none,
		},
		{
			"items of a renamed list", nil, nil,
			[]edgeWindow{item(fee, 1)}, []edgeWindow{item(tax, 1)},
			none, none,
		},
		{
			"items of lists that hold other values stay", labeled(fee, "30"), labeled(tax, "40"),
			[]edgeWindow{item(fee, 1)}, []edgeWindow{item(tax, 1)},
			[]edgeWindow{item(fee, 1)}, []edgeWindow{item(tax, 1)},
		},
		{
			"a list that keeps its values under its own key does not move",
			labeled(fee, "10"),
			map[numberAnchorKey]map[string]int{fee: {"10": 1, "20": 1}, tax: {"10": 1}},
			[]edgeWindow{item(fee, 1)}, []edgeWindow{item(tax, 1)},
			[]edgeWindow{item(fee, 1)}, []edgeWindow{item(tax, 1)},
		},
		{
			"items of lists whose keys agree in the part they show",
			labeled(numberAnchorKey{left: "fee "}, "10"), labeled(fee, "30"),
			[]edgeWindow{item(numberAnchorKey{left: "fee "}, 1)}, []edgeWindow{item(fee, 1)},
			none, none,
		},
		{
			"rows with compatible keys", nil, nil,
			[]edgeWindow{row(numberAnchorKey{left: "fee "}, 2)}, []edgeWindow{row(fee, 1)},
			[]edgeWindow{row(numberAnchorKey{left: "fee "}, 1)}, none,
		},
		{
			"rows with other keys", nil, nil,
			[]edgeWindow{row(fee, 1)}, []edgeWindow{row(tax, 1)},
			[]edgeWindow{row(fee, 1)}, []edgeWindow{row(tax, 1)},
		},
		{
			"same list at different edge sides", nil, nil,
			[]edgeWindow{{key: fee, at: edgeStart, bare: true, n: 1}}, []edgeWindow{item(tax, 1), item(fee, 1)},
			none, []edgeWindow{item(tax, 1)},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, side := range []struct {
				name               string
				xAnchors, yAnchors map[numberAnchorKey]map[string]int
				x, y, wantX, wantY []edgeWindow
			}{
				{"forward", tt.xAnchors, tt.yAnchors, tt.x, tt.y, tt.wantX, tt.wantY},
				{"reverse", tt.yAnchors, tt.xAnchors, tt.y, tt.x, tt.wantY, tt.wantX},
			} {
				x := &meaningSignals{anchors: side.xAnchors, edgeRows: map[string][]edgeWindow{"20": slices.Clone(side.x)}}
				y := &meaningSignals{anchors: side.yAnchors, edgeRows: map[string][]edgeWindow{"20": slices.Clone(side.y)}}
				xs, ys := unmatchedEdgeRows(x, y)
				assert.Equal(t, side.wantX, xs["20"], side.name)
				assert.Equal(t, side.wantY, ys["20"], side.name)
				assert.Equal(t, side.x, x.edgeRows["20"], "%s: x is not changed", side.name)
				assert.Equal(t, side.y, y.edgeRows["20"], "%s: y is not changed", side.name)
			}
		})
	}
}

// TestEdgeRowsSwapped directly tests the edge-row swap rule and its branches.
func TestEdgeRowsSwapped(t *testing.T) {
	run := func(a, b string) bool {
		x, y := extractMeaningSignals(sanitizeExcerpt(a), false), extractMeaningSignals(sanitizeExcerpt(b), false)
		x.numberAnchors()
		y.numberAnchors()
		xEdges, yEdges := unmatchedEdgeRows(&x, &y)
		return edgeRowsSwapped(&x, &y, xEdges, yEdges)
	}
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"first and last rows swapped", "Fee is 10. Rate is 20.", "Fee is 20. Rate is 10.", true},
		{"target value also held at compatible middle row", "Fee is 10. Fee is 10. Rate is 20.", "Fee is 20. Fee is 10. Rate is 10.", false},
		{"only start edge rows", "Fee is 10. Rate is 20. Done.", "Fee is 20. Rate is 10. Done.", false},
		{"only one text has both edges", "Fee is 10. Rate is 20.", "Fee is 20. Rate is 10. Done.", false},
		{"single row spanning both edges", "Fee 10", "Fee 20", false},
		{"two rows each at both edges reordered", "Fees 10, 20.", "Fees 20, 10.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, run(tt.a, tt.b), "forward")
			assert.Equal(t, tt.want, run(tt.b, tt.a), "reverse")
		})
	}
	// A row that reaches both edges is collected once per side without
	// matching itself, and can participate as a start or end row against a
	// distinct value at the opposite edge.
	x := extractMeaningSignals("Fee 10", false)
	y := extractMeaningSignals("Fee 20", false)
	x.numberAnchors()
	y.numberAnchors()
	assert.Equal(t, []edgeWindow{{key: numberAnchorKey{left: "fee ", right: ""}, at: edgeStart | edgeEnd, n: 1}}, x.edgeRows["10"])
	assert.False(t, edgeRowsSwapped(&x, &y, x.edgeRows, y.edgeRows))
	xBoth := map[string][]edgeWindow{
		"10": {{key: numberAnchorKey{left: "fee ", right: ""}, at: edgeStart | edgeEnd, n: 1}},
		"20": {{key: numberAnchorKey{left: " tax ", right: ""}, at: edgeEnd, n: 1}},
	}
	yBoth := map[string][]edgeWindow{
		"20": {{key: numberAnchorKey{left: "fee ", right: ""}, at: edgeStart | edgeEnd, n: 1}},
		"10": {{key: numberAnchorKey{left: " tax ", right: ""}, at: edgeEnd, n: 1}},
	}
	sx := meaningSignals{edgeRows: xBoth}
	sy := meaningSignals{edgeRows: yBoth}
	assert.True(t, edgeRowsSwapped(&sx, &sy, xBoth, yBoth))
	assert.True(t, edgeRowsSwapped(&sy, &sx, yBoth, xBoth))
}

// TestNumberAnchorWindows pins the anchor windows and values of every number
// that is not incidental.
func TestNumberAnchorWindows(t *testing.T) {
	type window struct {
		value, left, right string
		edge               bool
		side               edgeSide
	}
	for _, tt := range []struct {
		text string
		want []window
	}{
		{"Lead text. Fee 10; Fee 20; Tax 30; end", []window{{"10", " fee ", "", false, 0}, {"20", " fee ", "", false, 0}, {"30", " tax ", "", false, 0}}},
		{"Lead text.\nFee 10\nFee 20\nTax 30\nEnd", []window{{"10", " fee ", "", false, 0}, {"20", " fee ", "", false, 0}, {"30", " tax ", "", false, 0}}},
		{"Lead text. Row 4.2. Row 5.1. End of list.", []window{{"4.2", " row ", "", false, 0}, {"5.1", " row ", "", false, 0}}},
		{"Lead text. The fee is 10. The rate is 20. Done.", []window{{"10", "he fee is ", "", false, 0}, {"20", "e rate is ", "", false, 0}}},
		{"Lead text. 4.2 applies to staff today.", []window{{"4.2", " ", " applies ", false, 0}}},
		{"Section\n4.2 requires\nsignoff.", []window{{"4.2", "tion ", " requ", false, 0}}},
		{"Fee is 10. Rate is 20.", []window{{"10", "fee is ", "", true, edgeStart}, {"20", " rate is ", "", true, edgeEnd}}},
		{"Lead text. Store at -5 degrees.", []window{{"-5", "e at ", " degr", false, 0}}},
		{"Lead text. Refund $-5 today.", []window{{"-5", "und $", " toda", false, 0}}},
		{"Lead text. Opens on 2026/03/15 at noon.", []window{{"2026-03-15", "s on ", " at n", false, 0}}},
		{"Lead text. Limit is 4.", []window{{"4", " limit is ", "", true, edgeEnd}}},
		{"Lead text. Fee 10 a b.", []window{{"10", " fee ", " a b", true, edgeEnd}}},
		{"Lead text. Fees 10, 30.", []window{{"10", " fees ", ", 30", true, edgeEnd}, {"30", " fees 10, ", "", true, edgeEnd}}},
		{"Lead text. Fee 10 a b,", []window{{"10", " fee ", " a b", true, edgeEnd}}},
		{"Lead text. See sections 4, 5 and 6 first.", []window{{"4", "ions ", ", 5 a", false, 0}, {"5", "s 4, ", " and ", false, 0}, {"6", " and ", " firs", false, 0}}},
		{"4 applies to the staff here.", []window{{"4", "", " applies t", true, edgeStart}}},
		{"価格は10円。税は20円。以上。", []window{{"10", "価格は", "円", true, edgeStart}, {"20", " 税は", "円", false, 0}}},
		{"Lead text. Fee 10;Fee 20;Tax 30; end", []window{{"10", " fee ", "", false, 0}, {"20", " fee ", "", false, 0}, {"30", " tax ", "", false, 0}}},
		{"Lead text. Fee 10,Fee 20, end", []window{{"10", " fee ", "", false, 0}, {"20", " fee ", "", false, 0}}},
		{"Lead text. Fee 10 ;Fee 20; end", []window{{"10", " fee ", "", false, 0}, {"20", " fee ", "", false, 0}}},
		{"Lead text. Fee 10; 20; end", []window{{"10", " fee ", "", false, 0}, {"20", " ", "", false, 0}}},
		{"Lead text. Rate 10;Rate 20; end", []window{{"10", " rate ", "", false, 0}, {"20", " rate ", "", false, 0}}},
		{"Fees 10, 20. End.", []window{{"10", "fees ", ", 20", true, edgeStart}, {"20", "fees 10, ", "", true, edgeStart}}},
		{"Fees 10, 20.", []window{{"10", "fees ", ", 20", true, edgeStart | edgeEnd}, {"20", "fees 10, ", "", true, edgeStart | edgeEnd}}},
		{"Fee 10", []window{{"10", "fee ", "", true, edgeStart | edgeEnd}}},
	} {
		t.Run(tt.text, func(t *testing.T) {
			s := extractMeaningSignals(tt.text, false)
			var got []window
			for _, token := range s.tokens {
				if token.class.incidental() || token.start >= token.end {
					continue
				}
				got = append(got, window{
					value: string(token.appendValue(nil, s.runes)),
					left:  token.leftWindow(s.runes),
					right: string(s.runes[token.end:token.right]),
					edge:  token.edge,
					side:  token.edgeAt,
				})
			}
			assert.Equal(t, tt.want, got)
		})
	}
	s := extractMeaningSignals("Lead text. Fee 10; 20; end", false)
	s.numberAnchors()
	assert.Equal(t, []edgeWindow{{key: numberAnchorKey{left: " fee "}, at: 0, bare: true, n: 1}}, s.edgeRows["20"])

	for _, tt := range []struct {
		name, text string
		want       []edgeWindow
	}{
		{"no earlier number with text", "Lead text. 20; Fee 30; end", []edgeWindow{{key: numberAnchorKey{}, at: 0, bare: true, n: 1}}},
		{"head is a start-edge row", "Fee 10; 20; end", []edgeWindow{{key: numberAnchorKey{left: "fee "}, at: 0, bare: true, n: 1}}},
		{"incidental number does not change head", "Lead text. Fee 10; Page 5. 20; end", []edgeWindow{{key: numberAnchorKey{left: " fee "}, at: 0, bare: true, n: 1}}},
		{"aggregated by list head", "Lead text. Fee 10; 20; 20; Tax 30; 20; end", []edgeWindow{
			{key: numberAnchorKey{left: " fee "}, at: 0, bare: true, n: 2},
			{key: numberAnchorKey{left: " tax "}, at: 0, bare: true, n: 1},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := extractMeaningSignals(tt.text, false)
			s.numberAnchors()
			assert.Equal(t, tt.want, s.edgeRows["20"])
		})
	}
}

func TestEndsClause(t *testing.T) {
	for _, tt := range []struct {
		name, text string
		want       bool
	}{
		{"line break before a digit", "a\n4", false},
		{"line break before a letter", "a\nb", true},
		{"line break at the end", "a\n", true},
		{"paragraph break before a digit", "a 4", true},
		{"exclamation mark", "a!b", true},
		{"question mark", "a?b", true},
		{"semicolon", "a;b", true},
		{"ideographic full stop", "a。b", true},
		{"ideographic comma", "a、b", true},
		{"dot before a space", "a. b", true},
		{"dot before a line break", "a.\nb", true},
		{"dot before a paragraph break", "a. b", true},
		{"dot before a digit", "4.2", false},
		{"dot before a letter", "a.b", false},
		{"dot at the end", "a.", false},
		{"comma before a space", "a, b", true},
		{"comma before a line break", "a,\nb", true},
		{"comma before a digit", "1,200", false},
		{"comma directly before a letter", "7,F", true},
		{"comma directly before digits", "0,20", false},
		{"comma directly before a signed number", "a,-5", false},
		{"comma directly before a minus sign and a number", "a,\u22125", false},
		{"comma directly before a plus sign and a number", "a,+5", false},
		{"comma directly before a dash and a letter", "a,-b", true},
		{"comma before a number", "a, 4", false},
		{"comma before a signed number", "a, -5", false},
		{"comma before a minus sign and a number", "a, \u22125", false},
		{"comma before a line break and a number", "a,\n4", false},
		{"comma before a spaced dash", "a, - b", true},
		{"ideographic comma before a digit", "a、4", true},
		{"line break before a signed number", "a\n-5", false},
		{"line break before a plus sign and a number", "a\n+5", false},
		{"line break before a spaced dash", "a\n- 5", true},
		{"line break before a dash and a letter", "a\n-b", true},
		{"comma at the end", "a,", false},
		{"colon", "a: b", false},
		{"letter", "ab", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, endsClause([]rune(tt.text), 1))
		})
	}
}

func TestDiverseSelectionClauseAnchors(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
		wantSecond domain.ChunkID
	}{
		{"short rows reordered", "Row 4.2. Row 5.1. End of list.", "Row 5.1. Row 4.2. End of list.", "other"},
		{"semicolon rows reordered", "Fee 10; Fee 20; Tax 30; end", "Fee 20; Fee 10; Tax 30; end", "other"},
		{"year-first date restyled", "Opens on 2026-03-15 at noon.", "Opens on 2026/03/15 at noon.", "other"},
		{"sign removed", "Store at -5 degrees.", "Store at 5 degrees.", "variant"},
	} {
		t.Run(tt.name, func(t *testing.T) { assertNormalizedNumberSelection(t, tt.a, tt.b, tt.wantSecond) })
	}
}

// TestLocalNumberReplacementDateSeparators covers separator styles. Only a
// year-first numeric date compares as its digit runs.
func TestLocalNumberReplacementDateSeparators(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"year-first hyphen and slash", "Opens on 2026-03-15 at noon.", "Opens on 2026/03/15 at noon.", false},
		{"year-first dot and hyphen", "Opens on 2026.03.15 at noon.", "Opens on 2026-03-15 at noon.", false},
		{"day-first slash and dot", "Opens on 15/03/2026 at noon.", "Opens on 15.03.2026 at noon.", true},
		{"year-first day changed", "Opens on 2026-03-15 at noon.", "Opens on 2026-03-16 at noon.", true},
		{"year-first leading zero", "Opens on 2026-3-15 at noon.", "Opens on 2026-03-15 at noon.", true},
		{"time colon and dot", "Opens at 10:30 daily.", "Opens at 10.30 daily.", true},
		{"decimal comma and point", "Mix 1,5 liters daily.", "Mix 1.5 liters daily.", true},
		{"grouping comma and dot", "Send 1,200 units now.", "Send 1.200 units now.", true},
	} {
		t.Run(tt.name, func(t *testing.T) { assertNumberReferenceDifference(t, tt.a, tt.b, tt.want) })
	}
}

func TestYearFirstDate(t *testing.T) {
	for _, tt := range []struct {
		text string
		want bool
	}{
		{"on 2026-03-15 x", true},
		{"on 2026/3/15 x", true},
		{"use 2026.1.2 x", true},
		{"on 15-03-2026 x", false},
		{"on 2026-03 x", false},
		{"at 10:30 x", false},
		{"send 1,200 x", false},
		{"use v2026.1.2 x", false},
	} {
		t.Run(tt.text, func(t *testing.T) {
			s := extractMeaningSignals(tt.text, false)
			require.Len(t, s.tokens, 1)
			assert.Equal(t, tt.want, s.tokens[0].yearFirstDate())
		})
	}
}

// TestLocalNumberReplacementSign covers a sign attached before the digits,
// which is part of the value.
func TestLocalNumberReplacementSign(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"minus removed", "Store at -5 degrees.", "Store at 5 degrees.", true},
		{"plus removed", "Store at +5 degrees.", "Store at 5 degrees.", false},
		{"minus sign and hyphen", "Store at \u22125 degrees.", "Store at -5 degrees.", false},
		{"minus sign removed", "Store at \u22125 degrees.", "Store at 5 degrees.", true},
		{"minus before a unit", "Store at -5°C overnight.", "Store at 5°C overnight.", true},
		{"minus against plus", "Store at -5 degrees.", "Store at +5 degrees.", true},
		{"minus in parentheses", "Store at (-5) degrees.", "Store at (5) degrees.", true},
		{"minus after a currency symbol", "Refund $-5 today.", "Refund $5 today.", true},
		{"minus before a currency symbol", "Refund -$5 today.", "Refund $5 today.", false},
		{"hyphenated identifier", "Use COVID-19 rules.", "Use COVID 19 rules.", false},
		{"spaced dash after a number", "Allowed range 10 -20 units.", "Allowed range 10 20 units.", false},
		{"minus at the start of a wrapped line", "Store at\n-5 degrees now.", "Store at\n5 degrees now.", true},
		{"minus sign at the start of a wrapped line", "Store at\n\u22125 degrees now.", "Store at\n5 degrees now.", true},
	} {
		t.Run(tt.name, func(t *testing.T) { assertNumberReferenceDifference(t, tt.a, tt.b, tt.want) })
	}
}
