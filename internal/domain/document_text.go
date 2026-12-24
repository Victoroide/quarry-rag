package domain

import "context"

// DocumentText is the stored text of a completed document.
type DocumentText struct {
	Content string
	// Incarnation names the lifetime of the document that the text belongs to.
	Incarnation string
}

// DocumentTextReader reads the stored text of a document.
type DocumentTextReader interface {
	// ReadDocumentText reports false for a document that is unknown, not
	// completed or being deleted. State and text come from the same read.
	ReadDocumentText(ctx context.Context, id DocumentID) (text DocumentText, found bool, err error)
}
