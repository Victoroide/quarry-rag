package pipeline

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVerifyCitations(t *testing.T) {
	for _, tc := range []struct {
		name, answer, cleaned string
		excerpts              []string
		numbers, offsets      []int
		overlaps              []float64
	}{
		{"valid", "Archive records persist [1].", "Archive records persist [1].", []string{"archive records persist"}, []int{1}, []int{24}, []float64{1}},
		{"range and rune offsets", "é [9] Archive [0,1,3] [2].", "é Archive [1] [2].", []string{"archive", "archive"}, []int{1, 2}, []int{10, 14}, []float64{1, 1}},
		{"lists and adjacent", "Archive records [1, 2][1].", "Archive records [1,2][1].", []string{"archive", "records"}, []int{1, 2, 1}, []int{16, 16, 21}, []float64{.5, .5, .5}},
		{"duplicate numbers", "Archive [1,1]", "Archive [1]", []string{"archive"}, []int{1}, []int{8}, []float64{1}},
		{"NFC and case", "CAFÉ cafe\u0301 records [1]", "CAFÉ cafe\u0301 records [1]", []string{"cafe\u0301"}, []int{1}, []int{19}, []float64{.5}},
		{"digits and short words", "a an v2 7 cat [1]", "a an v2 7 cat [1]", []string{"v2 cat"}, []int{1}, []int{14}, []float64{.67}},
		{"verification threshold", "one two three four five six seven eight nine ten [1]", "one two three four five six seven eight nine ten [1]", []string{"one two three"}, []int{1}, []int{49}, []float64{.3}},
		{"below verification threshold", "one two three four five six seven [1]", "one two three four five six seven [1]", []string{"one two"}, []int{1}, []int{34}, []float64{.29}},
		{"dense bigrams", "档案记录 [1]", "档案记录 [1]", []string{"档案保存"}, []int{1}, []int{5}, []float64{.33}},
		{"cross language", "Archive records [1]", "Archive records [1]", []string{"档案记录"}, []int{1}, []int{16}, []float64{0}},
		{"empty sentence", ". [1]", ". [1]", []string{"archive"}, []int{1}, []int{2}, []float64{0}},
		{"next sentence", "Archive records [1]. Unrelated words [2].", "Archive records [1]. Unrelated words [2].", []string{"archive records", "archive records"}, []int{1, 2}, []int{16, 37}, []float64{1, 0}},
		{"combining marks", "दस्तावेज़ सुरक्षित [1]", "दस्तावेज़ सुरक्षित [1]", []string{"दस्तावेज़"}, []int{1}, []int{19}, []float64{.5}},
		{"full-width digits in the excerpt", "第1条によれば、金額は123,456円、期限は30日です。[1]", "第1条によれば、金額は123,456円、期限は30日です。[1]", []string{"第１条　金額は１２３，４５６円であり、支払期限は３０日とする。"}, []int{1}, []int{29}, []float64{.57}},
		{"full-width digits in the answer", "ＶＥＲＳＩＯＮ １２ [1]", "ＶＥＲＳＩＯＮ １２ [1]", []string{"version 12"}, []int{1}, []int{11}, []float64{1}},
		{"half-width kana", "ﾊﾞｯｸﾞ [1]", "ﾊﾞｯｸﾞ [1]", []string{"バッグ"}, []int{1}, []int{6}, []float64{1}},
		{"prolonged sound mark", "コーヒーサーバー [1]", "コーヒーサーバー [1]", []string{"コーヒー"}, []int{1}, []int{9}, []float64{.43}},
		{"format characters", "کتاب\u200cها [1]", "کتاب\u200cها [1]", []string{"کتابها"}, []int{1}, []int{8}, []float64{1}},
		{"line boundary", "Unrelated words\nArchive [1]", "Unrelated words\nArchive [1]", []string{"archive"}, []int{1}, []int{24}, []float64{1}},
		{"full width boundary", "不相关。档案 [1]", "不相关。档案 [1]", []string{"档案"}, []int{1}, []int{7}, []float64{1}},
		{"punctuation boundary", "Unrelated! Archive? Records [1]", "Unrelated! Archive? Records [1]", []string{"records"}, []int{1}, []int{28}, []float64{1}},
		{"no markers", "Archive [1000] [x]", "Archive [1000] [x]", nil, nil, nil, nil},
		{"no excerpts", "Archive [1] [2]", "Archive", nil, nil, nil, nil},
		{"remove one space", "Archive  [9]", "Archive ", nil, nil, nil, nil},
		{"new marker after removal", "Archive [[99]1]", "Archive [1]", []string{"archive"}, []int{1}, []int{8}, []float64{1}},
		{"nested removals", "Archive [9[99]9]", "Archive", []string{"archive"}, nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			excerpts := make([]domain.ScoredChunk, len(tc.excerpts))
			for i, text := range tc.excerpts {
				excerpts[i].Chunk = domain.Chunk{DocumentID: domain.DocumentID("source"), Index: i + 4, Text: text}
			}
			cleaned, citations := VerifyCitations(tc.answer, excerpts)
			require.Equal(t, tc.cleaned, cleaned)
			require.NotNil(t, citations)
			require.Len(t, citations, len(tc.numbers))
			for i, citation := range citations {
				require.Equal(t, tc.numbers[i], citation.Excerpt)
				require.Equal(t, domain.DocumentID("source"), citation.DocumentID)
				require.Equal(t, tc.numbers[i]+3, citation.ChunkIndex)
				require.Equal(t, tc.offsets[i], citation.Offset)
				require.Equal(t, tc.overlaps[i], citation.Overlap)
				require.Equal(t, tc.overlaps[i] >= .3, citation.Verified)
			}
			again, second := VerifyCitations(cleaned, excerpts)
			require.Equal(t, cleaned, again)
			require.Equal(t, citations, second)
		})
	}
}

func TestVerifyCitationsDenseScripts(t *testing.T) {
	for _, text := range []string{"档案记", "あいう", "アイウ", "가나다", "กขค", "ກຂຄ", "កខគ", "ကခဂ", "ཀཁག"} {
		t.Run(text, func(t *testing.T) {
			excerpt := string([]rune(text)[:2])
			_, citations := VerifyCitations(text+" [1]", []domain.ScoredChunk{{Chunk: domain.Chunk{Text: excerpt}}})
			require.Len(t, citations, 1)
			require.Equal(t, .5, citations[0].Overlap)
			require.True(t, citations[0].Verified)
		})
	}
}

func TestVerifyCitationsComparesWholeSentence(t *testing.T) {
	for _, tc := range []struct {
		name, excerpt, answer string
		overlap               float64
	}{
		{"decimal", "The maximum dose is 4.7.", "The minimum age is 9.7 [1].", .4},
		{"thousands separators", "El importe es de 1.250.000 euros.", "El importe es de 9.250.000 euros [1].", .8},
		{"marker after the period", "The maximum dose is 4.7 mg.", "The maximum dose is 4.7 mg. [1]", 1},
		{"marker after the period and a wrong sentence", "The maximum dose is 4.7 mg.", "Dental care needs approval. [1]", 0},
		{"markers after the period", "The maximum dose is 4.7 mg.", "The maximum dose is 4.7 mg. [1] [1]", 1},
		{"marker after a quotation", "The sign says closed.", "“The sign says closed.” [1]", 1},
		{"marker after a Chinese full stop", "最大剂量是五毫克。", "最大剂量是五毫克。[1]", 1},
		{"version", "Install release 0.4.1 first.", "Remove every plugin before 0.4.1 [1].", .43},
		{"file name", "Edit config.yaml first.", "Nobody ever reads config.yaml [1].", .4},
		{"title", "Dr. Smith signed.", "Nobody ever met Dr. Smith [1].", .25},
		{"abbreviation", "The dose is 5 mg.", "Children never receive approx. 5 mg [1].", .2},
		{"Spanish abbreviation", "Consulte la pág. 12.", "Ningún anexo menciona la pág. 12 [1].", .4},
		{"digit after a longer capitalized word", "The office is in Madrid.", "The office is in Madrid. 30 cats sleep daily [1].", 0},
		{"digit after a short capitalized word", "The rule is new.", "The rule applies from Sept. 2024 [1].", .33},
		{"list number", "Rinse the filter.", "1. Open the lid.\n2. Rinse the filter [1].", 1},
		{"list number on one line", "Rinse the filter.", "1. Open the lid. 2. Rinse the filter [1].", 1},
		{"marker after a list number", "Rinse the filter.", "Rinse the filter. 2. [1] Dry the lid.", 0},
		{"sentence that ends with a number", "The dose is 5 mg.", "Nobody used it in 2019. The dose is 5 mg [1].", 1},
		{"next sentence without a space", "Archive records persist.", "Unrelated words [1].Archive records persist [1].", 1},
		{"danda", "रेल शुक्रवार को चलती है।", "पहली बात गलत है। रेल शुक्रवार को चलती है [1]।", 1},
		{"marker on its own line", "The maximum dose is 4.7 mg.", "The maximum dose is 4.7 mg.\n[1]", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			excerpts := []domain.ScoredChunk{{Chunk: domain.Chunk{Text: tc.excerpt}}}
			_, citations := VerifyCitations(tc.answer, excerpts)
			require.Equal(t, citations, VerifyStreamCitations(tc.answer, excerpts))
			require.NotEmpty(t, citations)
			last := citations[len(citations)-1]
			require.Equal(t, tc.overlap, last.Overlap)
			require.Equal(t, tc.overlap >= .3, last.Verified)
		})
	}
}

// The stored text of a workbook has numbers without separators and days as 2024-03-01.
func TestTheOverlapKnowsOtherFormsOfANumberOrDay(t *testing.T) {
	for _, tc := range []struct {
		excerpt, answer string
		overlap         float64
		unmatched       []string
	}{
		{"City: Berlin | Total: 1234567", "The total for Berlin is 1234567 EUR [1].", .5, nil},
		{"City: Berlin | Total: 1234567", "The total for Berlin is 1,234,567 EUR [1].", .5, nil},
		{"City: Berlin | Total: 1234567", "The total for Berlin is 1.234.567 EUR [1].", .5, nil},
		{"City: Berlin | Total: 1234567.5", "The total for Berlin is 1 234 567,50 EUR [1].", .57, nil},
		{"City: Berlin | Total: 1,234,567", "The total for Berlin is 1234567 EUR [1].", .5, nil},
		{"Fee: 1234", "It is 1,234 [1].", 1, nil},
		{"Fee: 1234", "It is 1.234 [1].", 1, nil},
		{"Fee: 1,234", "It is 1234 [1].", 1, nil},
		// A workbook stores a decimal like this.
		{"Fee: 1.234", "It is 1234 [1].", 0, nil},
		// The groups of a number count no more than the stored number.
		{"City: Berlin | Total: 1234567", "The fee for Madrid is 1234567 [1].", .2, nil},
		{"City: Berlin | Total: 1234567", "The fee for Madrid is 1,234,567 [1].", .2, nil},
		// The excerpt has both forms, and the better overlap stays.
		{"Fee: 1,234 or 1234", "The fee here is 1,234 [1].", .6, nil},
		{"Ｆｅｅ： １２３４", "It is １，２３４ [1].", 1, nil},
		// No group of three digits.
		{"Fee: 1.23", "It is 1,23 [1].", 1, nil},
		{"Fee: 123", "It is 1,23 [1].", 0, []string{"1,23"}},
		{"Fee: 123", "It is 1.2.3 [1].", 0, []string{"1.2.3"}},
		{"Fee: 1234567", "It is 12,34,567 [1].", 0, nil},
		{"Code: B1234", "It is 1,234 [1].", 0, nil},
		{"Fee: 1234.56", "It is 1,234 [1].", 0, []string{"1,234"}},
		// Days with one meaning.
		{"End: 2024-03-01", "It ends March 1, 2024 [1].", .75, nil},
		{"End: 2024-03-01", "It ends 01.03.2024 [1].", .75, nil},
		{"End: March 1, 2024", "It ends 2024-03-01 [1].", .75, nil},
		{"End: 2024-03-01", "It ends 3/1/2024 [1].", .25, nil},
		// A wrong number gains nothing by a right one, and neither does a wrong day.
		{"City: Berlin | Total: 1234567", "Berlin had 9 of 1,234,567 [1].", .17, []string{"9"}},
		{"End: 2024-03-01", "It ends March 2, 2024 [1].", .25, []string{"2"}},
		{"City: Berlin | Total: 1234567", "The total for Berlin is 1,234,568 EUR [1].", .25, []string{"1,234,568"}},
	} {
		excerpts := []domain.ScoredChunk{{Chunk: domain.Chunk{Text: tc.excerpt}}}
		_, citations := VerifyCitations(tc.answer, excerpts)
		require.Len(t, citations, 1, tc.answer)
		require.Equal(t, citations, VerifyStreamCitations(tc.answer, excerpts))
		assert.InDelta(t, tc.overlap, citations[0].Overlap, .001, "%s | %s", tc.excerpt, tc.answer)
		assert.Equal(t, tc.overlap >= .3, citations[0].Verified, tc.answer)
		assert.Equal(t, tc.unmatched, citations[0].UnmatchedNumbers, tc.answer)
	}
}

// Every citation of a run gets the higher overlap, also one that repeats an excerpt, and each
// run of a sentence is judged alone.
func TestTheOverlapOfOtherFormsHoldsForARun(t *testing.T) {
	excerpts := []domain.ScoredChunk{{Chunk: domain.Chunk{Text: "Oslo: 1234567"}}, {Chunk: domain.Chunk{Text: "Rome: 7654321"}}}
	_, citations := VerifyCitations("Oslo 1,234,567 [1][1] and Rome 9,654,321 [2].", excerpts)
	require.Len(t, citations, 3)
	assert.InDelta(t, 1, citations[0].Overlap, .001)
	assert.InDelta(t, 1, citations[1].Overlap, .001)
	assert.False(t, citations[2].Verified)
	assert.Equal(t, []string{"9,654,321"}, citations[2].UnmatchedNumbers)
}
