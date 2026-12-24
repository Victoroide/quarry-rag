package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const hostileID = "00000001-0000-4000-8000-000000000000"

// requireOnlyIn checks that a command wrote nothing beside its folder.
func requireOnlyIn(t *testing.T, parent, folder string) {
	t.Helper()
	for name := range snapshot(t, parent) {
		require.True(t, strings.HasPrefix(name, folder+"/"), "%s is outside of the folder", name)
	}
}

func TestExportFromAHostileService(t *testing.T) {
	for name, tc := range map[string]struct {
		ids  []string
		want string
	}{
		"path as an ID":    {[]string{"../../../evil"}, "not in the order of the IDs"},
		"other spelling":   {[]string{"{" + hostileID + "}"}, "not in the order of the IDs"},
		"an ID twice":      {[]string{hostileID, hostileID}, "not in the order of the IDs"},
		"descending order": {[]string{"00000002-0000-4000-8000-000000000000", hostileID}, "not in the order of the IDs"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newArchive(t)
			a.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/documents" {
					return a.contents(w, r)
				}
				var page []map[string]any
				for _, id := range tc.ids {
					page = append(page, map[string]any{"document_id": id, "collection": "handbook", "status": statusFailed})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"documents": page})
				return true
			}
			parent := t.TempDir()
			got := a.run(t, "export", "--collection", "handbook", filepath.Join(parent, "a"))
			require.NotEqual(t, exitInStep, got.code)
			require.Contains(t, got.stderr, tc.want)
			requireOnlyIn(t, parent, "a")
		})
	}
	t.Run("endless listing", func(t *testing.T) {
		a := newArchive(t)
		a.before = func(w http.ResponseWriter, _ *http.Request) bool {
			_, _ = w.Write([]byte(`{"documents":[],"next_after":"` + hostileID + `"}`))
			return true
		}
		require.Contains(t, a.run(t, "export", "--collection", "handbook", t.TempDir()).stderr, "does not advance")
	})
	t.Run("path as a name", func(t *testing.T) {
		a := newArchive(t)
		for i, name := range []string{"../../../up.txt", "/etc/passwd", `C:\up.txt`, "a/../../b", "\x00", "\xff/x"} {
			a.put(i+1, name, "text", nil)
		}
		parent := t.TempDir()
		got := a.run(t, "export", "--collection", "handbook", filepath.Join(parent, "a"))
		require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
		requireOnlyIn(t, parent, "a")
		require.Len(t, snapshot(t, filepath.Join(parent, "a", "files")), 6)
	})
}

func TestExportKeepsTheTokenAndTheAddressToItself(t *testing.T) {
	visited := 0
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { visited++ }))
	defer elsewhere.Close()
	bucket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Service-Token") != "" || strings.Contains(fmt.Sprint(r.Header), testToken) {
			t.Error("the bucket sees the service token")
		}
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
	}))
	defer bucket.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for name, tc := range map[string]struct{ address, want string }{
		"redirect of the bucket": {bucket.URL + "/x?signature=secret", "the bucket answered 307"},
		"no bucket":              {closed.URL + "/x?signature=secret", "download the original file: dial"},
		"local file":             {"file:///etc/passwd?signature=secret", "unsupported protocol scheme"},
		"no address":             {"http://a b/?signature=secret", "an address that is not valid"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newArchive(t)
			a.put(1, "a.md", "text", nil)
			a.before = func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, "/file") {
					return a.contents(w, r)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"url": tc.address, "expires_in": 900})
				return true
			}
			dir := t.TempDir()
			got := a.run(t, "export", "--collection", "handbook", dir)
			require.Equal(t, exitDifferent, got.code)
			require.Contains(t, got.stdout, tc.want)
			require.NotContains(t, got.stdout+got.stderr+fmt.Sprint(snapshot(t, dir)), "secret")
		})
	}
	t.Run("redirect of the service", func(t *testing.T) {
		a := newArchive(t)
		a.put(1, "", "text", nil)
		a.before = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/text") {
				return a.contents(w, r)
			}
			http.Redirect(w, r, elsewhere.URL, http.StatusFound)
			return true
		}
		require.Contains(t, a.run(t, "export", "--collection", "handbook", t.TempDir()).stdout, "error    text (302")
	})
	require.Zero(t, visited)
}

func TestExportWritesThroughNoLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links need a privilege")
	}
	outside := t.TempDir()
	writeFile(t, outside, "secret.txt", "untouched")
	for _, name := range []string{filesName, listName, journalName, nextListName} {
		t.Run(name, func(t *testing.T) {
			a := newArchive(t)
			a.put(1, "a.md", "text", nil)
			dir := t.TempDir()
			require.Equal(t, exitInStep, a.run(t, "export", "--collection", "handbook", dir).code)
			require.NoError(t, os.RemoveAll(filepath.Join(dir, name)))
			target := outside
			if name != filesName {
				target = filepath.Join(outside, "secret.txt")
			}
			require.NoError(t, os.Symlink(target, filepath.Join(dir, name)))
			_ = a.run(t, "export", "--collection", "handbook", dir)
			require.Equal(t, map[string]string{"secret.txt": "untouched"}, snapshot(t, outside))
			if name == filesName {
				return
			}
			// A link to another file of the folder is not followed either.
			inside := writeFile(t, dir, "mine.txt", "untouched")
			require.NoError(t, os.RemoveAll(filepath.Join(dir, name)))
			require.NoError(t, os.Symlink(filepath.Base(inside), filepath.Join(dir, name)))
			_ = a.run(t, "export", "--collection", "handbook", dir)
			require.Equal(t, "untouched", snapshot(t, dir)["mine.txt"])
		})
	}
}

func TestImportFromAHostileFolder(t *testing.T) {
	const secret = "a file outside of the folder"
	digest := digestOf([]byte(secret))
	line := func(id, path, digest string) string {
		return fmt.Sprintf(`{"document_id":%q,"kind":"file","path":%q,"file_name":"a.md","doc_type":"document","sha256":%q,"status":"completed"}`, id, path, digest)
	}
	own := "files/" + hostileID + "-a.md"
	for name, tc := range map[string]struct {
		lines  []string
		link   string
		want   string
		status int
	}{
		"path above the folder": {[]string{line(hostileID, "../secret.txt", digest)}, "", "line 2: path is not the one", exitFailed},
		"path with dots":        {[]string{line(hostileID, "files/"+hostileID+"/../../../secret.txt", digest)}, "", "line 2: path is not the one", exitFailed},
		"path with backslashes": {[]string{line(hostileID, "files/"+hostileID+`\..\..\..\secret.txt`, digest)}, "", "line 2: path is not the one", exitFailed},
		"file of another one":   {[]string{line("00000002-0000-4000-8000-000000000000", own, digest)}, "", "line 2: path is not the one", exitFailed},
		"no UUID":               {[]string{line("../secret", "files/../secret", digest)}, "", "line 2: document_id is not a UUID", exitFailed},
		"no digest":             {[]string{line(hostileID, own, "")}, "", "line 2: sha256 is not a digest", exitFailed},
		"another encoding":      {[]string{strings.Replace(line(hostileID, own, digest), `{`, `{"encoding":"latin1",`, 1)}, "", "line 2: encoding must be windows-1252", exitFailed},
		"twice":                 {[]string{line(hostileID, own, digest), line(hostileID, own, digest)}, "", "line 3: the document is listed twice", exitFailed},
		"no JSON":               {[]string{"{"}, "", "line 2: unexpected EOF", exitFailed},
		"link to the file":      {[]string{line(hostileID, own, digest)}, own, "the file is a link or a special file", exitDifferent},
		"link to the folder":    {[]string{line(hostileID, own, digest)}, filesName, "path escapes from parent", exitDifferent},
		"another content":       {[]string{line(hostileID, own, digestOf([]byte("x")))}, "", "the file does not match its SHA-256 digest", exitDifferent},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.link != "" && runtime.GOOS == "windows" {
				t.Skip("links need a privilege")
			}
			parent := t.TempDir()
			dir := filepath.Join(parent, "copy")
			writeFile(t, parent, "secret.txt", secret)
			writeFile(t, parent, hostileID+"-a.md", secret)
			writeFile(t, dir, listName, `{"version":1,"collection":"handbook","complete":true}`+"\n"+strings.Join(tc.lines, "\n")+"\n")
			switch tc.link {
			case "":
				writeFile(t, dir, own, secret)
			case filesName:
				require.NoError(t, os.Symlink(parent, filepath.Join(dir, filesName)))
			default:
				require.NoError(t, os.Mkdir(filepath.Join(dir, filesName), 0o700))
				require.NoError(t, os.Symlink(filepath.Join(parent, "secret.txt"), filepath.Join(dir, tc.link)))
			}
			var to service
			got := to.run(t, "import", dir)
			require.Equal(t, tc.status, got.code, got.stdout+got.stderr)
			require.Contains(t, got.stdout+got.stderr, tc.want)
			require.Empty(t, to.writes())
		})
	}
	t.Run("another version", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, listName, `{"version":2}`+"\n")
		require.Contains(t, new(service).run(t, "import", dir).stderr, "does not begin with a line for version 1")
		require.NoError(t, os.Remove(filepath.Join(dir, listName)))
		require.Contains(t, new(service).run(t, "import", dir).stderr, "no export has ended in it")
	})
}

func TestImportRefusesACopyOfAnotherCollection(t *testing.T) {
	from := newArchive(t)
	from.put(1, "a.md", "text", nil)
	dir := t.TempDir()
	require.Equal(t, exitInStep, from.run(t, "export", "--collection", "handbook", dir).code)
	var to service
	for _, name := range []string{"contracts", ""} {
		got := to.run(t, "import", "--collection", name, dir)
		require.Equal(t, exitFailed, got.code)
		require.Contains(t, got.stderr, fmt.Sprintf(`names the collection "handbook", and --collection %q`, name))
	}
	require.Empty(t, to.requests, "nothing is asked before the refusal")
	require.Equal(t, exitInStep, to.run(t, "import", "--collection", " handbook ", dir).code)
}

// TestImportOfATextCopyIntoItsSource brings back a deleted document. The one that
// is still there has the name of its file, which the text of the copy cannot keep.
func TestImportOfATextCopyIntoItsSource(t *testing.T) {
	a := newArchive(t)
	for i := range 2 {
		a.put(i+1, "a.md", "text", map[string]any{"source_file": "a.md"})
		a.documents[i]["s3_key"] = nil
	}
	dir := t.TempDir()
	require.Equal(t, exitInStep, a.run(t, "export", "--collection", "handbook", dir).code)
	a.documents = a.documents[:1]
	got := a.run(t, "import", dir)
	require.Equal(t, result{exitInStep, "Collection handbook: 1 imported, 1 already there (content not compared), 0 not in the copy, 0 errors.\n", got.stderr}, got)
}

func TestImportReportsWhatTheServiceKeeps(t *testing.T) {
	from := newArchive(t)
	id := from.put(1, "a.md", "text", map[string]any{"year": 2026.0})
	dir := t.TempDir()
	require.Equal(t, exitInStep, from.run(t, "export", "--collection", "handbook", dir).code)

	var got result
	for field, value := range map[string]any{"metadata": map[string]any{"year": 2025.0}, "file_name": "b.md", "doc_type": "other"} {
		other := newArchive(t)
		other.put(1, "a.md", "text", map[string]any{"year": 2026.0})
		other.documents[0][field] = value
		got = other.run(t, "import", dir)
		require.Equal(t, exitDifferent, got.code, field)
		require.Contains(t, got.stdout, "error    a.md (the service has it with another name, type or metadata, and keeps those; "+id+")")
	}

	elsewhere := newArchive(t)
	elsewhere.put(1, "a.md", "other text", nil)
	elsewhere.documents[0]["collection"] = "another"
	got = elsewhere.run(t, "import", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    a.md (409 conflict: document_id already exists with different content; "+id+")")

	failing := service{refuse: func(string) string { return "no answer of the model" }}
	got = failing.run(t, "import", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    a.md (the service could not process it: no answer of the model; ")
	failing.refuse = nil
	got = failing.run(t, "import", dir)
	require.Equal(t, exitInStep, got.code, "a failed document is sent again: "+got.stdout)

	// The first upload is stored, but its answer is lost and the token ends.
	lost := service{}
	lost.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/documents" {
			return false
		}
		return refuse(r.Method, "/", http.StatusUnauthorized, `{"error":"unauthorized","message":"no"}`)(w, r)
	}
	got = lost.run(t, "import", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stderr, "the run ended early")

	slow := service{slow: true}
	got = slow.run(t, "import", "--time-limit", "300ms", dir)
	require.Equal(t, exitDifferent, got.code)
	require.Contains(t, got.stdout, "error    a.md (still being processed at the time limit; ")
}
