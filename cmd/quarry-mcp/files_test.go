package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func syntheticFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("synthetic file content"), 0o600))
}

func TestOpenUploadConfinement(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "allowed")
	require.NoError(t, os.Mkdir(root, 0o700))
	file := filepath.Join(root, "sample.MD")
	syntheticFile(t, file)
	sibling := filepath.Join(parent, "allowed-other")
	require.NoError(t, os.Mkdir(sibling, 0o700))
	escape := filepath.Join(sibling, "sample.md")
	syntheticFile(t, escape)
	link := filepath.Join(root, "escape.md")
	require.NoError(t, os.Symlink(escape, link))
	unknown := filepath.Join(root, "sample.pem")
	syntheticFile(t, unknown)
	disguised := filepath.Join(root, "disguised.md")
	require.NoError(t, os.Symlink(unknown, disguised))
	for _, path := range []string{escape, root, unknown, disguised, link, filepath.Join(root, "..", "allowed-other", "sample.md"), filepath.Join(root, "missing.md")} {
		f, err := openUpload(path, []string{root})
		if f != nil {
			require.NoError(t, f.Close())
		}
		require.Error(t, err, "path %s", path)
	}
	f, err := openUpload(file, []string{root})
	require.NoError(t, err)
	data, err := io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	assert.Equal(t, "synthetic file content", string(data))
	_, err = openUpload(file, nil)
	require.Error(t, err)
	rootLink := filepath.Join(parent, "root-link")
	require.NoError(t, os.Symlink(root, rootLink))
	f, err = openUpload(filepath.Join(rootLink, "sample.MD"), []string{rootLink})
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func TestOpenUploadExtensions(t *testing.T) {
	root := t.TempDir()
	for _, extension := range append(slices.Clone(domain.UploadExtensions), ".HTML") {
		path := filepath.Join(root, "sample"+extension)
		syntheticFile(t, path)
		f, err := openUpload(path, []string{root})
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
}

// The description of the tool is a fixed text, so it must name every extension.
func TestFileToolDescribesEveryExtension(t *testing.T) {
	field, ok := reflect.TypeOf(fileInput{}).FieldByName("Path")
	require.True(t, ok)
	for _, extension := range domain.UploadExtensions {
		require.Regexp(t, regexp.MustCompile(" "+regexp.QuoteMeta(extension)+"[, ]"), field.Tag.Get("jsonschema"))
	}
}

// The client removes only the credentials that it sends. This one sends none,
// so a removed token shows the work of the tool.
func TestFileToolDoesNotReturnTheToken(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"internal","message":"token synthetic-token failed"}`)
	}))
	defer s.Close()
	api, err := client.New(s.URL)
	require.NoError(t, err)
	root := t.TempDir()
	path := filepath.Join(root, "sample.txt")
	syntheticFile(t, path)
	server := mcp.NewServer(&mcp.Implementation{Name: "quarry", Version: "test"}, nil)
	registerIngestFileTool(server, api, config{token: "synthetic-token", fileRoots: []string{root}})
	result, err := connect(t, server).CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_ingest_file", Arguments: map[string]any{"path": path}})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Equal(t, "500 internal: token [redacted] failed", toolResultText(result))
}

// A file is sent as it is on disk, under its own name: the service checks both, and
// reads the encoding that a page declares, so the bytes must not change on the way.
func TestFileToolSendsAFileUnchanged(t *testing.T) {
	deck := testutil.PPTXPackage(t, testutil.PPTXBox("First slide"))
	page := []byte("<html><head><meta charset=\"windows-1252\"></head><body><p>f\xfcr Stra\xdfe</p></body></html>")
	root := t.TempDir()
	type upload struct {
		name, encoding string
		data           []byte
	}
	received := make(chan upload, 2)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, header, err := r.FormFile("file")
		if !assert.NoError(t, err) {
			return
		}
		data, err := io.ReadAll(f)
		assert.NoError(t, err)
		assert.NoError(t, f.Close())
		received <- upload{header.Filename, r.FormValue("encoding"), data}
		w.WriteHeader(http.StatusAccepted)
		assert.NoError(t, json.NewEncoder(w).Encode(client.IngestResponse{DocumentID: "00000000-0000-4000-8000-000000000001", Status: "processing"}))
	}))
	defer s.Close()
	cs := connectServer(t, config{baseURL: s.URL, timeout: time.Second, fileRoots: []string{root}})
	for _, file := range []upload{{"guide.html", "", page}, {"OLD.HTM", "", page}, {"deck.pptx", "", deck}, {"prices.csv", "windows-1252", []byte("Gr\xf6\xdfe;b\n1;2\n")}} {
		path := filepath.Join(root, file.name)
		require.NoError(t, os.WriteFile(path, file.data, 0o600))
		arguments := map[string]any{"path": path}
		if file.encoding != "" {
			arguments["encoding"] = file.encoding
		}
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_ingest_file", Arguments: arguments})
		require.NoError(t, err)
		require.False(t, result.IsError, toolResultText(result))
		assert.Equal(t, file, <-received)
	}
}

// A stranger decides how many files a message carries, and every name costs the reader of the answer.
func TestFileToolNamesTheFirstFilesOfAMessage(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "note.eml")
	require.NoError(t, os.WriteFile(path, []byte("Subject: a\n\nText"), 0o600))
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		assert.NoError(t, json.NewEncoder(w).Encode(client.IngestResponse{DocumentID: "00000000-0000-4000-8000-000000000001", Status: "processing", Attachments: make([]client.Attachment, 999)}))
	}))
	defer s.Close()
	cs := connectServer(t, config{baseURL: s.URL, timeout: time.Second, fileRoots: []string{root}})
	result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "quarry_ingest_file", Arguments: map[string]any{"path": path}})
	require.NoError(t, err)
	require.False(t, result.IsError, toolResultText(result))
	var answer client.IngestResponse
	require.NoError(t, json.Unmarshal([]byte(toolResultText(result)), &answer))
	require.Len(t, answer.Attachments, maxNamedFiles)
}
