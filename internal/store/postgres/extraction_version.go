package postgres

import (
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
)

// extractionRules returns the numbers of this process's rules for a stored file type.
func (c *Client) extractionRules(fileType *string) extractor.Rules {
	var ft extractor.FileType
	if fileType != nil {
		ft = extractor.FileType(*fileType)
	}
	if c.rules != nil {
		return c.rules(ft)
	}
	return extractor.CurrentRules(ft)
}

// readingRules returns the numbers that a stored file is measured against. They are those of its
// type, or of the type that a file of its name has now.
func (c *Client) readingRules(fileType, fileName *string) extractor.Rules {
	if fileType != nil && fileName != nil {
		fileType = new(string(extractor.ReadAs(extractor.FileType(*fileType), *fileName)))
	}
	return c.extractionRules(fileType)
}

func (c *Client) readingVersion(fileType, fileName *string) int {
	return c.readingRules(fileType, fileName).Version
}

// knownType reports whether this release has rules for a stored file type.
func knownType(fileType *string) bool {
	return fileType == nil || extractor.KnownType(extractor.FileType(*fileType))
}

// hasReplacedLetters reports whether a stored text can hold letters that an earlier release could not read.
func hasReplacedLetters(fileType *string, text string) bool {
	return fileType != nil && extractor.HasReplacedLetters(extractor.FileType(*fileType), text)
}

// extractionVersion returns the current number for a stored file type.
func (c *Client) extractionVersion(fileType *string) int { return c.extractionRules(fileType).Version }

// belowVersion reports whether a stored number is missing or lower than another one.
func belowVersion(stored *int, number int) bool { return stored == nil || *stored < number }

// textExtractionVersion returns the number to store with a new document's text,
// or nil while the text still waits for OCR.
func (c *Client) textExtractionVersion(doc domain.Document) *int {
	if doc.Content == "" {
		return nil
	}
	return new(c.extractionVersion(doc.FileType))
}
