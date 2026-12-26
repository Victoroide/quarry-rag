package main

import (
	"bytes"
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
	"syscall"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"golang.org/x/text/unicode/norm"
)

// defaultMaxFileBytes is the default upload limit of the service.
const defaultMaxFileBytes = 20 << 20

var errChanged = errors.New("changed while it was read")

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
	// encoded holds the text files among them that are not valid UTF-8.
	encoded map[string]bool
	infos   map[string]fs.FileInfo
	// skipped holds the reason for everything that does not count. A folder in it was not entered.
	skipped map[string]string
	// leftOut holds the files and folders that a pattern of leave_out names. A folder in it was not
	// entered. Unlike a skipped entry, it does not keep the documents below it.
	leftOut map[string]leftOutEntry
	// unmatched holds the patterns that fitted nothing.
	unmatched []string
	failures  map[string]failure
}

// scan sorts the names below a folder into files that count, skipped entries,
// entries that the patterns leave out, and failures.
func scan(fsys fs.FS, patterns ...pattern) contents {
	c := contents{names: map[string]string{}, digests: map[string]string{}, encoded: map[string]bool{}, infos: map[string]fs.FileInfo{}, skipped: map[string]string{}, leftOut: map[string]leftOutEntry{}, failures: map[string]failure{}}
	hits := make(leaveOutHits, len(patterns))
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
		// A pattern comes before the rules for skipped names, so that it also fits and names those.
		if found, left := hits.first(patterns, key); left {
			c.leftOut[key] = leftOutEntry{Path: key, Pattern: found, Folder: entry.IsDir()}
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
	c.unmatched = hits.unmatched(patterns)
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
	if !domain.IsUploadExtension(path.Ext(base)) {
		return "not a supported type"
	}
	return ""
}

// readFolder looks at the folder once and computes the digest of every file that
// counts. A file that did not change since an earlier look keeps its digest.
func readFolder(ctx context.Context, root *os.Root, maxFileBytes int64, earlier contents, patterns ...pattern) (contents, error) {
	c := scan(root.FS(), patterns...)
	return c, c.readFiles(ctx, root, maxFileBytes, earlier)
}

func (c contents) readFiles(ctx context.Context, root *os.Root, maxFileBytes int64, earlier contents) error {
	for key, name := range c.names {
		if err := ctx.Err(); err != nil {
			return err
		}
		// This information, unlike that of the directory entry, identifies the file on every system.
		info, err := root.Lstat(name)
		if err == nil && info.Size() > maxFileBytes {
			c.fail(key, failure{message: fmt.Sprintf("larger than %d bytes", maxFileBytes)})
			continue
		}
		digest, known := earlier.digests[key]
		encoded := earlier.encoded[key]
		if err == nil && (!known || !unchanged(earlier.infos[key], info)) {
			digest, encoded, err = digestFile(root, name, info)
		}
		if err != nil {
			c.fail(key, failure{message: err.Error(), unread: true})
			continue
		}
		c.digests[key], c.infos[key] = digest, info
		if encoded {
			c.encoded[key] = true
		}
	}
	return nil
}

// digestFile also reports whether the file is a text that is not valid UTF-8.
func digestFile(root *os.Root, name string, info fs.FileInfo) (digest string, encoded bool, err error) {
	hash, check := sha256.New(), utf8Check{}
	if err := copyFile(io.MultiWriter(hash, &check), root, name, info); err != nil {
		return "", false, err
	}
	return hex.EncodeToString(hash.Sum(nil)), check.foreignText(name), nil
}

// utf8Check looks for a byte that is not UTF-8 in what is written to it.
type utf8Check struct {
	start   []byte // The first bytes, which can be a byte order mark.
	rest    []byte // The start of a letter whose other bytes follow.
	invalid bool
}

func (u *utf8Check) Write(p []byte) (int, error) {
	if len(u.start) < 3 {
		u.start = append(u.start, p[:min(len(p), 3)]...)
	}
	if u.invalid {
		return len(p), nil
	}
	data := slices.Concat(u.rest, p)
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		if r == utf8.RuneError && size == 1 {
			if !utf8.FullRune(data) {
				break
			}
			u.invalid = true
			break
		}
		data = data[size:]
	}
	u.rest = bytes.Clone(data[:min(len(data), utf8.UTFMax)])
	return len(p), nil
}

// foreignText reports whether this is a file for which an encoding can be named, and is needed.
func (u *utf8Check) foreignText(name string) bool {
	return domain.IsEncodedExtension(path.Ext(name)) && u.foreign()
}

// foreign reports whether the text is not UTF-8 and has no byte order mark. With a mark the file
// tells its encoding, and the service names the wrong byte.
func (u *utf8Check) foreign() bool {
	return (u.invalid || len(u.rest) > 0) && !slices.ContainsFunc([]string{"\xef\xbb\xbf", "\xff\xfe", "\xfe\xff"}, func(mark string) bool {
		return bytes.HasPrefix(u.start, []byte(mark))
	})
}

// copyFile writes the content of a file that must stay the one that info describes.
func copyFile(w io.Writer, root *os.Root, name string, info fs.FileInfo) error {
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	// One byte more than expected is enough to see that the file grew.
	size, err := io.Copy(w, io.LimitReader(file, info.Size()+1))
	if err != nil {
		return err
	}
	after, err := file.Stat()
	if err != nil {
		return err
	}
	if size != info.Size() || !unchanged(info, after) {
		return errChanged
	}
	return nil
}

// bytesOf returns the content of a file, which must still have the digest of this look.
func (c contents) bytesOf(root *os.Root, key string) ([]byte, error) {
	var data bytes.Buffer
	if err := copyFile(&data, root, c.names[key], c.infos[key]); err != nil {
		return nil, err
	}
	// The ID is computed from the digest, so other bytes must never be sent with it.
	if sum := sha256.Sum256(data.Bytes()); hex.EncodeToString(sum[:]) != c.digests[key] {
		return nil, errChanged
	}
	return data.Bytes(), nil
}

// changedSince returns how the file at a path differs from this look, or nothing.
func (c contents) changedSince(root *os.Root, key string) string {
	if before, there := c.infos[key]; there {
		info, err := root.Lstat(c.names[key])
		if err == nil && unchanged(before, info) {
			// A file with the same size and time can hold other bytes: a copy that
			// keeps the time, a sync tool, a restore, or a clock that moves in steps.
			// Only the files whose stored copy is about to be deleted are read.
			digest, _, err := digestFile(root, c.names[key], info)
			switch {
			case err == nil && digest == c.digests[key]:
				return ""
			case err != nil && !errors.Is(err, errChanged) && !errors.Is(err, fs.ErrNotExist):
				return "the file could not be read before the deletion"
			}
		}
		return "the file changed before the deletion"
	}
	if c.leftOutAt(key) {
		// The file is there, and a pattern names it. The settings file shows that the folder is mounted.
		if _, err := root.Lstat(settingsName); err != nil {
			return "the folder could not be read before the deletion"
		}
		return ""
	}
	info, err := root.Lstat(key)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ENAMETOOLONG):
		// A folder without its settings file is itself gone, for example with its disk.
		if _, settingsErr := root.Lstat(settingsName); settingsErr != nil {
			return "the folder could not be read before the deletion"
		}
		return ""
	case err != nil:
		return "the path could not be read before the deletion"
	}
	// A system that ignores case finds a.md also when the folder has A.md.
	for _, other := range c.infos {
		if os.SameFile(other, info) {
			return ""
		}
	}
	return "the file came back before the deletion"
}

// unchanged reports whether two looks saw the same file with the same size and time.
func unchanged(before, after fs.FileInfo) bool {
	return after.Mode().IsRegular() && os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}
