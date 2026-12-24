package ocr

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/testutil/rulestest"
	"github.com/aws/aws-sdk-go-v2/service/textract"
	"github.com/aws/aws-sdk-go-v2/service/textract/types"
	"github.com/stretchr/testify/require"
)

// TestChangedDetectedTextNeedsANewRulesVersion covers the part of the PDF rules that
// turns detection and analysis responses into text and sections.
func TestChangedDetectedTextNeedsANewRulesVersion(t *testing.T) {
	outputs := make(map[string]rulestest.Result)
	for _, fixture := range append(goldenLayoutFixtures(), heldoutLayoutFixtures()...) {
		results, err := decodeBlocks(t, int(fixture.pages), fixture.blocks)
		require.NoError(t, err, fixture.name)
		var texts []string
		var sections []domain.LayoutSection
		for _, number := range slices.Sorted(maps.Keys(results.Pages)) {
			texts = append(texts, results.Pages[number].Text)
			sections = append(sections, results.Pages[number].Sections...)
		}
		outputs[fixture.slice+"/"+fixture.name] = rulestest.Output(t, extractor.FileTypePDF, strings.Join(texts, "\n\n"), sections)
	}
	synctest.Test(t, func(t *testing.T) {
		c := &Client{bucket: "synthetic-bucket", timeout: time.Minute, api: fakeTextract{get: func(context.Context, *textract.GetDocumentTextDetectionInput) (*textract.GetDocumentTextDetectionOutput, error) {
			return &textract.GetDocumentTextDetectionOutput{JobStatus: types.JobStatusSucceeded, DocumentMetadata: &types.DocumentMetadata{Pages: new(int32(2))}, Blocks: []types.Block{
				line(2, .1, 0, "Second page of the scan"), line(1, .8, 0, "Last line"), line(1, .1, .5, "right"), line(1, .1, 0, "First line"),
			}}, nil
		}}}
		text, err := c.Extract(t.Context(), "synthetic-object")
		require.NoError(t, err)
		outputs["detected-lines"] = rulestest.Output(t, extractor.FileTypePDF, text, nil)
		detected, err := c.ExtractPages(t.Context(), "synthetic-object", domain.MixedPDFProfile, "synthetic-window", 2, func(context.Context) error { return nil })
		require.NoError(t, err)
		outputs["detected-lines/by-page"] = rulestest.Result{Text: detected.Pages[1].Text + "\x00" + detected.Pages[2].Text}
	})
	rulestest.Check(t, extractor.FileTypePDF, outputs)
}
