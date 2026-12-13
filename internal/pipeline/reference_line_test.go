package pipeline

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// meaningBearingViewDifference compares two line views.
func meaningBearingViewDifference(candidate, excerpt string, candidateCut bool) bool {
	cand, exc := extractMeaningSignals(candidate, true), extractMeaningSignals(excerpt, true)
	return hasMeaningBearingSignalDiff(&cand, &exc, candidateCut)
}

// referenceSegments parses one normalized line against the reference grammar.
func referenceSegments(t testing.TB, line string) ([]referenceSegment, bool) {
	t.Helper()
	runes := normalizeContextRunes(line, true)
	require.False(t, slices.ContainsFunc(runes, isLineSeparator), "%q is not one line", line)
	lexemes := lexNumberLine(runes, nil)
	return parseReferenceLine(runes, lexemes, nil)
}

func TestReferenceLineGrammarAccepts(t *testing.T) {
	for _, tt := range []struct {
		line  string
		class numberClass
	}{
		// Page ranges, spaced and compact, with either range dash.
		{"Pages 20 - 24", numberPage},
		{"Pages 20 – 24", numberPage},
		{"Pages 20-24", numberPage},
		{"Pages 20–24", numberPage},
		{"Pages 20 –24", numberPage},
		{"Page 3.1 – 3.4", numberPage},
		// Totals.
		{"Page 3 of 48", numberPage},
		{"Página 3 de 48", numberPage},
		{"Pagina 3 di 48", numberPage},
		{"Seite 3 von 48", numberPage},
		{"Page 3 sur 48", numberPage},
		{"Page 3 / 10", numberPage},
		{"Page 3/10", numberPage},
		{"Page 3 /10", numberPage},
		{"Page 3/ 10", numberPage},
		{"Pages 20 – 24 of 48", numberPage},
		{"Pages 20 – 24 / 48", numberPage},
		// Labels.
		{"Page: 3", numberPage},
		{"Páginas 3", numberPage},
		{"Pagine 3", numberPage},
		{"Seiten 3", numberPage},
		{"P. 3", numberPage},
		{"pp. 3", numberPage},
		{"pg. 3", numberPage},
		{"pág. 3", numberPage},
		{"pag. 3", numberPage},
		{"S. 3", numberPage},
		{"p.: 3", numberPage},
		// Continuations.
		{"Page 3 of 48, continued", numberPage},
		{"Page 3 of 48 continued", numberPage},
		{"Page 3, continued", numberPage},
		{"Page 3 (continued)", numberPage},
		{"Page 3 cont.", numberPage},
		{"Página 3 continúa", numberPage},
		{"Página 3 continuación", numberPage},
		{"Página 3 continuação", numberPage},
		{"Pagina 3 continua", numberPage},
		{"Seite 3 Fortsetzung", numberPage},
		{"Seite 3 fortgesetzt", numberPage},
		{"Page 3 suite", numberPage},
		{"Page 3 (suite)", numberPage},
		// Framed footers, spaced and attached, with the same dash on both sides.
		{"- 3 -", numberPage},
		{"– 3 –", numberPage},
		{"— 3 —", numberPage},
		{"-3-", numberPage},
		{"–3–", numberPage},
		{"—3—", numberPage},
		{"— 3—", numberPage},
		// East Asian ordinals and bare counts.
		{"第3页", numberPage},
		{"第3頁", numberPage},
		{"第3ページ", numberPage},
		{"3ページ目", numberPage},
		{"제3쪽", numberPage},
		{"제3페이지", numberPage},
		{"第 3 页", numberPage},
		{"3页", numberPage},
		{"3頁", numberPage},
		{"3ページ", numberPage},
		{"3쪽", numberPage},
		{"3페이지", numberPage},
		{"第3页 共10页", numberPage},
		{"第3页/共10页", numberPage},
		{"第3页共10页", numberPage},
		{"第3頁共10頁", numberPage},
		{"3页 共10页", numberPage},
		// Copyright cues and years.
		{"© 2024", numberCopyright},
		{"©2024", numberCopyright},
		{"Copyright 2024", numberCopyright},
		{"Copyright © 2024", numberCopyright},
		{"Copyright (c) 2024", numberCopyright},
		{"© 2019 – 2024", numberCopyright},
		{"© 2019-2024", numberCopyright},
		{"© 2019-24", numberCopyright},
		{"Copyright 2019 – 2024", numberCopyright},
		{"Copyright 2019 - 24", numberCopyright},
		{"Copyright 2019–2024", numberCopyright},
		{"© 2024.", numberCopyright},
		// A comma, ASCII or fullwidth, may join a CJK ordinal and its total.
		{"第3页，共10页", numberPage},
		{"第3页, 共10页", numberPage},
		{"第3页,共10页", numberPage},
		{"第3頁，共10頁", numberPage},
		{"3页，共10页", numberPage},
		// One attached period may end the line.
		{"Page 3 of 48.", numberPage},
		{"Page 3.", numberPage},
		{"Page 3.1.", numberPage},
		{"Pages 20 – 24.", numberPage},
		{"Page 3, continued.", numberPage},
		{"Page 3 of 48．", numberPage},
		{"- 3 -.", numberPage},
		// A labeled page may be framed by the same dash on both sides.
		{"- Page 3 -", numberPage},
		{"– Page 3 –", numberPage},
		{"— Page 3 —", numberPage},
		{"-Page 3-", numberPage},
		{"- Page 3 of 48 -", numberPage},
		{"- Page 3 - 4 -", numberPage},
		{"– Pages 20–24 –", numberPage},
		{"- p. 3 -", numberPage},
		{"- Page 3, continued -", numberPage},
		{"- Page 3/10 -", numberPage},
		{"- Page 3 -.", numberPage},
	} {
		t.Run(tt.line, func(t *testing.T) {
			segments, ok := referenceSegments(t, tt.line)
			require.True(t, ok)
			require.Len(t, segments, 1)
			assert.Equal(t, tt.class, segments[0].class)
			runes := normalizeContextRunes(tt.line, true)
			assert.Equal(t, len(runes), segments[0].end-segments[0].start, "the segment covers the whole line")
		})
	}
	t.Run("several segments", func(t *testing.T) {
		for line, classes := range map[string][]numberClass{
			"Page 3 of 48 · © 2019 – 2024":      {numberPage, numberCopyright},
			"Page 3 of 48 • Copyright 2024":     {numberPage, numberCopyright},
			"Page 3 | Page 4":                   {numberPage, numberPage},
			"Page 3, Page 4":                    {numberPage, numberPage},
			"Page 3; Page 4":                    {numberPage, numberPage},
			"Page 3 - Page 4":                   {numberPage, numberPage},
			"Page 3 — © 2024":                   {numberPage, numberCopyright},
			"© 2024 | 第3页共10页 | — 3 —":          {numberCopyright, numberPage, numberPage},
			"Page 3 of 48, continued | Page 4":  {numberPage, numberPage},
			"Page 3 of 48, Page 4 of 48, cont.": {numberPage, numberPage},
			"Page 3 of 48 · © 2024.":            {numberPage, numberCopyright},
			"第3页，共10页 | — 4 —":                  {numberPage, numberPage},
		} {
			segments, ok := referenceSegments(t, line)
			require.True(t, ok, line)
			got := make([]numberClass, len(segments))
			for i, segment := range segments {
				got[i] = segment.class
			}
			assert.Equal(t, classes, got, line)
		}
	})
}

func TestReferenceLineGrammarRejects(t *testing.T) {
	for _, line := range []string{
		// Independent quantities and units beside a reference.
		"Page 3 — 48 pallet positions",
		"Page 3 of 48 pallets",
		"Page 3 of 48, 12 crates",
		"Page 3 pallets",
		"Page 3a",
		"Page 3 (see below)",
		"Page 3 of 48 Acme",
		"3页 48个",
		"第3页内容",
		"第3条",
		// Second ranges and totals.
		"Pages 20 – 24 – 48",
		"Page 3 / 10 / 48",
		"Page 3 - 48 - 12",
		"Page 3, 4",
		// The em dash is a sentence dash, never a range dash.
		"Pages 20 — 24",
		"Copyright 2019 — 2024",
		"© 2019 — 2024",
		// Missing parts.
		"3",
		"48",
		"Page",
		"Page 3 of",
		"Page 3 /",
		"Page 3 |",
		"| Page 3",
		"p 3",
		"p . 3",
		"Pages 3. Next steps",
		"共10页",
		"第3页 共10",
		"- 3",
		"— 3",
		"— 3 –",
		"- 3 —",
		"— 3 4 —",
		"— 3.4 —",
		"(c)",
		"(c) 2024",
		"(C) 2019 – 2024",
		"(c) 2019-24",
		"(a) 1200",
		"Chapter 3",
		"Section 3 of 48",
		// Copyright years.
		"© 2024 Acme",
		"© 20245",
		"© 202",
		"© 2019 – 202",
		"© 2019, 2024",
		"Copyright: 2024",
		"Copyright 2024 – 2",
		"Copyright 2024 kg",
		"© 24",
		// Attached dashes separate nothing.
		"Page 3—Page 4",
		"© 2024–Page 3",
		// A period is attached, single, ASCII and last.
		"Page 3 of 48 .",
		"Page 3 of 48..",
		"Page 3 of 48。",
		"第3页。",
		"Page 3 of 48. Next",
		"Page 3., Page 4",
		// A comma joins only a complete total, and the ideographic comma joins nothing.
		"第3页，共10",
		"第3页、共10页",
		// A frame holds one labeled page, closed by the same dash, and ends the line.
		"- Page 3 —",
		"— Page 20 — 24 —",
		"- Page 3 - Page 4 -",
		"- Page 3 - 48 pallets",
		"- Page 3",
		"Page 3 -",
		"- 第3页 -",
		"- Page -",
	} {
		t.Run(line, func(t *testing.T) {
			segments, ok := referenceSegments(t, line)
			assert.False(t, ok, "%+v", segments)
		})
	}
}

// provenView composes the view of a chunk whose interior line is line.
func provenView(before, line, after string) string {
	return before + "\n" + line + "\n" + after
}

func tokenClassOf(s meaningSignals, runs ...string) (numberClass, bool) {
	for _, token := range s.tokens {
		if slices.Equal(token.runs, runs) {
			return token.class, true
		}
	}
	return 0, false
}

// isReferenceLineIn reports whether the line "Page 3 of 48" read as one
// reference: the grammar joins both runs in one page token, while the compact
// forms alone classify 48 separately.
func isReferenceLineIn(view string) bool {
	s := extractMeaningSignals(view, true)
	class, ok := tokenClassOf(s, "3", "48")
	return ok && class == numberPage
}

func TestReferenceLineAfterWrappedInitial(t *testing.T) {
	const before, after = "Inspectors reviewed the logs.", "Keep this copy."
	classOf := func(t *testing.T, view, run string) numberClass {
		t.Helper()
		class, ok := tokenClassOf(extractMeaningSignals(view, true), run)
		require.True(t, ok, "%q", view)
		return class
	}
	t.Run("interior line after a wrapped initial", func(t *testing.T) {
		view := provenView(before+"\nThe U.", "S. 48 states reported damaged pallets.", after)
		assert.Equal(t, numberValue, classOf(t, view, "48"))
	})
	t.Run("paragraph break keeps the page reading", func(t *testing.T) {
		view := before + "\nThe U.\n\nS. 48 states reported damaged pallets.\n" + after
		assert.Equal(t, numberPage, classOf(t, view, "48"))
	})
	t.Run("footer line stays a reference line", func(t *testing.T) {
		view := provenView(before+"\nPlan B.", "S. 48", after)
		assert.Equal(t, numberPage, classOf(t, view, "48"))
		assert.False(t, meaningBearingViewDifference(view, strings.Replace(view, "48", "49", 1), false))
	})
	t.Run("excerpts that differ in the count are kept", func(t *testing.T) {
		view := provenView(before+"\nThe U.", "S. 48 states reported damaged pallets.", after)
		other := strings.Replace(view, "48", "49", 1)
		assert.True(t, meaningBearingViewDifference(view, other, false))
		assert.True(t, meaningBearingViewDifference(other, view, false))
	})
}

func TestReferenceLineEdges(t *testing.T) {
	const line = "Page 3 of 48"
	t.Run("previous line", func(t *testing.T) {
		for _, tt := range []struct {
			name, previous string
			closed         bool
		}{
			{"period", "The shipment was sorted.", true},
			{"exclamation", "Done!", true},
			{"question", "Done?", true},
			{"colon", "Contents:", true},
			{"semicolon", "Done;", true},
			{"ideographic period", "完成。", true},
			{"closing paren", "(see appendix)", true},
			{"closing bracket", "[appendix]", true},
			{"closing brace", "{appendix}", true},
			{"closing guillemet", "«Done»", true},
			{"closing quote", `"Done"`, true},
			{"closing apostrophe", "'Done'", true},
			{"closing curly quote", "“Done”", true},
			{"closing corner bracket", "「完成」", true},
			{"closing lenticular bracket", "【完成】", true},
			{"no terminal mark", "The shipment was sorted", false},
			{"comma", "The shipment, sorted,", false},
			{"hyphen", "pallet-", false},
			{"digit", "Aisle 12", false},
		} {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.closed, isReferenceLineIn(provenView(tt.previous, line, "Next section")))
			})
		}
	})
	t.Run("paragraph break before", func(t *testing.T) {
		assert.True(t, isReferenceLineIn("The shipment was sorted\n\n"+line+"\nNext section"))
		assert.True(t, isReferenceLineIn("The shipment was sorted\n\n"+line+"\n\nNext section"))
	})
	t.Run("paragraph break after", func(t *testing.T) {
		for _, next := range []string{"continues here", "12 pallets", ", and", "; and", ": and", ") and", "] and", ". and", "、続く", "。続く"} {
			assert.False(t, isReferenceLineIn("Done.\n"+line+"\n"+next+" and more"), next)
			assert.True(t, isReferenceLineIn("Done.\n"+line+"\n\n"+next+" and more"), "paragraph break before %q", next)
		}
	})
	t.Run("next line", func(t *testing.T) {
		for _, tt := range []struct {
			name, next string
			closed     bool
		}{
			{"uppercase", "Next section", true},
			{"CJK letter", "次の節", true},
			{"opening quote", `"Quoted`, true},
			{"lowercase", "next section", false},
			{"digit", "12 pallets", false},
			{"comma", ", and more", false},
			{"fullwidth comma", "，and more", false},
			{"ideographic comma", "、and more", false},
			{"semicolon", "; and more", false},
			{"colon", ": and more", false},
			{"closing paren", ") and more", false},
			{"closing bracket", "] and more", false},
			{"closing lenticular bracket", "】and more", false},
			{"period", ". and more", false},
			{"ideographic period", "。and more", false},
		} {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.closed, isReferenceLineIn(provenView("Done.", line, tt.next)))
			})
		}
	})
	t.Run("stacked footers", func(t *testing.T) {
		// The second footer line follows a line that has no terminal mark but
		// is itself a closed reference line.
		view := "Done.\nPage 3 of 48\n© 2019 – 2024\nNext section"
		s := extractMeaningSignals(view, true)
		class, ok := tokenClassOf(s, "3", "48")
		require.True(t, ok)
		assert.Equal(t, numberPage, class)
		class, ok = tokenClassOf(s, "2019", "2024")
		require.True(t, ok)
		assert.Equal(t, numberCopyright, class)
		// A stack that starts after an open line is not closed.
		s = extractMeaningSignals("Open line\nPage 3 of 48\n© 2019 – 2024\nNext section", true)
		class, _ = tokenClassOf(s, "3", "48")
		assert.NotEqual(t, numberPage, class)
		class, _ = tokenClassOf(s, "2019", "2024")
		assert.NotEqual(t, numberCopyright, class)
	})
	t.Run("long lines", func(t *testing.T) {
		long := "Page 3 of 48" + strings.Repeat(" | Page 3 of 48", 9)
		runes := len([]rune(long))
		require.LessOrEqual(t, runes, maxReferenceLineRunes)
		_, ok := referenceSegments(t, long)
		require.True(t, ok)
		s := extractMeaningSignals(provenView("Done.", long, "Next section"), true)
		assert.Equal(t, numberPage, s.tokens[0].class)
		tooLong := long + " | Page 3 of 48"
		require.Greater(t, len([]rune(tooLong)), maxReferenceLineRunes)
		_, ok = referenceSegments(t, tooLong)
		require.True(t, ok, "the grammar accepts it; the length cap is applied to the line")
		s = extractMeaningSignals(provenView("Done.", tooLong, "Next section"), true)
		for _, token := range s.tokens {
			if slices.Equal(token.runs, []string{"3", "48"}) {
				t.Fatalf("a line over %d runes was read as a reference line", maxReferenceLineRunes)
			}
		}
	})
}

func TestReferenceLineNeedsProvenEnds(t *testing.T) {
	const line = "Page 3 of 48"
	for _, tt := range []struct {
		name, view string
		proven     bool
	}{
		{"interior line", "Done.\n" + line + "\nNext section", true},
		{"first line is a chunk edge", line + "\nNext section", false},
		{"last line is a chunk edge or a cut", "Done.\n" + line, false},
		{"single-line view", line, false},
		{"unproven when nothing follows a paragraph break", "Done.\n\n" + line, false},
		{"unproven when nothing precedes a paragraph break", line + "\n\nNext section", false},
		{"cut after a trailing newline", "Done.\n" + line + "\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.proven, isReferenceLineIn(tt.view))
		})
	}
}

func TestReferenceLineNumbersIncidental(t *testing.T) {
	const prose = "Done."
	for _, tt := range []struct {
		line string
		runs []string
	}{
		{"Pages 20 – 24", []string{"20", "24"}},
		{"Page 3 of 48, continued", []string{"3", "48"}},
		{"Page 3 / 10", []string{"3", "10"}},
		{"— 3 —", []string{"3"}},
		{"3页", []string{"3"}},
		{"Copyright 2019 – 2024", []string{"2019", "2024"}},
		{"第3页，共10页", []string{"3", "10"}},
		{"Page 3 of 48.", []string{"3", "48"}},
		{"- Page 3 of 48 -", []string{"3", "48"}},
	} {
		t.Run(tt.line, func(t *testing.T) {
			// Alone on a proven, closed line every run is incidental.
			s := extractMeaningSignals(provenView(prose, tt.line, "Next section"), true)
			class, ok := tokenClassOf(s, tt.runs...)
			require.True(t, ok)
			assert.True(t, class.incidental())
			// The same text inline in prose keeps its numbers meaning-bearing.
			inline := extractMeaningSignals(prose+" "+tt.line+" Next section", false)
			var meaningful bool
			for _, token := range inline.tokens {
				meaningful = meaningful || !token.class.incidental()
			}
			assert.True(t, meaningful, "inline %q", tt.line)
			// Without a proven view nothing changes either.
			unproven := extractMeaningSignals(prose+"\n"+tt.line+"\nNext section", false)
			meaningful = false
			for _, token := range unproven.tokens {
				meaningful = meaningful || !token.class.incidental()
			}
			assert.True(t, meaningful, "unproven %q", tt.line)
		})
	}
}

func TestReferenceLineProvenBreakSplitsLabel(t *testing.T) {
	spaced := extractMeaningSignals("Done. Page 3 Next", false)
	require.Len(t, spaced.tokens, 1)
	assert.Equal(t, numberPage, spaced.tokens[0].class)
	split := extractMeaningSignals("Done.\nPage\n3\nNext", true)
	require.Len(t, split.tokens, 1)
	assert.Equal(t, numberValue, split.tokens[0].class, "a label and its number on different proven lines are not a page")
	assert.False(t, split.tokens[0].class.incidental())
}

func TestReferenceLineIgnoresUnicodeSpaceVariants(t *testing.T) {
	// Only the normalized single space separates lexemes.
	for _, line := range []string{"Page 3 of\t48", "Page  3   of 48", "Page　３ of ４８"} {
		_, ok := referenceSegments(t, line)
		assert.True(t, ok, "%q", line)
	}
}

func TestReferenceLineDigitsAreCovered(t *testing.T) {
	for _, line := range []string{"Page 3 of 48 · © 2019 – 2024", "第3页共10页 | — 4 —", "Pages 20 – 24 / 48, cont."} {
		segments, ok := referenceSegments(t, line)
		require.True(t, ok, line)
		runes := normalizeContextRunes(line, true)
		for i, r := range runes {
			if !unicode.IsDigit(r) {
				continue
			}
			covered := slices.ContainsFunc(segments, func(s referenceSegment) bool { return i >= s.start && i < s.end })
			assert.True(t, covered, "%q digit at %d", line, i)
		}
	}
}

func FuzzReferenceLine(f *testing.F) {
	for _, line := range []string{
		"Page 3 of 48", "Pages 20 – 24", "— 3 —", "第3页 共10页", "第3页/共10页", "3页", "© 2019 – 2024", "Copyright (c) 2019-24",
		"Page 3 of 48 · © 2019 – 2024", "Page 3 of 48, continued | Page 4", "제3쪽", "3ページ目", "Page 3 — 48 pallet positions",
		"Pages 20 — 24", "Page 3 / 10 / 48", "\xff", "Page ٣", "p. 3", "第３页",
		"第3页，共10页", "Page 3 of 48.", "- Page 3 of 48 -", "— Page 3 —",
	} {
		f.Add(line)
	}
	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 4<<10 {
			t.Skip()
		}
		line := strings.Join(strings.Fields(input), " ")
		segments, ok := referenceSegments(t, line)
		if !ok {
			return
		}
		runes := normalizeContextRunes(line, true)
		for i, r := range runes {
			if unicode.IsDigit(r) {
				require.True(t, slices.ContainsFunc(segments, func(s referenceSegment) bool { return i >= s.start && i < s.end }),
					"digit at %d of %q is outside every segment", i, line)
			}
		}
		for _, segment := range segments {
			require.True(t, segment.class.incidental())
			require.Less(t, segment.start, segment.end)
		}
		// A reference never absorbs a number or a unit that follows it.
		for _, tail := range []string{" 48 pallets", " 48", " kg", " 12 crates"} {
			_, absorbed := referenceSegments(t, line+tail)
			require.False(t, absorbed, "%q absorbed %q", line, tail)
		}
	})
}

func FuzzMeaningSignalsProvenView(f *testing.F) {
	f.Add("Done.\nPage 3 of 48\nNext")
	f.Add("Done.\n\n© 2019 – 2024\n\nNext")
	f.Add("a\r\n\r\nb c d 3页")
	f.Add("\n\n\n— 3 —\n")
	f.Add("Done.\nPage 3 of 48\nA new section")
	f.Add("Done.\n© 2024\nMs. Rivera")
	f.Add("Done.\nThe U.\nS. 48 states reported damaged pallets.\nKeep this copy.")
	f.Add("Done.\nThe U.S.\np. 12 lists the totals.\nKeep this copy.")
	f.Add("Done.\nPlan B.\nS. 48\nKeep this copy.")
	f.Add("Done.\nThe U.\n\nS. 48 states\n")
	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > 16<<10 {
			t.Skip()
		}
		unproven, proven := extractMeaningSignals(text, false), extractMeaningSignals(text, true)
		// Views only reclassify digit runs; they never change which are present.
		require.Equal(t, unproven.text, proven.text)
		require.Equal(t, unproven.terms, proven.terms)
		require.Equal(t, unproven.han, proven.han)
		require.Equal(t, unproven.numbers, proven.numbers)
		require.False(t, meaningBearingViewDifference(text, text, false))
		require.False(t, meaningBearingViewDifference(text, text, true))
	})
}

func BenchmarkReferenceLineWorstCase(b *testing.B) {
	// Every line is as long as a reference line may be and made of digits and
	// separators. Half end in a stray word, so they parse in full and fall
	// back to the compact forms.
	accepted := strings.TrimSuffix(strings.Repeat("Page 12 | ", 16), " | ")
	rejected := accepted + " x"
	for _, candidates := range []int{50, 100} {
		in := make([]domain.ScoredChunk, candidates)
		for i := range in {
			var view strings.Builder
			for j := range 8 {
				if j > 0 {
					view.WriteString("\n\n")
				}
				switch {
				case j == 0:
					view.WriteString(strings.Replace(accepted, "12", strings.Repeat("9", 1+i%5), 1))
				case j%2 == 0:
					view.WriteString(rejected)
				default:
					view.WriteString(accepted)
				}
			}
			text, marks := chunkWithLines(view.String())
			id := "doc-" + strconv.Itoa(i)
			in[i] = domain.ScoredChunk{
				Chunk: domain.Chunk{ID: domain.ChunkID(id), DocumentID: domain.DocumentID(id), Text: text, SourceLineBoundaries: marks},
				Score: .9,
			}
		}
		b.Run(strconv.Itoa(candidates)+" candidates", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := trimChunksForSynthesis(b.Context(), in, 2400, .55, config.SynthesisContextPolicyDiverse, buildLineViews(in)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// splitQuantityContinuations are second lines a joined reading attaches to the
// number that ends the line before: a unit, a sign, a currency symbol, a
// fraction or a range.
var splitQuantityContinuations = []string{
	"% of pallets were inspected.",
	"‰ of the lots were rejected.",
	"‱ of the lots were rejected.",
	"°C was the peak reading.",
	"€ were refunded to the carrier.",
	"$ were refunded to the carrier.",
	"£ were refunded to the carrier.",
	"kg of steel arrived.",
	"KG of steel arrived.",
	"MHz is the clock rate.",
	"kWh were metered.",
	"USD were invoiced.",
	"EUR were invoiced.",
	// A single capital letter before a lowercase word opens a sentence, so
	// the unit forms below keep the join through a mark or an acronym.
	"K (kelvin) is the color temperature.",
	"V DC is the supply rating.",
	"W RMS is the rated power.",
	"N·m is the rated torque.",
	"A DC is the rated current.",
	"T, the field strength, was logged.",
	"/ 50 pallet positions remained empty.",
	"– 50 pallet positions remained empty.",
	"- 50 pallet positions remained empty.",
	"× 50 pallets were stacked.",
	"+ 2 pallets were stacked.",
	"= 50 pallets were stacked.",
}

// splitQuantityLayouts are the reference layouts that end in a number, with a
// second form that differs only in that number.
var splitQuantityLayouts = []struct{ name, a, b string }{
	{"spaced range", "Pages 20 – 24", "Pages 20 – 25"},
	{"word total", "Page 3 of 48", "Page 3 of 49"},
	{"slash total", "Page 3 / 10", "Page 3 / 11"},
	{"copyright year", "© 2024", "© 2025"},
	{"copyright range", "Copyright 2019 – 2024", "Copyright 2019 – 2025"},
}

func TestReferenceLineSplitQuantity(t *testing.T) {
	const previous = "Results were reviewed by the evening crew."
	const tail = "Closing remarks follow in the next section."
	join := func(s string) string { return strings.ReplaceAll(s, "\n", " ") }
	for _, layout := range splitQuantityLayouts {
		for _, continuation := range splitQuantityContinuations {
			t.Run(layout.name+"/"+continuation, func(t *testing.T) {
				a, b := previous+"\n"+layout.a+"\n"+continuation, previous+"\n"+layout.b+"\n"+continuation
				// A proven line break between a number and its continuation is
				// read as the joined text is, in either order and with the
				// candidate cut on a later line.
				want := meaningBearingDifference(join(a), join(b), false)
				assert.Equal(t, want, meaningBearingViewDifference(a, b, false), "uncut")
				assert.Equal(t, want, meaningBearingViewDifference(b, a, false), "uncut, reversed")
				wantCut := meaningBearingDifference(join(a+"\n"+tail), join(b+"\n"+tail), true)
				assert.Equal(t, wantCut, meaningBearingViewDifference(a+"\n"+tail, b+"\n"+tail, true), "cut candidate")
				assert.Equal(t, wantCut, meaningBearingViewDifference(b+"\n"+tail, a+"\n"+tail, true), "cut candidate, reversed")
			})
		}
	}
}

// TestReferenceLineSplitQuantityIsMeaningBearing pins rows where the joined
// text attaches the continuation to the number, so the number must differ.
func TestReferenceLineSplitQuantityIsMeaningBearing(t *testing.T) {
	const previous = "Results were reviewed by the evening crew."
	for _, tt := range []struct{ a, b string }{
		{"Page 3 of 48\n/ 50 pallet positions remained empty.", "Page 3 of 49\n/ 50 pallet positions remained empty."},
		{"Page 3 of 48\n% of pallets were inspected.", "Page 3 of 49\n% of pallets were inspected."},
		{"Page 3 of 48\n°C was the peak reading.", "Page 3 of 49\n°C was the peak reading."},
		{"Page 3 of 48\n€ were refunded to the carrier.", "Page 3 of 49\n€ were refunded to the carrier."},
		{"Page 3 of 48\n– 50 pallet positions remained empty.", "Page 3 of 49\n– 50 pallet positions remained empty."},
		{"Page 3 of 48\n× 50 pallets were stacked.", "Page 3 of 49\n× 50 pallets were stacked."},
		{"Page 3 of 48\nV DC is the supply rating.", "Page 3 of 49\nV DC is the supply rating."},
		{"Copyright 2019 – 2024\n% of pallets were inspected.", "Copyright 2019 – 2025\n% of pallets were inspected."},
		{"© 2024\nkg of steel arrived.", "© 2025\nkg of steel arrived."},
	} {
		t.Run(tt.a, func(t *testing.T) {
			a, b := previous+"\n"+tt.a, previous+"\n"+tt.b
			assert.True(t, meaningBearingViewDifference(a, b, false))
			assert.True(t, meaningBearingViewDifference(b, a, false))
		})
	}
}

func TestReferenceLineSplitQuantityOrdinaryLine(t *testing.T) {
	// An unclosed line before keeps the line out of the reference grammar, so
	// the compact copyright rule decides, and its quantity guard must see the
	// lexeme on the next line.
	const previous = "Results were reviewed by the evening crew"
	for _, line := range []string{"© 2024", "Copyright 2024", "(c) 2024"} {
		for _, continuation := range []string{"kg of steel arrived.", "% of steel arrived.", "USD were invoiced."} {
			t.Run(line+"/"+continuation, func(t *testing.T) {
				a, b := previous+"\n"+line+"\n"+continuation, previous+"\n"+strings.Replace(line, "2024", "2025", 1)+"\n"+continuation
				require.True(t, meaningBearingDifference(strings.ReplaceAll(a, "\n", " "), strings.ReplaceAll(b, "\n", " "), false))
				assert.True(t, meaningBearingViewDifference(a, b, false))
				assert.True(t, meaningBearingViewDifference(b, a, false))
			})
		}
	}
}

func TestReferenceLineSplitQuantityControls(t *testing.T) {
	const previous = "Results were reviewed by the evening crew."
	for _, tt := range []struct {
		name, a, b string
		meaning    bool
	}{
		{"next section", "Page 3 of 48\nNext section", "Page 3 of 49\nNext section", false},
		{"hyphen bullet before a letter", "Page 3 of 48\n- Inspect the pallets.", "Page 3 of 49\n- Inspect the pallets.", false},
		{"paragraph break stays a separator", "Page 3 of 48\n\n% of pallets were inspected.", "Page 3 of 49\n\n% of pallets were inspected.", false},
		{"framed footer ends in a dash", "— 3 —\n% of pallets were inspected.", "— 4 —\n% of pallets were inspected.", false},
		{"copyright year before a sentence", "© 2024\nAcme owns this page.", "© 2025\nAcme owns this page.", false},
		// A capital letter before a lowercase word opens a sentence, so the
		// article "A" ends the reference line before it.
		{"article after a total", "Page 3 of 48\nA new section begins here.", "Page 3 of 49\nA new section begins here.", false},
		{"unit before an acronym", "Page 3 of 48\nA DC is the rated current.", "Page 3 of 49\nA DC is the rated current.", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := previous+"\n"+tt.a, previous+"\n"+tt.b
			assert.Equal(t, tt.meaning, meaningBearingViewDifference(a, b, false))
			assert.Equal(t, tt.meaning, meaningBearingViewDifference(b, a, false))
		})
	}
}

// splitQuantityJoinedReferences continue a reference line with a range or a
// total on the next proven line, so the changed number sits on the second
// line. The last row keeps the changed number on the first line.
var splitQuantityJoinedReferences = []struct{ a, b string }{
	{"Pages 20\n– 24", "Pages 20\n– 25"},
	{"Pages 20\n- 24", "Pages 20\n- 25"},
	{"p. 3\n– 4", "p. 3\n– 5"},
	{"Page 3\n/ 10", "Page 3\n/ 11"},
	{"Page 3\n/10", "Page 3\n/11"},
	{"Page 3\n- 4", "Page 3\n- 5"},
	{"Page 3\n– 4 | Page 9", "Page 3\n– 5 | Page 9"},
	{"Page 3\n- 4\n- 7", "Page 3\n- 5\n- 7"},
	{"Copyright 2019\n– 2024", "Copyright 2019\n– 2025"},
	{"© 2019\n- 2024", "© 2019\n- 2025"},
	{"Page 3 of 48\n– 50", "Page 3 of 49\n– 50"},
}

// TestReferenceLineSplitQuantityNeverJoinsReferences pins that a line joined
// across a split quantity keeps the body reading: it is never a reference line,
// even when the joined text parses as one.
func TestReferenceLineSplitQuantityNeverJoinsReferences(t *testing.T) {
	const previous = "Results were reviewed by the evening crew."
	const next = "Next section"
	const tail = "Closing remarks follow in the next section."
	join := func(s string) string { return strings.ReplaceAll(s, "\n", " ") }
	view := func(s string) string { return referenceLinePrefix + "\n" + s + "\n" + referenceLineSuffix }
	for _, tt := range splitQuantityJoinedReferences {
		t.Run(tt.a, func(t *testing.T) {
			a, b := previous+"\n"+tt.a+"\n"+next, previous+"\n"+tt.b+"\n"+next
			assert.True(t, meaningBearingDifference(join(a), join(b), false))
			assert.True(t, meaningBearingViewDifference(a, b, false), "uncut")
			assert.True(t, meaningBearingViewDifference(b, a, false), "uncut, reversed")
			assert.True(t, meaningBearingViewDifference(a+"\n"+tail, b+"\n"+tail, true), "cut candidate")
			assert.True(t, meaningBearingViewDifference(b+"\n"+tail, a+"\n"+tail, true), "cut candidate, reversed")
			assert.Equal(t, idsWhenDistinct, trimWithViews(t, referenceLineChunks(view(tt.a), view(tt.b), true)))
		})
	}
}

// TestReferenceLineAfterJoinedSpanStaysIncidental pins that a joined span only
// excludes itself: an isolated reference line between two joined spans is
// still read as one.
func TestReferenceLineAfterJoinedSpanStaysIncidental(t *testing.T) {
	const head = "Results were reviewed by the evening crew.\nWe moved 48\nkg of cargo.\nPage 3 / "
	const tail = "\nNext section\nWe moved 12\n% more cargo."
	a, b := head+"10"+tail, head+"11"+tail
	assert.False(t, meaningBearingViewDifference(a, b, false), "uncut")
	assert.False(t, meaningBearingViewDifference(b, a, false), "uncut, reversed")
}

func TestSplitsQuantityOnlyAfterANumber(t *testing.T) {
	for _, tt := range []struct {
		text string
		want bool
	}{
		{"Page 3 of 48\n% of", true},
		{"Page 3 of 48\nkg of", true},
		{"Page 3 of 48\n/ 50 pallets", true},
		{"Page 3 of 48\n– 50 pallets", true},
		{"Page 3 of 48\n× 50 pallets", true},
		{"Page 3 of 48\nNext", false},
		{"Page 3 of 48\n- Inspect", false},
		{"Page 3 of 48\n", false},
		{"\n% of", false},
		{"Page 3 of 48 pallets\n% of", false},
		{"Page 3 of 48\n\n% of", false},
		{"— 3 —\n%", false},
		{"Page 3 of 48\n49\nkg", false},
	} {
		t.Run(tt.text, func(t *testing.T) {
			runes := normalizeContextRunes(tt.text, true)
			i := slices.Index(runes, '\n')
			if i < 0 {
				i = slices.Index(runes, paragraphRune)
			}
			if i < 0 {
				assert.False(t, tt.want)
				return
			}
			if runes[i] != '\n' {
				assert.False(t, tt.want, "a paragraph break never splits a quantity")
				return
			}
			assert.Equal(t, tt.want, splitsQuantity(runes, i))
		})
	}
}

// sentenceStarts are second lines that open a sentence with a capitalized word
// that also spells a unit symbol. After a page or copyright reference the
// word is a sentence start, not a unit, so the break ends the reference line.
// Each single capital letter row has the written form of the article in "A new
// section". Reading such a row as a sentence start lets the number before it
// be read as incidental, which the join did not: the effect is bounded to a
// number that its own line already reads as incidental.
var sentenceStarts = []string{
	"A new section begins here.",
	"A is the rated current.",
	"K is the color temperature.",
	"W is the rated power.",
	"N is the rated force.",
	"T is the field strength.",
	"M denotes the mass of each crate.",
	"S denotes the stack height.",
	"H denotes the pallet height.",
	"L denotes the pallet length.",
	"G denotes the gross weight.",
	"Bar charts summarize the intake logs.",
	"Pa signed the intake logs.",
	"Ms. Rivera signed the intake logs.",
	"M. Dupont signed the intake logs.",
	"H. G. Wells wrote the preface.",
	"Ａ new section begins here.",
}

func TestSplitsQuantityAtSentenceStart(t *testing.T) {
	for _, tt := range []struct {
		next string
		want bool
	}{
		// A capitalized word with no other capital that a lowercase word or an
		// initial's period and a capitalized word follow opens a sentence.
		{"A new", false},
		{"K is", false},
		{"Bar charts", false},
		{"Pa signed", false},
		{"Ms. Rivera", false},
		{"M. Dupont", false},
		{"H. G. Wells", false},
		{"Ａ new", false},
		{"A\u00a0new", false},
		// Units keep the join: lowercase and all-capital symbols, a capital
		// before a capitalized word, an acronym or a mark, and a word alone.
		{"kg of", true},
		{"KG of", true},
		{"MHz clocks", true},
		{"MHZ clocks", true},
		{"BAR charts", true},
		{"V DC", true},
		{"A DC", true},
		{"W RMS", true},
		{"K (kelvin)", true},
		{"N·m", true},
		{"T, the", true},
		{"Kg Ladung", true},
		{"Ms Rivera", true},
		{"A, B", true},
		{"A-weighted", true},
		{"M&A deals", true},
		{"A 新しい", true},
		{"A.", true},
		{"A.Smith", true},
		{"A .Smith", true},
		{"A. smith", true},
		{"Ms. 49", true},
		{"Bar", true},
		{"Bar.", true},
		{"Pa", true},
	} {
		for _, previous := range []string{"Page 3 of 48", "© 2024"} {
			t.Run(previous+"/"+tt.next, func(t *testing.T) {
				runes := normalizeContextRunes(previous+"\n"+tt.next, true)
				assert.Equal(t, tt.want, splitsQuantity(runes, slices.Index(runes, '\n')))
			})
		}
	}
}

func TestReferenceLineBeforeSentenceStart(t *testing.T) {
	const previous = "Results were reviewed by the evening crew."
	const tail = "Closing remarks follow in the next section."
	join := func(s string) string { return strings.ReplaceAll(s, "\n", " ") }
	for _, layout := range splitQuantityLayouts {
		for _, start := range sentenceStarts {
			t.Run(layout.name+"/"+start, func(t *testing.T) {
				a, b := previous+"\n"+layout.a+"\n"+start, previous+"\n"+layout.b+"\n"+start
				// The body grammar is unchanged: the joined text still reads the
				// number as a quantity.
				require.True(t, meaningBearingDifference(join(a), join(b), false))
				assert.False(t, meaningBearingViewDifference(a, b, false), "uncut")
				assert.False(t, meaningBearingViewDifference(b, a, false), "uncut, reversed")
				assert.False(t, meaningBearingViewDifference(a+"\n"+tail, b+"\n"+tail, true), "cut candidate")
				assert.False(t, meaningBearingViewDifference(b+"\n"+tail, a+"\n"+tail, true), "cut candidate, reversed")
			})
		}
	}
	// A line that is not a whole reference line reads the number the way its own
	// text does: a compact copyright year or a labeled page is incidental, a
	// plain count is not, and a unit still joins.
	for _, tt := range []struct {
		name, lines string
		other       string
		meaning     bool
	}{
		{"copyright year", "© 2024\nA new section begins here.", "© 2025\nA new section begins here.", false},
		{"labeled page", "see Page 48\nA new section begins here.", "see Page 49\nA new section begins here.", false},
		{"plain count", "We moved 48\nA new section begins here.", "We moved 49\nA new section begins here.", true},
		{"unit after a copyright year", "© 2024\nkg of steel arrived.", "© 2025\nkg of steel arrived.", true},
	} {
		t.Run("ordinary line/"+tt.name, func(t *testing.T) {
			const open = "Results were reviewed by the evening crew"
			a, b := open+"\n"+tt.lines, open+"\n"+tt.other
			assert.Equal(t, tt.meaning, meaningBearingViewDifference(a, b, false))
			assert.Equal(t, tt.meaning, meaningBearingViewDifference(b, a, false))
		})
	}
}

func TestSplitsQuantityKeepsTheRunes(t *testing.T) {
	runes := normalizeContextRunes("Page 3 of 48\nKG of steel", true)
	before := slices.Clone(runes)
	require.True(t, splitsQuantity(runes, slices.Index(runes, '\n')))
	assert.Equal(t, before, runes, "the lookahead lexes a copy")
}

func TestReferenceLineTokenStartsAtFirstRun(t *testing.T) {
	s := extractMeaningSignals("Done.\nPage 3 of 48\nNext section", true)
	require.Len(t, s.tokens, 1)
	assert.Equal(t, numberPage, s.tokens[0].class)
	runes := normalizeContextRunes("Done.\nPage 3 of 48\nNext section", true)
	assert.Equal(t, slices.Index(runes, '3'), s.tokens[0].start, "the anchor starts at the first run")
	assert.Equal(t, slices.Index(runes, '8')+1, s.tokens[0].end)
}

func TestReferenceLineEnumeration(t *testing.T) {
	const tail = " Keep this copy with the files in the records office."
	for _, tt := range []struct {
		name, view string
		a, b       int
		meaningful bool
	}{
		{"enumerated count on proven line", "Answers:\n(a) 1200\n(b) 1500\n(c) %d\nNext section", 2048, 2049, true},
		{"bare c mark proven line", "Done.\n(c) %d\nNext section", 2048, 2049, true},
		{"copyright word c mark proven line", "Done.\nCopyright (c) %d\nNext section", 2048, 2049, false},
		{"german page proven line", "Done.\nSeite 3 von %d\nNext section", 48, 49, false},
		{"german abbreviation proven line", "Done.\nS. %d\nNext section", 48, 49, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, b := fmt.Sprintf(tt.view, tt.a), fmt.Sprintf(tt.view, tt.b)
			assert.Equal(t, tt.meaningful, meaningBearingViewDifference(a, b, false), "uncut")
			assert.Equal(t, tt.meaningful, meaningBearingViewDifference(b, a, false), "uncut reversed")
			assert.Equal(t, tt.meaningful, meaningBearingViewDifference(a, b+tail, true), "cut")
			assert.Equal(t, tt.meaningful, meaningBearingViewDifference(b, a+tail, true), "cut reversed")
		})
	}
}
