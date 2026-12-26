package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/require"
)

const queueFullBody = `{"error":"queue","message":"ingest queue is full"}`

// queueFull refuses the uploads of the files that have no room, as the service does for a
// scan, and takes every other file. It records each attempt in the order of arrival.
type queueFull struct {
	lock sync.Mutex
	log  []string
	// room tells whether the service takes the file now. tries counts the earlier attempts at it.
	room  func(name string, tries int) bool
	tries map[string]int
}

func (q *queueFull) before(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost || r.URL.Path != "/ingest" || r.ParseMultipartForm(1<<20) != nil {
		return false
	}
	name := r.MultipartForm.File["file"][0].Filename
	q.lock.Lock()
	defer q.lock.Unlock()
	if q.tries == nil {
		q.tries = map[string]int{}
	}
	q.tries[name]++
	if q.room(name, q.tries[name]-1) {
		q.log = append(q.log, name)
		return false
	}
	q.log = append(q.log, name+" refused")
	w.Header().Set("Retry-After", "30")
	return refuse(http.MethodPost, "/", http.StatusServiceUnavailable, queueFullBody)(w, r)
}

func (q *queueFull) attempts() []string {
	q.lock.Lock()
	defer q.lock.Unlock()
	return slices.Clone(q.log)
}

// only returns a room function that refuses the named files for their first refusals attempts.
func only(refusals int, names ...string) func(string, int) bool {
	return func(name string, tries int) bool { return !slices.Contains(names, name) || tries >= refusals }
}

func never(names ...string) func(string, int) bool {
	return func(name string, _ int) bool { return !slices.Contains(names, name) }
}

func writeFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		writeFile(t, dir, name, "text of "+name)
	}
}

func TestApplySendsTheOtherFilesWhileAScanWaits(t *testing.T) {
	dir := preparedFolder(t)
	writeFiles(t, dir, "a.md", "b-scan.pdf", "c.md", "d.md")
	q := &queueFull{room: only(1, "b-scan.pdf")}
	s := service{before: q.before}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Equal(t, []string{"a.md", "b-scan.pdf refused", "c.md", "d.md", "b-scan.pdf"}, q.attempts())
	require.ElementsMatch(t, []string{"a.md=text of a.md", "b-scan.pdf=text of b-scan.pdf", "c.md=text of c.md", "d.md=text of d.md"}, s.paths())
}

func TestApplyWaitsOnlyWhenEveryFileThatIsLeftWasRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		files    []string
		room     func(open func() bool) func(string, int) bool
		attempts []string
		pauses   int
	}{
		"one scan": {
			files: []string{"a.md", "b-scan.pdf", "c.md"},
			room: func(open func() bool) func(string, int) bool {
				return func(n string, _ int) bool { return n != "b-scan.pdf" || open() }
			},
			attempts: []string{"a.md", "b-scan.pdf refused", "c.md", "b-scan.pdf refused", "b-scan.pdf"},
			pauses:   1,
		},
		"two scans and a text file": {
			files: []string{"a-scan.pdf", "b-scan.pdf", "c.md"},
			room: func(open func() bool) func(string, int) bool {
				return func(n string, _ int) bool { return n == "c.md" || open() }
			},
			attempts: []string{"a-scan.pdf refused", "b-scan.pdf refused", "c.md", "a-scan.pdf refused", "b-scan.pdf refused", "a-scan.pdf", "b-scan.pdf"},
			pauses:   1,
		},
		"nothing has room": {
			files:    []string{"a.md", "b.md"},
			room:     func(open func() bool) func(string, int) bool { return func(string, int) bool { return open() } },
			attempts: []string{"a.md refused", "b.md refused", "a.md refused", "b.md refused", "a.md", "b.md"},
			pauses:   2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := preparedFolder(t)
			writeFiles(t, dir, tc.files...)
			var waited []time.Duration
			var pausesLeft atomic.Int64
			pausesLeft.Store(int64(tc.pauses))
			q := &queueFull{room: tc.room(func() bool { return pausesLeft.Load() == 0 })}
			s := service{before: q.before}
			a, folder := s.applier(t, dir)
			a.pause = func(_ context.Context, d time.Duration) error {
				waited = append(waited, d)
				pausesLeft.Add(-1)
				return nil
			}
			results, err := a.uploadAll(t.Context(), folder, a.compare(folder, inventory{}, contents{}))
			require.NoError(t, err)
			require.Equal(t, tc.attempts, q.attempts())
			require.Len(t, waited, tc.pauses)
			for _, d := range waited {
				require.Equal(t, 30*time.Second, d, "the program waits as long as Retry-After says")
			}
			require.Len(t, results, len(tc.files))
			for _, result := range results {
				require.NoError(t, result.err)
			}
		})
	}
}

// A scan that stays without room ends the run with its real reason. The files behind it are stored.
func TestApplyNamesTheReasonOfAScanThatWaitedUntilTheEnd(t *testing.T) {
	dir := preparedFolder(t)
	writeFiles(t, dir, "a.md", "b-scan.pdf", "c.md")
	q := &queueFull{room: never("b-scan.pdf")}
	s := service{before: q.before}
	got := s.run(t, "apply", "--time-limit", "300ms", dir)
	require.Equal(t, exitDifferent, got.code, got.stdout+got.stderr)
	require.Contains(t, got.stdout, "error    b-scan.pdf (no answer before the end of the run: 503 queue: ingest queue is full)")
	require.NotContains(t, got.stdout, "not sent before the time limit")
	require.ElementsMatch(t, []string{"a.md=text of a.md", "c.md=text of c.md"}, s.paths())

	// The next run goes on where this one ended: only the scan is sent.
	q.lock.Lock()
	q.room, q.log = only(0), nil
	q.lock.Unlock()
	got = s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Equal(t, []string{"b-scan.pdf"}, q.attempts())
	require.Len(t, s.paths(), 3)
}

func TestApplyStopsWithCtrlCWhileAScanWaits(t *testing.T) {
	dir := preparedFolder(t)
	writeFiles(t, dir, "a.md", "b-scan.pdf", "c.md")
	q := &queueFull{room: never("b-scan.pdf")}
	s := service{before: q.before}
	a, folder := s.applier(t, dir)
	ctx, stop := context.WithCancel(t.Context())
	a.pause = func(ctx context.Context, _ time.Duration) error {
		stop()
		return ctx.Err()
	}
	results, err := a.uploadAll(ctx, folder, a.compare(folder, inventory{}, contents{}))
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []string{"a.md", "b-scan.pdf refused", "c.md", "b-scan.pdf refused"}, q.attempts())
	require.NoError(t, results["a.md"].err)
	require.NoError(t, results["c.md"].err)
	require.ErrorContains(t, results["b-scan.pdf"].err, "no answer before the end of the run: 503 queue: ingest queue is full")
	require.ErrorAs(t, results["b-scan.pdf"].err, new(*noRoom))
}

// A replacement is deleted only after its new version is completed, also when the new version waited for room.
func TestApplyKeepsTheOldVersionWhileTheNewScanWaits(t *testing.T) {
	dir := preparedFolder(t)
	writeFiles(t, dir, "a.md")
	writeFile(t, dir, "b-scan.pdf", "new text")
	q := &queueFull{room: never("b-scan.pdf")}
	s := service{before: q.before}
	s.store(testFolder, "b-scan.pdf", "old text")
	got := s.run(t, "apply", "--time-limit", "300ms", dir)
	require.Equal(t, exitDifferent, got.code, got.stdout+got.stderr)
	require.NotContains(t, strings.Join(s.writes(), "\n"), "DELETE")
	require.ElementsMatch(t, []string{"a.md=text of a.md", "b-scan.pdf=old text"}, s.paths())

	q.lock.Lock()
	q.room = only(0)
	q.lock.Unlock()
	got = s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.ElementsMatch(t, []string{"a.md=text of a.md", "b-scan.pdf=new text"}, s.paths())
}

// A deletion of a removed file does not wait for the scan either, and its order after the uploads stays.
func TestApplyDeletesAfterTheUploadsThatWaited(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "b-scan.pdf", "text of b-scan.pdf")
	q := &queueFull{room: only(1, "b-scan.pdf")}
	s := service{before: q.before}
	s.store(testFolder, "gone.md", "removed file")
	got := s.run(t, "apply", "--delete-up-to", "1", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	writes := s.writes()
	post, del := -1, -1
	for i, request := range writes {
		if request == "POST /ingest" {
			post = i
		}
		if strings.HasPrefix(request, "DELETE ") && del < 0 {
			del = i
		}
	}
	require.GreaterOrEqual(t, post, 0, writes)
	require.Greater(t, del, post, "the deletion comes after the last upload: %v", writes)
	require.Equal(t, 2, strings.Count(strings.Join(writes, "\n"), "POST /ingest"), "the scan is sent twice: refused, then taken")
	require.Equal(t, []string{"b-scan.pdf=text of b-scan.pdf"}, s.paths())
}

func TestImportSendsTheOtherFilesWhileScansWait(t *testing.T) {
	for name, tc := range map[string]struct {
		room     func(string, int) bool
		attempts []string
	}{
		"one scan": {only(1, "b-scan.pdf"), []string{"a.md", "b-scan.pdf refused", "c.md", "b-scan.pdf"}},
		"two scans and a text file": {
			only(2, "a-scan.pdf", "b-scan.pdf"),
			[]string{"a-scan.pdf refused", "b-scan.pdf refused", "c.md", "a-scan.pdf refused", "b-scan.pdf refused", "a-scan.pdf", "b-scan.pdf"},
		},
		"nothing has room": {
			only(2, "a-scan.pdf", "b-scan.pdf", "c.md"),
			[]string{"a-scan.pdf refused", "b-scan.pdf refused", "c.md refused", "a-scan.pdf refused", "b-scan.pdf refused", "c.md refused", "a-scan.pdf", "b-scan.pdf", "c.md"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			names := []string{"a.md", "b-scan.pdf", "c.md"}
			if strings.HasPrefix(name, "two") || strings.HasPrefix(name, "nothing") {
				names = []string{"a-scan.pdf", "b-scan.pdf", "c.md"}
			}
			from := newArchive(t)
			for i, file := range names {
				from.put(i+1, file, "text of "+file, nil)
			}
			copied := t.TempDir()
			from.run(t, "export", "--collection", "handbook", copied)
			q := &queueFull{room: tc.room}
			var to service
			to.before = q.before
			got := to.run(t, "import", "--time-limit", "30s", copied)
			require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
			require.Equal(t, tc.attempts, q.attempts())
			require.Len(t, to.documents, 3)
		})
	}
}

func TestImportNamesTheReasonOfAScanThatWaitedUntilTheEnd(t *testing.T) {
	from := newArchive(t)
	for i, name := range []string{"a.md", "b-scan.pdf", "c.md"} {
		from.put(i+1, name, "text of "+name, nil)
	}
	copied := t.TempDir()
	from.run(t, "export", "--collection", "handbook", copied)
	q := &queueFull{room: never("b-scan.pdf")}
	var to service
	to.before = q.before
	got := to.run(t, "import", "--time-limit", "300ms", copied)
	require.Equal(t, exitDifferent, got.code, got.stdout+got.stderr)
	require.Contains(t, got.stdout, "error    b-scan.pdf (no answer before the end of the run: 503 queue: ingest queue is full; ")
	require.Len(t, to.documents, 2)

	// The next import goes on where this one ended: only the scan is sent.
	q.lock.Lock()
	q.room, q.log = only(0), nil
	q.lock.Unlock()
	got = to.run(t, "import", copied)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Equal(t, []string{"b-scan.pdf"}, q.attempts())
	require.Len(t, to.documents, 3)
}

// A full queue refuses every file. The program then asks for a few of them, not for the whole folder.
func TestAFullQueueIsAskedForFewFilesBetweenTwoWaits(t *testing.T) {
	const files = 3*maxRefusals + 5
	open, sinceWait, most, waits := false, 0, 0, 0
	q := &queueFull{room: func(string, int) bool {
		sinceWait++
		if !open {
			most = max(most, sinceWait)
		}
		return open
	}}
	wait := func(_ context.Context, d time.Duration) error {
		require.Equal(t, 30*time.Second, d)
		waits++
		sinceWait, open = 0, waits == 5
		return nil
	}
	from := newArchive(t)
	dir := preparedFolder(t)
	for i := range files {
		name := fmt.Sprintf("%03d.md", i)
		writeFiles(t, dir, name)
		from.put(i+1, name, "text of "+name, nil)
	}
	s := service{before: q.before}
	a, folder := s.applier(t, dir)
	a.pause = wait
	results, err := a.uploadAll(t.Context(), folder, a.compare(folder, inventory{}, contents{}))
	require.NoError(t, err)
	require.Len(t, results, files)
	require.Equal(t, 5, waits)
	require.Equal(t, maxRefusals, most)

	open, sinceWait, most, waits = false, 0, 0, 0
	i := importer{caller: caller{pause: wait, notice: io.Discard}, out: io.Discard}
	i.first.caller = &i.caller
	for range files {
		var full *noRoom
		require.ErrorAs(t, refusalOf(30*time.Second), &full)
		require.NoError(t, i.first.refuse(t.Context(), full, maxRefusals))
	}
	require.Equal(t, 3, waits, "the first round of an import waits too")
}

// The run ends between two requests of a later round: every refused item has the same reason.
func TestInTurnsKeepsTheRefusalOfAnItemThatIsNotAskedAgain(t *testing.T) {
	kept, asked := map[int]error{}, 0
	c := &caller{notice: io.Discard, pause: func(context.Context, time.Duration) error { return nil }}
	err := inTurns(t.Context(), c, []int{1, 2, 3}, func(int) error {
		asked++
		if asked > 4 {
			return errNotSent
		}
		return refusalOf(0)
	}, func(item int, reason error) { kept[item] = reason })
	require.ErrorIs(t, err, errNotSent)
	require.Len(t, kept, 3)
	for _, reason := range kept {
		require.ErrorContains(t, reason, "no answer before the end of the run: 503 queue: ingest queue is full")
	}
}

// refusalOf is the answer of a service without room in its queue.
func refusalOf(retryAfter time.Duration) error {
	return forUpload(&client.APIError{StatusCode: http.StatusServiceUnavailable, Code: "queue", Message: "ingest queue is full", RetryAfter: retryAfter})
}

func TestInTurnsWaitsOnlyForARoundThatWasRefusedWhole(t *testing.T) {
	var waited []time.Duration
	c := &caller{notice: io.Discard, pause: func(_ context.Context, d time.Duration) error {
		waited = append(waited, d)
		return nil
	}}
	// An item is refused while its number is above the number of pauses so far.
	items := []int{0, 3, 3, 1}
	var order []string
	err := inTurns(t.Context(), c, items, func(item int) error {
		order = append(order, fmt.Sprint(item))
		if item > len(waited) {
			return refusalOf(0)
		}
		return nil
	}, func(int, error) { t.Fatal("every item is taken") })
	require.NoError(t, err)
	require.Equal(t, []string{"0", "3", "3", "1", "3", "3", "1", "3", "3", "3", "3", "3", "3"}, order)
	require.Equal(t, []time.Duration{time.Second, time.Second, time.Second}, waited, "Retry-After left out counts one second; a round with an item taken needs no wait")
}

func TestInTurnsKeepsTheRefusalOfWhatIsLeftAtTheEnd(t *testing.T) {
	ctx, end := context.WithCancel(t.Context())
	c := &caller{notice: io.Discard, pause: func(ctx context.Context, d time.Duration) error {
		require.Equal(t, 7*time.Second, d)
		end()
		return ctx.Err()
	}}
	kept := map[int]error{}
	err := inTurns(ctx, c, []int{1, 2, 3}, func(item int) error {
		if item == 2 {
			return nil
		}
		return refusalOf(7 * time.Second)
	}, func(item int, reason error) { kept[item] = reason })
	require.NoError(t, err)
	require.Len(t, kept, 2)
	for _, item := range []int{1, 3} {
		require.ErrorContains(t, kept[item], "no answer before the end of the run: 503 queue: ingest queue is full")
	}
}

func TestInTurnsReturnsAnErrorThatEndsTheRun(t *testing.T) {
	c := &caller{notice: io.Discard, pause: pause}
	var order []int
	kept := map[int]error{}
	err := inTurns(t.Context(), c, []int{1, 2, 3, 4}, func(item int) error {
		order = append(order, item)
		switch item {
		case 1:
			return refusalOf(0)
		case 3:
			return errEndsRun
		}
		return nil
	}, func(item int, reason error) { kept[item] = reason })
	require.ErrorIs(t, err, errEndsRun)
	require.Equal(t, []int{1, 2, 3}, order)
	require.Len(t, kept, 1)
	require.Error(t, kept[1])
	require.False(t, errors.Is(kept[1], errEndsRun))
}

func TestImportNamesTheReasonOfARefusedDocumentWhoseFileIsThenRemoved(t *testing.T) {
	from := newArchive(t)
	for i, name := range []string{"a.md", "b.pdf"} {
		from.put(i+1, name, "text of "+name, nil)
	}
	copied := t.TempDir()
	from.run(t, "export", "--collection", "handbook", copied)
	files, err := filepath.Glob(filepath.Join(copied, filesName, "*-b.pdf"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	var to service
	to.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.ParseMultipartForm(1<<20) != nil || r.MultipartForm.File["file"][0].Filename != "b.pdf" {
			return false
		}
		if removeErr := os.Remove(files[0]); removeErr != nil {
			t.Error(removeErr)
		}
		return refuse(http.MethodPost, "/", http.StatusUnprocessableEntity, `{"error":"extraction","message":"document has no text","code":"no_text"}`)(w, r)
	}
	got := to.run(t, "import", copied)
	require.Equal(t, exitDifferent, got.code, got.stdout+got.stderr)
	require.Contains(t, got.stdout, "error    b.pdf (422 extraction: document has no text (extraction code no_text); ")
	require.Contains(t, got.stdout, "1 imported, 0 already there (content not compared), 0 not in the copy, 1 errors.")
	require.Len(t, to.documents, 1)
}
