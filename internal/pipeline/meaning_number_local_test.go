package pipeline

import (
	"context"
	"fmt"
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
	for _, tt := range []struct {
		name, a, b string
		want       bool
	}{
		{"empty bodies", "", "", false},
		{"empty against text", "", "Section 4.2 applies", false},
		{"all numeric bodies", "4.2", "2.4", false},
		{"all numeric lines", "4.2\n5.1", "5.1\n4.2", false},
		{"shared start boundary", "4.2 applies to staff", "2.4 applies to staff", true},
		{"shared end boundary", "Applies to staff 4.2", "Applies to staff 2.4", true},
		{"short boundary against longer context", "ab 4.2 cdefg", "xab 2.4 cdefg", false},
		{"short boundary against suffix of longer context", "b 4.2 cdefg", "ab 2.4 cdefg", false},
		{"shared short boundary", "ab 4.2 cdefg", "ab 2.4 cdefg", true},
		{"left only context", "Staff 4.2", "Staff 2.4", true},
		{"right only context", "4.2 staff only", "2.4 staff only", true},
		{"unmatched single sided context", "Staff 4.2 staff", "Staff 2.4 crew", false},
		{"line breaks read as spaces", "Section\n4.2 requires\nsignoff.", "Section 2.4 requires signoff.", true},
		{"leading zeroes are values", "Section 04.2 requires signoff.", "Section 4.2 requires signoff.", true},
		{"grouping is part of the value", "Send 1,200 units to depot.", "Send 12,00 units to depot.", true},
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
	assert.False(t, localNumberReplacement(&a, &b, false), "a removed row replaces nothing")
	assert.False(t, localNumberReplacement(&b, &a, false), "every value of x is in y")
	c := extractMeaningSignals("Section 4.2 requires signoff. Section 6.3 requires signoff.", false)
	assert.True(t, localNumberReplacement(&a, &c, false), "each text holds a value the other lacks")
	assert.True(t, localNumberReplacement(&c, &a, false), "each text holds a value the other lacks")
	assert.False(t, localNumberReplacement(&a, &a, false))
	var zero meaningSignals
	assert.False(t, localNumberReplacement(&zero, &a, false))
	assert.False(t, localNumberReplacement(&a, &zero, false))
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
			assert.Equal(t, tt.want, localNumberReplacement(&x, &y, false), "local")
			assert.Equal(t, tt.want, localNumberReplacement(&y, &x, false), "local reversed")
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
				assert.False(t, localNumberReplacement(&x, &y, false), "local")
				assert.False(t, localNumberReplacement(&y, &x, false), "local reversed")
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
				localNumberReplacement(&x, &y, false)
				localNumberReplacement(&y, &x, false)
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
					if (localNumberReplacement(&x, &y, false) || localNumberReplacement(&y, &x, false)) != change {
						b.Fatal("unexpected comparison result")
					}
				}
			})
		}
	}
}
