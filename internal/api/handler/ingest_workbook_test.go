package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/testutil"
)

func hidingBook(t *testing.T) []byte {
	t.Helper()
	rows := testutil.XLSXRows([]string{"Article", "Cost", "Price"}, []string{"A17", "#4", "#5"}, []string{"A18", "#5", "#6"})
	return testutil.XLSXBook{
		States: []string{"visible", "hidden"},
		Sheets: []string{`<cols><col min="2" max="2" hidden="1"/></cols>` + strings.Replace(rows, `<row r="3"`, `<row r="3" hidden="1"`, 1), testutil.XLSXRows([]string{"Old"})},
	}.Data(t)
}

func TestWorkbookUpload(t *testing.T) {
	want := domain.HiddenParts{Sheets: 1, Rows: 1, Columns: 1}
	const text = "\"\fS1\"\nArticle\tCost\tPrice\nA17\t4\t5\nA18\t5\t6"
	check := func(t *testing.T, rec *httptest.ResponseRecorder, accepted domain.AcceptRequest) {
		t.Helper()
		var answer IngestResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || rec.Code != http.StatusAccepted {
			t.Fatalf("status=%d body=%s err=%v", rec.Code, rec.Body, err)
		}
		if answer.Hidden == nil || *answer.Hidden != want {
			t.Errorf("hidden = %+v, want %+v", answer.Hidden, want)
		}
		if *accepted.Document.FileType != "xlsx" || accepted.Document.Content != text {
			t.Errorf("type %s, content %q", *accepted.Document.FileType, accepted.Document.Content)
		}
	}
	t.Run("shared", func(t *testing.T) {
		store := &detectionAcceptStore{}
		rec := httptest.NewRecorder()
		IngestHandler(nil, store, nil, 20<<20)(rec, detectionUpload(t, "book.xlsx", hidingBook(t)))
		check(t, rec, store.accepted)
	})
	t.Run("owned", func(t *testing.T) {
		h := newOwnedHarness(t)
		rec := h.serve(ownedUploadFile(t, true, "book.xlsx", hidingBook(t)))
		check(t, rec, h.store.accepted[0])
	})
	t.Run("other files", func(t *testing.T) {
		rec := httptest.NewRecorder()
		IngestHandler(nil, &detectionAcceptStore{}, nil, 20<<20)(rec, detectionUpload(t, "a.csv", []byte("a;b\n1;2\n")))
		if strings.Contains(rec.Body.String(), "hidden") {
			t.Errorf("answer to a table: %s", rec.Body)
		}
	})
}

type newFileStore struct{ detectionAcceptStore }

func (*newFileStore) CheckFingerprint(context.Context, string) (domain.DocumentID, bool, error) {
	return "", false, nil
}

type fileObjects struct{ file []byte }

func (o *fileObjects) Upload(_ context.Context, id, _, _ string, _ extractor.FileType, r io.Reader) (key string, err error) {
	o.file, err = io.ReadAll(r)
	return "object/" + id, err
}

func (*fileObjects) Delete(context.Context, string) error { return nil }

// Only the text leaves out hidden sheets: the original file is kept as it was sent.
func TestWorkbookOriginalIsKeptUnchanged(t *testing.T) {
	file, store, objects := hidingBook(t), &newFileStore{}, &fileObjects{}
	rec := httptest.NewRecorder()
	IngestHandler(nil, store, objects, 20<<20)(rec, detectionUpload(t, "book.xlsx", file))
	if rec.Code != http.StatusAccepted || store.accepted.Document.S3Key == nil {
		t.Fatalf("status=%d body=%s key=%v", rec.Code, rec.Body, store.accepted.Document.S3Key)
	}
	if !bytes.Equal(objects.file, file) {
		t.Errorf("the kept file has %d bytes and differs from the %d bytes sent", len(objects.file), len(file))
	}
	if strings.Contains(store.accepted.Document.Content, "Old") {
		t.Errorf("content %q has a value of a hidden sheet", store.accepted.Document.Content)
	}
}

func TestWorkbookRefusals(t *testing.T) {
	for _, tt := range []struct {
		name, sheet, code, reason string
	}{
		{"no result", `<sheetData><row r="7"><c r="A7" t="inlineStr"><is><t>secret</t></is></c><c r="B7"><f>SUM(A1)</f></c></row></sheetData>`, "invalid_table", "sheet 1, near row 7,"},
		{"empty", ``, "no_text", "readable"},
	} {
		rec := httptest.NewRecorder()
		IngestHandler(nil, &detectionAcceptStore{}, nil, 20<<20)(rec, detectionUpload(t, "book.xlsx", testutil.XLSXBook{Sheets: []string{tt.sheet}}.Data(t)))
		detectionError(t, rec, http.StatusUnprocessableEntity, tt.code)
		if !strings.Contains(rec.Body.String(), tt.reason) || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("%s: %s", tt.name, rec.Body)
		}
	}
}
