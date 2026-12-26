package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// The README and the guide name one release in their commands. A release replaces
// each of these places, and a place that it misses would send a person to an image
// that is older or newer than the Compose file that it takes from it.
func TestReleaseExamplesNameOneVersion(t *testing.T) {
	forms := []*regexp.Regexp{
		regexp.MustCompile(`(?m)^\s*image=ghcr\.io/victoroide/quarry-rag:(\d+\.\d+\.\d+)$`),
		regexp.MustCompile("a release number such as `(\\d+\\.\\d+\\.\\d+)`"),
		regexp.MustCompile(`(?m)^\s*tag=v(\d+\.\d+\.\d+)$`),
		regexp.MustCompile(`git checkout v(\d+\.\d+\.\d+)`),
	}
	seen := map[string]int{}
	root, err := os.OpenRoot(filepath.Join("..", ".."))
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	for _, name := range []string{"README.md", filepath.Join("docs", "deployment.md")} {
		data, readErr := root.ReadFile(name)
		require.NoError(t, readErr)
		for _, form := range forms {
			for _, match := range form.FindAllStringSubmatch(string(data), -1) {
				seen[match[1]]++
			}
		}
	}
	require.Len(t, seen, 1, "the examples name more than one release: %v", seen)

	// The newest release of the changelog, so that a release that changes none of the
	// places fails too.
	changelog, err := root.ReadFile("CHANGELOG.md")
	require.NoError(t, err)
	newest := regexp.MustCompile(`(?m)^## \[((\d+\.\d+)\.\d+)\]`).FindStringSubmatch(string(changelog))
	require.NotNil(t, newest, "the changelog names no release")
	require.Contains(t, seen, newest[1], "the examples must name the newest release")
	security, err := root.ReadFile("SECURITY.md")
	require.NoError(t, err)
	require.Contains(t, string(security), "latest release ("+newest[2]+".x)")
	for _, count := range seen {
		require.GreaterOrEqual(t, count, 5, "an example of a release is missing")
	}
}
