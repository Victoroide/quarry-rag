package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplyNamesHiddenPartsOfWorkbooks(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.xlsx", "with hidden parts")
	writeFile(t, dir, "b.xlsx", "without them")
	var s service
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		_, header, err := r.FormFile("file")
		require.NoError(t, err)
		hidden := map[string]int{"sheets": 0, "rows": 0, "columns": 0}
		if header.Filename == "a.xlsx" {
			hidden = map[string]int{"sheets": 2, "rows": 0, "columns": 1}
		}
		status, body := s.ingest(r)
		answer := map[string]any{"hidden": hidden}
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
	require.Regexp(t, `a\.xlsx \(.*hidden sheets left out: 2, hidden columns read: 1`, got.stdout)
	require.NotRegexp(t, `b\.xlsx .*hidden`, got.stdout)
}
