package mcptools

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MetadataObject is the metadata argument of an ingestion tool. It keeps each
// number as the text that was sent, because a 64-bit floating point value
// rounds an integer beyond 2^53 and a decimal with more than 17 digits.
type MetadataObject map[string]any

// UnmarshalJSON decodes an object with its numbers as json.Number.
func (m *MetadataObject) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		return err
	}
	*m = object
	return nil
}

type textInput struct {
	DocumentID string         `json:"document_id,omitempty" jsonschema:"Optional document UUID. When omitted, the service applies its content deduplication policy, and a repeated call can store a second document. Outside grants mode, a new UUID that is kept for every attempt makes a repeated call safe. In grants mode, only the ID of your own document or of a reservation is accepted; any other gets 404 document not found."`
	Content    string         `json:"content" jsonschema:"Text to ingest."`
	Metadata   MetadataObject `json:"metadata,omitempty" jsonschema:"Optional JSON object stored with the document."`
	DocType    string         `json:"doc_type,omitempty" jsonschema:"Optional document type label."`
	Collection string         `json:"collection,omitempty" jsonschema:"Optional collection label that scopes content deduplication. Omit or leave empty for the default collection."`
}

func registerIngestTextTool(s *mcp.Server, api *client.Client, token string) {
	AddTool(s, &mcp.Tool{Name: "quarry_ingest_text", Description: "Submit text for asynchronous ingestion", Annotations: IngestAnnotations()}, token, func(ctx context.Context, input textInput) (*client.IngestResponse, error) {
		response, err := api.Ingest(ctx, client.IngestRequest{DocumentID: input.DocumentID, Content: input.Content, Metadata: input.Metadata, DocType: input.DocType, Collection: input.Collection})
		return IngestionResult(response, err, input.DocumentID, repeatText)
	})
}
