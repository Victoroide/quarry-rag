package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
)

// markField is the metadata field that ties a document to a file of a folder.
const markField = "folder_sync"

const (
	// maxCopies bounds the document IDs that one content of one file can use.
	maxCopies = 5
	// maxPathBytes bounds the path of a file, so that a document cannot carry
	// one that takes long to compare. No file system opens a longer path at once.
	maxPathBytes = 4096
)

// mark is the value of markField. Together with the collection and the type of
// the document it holds everything that the document ID is computed from.
type mark struct {
	Folder uuid.UUID `json:"folder"`
	// Path uses slashes and the Unicode form NFC.
	Path string `json:"path"`
	// SHA256 is the digest of the file as lowercase hexadecimal digits.
	SHA256 string `json:"sha256"`
	// Copy is above 0 only when the service refused the lower numbers.
	Copy int `json:"copy"`
	// Fields names the metadata fields that this program wrote. It is no part of the ID.
	Fields []string `json:"fields,omitempty"`
}

// documentID returns the ID of the document that holds one content of one file.
// The same file has the same ID in every run, so no run can store it twice, and
// a document whose ID does not follow from its mark was not made by this program.
// Stored documents depend on this computation: it must never change.
func (m mark) documentID(collection, docType string) uuid.UUID {
	// No part can contain a NUL character, so two different files cannot give the same name.
	name := strings.Join([]string{collection, docType, m.Path, m.SHA256, strconv.Itoa(m.Copy)}, "\x00")
	return uuid.NewSHA1(m.Folder, []byte(name))
}

// valid reports whether this program can have written the mark. Everybody who
// may upload can write metadata and compute an ID, so no part is trusted.
func (m mark) valid() bool {
	digest, err := hex.DecodeString(m.SHA256)
	return m.Folder != uuid.Nil && m.Copy >= 0 && m.Copy < maxCopies &&
		len(m.Path) <= maxPathBytes && fs.ValidPath(m.Path) && m.Path != "." && norm.NFC.IsNormalString(m.Path) &&
		err == nil && len(digest) == sha256.Size && m.SHA256 == hex.EncodeToString(digest)
}

// readMark returns the mark of a document. It reports false for a document
// without one and for a document whose ID does not follow from it, for example
// an upload by hand with copied metadata.
func readMark(id, collection, docType string, metadata map[string]any) (mark, bool) {
	value, ok := metadata[markField]
	if !ok {
		return mark{}, false
	}
	data, err := json.Marshal(value)
	if err != nil {
		return mark{}, false
	}
	var m mark
	if err := json.Unmarshal(data, &m); err != nil || !m.valid() {
		return mark{}, false
	}
	return m, m.documentID(collection, docType).String() == strings.ToLower(id)
}
