package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func openFolder(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func TestSettingsFileKeepsItsValues(t *testing.T) {
	root := openFolder(t, t.TempDir())
	written := settings{Version: 1, Folder: testFolder, Collection: "handbook", DocType: "contract", Metadata: map[string]any{"year": json.Number("2026")}}
	require.NoError(t, writeSettings(root, written))
	read, err := readSettings(root)
	require.NoError(t, err)
	require.Equal(t, written, read)

	other := written
	other.Collection = "other"
	require.ErrorIs(t, writeSettings(root, other), os.ErrExist)
	read, err = readSettings(root)
	require.NoError(t, err)
	require.Equal(t, written, read, "an existing file is never replaced")
}

func TestSettingsUseTheLabelsOfTheService(t *testing.T) {
	s := settings{Version: 1, Folder: testFolder, Collection: " Cafe\u0301 "}
	require.NoError(t, s.normalize())
	require.Equal(t, "Caf\u00e9", s.Collection)
	require.Equal(t, "document", s.DocType)
}

func TestReadSettingsRefuses(t *testing.T) {
	const folder = `"folder":"6194666f-370f-4a71-9373-817daa316df6"`
	for name, tc := range map[string]struct{ text, message string }{
		"no JSON":             {"", "EOF"},
		"text after it":       {`{"version":1,` + folder + `,"collection":"a"} {}`, "text after the object"},
		"unknown field":       {`{"version":1,` + folder + `,"collection":"a","colection":"b"}`, "unknown field"},
		"later version":       {`{"version":2,` + folder + `,"collection":"a"}`, "version 2 is not supported"},
		"no folder":           {`{"version":1,"collection":"a"}`, "folder must be a UUID"},
		"no collection":       {`{"version":1,` + folder + `}`, "collection must have a name"},
		"blank collection":    {`{"version":1,` + folder + `,"collection":" "}`, "collection must have a name"},
		"long collection":     {`{"version":1,` + folder + `,"collection":"` + strings.Repeat("a", 129) + `"}`, "collection exceeds"},
		"invalid type":        {`{"version":1,` + folder + `,"collection":"a","doc_type":"a\u0000"}`, "doc_type must not contain"},
		"metadata of service": {`{"version":1,` + folder + `,"collection":"a","metadata":{"source_file":"b"}}`, "must not contain source_file"},
		"metadata with mark":  {`{"version":1,` + folder + `,"collection":"a","metadata":{"folder_sync":{}}}`, "must not contain folder_sync"},
		"too large":           {strings.Repeat(" ", maxSettingsBytes+1), "larger than"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, settingsName), []byte(tc.text), 0o600))
			_, err := readSettings(openFolder(t, dir))
			require.ErrorContains(t, err, tc.message)
		})
	}
}

// A named pipe in place of the file would let the program wait for ever.
func TestReadSettingsRefusesWhatIsNoFile(t *testing.T) {
	root := openFolder(t, t.TempDir())
	require.NoError(t, root.Mkdir(settingsName, 0o700))
	_, err := readSettings(root)
	require.ErrorContains(t, err, "is a link or a special file")
}
