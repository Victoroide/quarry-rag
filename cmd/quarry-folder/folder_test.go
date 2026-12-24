package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

const (
	composed   = "caf\u00e9.md"
	decomposed = "cafe\u0301.md"
)

func file(text string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(text), Mode: 0o600} }

func TestScanSelectsFiles(t *testing.T) {
	c := scan(fstest.MapFS{
		"a.md": file(""), "sub/B.PDF": file(""), "sub/deep/c.docx": file(""), "d.doc": file(""), "g.pptx": file(""), "i.xlsx": file(""), "e.txt": file(""), "f.markdown": file(""), "h.html": file(""), "i.HTM": file(""),
		"picture.png": file(""), "README": file(""),
		settingsName: file(""), ".git/config.md": file(""), "sub/.hidden.md": file(""), "~$d.docx": file(""),
		"link.md": {Mode: fs.ModeSymlink}, "linked": {Mode: fs.ModeSymlink}, "pipe.txt": {Mode: fs.ModeNamedPipe},
		decomposed: file(""),
	})
	require.Equal(t, map[string]string{
		"a.md": "a.md", "sub/B.PDF": "sub/B.PDF", "sub/deep/c.docx": "sub/deep/c.docx", "d.doc": "d.doc", "g.pptx": "g.pptx", "i.xlsx": "i.xlsx", "e.txt": "e.txt", "f.markdown": "f.markdown", "h.html": "h.html", "i.HTM": "i.HTM",
		composed: decomposed,
	}, c.names)
	require.Equal(t, map[string]string{
		"picture.png": "not a supported type", "README": "not a supported type",
		settingsName: "hidden or temporary", ".git": "hidden or temporary", "sub/.hidden.md": "hidden or temporary", "~$d.docx": "hidden or temporary",
		"link.md": "a link or a special file", "linked": "a link or a special file", "pipe.txt": "a link or a special file",
	}, c.skipped)
	require.Empty(t, c.failures)
}

// Linux and Windows can hold both names in one folder.
func TestScanRefusesNamesThatAreEqualInNFC(t *testing.T) {
	c := scan(fstest.MapFS{composed: file("one"), decomposed: file("two"), "a.md": file("")})
	require.Equal(t, map[string]string{"a.md": "a.md"}, c.names)
	require.Equal(t, map[string]failure{composed: {message: "another name differs only in its Unicode form"}}, c.failures)
}

// badNames lists names that no portable file system in a test accepts.
type badNames struct{ fstest.MapFS }

func (b badNames) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := b.MapFS.ReadDir(name)
	for i, entry := range entries {
		switch entry.Name() {
		case "file.md":
			entries[i] = renamed{entry, "bad\xff.md"}
		case "folder":
			entries[i] = renamed{entry, "bad\xfe"}
		}
	}
	return entries, err
}

type renamed struct {
	fs.DirEntry
	name string
}

func (r renamed) Name() string { return r.name }

func TestScanReportsNamesThatAreNotUTF8(t *testing.T) {
	c := scan(badNames{fstest.MapFS{"file.md": file(""), "folder/a.md": file(""), "z.md": file("")}})
	require.Equal(t, map[string]string{"z.md": "z.md"}, c.names)
	const message = "the name is not valid UTF-8"
	require.Equal(t, map[string]failure{"bad\uFFFD.md": {message, true}, "bad\uFFFD": {message, true}}, c.failures)
}

// unreadable refuses one folder, as a missing permission or a lost network disk does.
type unreadable struct {
	fstest.MapFS
	folder string
}

func (u unreadable) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := u.MapFS.ReadDir(name)
	if name == u.folder {
		// A folder can fail after some of its entries.
		return entries[:1], errors.New("no answer")
	}
	return entries, err
}

func TestScanReportsFoldersThatCannotBeRead(t *testing.T) {
	files := fstest.MapFS{"a.md": file(""), "sub/b.md": file(""), "sub/c.md": file("")}
	c := scan(unreadable{files, "sub"})
	require.Equal(t, map[string]string{"a.md": "a.md"}, c.names)
	require.Equal(t, map[string]failure{"sub": {message: "no answer", unread: true}}, c.failures)

	c = scan(unreadable{files, "."})
	require.Empty(t, c.names)
	require.Equal(t, map[string]failure{".": {message: "no answer", unread: true}}, c.failures)
}

func writeFile(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	return path
}

func TestReadFolderComputesDigests(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "sub/a.md", "test")
	writeFile(t, dir, "large.md", "12345")
	c, err := readFolder(t.Context(), openFolder(t, dir), 4, contents{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"sub/a.md": testMark().SHA256}, c.digests)
	require.Equal(t, map[string]failure{"large.md": {message: "larger than 4 bytes"}}, c.failures)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = readFolder(ctx, openFolder(t, dir), 4, contents{})
	require.ErrorIs(t, err, context.Canceled)
}

// A file that cannot be read may hold the content of a file that seems to be removed.
func TestReadFilesReportsWhatCouldNotBeRead(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.md", "test")
	c := scan(fstest.MapFS{"a.md": file(""), "vanished.md": file("")})
	require.NoError(t, c.readFiles(t.Context(), openFolder(t, dir), 4, contents{}))
	require.Equal(t, map[string]string{"a.md": testMark().SHA256}, c.digests)
	require.Len(t, c.failures, 1)
	require.True(t, c.failures["vanished.md"].unread)
}

// A program can keep the size and the time of a file that it writes.
func TestBytesOfNeedTheSameDigest(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "a.md", "text")
	root := openFolder(t, dir)
	c, err := readFolder(t.Context(), root, 4, contents{})
	require.NoError(t, err)
	data, err := c.bytesOf(root, "a.md")
	require.NoError(t, err)
	require.Equal(t, "text", string(data))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("TEXT"), 0o600))
	require.NoError(t, os.Chtimes(path, time.Time{}, info.ModTime()))
	_, err = c.bytesOf(root, "a.md")
	require.ErrorIs(t, err, errChanged)
}

func TestReadFolderDoesNotFollowLinks(t *testing.T) {
	outside, dir := t.TempDir(), t.TempDir()
	secret := writeFile(t, outside, "secret.md", "private")
	if err := os.Symlink(secret, filepath.Join(dir, "file.md")); err != nil {
		t.Skipf("links are not available: %v", err)
	}
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "folder")))
	require.NoError(t, os.Symlink(dir, filepath.Join(dir, "loop")))
	c, err := readFolder(t.Context(), openFolder(t, dir), 100, contents{})
	require.NoError(t, err)
	require.Empty(t, c.digests)
	require.Len(t, c.skipped, 3)
}

func TestDigestFileRefusesAFileThatChanged(t *testing.T) {
	rewrite := func(t *testing.T, path, text string) {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
		require.NoError(t, os.Chtimes(path, time.Time{}, info.ModTime()))
	}
	for name, change := range map[string]func(t *testing.T, path string){
		"grew":      func(t *testing.T, path string) { rewrite(t, path, "longer text") },
		"shrank":    func(t *testing.T, path string) { rewrite(t, path, "") },
		"same size": func(t *testing.T, path string) { require.NoError(t, os.Chtimes(path, time.Time{}, time.Unix(1, 0))) },
		"replaced": func(t *testing.T, path string) {
			info, err := os.Stat(path)
			require.NoError(t, err)
			next := writeFile(t, filepath.Dir(path), "next", "TEXT")
			require.NoError(t, os.Chtimes(next, time.Time{}, info.ModTime()))
			require.NoError(t, os.Rename(next, path))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeFile(t, dir, "a.md", "text")
			root := openFolder(t, dir)
			info, err := root.Lstat("a.md")
			require.NoError(t, err)
			_, _, err = digestFile(root, "a.md", info)
			require.NoError(t, err)
			change(t, path)
			_, _, err = digestFile(root, "a.md", info)
			require.ErrorIs(t, err, errChanged)
		})
	}
}

// A disk that is mounted with another character set shows the same files under names that are not UTF-8.
func TestDocumentsStayWhenNamesCannotBeRead(t *testing.T) {
	c := scan(badNames{fstest.MapFS{"folder/a.md": file("")}})
	documents := []document{stored("caf\u00e9/a.md", "one")}
	require.Contains(t, comparison{folder: c, documents: documents, docType: "document", deleteUpTo: 9}.decide(), action{
		Kind: actionKeep, Path: "caf\u00e9/a.md", DocumentID: documents[0].ID, Reason: "not found, but a part of the folder could not be read",
	})
}

func TestScanRefusesPathsThatAreTooLong(t *testing.T) {
	folder := strings.Repeat("a/", maxPathBytes/2-2)
	c := scan(fstest.MapFS{folder + "b.md": file(""), folder + "bb.md": file(""), folder + "sub/c.md": file("")})
	require.Equal(t, map[string]string{folder + "b.md": folder + "b.md"}, c.names)
	message := fmt.Sprintf("the path is longer than %d bytes", maxPathBytes)
	require.Equal(t, map[string]failure{folder + "bb.md": {message, true}, folder + "sub/c.md": {message, true}}, c.failures)
}

func TestAnUnreadNameStaysUnread(t *testing.T) {
	dir := t.TempDir()
	root := openFolder(t, dir)
	writeFile(t, dir, "bad\uFFFD.md", "too large")
	c := scan(badNames{fstest.MapFS{"bad\uFFFD.md": file("too large"), "file.md": file("")}})
	require.NoError(t, c.readFiles(t.Context(), root, 1, contents{}))
	require.Equal(t, map[string]failure{"bad\uFFFD.md": {"larger than 1 bytes", true}}, c.failures)
}

// Every extension that the service takes counts, in any case.
func TestScanSelectsEveryExtensionOfTheService(t *testing.T) {
	files, want := fstest.MapFS{}, map[string]string{}
	for _, extension := range domain.UploadExtensions {
		for _, name := range []string{"file" + extension, "UPPER" + strings.ToUpper(extension)} {
			files[name], want[name] = file(""), name
		}
	}
	c := scan(files)
	require.Equal(t, want, c.names)
	require.Empty(t, c.skipped)
}
