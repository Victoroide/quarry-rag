package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/ocr"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// scanEvents records in which order an upload asks, keeps its file and is accepted.
type scanEvents struct {
	events  []string
	file    []byte
	tenant  string
	keepErr error
}

func (s *scanEvents) KeepScan(_ context.Context, tenant string, pages int, file []byte) (string, error) {
	s.events = append(s.events, fmt.Sprintf("keep %d pages", pages))
	s.file, s.tenant = file, tenant
	return "kept-file", s.keepErr
}

func (s *scanEvents) DropScan(_ context.Context, id string) error {
	s.events = append(s.events, "drop "+id)
	return nil
}

func (s *scanEvents) accept(req domain.AcceptRequest, admission, question domain.AcceptOutcome) domain.AcceptOutcome {
	switch {
	case req.Scan == nil:
		s.events = append(s.events, "accept")
		return admission
	case req.Scan.ID == "":
		s.events = append(s.events, "ask")
		return question
	}
	s.events = append(s.events, "accept "+req.Scan.ID)
	return admission
}

type scanAcceptStore struct {
	validationAcceptStore
	*scanEvents
	question, admission domain.AcceptOutcome
}

func (s *scanAcceptStore) AcceptDocument(ctx context.Context, req domain.AcceptRequest) (domain.AcceptResult, error) {
	_, err := s.validationAcceptStore.AcceptDocument(ctx, req)
	return domain.AcceptResult{DocumentID: req.Document.ID, Outcome: s.accept(req, s.admission, s.question)}, err
}

func (s *scanAcceptStore) CheckFingerprint(context.Context, string) (domain.DocumentID, bool, error) {
	s.events = append(s.events, "look up")
	return "", false, nil
}

// blankPDF is a PDF of empty pages, which the parser reports as a scan.
func blankPDF(pages int) []byte {
	var kids, objects bytes.Buffer
	for i := range pages {
		fmt.Fprintf(&kids, "%d 0 R ", i+3)
		fmt.Fprintf(&objects, "%d 0 obj\n<</Type/Page/Parent 2 0 R/MediaBox[0 0 595 842]>>\nendobj\n", i+3)
	}
	var body bytes.Buffer
	fmt.Fprintf(&body, "%%PDF-1.4\n1 0 obj\n<</Type/Catalog/Pages 2 0 R>>\nendobj\n2 0 obj\n<</Type/Pages/Count %d/Kids[%s]>>\nendobj\n%s", pages, kids.Bytes(), objects.Bytes())
	offsets := make([]int, pages+3)
	for i := 1; i < len(offsets); i++ {
		offsets[i] = bytes.Index(body.Bytes(), fmt.Appendf(nil, "\n%d 0 obj", i)) + 1
	}
	start := body.Len()
	fmt.Fprintf(&body, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&body, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&body, "trailer<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", len(offsets), start)
	return body.Bytes()
}

var scanLimits = domain.ScanLimits{Files: 5, Bytes: 1 << 20}

func realExtractor() IngestOption {
	return WithExtractor(func(ctx context.Context, ft extractor.FileType, data []byte) (string, error) {
		return extractor.New(ft).Extract(ctx, bytes.NewReader(data))
	})
}

func TestScanUploadKeepsTheFileOnlyWhenItIsNeeded(t *testing.T) {
	const needed = domain.AcceptNeedsSource
	for name, tc := range map[string]struct {
		pages               int
		question, admission domain.AcceptOutcome
		keepErr             error
		bucket              bool
		status              int
		code                string
		events              []string
	}{
		"accepted":               {pages: 3, question: needed, status: 202, events: []string{"ask", "keep 3 pages", "accept kept-file"}},
		"queued again":           {pages: 3, question: needed, admission: domain.AcceptRequeued, status: 202, events: []string{"ask", "keep 3 pages", "accept kept-file"}},
		"with a bucket":          {pages: 3, question: needed, bucket: true, status: 202, events: []string{"ask", "keep 3 pages", "accept kept-file"}},
		"known":                  {pages: 3, question: domain.AcceptInProgress, status: 202, events: []string{"ask"}},
		"queue full":             {pages: 3, question: domain.AcceptQueueFull, status: 503, code: "queue", events: []string{"ask"}},
		"frozen":                 {pages: 3, question: domain.AcceptFrozen, status: 503, code: "frozen", events: []string{"ask"}},
		"full at the admission":  {pages: 3, question: needed, admission: domain.AcceptQueueFull, status: 503, code: "queue", events: []string{"ask", "keep 3 pages", "accept kept-file", "drop kept-file"}},
		"store is away":          {pages: 3, question: needed, keepErr: errors.New("connection refused"), status: 503, code: "unavailable", events: []string{"ask", "keep 3 pages"}},
		"as many pages as fit":   {pages: 4, question: needed, status: 202, events: []string{"ask", "keep 4 pages", "accept kept-file"}},
		"one page too many":      {pages: 5, status: 422, code: "extraction"},
		"unknown number of page": {pages: 0, status: 422, code: "extraction"},
	} {
		t.Run(name, func(t *testing.T) {
			events := &scanEvents{keepErr: tc.keepErr}
			store := &scanAcceptStore{scanEvents: events, question: tc.question, admission: tc.admission}
			objects := &ocrObjects{}
			var bucket ObjectStore
			if tc.bucket {
				bucket = objects
			}
			file := blankPDF(tc.pages)
			rw := httptest.NewRecorder()
			IngestHandler(nil, store, bucket, 1<<20, WithOCR(true), realExtractor(), WithStoredScans(events, scanLimits, 4))(rw, ocrUpload(t, "scan.pdf", "archive", file))
			require.Equal(t, tc.status, rw.Code, rw.Body.String())
			require.Equal(t, tc.events, events.events)
			require.Equal(t, tc.bucket, len(objects.data) > 0)
			if tc.code != "" {
				require.Contains(t, rw.Body.String(), `"error":"`+tc.code+`"`)
			}
			if tc.status == http.StatusUnprocessableEntity {
				require.Contains(t, rw.Body.String(), `"code":"ocr_page_limit"`)
			}
			if tc.status != http.StatusAccepted || len(tc.events) < 3 {
				return
			}
			require.Equal(t, file, events.file)
			req := store.accepted[len(store.accepted)-1]
			require.Equal(t, domain.WaitingScan{ID: "kept-file", Size: int64(len(file)), Pages: tc.pages, Limits: scanLimits}, *req.Scan)
			require.Equal(t, "ocr_pending", req.Document.TextSource)
			require.Equal(t, tc.bucket, req.RequireSource)
			require.Equal(t, tc.bucket, req.Document.S3Key != nil)
		})
	}
}

func TestPDFWithTextIsNotKept(t *testing.T) {
	events := &scanEvents{}
	store := &scanAcceptStore{scanEvents: events}
	rw := httptest.NewRecorder()
	h := IngestHandler(nil, store, nil, 1<<20, WithOCR(true), WithStoredScans(events, scanLimits, 4),
		WithExtractor(func(context.Context, extractor.FileType, []byte) (string, error) { return "text of the document", nil }))
	h(rw, ocrUpload(t, "text.pdf", "archive", blankPDF(9)))
	require.Equal(t, http.StatusAccepted, rw.Code, rw.Body.String())
	require.Equal(t, []string{"accept"}, events.events)
}

type ownedScanStore struct {
	*ownedStore
	*scanEvents
	question, admission domain.AcceptOutcome
}

func (s *ownedScanStore) AcceptDocument(ctx context.Context, req domain.AcceptRequest) (domain.AcceptResult, error) {
	result, err := s.ownedStore.AcceptDocument(ctx, req)
	result.Outcome = s.accept(req, s.admission, s.question)
	return result, err
}

func (s *ownedScanStore) AuthorizeOwnedIngest(ctx context.Context, p domain.Principal, collection string, id domain.DocumentID) (domain.OwnedTarget, error) {
	s.events = append(s.events, "authorize")
	return s.ownedStore.AuthorizeOwnedIngest(ctx, p, collection, id)
}

func TestOwnedScanUploadKeepsTheFileAfterThePermission(t *testing.T) {
	const needed = domain.AcceptNeedsSource
	known := uuid.NewString()
	whole := []string{"authorize", "ask", "keep 3 pages", "accept kept-file"}
	for name, tc := range map[string]struct {
		id                  string
		forbidden           bool
		pages               int
		question, admission domain.AcceptOutcome
		status              int
		events              []string
	}{
		"new":                      {pages: 3, question: needed, status: 202, events: whole},
		"failed before":            {id: known, pages: 3, question: needed, admission: domain.AcceptRequeued, status: 202, events: whole},
		"known":                    {id: known, pages: 3, question: domain.AcceptDuplicate, status: 200, events: whole[:2]},
		"another file":             {id: known, pages: 3, question: domain.AcceptConflict, status: 409, events: whole[:2]},
		"new, queue full":          {pages: 3, question: domain.AcceptQueueFull, status: 503, events: whole[:2]},
		"new, refused at the end":  {pages: 3, question: needed, admission: domain.AcceptForbidden, status: 403, events: append(whole[:4:4], "drop kept-file")},
		"known, refused at end":    {id: known, pages: 3, question: needed, admission: domain.AcceptForbidden, status: 403, events: append(whole[:4:4], "drop kept-file")},
		"no permission":            {pages: 3, forbidden: true, status: 403, events: whole[:1]},
		"document of someone else": {id: uuid.NewString(), pages: 3, status: 404, events: whole[:1]},
		"too many pages":           {pages: 5, status: 422, events: whole[:1]},
	} {
		t.Run(name, func(t *testing.T) {
			h := newOwnedHarness(t)
			h.store.forbidden = tc.forbidden
			h.store.targets[known] = domain.OwnedTarget{Decision: domain.OwnedExisting, Incarnation: uuid.NewString()}
			events := &scanEvents{}
			store := &ownedScanStore{ownedStore: h.store, scanEvents: events, question: tc.question, admission: tc.admission}
			h.handler = IngestHandler(nil, store, nil, 1<<20, WithOwnedIngestion(), WithContentDedup(domain.ContentDedupOff), WithOCR(true), realExtractor(), WithStoredScans(events, scanLimits, 4))
			var fields []uploadPart
			if tc.id != "" {
				fields = append(fields, uploadPart{"document_id", tc.id})
			}
			rw := h.serve(ownedUploadFile(t, true, "scan.pdf", blankPDF(tc.pages), fields...))
			require.Equal(t, tc.status, rw.Code, rw.Body.String())
			require.Equal(t, tc.events, events.events)
			if len(tc.events) > 2 {
				require.Equal(t, h.principal.TenantID, events.tenant)
			}
		})
	}
}

func TestReasonsOfScansHaveACategory(t *testing.T) {
	for raw, want := range map[string]string{
		"ocr: no answer from the text recognition server: connection refused":                                  "ocr_failed",
		"ocr: the text recognition server ran out of time; pages without text: 3-20":                           "ocr_failed",
		"ocr: the text recognition server is busy: " + domain.ErrUpstreamThrottled.Error():                     "ocr_failed",
		domain.Permanent(errors.New("ocr: the text recognition server refused the file (status 422)")).Error(): "ocr_failed",
		domain.Permanent(domain.ErrScanMissing).Error():                                                        "ocr_failed",
		worker.JobTimeoutReason(time.Minute, domain.Permanent(domain.ErrScanMissing)).Error():                  "ocr_failed",
		domain.Permanent(ocr.ErrTextLimit).Error():                                                             "ocr_text_too_large",
		ocr.ErrNoText.Error():          "no_text",
		"embedding: ocr: not this one": "processing_failed",
	} {
		require.Equal(t, want, publicFailureCategory(raw), raw)
	}
}
