package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/google/uuid"
)

const (
	// settingsName is the settings file of a prepared folder. Its presence also
	// proves that the folder is mounted: an empty mount point does not have it.
	settingsName    = ".quarry-folder.json"
	settingsVersion = 1
	// windows1252 is the encoding that text_encoding can name, as the service calls it.
	windows1252 = "windows-1252"
	// maxSettingsBytes has room for the largest metadata that the service accepts.
	maxSettingsBytes = 1 << 20
)

// settings describes a folder. The UUID identifies it, not its name or place.
type settings struct {
	Version    int            `json:"version"`
	Folder     uuid.UUID      `json:"folder"`
	Collection string         `json:"collection"`
	DocType    string         `json:"doc_type"`
	Metadata   map[string]any `json:"metadata"`
	// TextEncoding is the encoding of text files that are not valid UTF-8. Without it the
	// service refuses them.
	TextEncoding string `json:"text_encoding,omitempty"`
	// LeaveOut names files and folders that are not synchronized; see compileLeaveOut.
	LeaveOut []string `json:"leave_out,omitempty"`

	// leaveOut is LeaveOut, checked and prepared by normalize.
	leaveOut []pattern
}

// normalize applies the label rules of the service, because the document IDs
// are computed from the labels as the service stores them.
func (s *settings) normalize() error {
	if s.Version != settingsVersion {
		return fmt.Errorf("version %d is not supported", s.Version)
	}
	if s.Folder == uuid.Nil {
		return errors.New("folder must be a UUID")
	}
	var err error
	if s.Collection, err = textutil.NormalizeLabel(s.Collection); err != nil {
		return fmt.Errorf("collection %w", err)
	}
	// An upload without a collection can receive the ID of any document of the
	// default collection, and would be lost when this program deletes it.
	if s.Collection == "" {
		return errors.New("collection must have a name")
	}
	if s.DocType, err = textutil.NormalizeLabel(s.DocType); err != nil {
		return fmt.Errorf("doc_type %w", err)
	}
	if s.DocType == "" {
		s.DocType = domain.DefaultDocType
	}
	if s.TextEncoding != "" && s.TextEncoding != windows1252 {
		return fmt.Errorf("text_encoding must be %s", windows1252)
	}
	if s.leaveOut, err = compileLeaveOut(s.LeaveOut); err != nil {
		return err
	}
	for _, name := range serviceFields {
		if _, ok := s.Metadata[name]; ok {
			return fmt.Errorf("metadata must not contain %s", name)
		}
	}
	return nil
}

func readSettings(root *os.Root) (settings, error) {
	info, err := root.Lstat(settingsName)
	if err == nil && !info.Mode().IsRegular() {
		// Opening a named pipe would wait for ever.
		return settings{}, fmt.Errorf("%s is a link or a special file", settingsName)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return settings{}, fmt.Errorf("the folder has no %s: it is not mounted, or it has to be prepared with init", settingsName)
	}
	if err != nil {
		return settings{}, err
	}
	file, err := root.Open(settingsName)
	if err != nil {
		return settings{}, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxSettingsBytes+1))
	if err != nil {
		return settings{}, err
	}
	if len(data) > maxSettingsBytes {
		return settings{}, fmt.Errorf("%s is larger than %d bytes", settingsName, maxSettingsBytes)
	}
	var s settings
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&s); err != nil {
		return settings{}, fmt.Errorf("%s: %w", settingsName, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return settings{}, fmt.Errorf("%s: text after the object", settingsName)
	}
	if err := s.normalize(); err != nil {
		return settings{}, fmt.Errorf("%s: %w", settingsName, err)
	}
	return s, nil
}

// writeSettings creates the settings file and never replaces one.
func writeSettings(root *os.Root, s settings) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	file, err := root.OpenFile(settingsName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		// Half a file would stop every later run.
		return errors.Join(err, root.Remove(settingsName))
	}
	return nil
}
