package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
)

// IngestRequest is the JSON ingestion request, including its collection label.
type IngestRequest struct {
	DocumentID string         `json:"document_id,omitempty"`
	Content    string         `json:"content"`
	Metadata   map[string]any `json:"metadata,omitzero"`
	DocType    string         `json:"doc_type,omitempty"`
	Collection string         `json:"collection,omitempty"`
}

// IngestResponse reports the accepted identity and asynchronous processing status.
type IngestResponse struct {
	DocumentID string `json:"document_id"`
	Status     string `json:"status"`
	// Hidden is set for an Excel or OpenDocument workbook.
	Hidden *HiddenParts `json:"hidden,omitempty"`
	// Attachments is set for an e-mail message, and empty if it carries no file.
	Attachments []Attachment `json:"attachments,omitzero"`
}

// Attachment is a file that a message carries. The service has not read it: upload it as a document
// of its own. The sender chose its name, which can be empty and never holds a path, and its type.
type Attachment struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size int    `json:"size"`
}

// HiddenParts counts what a workbook hides. Its hidden sheets were left out of the text. The rows and
// columns that its visible sheets hide were read like all others.
type HiddenParts struct {
	Sheets  int `json:"sheets"`
	Rows    int `json:"rows"`
	Columns int `json:"columns"`
}

// FileUpload supplies an original file and its ingestion attributes, including collection.
// The service accepts PDF, DOCX, DOC, PPTX, XLSX, ODT and ODS files, text with the extensions txt, md and
// markdown, HTML pages with the extensions html and htm, tables with the extensions csv
// and tsv, and e-mail messages with the extension eml. With text recognition it also accepts pictures
// of pages with the extensions png, jpg, jpeg, tif and tiff. The name decides which
// extension the service checks, and the bytes are sent unchanged, so a page keeps the
// encoding that it declares. Reader is streamed and remains owned by the caller, who must close it when needed.
// IngestFile can return while Reader is still in use, for example after a
// cancellation: open the source again for a new attempt instead of rewinding it.
type FileUpload struct {
	Reader     io.Reader
	Filename   string
	DocType    string
	Collection string
	DocumentID string
	Metadata   map[string]any
	// Encoding names the encoding of plain text, Markdown, CSV and TSV files, "utf-8" or
	// "windows-1252". Empty means UTF-8, or UTF-16 with a byte order mark. An older service
	// ignores it and refuses a file that is not UTF-8.
	Encoding string
}

// Ingest submits text for asynchronous ingestion.
func (c *Client) Ingest(ctx context.Context, req IngestRequest) (*IngestResponse, error) {
	var response IngestResponse
	if err := c.jsonRequest(ctx, http.MethodPost, "/ingest", req, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// IngestFile streams a multipart upload without buffering the file.
func (c *Client) IngestFile(ctx context.Context, upload FileUpload) (*IngestResponse, error) {
	if upload.Reader == nil || upload.Filename == "" {
		return nil, errors.New("file reader and filename are required")
	}
	var metadata []byte
	if upload.Metadata != nil {
		var err error
		metadata, err = json.Marshal(upload.Metadata)
		if err != nil {
			return nil, err
		}
	}
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close() }()
	form := multipart.NewWriter(writer)
	req, credentials, err := c.newRequest(ctx, http.MethodPost, "/ingest", reader, form.FormDataContentType(), "application/json")
	if err != nil {
		_ = writer.Close()
		return nil, err
	}
	go func() {
		err := writeUpload(form, upload, metadata)
		if err == nil {
			err = form.Close()
		}
		_ = writer.CloseWithError(err)
	}()
	var response IngestResponse
	if err := c.doJSON(req, credentials, &response, false); err != nil {
		return nil, err
	}
	return &response, nil
}

func writeUpload(form *multipart.Writer, upload FileUpload, metadata []byte) error {
	// FormatMediaType keeps a line break in the name, which CreateFormFile replaces,
	// and other control characters, with which a service cannot read the header.
	header := textproto.MIMEHeader{"Content-Type": {"application/octet-stream"}}
	header.Set("Content-Disposition", multipart.FileContentDisposition("file", upload.Filename))
	if strings.ContainsFunc(upload.Filename, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
		header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": upload.Filename}))
	}
	part, err := form.CreatePart(header)
	if err != nil {
		return err
	}
	if _, err := io.Copy(part, upload.Reader); err != nil {
		return err
	}
	for _, field := range []struct{ name, value string }{{"doc_type", upload.DocType}, {"document_id", upload.DocumentID}, {"collection", upload.Collection}, {"metadata", string(metadata)}, {"encoding", upload.Encoding}} {
		if field.value != "" {
			if err := form.WriteField(field.name, field.value); err != nil {
				return err
			}
		}
	}
	return nil
}
