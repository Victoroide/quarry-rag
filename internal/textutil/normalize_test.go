package textutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNormalizationPreservesSuperscriptsAndFractions(t *testing.T) {
	const input = "Area 10² m², growth 15%¹, ½ cup, ① item"
	assert.Equal(t, input, NormalizeForIngest(input))
}

func TestNormalizationFoldsWidthAndLigatures(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"width", "ＡＢＣ１２３ ｶﾀｶﾅ ﬁle", "ABC123 カタカナ file"},
		{"ligatures", "ﬀ ﬁ ﬂ ﬃ ﬄ ﬅ ﬆ", "ff fi fl ffi ffl st st"},
		{"spaces", "one\u00a0two\u2007three\u202ffour\u3000five", "one two three four five"},
		{"composition", "Cafe\u0301", "Café"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, NormalizeForIngest(tt.input))
		})
	}
}

func TestInvisibleFormatCharactersAreRemoved(t *testing.T) {
	const input = "left\U000e0001\U000e0069\U000e0067\U000e006e\U000e006f\U000e0072\U000e0065\U000e007f\u2066\u2069\u00ad\u200b\ufeffright"
	assert.Equal(t, "leftright", NormalizeForIngest(input))
	assert.Equal(t, "left right", NormalizeForIngest("left\x00\x0c\x1f\x7f\u0085\u009fright"))
}

func TestCarriageReturnParagraphsArePreserved(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"carriage returns", "First line.\rSoft wrap.\r\rSecond paragraph."},
		{"windows", "First line.\r\nSoft wrap.\r\n\r\nSecond paragraph."},
		{"unicode separators", "First line.\u2028Soft wrap.\u2029Second paragraph."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, "First line. Soft wrap.\n\nSecond paragraph.", NormalizeForIngest(tt.input))
		})
	}
	assert.Equal(t, "documents", NormalizeForIngest("docu-\rments"))
}

func TestSanitizeForPrompt(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"empty", "", ""},
		{"format characters", "left\U000e0001\U000e0069\U000e007f\u2066\u2069\u00ad\u200b\ufeffright", "leftright"},
		{"controls", "A\x00\x01\x08\tB\nC\rD\x1f\x7f\u0085\u009fE", "A\tB\nCDE"},
		{"preserve text", "  10² ½ ① Ａ ﬁ <p>\n\nsoft-\nwrap\t ", "  10² ½ ① Ａ ﬁ <p>\n\nsoft-\nwrap\t "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, SanitizeForPrompt(tt.input))
		})
	}
}

func TestTrailingHyphenKeepsStructure(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"table rows", "Item Rate\n\nDiscount -\n\nTax 5%", "Item Rate\n\nDiscount -\n\nTax 5%"},
		{"full-width hyphen in a cell", "Item Rate\n\nDiscount \uff0d\n\nTax 5%", "Item Rate\n\nDiscount -\n\nTax 5%"},
		{"year range", "The project runs 2024-\n2026", "The project runs 2024- 2026"},
		{"standard number", "ISO 9001-\n2015", "ISO 9001- 2015"},
		{"hyphen after a space", "Options -\n\nChapter 2 starts here.", "Options -\n\nChapter 2 starts here."},
		{"lower-case text after an empty cell", "Discount -\n\nnot applicable", "Discount -\n\nnot applicable"},
		{"digit before the hyphen", "Part 2-\nof 3", "Part 2- of 3"},
		{"markdown rule", "First part.\n---\n## Second part", "First part.\n\n## Second part"},
		{"front matter", "---\ntitle: Notes\n---\n\nBody text.", "title: Notes\n\nBody text."},
		{"upper-case continuation", "Berlin-\nMitte", "Berlin- Mitte"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, NormalizeForIngest(tt.input))
		})
	}
}

func TestDividedWordsAreStillJoined(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"line end", "docu-\nments", "documents"},
		{"indented continuation", "docu-\n   ments", "documents"},
		{"windows line end", "docu-\r\nments", "documents"},
		{"old mac line end", "docu-\rments", "documents"},
		{"paragraph break", "docu-\n\nments", "documents"},
		{"page break", "docu-\n\n\x0c\nments", "documents"},
		{"chain of divisions", "inter-\nna-\ntion-\nal", "international"},
		{"accented letter", "cafe\u0301-\nine", "caf\u00e9ine"},
		{"text after the word", "A docu-\nment, then more.", "A document, then more."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, NormalizeForIngest(tt.input))
		})
	}
}

func TestCompositionRunsAfterWidthFolding(t *testing.T) {
	assert.Equal(t, "\u30ac\u30d1", NormalizeForIngest("\uff76\uff9e\uff8a\uff9f"))
	assert.Equal(t, "\u30ac\u30d1", NormalizeForIngest("\u30ab\u3099\u30cf\u309a"))
}

func TestNormalizeCellKeepsWhatACellSays(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{" a\n\n b\tc ", "a b c"},
		{"---", "---"},
		{"****1234", "****1234"},
		{"word-\nwrap", "word- wrap"},
		{"１６,５０", "16,50"},
		{"e\u0301", "\u00e9"},
		{"\u00a01\u202f000\u200b", "1 000"},
		{"a\u2028b\x00", "a b"},
	} {
		assert.Equal(t, tt.want, NormalizeCell(tt.in), "%q", tt.in)
	}
}
