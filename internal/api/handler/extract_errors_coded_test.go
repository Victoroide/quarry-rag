package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

func TestUploadOfACodedFileSaysWhatToDo(t *testing.T) {
	const rtf = `{\rtf1\ansi\deff0 {\fonttbl {\f0 Times;}}Hello \b world\b0 .}`
	for _, tc := range []struct {
		name, file, content, advice string
	}{
		{"an RTF file named .doc", "letter.doc", rtf, "an RTF file would be stored with its control codes; save it as DOCX or as plain text"},
		{"an RTF file with a text name", "letter.txt", rtf, "an RTF file would be stored with its control codes"},
		{"a PostScript file", "page.ps", "%!PS-Adobe-3.0\n/Times-Roman findfont 12 scalefont setfont\n", "a PostScript file holds drawing commands, not text; upload the document it was made from, or a PDF"},
		{"a web archive", "page.mhtml", "MIME-Version: 1.0\nContent-Type: multipart/related\n", "a web archive holds its pictures as coded text"},
		{"a mailbox", "mail.mbox", "From a@b.c Mon Jan  1 00:00:00 2024\nSubject: hi\n\nbody\n", "a mailbox holds many messages"},
		{"a text named .xls", "table.xls", "Name\tPrice\nA\t5\n", "an XLS file is not read, and a table saved with that name loses the names of its columns; save it as XLSX, or as CSV or TSV"},
		{"a flat letter", "letter.fodt", "<?xml version=\"1.0\"?><office:document/>\n", "an OpenDocument file in one XML part would be stored with its markup and coded pictures; save it as ODT or ODS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ingestInBothModes(t, func(t *testing.T) *http.Request {
				return ownedUploadFile(t, true, tc.file, []byte(tc.content))
			}, func(t *testing.T, rec *httptest.ResponseRecorder, accepted []domain.AcceptRequest, _ int) {
				require.Equal(t, http.StatusUnsupportedMediaType, rec.Code, rec.Body.String())
				var body struct{ Error, Message, Code string }
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				require.Equal(t, "unsupported_type", body.Code)
				require.Contains(t, body.Message, tc.advice)
				require.True(t, strings.HasSuffix(body.Message, "accepted formats: "+strings.Join(domain.UploadFormatNames(), ", ")), body.Message)
				require.Empty(t, accepted)
			})
		})
	}
}
