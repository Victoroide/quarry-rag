package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// A folder that was synchronized before it held pages is complete after the
// next apply, and a plan before it shows them as new files.
func TestPagesOfASynchronizedFolderComeWithTheNextApply(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "guide.md", "guide")
	var s service
	s.store(testFolder, "guide.md", "guide")
	require.Equal(t, exitInStep, s.run(t, "plan", dir).code)

	writeFile(t, dir, "site/index.html", "<p>index</p>")
	writeFile(t, dir, "site/OLD.HTM", "<p>old</p>")
	got := s.run(t, "plan", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Equal(t, "upload   site/OLD.HTM\nupload   site/index.html\n1 unchanged, 2 upload, 1 skipped. Collection handbook: 0 documents of others.\n", got.stdout)
	require.Empty(t, s.writes())

	got = s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout)
	require.Equal(t, []string{"guide.md=guide", "site/OLD.HTM=<p>old</p>", "site/index.html=<p>index</p>"}, s.paths())

	s.requests = nil
	require.Equal(t, result{exitInStep, "3 unchanged, 1 skipped. Collection handbook: 0 documents of others.\n", ""}, s.run(t, "apply", dir))
	require.Empty(t, s.writes())
}

// The name of a document is its path, so a page does not replace the Markdown
// file beside it, and neither is deleted for the other.
func TestPageBesideAFileOfTheSameName(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.md", "# text")
	writeFile(t, dir, "a.html", "<p>page</p>")
	var s service
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Equal(t, []string{"a.html=<p>page</p>", "a.md=# text"}, s.paths())

	writeFile(t, dir, "a.html", "<p>page changed</p>")
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout)
	require.Contains(t, got.stdout, "1 unchanged, 1 replace, 1 delete")
	require.Equal(t, []string{"a.html=<p>page changed</p>", "a.md=# text"}, s.paths())
}

// The service refuses a page that is not UTF-8 and declares no encoding that it
// reads. The program names that file, sends the others and reports the difference.
func TestPageThatIsNotUTF8DoesNotStopTheRun(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "good.html", "<p>good</p>")
	writeFile(t, dir, "latin.html", "<p>caf\xe9</p>")
	writeFile(t, dir, "z.htm", "<p>after</p>")
	var s service
	s.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			return false
		}
		data, err := io.ReadAll(file)
		if err != nil || utf8.Valid(data) {
			return false
		}
		w.WriteHeader(http.StatusUnsupportedMediaType)
		_, _ = w.Write([]byte(`{"error":"extraction","message":"text is not valid UTF-8: the first byte that is not valid is at offset 10, counted from 0; convert the file to UTF-8, or to UTF-16 with a byte order mark; a text or table in windows-1252 is also read when the form field encoding names it","code":"unsupported_type"}`))
		return true
	}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    latin.html (415 extraction: text is not valid UTF-8")
	require.Equal(t, 1, strings.Count(got.stdout, "error    "))
	require.Equal(t, []string{"good.html=<p>good</p>", "z.htm=<p>after</p>"}, s.paths())
}

// A release from before the tables can call their text outdated too, by its rules for text. It takes
// the file for the same document, so nothing is left to do.
func TestOutdatedTextOfATableInAnOlderService(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "prices.csv", "a;b\n1;2\n")
	var s service
	d := s.documents[s.find(s.store(testFolder, "prices.csv", "a;b\n1;2\n"))]
	d["file_type"], d["extraction"] = "text", map[string]any{"version": 2, "outdated": true}
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Len(t, s.documents, 1)
}

// A service that did not read tables and messages stored them as plain text. After its update, the next apply
// sends the files again, and an older service does not get them with every run.
func TestTablesAndMessagesThatWereStoredAsTextAreSentAgain(t *testing.T) {
	dir := preparedFolder(t)
	var s service
	for _, name := range []string{"notes.txt", "prices.csv", "UNITS.TSV", "Note.EML"} {
		writeFile(t, dir, name, "a;b\n1;2\n")
		id := s.store(testFolder, name, "a;b\n1;2\n")
		d := s.documents[s.find(id)]
		d["file_type"], d["extraction"] = "text", map[string]any{"version": 2, "outdated": false}
	}
	require.Equal(t, exitInStep, s.run(t, "plan", dir).code)

	s.reserved = map[string]bool{} // The service refuses other text under an ID that it knows.
	for _, d := range s.documents {
		d["extraction"] = map[string]any{"version": 2, "outdated": true}
		s.reserved[d["document_id"].(string)] = true
	}
	require.Contains(t, s.run(t, "plan", dir).stdout, "replace  Note.EML\nreplace  UNITS.TSV\nreplace  prices.csv\n1 unchanged, 3 replace, ")
	got := s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Contains(t, got.stdout, "3 replace, 3 delete")
	require.Len(t, s.documents, 4)
	s.requests = nil
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Empty(t, s.writes())
}

func TestHelpNamesEveryExtensionOfTheService(t *testing.T) {
	var s service
	got := s.run(t, "help")
	require.Equal(t, exitInStep, got.code)
	require.Contains(t, got.stdout, domain.UploadExtensionsText())
}
