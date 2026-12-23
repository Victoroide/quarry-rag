package unit

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
	"github.com/stretchr/testify/require"
)

// The degree of a root in the text of a Word file is not a citation marker.
func TestCitationsLeaveRootsOfWordFilesUnchanged(t *testing.T) {
	equation := `<m:oMath><m:rad><m:deg><m:r><m:t>3</m:t></m:r></m:deg><m:e><m:r><m:t>27</m:t></m:r></m:e></m:rad></m:oMath>`
	body := `<w:p><w:r><w:t xml:space="preserve">The value </w:t></w:r>` + equation + `<w:r><w:t xml:space="preserve"> is a number</w:t></w:r></w:p>`
	document := strings.Replace(docxtest.Document(wordprocessingml.Word, wordprocessingml.OfficeRelationships, body), " ", ` xmlns:m="`+wordprocessingml.Math+`" `, 1)
	data := docxtest.Package(t, map[string]string{
		"_rels/.rels":       docxtest.Relationships(docxtest.Relationship(wordprocessingml.OfficeRelationships, "officeDocument", "r1", "word/document.xml")),
		"word/document.xml": document,
	})
	text, err := extractor.New(extractor.FileTypeDOCX).Extract(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, "The value √_3 27 is a number", text)
	excerpt := domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: "document", Text: text}}
	for _, count := range []int{1, 5} {
		excerpts := make([]domain.ScoredChunk, count)
		for i := range excerpts {
			excerpts[i] = excerpt
		}
		answer, citations := pipeline.VerifyCitations(text+" [1].", excerpts)
		require.Equal(t, text+" [1].", answer)
		require.Len(t, citations, 1)
		require.Equal(t, 1, citations[0].Excerpt)
		require.Empty(t, citations[0].UnmatchedNumbers)
	}
}
