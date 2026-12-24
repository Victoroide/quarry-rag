package worker

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/ocr"
	"github.com/Victoroide/quarry-rag/internal/testutil/rulestest"
	"github.com/stretchr/testify/require"
)

// TestChangedPageMergeNeedsANewRulesVersion covers the part of the PDF rules that
// chooses between embedded and detected text and joins the pages.
func TestChangedPageMergeNeedsANewRulesVersion(t *testing.T) {
	pages := domain.PDFPages{
		{Number: 1, Evidence: domain.PDFEmbedded, Text: "Embedded text of the first page."},
		{Number: 2, Evidence: domain.PDFImage},
		{Number: 3, Evidence: domain.PDFBlank},
		{Number: 4, Evidence: domain.PDFEmbedded, Text: "Embedded text of the last page."},
	}
	detected, err := mergePDFPages(pages, ocr.PageResults{Pages: map[int]ocr.Page{
		1: {Present: true, Text: "Embedded text of the first page."},
		2: {Present: true, Text: "Detected text of a scan."},
		4: {Present: true, Text: "Embedded text of the last page.\nA stamp."},
	}})
	require.NoError(t, err)
	section := func(page int, text string) ocr.LayoutPage {
		return ocr.LayoutPage{Present: true, Text: text, Sections: []domain.LayoutSection{{Page: page, Text: text}}}
	}
	analyzed, sections, err := mergeLayoutPages(pages, ocr.LayoutResults{Pages: map[int]ocr.LayoutPage{
		1: section(1, "Analyzed text of the first page."),
		2: section(2, "Analyzed text of a scan."),
		4: section(4, "Analyzed text of the last page."),
	}})
	require.NoError(t, err)
	hindi, err := mergePDFPages(domain.PDFPages{{Number: 1, Evidence: domain.PDFImage}}, ocr.PageResults{Pages: map[int]ocr.Page{
		1: {Present: true, Text: strings.Repeat("यह एक वाक्य है और इसमें कुछ और शब्द भी हैं। ", 8)},
	}})
	require.NoError(t, err)
	rulestest.Check(t, extractor.FileTypePDF, map[string]rulestest.Result{
		"merged-sentences": rulestest.Output(t, extractor.FileTypePDF, hindi.Text, nil),
		"merged-detection": rulestest.Output(t, extractor.FileTypePDF, detected.Text, nil),
		"merged-layout":    rulestest.Output(t, extractor.FileTypePDF, analyzed.Text, sections),
	})
}
