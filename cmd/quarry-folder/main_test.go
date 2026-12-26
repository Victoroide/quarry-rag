package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const testToken = "synthetic-token"

// service answers like the real one and records every request.
type service struct {
	lock      sync.Mutex
	documents []map[string]any
	requests  []string
	grants    bool
	stuck     bool

	// before runs at the start of a request and can answer it itself.
	before func(w http.ResponseWriter, r *http.Request) bool
	// refuse returns the reason why the ingestion of a file name fails.
	refuse func(name string) string
	// slow documents stay in processing.
	slow bool
	// reserved IDs belong to deletions that are not finished.
	reserved map[string]bool
	// active turns checkpointed deletion on.
	active bool
	// old is a service from before metadata changes.
	old bool
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	if s.before != nil && s.before(w, r) {
		return
	}
	answer := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	allowed := r.Header.Get("X-Service-Token") == testToken
	switch {
	case allowed && r.Method == http.MethodGet && r.URL.Path == "/deletion-mode":
		answer(http.StatusOK, map[string]string{"deletion_mode": map[bool]string{false: "inactive", true: "active"}[s.active]})
	case !allowed || s.grants:
		answer(http.StatusUnauthorized, map[string]string{"error": "unauthorized", "message": "invalid or missing credentials"})
	case r.Method == http.MethodGet && r.URL.Path == "/documents":
		query := r.URL.Query()
		limit, err := strconv.Atoi(query.Get("limit"))
		if err != nil || limit > 100 || query.Get("include_metadata") != "true" {
			answer(http.StatusBadRequest, map[string]string{"error": "validation", "message": "unexpected listing"})
			return
		}
		page := []map[string]any{}
		var next any
		for _, d := range s.documents {
			// Without a name, the service lists every collection.
			if wanted := query.Get("collection"); wanted != "" && d["collection"] != wanted || d["document_id"].(string) <= query.Get("after") && !s.stuck {
				continue
			}
			if len(page) == limit {
				next = page[limit-1]["document_id"]
				break
			}
			page = append(page, d)
		}
		answer(http.StatusOK, map[string]any{"documents": page, "count": len(page), "next_after": next})
	case r.Method == http.MethodPost && r.URL.Path == "/ingest":
		answer(s.ingest(r))
	case strings.HasPrefix(r.URL.Path, "/documents/"):
		answer(s.one(r, strings.TrimPrefix(r.URL.Path, "/documents/")))
	default:
		answer(http.StatusMethodNotAllowed, map[string]string{"error": "method", "message": "unexpected request"})
	}
}

func refusal(category, message string) map[string]string {
	return map[string]string{"error": category, "message": message}
}

func (s *service) find(id string) int {
	return slices.IndexFunc(s.documents, func(d map[string]any) bool { return d["document_id"] == id })
}

func (s *service) ingest(r *http.Request) (status int, body any) {
	if r.Header.Get("Content-Type") == "application/json" {
		return s.ingestText(r)
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		return http.StatusBadRequest, refusal("validation", err.Error())
	}
	// The service runs on Linux. On Windows, FormFile cuts a name at a backslash
	// and after a colon, so the name comes from the header.
	_, sent, err := mime.ParseMediaType(header.Header.Get("Content-Disposition"))
	if err != nil {
		return http.StatusBadRequest, refusal("validation", err.Error())
	}
	text, err := io.ReadAll(file)
	if err != nil {
		return http.StatusBadRequest, refusal("validation", err.Error())
	}
	id, collection := r.FormValue("document_id"), r.FormValue("collection")
	i := s.find(id)
	switch {
	case s.reserved[id]:
		return http.StatusConflict, refusal("conflict", "document_id is reserved by a deletion")
	case i >= 0 && (s.documents[i]["text"] != string(text) || s.documents[i]["collection"] != collection):
		return http.StatusConflict, refusal("conflict", "document_id already exists with different content")
	case i >= 0 && s.documents[i]["status"] == statusCompleted:
		return http.StatusOK, map[string]string{"document_id": id, "status": "already_ingested"}
	case i >= 0:
		s.documents[i]["status"] = statusProcessing
	default:
		var metadata map[string]any
		if err := json.Unmarshal([]byte(cmp.Or(r.FormValue("metadata"), "{}")), &metadata); err != nil {
			return http.StatusBadRequest, refusal("validation", err.Error())
		}
		s.add(id, collection, r.FormValue("doc_type"), statusProcessing, metadata)
		i = s.find(id)
		s.documents[i]["text"], s.documents[i]["file_name"], s.documents[i]["file_type"] = string(text), sent["filename"], fileTypeOf(sent["filename"])
	}
	return http.StatusAccepted, map[string]string{"document_id": id, "status": statusProcessing}
}

// one answers a request about one document. Reading the status ends its ingestion.
func (s *service) one(r *http.Request, id string) (status int, body any) {
	i := s.find(id)
	if i < 0 {
		return http.StatusNotFound, refusal("not_found", "document not found")
	}
	d := s.documents[i]
	if r.Method == http.MethodGet {
		if d["status"] == statusProcessing && !s.slow {
			d["status"] = statusCompleted
			if s.refuse != nil {
				if reason := s.refuse(d["file_name"].(string)); reason != "" {
					d["status"], d["last_error"] = statusFailed, reason
				}
			}
		}
		return http.StatusOK, d
	}
	incarnation := r.Header.Get("X-Document-Incarnation")
	if r.Method == http.MethodPatch && !s.old {
		return s.change(r, d, incarnation)
	}
	switch {
	case r.Method != http.MethodDelete:
		return http.StatusMethodNotAllowed, refusal("method", "unexpected request")
	case s.active && incarnation == "":
		return http.StatusPreconditionRequired, refusal("precondition", "incarnation required")
	case s.active != (incarnation == d["incarnation"]):
		return http.StatusPreconditionFailed, refusal("precondition", "another incarnation")
	}
	s.documents = slices.Delete(s.documents, i, i+1)
	return http.StatusOK, map[string]any{"deleted": true, "doc_id": id}
}

func (s *service) add(id, collection, docType, status string, metadata map[string]any) {
	s.documents = append(s.documents, map[string]any{"document_id": id, "collection": collection, "doc_type": docType, "status": status, "metadata": metadata, "incarnation": uuid.NewString()})
	slices.SortFunc(s.documents, func(a, b map[string]any) int {
		return cmp.Compare(a["document_id"].(string), b["document_id"].(string))
	})
}

// fileTypeOf is the type that the service reports for an uploaded file. It reads every other file as text.
func fileTypeOf(name string) string {
	if ft, err := extractor.DetectFileType(name); err == nil {
		return string(ft)
	}
	return typeOfText
}

// store adds the document that an upload of the file would make.
func (s *service) store(folder uuid.UUID, path, text string) string {
	digest := sha256.Sum256([]byte(text))
	m := mark{Folder: folder, Path: path, SHA256: hex.EncodeToString(digest[:])}
	id := m.documentID("handbook", "document").String()
	s.add(id, "handbook", "document", statusCompleted, map[string]any{markField: m})
	s.documents[s.find(id)]["text"], s.documents[s.find(id)]["file_type"] = text, fileTypeOf(path)
	return id
}

func (s *service) change(r *http.Request, d map[string]any, incarnation string) (status int, body any) {
	var request struct {
		Set    map[string]any `json:"set_metadata"`
		Remove []string       `json:"remove_metadata"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&request); err != nil || len(request.Set)+len(request.Remove) == 0 || len(request.Remove) > 100 {
		return http.StatusBadRequest, refusal("validation", "invalid change")
	}
	if incarnation != d["incarnation"] {
		return http.StatusPreconditionFailed, refusal("precondition", "another incarnation")
	}
	metadata := map[string]any{}
	maps.Copy(metadata, metadataMap(d))
	maps.Copy(metadata, request.Set)
	for _, name := range request.Remove {
		if name == "doc_type" || name == "source_file" {
			return http.StatusBadRequest, refusal("validation", "service field")
		}
		delete(metadata, name)
	}
	d["metadata"] = metadata
	return http.StatusOK, map[string]any{"document_id": d["document_id"], "incarnation": d["incarnation"], "metadata": metadata}
}

func metadataMap(d map[string]any) map[string]any {
	metadata, _ := d["metadata"].(map[string]any)
	return metadata
}

type result struct {
	code           int
	stdout, stderr string
}

func (s *service) run(t *testing.T, args ...string) result {
	t.Helper()
	return s.runWith(t.Context(), t, testToken, args...)
}

func (s *service) runWith(ctx context.Context, t *testing.T, token string, args ...string) result {
	t.Helper()
	address, unmount := mount(s)
	defer unmount()
	env := map[string]string{"QUARRY_URL": address, "QUARRY_SERVICE_TOKEN": token}
	var stdout, stderr bytes.Buffer
	code := run(ctx, args, environment{
		getenv: func(name string) string { return env[name] }, stdout: &stdout, stderr: &stderr,
		pause: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	})
	return result{code, stdout.String(), stderr.String()}
}

func preparedFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, writeSettings(openFolder(t, dir), settings{Version: 1, Folder: testFolder, Collection: "handbook", DocType: "document"}))
	return dir
}

func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	folder := os.DirFS(dir)
	require.NoError(t, fs.WalkDir(folder, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := fs.ReadFile(folder, name)
		files[name] = string(data)
		return err
	}))
	return files
}

func TestPlanShowsDifferencesAndChangesNothing(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "same.md", "same")
	writeFile(t, dir, "changed.md", "new text")
	writeFile(t, dir, "sub/new.md", "new file")
	writeFile(t, dir, "sub/moved.md", "moved")
	writeFile(t, dir, "picture.png", "")
	var s service
	s.store(testFolder, "same.md", "same")
	s.store(testFolder, "changed.md", "old text")
	s.store(testFolder, "old.md", "moved")
	gone := s.store(testFolder, "gone.md", "gone")
	foreign := s.store(uuid.New(), "foreign.md", "foreign")
	s.add("49485ecf-d9d8-538b-852e-eda5274f7725", "handbook", "document", statusCompleted, nil)
	before := snapshot(t, dir)

	got := s.run(t, "plan", dir)
	require.Empty(t, got.stderr)
	require.Equal(t, exitDifferent, got.code)
	require.Equal(t, "replace  changed.md\n"+
		"keep     gone.md (removed; needs --delete-up-to 1; "+gone+")\n"+
		"move     sub/moved.md (from old.md)\n"+
		"upload   sub/new.md\n"+
		"1 unchanged, 1 upload, 1 replace, 1 move, 1 keep, 2 skipped. Collection handbook: 2 documents of others.\n", got.stdout)

	got = s.run(t, "plan", "--delete-up-to", "1000000", "--json", dir)
	require.Equal(t, exitDifferent, got.code)
	require.NotContains(t, got.stdout, foreign)
	var answer report
	require.NoError(t, json.Unmarshal([]byte(got.stdout), &answer))
	require.Equal(t, report{
		Folder: testFolder, Collection: "handbook", ForeignDocuments: 2,
		Counts: map[string]int{"unchanged": 1, "skipped": 2, "upload": 1, "replace": 1, "move": 1, "retry": 0, "wait": 0, "metadata": 0, "delete": 1, "keep": 0, "error": 0, "left_out": 0},
		Actions: []action{
			{Kind: actionReplace, Path: "changed.md"},
			{Kind: actionDelete, Path: "gone.md", DocumentID: gone, Reason: "removed"},
			{Kind: actionMove, Path: "sub/moved.md", From: "old.md"},
			{Kind: actionUpload, Path: "sub/new.md"},
		},
	}, answer)

	require.Equal(t, []string{"GET /documents", "GET /documents"}, s.requests)
	require.Equal(t, before, snapshot(t, dir))
}

func TestPlanWithoutDifferences(t *testing.T) {
	dir := preparedFolder(t)
	var s service
	for i := range 250 {
		name := strconv.Itoa(i) + ".md"
		writeFile(t, dir, name, name)
		s.store(testFolder, name, name)
	}
	got := s.run(t, "plan", dir)
	require.Equal(t, result{exitInStep, "250 unchanged, 1 skipped. Collection handbook: 0 documents of others.\n", ""}, got)
	require.Len(t, s.requests, 3)
}

func TestPlanQuotesNamesThatCouldChangeTheTerminal(t *testing.T) {
	var out strings.Builder
	r := report{Collection: "a", Counts: map[string]int{}, Actions: []action{{Kind: actionUpload, Path: "a\x1b[2J\n.md"}}}
	require.NoError(t, r.writeText(&out))
	require.Contains(t, out.String(), `upload   "a\x1b[2J\n.md"`)
	require.Equal(t, "a\n"+`"\x1b[2J"`, printableLines("a\n\x1b[2J"))
}

func TestPlanStopsWithoutTheSettingsFile(t *testing.T) {
	var s service
	s.store(testFolder, "a.md", "text")
	got := s.run(t, "plan", "--delete-up-to", "1000", t.TempDir())
	require.Equal(t, exitFailed, got.code)
	require.Empty(t, got.stdout)
	require.Contains(t, got.stderr, "it is not mounted, or it has to be prepared with init")
	require.Empty(t, s.requests)
}

// Whoever can write to the folder can point its settings file at another folder.
func TestCollectionOptionPinsTheTarget(t *testing.T) {
	for _, command := range []string{"plan", "apply"} {
		dir := preparedFolder(t)
		writeFile(t, dir, "a.md", "text")
		var s service
		s.store(testFolder, "a.md", "victim")
		for _, other := range []string{"other", "", "Handbook"} {
			got := s.run(t, command, "--collection", other, dir)
			require.Equal(t, exitFailed, got.code)
			require.Contains(t, got.stderr, `.quarry-folder.json names the collection "handbook", and --collection "`+other+`"`)
			require.Empty(t, s.requests)
		}
		got := s.run(t, command, "--collection", " handbook ", dir)
		require.NotEqual(t, exitFailed, got.code, got.stderr)
	}
}

func TestPlanStopsAtACollectionOfOthers(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "text")
	var s service
	s.add("49485ecf-d9d8-538b-852e-eda5274f7725", "handbook", "document", statusCompleted, nil)
	got := s.run(t, "plan", dir)
	require.Equal(t, exitFailed, got.code)
	require.Contains(t, got.stderr, `the collection "handbook" holds 1 documents and none of this folder`)
}

func TestPlanNamesTheReasonOfARefusal(t *testing.T) {
	dir := preparedFolder(t)
	got := (&service{grants: true}).run(t, "plan", dir)
	require.Equal(t, exitFailed, got.code)
	require.Contains(t, got.stderr, "AUTHZ_MODE=grants")

	got = new(service).runWith(t.Context(), t, "wrong", "plan", dir)
	require.Equal(t, exitFailed, got.code)
	require.Contains(t, got.stderr, "invalid or missing credentials")
	require.NotContains(t, got.stderr, "grants")
}

func TestPlanStopsWhenTheListingDoesNotAdvance(t *testing.T) {
	dir := preparedFolder(t)
	s := service{stuck: true}
	for i := range 101 {
		s.store(testFolder, strconv.Itoa(i), "text")
	}
	got := s.run(t, "plan", dir)
	require.Equal(t, exitFailed, got.code)
	require.Contains(t, got.stderr, "does not advance")
}

func TestPlanCanBeInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got := new(service).runWith(ctx, t, testToken, "plan", preparedFolder(t))
	require.Equal(t, exitFailed, got.code)
	require.Contains(t, got.stderr, "context canceled")
}

func TestInitPreparesAFolder(t *testing.T) {
	dir := t.TempDir()
	var s service
	s.add("49485ecf-d9d8-538b-852e-eda5274f7725", "other", "document", statusCompleted, nil)
	got := s.run(t, "init", "--collection", "handbook", dir)
	require.Equal(t, exitInStep, got.code, got.stderr)
	first, err := readSettings(openFolder(t, dir))
	require.NoError(t, err)
	require.Equal(t, settings{Version: 1, Folder: first.Folder, Collection: "handbook", DocType: "document", Metadata: map[string]any{}}, first)
	require.Equal(t, exitInStep, s.run(t, "plan", dir).code)

	got = s.run(t, "init", "--collection", "handbook", dir)
	require.Equal(t, exitFailed, got.code)
	require.Contains(t, got.stderr, "already has")

	second := t.TempDir()
	require.Equal(t, exitInStep, s.run(t, "init", "--collection", "handbook", second).code)
	other, err := readSettings(openFolder(t, second))
	require.NoError(t, err)
	require.NotEqual(t, first.Folder, other.Folder, "two folders never have the same identity")
	require.NotContains(t, s.requests, "POST /ingest")
}

func TestInitRefusesACollectionWithOtherDocuments(t *testing.T) {
	dir := t.TempDir()
	var s service
	s.store(testFolder, "a.md", "text")
	s.add("49485ecf-d9d8-538b-852e-eda5274f7725", "handbook", "document", statusCompleted, nil)
	got := s.run(t, "init", "--collection", "handbook", dir)
	require.Equal(t, exitFailed, got.code)
	require.Contains(t, got.stderr, "holds 2 documents and none of this folder")
	require.Contains(t, got.stderr, "1 documents belong to --folder "+testFolder.String()+` --doc-type "document"`)
	require.Empty(t, snapshot(t, dir))

	got = s.run(t, "init", "--collection", "handbook", "--folder", testFolder.String(), dir)
	require.Equal(t, exitInStep, got.code, got.stderr)
	require.Contains(t, got.stdout, "holds 1 documents of this folder")
	read, err := readSettings(openFolder(t, dir))
	require.NoError(t, err)
	require.Equal(t, testFolder, read.Folder)
}

func TestCommandLine(t *testing.T) {
	dir := preparedFolder(t)
	for name, tc := range map[string]struct {
		args    []string
		code    int
		message string
	}{
		"nothing":            {nil, exitFailed, "Exit status"},
		"unknown command":    {[]string{"sync", dir}, exitFailed, "Exit status"},
		"help":               {[]string{"--help"}, exitInStep, "Exit status"},
		"help of a command":  {[]string{"plan", "--help"}, exitInStep, "Exit status"},
		"no folder":          {[]string{"plan"}, exitFailed, "name one folder"},
		"option after it":    {[]string{"plan", dir, "--json"}, exitFailed, "name one folder"},
		"unknown option":     {[]string{"plan", "--all", dir}, exitFailed, "all"},
		"negative number":    {[]string{"plan", "--delete-up-to", "-1", dir}, exitFailed, "must not be negative"},
		"no size":            {[]string{"plan", "--max-file-bytes", "0", dir}, exitFailed, "must be positive"},
		"absent folder":      {[]string{"plan", filepath.Join(dir, "absent")}, exitFailed, "absent"},
		"init, no name":      {[]string{"init", t.TempDir()}, exitFailed, "collection must have a name"},
		"init, wrong folder": {[]string{"init", "--collection", "a", "--folder", "x", t.TempDir()}, exitFailed, "folder"},
	} {
		t.Run(name, func(t *testing.T) {
			var s service
			got := s.run(t, tc.args...)
			require.Equal(t, tc.code, got.code)
			require.Contains(t, got.stdout+got.stderr, tc.message)
			require.Empty(t, s.requests)
		})
	}
}

func TestConnectChecksTheEnvironment(t *testing.T) {
	for name, tc := range map[string]struct {
		env     map[string]string
		message string
	}{
		"no address":     {map[string]string{}, "QUARRY_URL is required"},
		"no port":        {map[string]string{"QUARRY_URL": "localhost"}, "host:port"},
		"another scheme": {map[string]string{"QUARRY_URL": (&url.URL{Scheme: "ftp", Host: "localhost"}).String()}, "QUARRY_URL"},
		"broken token":   {map[string]string{"QUARRY_URL": "localhost:1", "QUARRY_SERVICE_TOKEN": "a b"}, "QUARRY_SERVICE_TOKEN"},
		"long timeout":   {map[string]string{"QUARRY_URL": "localhost:1", "QUARRY_TIMEOUT": "11m"}, "QUARRY_TIMEOUT"},
		"host and port":  {map[string]string{"QUARRY_URL": "localhost:1", "QUARRY_SERVICE_TOKEN": " a\n", "QUARRY_TIMEOUT": "10m"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			api, _, err := connect(func(key string) string { return tc.env[key] })
			if tc.message == "" {
				require.NoError(t, err)
				require.NotNil(t, api)
				return
			}
			require.ErrorContains(t, err, tc.message)
		})
	}
}

func TestOneRequestHasALimit(t *testing.T) {
	address, unmount := mount(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			_, _ = w.Write([]byte(`{"deletion_mode":"active"}`))
		}
	}))
	defer unmount()
	api, _, err := connect(func(name string) string {
		return map[string]string{"QUARRY_URL": address, "QUARRY_TIMEOUT": "1s"}[name]
	})
	require.NoError(t, err)
	_, err = api.GetDeletionMode(t.Context())
	require.Error(t, err)
}
