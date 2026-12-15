package pipeline

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNumberReferenceBoundaries(t *testing.T) {
	for _, tt := range []struct {
		name, format string
		a, b         int
		meaningful   bool
	}{
		{"hyphen before prose", "Page 3 - %d pallet positions have been marked.", 48, 49, true},
		{"en dash before prose", "Page 3 – %d pallet positions have been marked.", 48, 49, true},
		{"em dash after plural label", "Pages 3 — %d pallet positions have been marked.", 48, 49, true},
		{"temperature after dash", "Page 3 – %d°C was the measured temperature.", 48, 49, true},
		{"four digit copyright neighbor", "Copyright 2024 — %d Pallet positions are reserved for handling.", 2048, 2049, true},
		{"attached unit after connector", "Page 3 of %dkg of cargo remained dry.", 48, 49, true},
		{"dotted page", "See page 3.%d of the field manual for intake rules.", 1, 2, false},
		{"singular em dash range", "See page 20 — %d of the field manual.", 24, 25, true},
		{"spaced abbreviated copyright", "Copyright 2019 – %d Example Company", 24, 25, true},
		{"compact abbreviated copyright", "Copyright 2019—%d Example Company", 24, 25, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertNumberReferenceDifference(t, fmt.Sprintf(tt.format, tt.a), fmt.Sprintf(tt.format, tt.b), tt.meaningful)
		})
	}

	for _, separator := range []string{"\n", "\r\n", "\r", "\u0085", "\u2028", "\u2029"} {
		t.Run(fmt.Sprintf("ingest %q", separator), func(t *testing.T) {
			format := "Page 3" + separator + "Of %d pallet positions marked, six remained empty."
			a, b := fmt.Sprintf(format, 48), fmt.Sprintf(format, 49)
			assertNumberReferenceDifference(t, a, b, true)
			assertNumberReferenceDifference(t, textutil.NormalizeForIngest(a), textutil.NormalizeForIngest(b), true)
			assertNormalizedNumberSelection(t, a, b, "variant")
		})
	}
	t.Run("genuine total selection control", func(t *testing.T) {
		assertNormalizedNumberSelection(t, "Page 3 of 48.", "Page 3 of 49.", "variant")
	})
}

func TestNumberReferenceClosedForms(t *testing.T) {
	for _, tt := range []struct {
		name, format string
		a, b         int
		meaningful   bool
	}{
		// Citation parentheticals, compact locators and compact copyright notices.
		{"citation introducer parenthetical count", "See Page 3 — %d, for comparison, were retained by the evening crew.", 48, 49, true},
		{"compact range before appendix locator", "See pages 20–%d in Appendix A.", 24, 25, false},
		{"compact range with inclusive qualifier", "See pages 20–%d, inclusive, of the handbook.", 24, 25, false},
		{"compact copyright verb in org name", "© 2019–%d We Have Science LLC. All rights reserved.", 2024, 2025, false},
		{"compact copyright semicolon imprint", "© 2019–%d ACME; printed in Canada.", 2024, 2025, false},
		{"compact copyright comma imprint", "© 2019–%d ACME, printed in Canada.", 2024, 2025, false},
		{"compact copyright dotted initials", "Copyright 2019–%d A. B. Press. All rights reserved.", 2024, 2025, false},

		// Adjacent counts and quantities separated by spaces or line breaks.
		{"spaced dash before slash fraction", "Page 3 — %d/50 pallet positions were filled by the evening crew.", 48, 49, true},
		{"spaced dash before comma count", "Page 3 — %d, plus six spaces for exceptions, were marked.", 48, 49, true},
		{"word total before slash fraction", "Page 3 of %d/50 pallet positions remained empty.", 48, 49, true},
		{"word total before colon count", "Page 3 of %d: six pallet positions remained empty.", 48, 49, true},
		{"plural spaced dash before possessive partitive", "Pages 3 — %d of the report's 50 recommendations were adopted during the vote.", 48, 49, true},
		{"singular spaced dash before possessive partitive", "Page 3 — %d of the report's 50 recommendations were adopted during the vote.", 48, 49, true},
		{"copyright spaced dash before capitalized count", "© 2024 — %d Pallets, only six were wet.", 2048, 2049, true},
		{"spaced slash then attached em dash count", "Page 3 / 10—%d pallet positions have been marked.", 48, 49, true},
		{"spaced range then attached em dash count", "Pages 20 – 24—%d pallet positions have been marked.", 48, 49, true},
		{"page newline dash count", "Page 3\n— %d pallet positions have been marked.", 48, 49, true},
		{"copyright newline dash count", "Copyright 2024\n— %d pallet positions have been marked.", 48, 49, true},

		// Compact reference controls.
		{"page before word total", "Page %d of 12", 3, 4, false},
		{"dotted page in field manual", "See page 3.%d of the field manual for intake rules.", 1, 2, false},
		{"compact hyphen abbreviated copyright", "Copyright 2019-%d Example Company", 24, 25, false},
		{"compact copyright university", "Copyright 2019–%d The University of California. All rights reserved.", 2024, 2025, false},
		{"compact copyright lowercase brand", "© 2019–%d adidas. All rights reserved.", 2024, 2025, false},
		{"compact slash total before attached em dash count", "Page 3/%d—48 pallet positions have been marked.", 10, 11, false},
		{"compact copyright range before attached em dash count", "Copyright 2019–%d—48 pallet positions have been marked.", 2024, 2025, false},
		{"chinese compact page ordinal", "使用手册和仓库安全操作规程详见第%d页。", 3, 4, false},
		{"chinese spaced page ordinal", "使用手册和仓库安全操作规程详见第 %d 页。", 3, 4, false},
		{"japanese page ordinal suffix", "マニュアルの%dページ目を参照してください。", 3, 4, false},
		{"attached percent disqualifies page form", "Page %d%% of pallets were inspected.", 48, 49, true},

		// Attached prose dashes and repeated slashes keep following counts meaning-bearing.
		{"compact page range before attached em dash count", "Pages 20–24—%d pallet positions have been marked.", 48, 49, true},
		{"compact page total before second slash count", "Page 3/10/%d pallet positions have been marked.", 48, 49, true},
		{"page before attached em dash count", "Page 3—%d pallet positions have been marked.", 48, 49, true},
		{"copyright before attached em dash count", "Copyright 2024—%d pallet positions have been marked.", 48, 49, true},

		// Conservative forms kept meaning-bearing outside the closed lists.
		{"compact abbreviated copyright em dash conservative", "Copyright 2019—%d Example Company", 24, 25, true},
		{"compact full copyright em dash conservative", "© 2019—%d Example Company", 2024, 2025, true},
		{"compact page em dash range conservative", "Refer to page 20—%d for instructions.", 24, 25, true},
		{"spaced page range conservative", "Pages 20 – %d for safety procedures.", 24, 25, true},
		{"spaced slash total conservative", "Page 3 / %d — operations manual", 10, 11, true},
		{"word total continued caption conservative", "Page 3 of %d, continued from the previous sheet.", 48, 49, true},
		{"spaced copyright range conservative", "Copyright 2019 – %d Example Company", 2024, 2025, true},
		{"framed footer conservative", "Inventory is reconciled monthly. — %d — Keep pallets dry.", 3, 4, true},
		{"bare chinese page count conservative", "报告共%d页，请按顺序归档。", 30, 31, true},
		{"chinese article number conservative", "第%d条规定了交接程序。", 3, 4, true},
		{"page before spaced unit letter conservative", "See Page %d L of the handbook.", 48, 49, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertNumberReferenceDifference(t, fmt.Sprintf(tt.format, tt.a), fmt.Sprintf(tt.format, tt.b), tt.meaningful)
		})
	}
}

func TestNumberReferenceHomonyms(t *testing.T) {
	for _, tt := range []struct {
		name, format, a, b string
		meaningful         bool
	}{
		{"dotted country abbreviation", "The U.S. %s states reported damaged pallets.", "48", "49", true},
		{"spaced dotted initials", "The U. S. %s states reported damaged pallets.", "48", "49", true},
		{"possessive before count", "Inventory moved to the supplier's. %s crates arrived damaged.", "48", "49", true},
		{"curly possessive before count", "Inventory moved to the supplier’s. %s crates arrived damaged.", "48", "49", true},
		{"german side count", "Auf jeder Seite %s Kisten stapeln.", "48", "49", true},
		{"german side grouped count", "Auf jeder Seite %s Kisten stapeln.", "3.000", "4.000", true},
		{"german page word conservative", "Siehe Seite %s im Handbuch.", "48", "49", true},
		{"enumeration marker same line", "Totals: (a) 1200 units; (b) 1500 units; (c) %s units were shipped.", "2048", "2049", true},
		{"enumeration marker next line", "(b) 1500 units;\n(c) %s units were shipped.", "2048", "2049", true},
		{"bare c mark conservative", "(c) %s Example Company", "2024", "2025", true},
		{"spaced unit after german label", "Seite %s kg Ladung wurde geprüft.", "48", "49", true},
		{"spaced percent after page", "Page %s % of pallets were inspected.", "48", "49", true},
		{"spaced unit after page", "Page %s kg of cargo remained dry.", "48", "49", true},
		{"abbreviation after dotted initial", "See U.S. p. %s for the rule.", "48", "49", true},
		{"german abbreviation", "Siehe S. %s im Handbuch.", "48", "49", false},
		{"german abbreviation after abbreviation", "Vgl. S. %s im Handbuch.", "48", "49", false},
		{"abbreviation in parentheses", "Die Regel steht im Handbuch (S. %s).", "48", "49", false},
		{"abbreviation in guillemets", "Die Regel steht im Handbuch «S. %s».", "48", "49", false},
		{"abbreviation in brackets", "The rule is in the handbook [p. %s].", "48", "49", false},
		{"abbreviation after possessive word", "Smith's p. %s lists the rule.", "48", "49", false},
		{"abbreviation after comma", "Smith's notes, p. %s, list the rule.", "48", "49", false},
		{"copyright word before c mark", "Copyright (c) %s Example Company", "2024", "2025", false},
		{"copyright word before upper c mark range", "Copyright (C) 2019–%s Example Company", "2024", "2025", false},
		{"copyright sign", "© %s Example Company", "2024", "2025", false},

		// A line break that is not a paragraph break reads like a space for the
		// dotted single letter check.
		{"spaced dotted initials wrapped", "The U.\nS. %s states reported damaged pallets.", "48", "49", true},
		{"dotted country wrapped", "The U.S.\np. %s lists the totals.", "48", "49", true},
		{"sentence ending in an initial wrapped", "See Appendix A.\np. %s lists the totals.", "48", "49", true},
		{"wrapped initial before pp", "The U.\npp. %s lists the totals.", "48", "49", true},
		{"wrapped initial before pg", "The U.\npg. %s lists the totals.", "48", "49", true},
		{"wrapped initial before pág", "The U.\npág. %s lists the totals.", "48", "49", true},
		{"wrapped initial before pag", "The U.\npag. %s lists the totals.", "48", "49", true},
		{"wrapped lowercase initial", "The u.\ns. %s states reported damaged pallets.", "48", "49", true},
		{"wrapped initial with accent", "Siehe é.\nS. %s im Handbuch.", "48", "49", true},
		{"wrapped initial after digit", "Table 3a.\np. %s lists the totals.", "48", "49", true},
		{"wrapped initial after crlf", "The U.\r\nS. %s states reported damaged pallets.", "48", "49", true},
		{"wrapped initial after lone cr", "The U.\rS. %s states reported damaged pallets.", "48", "49", true},
		{"wrapped initial after form feed", "The U.\fS. %s states reported damaged pallets.", "48", "49", true},
		{"wrapped initial after line separator", "The U. S. %s states reported damaged pallets.", "48", "49", true},
		{"dotted digit is not an initial", "Table 3.\np. %s lists the totals.", "48", "49", false},
		{"dotted word wrapped", "Siehe Anhang etc.\nS. %s im Handbuch.", "48", "49", false},
		{"initial before paragraph break", "The U.\n\nS. %s states reported damaged pallets.", "48", "49", false},
		{"initial before paragraph separator", "The U.\u2029S. %s states reported damaged pallets.", "48", "49", false},
		{"initial before crlf paragraph break", "The U.\r\n\r\nS. %s states reported damaged pallets.", "48", "49", false},
		{"initial then opening punctuation", "Refer to U.\n(p. %s) for totals.", "48", "49", false},
		{"initial with space before period", "Refer to U .\np. %s for totals.", "48", "49", false},
		{"two rune word with a mark", "Refer to q́.\np. %s for totals.", "48", "49", false},
		{"wrapped word label is unchanged", "The U.\nPage %s lists the totals.", "48", "49", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertNumberReferenceDifference(t,
				strings.ReplaceAll(tt.format, "%s", tt.a),
				strings.ReplaceAll(tt.format, "%s", tt.b),
				tt.meaningful,
			)
		})
	}
}

func TestEndsInDottedInitial(t *testing.T) {
	for _, tt := range []struct {
		text string
		want bool
	}{
		{"", false},
		{".", false},
		{"u.", true},
		{"U.", true},
		{"The U.", true},
		{"U.S.", true},
		{"etc.", false},
		{"3.", false},
		{"a3.", false},
		{"3a.", true},
		{"é.", true},
		{"q́.", false},
		{"u .", false},
		{"u.)", false},
		{"u,", false},
		{"uu", false},
	} {
		t.Run(tt.text, func(t *testing.T) {
			assert.Equal(t, tt.want, endsInDottedInitial([]rune(tt.text)))
		})
	}
}

func TestWrappedAfterInitial(t *testing.T) {
	runes := func(s string) []rune { return []rune(s) }
	assert.True(t, wrappedAfterInitial(runes("The U.\nS. 48"), 7))
	assert.False(t, wrappedAfterInitial(runes("The U.\nS. 48"), 0), "text edge")
	assert.False(t, wrappedAfterInitial(runes("The U. S. 48"), 7), "paragraph break")
	assert.False(t, wrappedAfterInitial(runes("The U. S. 48"), 8), "space is not a line break")
	assert.False(t, wrappedAfterInitial(runes("\nS. 48"), 1), "empty previous line")
	assert.False(t, wrappedAfterInitial(runes("Plan.\nS. 48"), 6), "word of several runes")
}

// TestWrappedInitialMatchesSpacedReading holds that a wrapped initial gives a
// label the reading it has after a space on one line.
func TestWrappedInitialMatchesSpacedReading(t *testing.T) {
	for _, label := range []string{"p.", "pp.", "pg.", "pág.", "pag.", "s.", "P.", "S.", "Page", "page", "Seite", "(p.", "[S.", "«s."} {
		for _, n := range []string{"48", "3.1", "3-5", "3–5", "3/10", "3 of 48", "48 kg", "48%", "#48", ":48", "1,248.50"} {
			wrapped := extractMeaningSignals(sanitizeExcerpt("The U.\n"+label+" "+n), false)
			spaced := extractMeaningSignals(sanitizeExcerpt("The U. "+label+" "+n), false)
			require.Len(t, wrapped.tokens, len(spaced.tokens), "%s %s", label, n)
			for i := range spaced.tokens {
				assert.Equal(t, spaced.tokens[i].class, wrapped.tokens[i].class, "%s %s", label, n)
			}
		}
	}
}

func TestWrappedInitialReadsAsValue(t *testing.T) {
	for _, proven := range []bool{false, true} {
		s := extractMeaningSignals(sanitizeExcerpt("U.\nS. 48 crates"), proven)
		class, ok := tokenClassOf(s, "48")
		require.True(t, ok, "proven %v", proven)
		assert.Equal(t, numberValue, class, "proven %v", proven)
	}
	s := extractMeaningSignals(sanitizeExcerpt("U.\n\nS. 48 crates"), false)
	class, ok := tokenClassOf(s, "48")
	require.True(t, ok)
	assert.Equal(t, numberPage, class, "paragraph break keeps the page reading")
}

// wrappedInitialLines composes the lines of the probe: a label, a number form
// and a suffix, spaced and attached.
func wrappedInitialLines() []string {
	var lines []string
	for _, label := range []string{"p.", "pp.", "pg.", "pág.", "pag.", "s.", "P.", "S.", "page", "pages", "página", "páginas", "pagina", "pagine", "Seite", "(p.", "[s.", "«pp."} {
		for _, n := range []string{"48", "3.1", "3-5", "3–5", "3/10", "3 of 48", "48 kg", "48%", "#48", ":48", "1,248.50", "2024-03-15", "v1.2", "€5", "3 4"} {
			for _, suffix := range []string{"", " crates", ".", ", total", " of 50", " – 3", " —", " kg", ")"} {
				lines = append(lines, label+" "+n+suffix, label+n+suffix)
			}
		}
	}
	return lines
}

// incidentalRunes returns the rune indexes that lie inside an incidental token.
func incidentalRunes(s meaningSignals) map[int]bool {
	runes := make(map[int]bool)
	for _, token := range s.tokens {
		if token.class.incidental() {
			for i := token.start; i < token.end; i++ {
				runes[i] = true
			}
		}
	}
	return runes
}

func TestWrappedInitialOnlyRemovesIncidentalReadings(t *testing.T) {
	for _, line := range wrappedInitialLines() {
		assertWrappedInitialOnlyRemovesIncidentalReadings(t, line)
	}
}

func assertWrappedInitialOnlyRemovesIncidentalReadings(t testing.TB, line string) {
	t.Helper()
	runes := slices.DeleteFunc(normalizeContextRunes(line, true), isLineSeparator)
	classify := func(wrapped bool) map[int]bool {
		copied := slices.Clone(runes)
		x := meaningSignals{runes: copied}
		x.extractLineNumbers(copied, 0, nil, false, wrapped)
		return incidentalRunes(x)
	}
	with, without := classify(true), classify(false)
	for i := range with {
		require.True(t, without[i], "rune %d of %q is incidental only when the line follows a wrapped initial", i, line)
	}
}

const numberPairPrefix = "Inspectors reviewed the intake logs and confirmed that the shipment met the handling requirements. "

func assertNormalizedNumberSelection(t *testing.T, a, b string, wantSecond domain.ChunkID) {
	t.Helper()
	chunks := []domain.ScoredChunk{
		{Chunk: domain.Chunk{ID: "first", DocumentID: "doc-a", Text: textutil.NormalizeForIngest(numberPairPrefix + a)}, Score: .99},
		{Chunk: domain.Chunk{ID: "variant", DocumentID: "doc-b", Text: textutil.NormalizeForIngest(numberPairPrefix + b)}, Score: .95},
		{Chunk: domain.Chunk{ID: "other", DocumentID: "doc-c", Text: "Only rail deliveries require a signed receipt."}, Score: .70},
	}
	selected, _, err := trimChunksForSynthesis(t.Context(), chunks, 1000, .55, config.SynthesisContextPolicyDiverse, nil)
	require.NoError(t, err)
	require.Len(t, selected, len(chunks))
	assert.Equal(t, wantSecond, selected[1].Chunk.ID)
}

func assertNumberReferenceDifference(t *testing.T, a, b string, want bool) {
	t.Helper()
	const tail = " Keep this copy with the files in the records office."
	a, b = sanitizeExcerpt(numberPairPrefix+a), sanitizeExcerpt(numberPairPrefix+b)
	assert.Equal(t, want, meaningBearingDifference(a, b, false), "uncut")
	assert.Equal(t, want, meaningBearingDifference(b, a, false), "uncut reversed")
	assert.Equal(t, want, meaningBearingDifference(a, b+tail, true), "cut")
	assert.Equal(t, want, meaningBearingDifference(b, a+tail, true), "cut reversed")
}

func TestNumberGrammarInContext(t *testing.T) {
	type classified struct {
		runs  string
		class numberClass
	}
	check := func(t *testing.T, text string, want ...classified) {
		t.Helper()
		// Compose each production at both line boundaries and with prose on
		// either side. Assert the class and membership of every run.
		for _, prefix := range []string{"", "The archivist filed the records. "} {
			for _, suffix := range []string{"", "; copies are held in storage."} {
				s := extractMeaningSignals(sanitizeExcerpt(prefix+text+suffix), false)
				got := make([]classified, 0, len(s.tokens))
				for _, token := range s.tokens {
					got = append(got, classified{strings.Join(token.runs, " "), token.class})
				}
				assert.Equal(t, want, got, "%q", prefix+text+suffix)
			}
		}
	}

	for _, tt := range []struct {
		text string
		want []classified
	}{
		{"table3.1", []classified{{"3 1", numberValue}}},
		{"Article 7", []classified{{"7", numberValue}}},
		{"year 2024", []classified{{"2024", numberValue}}},
		{"Homepage 3", []classified{{"3", numberValue}}},
		{"page\n3", []classified{{"3", numberValue}}},
		{"there are 48\nページ", []classified{{"48", numberValue}}},
		{"48°C", []classified{{"48", numberQuantity}}},
		{"４８ kg", []classified{{"48", numberQuantity}}},
		{"48μs", []classified{{"48", numberQuantity}}},
		{"48‰", []classified{{"48", numberQuantity}}},
		{"-48.5%", []classified{{"48 5", numberQuantity}}},
		{"€1,248.50", []classified{{"1 248 50", numberQuantity}}},
		{"48 €", []classified{{"48", numberQuantity}}},
		{"2026-03-15", []classified{{"2026 03 15", numberDate}}},
		{"15/03/2026", []classified{{"15 03 2026", numberDate}}},
		{"2026.03.15", []classified{{"2026 03 15", numberDate}}},
		{"15 March 2026", []classified{{"15", numberDate}, {"2026", numberDate}}},
		{"v3.1.5", []classified{{"3 1 5", numberVersion}}},
		{"Version3.1", []classified{{"3 1", numberVersion}}},
		{"Version 2026-03-15", []classified{{"2026 03 15", numberVersion}}},
		{"ＰＡＧＥ：＃３．１", []classified{{"3 1", numberPage}}},
		{"p.3.1", []classified{{"3 1", numberPage}}},
		{"page 2026.03.15", []classified{{"2026 03 15", numberPage}}},
		{"Seite ３.１ von １０", []classified{{"3 1", numberValue}, {"10", numberValue}}},
		{"S. ３.１ von １０", []classified{{"3 1", numberPage}, {"10", numberValue}}},
		{"Pág. 3 de 10", []classified{{"3", numberPage}, {"10", numberValue}}},
		{"第 3.1 / 10 頁", []classified{{"3 1 10", numberValue}}},
		{"Page 3 of 48 in this volume contains the table.", []classified{{"3", numberPage}, {"48", numberValue}}},
		{"Page 3 of 48 describes the checks.", []classified{{"3", numberPage}, {"48", numberValue}}},
		{"See Page 3 of 48 and the diagram above.", []classified{{"3", numberPage}, {"48", numberValue}}},
		{"See Page 3.1 L of the handbook.", []classified{{"3 1", numberQuantity}}},
		{"See Page 3 L in this volume.", []classified{{"3", numberQuantity}}},
		{"See Page 3L of the handbook.", []classified{{"3", numberQuantity}}},
		{"See Page 3 l of the handbook.", []classified{{"3", numberQuantity}}},
		{"See Page 3 L of the handbook's solvent.", []classified{{"3", numberQuantity}}},
		{"See Page 3 L of water.", []classified{{"3", numberQuantity}}},
		{"3.1ページを参照", []classified{{"3 1", numberQuantity}}},
		{"— 3.1 —", []classified{{"3 1", numberValue}}},
		{"Page 3 of 10 of 48 crates arrived.", []classified{{"3", numberPage}, {"10", numberValue}, {"48", numberValue}}},
		{"Page 3 of 24% was recovered.", []classified{{"3", numberPage}, {"24", numberQuantity}}},
		{"Page 3 of 48,000 kg was recovered.", []classified{{"3", numberPage}, {"48 000", numberQuantity}}},
		{"Page 3/10/2048 crates arrived.", []classified{{"3 10 2048", numberDate}}},
		{"Page 3/10.48 crates arrived.", []classified{{"3 10", numberPage}, {"48", numberValue}}},
		{"Page 3/10:section 4.2 governs.", []classified{{"3 10", numberPage}, {"4 2", numberValue}}},
		{"Page 3/10:version 3.2 remains supported.", []classified{{"3 10", numberPage}, {"3 2", numberVersion}}},
		{"Page 3/10:$48 was refunded.", []classified{{"3 10", numberPage}, {"48", numberQuantity}}},
		{"Page 3/10:48kg was recovered.", []classified{{"3 10", numberPage}, {"48", numberQuantity}}},
		{"Copyright2024", []classified{{"2024", numberCopyright}}},
		{"(C) ２０２４", []classified{{"2024", numberValue}}},
		{"Copyright (C) ２０２４", []classified{{"2024", numberCopyright}}},
		{"© 2019 – 24 example company", []classified{{"2019", numberCopyright}, {"24", numberValue}}},
		{"© 2024—2048 Pallet positions are reserved.", []classified{{"2024", numberCopyright}, {"2048", numberValue}}},
		{"© 2024—48°C", []classified{{"2024", numberCopyright}, {"48", numberQuantity}}},
		{"The U.S. 48 states", []classified{{"48", numberValue}}},
		{"The U. S. 48 states", []classified{{"48", numberValue}}},
		{"the supplier's. 48 crates", []classified{{"48", numberValue}}},
		{"the supplier’s. 48 crates", []classified{{"48", numberValue}}},
		{"U.S. p. 48", []classified{{"48", numberValue}}},
		{"Auf jeder Seite 48 Kisten", []classified{{"48", numberValue}}},
		{"Seite 48 kg Ladung", []classified{{"48", numberQuantity}}},
		{"Page 48 % of pallets", []classified{{"48", numberQuantity}}},
		{"Page 48 kg of cargo", []classified{{"48", numberQuantity}}},
		{"Page 3/10 kg of cargo", []classified{{"3 10", numberQuantity}}},
		{"(c) 2048 units", []classified{{"2048", numberValue}}},
		{"Siehe S. 48 im Handbuch.", []classified{{"48", numberPage}}},
		{"Vgl. S. 48", []classified{{"48", numberPage}}},
		{"(S. 48)", []classified{{"48", numberPage}}},
		{"«S. 48»", []classified{{"48", numberPage}}},
		{"[p. 48]", []classified{{"48", numberPage}}},
		{"Smith's p. 48", []classified{{"48", numberPage}}},
	} {
		t.Run(tt.text, func(t *testing.T) { check(t, tt.text, tt.want...) })
	}

	for _, dash := range []string{"-", "–", "—"} {
		rangeDash := dash != "—"
		for _, spacing := range [][2]string{{"", ""}, {" ", ""}, {"", " "}, {" ", "　"}} {
			compact := spacing[0] == "" && spacing[1] == ""
			leftAttachedRangeDash := spacing[0] == "" && spacing[1] != "" && rangeDash
			separator := spacing[0] + dash + spacing[1]
			for _, g := range []struct {
				prefix, suffix string
				labeled        bool
				ordinal        bool
				attachedSuffix bool
			}{
				{"Page ", " of the manual", true, false, false},
				{"Pages ", " in the handbook", true, false, false},
				{"Página ", " de la guía", true, false, false},
				{"Seite ", " im Handbuch", false, false, false},
				{"S. ", " im Handbuch", true, false, false},
				{"Pagine ", " nel capitolo", true, false, false},
				{"Page ", " dans le manuel", true, false, false},
				{"第 ", " 页", false, true, false},
				{"", "ページ", false, false, true},
				{"", "페이지", false, false, true},
				{dash + " ", " " + dash, false, false, false},
			} {
				text := g.prefix + "２０" + separator + "２４" + g.suffix
				switch {
				case compact && rangeDash && (g.labeled || g.ordinal):
					check(t, text, classified{"20 24", numberPage})
				case g.labeled && leftAttachedRangeDash:
					check(t, text, classified{"20", numberValue}, classified{"24", numberValue})
				case g.labeled:
					check(t, text, classified{"20", numberPage}, classified{"24", numberValue})
				case compact && g.attachedSuffix:
					check(t, text, classified{"20 24", numberQuantity})
				case compact:
					check(t, text, classified{"20 24", numberValue})
				case g.attachedSuffix:
					check(t, text, classified{"20", numberValue}, classified{"24", numberQuantity})
				default:
					check(t, text, classified{"20", numberValue}, classified{"24", numberValue})
				}
			}
			for _, end := range []string{"24", "2024"} {
				for _, name := range []string{
					" Example Company", " The University of California. All rights reserved.",
					" state of ohio. All rights reserved.", " adidas. All rights reserved.",
					" all rights reserved.", ", all rights reserved.", " adidas; all rights reserved.",
					" van der Meer, LLC. All rights reserved.",
					" Union of Research Libraries.", " Éditions du Nord-Ouest.", " Acme.",
				} {
					switch {
					case compact && rangeDash:
						check(t, "Copyright (C) 2019"+separator+end+name, classified{"2019 " + end, numberCopyright})
					case leftAttachedRangeDash:
						check(t, "Copyright (C) 2019"+separator+end+name, classified{"2019", numberValue}, classified{end, numberValue})
					default:
						check(t, "Copyright (C) 2019"+separator+end+name, classified{"2019", numberCopyright}, classified{end, numberValue})
					}
					// Without the word copyright, (C) is not a cue.
					if compact {
						check(t, "(C) 2019"+separator+end+name, classified{"2019 " + end, numberValue})
					} else {
						check(t, "(C) 2019"+separator+end+name, classified{"2019", numberValue}, classified{end, numberValue})
					}
				}
			}
			for _, prose := range []string{
				" Pallets, only six were wet.", " Pallets: Six were wet.", " Pallets; six were wet.",
				" Pallets. Only six were wet.", " Pallet Positions Were Reserved.",
				" Pallets for the Foundation, only six were wet.",
			} {
				switch {
				case compact && rangeDash:
					check(t, "Ｃｏｐｙｒｉｇｈｔ ２０２４"+separator+"２０４８"+prose, classified{"2024 2048", numberCopyright})
				case leftAttachedRangeDash:
					check(t, "Ｃｏｐｙｒｉｇｈｔ ２０２４"+separator+"２０４８"+prose,
						classified{"2024", numberValue}, classified{"2048", numberValue})
				default:
					check(t, "Ｃｏｐｙｒｉｇｈｔ ２０２４"+separator+"２０４８"+prose,
						classified{"2024", numberCopyright}, classified{"2048", numberValue})
				}
			}
			for _, shape := range []struct {
				head, tail, digits, headDigits, tailDigits string
				tailClass                                  numberClass
			}{
				{"See pages 20", "24 for safety procedures.", "20 24", "20", "24", numberValue},
				{"See pages 20.1", "24.2 inclusive for the complete procedure.", "20 1 24 2", "20 1", "24 2", numberValue},
				{"Consult p. 20", "24 about safe handling.", "20 24", "20", "24", numberValue},
				{"Siehe S. 20", "24 im zweiten Band.", "20 24", "20", "24", numberValue},
				{"Véase pág. 20.1", "24.2 para instrucciones.", "20 1 24 2", "20 1", "24 2", numberValue},
				{"See pages 20", "24 L of the handbook.", "20 24", "20", "24", numberQuantity},
				{"Pages 20", "24/50. The records were filed.", "20 24 50", "20", "24 50", numberValue},
			} {
				switch {
				// A spaced unit after a compact page range makes the range a quantity.
				case compact && rangeDash && shape.tailClass == numberQuantity:
					check(t, shape.head+separator+shape.tail, classified{shape.digits, numberQuantity})
				case compact && rangeDash:
					check(t, shape.head+separator+shape.tail, classified{shape.digits, numberPage})
				case leftAttachedRangeDash:
					check(t, shape.head+separator+shape.tail, classified{shape.headDigits, numberValue}, classified{shape.tailDigits, shape.tailClass})
				default:
					check(t, shape.head+separator+shape.tail, classified{shape.headDigits, numberPage}, classified{shape.tailDigits, shape.tailClass})
				}
			}
		}
		for _, label := range []string{"Page", "Pages", "Páginas", "S."} {
			page := classified{"3", numberPage}
			prefix := label + " 3 " + dash + " "
			check(t, prefix+"48 pallets arrived.", page, classified{"48", numberValue})
			check(t, prefix+"48 of the pallets arrived.", page, classified{"48", numberValue})
			check(t, prefix+"48°C was measured.", page, classified{"48", numberQuantity})
			check(t, prefix+"48,000kg was recovered.", page, classified{"48 000", numberQuantity})
			check(t, prefix+"2026-03-15 was the deadline.", page, classified{"2026 03 15", numberDate})
			check(t, prefix+"48, plus six spaces for exceptions, were marked.", page, classified{"48", numberValue})
			check(t, prefix+"48: six positions were marked.", page, classified{"48", numberValue})
			for _, apostrophe := range []string{"'", "’", "ʼ"} {
				check(t, prefix+"48 of the report"+apostrophe+"s 50 recommendations were adopted.", page,
					classified{"48", numberValue}, classified{"50", numberValue})
			}
			check(t, prefix+"48 of the report recommendations were adopted.", page, classified{"48", numberValue})
			for _, slash := range []string{"/", " /", "/ ", " ／ "} {
				check(t, prefix+"48"+slash+"50 pallet positions were filled.", page, classified{"48 50", numberValue})
				check(t, prefix+"48"+slash+"50.5 positions were filled.", page, classified{"48 50 5", numberValue})
				check(t, prefix+"48"+slash+"50: six positions were filled.", page, classified{"48 50", numberValue})
				check(t, prefix+"48"+slash+"50% was recovered.", page, classified{"48 50", numberQuantity})
				check(t, prefix+"48"+slash+"50 kg was recovered.", page, classified{"48 50", numberQuantity})
			}
		}
	}
	for _, locator := range []struct {
		label, connector, suffix string
		pageClass                numberClass
		compactSlashPage         bool
	}{
		{"Page ", "of", "", numberPage, true},
		{"Pág. ", "de", "", numberPage, true},
		{"S. ", "von", "", numberPage, true},
		{"Pagine ", "di", "", numberPage, true},
		{"Page ", "sur", "", numberPage, true},
		{"第", "de", "頁", numberPage, false},
		{"", "of", "ページ", numberQuantity, false},
		{"", "of", "페이지", numberQuantity, false},
	} {
		label := locator.label + "3" + locator.suffix
		total := label + " " + locator.connector + " "
		page := classified{"3", locator.pageClass}
		check(t, total+"48. The records were filed.", page, classified{"48", numberValue})
		check(t, total+"48: six positions remained empty.", page, classified{"48", numberValue})
		check(t, total+"48 of the report’s 50 recommendations were adopted.", page,
			classified{"48", numberValue}, classified{"50", numberValue})
		check(t, total+"48 pallets the inspectors had marked remained empty.", page, classified{"48", numberValue})
		check(t, total+"48%", page, classified{"48", numberQuantity})
		check(t, total+"48 L of water.", page, classified{"48", numberQuantity})
		for _, slash := range []string{"/", " /", "/ ", " ／ "} {
			check(t, total+"48"+slash+"50 positions remained empty.", page, classified{"48 50", numberValue})
			check(t, total+"48"+slash+"50 kg was recovered.", page, classified{"48 50", numberQuantity})
			switch {
			case locator.compactSlashPage && slash == "/":
				check(t, label+slash+"48. The records were filed.", classified{"3 48", numberPage})
			case locator.compactSlashPage && slash == "/ ":
				check(t, label+slash+"48. The records were filed.", classified{"3 48", numberValue})
			default:
				check(t, label+slash+"48. The records were filed.", page, classified{"48", numberValue})
			}
		}
	}
}

func TestNumberReferenceEndpointEdits(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"Ｐａｇｅｓ ２０ — ２４ of the guide", "Ｐａｇｅｓ ２１ — ２４ of the guide", false},
		{"Seite ２０ — ２４ im Handbuch", "Seite ２０ — ２５ im Handbuch", true},
		{"第 ２０ – ２４ 頁に記載", "第 ２１ – ２４ 頁に記載", true},
		{"２０ — ２４ ページに記載", "２０ — ２５ ページに記載", true},
		{"See pages 20.1 — 24.2 inclusive for the procedure.", "See pages 20.3 — 24.2 inclusive for the procedure.", false},
		{"See pages 20.1 — 24.2 inclusive for the procedure.", "See pages 20.1 — 24.3 inclusive for the procedure.", true},
		{"See Page 48L of the handbook.", "See Page 49L of the handbook.", true},
		{"See Page 48 L of the handbook’s solvent.", "See Page 49 L of the handbook’s solvent.", true},
		{"Page 3 — 48 / 50 pallet positions were filled.", "Page 3 — 48 / 51 pallet positions were filled.", true},
		{"Page 3 of 48 / 50 pallet positions remained empty.", "Page 3 of 48 / 51 pallet positions remained empty.", true},
		{"© ２０１９ — ２４ Example Company", "© ２０２０ — ２４ Example Company", false},
		{"Page 3/10:Section 4.2 explains the claim.", "Page 3/10:Section 5.2 explains the claim.", true},
		{"Page 3/10:Version 3.7 supports the setting.", "Page 3/10:Version 3.8 supports the setting.", true},
		{"Page 3/10:$48 was refunded for the claim.", "Page 3/10:$49 was refunded for the claim.", true},
		{"Page 3/10:48kg was recovered from the cargo.", "Page 3/10:49kg was recovered from the cargo.", true},
	} {
		t.Run(tt.a, func(t *testing.T) { assertNumberReferenceDifference(t, tt.a, tt.b, tt.want) })
	}
}

func TestNormalizeContextRunesLineKinds(t *testing.T) {
	const paragraph = string(paragraphRune)
	for _, tt := range []struct{ name, text, want string }{
		{"plain spaces", "a  b\t c", "a b c"},
		{"one line feed", "a\nb", "a\nb"},
		{"spaces around one line feed", "a \n b", "a\nb"},
		{"carriage return line feed is one terminator", "a\r\nb", "a\nb"},
		{"two line feeds", "a\n\nb", "a" + paragraph + "b"},
		{"blank line with spaces", "a \n \n b", "a" + paragraph + "b"},
		{"two carriage return line feeds", "a\r\n\r\nb", "a" + paragraph + "b"},
		{"line separator is a line", "a b", "a\nb"},
		{"paragraph separator is a paragraph", "a b", "a" + paragraph + "b"},
		{"next line is a line", "a\u0085b", "a\nb"},
		{"vertical tab and form feed are two terminators", "a\v\fb", "a" + paragraph + "b"},
		{"tab between line feeds", "a\n\t\nb", "a" + paragraph + "b"},
		{"leading and trailing separators are trimmed", "\n\na\n\n", "a"},
		{"separator beside a mark", "x\u200b\ny", "x\ny"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, string(normalizeContextRunes(tt.text, true)))
		})
	}
}

func TestMeaningSignalsTextUnchangedByLineView(t *testing.T) {
	for _, text := range []string{
		"Intro line\nPage 3 of 48\nNext line",
		"Intro\n\nPage 3 / 10\n\nOutro with 12 crates",
		"No terms here.\r\nNot approved and never done",
		"第3页\n共10页\n© 2019 – 2024",
		"",
		"single line",
	} {
		spaced := strings.NewReplacer("\r\n", " ", "\n", " ", " ", " ", " ", " ").Replace(text)
		for _, proven := range []bool{false, true} {
			got := extractMeaningSignals(text, proven)
			want := extractMeaningSignals(spaced, false)
			require.Equal(t, strings.ToLower(strings.Join(strings.Fields(spaced), " ")), got.text, "%q proven=%v", text, proven)
			require.Equal(t, want.text, got.text)
			require.Equal(t, want.terms, got.terms)
			require.Equal(t, want.han, got.han)
			require.Len(t, got.runes, len(want.runes))
		}
	}
}

func TestNumberSign(t *testing.T) {
	for _, tt := range []struct {
		text string
		sign rune
	}{
		{"at -5 degrees", '-'},
		{"at −5 degrees", '-'},
		{"at +5 degrees", '+'},
		{"-5 at the start", '-'},
		{"a\n-5 b", '-'},
		{"at (-5) degrees", '-'},
		{"at \"-5\" degrees", '-'},
		{"refund $-5 today", '-'},
		{"refund -$5 today", 0},
		{"use covid-19 rules", 0},
		{"range 10 -20 units", 0},
		{"range 10–20 units", 0},
		{"at - 5 degrees", 0},
		{"x=-5 here", 0},
	} {
		t.Run(tt.text, func(t *testing.T) {
			s := extractMeaningSignals(tt.text, false)
			require.NotEmpty(t, s.tokens)
			last := s.tokens[len(s.tokens)-1]
			assert.Equal(t, tt.sign, last.sign)
			assert.NotContains(t, strings.Join(last.runs, " "), "-", "digit runs never hold the sign")
			if last.sign != 0 {
				assert.Contains(t, map[rune]string{'-': "-−", '+': "+"}[last.sign], string(s.runes[last.start-1]), "the sign sits right before the digits")
			}
		})
	}
	ranged := extractMeaningSignals("range 10–20 units", false)
	require.Len(t, ranged.tokens, 1)
	assert.Equal(t, []string{"10", "20"}, ranged.tokens[0].runs)
}
