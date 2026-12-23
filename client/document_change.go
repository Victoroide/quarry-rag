package client

import (
	"context"
	"net/http"
	"net/url"
)

// DocumentChangeRequest names the metadata fields of a stored document to write
// and to remove. SetMetadata replaces each field it names as a whole, also when
// the field holds an object or a list, and a nil value is stored as null. A
// number keeps its digits when it is a json.Number. RemoveMetadata names fields
// to remove; a name that is not stored has no effect. Every other field stays.
// The service refuses a request that names neither, names doc_type or
// source_file, which it writes itself, or names a field in both.
type DocumentChangeRequest struct {
	SetMetadata    map[string]any `json:"set_metadata,omitzero"`
	RemoveMetadata []string       `json:"remove_metadata,omitempty"`

	// Incarnation is optional. When it is set, it must be one canonical UUID, as
	// GetDocumentWithIncarnation returns it, and the service refuses the change
	// with 412 when another document is stored under the ID. It does not protect
	// against another change of the same document, which keeps its incarnation. It
	// is sent in the header X-Document-Incarnation and not in the body.
	Incarnation string `json:"-"`
}

// DocumentChangeResponse holds the metadata that the document has after the
// change, with its incarnation. Metadata has the numbers of
// DocumentSummary.Metadata: float64, or json.Number when the client was built
// with WithExactMetadataNumbers.
type DocumentChangeResponse struct {
	DocumentID  string         `json:"document_id"`
	Incarnation string         `json:"incarnation"`
	Metadata    map[string]any `json:"metadata"`
}

// UpdateDocument changes the metadata of a stored document without sending its
// content again, and returns the metadata that is stored afterwards. Changes to
// different fields never lose each other, and for one field the last change
// wins. The text, the chunks, the vectors, the incarnation and the update time
// of the document stay as they are.
//
// A change that is already stored writes nothing and succeeds, so a caller can
// send the same request again after a lost answer. If another caller wrote to one
// of the same fields in between, the repeated request overwrites that value. The
// client never repeats a request itself. It refuses an empty ID and an
// incarnation that is not one canonical UUID before it sends anything. A service
// from before this change answers 405, and a service in grants mode answers 400;
// both reach the caller as an *APIError. Changed fields apply to a filtered
// query at once.
func (c *Client) UpdateDocument(ctx context.Context, id string, change DocumentChangeRequest) (*DocumentChangeResponse, error) {
	if err := requireDocumentID(id); err != nil {
		return nil, err
	}
	var options []RequestOption
	if change.Incarnation != "" {
		canonical, err := canonicalIncarnation(change.Incarnation)
		if err != nil {
			return nil, err
		}
		options = append(options, func(req *http.Request) { req.Header.Set(incarnationHeader, canonical) })
	}
	var response DocumentChangeResponse
	if err := c.request(ctx, http.MethodPatch, "/documents/"+url.PathEscape(id), change, &response, c.exactNumbers, options...); err != nil {
		return nil, err
	}
	return &response, nil
}
