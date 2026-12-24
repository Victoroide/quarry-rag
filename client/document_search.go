package client

import (
	"context"
	"encoding/json"
	"net/http"
)

// DocumentSearch selects completed documents by their stored metadata. Conditions
// holds 1 to 8 conditions, and a document has to satisfy all of them. An empty
// Collection or DocType selects every one. The service checks the search and
// refuses a wrong one with a validation error.
type DocumentSearch struct {
	Conditions []MetadataCondition
	Collection string
	DocType    string
	// Limit is the largest number of documents of the page, up to 100. Zero uses 100.
	Limit int
	// CountOnly asks for the numbers without a page, and Limit is not used.
	CountOnly bool
	// After continues the search behind this document ID, taken from NextAfter.
	After string
	// IncludeMetadata requests stored caller metadata. A page then also ends once its
	// metadata reaches 8 MiB; follow NextAfter until it is nil.
	IncludeMetadata bool
}

// MarshalJSON writes the request body of POST /documents/search.
func (s DocumentSearch) MarshalJSON() ([]byte, error) {
	var limit *int
	if s.CountOnly {
		limit = new(0)
	} else if s.Limit != 0 {
		limit = &s.Limit
	}
	conditions := s.Conditions
	if conditions == nil {
		conditions = []MetadataCondition{}
	}
	return json.Marshal(struct {
		FilterMetadata  []MetadataCondition `json:"filter_metadata"`
		Collection      string              `json:"collection,omitempty"`
		FilterDocType   string              `json:"filter_doc_type,omitempty"`
		Limit           *int                `json:"limit,omitempty"`
		After           string              `json:"after,omitempty"`
		IncludeMetadata bool                `json:"include_metadata,omitempty"`
	}{conditions, s.Collection, s.DocType, limit, s.After, s.IncludeMetadata})
}

// FoundDocuments is one page of a document search in ascending ID order, with the
// numbers of the whole search. All of it describes one state of the store, so the
// numbers can differ between two pages while documents change.
type FoundDocuments struct {
	Documents []DocumentSummary `json:"documents"`
	Count     int               `json:"count"`
	// Total is the exact number of completed documents that match.
	Total int `json:"total"`
	// NotCompleted is the number of documents that match but are still processed or
	// have failed. They are neither listed nor part of Total.
	NotCompleted int `json:"not_completed"`
	// Missing has one entry for each key of the conditions.
	Missing   []MissingMetadata `json:"missing"`
	NextAfter *string           `json:"next_after"`
}

// MissingMetadata is the number of completed documents of the collection and type
// that a condition on Key can never select: they have no such field, or only a
// value of another type, such as a number stored as text.
type MissingMetadata struct {
	Key       string `json:"key"`
	Documents int    `json:"documents"`
}

// FindDocuments finds and counts documents by their stored metadata, without a
// model. It changes nothing, so it can be sent again. Follow NextAfter until it is
// nil: a document that matches during the whole time is then returned exactly
// once, whatever happens to others. The service reads the metadata of every document
// of the collection and type for each page. In grants mode it refuses the request.
func (c *Client) FindDocuments(ctx context.Context, search DocumentSearch) (*FoundDocuments, error) {
	var response FoundDocuments
	if err := c.request(ctx, http.MethodPost, "/documents/search", search, &response, c.exactNumbers); err != nil {
		return nil, err
	}
	return &response, nil
}
