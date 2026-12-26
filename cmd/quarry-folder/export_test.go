package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// ingestText stores a text that was sent as JSON.
func (s *service) ingestText(r *http.Request) (status int, body any) {
	var request client.IngestRequest
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&request); err != nil {
		return http.StatusBadRequest, refusal("validation", err.Error())
	}
	if s.find(request.DocumentID) >= 0 {
		return http.StatusConflict, refusal("conflict", "document_id already exists with different content")
	}
	s.add(request.DocumentID, request.Collection, request.DocType, statusProcessing, request.Metadata)
	s.documents[s.find(request.DocumentID)]["text"] = request.Content
	return http.StatusAccepted, map[string]string{"document_id": request.DocumentID, "status": statusProcessing}
}

// archive is a service with a bucket for original files.
type archive struct {
	service
	bucket *httptest.Server
	// signed is the number of addresses given out, and expired that of the first ones that do not work.
	signed, expired int
	downloads       atomic.Int32
}

func newArchive(t *testing.T) *archive {
	t.Helper()
	a := &archive{}
	a.bucket = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, values := range r.Header {
			if strings.Contains(strings.Join(values, " "), testToken) || strings.HasPrefix(name, "X-") {
				t.Errorf("the bucket sees the header %s", name)
			}
		}
		a.downloads.Add(1)
		if r.URL.Query().Get("signature") == "expired" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		a.lock.Lock()
		defer a.lock.Unlock()
		_, _ = w.Write([]byte(a.documents[a.find(filepath.Base(r.URL.Path))]["text"].(string)))
	}))
	t.Cleanup(a.bucket.Close)
	a.before = a.contents
	return a
}

// contents answers requests for files and stored text.
func (a *archive) contents(w http.ResponseWriter, r *http.Request) bool {
	rest, one := strings.CutPrefix(r.URL.Path, "/documents/")
	id, kind, ok := strings.Cut(rest, "/")
	if !one || !ok || r.Header.Get("X-Service-Token") != testToken {
		return false
	}
	i := a.find(id)
	if i < 0 || kind == "file" && a.documents[i]["s3_key"] == nil {
		return refuse(http.MethodGet, "/", http.StatusNotFound, `{"error":"not_found","message":"document not found"}`)(w, r)
	}
	if kind == "text" {
		text := a.documents[i]["text"].(string)
		w.Header().Set("ETag", `"`+digestOf([]byte(text))+`"`)
		w.Header().Set("X-Document-Incarnation", a.documents[i]["incarnation"].(string))
		_, _ = w.Write([]byte(text))
		return true
	}
	a.signed++
	signature := "secret"
	if a.signed <= a.expired {
		signature = "expired"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"url": a.bucket.URL + "/" + id + "?signature=" + signature, "expires_in": 900})
	return true
}

// put stores a document. One with a file name has an original file.
func (a *archive) put(n int, name, text string, metadata map[string]any) string {
	id := fmt.Sprintf("%08d-0000-4000-8000-000000000000", n)
	a.add(id, "handbook", "contract", statusCompleted, metadata)
	d := a.documents[a.find(id)]
	d["text"] = text
	if name != "" {
		d["file_name"], d["s3_key"] = name, "documents/contract/"+id
	}
	return id
}

// stored returns what an import has to keep of every document.
func (s *service) stored() []string {
	var all []string
	for _, d := range s.documents {
		metadata, _ := json.Marshal(metadataMap(d))
		all = append(all, fmt.Sprintf("%v %v %q %v %q %s %v", d["document_id"], d["collection"], d["file_name"], d["doc_type"], d["text"], metadata, d["status"]))
	}
	return all
}

// awkwardNames are names that a file system refuses, changes or takes for another one.
var awkwardNames = []string{
	"Plan.pdf", "Plan.pdf", "plan.pdf", "Caf\u00e9.md", "Cafe\u0301.md", "..", `..\..\up.txt`, "CON", "nul.txt", "a:b.txt", "end. ",
	".hidden", "two\nlines.txt", "\u202etxt.exe", `"quoted" <&> 100%.md`, strings.Repeat("\u00e9", 510) + ".md", strings.Repeat("x", 1024),
}

func TestExportAndImportKeepEveryDocument(t *testing.T) {
	from := newArchive(t)
	for i, name := range awkwardNames {
		from.put(i+1, name, fmt.Sprintf("file %d", i), map[string]any{"number": 1.5, "source_file": name})
	}
	from.put(100, "", "text without a file\r\n", nil)
	from.add(uuid.NewString(), "another", "contract", statusCompleted, nil)
	dir := filepath.Join(t.TempDir(), "copy") + string(filepath.Separator)

	got := from.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, result{exitInStep, "Collection handbook: 18 copied, 0 unchanged, 0 waiting, 0 errors, 0 deleted meanwhile, 0 files left over.\n", ""}, got)
	require.EqualValues(t, len(awkwardNames), from.downloads.Load())
	first := snapshot(t, dir)
	require.Len(t, first, 19)
	if runtime.GOOS != "windows" {
		require.NoError(t, filepath.WalkDir(dir, func(name string, entry fs.DirEntry, _ error) error {
			info, err := entry.Info()
			require.NoError(t, err)
			require.Zero(t, info.Mode().Perm()&0o077, "only the owner can read %s", name)
			return nil
		}))
	}
	require.True(t, strings.HasPrefix(first[listName], `{"version":1,"collection":"handbook","complete":true }`+"\n"))
	require.NotContains(t, first[listName], "secret")
	for name := range first {
		require.LessOrEqual(t, len(filepath.Base(name)), 200)
	}

	from.requests = nil
	got = from.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, result{exitInStep, "Collection handbook: 0 copied, 18 unchanged, 0 waiting, 0 errors, 0 deleted meanwhile, 0 files left over.\n", ""}, got)
	require.Equal(t, []string{"GET /documents", "GET /documents"}, from.requests, "a second export checks the source, lists it and downloads nothing")
	require.Equal(t, first, snapshot(t, dir))

	var to service
	got = to.run(t, "import", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Equal(t, "Collection handbook: 18 imported, 0 already there (content not compared), 0 not in the copy, 0 errors.\n", got.stdout)
	require.Equal(t, slices.DeleteFunc(from.stored(), func(d string) bool { return strings.Contains(d, " another ") }), to.stored())

	to.requests = nil
	got = to.run(t, "import", dir)
	require.Equal(t, result{exitInStep, "Collection handbook: 0 imported, 18 already there (content not compared), 0 not in the copy, 0 errors.\n", ""}, got)
	require.Empty(t, to.writes(), "a second import uploads nothing")
	require.Equal(t, first, snapshot(t, dir))
}

func TestExportOfDocumentsWithoutACollection(t *testing.T) {
	from := newArchive(t)
	id := from.put(1, "", "alone", nil)
	from.documents[0]["collection"] = ""
	from.put(2, "", "of a collection", nil)
	dir := t.TempDir()
	require.Equal(t, exitInStep, from.run(t, "export", "--collection", "", dir).code)
	var to service
	require.Equal(t, exitInStep, to.run(t, "import", dir).code)
	require.Len(t, to.documents, 1)
	require.Equal(t, id, to.documents[0]["document_id"])
	require.Empty(t, to.documents[0]["collection"])
}

// TestExportAndImportAfterAStop ends both commands after every possible number of
// looks at the context. The next run has to give what an undisturbed one gives.
func TestExportAndImportAfterAStop(t *testing.T) {
	from := newArchive(t)
	for i := range 4 {
		from.put(i+1, []string{"a.md", ""}[i%2], fmt.Sprintf("text %d", i), map[string]any{"n": i})
	}
	export := func(ctx context.Context, dir string) result {
		return from.runWith(ctx, t, testToken, "export", "--collection", "handbook", dir)
	}
	whole := t.TempDir()
	require.Equal(t, exitInStep, export(t.Context(), whole).code)
	want := snapshot(t, whole)
	stops := 0
	for looks := 1; ; looks++ {
		dir := t.TempDir()
		got := export(endAfter(t.Context(), looks), dir)
		if got.code == exitInStep {
			break
		}
		stops++
		require.NotContains(t, snapshot(t, dir), listName, "a list is only there when it is finished")
		// A process that is killed can leave half a line and half a file.
		if journal, err := openFolder(t, dir).OpenFile(journalName, os.O_APPEND|os.O_WRONLY, 0); err == nil {
			_, err = journal.WriteString(`{"document_id":"0000`)
			require.NoError(t, err)
			require.NoError(t, journal.Close())
			writeFile(t, dir, "files/"+from.documents[3]["document_id"].(string)+".part", "half")
		}
		done := strings.Count(snapshot(t, dir)[journalName], `"path"`)
		got = export(t.Context(), dir)
		require.Equal(t, exitInStep, got.code, got.stderr)
		require.Contains(t, got.stdout, fmt.Sprintf(" %d copied, %d unchanged,", 4-done, done), "finished files are not copied again")
		require.Equal(t, want, snapshot(t, dir))
	}
	require.Greater(t, stops, 8)

	for last := 1; ; last++ {
		var to service
		ctx, stop := context.WithCancel(t.Context())
		to.before = func(http.ResponseWriter, *http.Request) bool {
			if len(to.requests) == last {
				stop()
			}
			return false
		}
		code := to.runWith(ctx, t, testToken, "import", whole).code
		ended := ctx.Err() == nil
		stop()
		if ended {
			require.Equal(t, exitInStep, code)
			require.Greater(t, last, 8)
			break
		}
		to.before = nil
		got := to.run(t, "import", whole)
		require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
		require.Equal(t, from.stored(), to.stored())
	}
}

func TestExportContinuesAfterSeveralStops(t *testing.T) {
	a := newArchive(t)
	ids := []string{a.put(1, "a.md", "one", nil), a.put(2, "b.md", "two", nil), a.put(3, "c.md", "three", nil)}
	dir := t.TempDir()
	for _, id := range ids[1:] {
		ctx, stop := context.WithCancel(t.Context())
		a.before = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/documents/"+id+"/file" {
				stop()
			}
			return a.contents(w, r)
		}
		got := a.runWith(ctx, t, testToken, "export", "--collection", "handbook", dir)
		stop()
		require.Equal(t, exitDifferent, got.code)
		require.Contains(t, got.stderr, "the next one continues")
		// The process was killed while it wrote a line.
		writeFile(t, dir, journalName, snapshot(t, dir)[journalName]+`{"document_id":"0000`)
	}
	a.before = a.contents
	require.Contains(t, a.run(t, "export", "--collection", "handbook", dir).stdout, "1 copied, 2 unchanged")
}

func TestExportWhileTheCollectionChanges(t *testing.T) {
	a := newArchive(t)
	a.expired = 1
	expired := a.put(1, "a.md", "after a second address", nil)
	deleted := a.put(2, "b.md", "deleted", nil)
	replaced := a.put(3, "c.md", "old", nil)
	text := a.put(4, "", "replaced text", nil)
	failed := a.put(5, "e.md", "", nil)
	a.documents[4]["status"], a.documents[4]["last_error"] = statusFailed, "no \x1b[2Janswer"
	waiting := a.put(6, "f.md", "", nil)
	a.documents[5]["status"] = statusProcessing
	missing := a.put(7, "g.md", "", nil)
	a.before = func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/documents/" + deleted + "/file":
			if i := a.find(deleted); i >= 0 {
				a.documents = slices.Delete(a.documents, i, i+1)
			}
		case "/documents/" + replaced + "/file", "/documents/" + text + "/text":
			a.documents[a.find(strings.Split(r.URL.Path, "/")[2])]["incarnation"] = uuid.NewString()
		case "/documents/" + missing + "/file":
			return refuse(http.MethodGet, "/", http.StatusNotFound, `{"error":"not_found","message":"no file stored for this document"}`)(w, r)
		}
		return a.contents(w, r)
	}
	dir := t.TempDir()
	got := a.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, exitDifferent, got.code)
	changed := "the document changed during the run; the next run copies it"
	require.Equal(t, "error    c.md ("+changed+"; "+replaced+")\n"+
		"error    text ("+changed+"; "+text+")\n"+
		"error    e.md (\"the service could not process the document: no \\x1b[2Janswer\"; "+failed+")\n"+
		"waiting  f.md (the service is processing the document; the next run copies it; "+waiting+")\n"+
		"error    g.md (404 not_found: no file stored for this document; "+missing+")\n"+
		"Collection handbook: 1 copied, 0 unchanged, 1 waiting, 4 errors, 1 deleted meanwhile, 0 files left over.\n", got.stdout)
	files := snapshot(t, dir)
	require.Equal(t, "after a second address", files["files/"+expired+"-a.md"])
	require.Contains(t, files[listName], `"complete":false}`)
	require.NotContains(t, files[listName], deleted)

	var to service
	got = to.run(t, "import", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "missing  c.md (the copy has no file: "+changed)
	require.Contains(t, got.stdout, "1 imported, 0 already there (content not compared), 5 not in the copy, 0 errors.")

	// The next run copies the rest, and names a file whose document is gone.
	a.before = a.contents
	a.documents[a.find(failed)]["status"], a.documents[a.find(waiting)]["status"] = statusCompleted, statusCompleted
	a.documents = slices.Delete(a.documents, a.find(expired), a.find(expired)+1)
	got = a.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, exitInStep, got.code, got.stdout)
	require.Contains(t, got.stdout, "left     files/"+expired+"-a.md (not in the collection any more")
	require.Contains(t, snapshot(t, dir), "files/"+expired+"-a.md", "no local file is deleted")
}

// TestExportNamesNoFileOfTheListAsLeft stores another content under an ID, with a
// name that some file systems take for the old one.
func TestExportNamesNoFileOfTheListAsLeft(t *testing.T) {
	for old, name := range map[string]string{"Plan.pdf": "plan.pdf", "Caf\u00e9.md": "Cafe\u0301.md"} {
		from := newArchive(t)
		id := from.put(1, old, "old", map[string]any{})
		from.put(2, "same.md", "same", map[string]any{})
		dir := t.TempDir()
		require.Equal(t, exitInStep, from.run(t, "export", "--collection", "handbook", dir).code)
		from.documents[0]["incarnation"], from.documents[0]["file_name"], from.documents[0]["text"] = uuid.NewString(), name, "new"
		got := from.run(t, "export", "--collection", "handbook", dir)
		require.Contains(t, got.stdout, "1 copied, 1 unchanged")
		if strings.HasPrefix(got.stdout, "left ") {
			require.NoError(t, os.Remove(filepath.Join(dir, "files", id+"-"+old)))
		}
		var to service
		got = to.run(t, "import", dir)
		require.Equal(t, exitInStep, got.code, got.stdout)
		require.Equal(t, from.stored(), to.stored())
	}
}

// TestExportNamesNoOldFileOfAListedDocumentAsLeft has a document that failed after
// it was stored again. Its old file is then the only copy of anything.
func TestExportNamesNoOldFileOfAListedDocumentAsLeft(t *testing.T) {
	a := newArchive(t)
	id := a.put(1, "a.md", "old", nil)
	a.put(2, "same.md", "same", nil)
	dir := t.TempDir()
	require.Equal(t, exitInStep, a.run(t, "export", "--collection", "handbook", dir).code)
	a.documents[0]["incarnation"], a.documents[0]["status"] = uuid.NewString(), statusFailed
	got := a.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, exitDifferent, got.code)
	require.NotContains(t, got.stdout, "delete it")
	require.Contains(t, got.stdout, "kept     quarry-export.jsonl.old (the last list; 1 of its documents")
	require.Equal(t, "old", snapshot(t, dir)["files/"+id+"-a.md"])
}

// TestExportFromAnotherInstallation repeats an export after a part of the copy was imported,
// with the address of the target. That installation has the same collection and IDs.
func TestExportFromAnotherInstallation(t *testing.T) {
	from, to := newArchive(t), newArchive(t)
	ids := make([]string, 3)
	for i, name := range []string{"a.md", "b.md", "c.md"} {
		ids[i] = from.put(i+1, name, name, map[string]any{"n": i})
	}
	to.put(1, "a.md", "a.md", map[string]any{"n": 0})
	dir := t.TempDir()
	export := func(a *archive, options ...string) result {
		return a.run(t, append(append([]string{"export", "--collection", "handbook"}, options...), dir)...)
	}
	require.Equal(t, exitInStep, export(from).code)
	want := snapshot(t, dir)

	got := export(to)
	require.Equal(t, exitFailed, got.code)
	require.Empty(t, got.stdout)
	require.Contains(t, got.stderr, "nothing was changed: none of the documents in the collection \"handbook\" is stored as this copy has it (1 looked at)")
	require.Contains(t, got.stderr, "--new-source")
	require.Equal(t, want, snapshot(t, dir))

	got = export(to, "--new-source")
	require.Equal(t, exitInStep, got.code, got.stderr)
	require.Equal(t, "kept     quarry-export.jsonl.old (the last list; 2 of its documents are not in the new one or have no file there)\n"+
		"left     files/"+ids[1]+"-b.md (not in the collection any more; quarry-export.jsonl.old still names it)\n"+
		"left     files/"+ids[2]+"-c.md (not in the collection any more; quarry-export.jsonl.old still names it)\n"+
		"Collection handbook: 1 copied, 0 unchanged, 0 waiting, 0 errors, 0 deleted meanwhile, 2 files left over.\n", got.stdout)
	require.Equal(t, want[listName], snapshot(t, dir)[oldListName])
	require.NotContains(t, export(to).stdout, "delete it", "a later run that lacks nothing leaves the kept list and its files")
	require.Equal(t, want[listName], snapshot(t, dir)[oldListName])

	// Without its list, nobody knows what the files are.
	damaged := want[listName][:len(want[listName])-20]
	writeFile(t, dir, oldListName, damaged)
	got = export(to)
	require.Contains(t, got.stdout, "quarry-export.jsonl.old cannot be read, so it may still name it")
	require.NotContains(t, got.stdout, "delete it")
	writeFile(t, dir, oldListName, want[listName])

	// The first source is known from the kept list.
	got = export(from)
	require.Equal(t, exitInStep, got.code, got.stderr)
	require.Equal(t, want[listName], snapshot(t, dir)[listName])
}

// TestExportGoesOnWithoutIncarnations reads a list that names none, as an old service gave it.
func TestExportGoesOnWithoutIncarnations(t *testing.T) {
	a := newArchive(t)
	a.put(1, "a.md", "text", nil)
	dir := t.TempDir()
	require.Equal(t, exitInStep, a.run(t, "export", "--collection", "handbook", dir).code)
	writeFile(t, dir, listName, regexp.MustCompile(`"incarnation":"[^"]*",`).ReplaceAllString(snapshot(t, dir)[listName], ""))
	got := a.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, exitInStep, got.code, got.stderr)
	require.Contains(t, got.stdout, "1 copied, 0 unchanged")
}

// TestExportThatStopsKeepsTheLastList ends a run that lacks a document after every possible
// number of looks at the context.
func TestExportThatStopsKeepsTheLastList(t *testing.T) {
	a := newArchive(t)
	for i := range 3 {
		a.put(i+1, "a.md", fmt.Sprintf("text %d", i), nil)
	}
	first := t.TempDir()
	require.Equal(t, exitInStep, a.run(t, "export", "--collection", "handbook", first).code)
	want := snapshot(t, first)
	a.documents = a.documents[1:]
	a.documents[0]["incarnation"] = uuid.NewString()
	for looks := 1; ; looks++ {
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, filesName), 0o700))
		for name, text := range want {
			writeFile(t, dir, name, text)
		}
		got := a.runWith(endAfter(t.Context(), looks), t, testToken, "export", "--collection", "handbook", dir)
		if got.code == exitInStep {
			require.Equal(t, want[listName], snapshot(t, dir)[oldListName])
			require.Greater(t, looks, 3, "the run was stopped at several places")
			return
		}
		require.Equal(t, want[listName], snapshot(t, dir)[listName])
	}
}

func TestExportThatFindsNothingKeepsTheCopy(t *testing.T) {
	a := newArchive(t)
	a.put(1, "a.md", "text", nil)
	dir := t.TempDir()
	require.Equal(t, exitInStep, a.run(t, "export", "--collection", "handbook", dir).code)
	want := snapshot(t, dir)
	got := newArchive(t).run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, exitFailed, got.code)
	require.Empty(t, got.stdout)
	require.Contains(t, got.stderr, `the service has no document of the collection "handbook", so nothing was copied or replaced`)
	require.Equal(t, want[listName], snapshot(t, dir)[listName])
	require.Contains(t, a.run(t, "export", "--collection", "handbook", dir).stdout, "0 copied, 1 unchanged")
	require.Equal(t, want, snapshot(t, dir))
}

func TestTwoExportsInOneFolder(t *testing.T) {
	first, second := newArchive(t), newArchive(t)
	for i, name := range []string{"a.md", "b.md", "c.md"} {
		id := first.put(i+1, name, name, nil)
		second.put(i+1, name, name, nil)
		second.documents[i]["incarnation"] = first.documents[i]["incarnation"]
		if name == "c.md" {
			second.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/documents/"+id+"/file" {
					return refuse(http.MethodGet, "/", http.StatusUnauthorized, `{"error":"unauthorized","message":"stop here"}`)(w, r)
				}
				return second.contents(w, r)
			}
		}
	}
	dir, begun := t.TempDir(), false
	first.before = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/file") && !begun {
			begun = true
			if code := second.run(t, "export", "--collection", "handbook", dir).code; code != exitDifferent {
				t.Errorf("the second run ended with %d", code)
			}
		}
		return first.contents(w, r)
	}
	got := first.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stderr, "another export writes into the same folder")
	require.NotContains(t, snapshot(t, dir), listName, "the list of the second run is not complete")
	require.Equal(t, exitInStep, first.run(t, "export", "--collection", "handbook", dir).code)
	require.Len(t, snapshot(t, dir), 4)
}

func TestExportRepairsADamagedFile(t *testing.T) {
	a := newArchive(t)
	id := a.put(1, "a.md", "right", nil)
	dir := t.TempDir()
	require.Equal(t, exitInStep, a.run(t, "export", "--collection", "handbook", dir).code)
	writeFile(t, dir, "files/"+id+"-a.md", "wrong")
	got := a.run(t, "export", "--collection", "handbook", dir)
	require.Contains(t, got.stdout, "1 copied, 0 unchanged")
	require.Equal(t, "right", snapshot(t, dir)["files/"+id+"-a.md"])
}

func TestExportWithoutTheTextRoute(t *testing.T) {
	for name, tc := range map[string]struct {
		status       int
		body, reason string
	}{
		"off":         {http.StatusForbidden, `{"error":"forbidden","message":"set DOCUMENT_TEXT_DOWNLOAD"}`, "403 forbidden: set DOCUMENT_TEXT_DOWNLOAD"},
		"old service": {http.StatusNotFound, "404 page not found", "the service is too old to return stored text"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newArchive(t)
			a.put(1, "", "one", nil)
			a.put(2, "", "two", nil)
			a.put(3, "c.md", "three", nil)
			asked := 0
			a.before = func(w http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/text") {
					asked++
					return refuse(http.MethodGet, "/", tc.status, tc.body)(w, r)
				}
				return a.contents(w, r)
			}
			got := a.run(t, "export", "--collection", "handbook", t.TempDir())
			require.Equal(t, exitDifferent, got.code)
			require.Equal(t, 1, asked)
			require.Equal(t, 2, strings.Count(got.stdout, tc.reason))
			require.Contains(t, got.stdout, "1 copied, 0 unchanged, 0 waiting, 2 errors")
		})
	}
}

func TestExportRefusals(t *testing.T) {
	other := t.TempDir()
	writeFile(t, other, "notes.md", "mine")
	copied := t.TempDir()
	a := newArchive(t)
	a.put(1, "a.md", "text", nil)
	misspelled := a.run(t, "export", "--collection", "hand-book", copied)
	require.Equal(t, exitFailed, misspelled.code)
	require.Contains(t, misspelled.stderr, `no document of the collection "hand-book"`)
	require.Equal(t, exitInStep, a.run(t, "export", "--collection", "handbook", copied).code, "the folder is still free")
	for want, args := range map[string][]string{
		"--collection is required":         {t.TempDir()},
		"is not empty":                     {"--collection", "handbook", other},
		`has a copy of the collection "ha`: {"--collection", "other", copied},
		"name one folder":                  {"--collection", "handbook"},
	} {
		got := a.run(t, append([]string{"export"}, args...)...)
		require.Equal(t, exitFailed, got.code)
		require.Contains(t, got.stderr, want)
	}
	require.Equal(t, map[string]string{"notes.md": "mine"}, snapshot(t, other))
	a.grants = true
	for _, args := range [][]string{{"export", "--collection", "handbook", t.TempDir()}, {"import", copied}} {
		got := a.run(t, args...)
		require.Equal(t, exitFailed, got.code)
		require.Contains(t, got.stderr, "AUTHZ_MODE=grants")
	}
}

// A table without its original file is copied as a file that names its separator, under its
// true name, so that the import stores a table again.
func TestExportOfATableWithoutItsFile(t *testing.T) {
	from := newArchive(t)
	id := from.put(1, "", "a,b\tc\n1,5;2\t3", nil)
	d := from.documents[from.find(id)]
	d["file_name"], d["file_type"] = "prices.csv", typeOfTables
	dir := filepath.Join(t.TempDir(), "copy")
	got := from.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Equal(t, "sep=\t\na,b\tc\n1,5;2\t3", snapshot(t, dir)[filesName+"/"+id+"-prices.csv"])

	var to service
	got = to.run(t, "import", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Equal(t, "prices.csv", to.documents[0]["file_name"])
	require.Equal(t, "sep=\t\na,b\tc\n1,5;2\t3", to.documents[0]["text"])
}

// A workbook without its original file is copied as a workbook under its true name. If the file
// would not be read as the same tables, the text is copied, and a line says why.
func TestExportOfAWorkbookWithoutItsFile(t *testing.T) {
	rows := [][]string{{"Town", "Price"}, {"Aach", "1.5"}}
	notes := [][]string{{"Town", "Note"}, {"Aach", strings.Repeat("a", 32768)}}
	stored := domain.FormatSheets([]domain.SheetTable{{Name: "S", Titles: []string{"in EUR"}, Rows: rows}, {Name: "S (2)", Rows: rows}})
	other := domain.FormatSheets([]domain.SheetTable{{Name: "S", Rows: notes}})
	from := newArchive(t)
	id, second := from.put(1, "", stored, nil), from.put(2, "", other, nil)
	for i, name := range map[string]string{id: "prices.xlsx", second: "notes.xlsx"} {
		d := from.documents[from.find(i)]
		d["file_name"], d["file_type"] = name, typeOfWorkbooks
	}
	dir := filepath.Join(t.TempDir(), "copy")
	got := from.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Contains(t, got.stdout, "notes.xlsx (copied as text and not as a workbook: a cell has more than 32767 characters, which Excel does not take; "+second+")")
	require.NotContains(t, got.stdout, "prices.xlsx")

	files := snapshot(t, dir)
	require.Equal(t, other, files[filesName+"/"+second+".txt"])
	text, err := extractor.New(extractor.FileTypeXLSX).Extract(t.Context(), strings.NewReader(files[filesName+"/"+id+"-prices.xlsx"]))
	require.NoError(t, err)
	require.Equal(t, stored, text)
}

// A text or a workbook of OpenDocument without its original file is copied as text, whatever its name.
func TestExportOfOpenDocumentWithoutItsFileIsText(t *testing.T) {
	book := domain.FormatSheets([]domain.SheetTable{{Name: "S", Rows: [][]string{{"Town", "Price"}, {"Aach", "1.5"}}}})
	from := newArchive(t)
	sheet, letter := from.put(1, "", book, nil), from.put(2, "", "A letter about the prices.", nil)
	for id, named := range map[string][2]string{sheet: {"prices.ods", "ods"}, letter: {"letter.odt", "odt"}} {
		d := from.documents[from.find(id)]
		d["file_name"], d["file_type"] = named[0], named[1]
	}
	dir := filepath.Join(t.TempDir(), "copy")
	got := from.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	files := snapshot(t, dir)
	require.Equal(t, book, files[filesName+"/"+sheet+".txt"])
	require.Equal(t, "A letter about the prices.", files[filesName+"/"+letter+".txt"])
}

// A program before 0.17.0 does not know the type of a workbook and copies its text. The first export stands for it.
func TestExportReplacesTheTextOfAnOlderProgram(t *testing.T) {
	from := newArchive(t)
	id := from.put(1, "", domain.FormatSheets([]domain.SheetTable{{Name: "S", Rows: [][]string{{"Town", "Price"}, {"Aach", "1.5"}}}}), nil)
	stored := from.documents[from.find(id)]
	stored["file_name"], stored["file_type"] = "prices.xlsx", "a type of a later release"
	dir := filepath.Join(t.TempDir(), "copy")
	require.Equal(t, exitInStep, from.run(t, "export", "--collection", "handbook", dir).code)

	stored["file_type"] = typeOfWorkbooks
	require.Equal(t, exitInStep, from.run(t, "export", "--collection", "handbook", dir).code)
	var workbooks int
	for name := range snapshot(t, dir) {
		if strings.HasSuffix(name, ".xlsx") {
			workbooks++
		}
	}
	require.Equal(t, 1, workbooks, "the workbook stayed text")

	var to service
	require.Equal(t, exitInStep, to.run(t, "import", dir).code)
	require.Equal(t, "prices.xlsx", to.documents[0]["file_name"])
}
