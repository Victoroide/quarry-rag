package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// existingPDFStore resolves every upload with an ID to a stored PDF.
type existingPDFStore struct {
	ocrAcceptStore
	resolved []domain.AcceptRequest
	existing domain.AcceptOutcome
}

func (s *existingPDFStore) AcceptExistingPDF(_ context.Context, req domain.AcceptRequest, _ bool) (domain.AcceptResult, error) {
	s.resolved = append(s.resolved, req)
	return domain.AcceptResult{DocumentID: req.Document.ID, Outcome: s.existing}, nil
}

func TestStoredPDFUploadTellsTheStoreAboutOCR(t *testing.T) {
	pages := WithMixedPDFOCR(func(context.Context, []byte) (domain.PDFPages, error) {
		t.Error("a stored PDF needs no page inspection")
		return nil, extractor.ErrExtractionFailed
	})
	noText := WithExtractor(func(context.Context, extractor.FileType, []byte) (string, error) { return "", extractor.ErrNoText })
	for _, tc := range []struct {
		name        string
		opts        []IngestOption
		unavailable bool
	}{
		{name: "OCR off", unavailable: true},
		{name: "whole-document OCR", opts: []IngestOption{WithOCR(true)}},
		{name: "page-aware OCR", opts: []IngestOption{WithOCR(true), pages}},
		{name: "page inspection", opts: []IngestOption{pages}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, answer := range []struct {
				outcome domain.AcceptOutcome
				status  int
				body    string
			}{
				{domain.AcceptDuplicate, http.StatusOK, `{"document_id":"ID","status":"already_ingested"}`},
				{domain.AcceptRequeued, http.StatusAccepted, `{"document_id":"ID","status":"processing"}`},
				{domain.AcceptOCRUnavailable, http.StatusServiceUnavailable, `{"error":"extraction","message":"document extraction is unavailable","code":"unavailable"}`},
			} {
				store := &existingPDFStore{existing: answer.outcome}
				objects := &ocrObjects{}
				id := uuid.NewString()
				rec := httptest.NewRecorder()
				IngestHandler(nil, store, objects, 1<<20, append([]IngestOption{noText}, tc.opts...)...)(rec,
					ownedUploadFile(t, false, "scan.pdf", []byte("%PDF-1.4\nscan"), uploadPart{"document_id", id}))
				require.Equal(t, answer.status, rec.Code, rec.Body.String())
				require.JSONEq(t, strings.ReplaceAll(answer.body, "ID", id), rec.Body.String())
				require.Len(t, store.resolved, 1)
				require.Equal(t, tc.unavailable, store.resolved[0].OCRUnavailable)
				require.Empty(t, store.accepted)
				require.Empty(t, objects.data)
			}
		})
	}
}

func TestOwnedPDFAnswersWithoutOCR(t *testing.T) {
	existing := uuid.NewString()
	upload := func(t *testing.T, text string, extractErr error) (*ownedHarness, *httptest.ResponseRecorder) {
		t.Helper()
		h := newOwnedHarness(t, WithExtractor(func(context.Context, extractor.FileType, []byte) (string, error) { return text, extractErr }))
		h.store.targets[existing] = domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: uuid.NewString()}
		h.store.result = domain.AcceptConflict
		rec := h.serve(ownedUploadFile(t, false, "scan.pdf", []byte("%PDF-1.4\nscan"), uploadPart{"document_id", existing}))
		return h, rec
	}

	h, rec := upload(t, "", extractor.ErrNoText)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"error":"extraction","message":"document contains no readable text","code":"no_text"}`, rec.Body.String())
	require.Empty(t, h.store.accepted)

	h, rec = upload(t, "Readable text of the upload", nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Len(t, h.store.accepted, 1)
	require.False(t, h.store.accepted[0].OCRUnavailable)
	require.Empty(t, h.objects.uploads)
}
