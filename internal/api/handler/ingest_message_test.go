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

const (
	plainMessage = "Subject: Prices\r\nFrom: Jane <jane@example.org>\r\nBcc: hidden@example.org\r\n\r\nSee below.\r\n"
	fullMessage  = "Subject: Prices\nFrom: Jane <jane@example.org>\nContent-Type: multipart/mixed; boundary=b\n\n--b\n\nSee below.\n" +
		"--b\nContent-Type: application/pdf; name=\"list.pdf\"\nContent-Transfer-Encoding: base64\n\nJVBERi0xLjQK\n--b\nContent-Type: image/png\n\nx\n--b--\n"
)

func TestMessageUpload(t *testing.T) {
	check := func(t *testing.T, rec *httptest.ResponseRecorder, accepted domain.AcceptRequest) {
		t.Helper()
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		var answer struct {
			Attachments []map[string]any `json:"attachments"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
		require.Equal(t, []map[string]any{
			{"name": "list.pdf", "type": "application/pdf", "size": 9.0}, {"name": "", "type": "image/png", "size": 1.0},
		}, answer.Attachments)
		require.Equal(t, "eml", *accepted.Document.FileType)
		require.Equal(t, "Subject: Prices\nFrom: Jane <jane@example.org>\n\nSee below.\n\nAttached files: list.pdf", accepted.Document.Content)
	}
	t.Run("shared", func(t *testing.T) {
		store := &detectionAcceptStore{}
		rec := httptest.NewRecorder()
		IngestHandler(nil, store, nil, 20<<20)(rec, detectionUpload(t, "note.eml", []byte(fullMessage)))
		check(t, rec, store.accepted)
	})
	t.Run("owned", func(t *testing.T) {
		h := newOwnedHarness(t)
		rec := h.serve(ownedUploadFile(t, true, "note.eml", []byte(fullMessage)))
		check(t, rec, h.store.accepted[0])
	})
	for name, want := range map[string]bool{"note.eml": true, "note.txt": false} {
		rec := httptest.NewRecorder()
		IngestHandler(nil, &detectionAcceptStore{}, nil, 20<<20)(rec, detectionUpload(t, name, []byte(plainMessage)))
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		require.Equal(t, want, strings.Contains(rec.Body.String(), `"attachments":[]`), "%s: %s", name, rec.Body)
		require.Equal(t, want, strings.Contains(rec.Body.String(), "attachments"), "%s: %s", name, rec.Body)
	}
}

func TestMessageRefusals(t *testing.T) {
	for name, tt := range map[string]struct{ data, code string }{
		"encrypted":        {"Subject: a\nContent-Type: multipart/encrypted; boundary=b\n\n--b\n\nVersion: 1\n--b--", "encrypted"},
		"no message":       {"Just words.", "unparseable"},
		"boundary missing": {"Subject: a\nContent-Type: multipart/mixed\n\nWords", "unparseable"},
		"too large":        {"Subject: a\n\n" + strings.Repeat("word ", 200_000), "too_large"},
		"nothing in it":    {"Received: a\n\n", "no_text"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			IngestHandler(nil, &detectionAcceptStore{}, nil, 20<<20)(rec, detectionUpload(t, "note.eml", []byte(tt.data)))
			var answer struct{ Code string }
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
			require.Equal(t, tt.code, answer.Code)
			require.NotContains(t, rec.Body.String(), "words")
		})
	}
}

// The text of a message can be sent as a plain text file too, which is cut in another way.
func TestMessageIsNotTheSameContentAsItsText(t *testing.T) {
	require.NotEqual(t, uploadFingerprint("c", "eml", "Subject: a"), uploadFingerprint("c", "text", "Subject: a"))
}
