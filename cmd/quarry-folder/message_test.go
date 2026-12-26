package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplyNamesAttachedFilesOfMessages(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.eml", "with files")
	writeFile(t, dir, "b.eml", "without them")
	writeFile(t, dir, "c.eml", "with many")
	var s service
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		_, header, err := r.FormFile("file")
		require.NoError(t, err)
		files := []map[string]any{}
		if header.Filename == "a.eml" {
			files = append(files, map[string]any{"name": "list\x1b[2J.pdf", "type": "application/pdf", "size": 5}, map[string]any{"name": "", "type": "image/png", "size": 1})
		}
		if header.Filename == "c.eml" {
			for range maxNamedFiles + 5 {
				files = append(files, map[string]any{"name": "one.pdf", "type": "application/pdf", "size": 1})
			}
		}
		status, body := s.ingest(r)
		answer := map[string]any{"attachments": files}
		for key, value := range body.(map[string]string) {
			answer[key] = value
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		require.NoError(t, json.NewEncoder(w).Encode(answer))
		return true
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Regexp(t, `a\.eml \(.*attached files not read: list.*\.pdf, image/png`, got.stdout)
	require.NotContains(t, got.stdout, "\x1b", "a name is text from a stranger")
	require.NotRegexp(t, `b\.eml .*attached`, got.stdout)
	require.Equal(t, maxNamedFiles, strings.Count(got.stdout, "one.pdf"))
	require.Contains(t, got.stdout, "one.pdf, and 5 more")
}
