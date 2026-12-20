package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestFileHandlerPDFPageErrors(t *testing.T) {
	const formText = "Quarterly revenue grew by twelve percent"
	const form = "BT /F1 12 Tf (" + formText + ") Tj ET"
	for _, tc := range []struct {
		name    string
		data    []byte
		status  int
		code    string
		content string
	}{
		{"unreadable page", testutil.PDFWithPageStreams("BT /F1 12 Tf (First page text) Tj ET", "BT /F1 12 Tf (Second page text) Tj ) ET"),
			http.StatusUnprocessableEntity, `"code":"unparseable"`, ""},
		{"form only", testutil.PDFWithPageResources([]string{"/Heading Do"}, "/Heading 5 0 R", [][]byte{
			fmt.Appendf(nil, "<< /Type /XObject /Subtype /Form /BBox [0 0 612 792] /Length %d >>\nstream\n%s\nendstream", len(form), form),
		}), http.StatusAccepted, "", formText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &ocrAcceptStore{outcome: domain.AcceptAccepted}
			objects := &ocrObjects{}
			rw := httptest.NewRecorder()
			IngestHandler(nil, s, objects, 1<<20, WithOCR(true))(rw, ocrUpload(t, "manual.pdf", "archive", tc.data))
			require.Equal(t, tc.status, rw.Code, rw.Body.String())
			require.Contains(t, rw.Body.String(), tc.code)
			if tc.content == "" {
				require.Empty(t, s.accepted)
				require.Empty(t, objects.data)
				return
			}
			require.Len(t, s.accepted, 1)
			require.Equal(t, tc.content, s.accepted[0].Document.Content)
			// OCR would leave the content empty and mark the text as pending.
			require.Equal(t, "parser", s.accepted[0].Document.TextSource)
		})
	}
}
