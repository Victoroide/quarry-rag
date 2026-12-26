package pipeline

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func numberExcerpts(texts ...string) []domain.ScoredChunk {
	excerpts := make([]domain.ScoredChunk, 0, len(texts))
	for i, text := range texts {
		excerpts = append(excerpts, domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: "document", Index: i, Text: text}})
	}
	return excerpts
}

func TestUnmatchedNumbersReadings(t *testing.T) {
	for _, tc := range []struct{ excerpt, sentence, want string }{
		// Separators and zeros.
		{"The fee is 1,250 euros", "The fee is 1.250 euros", ""},
		{"The fee is 1.250 euros", "The fee is 1250 euros", ""},
		{"The fee is 1250 euros", "The fee is 1,250.00 euros", ""},
		{"The fee is 1,250 euros", "The fee is 9,250 euros", "9,250"},
		{"El importe es 1.250.000,50 euros", "The amount is 1,250,000.5 euros", ""},
		{"El importe es 1.250.000 euros", "El importe es 1 250 000 euros", ""},
		{"El importe es 1.250.000 euros", "El importe es 1.350.000 euros", "1.350.000"},
		{"The population is 12,34,567", "The population is 1234567", ""},
		{"The dose is 4.7 mg", "The dose is 4.70 mg", ""},
		{"La dosis es 4,7 mg", "The dose is 4.7 mg", ""},
		{"The dose is 4.7 mg", "The dose is 9.7 mg", "9.7"},
		{"The dose is 0.5 mg", "The dose is .5 mg", ""},
		{"Significant (p<.05, r = -.45)", "Significant (p < 0.05, r = −0.45)", ""},
		{"Significant (p<.05)", "Significant (p < 0.06)", "0.06"},
		{"The dose is 47 mg", "The dose is 4.7 mg", "4.7"},
		{"See sections 1,2", "See sections 1 and 2", ""},
		{"There are 5 rooms and 300 beds", "There are 5 300 beds", ""},
		// Percentages, ranges, signs and ordinals.
		{"The rate is 5 %", "The rate is 5% or 5 percent", ""},
		{"The rate is 5%", "The rate is 6 %", "6"},
		{"From 5–10 days", "Between 5 and 10 days", ""},
		{"From 5 to 10 days", "It takes 5-12 days", "12"},
		{"At −5 °C", "At -5 °C", ""},
		{"On the 3rd floor", "En el 3.º piso", ""},
		{"On the 3rd floor", "On the 4th floor", "4"},
		// Dates and times.
		{"Signed on May 3, 2024", "Signed on 2024-05-03", ""},
		{"Firmado el 3 de mayo de 2024", "Signed on 05/03/2024", ""},
		{"Signed on 2024-05-03", "Signed on 3 May 2024", ""},
		{"Signed on 03.05.2024", "Signed on 3/5/24", ""},
		{"Signed on May 3, 2024", "Signed on 2024-06-03", "2024-06-03"},
		{"Signed on May 3, 2024", "Signed on 2024-05-04", "2024-05-04"},
		{"Signé le 3 mai 2024", "Signed on 2024-05-03", ""},
		{"The 2024-2025 season", "The 2024/25 season", ""},
		{"Due in May 2024", "Due 05/2024", ""},
		{"Since 2024, 48 pallets", "Since 2024—48 pallets", ""},
		{"Since 2024, 47 pallets", "Since 2024—48 pallets", "48"},
		{"Opens at 2:30 p.m.", "Opens at 14:30", ""},
		{"Opens at 14:00", "Opens at 2 pm", ""},
		{"Opens at 9 am", "Opens at 9:00", ""},
		{"Opens at 14:30", "Opens at 14:45", "14:45"},
		{"Abre a las 14.30 h", "Opens at 14:30, that is 2:30 pm", ""},
		{"Abre a las 14.30 h", "Opens at 14:45", "14:45"},
		{"Abre a las 14 h", "Opens at 2 pm", ""},
		{"The value is 14.3", "The time is 14:30:05", "14:30:05"},
		// Fractions and powers.
		{"Use ¾ of a cup", "Use 3/4 of a cup", ""},
		{"Use 3/4 of a cup", "Use 1/4 of a cup", "1/4"},
		{"About 10⁶ cells", "About 10^6 or 1,000,000 cells", ""},
		{"About 1,000,000 cells", "About 10⁶ cells", ""},
		{"About 10⁶ cells", "About 10^7 cells", "10^7"},
		{"About 106 cells", "About 10⁶ cells", ""},
		{"About 10⁶ cells", "About 106 cells", "106"},
		// Versions and phone numbers.
		{"Requires version 1.24.3", "Requires v1.24", ""},
		{"Requires version 1.24.3", "Requires v1.24.4", "1.24.4"},
		{"Requires version 1.24.3.7", "Requires v1.24.3", ""},
		{"Call +1 555 123 4567", "Call +1 (555) 123-4567", ""},
		{"Call 5551234567", "Call 555-123-4567", ""},
		{"Call 555-123-4567", "Call 5551234567", ""},
		{"Call 555-123-4567", "Call 555-123-4568", "4568"},
		// Names, codes, units and list numbers.
		{"Vitamin tablets", "Vitamin B12, CO2, CO₂ and key 3f2a9b", ""},
		{"The area is 50 square meters", "The area is 50 m² or 50 m2", ""},
		{"The area is 50 m²", "The area is 50 m^2, 50 $m^{2}$ or 50 m<sup>2</sup>", ""},
		{"It is 5 m s⁻¹ of CO₂", "It is 5 m s^{-1} of CO_2 or CO<sub>2</sub>", ""},
		{"See the file", "See file_2024", "2024"},
		{"The size is 10 by 20 cm", "The size is 10x20 cm", ""},
		{"The size is 10 by 20 cm", "The size is 10×30 cm", "30"},
		{"The dose is 5 mg", "The dose is 5mg", ""},
		{"The dose is high", "1. The dose is high", ""},
		{"The dose is high", "- 2) The dose is high", ""},
		{"The dose is high", "**3.** the dose is high", ""},
		// Other scripts.
		{"价格为1250元", "价格为１，２５０元", ""},
		{"价格为1250元", "价格为1350元", "1350"},
		{"٤٫٧ ملغ", "4.7 mg", ""},
		// Another form of the value is reported.
		{"The fourth day", "It takes 4 days", "4"},
		{"Four days", "It takes 4 days", ""},
		{"The fees are 2 and 3 euros", "The fees are 5 euros", "5"},
		{"The way is 5 km", "The way is 5000 m", "5000"},
		{"No values here", "First 7, then 8, then 7 again", "7|8"},
	} {
		t.Run(tc.excerpt+"/"+tc.sentence, func(t *testing.T) {
			_, citations := VerifyCitations(tc.sentence+" [1].", numberExcerpts(tc.excerpt))
			require.Len(t, citations, 1)
			require.Equal(t, tc.want, strings.Join(citations[0].UnmatchedNumbers, "|"))
			require.Equal(t, tc.want == "", citations[0].UnmatchedNumbers == nil)
		})
	}
}

func TestUnmatchedNumbersBelongToTheirMarker(t *testing.T) {
	excerpts := numberExcerpts("The dose is 5 mg.", "The fee is 70 euros.")
	for _, tc := range []struct {
		name, answer string
		want         []string
	}{
		{"two citations", "The dose is 5 mg [1] and the fee is 70 euros [2].", []string{"", ""}},
		{"second is wrong", "The dose is 5 mg [1] and the fee is 80 euros [2].", []string{"", "80"}},
		{"first is wrong", "The dose is 6 mg [1] and the fee is 70 euros [2].", []string{"6", ""}},
		{"wrong excerpts", "The dose is 5 mg [2] and the fee is 70 euros [1].", []string{"5", "70"}},
		{"list marker", "The dose is 5 mg and the fee 70 euros [1, 2].", []string{"", ""}},
		{"adjacent markers", "The dose is 5 mg and the fee 80 euros [1] [2].", []string{"80", "80"}},
		{"after the sentence", "The dose is 6 mg. [1][2]", []string{"6", "6"}},
		{"around the period", "The dose is 5 mg and the fee 70 euros [1]. [2]", []string{"", ""}},
		{"new sentence", "It costs 99 euros. The dose is 5 mg [1].", []string{""}},
		{"after a new sentence", "It costs 99 euros. The dose is 5 mg. [1]", []string{""}},
		{"new line", "It costs 99 euros [1]\n[2]", []string{"99", ""}},
		{"numbered lines", "1. The dose is 5 mg [1]\n2. The fee is 70 euros [2]", []string{"", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, citations := VerifyCitations(tc.answer, excerpts)
			var got []string
			for _, citation := range citations {
				got = append(got, strings.Join(citation.UnmatchedNumbers, "|"))
			}
			require.Equal(t, tc.want, got)
		})
	}
	// A streamed answer keeps references that a JSON answer loses.
	for _, answer := range []string{"The dose is 5 mg [99] daily [1].", "The dose is 5 mg [99] [1]."} {
		citations := VerifyStreamCitations(answer, excerpts)
		require.Len(t, citations, 1)
		require.Nil(t, citations[0].UnmatchedNumbers)
	}
	citations := VerifyStreamCitations("The dose is 6 mg [99] daily [1].", excerpts)
	require.Equal(t, []string{"6"}, citations[0].UnmatchedNumbers)
}

func TestUnmatchedNumbersAreBounded(t *testing.T) {
	var answer strings.Builder
	for i := range 2 * maxUnmatchedNumbers {
		fmt.Fprintf(&answer, "%d and ", 100+i)
	}
	_, citations := VerifyCitations(answer.String()+"more [1].", numberExcerpts("No values here."))
	require.Len(t, citations[0].UnmatchedNumbers, maxUnmatchedNumbers)
	require.Equal(t, "100", citations[0].UnmatchedNumbers[0])

	// Neither a long number nor repeated markers multiply the answer.
	_, citations = VerifyCitations("The value is "+strings.Repeat("9", maxUnmatchedNumberBytes+1)+" or 8 [1].", numberExcerpts("No values here."))
	require.Equal(t, []string{"8"}, citations[0].UnmatchedNumbers)
	text := answer.String() + strings.Repeat("9", 5_000) + " more " + strings.Repeat("[1][2]", 1_000)
	_, citations = VerifyCitations(text, numberExcerpts("No values here.", "None here."))
	require.Len(t, citations, 2_000)
	size := 0
	for _, citation := range citations {
		encoded, err := json.Marshal(citation.UnmatchedNumbers)
		require.NoError(t, err)
		if citation.UnmatchedNumbers != nil {
			size += len(encoded)
		}
	}
	require.NotNil(t, citations[1].UnmatchedNumbers)
	require.Less(t, size, 1_000)

	// The memory for a long chain grows with its length, not with its square.
	for _, unit := range []string{"1-", "1.", "1/", "1:", "1,", "100 ", "1^", "(1", "1a", "two ", "hundred and ", "one thousand ", "mil ", "a ", "point one ", "million ", "1 million ", "ten "} {
		allocated := func(count int) float64 {
			text := strings.Repeat(unit, count)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			VerifyCitations(text+" 7 [1].", numberExcerpts(text))
			runtime.ReadMemStats(&after)
			return float64(after.TotalAlloc - before.TotalAlloc)
		}
		require.Less(t, allocated(40_000)/allocated(10_000), 8.0, unit)
	}
}

// changeDigits replaces the last digit of each number of text by every other
// digit, one at a time.
func changeDigits(text string) (changed []string) {
	for _, at := range regexp.MustCompile(`\d(?:\D|$)`).FindAllStringIndex(text, -1) {
		for digit := byte('0'); digit <= '9'; digit++ {
			if digit != text[at[0]] {
				changed = append(changed, text[:at[0]]+string(rune(digit))+text[at[0]+1:])
			}
		}
	}
	return changed
}

// TestUnmatchedNumbersOnQuestionSets cites each sentence of the question sets
// that has a number to its own text: as it is, in another notation, and with a
// changed digit.
func TestUnmatchedNumbersOnQuestionSets(t *testing.T) {
	texts := questionSetTexts(t)
	notations := []struct {
		name    string
		rewrite func(string) string
	}{
		{"copied", func(s string) string { return s }},
		{"separators", func(s string) string {
			return regexp.MustCompile(`\d[\d.,]*\d`).ReplaceAllStringFunc(s, func(n string) string {
				return strings.Map(func(r rune) rune {
					switch r {
					case '.':
						return ','
					case ',':
						return '.'
					}
					return r
				}, n)
			})
		}},
		{"spacing and dashes", strings.NewReplacer("%", " %", "–", "-", "-", "–", " mg", "mg", " ms", "ms").Replace},
	}
	unmatched := func(text, answer string) []string {
		_, citations := VerifyCitations(strings.TrimRight(answer, ".。")+" [1].", numberExcerpts(text))
		require.Len(t, citations, 1, answer)
		return citations[0].UnmatchedNumbers
	}
	right, alarms := 0, 0
	wrong, found := 0, 0
	for _, text := range texts {
		for sentence := range strings.SplitSeq(strings.NewReplacer(". ", ".\n", "。", "。\n").Replace(text), "\n") {
			sentence = strings.TrimSpace(sentence)
			if !strings.ContainsAny(sentence, "0123456789") {
				continue
			}
			for _, notation := range notations {
				right++
				if missing := unmatched(text, notation.rewrite(sentence)); missing != nil {
					alarms++
					t.Logf("%s: %q in %q", notation.name, missing, sentence)
				}
			}
			for _, answer := range changeDigits(sentence) {
				wrong++
				if unmatched(text, answer) != nil {
					found++
				} else if testing.Verbose() {
					t.Logf("missed: %q for %q", answer, sentence)
				}
			}
		}
	}
	t.Logf("right answers with the field: %d of %d; answers with a changed digit: %d of %d", alarms, right, found, wrong)
	require.NotZero(t, right)
	require.Zero(t, alarms)
	require.Greater(t, float64(found)/float64(wrong), .9)
}

func questionSetTexts(t *testing.T) []string {
	t.Helper()
	seen := make(map[string]struct{})
	var texts []string
	add := func(text string) {
		if _, ok := seen[text]; !ok {
			seen[text] = struct{}{}
			texts = append(texts, text)
		}
	}
	routing := loadRoutingEvalFixture(t)
	for _, document := range append(routing.Dev.Documents, routing.Eval.Documents...) {
		add(document.Content)
	}
	for _, document := range loadContextCoverageFixture(t).Documents {
		add(document.Content)
	}
	data, err := os.ReadFile(filepath.Join("testdata", "citation_sample_texts.json"))
	require.NoError(t, err)
	var samples []string
	require.NoError(t, json.Unmarshal(data, &samples))
	for _, text := range samples {
		add(text)
	}
	return texts
}

func TestNumbersOfAPartialTable(t *testing.T) {
	excerpts := numberExcerpts("Article: A17 | Price: 16.50", "Article: A18 | Price: 17", "The lease runs for three years")
	excerpts[2].Chunk.DocumentID = "lease"
	excerpts[0].Chunk.TableRows = &domain.TableRows{First: 1, Last: 47, Total: 1137}
	excerpts[1].Chunk.TableRows = &domain.TableRows{First: 48, Last: 60, Total: 1137}
	for _, tc := range []struct{ answer, want string }{
		{"The excerpts show only 60 of the 1137 rows of this file [1].", ""},
		{"Die Auszüge zeigen nur 60 der 1.137 Zeilen [2].", ""},
		{"Only 60 of the 1,137 rows are shown, and A17 costs 16.50 [1].", ""},
		{"Only 60 of the 1137 rows are shown, and A17 costs 60 [1].", "60"},
		{"The article costs 60 euros [1].", "60"},
		{"The article costs 1137 euros [1].", "1137"},
		{"Only 47 of the 1137 rows are shown [1].", "47|1137"},
		{"Only 60 of the 1137 rows are shown [3].", "60|1137"},
		{"De las 1137 filas solo se muestran 60 [1].", ""},
		{"このファイルの1137行のうち60行のみが表示されています [2]。", ""},
		{"Excerpts 1 and 2 show only 60 of the 1137 rows of their file [1].", ""},
		{"Excerpts 1 and 3 show only 60 of the 1137 rows of their file [1].", "1|3"},
		{"The 2 articles cost 5 euros, and only 60 of the 1137 rows are shown [1].", "2|5"},
	} {
		_, citations := VerifyCitations(tc.answer, excerpts)
		require.NotEmpty(t, citations)
		require.Equal(t, tc.want, strings.Join(citations[0].UnmatchedNumbers, "|"), tc.answer)
	}
	// All rows are there, so the prompt gives no numbers.
	excerpts[1].Chunk.TableRows.Last = 1137
	_, citations := VerifyCitations("The file has 1137 of 1137 rows [1].", excerpts)
	require.Equal(t, []string{"1137"}, citations[0].UnmatchedNumbers)
	// Only cells of a row are missing, so the prompt gives one number.
	parts := []domain.ScoredChunk{tableExcerpt("prices", 0, 1, 4, 9), tableExcerpt("prices", 1, 5, 5, 9), tableExcerpt("prices", 3, 6, 9, 9)}
	require.Contains(t, partialTableStatement(parts, nil), "only a part of the 9 rows")
	_, citations = VerifyCitations("There are 9 pieces for 9 euros [1].", parts)
	require.Equal(t, []string{"9"}, citations[0].UnmatchedNumbers)
	// With one file the prompt does not name the excerpts.
	_, citations = VerifyCitations("Excerpts 1 and 2 show only 60 of the 1137 rows [1].", []domain.ScoredChunk{tableExcerpt("prices", 0, 1, 47, 1137), tableExcerpt("prices", 1, 48, 60, 1137)})
	require.Equal(t, []string{"2"}, citations[0].UnmatchedNumbers)
	// A cut excerpt counts its lines, as in the prompt.
	require.Nil(t, verifyCitationMarkers("Only 48 of the 1137 rows are shown [1].", excerpts, []bool{false, true, false}, nil)[0].UnmatchedNumbers)
}
