package unit

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// The script of the guide runs here against a server that only records what it gets.
func TestScriptUploadsTheFilesOfAMessage(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	guide, err := os.ReadFile("../../docs/api.md")
	require.NoError(t, err)
	_, script, found := strings.Cut(string(guide), "```python\n# upload_message.py")
	require.True(t, found)
	script, _, _ = strings.Cut(script, "```")

	type upload struct{ name, content, metadata, token string }
	var mu sync.Mutex
	var uploads []upload
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		file, header, formErr := r.FormFile("file")
		if formErr != nil || r.Method != http.MethodPost || r.URL.Path != "/ingest" {
			http.Error(w, `{"message":"no file"}`, http.StatusBadRequest)
			return
		}
		content, _ := io.ReadAll(file)
		uploads = append(uploads, upload{header.Filename, string(content), r.FormValue("metadata"), r.Header.Get("X-Service-Token")})
		if strings.HasSuffix(header.Filename, ".png") {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "unsupported file type"})
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]string{"document_id": "id-of-" + header.Filename})
	}))
	defer server.Close()

	dir := t.TempDir()
	message := "Subject: Prices\nContent-Type: multipart/mixed; boundary=b\n\n--b\n\nSee below.\n" +
		"--b\nContent-Type: image/png; name*=utf-8''a%1B.png\n\nx\n" +
		"--b\nContent-Type: message/rfc822; name=inner.eml\n\nSubject: Inner\nContent-Type: text/csv; name=inner.csv\n\na;b\n" +
		"--b\nContent-Type: text/csv; charset=utf-8\nContent-Disposition: attachment; filename=\"../pri\\\"ces.csv\"\nContent-Transfer-Encoding: base64\n\nYTtiCjE7Mgo=\n--b--\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "note.eml"), []byte(message), 0o600))
	run := exec.CommandContext(t.Context(), python, "-I", "-", filepath.Join(dir, "note.eml")) // #nosec G204 -- the script of the guide
	run.Stdin = strings.NewReader("#" + script)
	run.Env = append(os.Environ(), "QUARRY_ADDRESS="+strings.TrimPrefix(server.URL, "http://"), "QUARRY_SERVICE_TOKEN=synthetic")
	output, err := run.CombinedOutput()
	require.NoError(t, err, string(output))

	const metadata = `{"message_document_id": "id-of-note.eml"}`
	require.Equal(t, []upload{
		{"note.eml", message, "{}", "synthetic"},
		{"a_.png", "x", metadata, "synthetic"},
		{".._pri_ces.csv", "a;b\n1;2\n", metadata, "synthetic"},
	}, uploads)
	require.Contains(t, string(output), "415 a_.png unsupported file type")
}
