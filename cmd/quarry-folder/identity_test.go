package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

var testFolder = uuid.MustParse("6194666f-370f-4a71-9373-817daa316df6")

func testMark() mark {
	return mark{Folder: testFolder, Path: "sub/a.md", SHA256: "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"}
}

// Stored documents are found again by this value. If the test fails, every
// document of every folder would become a foreign one.
func TestDocumentIDNeverChanges(t *testing.T) {
	require.Equal(t, "cc2b1e6c-e2d9-59a7-9c52-a79149fe6fe4", testMark().documentID("handbook", "document").String())
}

func TestDocumentIDDependsOnEveryPart(t *testing.T) {
	original := testMark().documentID("handbook", "document")
	seen := map[uuid.UUID]bool{original: true}
	for name, change := range map[string]func(m *mark, collection, docType *string){
		"folder":        func(m *mark, _, _ *string) { m.Folder = uuid.MustParse("6194666f-370f-4a71-9373-817daa316df7") },
		"path":          func(m *mark, _, _ *string) { m.Path = "sub/A.md" },
		"content":       func(m *mark, _, _ *string) { m.SHA256 = "0" + m.SHA256[1:] },
		"copy":          func(m *mark, _, _ *string) { m.Copy = 1 },
		"collection":    func(_ *mark, collection, _ *string) { *collection = "other" },
		"document type": func(_ *mark, _, docType *string) { *docType = "contract" },
	} {
		m, collection, docType := testMark(), "handbook", "document"
		change(&m, &collection, &docType)
		id := m.documentID(collection, docType)
		require.False(t, seen[id], "%s must change the ID", name)
		seen[id] = true
	}
}

// metadataOf returns the metadata as the listing returns it.
func metadataOf(t *testing.T, value any) map[string]any {
	t.Helper()
	data, err := json.Marshal(map[string]any{markField: value, "doc_type": "document"})
	require.NoError(t, err)
	var metadata map[string]any
	require.NoError(t, json.Unmarshal(data, &metadata))
	return metadata
}

func TestReadMarkAcceptsOnlyTheComputedID(t *testing.T) {
	m := testMark()
	id := m.documentID("handbook", "document").String()
	got, ok := readMark(id, "handbook", "document", metadataOf(t, m))
	require.True(t, ok)
	require.Equal(t, m, got)

	copied := "49485ecf-d9d8-538b-852e-eda5274f7725"
	for name, refused := range map[string]func() (mark, bool){
		"copied to another document":   func() (mark, bool) { return readMark(copied, "handbook", "document", metadataOf(t, m)) },
		"copied to another collection": func() (mark, bool) { return readMark(id, "other", "document", metadataOf(t, m)) },
		"another document type":        func() (mark, bool) { return readMark(id, "handbook", "contract", metadataOf(t, m)) },
		"changed path": func() (mark, bool) {
			changed := m
			changed.Path = "sub/b.md"
			return readMark(id, "handbook", "document", metadataOf(t, changed))
		},
		"no mark":     func() (mark, bool) { return readMark(id, "handbook", "document", map[string]any{"path": "sub/a.md"}) },
		"no metadata": func() (mark, bool) { return readMark(id, "handbook", "document", nil) },
		"wrong form":  func() (mark, bool) { return readMark(id, "handbook", "document", metadataOf(t, "sub/a.md")) },
	} {
		_, ok := refused()
		require.False(t, ok, name)
	}
}

// Everybody who may upload can compute the ID of any mark.
func TestReadMarkRefusesPartsThatNoFileHas(t *testing.T) {
	for name, change := range map[string]func(m *mark){
		"no folder":           func(m *mark) { m.Folder = uuid.Nil },
		"no path":             func(m *mark) { m.Path = "" },
		"the folder itself":   func(m *mark) { m.Path = "." },
		"path from the root":  func(m *mark) { m.Path = "/x" },
		"path out of it":      func(m *mark) { m.Path = "../x" },
		"path not in NFC":     func(m *mark) { m.Path = decomposed },
		"no digest":           func(m *mark) { m.SHA256 = "" },
		"short digest":        func(m *mark) { m.SHA256 = m.SHA256[2:] },
		"uppercase digest":    func(m *mark) { m.SHA256 = strings.ToUpper(m.SHA256) },
		"digest with letters": func(m *mark) { m.SHA256 = "x" + m.SHA256[1:] },
		"negative copy":       func(m *mark) { m.Copy = -1 },
		"copy never used":     func(m *mark) { m.Copy = maxCopies },
		"path without end":    func(m *mark) { m.Path = strings.Repeat("a/", maxPathBytes/2) + "a" },
	} {
		m := testMark()
		change(&m)
		_, ok := readMark(m.documentID("handbook", "document").String(), "handbook", "document", metadataOf(t, m))
		require.False(t, ok, name)
	}
}

func TestStillThereEndsForEveryPath(t *testing.T) {
	c := contents{skipped: map[string]string{"sub": "a link"}}
	for _, name := range []string{"", ".", "/", "/x", "..", "../x", "a//b", "x"} {
		require.Empty(t, c.stillThere(name), name)
	}
	require.Equal(t, "a link", c.stillThere("sub/x"))
}
