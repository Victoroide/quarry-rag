package extractor

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPDFInlineImagesAreBlankedInTextOnlyContent(t *testing.T) {
	const binary = "\x80\x81\x82\x83\x84\x85\x86\x87\x88\x89\x8a\x8b\x8c\x8d\x8e\x8f"
	// Odd parts are inline images that become spaces; even parts stay.
	for _, tc := range []struct {
		name  string
		parts []string
	}{
		{"image between text", []string{"(a) Tj ", "BI /W 1 ID x EI", " (b) Tj"}},
		{"end marker at the end", []string{"", "BI /W 1 ID x EI"}},
		{"empty image data", []string{"", "BI ID EI", " Q"}},
		{"end marker before binary data", []string{"", "BI ID \n EI " + binary + "\nEI", " Q"}},
		{"end marker without white space before it", []string{"", "BI ID xEI\nEI", " Q"}},
		{"end marker followed by more letters", []string{"", "BI ID x EIX\nEI", " Q"}},
		{"keyword inside a string", []string{"(BI ID x EI) Tj"}},
		{"keyword inside a hex string", []string{"<4249> Tj ", "BI ID x EI"}},
		{"keyword as a name", []string{"/BI gs /EI Do"}},
		{"keyword inside a comment", []string{"% BI ID\n(a) Tj"}},
		{"keyword inside a longer word", []string{"xBI ID x EI"}},
		{"dictionary with a string and an array", []string{"", "BI /D [1 0] /L (ID x EI) ID x EI", " Q"}},
		{"dictionary with nested parentheses", []string{"", `BI /L (a(\)ID)b) ID x EI`, " Q"}},
		{"dictionary with a nested dictionary", []string{"", "BI /DP << /K -1 >> ID x EI", " Q"}},
		{"no data marker", []string{"(a) Tj BI /W 1"}},
		{"no end marker", []string{"(a) Tj BI /W 1 ID " + binary}},
		{"two images", []string{"", "BI ID x EI", " (a) Tj ", "BI ID y EI"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want strings.Builder
			for i, part := range tc.parts {
				if i%2 == 1 {
					part = strings.Repeat(" ", len(part))
				}
				want.WriteString(part)
			}
			content := &pdfContent{}
			content.file.WriteString(pdfContentHead + strings.Join(tc.parts, ""))
			content.blankInlineImages()
			require.Equal(t, want.String(), string(content.data()))
		})
	}
}
