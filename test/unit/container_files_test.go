package unit

import (
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fileSettings returns the settings of the server that name a file: the names
// that end in _FILE that the server code reads, and the variables that the
// configuration guide describes as a file path.
func fileSettings(t *testing.T) []string {
	t.Helper()
	names := map[string]bool{}
	for _, name := range serviceSettings(t) {
		if strings.HasSuffix(name, "_FILE") {
			names[name] = true
		}
	}
	guide, err := os.ReadFile("../../docs/configuration.md")
	require.NoError(t, err)
	text, _, _ := strings.Cut(string(guide), "## MCP Server Environment")
	row := regexp.MustCompile("(?m)^\\| `([A-Z][A-Z0-9_]*)` \\|.*\\| ([^|]*) \\|$")
	path := regexp.MustCompile(`(?i)\b(?:file path|path to)\b`)
	for _, match := range row.FindAllStringSubmatch(text, -1) {
		if path.MatchString(match[2]) {
			names[match[1]] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	require.NotEmpty(t, sorted)
	return sorted
}

// markdownPart returns the text from a heading line to the next heading of the
// same or a higher level.
func markdownPart(t *testing.T, text, heading string) string {
	t.Helper()
	start := strings.Index(text, "\n"+heading+"\n")
	require.GreaterOrEqual(t, start, 0, "no heading %q", heading)
	rest := text[start+len(heading)+2:]
	level := strings.Index(heading, " ")
	end := regexp.MustCompile("(?m)^#{1," + strconv.Itoa(level) + "} ").FindStringIndex(rest)
	if end == nil {
		return rest
	}
	return rest[:end[0]]
}

func TestGuidesNameEveryFileThatASettingNames(t *testing.T) {
	settings := fileSettings(t)
	backup, err := os.ReadFile("../../docs/backup-restore.md")
	require.NoError(t, err)
	deployment, err := os.ReadFile("../../docs/deployment.md")
	require.NoError(t, err)

	whatToBackUp := markdownPart(t, string(backup), "## What to Back Up")
	var unlisted []string
	for _, name := range settings {
		if !strings.Contains(whatToBackUp, "`"+name+"`") {
			unlisted = append(unlisted, name)
		}
	}
	require.Empty(t, unlisted, "What to Back Up does not list the files that these settings name")

	mounting := markdownPart(t, string(deployment), "### Files that Settings Name")
	for _, name := range settings {
		require.Contains(t, mounting, "`"+name+"`", "Files that Settings Name does not list %s", name)
	}

	// The guide shows a read-only mount and a path inside the container in the
	// environment file.
	mount := regexp.MustCompile(`(?m)^\s+- \S+:/\S+:ro$`)
	require.True(t, mount.MatchString(mounting), "the guide shows no read-only mount")
	entry := regexp.MustCompile(`(?m)^([A-Z][A-Z0-9_]*)=(/\S+)$`)
	found := entry.FindAllStringSubmatch(mounting, -1)
	require.NotEmpty(t, found, "the guide shows no path in the environment file")
	for _, match := range found {
		require.True(t, slices.Contains(settings, match[1]), "%s is not a setting that names a file", match[1])
	}

	// The files must be readable for the user that the image runs as.
	dockerfile, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)
	user := regexp.MustCompile(`(?m)^USER (\d+):\d+$`).FindStringSubmatch(string(dockerfile))
	require.NotNil(t, user, "the Dockerfile sets no numeric user")
	require.Contains(t, mounting, "`"+user[1]+"`", "the guide does not name the user of the image")
}
