package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// metadataObject is the metadata argument of an ingestion tool. It keeps each
// number as the text that was sent, because a 64-bit floating point value
// rounds an integer beyond 2^53 and a decimal with more than 17 digits.
type metadataObject map[string]any

// UnmarshalJSON decodes an object with its numbers as json.Number.
func (m *metadataObject) UnmarshalJSON(data []byte) error {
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
	Metadata   metadataObject `json:"metadata,omitempty" jsonschema:"Optional JSON object stored with the document."`
	DocType    string         `json:"doc_type,omitempty" jsonschema:"Optional document type label."`
	Collection string         `json:"collection,omitempty" jsonschema:"Optional collection label that scopes content deduplication. Omit or leave empty for the default collection."`
}

type fileInput struct {
	Path       string         `json:"path" jsonschema:"Absolute path of a .pdf, .docx, .doc, .txt, .md or .markdown file inside a configured root."`
	DocType    string         `json:"doc_type,omitempty" jsonschema:"Optional document type label."`
	DocumentID string         `json:"document_id,omitempty" jsonschema:"Optional document UUID. When omitted, the service applies its content deduplication policy, and a repeated call can store a second document. Outside grants mode, a new UUID that is kept for every attempt makes a repeated call safe. In grants mode, only the ID of your own document or of a reservation is accepted; any other gets 404 document not found."`
	Metadata   metadataObject `json:"metadata,omitempty" jsonschema:"Optional JSON object stored with the document."`
	Collection string         `json:"collection,omitempty" jsonschema:"Optional collection label that scopes content deduplication. Omit or leave empty for the default collection."`
}

func registerIngestTools(s *mcp.Server, api *client.Client, cfg config) {
	addAPITool(s, &mcp.Tool{Name: "quarry_ingest_text", Description: "Submit text for asynchronous ingestion", Annotations: ingestAnnotations()}, cfg.token, func(ctx context.Context, input textInput) (*client.IngestResponse, error) {
		response, err := api.Ingest(ctx, client.IngestRequest{DocumentID: input.DocumentID, Content: input.Content, Metadata: input.Metadata, DocType: input.DocType, Collection: input.Collection})
		return ingestionResult(response, err, input.DocumentID, repeatText)
	})
	if len(cfg.fileRoots) == 0 {
		return
	}
	addAPITool(s, &mcp.Tool{Name: "quarry_ingest_file", Description: "Submit a document file from an allowed directory for asynchronous ingestion", Annotations: ingestAnnotations()}, cfg.token, func(ctx context.Context, input fileInput) (*client.IngestResponse, error) {
		file, err := openUpload(input.Path, cfg.fileRoots)
		if err != nil {
			return nil, err
		}
		defer func() { _ = file.Close() }()
		response, err := api.IngestFile(ctx, client.FileUpload{Reader: file, Filename: filepath.Base(input.Path), DocType: input.DocType, DocumentID: input.DocumentID, Metadata: input.Metadata, Collection: input.Collection})
		return ingestionResult(response, err, input.DocumentID, repeatFile)
	})
}
