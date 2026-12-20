//go:build linux && !race

package extractor

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSandboxKeepsStricterInheritedMemoryLimit(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	// The shell sets a 2 GiB address space limit, below the one the child asks for.
	shim := filepath.Join(t.TempDir(), "quarry-inherited-limit")
	script := fmt.Sprintf("#!/bin/sh\nulimit -v 2097152 || exit 1\nexec '%s' \"$@\"\n", self)
	require.NoError(t, os.WriteFile(shim, []byte(script), 0o700)) // #nosec G306 -- the test executes the script.
	sb, err := NewSandbox(SandboxConfig{Executable: shim, Timeout: 15 * time.Second, MemoryLimitMB: 8192})
	require.NoError(t, err)
	text, err := sb.Extract(t.Context(), FileTypePDF, sandboxPDF(""))
	require.NoError(t, err)
	require.Contains(t, text, "Archive operating hours.")
	_, err = sb.Extract(t.Context(), "allocate", nil)
	require.ErrorIs(t, err, ErrExtractionFailed)
}
