package unit

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	migrationManifest   = "testdata/migrations.sha256"
	migrationManifestAt = "test/unit/testdata/migrations.sha256"
	upgradeGuide        = "../../docs/deployment.md"
	upgradeGuideSource  = "docs/deployment.md"
	upgradeGuideHeading = "## Upgrades and Going Back"
)

// migrationDigests maps each migration file name to the SHA-256 of its text with
// line ends as LF.
func migrationDigests(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(migrationsDir)
	require.NoError(t, err)
	digests := make(map[string]string)
	for _, entry := range entries {
		if !migrationFilePattern.MatchString(entry.Name()) {
			continue
		}
		text, err := os.ReadFile(filepath.Join(migrationsDir, entry.Name()))
		require.NoError(t, err)
		sum := sha256.Sum256([]byte(strings.ReplaceAll(string(text), "\r\n", "\n")))
		digests[entry.Name()] = hex.EncodeToString(sum[:])
	}
	return digests
}

// recordedMigrations reads the manifest: one "<digest>  <file name>" line per migration.
func recordedMigrations(t *testing.T) map[string]string {
	t.Helper()
	text, err := os.ReadFile(migrationManifest)
	require.NoError(t, err)
	recorded := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(text)), "\n") {
		digest, name, ok := strings.Cut(line, "  ")
		require.True(t, ok, "%s: %q is not \"<digest>  <file name>\"", migrationManifestAt, line)
		require.NotContains(t, recorded, name, "%s names %s twice", migrationManifestAt, name)
		recorded[name] = digest
	}
	return recorded
}

// migrationProblems says, in file name order, what to do about every difference
// between the migrations of the tree and the manifest.
func migrationProblems(tree, recorded map[string]string) []string {
	names := make(map[string]bool, len(tree)+len(recorded))
	for name := range tree {
		names[name] = true
	}
	for name := range recorded {
		names[name] = true
	}
	var problems []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		digest, inTree := tree[name]
		want, known := recorded[name]
		switch {
		case !known:
			problems = append(problems, fmt.Sprintf("%s is new: add the line %q", name, digest+"  "+name))
		case !inTree:
			problems = append(problems, name+" is missing: restore it if a release has it, otherwise remove its line")
		case digest != want:
			problems = append(problems, fmt.Sprintf("%s changed: restore it if a release has it, otherwise record %s", name, digest))
		}
	}
	return problems
}

// upgradeSection returns the text of the upgrade section of the deployment guide.
func upgradeSection(t *testing.T) string {
	t.Helper()
	text, err := os.ReadFile(upgradeGuide)
	require.NoError(t, err)
	_, body, ok := strings.Cut(string(text), upgradeGuideHeading+"\n")
	require.True(t, ok, "%s has no %q section", upgradeGuideSource, upgradeGuideHeading)
	body, _, _ = strings.Cut(body, "\n## ")
	return body
}

// TestMigrationsMatchTheManifest finds a migration that changed after its release:
// every server that applied it would stop at start. The manifest holds digests, so
// the test needs no tags. The change that adds a migration also adds its line, and a
// release needs no update of its own.
func TestMigrationsMatchTheManifest(t *testing.T) {
	tree := migrationDigests(t)
	require.NotEmpty(t, tree)
	require.Empty(t, migrationProblems(tree, recordedMigrations(t)), "update %s", migrationManifestAt)
}

func TestMigrationProblems(t *testing.T) {
	tree := map[string]string{"001_a.sql": "x", "002_b.sql": "y", "004_d.sql": "z"}
	recorded := map[string]string{"001_a.sql": "x", "002_b.sql": "old", "003_c.sql": "w"}
	require.Equal(t, []string{
		"002_b.sql changed: restore it if a release has it, otherwise record y",
		"003_c.sql is missing: restore it if a release has it, otherwise remove its line",
		`004_d.sql is new: add the line "z  004_d.sql"`,
	}, migrationProblems(tree, recorded))
	require.Empty(t, migrationProblems(tree, tree))
}

// TestUpgradeGuideNamesTheNewestMigration fails in the change that adds a migration,
// because the guide then has to say from which release on the migrations differ.
func TestUpgradeGuideNamesTheNewestMigration(t *testing.T) {
	names := slices.Sorted(maps.Keys(migrationDigests(t)))
	require.NotEmpty(t, names)
	newest := names[len(names)-1][:3]
	require.Regexp(t, `\b`+newest+`\b`, upgradeSection(t),
		"%s, %q: name migration %s, and correct the statement that the releases since 0.3.0 have the same migrations",
		upgradeGuideSource, upgradeGuideHeading, newest)
}
