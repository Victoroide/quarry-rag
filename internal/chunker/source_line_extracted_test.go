package chunker_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"testing"
	"unicode/utf16"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestChunkLineBoundariesExtractedSources(t *testing.T) {
	c := chunker.NewChunker(512, 64)
	const raw = "Page 3\r\nOf 48 pallet positions marked, six remained empty."
	var native struct {
		Text string `json:"text"`
	}
	require.NoError(t, json.Unmarshal([]byte(`{"text":"Page 3\r\nOf 48 pallet positions marked, six remained empty."}`), &native))
	inputs := []string{native.Text}
	wide := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune(raw)) {
		wide = binary.LittleEndian.AppendUint16(wide, unit)
	}
	for _, upload := range [][]byte{[]byte(raw), wide} {
		ex := extractor.New(extractor.FileTypeText)
		body, err := ex.Extract(t.Context(), bytes.NewReader(upload))
		require.NoError(t, err)
		inputs = append(inputs, body)
	}
	for _, body := range inputs {
		chunker.AssertChunkBoundaryParity(t, c, body, nil)
		chunks, err := c.ChunkForEmbeddingWithLineBoundaries(t.Context(), "id", body, nil)
		require.NoError(t, err)
		require.Len(t, chunks, 1)
		require.Equal(t, []domain.SourceLineBoundary{{Offset: 6, Kind: domain.SourceLineBreak}}, chunks[0].SourceLineBoundaries)
	}
	for _, body := range []string{"Page 3 Of 48", "docu-\nment"} {
		chunks, err := c.ChunkForEmbeddingWithLineBoundaries(t.Context(), "id", body, nil)
		require.NoError(t, err)
		require.Empty(t, chunks[0].SourceLineBoundaries)
	}
	pdf, err := os.ReadFile("../../test/integration/testdata/mixed-scans.pdf")
	require.NoError(t, err)
	ex := extractor.New(extractor.FileTypePDF)
	text, err := ex.Extract(t.Context(), bytes.NewReader(pdf))
	require.NoError(t, err)
	chunker.AssertChunkBoundaryParity(t, c, text, nil)
	const first = `BT /F1 12 Tf (First page) Tj ET`
	const second = `BT /F1 12 Tf (Second page) Tj ET`
	text, err = ex.Extract(t.Context(), bytes.NewReader(testutil.PDFWithPageStreams(first, second)))
	require.NoError(t, err)
	chunker.AssertChunkBoundaryParity(t, c, text, nil)
	pages, err := c.ChunkForEmbeddingWithLineBoundaries(t.Context(), "id", text, nil)
	require.NoError(t, err)
	require.Len(t, pages, 1)
	require.Equal(t, "First page\n\nSecond page", pages[0].Text)
	require.Equal(t, []domain.SourceLineBoundary{{Offset: 10, Kind: domain.SourceParagraphBreak}}, pages[0].SourceLineBoundaries)
}
