package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/testutil"
)

const (
	hiddenTable = `<style:style style:name="Gone" style:family="table"><style:table-properties table:display="false"/></style:style>`
	sheetRows   = `<table:table-row><table:table-cell office:value-type="string"><text:p>Article</text:p></table:table-cell><table:table-cell office:value-type="string"><text:p>Price</text:p></table:table-cell></table:table-row>` +
		`<table:table-row><table:table-cell office:value-type="string"><text:p>A17</text:p></table:table-cell><table:table-cell office:value-type="float" office:value="5"><text:p>5</text:p></table:table-cell></table:table-row>`
)

func openDocumentWorkbook(t *testing.T) []byte {
	return testutil.OpenDocument(t, testutil.ODSMimetype, hiddenTable, `<office:spreadsheet><table:table table:name="Prices">`+sheetRows+
		`</table:table><table:table table:name="Old" table:style-name="Gone">`+sheetRows+`</table:table></office:spreadsheet>`)
}

func openDocumentText(t *testing.T) []byte {
	return testutil.OpenDocument(t, testutil.ODTMimetype, "", `<office:text><text:h text:outline-level="1">Prices</text:h><text:p>The list is below.</text:p></office:text>`)
}

// A workbook of OpenDocument is stored as the tables of a workbook, with the count of what it hides, and a
// text as the paragraphs of a Word file.
func TestOpenDocumentUpload(t *testing.T) {
	const book = "\"\fPrices\"\nArticle\tPrice\nA17\t5"
	for name, tt := range map[string]struct {
		file, fileType, content string
		data                    []byte
		hidden                  bool
	}{
		"workbook": {"prices.ods", "ods", book, openDocumentWorkbook(t), true},
		"text":     {"prices.odt", "odt", "Prices\n\nThe list is below.", openDocumentText(t), false},
	} {
		check := func(t *testing.T, rec *httptest.ResponseRecorder, accepted domain.AcceptRequest) {
			t.Helper()
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			var answer struct {
				Hidden *domain.HiddenParts `json:"hidden"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
			if tt.hidden {
				require.Equal(t, &domain.HiddenParts{Sheets: 1}, answer.Hidden)
			} else {
				require.Nil(t, answer.Hidden)
				require.NotContains(t, rec.Body.String(), "attachments")
			}
			require.Equal(t, tt.fileType, *accepted.Document.FileType)
			require.Equal(t, tt.content, accepted.Document.Content)
		}
		t.Run(name+"/shared", func(t *testing.T) {
			store := &detectionAcceptStore{}
			rec := httptest.NewRecorder()
			IngestHandler(nil, store, nil, 20<<20)(rec, detectionUpload(t, tt.file, tt.data))
			check(t, rec, store.accepted)
		})
		t.Run(name+"/owned", func(t *testing.T) {
			h := newOwnedHarness(t, WithExtractor(func(ctx context.Context, ft extractor.FileType, data []byte) (string, error) {
				return extractor.New(ft).Extract(ctx, bytes.NewReader(data))
			}))
			check(t, h.serve(ownedUploadFile(t, true, tt.file, tt.data)), h.store.accepted[0])
		})
	}
}

func TestOpenDocumentRefusals(t *testing.T) {
	encrypted := testutil.EncryptedOpenDocument(t, testutil.ODTMimetype, `<office:text><text:p>secret</text:p></office:text>`)
	empty := testutil.OpenDocument(t, testutil.ODSMimetype, "", `<office:spreadsheet/>`)
	for name, tt := range map[string]struct {
		file   string
		data   []byte
		status int
		code   string
	}{
		"encrypted":                  {"secret.odt", encrypted, http.StatusUnprocessableEntity, "encrypted"},
		"a workbook without values":  {"empty.ods", empty, http.StatusUnprocessableEntity, "no_text"},
		"a text named .ods":          {"table.ods", []byte("Name\tPrice\nA\t5\n"), http.StatusUnsupportedMediaType, "type_mismatch"},
		"a text named .odt":          {"letter.odt", []byte("Some words.\n"), http.StatusUnsupportedMediaType, "type_mismatch"},
		"a workbook named .odt":      {"book.odt", openDocumentWorkbook(t), http.StatusUnsupportedMediaType, "type_mismatch"},
		"a text with the name .docx": {"letter.docx", []byte("Some words.\n"), http.StatusUnsupportedMediaType, "type_mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			IngestHandler(nil, &detectionAcceptStore{}, nil, 20<<20)(rec, detectionUpload(t, tt.file, tt.data))
			var answer struct{ Code, Message string }
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
			require.Equal(t, tt.status, rec.Code, rec.Body.String())
			require.Equal(t, tt.code, answer.Code)
			require.NotContains(t, rec.Body.String(), "secret")
		})
	}
}

// The stored form of a workbook is the same for both formats, so the same tables count as one content.
func TestWorkbooksOfBothFormatsAreTheSameContent(t *testing.T) {
	require.Equal(t, uploadFingerprint("c", "xlsx", "text"), uploadFingerprint("c", "ods", "text"))
	require.NotEqual(t, uploadFingerprint("c", "text", "text"), uploadFingerprint("c", "ods", "text"))
}
