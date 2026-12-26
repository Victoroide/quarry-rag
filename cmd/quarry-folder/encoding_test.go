package main

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUTF8CheckSeesLettersAcrossWrites(t *testing.T) {
	for text, want := range map[string]bool{
		"": false, "plain": false, "Größe 世界 🌍": false, "caf\xe9": true, "caf\xe9 later": true, "\xf6\xdf": true,
		"cut \xe4\xb8": true, "\ufffd": false, "\xff\xfea\x00": false, "\xfe\xff\x00a": false, "\xef\xbb\xbfé": false, "\xef\xbb\xbfcaf\xe9": false,
	} {
		for size := 1; size <= 5; size++ {
			var check utf8Check
			for rest := []byte(text); len(rest) > 0; {
				n, err := check.Write(rest[:min(size, len(rest))])
				require.NoError(t, err)
				rest = rest[n:]
			}
			require.Equal(t, want, check.foreign(), "%q in writes of %d", text, size)
		}
	}
}

// The settings file names the encoding of the text files that are not UTF-8. All other files
// are sent as before.
func TestApplyNamesTheEncodingOfTheSettings(t *testing.T) {
	dir := preparedFolder(t)
	writeFile(t, dir, "a.csv", "Gr\xf6\xdfe;b\n1;2\n")
	writeFile(t, dir, "b.csv", "Größe;b\n1;2\n")
	writeFile(t, dir, "c.html", "<p>caf\xe9</p>")
	writeFile(t, dir, "d.md", "caf\xe9")
	named := map[string]string{}
	var s service
	s.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			_, header, err := r.FormFile("file")
			require.NoError(t, err)
			named[header.Filename] = r.FormValue("encoding")
		}
		return false
	}
	got := s.run(t, "plan", dir)
	require.Contains(t, got.stdout, "Text files that are not UTF-8: 2. The service refuses them unless text_encoding in .quarry-folder.json names")

	settingsText := `{"version":1,"folder":"` + testFolder.String() + `","collection":"handbook","text_encoding":"windows-1252"}`
	writeFile(t, dir, settingsName, settingsText)
	got = s.run(t, "plan", dir)
	require.Contains(t, got.stdout, "Text files that are not UTF-8 and are read as windows-1252: 2.\n")
	require.Contains(t, s.run(t, "plan", "--json", dir).stdout, `"not_utf8": 2`)
	require.Empty(t, named)

	got = s.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Contains(t, got.stdout, "Text files that are not UTF-8 and are read as windows-1252: 2.\n", "the second look keeps what the first one read")
	require.Equal(t, map[string]string{"a.csv": "windows-1252", "b.csv": "", "c.html": "", "d.md": "windows-1252"}, named)

	// A new file is read again, and one that did not change keeps its result.
	writeFile(t, dir, "a.csv", "Größe;b\n1;3\n")
	clear(named)
	require.Equal(t, exitInStep, s.run(t, "apply", dir).code)
	require.Equal(t, map[string]string{"a.csv": ""}, named)

	writeFile(t, dir, settingsName, strings.Replace(settingsText, "windows-1252", "latin1", 1))
	require.Contains(t, s.run(t, "plan", dir).stderr, "text_encoding must be windows-1252")
}

// The original file of a document keeps its bytes, so the list of the copy has the encoding.
func TestCopyKeepsTheEncodingOfOriginalFiles(t *testing.T) {
	from := newArchive(t)
	for i, file := range []struct {
		name, text string
		version    any
	}{
		{"a.csv", "Gr\xf6\xdfe;b\n1;2\n", 4}, {"b.csv", "Größe;b\n1;2\n", 4}, {"c.html", "<meta charset=windows-1252>caf\xe9", 3},
		{"d.md", "Gr\xf6\xdfe", 3}, {"stored with U+FFFD.md", "Gr\xf6\xdfe", 2}, {"without a number.md", "Gr\xf6\xdfe", nil},
	} {
		id := from.put(i+1, file.name, file.text, nil)
		from.documents[from.find(id)]["extraction"] = map[string]any{"version": file.version}
	}
	dir := filepath.Join(t.TempDir(), "copy")
	for range 2 { // The second run downloads nothing and keeps what the first one found.
		got := from.run(t, "export", "--collection", "handbook", dir)
		require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	}
	require.EqualValues(t, 6, from.downloads.Load())
	named := map[string]string{}
	var to service
	to.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			_, header, err := r.FormFile("file")
			require.NoError(t, err)
			named[header.Filename] = r.FormValue("encoding")
		}
		return false
	}
	got := to.run(t, "import", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Equal(t, map[string]string{"a.csv": "windows-1252", "b.csv": "", "c.html": "", "d.md": "windows-1252", "stored with U+FFFD.md": "", "without a number.md": ""}, named)
}

// The copy names the encoding for every file that the service took with one, also a text without
// a known extension. A page declares its own, and a file of another type has none.
func TestExportNamesTheEncodingOfEveryText(t *testing.T) {
	from := newArchive(t)
	for i, file := range [][2]string{{"a.csv", typeOfTables}, {"README", typeOfText}, {"server.log", typeOfText}, {"page.html", typeOfText}, {"scan", "pdf"}, {"note.eml", "eml"}, {"table.ods", typeOfText}, {"letter.ODT", typeOfText}} {
		d := from.documents[from.find(from.put(i+1, file[0], "Gr\xf6\xdfe;b\n1;2\n", nil))]
		d["file_type"], d["extraction"] = file[1], map[string]any{"version": checkedVersion, "outdated": false}
	}
	dir := filepath.Join(t.TempDir(), "copy")
	got := from.run(t, "export", "--collection", "handbook", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	named := map[string]string{}
	var to service
	to.before = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			_, header, err := r.FormFile("file")
			require.NoError(t, err)
			named[header.Filename] = r.FormValue("encoding")
		}
		return false
	}
	// A program from before a format was read names the encoding of a text with its extension too.
	list, err := fs.ReadFile(os.DirFS(dir), listName)
	require.NoError(t, err)
	older := string(list)
	for _, name := range []string{"note.eml", "table.ods", "letter.ODT"} {
		require.Contains(t, older, `,"file_name":"`+name+`"`)
		older = strings.Replace(older, `"file_name":"`+name+`"`, `"encoding":"windows-1252","file_name":"`+name+`"`, 1)
	}
	writeFile(t, dir, listName, older)
	got = to.run(t, "import", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Equal(t, map[string]string{"a.csv": windows1252, "README": windows1252, "server.log": windows1252, "page.html": "", "scan": "", "note.eml": "", "table.ods": "", "letter.ODT": ""}, named)
}
