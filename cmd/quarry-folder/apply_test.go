package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// paths returns "path=text" of every document of the test folder, sorted.
func (s *service) paths() []string {
	found := []string{}
	for _, d := range s.documents {
		metadata, _ := d["metadata"].(map[string]any)
		var path string
		switch m := metadata[markField].(type) {
		case mark:
			path = m.Path
		case map[string]any:
			path, _ = m["path"].(string)
		default:
			continue
		}
		found = append(found, path+"="+d["text"].(string))
	}
	slices.Sort(found)
	return found
}

// writes returns the requests that can change something.
func (s *service) writes() []string {
	return slices.DeleteFunc(slices.Clone(s.requests), func(r string) bool { return strings.HasPrefix(r, "GET ") })
}

func TestApplyBringsTheServiceInStep(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "same.md", "same")
	writeFile(t, dir, "changed.md", "new text")
	writeFile(t, dir, "sub/new.md", "new file")
	writeFile(t, dir, "sub/moved.md", "moved")
	var s service
	s.store(testFolder, "same.md", "same")
	old := s.store(testFolder, "changed.md", "old text")
	moved := s.store(testFolder, "old.md", "moved")
	s.add("49485ecf-d9d8-538b-852e-eda5274f7725", "handbook", "document", statusCompleted, nil)
	before := snapshot(t, dir)

	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stderr)
	require.Equal(t, []string{"changed.md=new text", "same.md=same", "sub/moved.md=moved", "sub/new.md=new file"}, s.paths())
	require.Len(t, s.documents, 5, "the document of somebody else stays")
	require.Contains(t, got.stdout, "delete   changed.md (old version; "+old+")\n")
	require.Contains(t, got.stdout, "delete   old.md (moved; "+moved+")\n")
	require.Contains(t, got.stdout, "move     sub/moved.md (from old.md; ")
	require.Contains(t, got.stdout, "1 unchanged, 1 upload, 1 replace, 1 move, 2 delete, 1 skipped. Collection handbook: 1 documents of others.\n")
	require.Equal(t, before, snapshot(t, dir))

	s.requests = nil
	require.Equal(t, result{exitInStep, "4 unchanged, 1 skipped. Collection handbook: 1 documents of others.\n", ""}, s.run(t, "apply", dir))
	require.Empty(t, s.writes())
}

func TestApplySendsWhatTheSettingsSay(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, writeSettings(openFolder(t, dir), settings{Version: 1, Folder: testFolder, Collection: "handbook", DocType: "contract", Metadata: map[string]any{"department": "legal", "year": 2026}}))
	writeFile(t, dir, "sub/a.md", "test")
	var s service
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Len(t, s.documents, 1)
	d := s.documents[0]
	require.Equal(t, testMark().documentID("handbook", "contract").String(), d["document_id"])
	require.Equal(t, "a.md", d["file_name"])
	require.Equal(t, map[string]any{
		"department": "legal", "year": 2026.0,
		markField: map[string]any{"folder": testFolder.String(), "path": "sub/a.md", "sha256": testMark().SHA256, "copy": 0.0, "fields": []any{"department", "year"}},
	}, d["metadata"])
}

func TestApplyKeepsTheOldVersionWhenTheNewOneFails(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "new")
	writeFile(t, dir, "b.md", "other")
	s := service{refuse: func(name string) string { return map[string]string{"a.md": "no answer of the model"}[name] }}
	s.store(testFolder, "a.md", "old")
	for range 2 {
		got := s.run(t, "apply", dir)
		require.Equal(t, exitDifferent, got.code)
		require.Contains(t, got.stdout, "error    a.md (the service could not process it: no answer of the model; ")
		require.Equal(t, []string{"a.md=new", "a.md=old", "b.md=other"}, s.paths())
	}
	require.Equal(t, []string{"POST /ingest", "POST /ingest", "POST /ingest"}, s.writes(), "a failed file is sent once in each run")

	s.refuse = nil
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Equal(t, []string{"a.md=new", "b.md=other"}, s.paths())
}

func TestApplyKeepsTheOldVersionWhenTheNewOneIsRefused(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "new")
	writeFile(t, dir, "b.md", "other")
	var s service
	s.store(testFolder, "a.md", "old")
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		if _, header, err := r.FormFile("file"); err != nil || header.Filename != "a.md" {
			return false
		}
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":"extraction","message":"document could not be parsed","code":"unparseable"}`))
		return true
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    a.md (422 extraction: document could not be parsed (extraction code unparseable))")
	require.Equal(t, []string{"a.md=old", "b.md=other"}, s.paths())
}

func TestApplyKeepsTheOldVersionAtTheTimeLimit(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "new")
	s := service{slow: true, before: noAnswer(http.MethodGet, "/documents/")}
	s.store(testFolder, "a.md", "old")
	got := s.run(t, "apply", "--time-limit", "1s", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    a.md (still being processed at the time limit; ")
	require.Equal(t, []string{"a.md=new", "a.md=old"}, s.paths())

	s.slow, s.before, s.requests = false, nil, nil
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Equal(t, []string{"a.md=new"}, s.paths())
	require.Len(t, s.writes(), 1, "the next run only deletes the old version")
}

func TestApplyWaitsUntilTheServiceHasProcessedTheFiles(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "new")
	s := service{slow: true}
	s.store(testFolder, "a.md", "old")
	reads := 0
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/documents/") {
			reads++
			s.slow = reads < 4
		}
		return false
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout)
	require.Equal(t, "quarry-folder: waiting until the service has processed 1 documents\n", got.stderr)
	require.Equal(t, []string{"a.md=new"}, s.paths())
}

func TestApplyReportsFilesThatTheTimeLimitLeavesOut(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	writeFile(t, dir, "b.md", "two")
	s := service{before: noAnswer(http.MethodPost, "/ingest")}
	got := s.run(t, "apply", "--time-limit", "100ms", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    b.md (not sent before the time limit)")
	require.LessOrEqual(t, len(s.writes()), 1, "the first file uses up the time")
}

// The run can end while the program reads the file, just before the request.
func TestApplyDoesNotReportARequestThatItDidNotSend(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	s := service{active: true}
	a, folder := s.applier(t, dir)

	results, err := a.uploadAll(endAfter(t.Context(), 0), folder, []action{{Kind: actionUpload, Path: "a.md"}})
	require.NoError(t, err, "the time limit is no error")
	require.Empty(t, results)
	for looks := range 2 {
		_, err = a.deleteOne(endAfter(t.Context(), looks), folder, action{Path: "a.md", DocumentID: uuid.NewString(), incarnation: uuid.NewString()}, true)
		require.ErrorIs(t, err, errNotSent)
		require.NotErrorIs(t, err, errBegun, "a deletion that was not sent has not begun")
	}
	require.Empty(t, s.requests)
}

func TestApplyNamesABegunDeletionWhoseRepetitionIsNotSent(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	s := service{active: true, before: refuse(http.MethodDelete, "/", http.StatusInternalServerError, `{"error":"internal","message":"no"}`)}
	a, folder := s.applier(t, dir)
	ctx, end := context.WithCancel(t.Context())
	a.pause = func(context.Context, time.Duration) error {
		end()
		return nil
	}
	actions := []action{{Kind: actionDelete, Path: "a.md", DocumentID: uuid.NewString(), incarnation: uuid.NewString()}}
	_, _ = a.deleteAll(ctx, folder, actions)
	require.Contains(t, actions[0].Error, "repeat the deletion with X-Document-Incarnation "+actions[0].incarnation)
	require.Len(t, s.writes(), 1)
}

// applier returns what a run works with and the present content of a folder.
func (s *service) applier(t *testing.T, dir string) (*applier, contents) {
	t.Helper()
	address, unmount := mount(s)
	t.Cleanup(unmount)
	api, _, err := connect(func(name string) string {
		return map[string]string{"QUARRY_URL": address, "QUARRY_SERVICE_TOKEN": testToken}[name]
	})
	require.NoError(t, err)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	folder, err := readFolder(t.Context(), root, defaultMaxFileBytes, contents{})
	require.NoError(t, err)
	return &applier{caller: caller{api: api, pause: pause, notice: io.Discard}, settings: settings{Folder: testFolder, Collection: "handbook"}, root: root}, folder
}

// ending is a context that ends after a number of looks at it, so that no test depends on the clock.
type ending struct {
	context.Context
	end   context.CancelFunc
	looks int
}

func endAfter(ctx context.Context, looks int) *ending {
	ctx, end := context.WithCancel(ctx)
	if looks == 0 {
		end()
	}
	return &ending{ctx, end, looks}
}

func (e *ending) Err() error {
	if e.looks == 0 {
		return context.DeadlineExceeded
	}
	e.looks--
	if e.looks == 0 {
		e.end()
	}
	return nil
}

func TestApplyOnContentThatComesBack(t *testing.T) {
	for name, reserve := range map[string]bool{"free ID": false, "reserved ID": true} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			var s service
			writeFile(t, dir, "a.md", "one")
			require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
			first := s.documents[0]["document_id"].(string)
			writeFile(t, dir, "a.md", "two two")
			require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
			s.reserved = map[string]bool{first: reserve}
			writeFile(t, dir, "a.md", "one")
			require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
			require.Equal(t, []string{"a.md=one"}, s.paths())
			require.Equal(t, reserve, s.documents[0]["document_id"] != first)

			s.requests = nil
			require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
			require.Empty(t, s.writes())
		})
	}
}

func TestApplySendsAFailedCopyAgainUnderItsOwnID(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "sub/a.md", "test")
	m := testMark()
	m.Copy = 1
	id := m.documentID("handbook", "document").String()
	var s service
	s.add(id, "handbook", "document", statusFailed, map[string]any{markField: m})
	s.documents[0]["text"], s.documents[0]["file_name"] = "test", "a.md"
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Len(t, s.writes(), 1)
	require.Len(t, s.documents, 1)
	require.Equal(t, id, s.documents[0]["document_id"])
}

// Everybody who may upload can compute the ID of a high copy number and store a
// text there that fails.
func TestApplyIsNotBlockedByACopyOfSomebodyElse(t *testing.T) {
	for name, failed := range map[string]bool{"new file": false, "file that failed before": true} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFile(t, dir, "sub/a.md", "test")
			var s service
			add := func(number int, text string) string {
				m := testMark()
				m.Copy = number
				id := m.documentID("handbook", "document").String()
				s.add(id, "handbook", "document", statusFailed, map[string]any{markField: m})
				i := s.find(id)
				s.documents[i]["text"], s.documents[i]["file_name"] = text, "a.md"
				return id
			}
			crafted := add(maxCopies-1, "foreign")
			if failed {
				add(0, "test")
			}
			got := s.run(t, "apply", dir)
			require.Equal(t, exitInStep, got.code, got.stdout)
			require.Contains(t, got.stdout, "delete   sub/a.md (old version; "+crafted+")")
			require.Equal(t, []string{"sub/a.md=test"}, s.paths())
		})
	}
}

func TestApplyGivesUpWhenEveryIDIsTaken(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "sub/a.md", "test")
	s := service{reserved: map[string]bool{}}
	for number := range maxCopies {
		m := testMark()
		m.Copy = number
		s.reserved[m.documentID("handbook", "document").String()] = true
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    sub/a.md (the service refused 5 document IDs for this content)")
	require.Len(t, s.writes(), maxCopies)
}

func TestApplyTwiceAtTheSameTimeStoresEachFileOnce(t *testing.T) {
	dir := preparedFolder(t)
	for i := range 60 {
		writeFile(t, dir, strconv.Itoa(i)+".md", "text "+strconv.Itoa(i))
	}
	var s service
	codes := make(chan int, 2)
	for range 2 {
		go func() { codes <- s.run(t, "apply", dir).code }()
	}
	require.Equal(t, exitInStep, <-codes)
	require.Equal(t, exitInStep, <-codes)
	require.Len(t, s.documents, 60)
	require.Len(t, slices.Compact(s.paths()), 60)
}

func TestApplyCanBeInterruptedAndRepeated(t *testing.T) {
	dir := preparedFolder(t)
	for i := range 10 {
		writeFile(t, dir, strconv.Itoa(i)+".md", "text "+strconv.Itoa(i))
	}
	var s service
	ctx, cancel := context.WithCancel(t.Context())
	uploads := 0
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			uploads++
			if uploads == 4 {
				cancel()
			}
		}
		return false
	}
	got := s.runWith(ctx, t, testToken, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stderr, "context canceled")
	require.LessOrEqual(t, len(s.documents), 4)

	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Len(t, s.paths(), 10)
}

func TestApplyDoesNotSendAFileThatChangesDuringTheRun(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	writeFile(t, dir, "b.md", "first")
	var s service
	s.store(testFolder, "b.md", "old")
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			writeFile(t, dir, "b.md", "second")
		}
		return false
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    b.md (changed while it was read)")
	require.Equal(t, []string{"a.md=one", "b.md=old"}, s.paths())
}

// The folder can change while the service processes the files. The second look
// must see it, or two runs with different looks delete each other's versions.
func TestApplyLooksAgainBeforeItDeletes(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, dir string)
		output string
		stored []string
	}{
		"changed again": {
			func(t *testing.T, dir string) { writeFile(t, dir, "a.md", "third text") },
			"error    a.md (changed during the run; the next run sends it)",
			[]string{"a.md=new", "a.md=old", "new.md=moved"},
		},
		"the moved file is back": {
			func(t *testing.T, dir string) { writeFile(t, dir, "old.md", "moved") },
			"delete   a.md (old version; ",
			[]string{"a.md=new", "new.md=moved", "old.md=moved"},
		},
		"the moved file is gone": {
			func(t *testing.T, dir string) { require.NoError(t, os.Remove(filepath.Join(dir, "new.md"))) },
			"keep     old.md (removed, but files disappeared during this run; the next run decides; ",
			[]string{"a.md=new", "new.md=moved", "old.md=moved"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFile(t, dir, "a.md", "new")
			writeFile(t, dir, "new.md", "moved")
			var s service
			s.store(testFolder, "a.md", "old")
			s.store(testFolder, "old.md", "moved")
			changed := false
			s.before = func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/documents/") && !changed {
					changed = true
					tc.change(t, dir)
				}
				return false
			}
			got := s.run(t, "apply", "--delete-up-to", "1000", dir)
			require.Contains(t, got.stdout, tc.output)
			require.Equal(t, tc.stored, s.paths())
		})
	}
}

func TestApplyAfterRenames(t *testing.T) {
	dir := preparedFolder(t)
	for _, name := range []string{"plans/a.md", "plans/deep/b.md", "Upper.md", "c.md"} {
		writeFile(t, dir, name, "text of "+name)
	}
	var s service
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	rename := func(from, to string) {
		require.NoError(t, os.Rename(filepath.Join(dir, from), filepath.Join(dir, to)))
	}
	rename("plans", "archive")
	rename("Upper.md", "upper.md")
	rename("c.md", "d.md")
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout)
	require.Equal(t, []string{
		"archive/a.md=text of plans/a.md", "archive/deep/b.md=text of plans/deep/b.md", "d.md=text of c.md", "upper.md=text of Upper.md",
	}, s.paths())
}

func TestApplyKeepsDocumentsOfRemovedFilesAndOfOthers(t *testing.T) {
	for name, active := range map[string]bool{"inactive deletion mode": false, "active deletion mode": true} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFile(t, dir, "a.md", "new")
			s := service{active: active}
			s.store(testFolder, "a.md", "old")
			s.store(testFolder, "gone.md", "gone")
			s.store(uuid.New(), "a.md", "another folder")
			s.add("49485ecf-d9d8-538b-852e-eda5274f7725", "handbook", "document", statusCompleted, nil)
			got := s.run(t, "apply", dir)
			require.Equal(t, exitDifferent, got.code)
			require.Contains(t, got.stdout, "keep     gone.md (removed; needs --delete-up-to 1; ")
			require.Equal(t, []string{"a.md=another folder", "a.md=new", "gone.md=gone"}, s.paths())
			require.Len(t, s.documents, 4)
		})
	}
}

func TestApplyDeletesDocumentsOfRemovedFiles(t *testing.T) {
	for name, active := range map[string]bool{"inactive deletion mode": false, "active deletion mode": true} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			s := service{active: active}
			for _, name := range []string{"a.md", "b.md", "sub/c.md", "stays.md"} {
				writeFile(t, dir, name, "text of "+name)
				s.store(testFolder, name, "text of "+name)
			}
			s.store(uuid.New(), "a.md", "another folder")
			s.add("49485ecf-d9d8-538b-852e-eda5274f7725", "handbook", "document", statusCompleted, nil)
			require.NoError(t, os.Remove(filepath.Join(dir, "a.md")))
			require.NoError(t, os.Remove(filepath.Join(dir, "b.md")))
			require.NoError(t, os.RemoveAll(filepath.Join(dir, "sub")))

			for _, number := range []string{"0", "2"} {
				got := s.run(t, "apply", "--delete-up-to", number, dir)
				require.Equal(t, exitDifferent, got.code)
				require.Contains(t, got.stdout, "keep     sub/c.md (removed; needs --delete-up-to 3; ")
				require.Empty(t, s.writes())
			}
			got := s.run(t, "apply", "--delete-up-to", "3", dir)
			require.Equal(t, exitInStep, got.code, got.stdout)
			require.Contains(t, got.stdout, "delete   sub/c.md (removed; ")
			require.Equal(t, []string{"a.md=another folder", "stays.md=text of stays.md"}, s.paths())
			require.Len(t, s.documents, 3)

			require.NoError(t, os.Remove(filepath.Join(dir, "stays.md")))
			require.Equal(t, exitInStep, s.run(t, "apply", "--delete-up-to", "1000000", dir).code)
			require.Equal(t, []string{"a.md=another folder"}, s.paths())
			require.Len(t, s.documents, 2, "documents of others are never deleted")
		})
	}
}

func TestApplyKeepsDocumentsWhenTheFolderIsNotMounted(t *testing.T) {
	var s service
	s.store(testFolder, "a.md", "text")
	got := s.run(t, "apply", "--delete-up-to", "1000000", t.TempDir())
	require.Equal(t, exitFailed, got.code)
	require.Contains(t, got.stderr, "it is not mounted")
	require.Empty(t, s.requests)
}

// A disk can go away while the service processes an upload.
func TestApplyKeepsDocumentsWhenASubfolderDisappears(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "new.md", "new")
	var s service
	s.store(testFolder, "gone.md", "gone")
	for _, name := range []string{"disk/a.md", "disk/b.md"} {
		writeFile(t, dir, name, name)
		s.store(testFolder, name, name)
	}
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			require.NoError(t, os.RemoveAll(filepath.Join(dir, "disk")))
		}
		return false
	}
	got := s.run(t, "apply", "--delete-up-to", "1000", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Equal(t, []string{"disk/a.md=disk/a.md", "disk/b.md=disk/b.md", "gone.md=gone", "new.md=new"}, s.paths())

	require.Equal(t, exitInStep, s.run(t, "apply", "--delete-up-to", "3", dir).code, "the next run sees a folder that does not change")
	require.Equal(t, []string{"new.md=new"}, s.paths())
}

func TestApplyKeepsDocumentsWhenAFolderCannotBeRead(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "closed/a.md", "text")
	closed := filepath.Join(dir, "closed")
	before, err := os.Stat(closed)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(closed, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(closed, before.Mode())) })
	if _, err := os.ReadDir(closed); err == nil {
		t.Skip("the system lets this user read every folder")
	}
	var s service
	s.store(testFolder, "closed/a.md", "text")
	s.store(testFolder, "gone.md", "gone")
	got := s.run(t, "apply", "--delete-up-to", "1000", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "keep     gone.md (not found, but a part of the folder could not be read; ")
	require.Contains(t, got.stdout, "keep     closed/a.md (still in the folder: ")
	require.Len(t, s.documents, 2)
}

func TestApplyWithDeletionsThatDoNotSucceed(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		code   int
		output string
	}{
		"already deleted": {http.StatusNotFound, `{"error":"not_found","message":"no"}`, exitInStep, "delete   a.md (old version; "},
		"404 of a proxy":  {http.StatusNotFound, "no such page", exitDifferent, "error    a.md (delete the document (old version): 404 http_error: Not Found; "},
		"failed":          {http.StatusInternalServerError, `{"error":"internal","message":"no"}`, exitDifferent, "error    a.md (delete the document (old version): 500 internal: no; "},
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFile(t, dir, "a.md", "new")
			var s service
			s.store(testFolder, "a.md", "old")
			s.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodDelete {
					return false
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
				return true
			}
			got := s.run(t, "apply", dir)
			require.Equal(t, tc.code, got.code)
			require.Contains(t, got.stdout, tc.output)
		})
	}
}

func TestApplyRepeatsWhileTheServiceIsBusy(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "new")
	var s service
	s.store(testFolder, "a.md", "old")
	tries := map[string]int{}
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/documents" {
			return false
		}
		key := r.Method + " " + r.URL.Path
		tries[key]++
		if tries[key] > 7 {
			return false
		}
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"busy","message":"too many concurrent uploads"}`))
		return true
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout)
	require.Contains(t, got.stderr, "trying again: 503 busy: too many concurrent uploads")
	require.Equal(t, []string{"a.md=new"}, s.paths())
}

func TestApplyStopsWhenNoFurtherRequestCanSucceed(t *testing.T) {
	for name, tc := range map[string]struct {
		status   int
		body     string
		requests int
	}{
		"paused writes":   {http.StatusServiceUnavailable, `{"error":"frozen","message":"document writes are paused"}`, 1},
		"refused token":   {http.StatusUnauthorized, `{"error":"unauthorized","message":"invalid or missing credentials"}`, 1},
		"gateway failure": {http.StatusBadGateway, "no JSON", maxSilences},
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFile(t, dir, "a.md", "new")
			writeFile(t, dir, "b.md", "other")
			var s service
			s.store(testFolder, "a.md", "old")
			s.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/documents" {
					return false
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
				return true
			}
			got := s.run(t, "apply", dir)
			require.Equal(t, exitDifferent, got.code)
			require.Contains(t, got.stderr, strconv.Itoa(tc.status))
			require.Contains(t, got.stdout, "error    a.md (")
			require.Contains(t, got.stdout, "error    b.md (not done, because the run ended early)\n0 unchanged, 2 error, ")
			require.Len(t, s.writes(), tc.requests)
			require.Equal(t, []string{"a.md=old"}, s.paths())
		})
	}
}

func TestApplyChangesNothingWhenItCannotRun(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "text")
	for name, tc := range map[string]struct {
		dir     string
		args    []string
		message string
	}{
		"no settings file": {t.TempDir(), nil, "it is not mounted"},
		"no time":          {dir, []string{"--time-limit", "0s"}, "must be positive"},
		"negative number":  {dir, []string{"--delete-up-to", "-1"}, "must not be negative"},
		"others only":      {dir, nil, "none of this folder"},
	} {
		t.Run(name, func(t *testing.T) {
			var s service
			s.add("49485ecf-d9d8-538b-852e-eda5274f7725", "handbook", "document", statusCompleted, nil)
			got := s.run(t, append(append([]string{"apply"}, tc.args...), tc.dir)...)
			require.Equal(t, exitFailed, got.code)
			require.Empty(t, got.stdout)
			require.Contains(t, got.stderr, tc.message)
			require.Empty(t, s.writes())
		})
	}
}

// refuse makes the service answer every request of a kind with an error.
// noAnswer keeps a request until the program gives it up.
func noAnswer(method, path string) func(http.ResponseWriter, *http.Request) bool {
	return func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method != method || !strings.HasPrefix(r.URL.Path, path) {
			return false
		}
		// The server sees the end of a connection only when it has read the request.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return true
	}
}

func refuse(method, path string, status int, body string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != method || !strings.HasPrefix(r.URL.Path, path) {
			return false
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return true
	}
}

func TestApplyReportsDeletionsThatWereNotCarriedOut(t *testing.T) {
	for name, before := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"paused writes":    refuse(http.MethodDelete, "/documents/", http.StatusServiceUnavailable, `{"error":"frozen","message":"document writes are paused"}`),
		"no deletion mode": refuse(http.MethodGet, "/deletion-mode", http.StatusForbidden, "no"),
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			s := service{before: before, active: true}
			for _, file := range []string{"a.md", "b.md", "c.md"} {
				writeFile(t, dir, file, "new "+file)
				s.store(testFolder, file, "old "+file)
			}
			got := s.run(t, "apply", dir)
			require.Equal(t, exitDifferent, got.code)
			require.Len(t, s.documents, 6)
			require.NotContains(t, got.stdout, "delete   ")
			require.Contains(t, got.stdout, "error    c.md (delete the document (old version): not done, because the run ended early; ")
			require.Contains(t, got.stdout, "0 unchanged, 3 replace, 3 error, ")
			require.NotContains(t, got.stdout, "X-Document-Incarnation", "nothing has begun")
		})
	}
}

// A job that reads only the JSON object must see that the run did not end as usual.
func TestApplyReportsWhatAnEarlyEndLeavesOut(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	writeFile(t, dir, "moved.md", "two")
	var s service
	s.store(testFolder, "a.md", "one")
	s.store(testFolder, "a.md", "zero")
	s.store(testFolder, "old.md", "two")
	s.add("49485ecf-d9d8-538b-852e-eda5274f7725", "handbook", "document", statusCompleted, nil)
	listings := 0
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/documents" {
			listings++
		}
		return listings > 1 && refuse(http.MethodGet, "/documents", http.StatusForbidden, "no")(w, r)
	}
	got := s.run(t, "apply", "--json", dir)
	require.Equal(t, exitDifferent, got.code)
	var r report
	require.NoError(t, json.Unmarshal([]byte(got.stdout), &r))
	require.Equal(t, "stopped: list the documents: 403 http_error: Forbidden", r.Error)
	require.Equal(t, 1, r.ForeignDocuments)
	require.Equal(t, 1, r.Counts["move"])
	require.Equal(t, 1, r.Counts["error"], "the old version of a.md stays")
	require.Zero(t, r.Counts["delete"])
}

func TestApplyGoesOnAfterAFileWithoutAnAnswer(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "slow")
	writeFile(t, dir, "b.md", "other")
	var s service
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.FormValue("document_id") != "" && strings.Contains(r.FormValue("metadata"), `"a.md"`) {
			panic(http.ErrAbortHandler)
		}
		return false
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    a.md (perform request: ")
	require.Equal(t, []string{"b.md=other"}, s.paths())
}

// The file gets its old content back, and a second run starts and ends, before
// the first run deletes the version of that content.
func TestApplyLooksAtTheFileBeforeEachDeletion(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "new")
	var s service
	s.store(testFolder, "a.md", "old")
	s.store(testFolder, "a.md", "new")
	var second result
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodDelete {
			return false
		}
		s.before = nil
		// The same size and the same time: only the content tells the files apart.
		info, err := os.Stat(filepath.Join(dir, "a.md"))
		require.NoError(t, err)
		path := writeFile(t, dir, "a.md", "old")
		require.NoError(t, os.Chtimes(path, time.Time{}, info.ModTime()))
		s.lock.Unlock()
		second = s.run(t, "apply", dir)
		s.lock.Lock()
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"unavailable","message":"no"}`))
		return true
	}
	first := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, second.code)
	require.Equal(t, exitDifferent, first.code)
	require.Contains(t, first.stdout, "keep     a.md (the file changed before the deletion; the next run decides; ")
	require.Equal(t, []string{"a.md=old"}, s.paths())
}

func TestChangedSince(t *testing.T) {
	dir := preparedFolder(t)
	root := openFolder(t, dir)
	writeFile(t, dir, "a.md", "one")
	writeFile(t, dir, "folder.md/b.md", "two")
	c, err := readFolder(t.Context(), root, defaultMaxFileBytes, contents{})
	require.NoError(t, err)
	keys := []string{"a.md", "folder.md/b.md", "gone.md", "gone/a.md", "a.md/b.md"}
	if runtime.GOOS != "windows" {
		// Windows reports such a name like a path that it cannot read, and the document stays.
		keys = append(keys, strings.Repeat("a", 300)+".md")
	}
	for _, key := range keys {
		require.Empty(t, c.changedSince(root, key), key)
	}
	// The same size and the same time are not enough to call a file unchanged.
	info, err := os.Stat(filepath.Join(dir, "folder.md", "b.md"))
	require.NoError(t, err)
	same := writeFile(t, dir, "folder.md/b.md", "TWO")
	require.NoError(t, os.Chtimes(same, time.Time{}, info.ModTime()))
	require.Equal(t, "the file changed before the deletion", c.changedSince(root, "folder.md/b.md"))
	require.NoError(t, os.WriteFile(same, []byte("two"), 0o600))
	require.NoError(t, os.Chtimes(same, time.Time{}, info.ModTime()))
	require.Empty(t, c.changedSince(root, "folder.md/b.md"))
	writeFile(t, dir, "a.md", "other")
	writeFile(t, dir, "gone.md", "back")
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "folder.md")))
	require.Equal(t, "the file changed before the deletion", c.changedSince(root, "a.md"))
	require.Equal(t, "the file changed before the deletion", c.changedSince(root, "folder.md/b.md"))
	require.Equal(t, "the file came back before the deletion", c.changedSince(root, "gone.md"))
	require.NoError(t, os.Remove(filepath.Join(dir, settingsName)))
	require.Equal(t, "the folder could not be read before the deletion", c.changedSince(root, "away.md"))
}

// A file that cannot be read keeps its document, and the reason does not say
// that the file changed.
func TestChangedSinceNamesAFileThatCannotBeRead(t *testing.T) {
	dir := preparedFolder(t)
	path := writeFile(t, dir, "a.md", "one")
	root := openFolder(t, dir)
	c, err := readFolder(t.Context(), root, defaultMaxFileBytes, contents{})
	require.NoError(t, err)
	require.NoError(t, os.Chmod(path, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(path, 0o600)) })
	if _, err := root.ReadFile("a.md"); err == nil {
		t.Skip("the system lets this user read every file")
	}
	require.Equal(t, "the file could not be read before the deletion", c.changedSince(root, "a.md"))
}

// The service leaves a document out of the listing as soon as its deletion has
// begun, so no later run could finish it.
func TestApplyFinishesADeletionThatHasBegun(t *testing.T) {
	for name, failures := range map[string]int{"succeeds later": 3, "never succeeds": 100} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFile(t, dir, "a.md", "new")
			s := service{active: true}
			old := s.store(testFolder, "a.md", "old")
			incarnation := s.documents[s.find(old)]["incarnation"].(string)
			tries := 0
			s.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodDelete {
					return false
				}
				require.Equal(t, incarnation, r.Header.Get("X-Document-Incarnation"))
				tries++
				return tries <= failures && refuse(http.MethodDelete, "/", http.StatusInternalServerError, `{"error":"internal","message":"no"}`)(w, r)
			}
			got := s.run(t, "apply", dir)
			if failures < maxSilences {
				require.Equal(t, exitInStep, got.code, got.stdout)
				require.Equal(t, []string{"a.md=new"}, s.paths())
				return
			}
			require.Equal(t, exitDifferent, got.code)
			require.Equal(t, maxSilences, tries)
			require.Contains(t, got.stdout, "500 internal: no; repeat the deletion with X-Document-Incarnation "+incarnation)
		})
	}
}

// Each deletion that begins and is not finished has to be finished by hand.
func TestApplyLimitsUnfinishedDeletions(t *testing.T) {
	names := []string{"a.md", "b.md", "c.md", "d.md", "e.md", "f.md"}
	for name, tc := range map[string]struct {
		active bool
		broken func(tried int) bool
		tried  int
		left   int
	}{
		"store not available":             {true, func(int) bool { return true }, maxUnfinished, 6},
		"one document in three":           {true, func(tried int) bool { return tried%3 != 0 }, 6, 4},
		"no checkpoints, nothing is left": {false, func(int) bool { return true }, 6, 6},
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			s := service{active: tc.active}
			for _, name := range names {
				writeFile(t, dir, name, "new "+name)
				s.store(testFolder, name, "new "+name)
				s.store(testFolder, name, "old "+name)
			}
			tried := []string{}
			s.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodDelete {
					return false
				}
				if !slices.Contains(tried, r.URL.Path) {
					tried = append(tried, r.URL.Path)
				}
				return tc.broken(len(tried)) && refuse(http.MethodDelete, "/", http.StatusInternalServerError, `{"error":"internal","message":"no"}`)(w, r)
			}
			got := s.run(t, "apply", dir)
			require.Equal(t, exitDifferent, got.code)
			require.Len(t, tried, tc.tried)
			require.Len(t, s.documents, len(names)+tc.left)
			require.Equal(t, len(names)-tc.tried, strings.Count(got.stdout, "not done, because the run ended early"))
			require.Equal(t, tc.active, strings.Contains(got.stdout, "repeat the deletion with X-Document-Incarnation"))
		})
	}
}

// The document is out of the answers already, so "keep" would be wrong.
func TestApplyFinishesADeletionAlsoWhenTheFileComesBack(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "new")
	s := service{active: true}
	s.store(testFolder, "a.md", "new")
	old := s.store(testFolder, "a.md", "old")
	incarnation := s.documents[s.find(old)]["incarnation"].(string)
	var sent []string
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodDelete {
			return false
		}
		sent = append(sent, r.Header.Get("X-Document-Incarnation"))
		if len(sent) > 1 {
			_, _ = w.Write([]byte(`{"deleted":true}`))
			return true
		}
		i := s.find(old)
		s.documents = slices.Delete(s.documents, i, i+1)
		writeFile(t, dir, "a.md", "old")
		return refuse(http.MethodDelete, "/", http.StatusInternalServerError, `{"error":"internal","message":"no"}`)(w, r)
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout)
	require.Contains(t, got.stdout, "delete   a.md (old version; "+old+")")
	require.Equal(t, []string{incarnation, incarnation}, sent)

	s.before = nil
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Equal(t, []string{"a.md=old"}, s.paths(), "the next run stores the content again")
}

func TestErrorsCannotChangeTheTerminal(t *testing.T) {
	s := service{before: refuse(http.MethodGet, "/", http.StatusBadRequest, `{"error":"validation","message":"\u001b[2J"}`)}
	got := s.run(t, "plan", preparedFolder(t))
	require.Equal(t, exitFailed, got.code)
	require.NotContains(t, got.stderr, "\x1b")
	require.Contains(t, got.stderr, `\x1b[2J`)
}

// The service can be busy for a long time after the last look at the folder.
func TestApplyKeepsTheDocumentOfAFileThatComesBack(t *testing.T) {
	dir := preparedFolder(t)
	var s service
	s.store(testFolder, "a.md", "one")
	s.store(testFolder, "b.md", "two")
	busy := refuse(http.MethodDelete, "/documents/", http.StatusServiceUnavailable, `{"error":"unavailable","message":"no"}`)
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if !busy(w, r) {
			return false
		}
		s.before = nil
		writeFile(t, dir, "a.md", "one")
		return true
	}
	got := s.run(t, "apply", "--delete-up-to", "2", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "keep     a.md (the file came back before the deletion; the next run decides; ")
	require.Contains(t, got.stdout, "delete   b.md (removed; ")
	require.Equal(t, []string{"a.md=one"}, s.paths())
}

func TestApplyLeavesAFileThatAppearsDuringTheRun(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	var s service
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			writeFile(t, dir, "later.md", "new")
		}
		return false
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    later.md (changed during the run; the next run sends it)\n")
}

func TestRepeatWaitsAsLongAsTheServiceAsks(t *testing.T) {
	var waits []time.Duration
	a := caller{notice: io.Discard, pause: func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}}
	answers := []time.Duration{7 * time.Second, 0, 30 * time.Second}
	require.NoError(t, a.repeat(t.Context(), func() error {
		if len(answers) == 0 {
			return nil
		}
		wait := answers[0]
		answers = answers[1:]
		return &client.APIError{StatusCode: http.StatusServiceUnavailable, Code: "queue", RetryAfter: wait}
	}))
	require.Equal(t, []time.Duration{7 * time.Second, time.Second, 30 * time.Second}, waits)
}

func TestApplyHasALargestFile(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "four")
	var s service
	got := s.run(t, "apply", "--max-file-bytes", "3", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    a.md (larger than 3 bytes)")
	require.Empty(t, s.documents)
}

// Exit status 2 says that nothing was changed, and prints no result.
func TestApplyReportsDeletionsBeforeAnEarlyEnd(t *testing.T) {
	dir := preparedFolder(t)
	var s service
	for _, file := range []string{"a.md", "b.md"} {
		writeFile(t, dir, file, "new "+file)
		s.store(testFolder, file, "new "+file)
		s.store(testFolder, file, "old "+file)
	}
	deletions := 0
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete {
			deletions++
		}
		return deletions > 1 && refuse(http.MethodDelete, "/", http.StatusUnauthorized, `{"error":"unauthorized","message":"no"}`)(w, r)
	}
	got := s.run(t, "apply", "--json", dir)
	require.Equal(t, exitDifferent, got.code)
	var r report
	require.NoError(t, json.Unmarshal([]byte(got.stdout), &r))
	require.Equal(t, "stopped: 401 unauthorized: no", r.Error)
	require.Equal(t, 1, r.Counts["delete"])
	require.Equal(t, 1, r.Counts["error"])
	require.Len(t, s.documents, 3)
}

func TestApplyDeletesNothingAfterASignal(t *testing.T) {
	dir := preparedFolder(t)
	var s service
	for _, file := range []string{"a.md", "b.md", "c.md"} {
		writeFile(t, dir, file, "new "+file)
		s.store(testFolder, file, "new "+file)
		s.store(testFolder, file, "old "+file)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete {
			cancel()
		}
		return false
	}
	require.Equal(t, exitDifferent, s.runWith(ctx, t, testToken, "apply", dir).code)
	require.GreaterOrEqual(t, len(s.documents), 5, "at most the deletion that was on its way")
}

// Without checkpointed deletion, a repetition after a 500 gets 404 when the
// record is gone. That must not turn the failure into a success.
func TestApplyDoesNotRepeatAFailedDeletionWithoutCheckpoints(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "new")
	var s service
	s.store(testFolder, "a.md", "new")
	old := s.store(testFolder, "a.md", "old")
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodDelete || s.find(old) < 0 {
			return false
		}
		i := s.find(old)
		s.documents = slices.Delete(s.documents, i, i+1)
		return refuse(http.MethodDelete, "/", http.StatusInternalServerError, `{"error":"internal","message":"no"}`)(w, r)
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    a.md (delete the document (old version): 500 internal: no; ")
	require.Len(t, s.writes(), 1)
}

func TestApplyThatSentNothingEndsAsNotRun(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	var s service
	s.store(testFolder, "a.md", "one")
	listings := 0
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		listings++
		return listings > 1 && refuse(http.MethodGet, "/documents", http.StatusForbidden, "no")(w, r)
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitFailed, got.code)
	require.Empty(t, got.stdout)
	require.Empty(t, s.writes())
}

func TestApplyStopsWaitingWhenTheTokenIsRefused(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	writeFile(t, dir, "b.md", "two")
	s := service{before: refuse(http.MethodGet, "/documents/", http.StatusUnauthorized, `{"error":"unauthorized","message":"no"}`)}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stderr, "stopped: 401 unauthorized: no")
	require.Equal(t, "GET /documents/", s.requests[len(s.requests)-1][:len("GET /documents/")], "nothing is sent after the refusal")
}

// The next run does not see the document any more, so only this one can say how to finish it.
func TestApplyNamesADeletionThatHasBegunAfterAnyAnswer(t *testing.T) {
	failed := refuse(http.MethodDelete, "/", http.StatusInternalServerError, `{"error":"internal","message":"no"}`)
	lost := func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) }
	paused := refuse(http.MethodDelete, "/", http.StatusServiceUnavailable, `{"error":"frozen","message":"no"}`)
	refused := refuse(http.MethodDelete, "/", http.StatusUnauthorized, `{"error":"unauthorized","message":"no"}`)
	for name, tc := range map[string]struct {
		first, second func(http.ResponseWriter, *http.Request) bool
		begun         bool
	}{
		"failed, then paused writes":       {failed, paused, true},
		"failed, then a refused token":     {failed, refused, true},
		"without answer, then paused":      {lost, paused, true},
		"paused writes, nothing has begun": {paused, paused, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			s := service{active: true}
			writeFile(t, dir, "a.md", "new")
			s.store(testFolder, "a.md", "new")
			old := s.store(testFolder, "a.md", "old")
			incarnation := s.documents[s.find(old)]["incarnation"].(string)
			deletions := 0
			s.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodDelete {
					return false
				}
				deletions++
				if deletions == 1 {
					return tc.first(w, r)
				}
				return tc.second(w, r)
			}
			got := s.run(t, "apply", dir)
			require.Equal(t, exitDifferent, got.code)
			require.Equal(t, tc.begun, strings.Contains(got.stdout, "repeat the deletion with X-Document-Incarnation "+incarnation), got.stdout)
		})
	}
}

func TestApplyBeginsNoDeletionAfterASignal(t *testing.T) {
	dir := preparedFolder(t)
	s := service{active: true}
	for _, file := range []string{"a.md", "b.md", "c.md"} {
		writeFile(t, dir, file, "new "+file)
		s.store(testFolder, file, "new "+file)
		s.store(testFolder, file, "old "+file)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete {
			cancel()
			// Otherwise the answer can be faster than the signal.
			<-r.Context().Done()
		}
		return false
	}
	got := s.runWith(ctx, t, testToken, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    b.md (delete the document (old version): not done, because the run ended early; ")
	require.Equal(t, 1, strings.Count(got.stdout, "X-Document-Incarnation"), "only the deletion that was on its way")
}

// Only a change of the service helps, and the other deletions do not need it.
func TestApplyDoesNotWaitForAStoreThatIsNotConfigured(t *testing.T) {
	dir := preparedFolder(t)
	var s service
	for _, file := range []string{"a.md", "b.md"} {
		writeFile(t, dir, file, "new "+file)
		s.store(testFolder, file, "new "+file)
	}
	refusedID := s.store(testFolder, "a.md", "old a.md")
	s.store(testFolder, "b.md", "old b.md")
	s.before = refuse(http.MethodDelete, "/documents/"+refusedID, http.StatusServiceUnavailable, `{"error":"storage","message":"file storage is not configured"}`)
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    a.md (delete the document (old version): waiting does not help: 503 storage: file storage is not configured; ")
	require.Contains(t, got.stdout, "delete   b.md (old version; ")
	require.Len(t, s.writes(), 2)
}

// For an upload, the same answer means a store that does not answer at the moment.
func TestApplyWaitsForTheStoreOfAnUpload(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "one")
	var s service
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		s.before = nil
		return refuse(http.MethodPost, "/", http.StatusServiceUnavailable, `{"error":"storage","message":"source file storage is unavailable"}`)(w, r)
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout)
	require.Equal(t, []string{"a.md=one"}, s.paths())
}

// removeThen removes a file of the folder when a request for it arrives, as a person
// does who sees the refusal, and then lets answer decide the answer.
func removeThen(t *testing.T, dir, name string, answer func(http.ResponseWriter, *http.Request) bool) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.ParseMultipartForm(1<<20) != nil || r.MultipartForm.File["file"][0].Filename != name {
			return false
		}
		// A request that is sent again finds the file gone.
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
		return answer(w, r)
	}
}

func TestApplyNamesTheReasonOfARefusedFileThatIsThenRemoved(t *testing.T) {
	const refused = `{"error":"extraction","message":"document has no text","code":"no_text"}`
	for name, test := range map[string]struct {
		file, stored string
		// state is what the stored document has besides its text.
		state map[string]any
	}{
		"new file":                     {file: "b.pdf"},
		"new version of a stored file": {file: "b.pdf", stored: "old scan"},
		"file that failed before":      {"b.pdf", "scan", map[string]any{"status": statusFailed, "last_error": "no text"}},
		"table that is stored as text": {"b.csv", "scan", map[string]any{"file_type": typeOfText, "extraction": map[string]any{"version": 2, "outdated": true}}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFile(t, dir, "a.md", "text")
			writeFile(t, dir, test.file, "scan")
			var s service
			if test.stored != "" {
				id := s.store(testFolder, test.file, test.stored)
				maps.Copy(s.documents[s.find(id)], test.state)
			}
			s.before = removeThen(t, dir, test.file, refuse(http.MethodPost, "/", http.StatusUnprocessableEntity, refused))
			got := s.run(t, "apply", "--json", dir)
			require.Equal(t, exitDifferent, got.code, got.stdout+got.stderr)
			var r report
			require.NoError(t, json.Unmarshal([]byte(got.stdout), &r))
			wanted := map[string]int{"upload": 1, "error": 1}
			if test.stored != "" {
				wanted["keep"] = 1 // the stored document stays
			}
			require.Equal(t, wanted, nonZero(r.Counts), "the refused file is not counted as uploaded")
			var kinds []string
			for _, act := range r.Actions {
				if act.Kind != actionKeep {
					kinds = append(kinds, string(act.Kind)+" "+act.Path)
				}
				if act.Kind == actionError {
					require.Contains(t, act.Error, "422 extraction: document has no text (extraction code no_text)")
				}
			}
			require.Equal(t, []string{"upload a.md", "error " + test.file}, kinds)
			documents := []string{"a.md=text"}
			if test.stored != "" {
				documents = append(documents, test.file+"="+test.stored)
			}
			require.Equal(t, documents, s.paths(), "the refusal stores nothing")
		})
	}
}

// The service takes the file, and the processing fails after the file was removed. The upload line is
// true, but the report has to name the failure, and the file has one line only.
func TestApplyNamesAFailedProcessingOfAFileThatIsThenRemoved(t *testing.T) {
	const reason = "document has no text"
	for name, test := range map[string]struct {
		// stored is the text of a document of the file, and state what it has besides its text.
		stored string
		state  map[string]any
		// processed is true for a file whose processing succeeds.
		processed bool
		// kinds are the lines of the file, without the lines of its documents that stay.
		kinds  []string
		counts map[string]int
	}{
		"new file":                {kinds: []string{"error"}, counts: map[string]int{"upload": 1, "error": 1, "keep": 1}},
		"file that failed before": {stored: "scan", state: map[string]any{"status": statusFailed, "last_error": "an earlier reason", "file_name": "b.pdf"}, kinds: []string{"error"}, counts: map[string]int{"upload": 1, "error": 1, "keep": 1}},
		"new version of a file":   {stored: "old scan", kinds: []string{"error"}, counts: map[string]int{"upload": 1, "error": 1, "keep": 2}},
		"completed document":      {processed: true, kinds: []string{"upload"}, counts: map[string]int{"upload": 2, "keep": 1}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFile(t, dir, "a.md", "text")
			writeFile(t, dir, "b.pdf", "scan")
			var s service
			if test.stored != "" {
				id := s.store(testFolder, "b.pdf", test.stored)
				maps.Copy(s.documents[s.find(id)], test.state)
			}
			if !test.processed {
				s.refuse = func(file string) string { return map[bool]string{true: reason}[file == "b.pdf"] }
			}
			s.before = removeThen(t, dir, "b.pdf", func(http.ResponseWriter, *http.Request) bool { return false })
			got := s.run(t, "apply", "--json", dir)
			require.Equal(t, exitDifferent, got.code, got.stdout+got.stderr)
			var r report
			require.NoError(t, json.Unmarshal([]byte(got.stdout), &r))
			var kinds []string
			for _, act := range r.Actions {
				if act.Path != "b.pdf" || act.Kind == actionKeep {
					continue
				}
				kinds = append(kinds, string(act.Kind))
				if act.Kind == actionError {
					require.Equal(t, "the service could not process it: "+reason, act.Error)
				}
			}
			require.Equal(t, test.kinds, kinds)
			require.Equal(t, test.counts, nonZero(r.Counts))
		})
	}
}

// nonZero returns the entries of the counts of a report that are not 0, without the counts of unchanged and skipped files.
func nonZero(counts map[string]int) map[string]int {
	found := map[string]int{}
	for kind, n := range counts {
		if n != 0 && kind != "unchanged" && kind != "skipped" {
			found[kind] = n
		}
	}
	return found
}

// After a lost answer, the last comparison shows that the document was stored.
func TestApplyReportsAFileWithALostAnswerAsUploadedAlsoWhenItIsGone(t *testing.T) {
	for name, removed := range map[string]bool{"file still there": false, "file gone": true} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFile(t, dir, "a.md", "text")
			writeFile(t, dir, "b.md", "other")
			var s service
			lose := func(_ http.ResponseWriter, r *http.Request) bool {
				// The service stores the document, and the answer does not arrive.
				s.ingest(r)
				s.documents[s.find(r.FormValue("document_id"))]["status"] = statusCompleted
				panic(http.ErrAbortHandler)
			}
			s.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost || r.ParseMultipartForm(1<<20) != nil || r.MultipartForm.File["file"][0].Filename != "b.md" {
					return false
				}
				if removed {
					return removeThen(t, dir, "b.md", lose)(w, r)
				}
				return lose(w, r)
			}
			got := s.run(t, "apply", "--json", dir)
			var r report
			require.NoError(t, json.Unmarshal([]byte(got.stdout), &r))
			// The run keeps the document of a file that disappeared during it, and that alone ends it with a difference.
			require.Equal(t, map[bool]int{false: exitInStep, true: exitDifferent}[removed], got.code, got.stdout+got.stderr)
			require.Equal(t, 2, r.Counts["upload"])
			require.Zero(t, r.Counts["error"])
			require.Equal(t, map[bool]int{false: 0, true: 1}[removed], r.Counts["keep"])
			require.Equal(t, []string{"a.md=text", "b.md=other"}, s.paths())
		})
	}
}
