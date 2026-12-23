//go:build unix

package credential

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestReadFileNamesFailedCheck(t *testing.T) {
	const limit = 8
	outside := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.WriteFile(outside, []byte("data"), 0o600))
	for _, tc := range []struct {
		name    string
		want    error
		prepare func(path string) error
	}{
		{"good", nil, func(path string) error { return os.WriteFile(path, []byte("data"), 0o600) }},
		{"missing", ErrFileMissing, func(string) error { return nil }},
		{"link to outside", ErrFileUnreadable, func(path string) error { return os.Symlink(outside, path) }},
		{"pipe", ErrFileType, func(path string) error { return unix.Mkfifo(path, 0o600) }},
		{"group can write", ErrFilePermissions, func(path string) error {
			if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
				return err
			}
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			return os.Chmod(path, info.Mode().Perm()|0o020)
		}},
		{"too large", ErrFileSize, func(path string) error { return os.WriteFile(path, make([]byte, limit+1), 0o600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "credential")
			require.NoError(t, tc.prepare(path))
			data, err := ReadFile(path, limit, 0o022)
			require.Equal(t, tc.want, err)
			require.Equal(t, tc.want == nil, data != nil)
		})
	}
}
