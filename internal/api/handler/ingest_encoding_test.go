package handler

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func encodedUpload(t *testing.T, filename, data string, encodings ...string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("file", filename)
	require.NoError(t, err)
	_, err = part.Write([]byte(data))
	require.NoError(t, err)
	for _, encoding := range encodings {
		require.NoError(t, w.WriteField("encoding", encoding))
	}
	require.NoError(t, w.Close())
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", &body)
	r.Header.Set("Content-Type", w.FormDataContentType())
	return r
}

func TestUploadInANamedEncoding(t *testing.T) {
	stored := func(filename, data string, encodings ...string) (content, fingerprint string) {
		t.Helper()
		store := &detectionAcceptStore{}
		rec := httptest.NewRecorder()
		IngestHandler(nil, store, nil, 20<<20)(rec, encodedUpload(t, filename, data, encodings...))
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		return store.accepted.Document.Content, store.accepted.Fingerprint
	}
	for filename, want := range map[string]string{"a.csv": "Größe\tb\n1\t2€", "a.md": "Größe;b\n1;2€"} {
		content, fingerprint := stored(filename, "Gr\xf6\xdfe;b\n1;2\x80", "windows-1252")
		require.Equal(t, want, content)
		same, sameFingerprint := stored(filename, "Größe;b\n1;2€")
		require.Equal(t, want, same)
		require.Equal(t, sameFingerprint, fingerprint, "the encoding of the file is no part of the content")
	}
	for _, encoding := range []string{"", "utf-8", "UTF-8"} {
		content, _ := stored("a.txt", "Größe", encoding)
		require.Equal(t, "Größe", content)
	}
}

func TestRefusedEncodings(t *testing.T) {
	for _, tt := range []struct {
		filename, data string
		encodings      []string
		status         int
		message        string
	}{
		{"a.csv", "a;b\n1;2\n", []string{"latin1"}, 400, "encoding must be utf-8 or windows-1252"},
		{"a.csv", "a;b\n1;2\n", []string{"utf-8", "utf-8"}, 400, "encoding must be supplied at most once"},
		{"a.html", "<p>x</p>", []string{"windows-1252"}, 400, "encoding applies only to"},
		{"a.pdf", "%PDF-1.4\n", []string{"windows-1252"}, 400, "encoding applies only to"},
		{"a.txt", "a\x81", []string{"windows-1252"}, 415, "offset 1, counted from 0, has no meaning in the named encoding windows-1252"},
		{"a.txt", "\xef\xbb\xbfa", []string{"windows-1252"}, 415, "byte order mark"},
		{"a.txt", "caf\xe9", nil, 415, "the form field encoding names it"},
	} {
		rec := httptest.NewRecorder()
		IngestHandler(nil, &detectionAcceptStore{}, nil, 20<<20)(rec, encodedUpload(t, tt.filename, tt.data, tt.encodings...))
		require.Equal(t, tt.status, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), tt.message)
	}
	r := encodedUpload(t, "a.txt", "a")
	r.URL.RawQuery = "encoding=windows-1252"
	rec := httptest.NewRecorder()
	IngestHandler(nil, &detectionAcceptStore{}, nil, 20<<20)(rec, r)
	require.Equal(t, 400, rec.Code)
	require.Contains(t, rec.Body.String(), "encoding must be sent as a form field")
}

// An upload of a subject takes another way through the handler.
func TestOwnedUploadInANamedEncoding(t *testing.T) {
	h := newOwnedHarness(t)
	rec := h.serve(ownedUploadFile(t, true, "a.md", []byte("Gr\xf6\xdfe"), uploadPart{"encoding", "windows-1252"}))
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	require.Equal(t, "Größe", h.store.accepted[0].Document.Content)
	rec = h.serve(ownedUploadFile(t, true, "a.md", []byte("a"), uploadPart{"encoding", "latin1"}))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "encoding must be utf-8 or windows-1252")
	require.Len(t, h.store.accepted, 1)
}
