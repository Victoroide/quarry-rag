package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
)

const (
	// listName is the list of an exported collection.
	listName = "quarry-export.jsonl"
	// journalName has a line for every file of a run that has not ended.
	journalName = listName + ".part"
	// nextListName is the list that a run writes and that takes the place of the last one.
	nextListName = listName + ".new"
	// oldListName is the last list that had documents which a newer one lacks.
	oldListName = listName + ".old"
	listVersion = 1
	filesName   = "files"
	kindFile    = "file"
	kindText    = "text"
	// These are file types that the service reports.
	typeOfTables    = "csv"
	typeOfText      = "text"
	typeOfWorkbooks = "xlsx"
	// checkedVersion is the lowest extraction version that only releases gave which refuse a text
	// file that is not UTF-8. Earlier ones could store U+FFFD for each wrong byte.
	checkedVersion = 3
	// maxListLine has room for the largest metadata with every character escaped.
	maxListLine = 4 << 20
	// maxLabelBytes limits the part of a name on disk that comes from the document.
	maxLabelBytes = 150
	// maxOriginalBytes is the largest upload that a service can allow.
	maxOriginalBytes = 100 << 20
)

// listHeader is the first line of a list.
type listHeader struct {
	Version    int    `json:"version"`
	Collection string `json:"collection"`
	// Complete is false when a document of the list has no file.
	Complete bool `json:"complete"`
}

// listEntry is the line of one document. A document without a path was not copied.
type listEntry struct {
	DocumentID  string `json:"document_id"`
	Incarnation string `json:"incarnation,omitempty"`
	// Kind tells a file from the stored text of a document without one. A table without its
	// original file is a file that has the stored rows.
	Kind string `json:"kind,omitempty"`
	Path string `json:"path,omitempty"`
	// Encoding is the one that the upload has to name for a text file that is not UTF-8.
	Encoding string `json:"encoding,omitempty"`
	// FileName is the true name. The one in Path is only a label.
	FileName *string        `json:"file_name,omitempty"`
	DocType  string         `json:"doc_type"`
	Metadata map[string]any `json:"metadata,omitempty"`
	SHA256   string         `json:"sha256,omitempty"`
	Status   string         `json:"status"`
	Error    string         `json:"error,omitempty"`
}

// name returns what a person knows the document by.
func (e *listEntry) name() string {
	if e.FileName != nil && *e.FileName != "" {
		return *e.FileName
	}
	return "text"
}

// check refuses a line that could name anything but the file of its document, and drops an
// encoding that the service does not take any more.
func (e *listEntry) check() error {
	if !isDocumentID(e.DocumentID) {
		return errors.New("document_id is not a UUID in lowercase letters")
	}
	if e.Path == "" {
		return nil
	}
	label, ok := strings.CutPrefix(e.Path, filesName+"/"+e.DocumentID)
	if !ok || strings.Map(safeRune, label) != label {
		return errors.New("path is not the one of a file of the document")
	}
	if digest, err := hex.DecodeString(e.SHA256); err != nil || len(digest) != 32 {
		return errors.New("sha256 is not a digest")
	}
	if e.Kind != kindText && (e.Kind != kindFile || e.FileName == nil || *e.FileName == "") {
		return errors.New("kind must be text, or file with a file_name")
	}
	if e.FileName != nil && slices.Contains([]string{".eml", ".odt", ".ods"}, strings.ToLower(path.Ext(*e.FileName))) {
		e.Encoding = "" // A program that did not know these formats names one for a text with such a name.
	}
	if e.Encoding != "" && (e.Encoding != windows1252 || e.Kind != kindFile || !canNameEncoding(*e.FileName)) {
		return errors.New("encoding must be windows-1252, and only for a text file")
	}
	return nil
}

// canNameEncoding reports whether the service takes an encoding for a file with this name. It also
// does so for a text without a known extension, which an upload by hand can have.
func canNameEncoding(name string) bool {
	extension := path.Ext(name)
	return domain.IsEncodedExtension(extension) || !domain.IsUploadExtension(extension)
}

func isDocumentID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

// pathOf returns where the content of a document is kept. The ID comes first, so
// equal names and names that a system reserves cannot meet.
func pathOf(id, kind string, fileName *string) string {
	if kind == kindText {
		return filesName + "/" + id + ".txt"
	}
	label := strings.Map(safeRune, *fileName)
	if len(label) > maxLabelBytes {
		extension := path.Ext(label)
		if len(extension) > 20 {
			extension = ""
		}
		end := maxLabelBytes - len(extension)
		for !utf8.RuneStart(label[end]) {
			end--
		}
		label = label[:end] + extension
	}
	// Windows drops dots and spaces at the end of a name.
	return filesName + "/" + id + "-" + strings.TrimRight(label, ". ")
}

// safeRune replaces what a file system could refuse or read as part of a path.
func safeRune(r rune) rune {
	if r == utf8.RuneError || !unicode.IsPrint(r) || strings.ContainsRune(`/\:*?"<>|`, r) {
		return '_'
	}
	return r
}

// readList calls visit for each line of a list. Lines of a journal that cannot be
// read are left out, because a run can end while it writes one.
func readList(root *os.Root, name string, visit func(*listEntry) error) (listHeader, error) {
	var header listHeader
	info, err := root.Lstat(name)
	if err != nil {
		return header, err
	}
	if !info.Mode().IsRegular() {
		return header, fmt.Errorf("%s is a link or a special file", name)
	}
	file, err := root.Open(name)
	if err != nil {
		return header, err
	}
	defer func() { _ = file.Close() }()
	lines := bufio.NewScanner(file)
	lines.Buffer(nil, maxListLine)
	for number := 1; lines.Scan(); number++ {
		if number == 1 {
			if err := decodeLine(lines.Bytes(), &header); err != nil || header.Version != listVersion {
				return header, fmt.Errorf("%s does not begin with a line for version %d", name, listVersion)
			}
			continue
		}
		var entry listEntry
		err := decodeLine(lines.Bytes(), &entry)
		if err == nil {
			err = entry.check()
		}
		if err != nil && name == journalName {
			continue
		}
		if err == nil {
			err = visit(&entry)
		}
		if err != nil {
			return header, fmt.Errorf("%s, line %d: %w", name, number, err)
		}
	}
	if err := lines.Err(); err != nil {
		return header, fmt.Errorf("%s: %w", name, err)
	}
	if header.Version == 0 {
		return header, fmt.Errorf("%s is empty", name)
	}
	return header, nil
}

func decodeLine(line []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("text after the object")
	}
	return nil
}

func writeLine(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

// createFile makes a new file that only its owner can read. It removes an earlier
// one first and so never writes through a link.
func createFile(root *os.Root, name string) (*os.File, error) {
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
}

// saveFile gives the content its name only when it is complete on the disk.
func saveFile(root *os.Root, name, temporary string, data []byte) error {
	file, err := createFile(root, temporary)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = root.Rename(temporary, name)
	}
	if err != nil {
		return errors.Join(err, root.Remove(temporary))
	}
	return nil
}

// loadFile returns the content of a listed file, which must have the listed digest.
func loadFile(root *os.Root, entry *listEntry) ([]byte, error) {
	info, err := root.Lstat(entry.Path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("the file is a link or a special file")
	}
	if info.Size() > maxOriginalBytes {
		return nil, fmt.Errorf("the file is larger than %d bytes", maxOriginalBytes)
	}
	var data bytes.Buffer
	if err := copyFile(&data, root, entry.Path, info); err != nil {
		return nil, err
	}
	if digestOf(data.Bytes()) != entry.SHA256 {
		return nil, errors.New("the file does not match its SHA-256 digest")
	}
	return data.Bytes(), nil
}
