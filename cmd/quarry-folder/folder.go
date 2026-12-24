package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// defaultMaxFileBytes is the default upload limit of the service.
const defaultMaxFileBytes = 20 << 20

var (
	errChanged  = errors.New("changed while it was read")
	errTooLarge = errors.New("larger")
)

// failure is a problem with one path. Unread means that the content behind the
// path is unknown, so other files may be missing from the comparison too.
type failure struct {
	message string
	unread  bool
}

// contents is what one look at the folder found. Every key is a path with
// slashes in the Unicode form NFC, because systems store the same name in different forms.
type contents struct {
	// names holds the files that count, with their names as the system stores them.
	names map[string]string
	// digests holds the SHA-256 digests of the files that could be read.
	digests map[string]string
	// skipped holds the reason for everything that does not count. A folder in it was not entered.
	skipped  map[string]string
	failures map[string]failure
}

// scan sorts the names below a folder into files that count, skipped entries and failures.
func scan(fsys fs.FS) contents {
	c := contents{names: map[string]string{}, digests: map[string]string{}, skipped: map[string]string{}, failures: map[string]failure{}}
	// The function returns only SkipDir, so the walk visits everything it can reach.
	_ = fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, err error) error {
		if !utf8.ValidString(name) {
			// The service and JSON cannot carry the name. A file that seems to be
			// removed can be behind it, for example after a disk was mounted with
			// another character set.
			c.fail(strings.ToValidUTF8(name, "\uFFFD"), failure{message: "the name is not valid UTF-8", unread: true})
			return skipFolder(entry)
		}
		key := norm.NFC.String(name)
		if err != nil {
			c.fail(key, failure{message: err.Error(), unread: true})
			return fs.SkipDir
		}
		if name == "." {
			return nil
		}
		if len(key) > maxPathBytes {
			c.fail(key, failure{message: fmt.Sprintf("the path is longer than %d bytes", maxPathBytes), unread: true})
			return skipFolder(entry)
		}
		if reason := skipReason(name, entry); reason != "" {
			c.skipped[key] = reason
			return skipFolder(entry)
		}
		if entry.IsDir() {
			return nil
		}
		_, twice := c.names[key]
		if _, failed := c.failures[key]; twice || failed {
			delete(c.names, key)
			c.fail(key, failure{message: "another name differs only in its Unicode form"})
			return nil
		}
		c.names[key] = name
		return nil
	})
	return c
}

// fail records a failure. Two names can have the same key, and then a part that
// could not be read stays unread.
func (c contents) fail(key string, f failure) {
	f.unread = f.unread || c.failures[key].unread
	c.failures[key] = f
}

func skipFolder(entry fs.DirEntry) error {
	if entry != nil && entry.IsDir() {
		return fs.SkipDir
	}
	return nil
}

func skipReason(name string, entry fs.DirEntry) string {
	base := path.Base(name)
	switch {
	case strings.HasPrefix(base, "."), strings.HasPrefix(base, "~$"):
		return "hidden or temporary"
	case entry.IsDir():
		return ""
	case !entry.Type().IsRegular():
		// A link can lead out of the folder or back into it.
		return "a link or a special file"
	}
	if !slices.Contains([]string{".pdf", ".docx", ".doc", ".txt", ".md", ".markdown"}, strings.ToLower(path.Ext(base))) {
		return "not a supported type"
	}
	return ""
}

// readFolder looks at the folder once and computes the digest of every file that counts.
func readFolder(ctx context.Context, root *os.Root, maxFileBytes int64) (contents, error) {
	c := scan(root.FS())
	return c, c.readFiles(ctx, root, maxFileBytes)
}

func (c contents) readFiles(ctx context.Context, root *os.Root, maxFileBytes int64) error {
	for key, name := range c.names {
		if err := ctx.Err(); err != nil {
			return err
		}
		digest, err := readFile(root, name, maxFileBytes)
		if err != nil {
			c.fail(key, failure{message: err.Error(), unread: !errors.Is(err, errTooLarge)})
			continue
		}
		c.digests[key] = digest
	}
	return nil
}

func readFile(root *os.Root, name string, maxFileBytes int64) (string, error) {
	// This information, unlike that of the directory entry, identifies the file on every system.
	info, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	if info.Size() > maxFileBytes {
		return "", fmt.Errorf("%w than %d bytes", errTooLarge, maxFileBytes)
	}
	return digestFile(root, name, info)
}

// digestFile reads a file that must stay the one that info describes.
func digestFile(root *os.Root, name string, info fs.FileInfo) (string, error) {
	file, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	// One byte more than expected is enough to see that the file grew.
	size, err := io.Copy(hash, io.LimitReader(file, info.Size()+1))
	if err != nil {
		return "", err
	}
	after, err := file.Stat()
	if err != nil {
		return "", err
	}
	if size != info.Size() || !unchanged(info, after) {
		return "", errChanged
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// unchanged reports whether two looks saw the same file with the same size and time.
func unchanged(before, after fs.FileInfo) bool {
	return after.Mode().IsRegular() && os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}
