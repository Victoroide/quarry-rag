// Package credential reads bounded local credential material and compact JWT data.
package credential

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// The errors of ReadFile name the check that failed, without the path.
var (
	ErrFileMissing     = errors.New("credential file is missing")
	ErrFileUnreadable  = errors.New("credential file cannot be read")
	ErrFileType        = errors.New("credential file is not a regular file")
	ErrFilePermissions = errors.New("credential file has denied permissions")
	ErrFileSize        = errors.New("credential file is too large")
)

// ReadFile reads a regular file with bounded size and permissions. The parent
// directory must be controlled by the operator. Symlinks must stay inside it.
func ReadFile(path string, limit int64, denied os.FileMode) ([]byte, error) {
	check := func(info os.FileInfo) error {
		switch {
		case !info.Mode().IsRegular():
			return ErrFileType
		case hasDeniedPermissions(info.Mode(), denied):
			return ErrFilePermissions
		case info.Size() > limit:
			return ErrFileSize
		}
		return nil
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, readError(err)
	}
	defer func() { _ = root.Close() }()
	name := filepath.Base(path)
	info, err := root.Stat(name)
	if err != nil {
		return nil, readError(err)
	}
	if checkErr := check(info); checkErr != nil {
		return nil, checkErr
	}
	file, err := root.OpenFile(name, readFlags, 0)
	if err != nil {
		return nil, readError(err)
	}
	defer func() { _ = file.Close() }()
	info, err = file.Stat()
	if err != nil {
		return nil, readError(err)
	}
	if checkErr := check(info); checkErr != nil {
		return nil, checkErr
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, readError(err)
	}
	if int64(len(data)) > limit {
		return nil, ErrFileSize
	}
	return data, nil
}

// readError drops the system error, because it can quote the path.
func readError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return ErrFileMissing
	}
	return ErrFileUnreadable
}
