package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxTextBytes is far above the text that the service keeps for one document.
const maxTextBytes = 16 << 20

// DocumentText is the stored text of a completed document.
type DocumentText struct {
	Text string
	// SHA256 is the digest of Text in lowercase hexadecimal digits.
	SHA256 string
	// Incarnation names the lifetime of the document that the text belongs to.
	Incarnation string
}

// DocumentText retrieves the whole stored text of a completed document. The
// service refuses with 403 unless its operator set DOCUMENT_TEXT_DOWNLOAD, with
// 400 in grants mode, and with 404 for a document that is unknown, not completed
// or being deleted. Text that does not match the digest of the answer is an error.
func (c *Client) DocumentText(ctx context.Context, id string) (*DocumentText, error) {
	if err := requireDocumentID(id); err != nil {
		return nil, err
	}
	req, credentials, err := c.newRequest(ctx, http.MethodGet, "/documents/"+url.PathEscape(id)+"/text", nil, "", "text/plain, application/json")
	if err != nil {
		return nil, err
	}
	resp, err := c.perform(req, credentials)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp, credentials)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTextBytes+1))
	if err != nil {
		return nil, newResponseError(resp, credentials, fmt.Errorf("read document text: %w", credentials.safeError(err)))
	}
	if len(data) > maxTextBytes {
		return nil, newResponseError(resp, credentials, errors.New("document text is too large"))
	}
	incarnation, err := canonicalIncarnation(resp.Header.Get(incarnationHeader))
	if err != nil {
		return nil, newResponseError(resp, credentials, errors.New("response names no document incarnation"))
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	// A proxy that compresses can mark the tag as weak or append to it.
	if !strings.HasPrefix(strings.TrimPrefix(resp.Header.Get("ETag"), "W/"), `"`+digest) {
		return nil, newResponseError(resp, credentials, errors.New("document text does not match its digest"))
	}
	return &DocumentText{Text: string(data), SHA256: digest, Incarnation: incarnation}, nil
}
