package mcptools

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestToolsCannotOpenFiles keeps local files out of reach: the tools are meant
// for every entry point, and only quarry-mcp has directories that a caller may
// read.
func TestToolsCannotOpenFiles(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		require.NoError(t, err)
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			require.NoError(t, err)
			assert.NotContains(t, []string{"os", "os/exec", "path/filepath", "io/ioutil", "syscall"}, path, name)
		}
		checked++
	}
	assert.NotZero(t, checked)
}

func TestReadOnlyLeavesOutTheToolsThatWrite(t *testing.T) {
	for _, tc := range []struct {
		readOnly bool
		want     []string
	}{
		{false, []string{"quarry_query", "quarry_list_documents", "quarry_get_document", "quarry_ingest_text", "quarry_delete_document", "quarry_update_document"}},
		{true, []string{"quarry_query", "quarry_list_documents", "quarry_get_document"}},
	} {
		cs := connectServer(t, config{baseURL: "http://127.0.0.1:1", timeout: time.Second, readOnly: tc.readOnly})
		listed, err := cs.ListTools(t.Context(), nil)
		require.NoError(t, err)
		var names []string
		for _, tool := range listed.Tools {
			names = append(names, tool.Name)
		}
		assert.ElementsMatch(t, tc.want, names)
		if tc.readOnly {
			for _, name := range []string{"quarry_ingest_text", "quarry_delete_document", "quarry_update_document"} {
				_, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{"document_id": updateID}})
				require.ErrorContains(t, err, "unknown tool", name)
			}
		}
	}
}
