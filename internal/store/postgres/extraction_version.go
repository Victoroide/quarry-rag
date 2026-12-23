package postgres

import (
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
)

// extractionVersion returns the number of this process's rules for a stored file type.
func (c *Client) extractionVersion(fileType *string) int {
	var ft extractor.FileType
	if fileType != nil {
		ft = extractor.FileType(*fileType)
	}
	if c.rulesVersion != nil {
		return c.rulesVersion(ft)
	}
	return extractor.RulesVersion(ft)
}

// textExtractionVersion returns the number to store with a new document's text,
// or nil while the text still waits for OCR.
func (c *Client) textExtractionVersion(doc domain.Document) *int {
	if doc.Content == "" {
		return nil
	}
	return new(c.extractionVersion(doc.FileType))
}
