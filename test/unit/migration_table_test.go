package unit

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	migrationsDir          = "../../internal/store/postgres/migrations"
	migrationTableDoc      = "../../docs/configuration.md"
	migrationTableHeading  = "## Schema Migrations"
	migrationTableSource   = "docs/configuration.md"
	migrationTableNoRowMsg = "has no row in the schema migrations table"
)

// migrationFilePattern is the name the runner accepts for an embedded migration.
var migrationFilePattern = regexp.MustCompile(`^(\d{3})_[a-z0-9_]+\.sql$`)

// migrationRowPattern matches a table row that names a migration file in its
// first cell and carries a description in its second.
var migrationRowPattern = regexp.MustCompile("^\\| `([^`]+)` \\|(.*)\\|\\s*$")

type migrationRow struct {
	file        string
	description string
}

// migrationTableRows returns the rows of the table under the Schema Migrations
// heading, in document order. The table ends at the next heading of the same
// level.
func migrationTableRows(text string) []migrationRow {
	var rows []migrationRow
	inSection := false
	for line := range strings.SplitSeq(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "## ") {
			inSection = line == migrationTableHeading
			continue
		}
		if !inSection {
			continue
		}
		if match := migrationRowPattern.FindStringSubmatch(line); match != nil {
			rows = append(rows, migrationRow{file: match[1], description: strings.TrimSpace(match[2])})
		}
	}
	return rows
}

// migrationTableProblems compares the migration files with the table rows. Each
// file needs exactly one row, rows follow the order of the file names, and no
// row names a file that does not exist or has an empty description.
func migrationTableProblems(files []string, rows []migrationRow) []string {
	var problems []string
	known := make(map[string]bool, len(files))
	for _, file := range files {
		known[file] = true
	}
	seen := make(map[string]bool, len(rows))
	previous := ""
	for _, row := range rows {
		switch {
		case !known[row.file]:
			problems = append(problems, fmt.Sprintf("row %s names no embedded migration", row.file))
		case seen[row.file]:
			problems = append(problems, fmt.Sprintf("migration %s has more than one row", row.file))
		case previous != "" && row.file < previous:
			problems = append(problems, fmt.Sprintf("row %s follows %s out of order", row.file, previous))
		}
		if row.description == "" {
			problems = append(problems, fmt.Sprintf("row %s has no description", row.file))
		}
		seen[row.file] = true
		previous = row.file
	}
	for _, file := range files {
		if !seen[file] {
			problems = append(problems, fmt.Sprintf("migration %s %s", file, migrationTableNoRowMsg))
		}
	}
	return problems
}

func TestSchemaMigrationsTableNamesEveryMigration(t *testing.T) {
	entries, err := os.ReadDir(migrationsDir)
	require.NoError(t, err)
	var files []string
	for _, entry := range entries {
		if migrationFilePattern.MatchString(entry.Name()) {
			files = append(files, entry.Name())
		}
	}
	require.NotEmpty(t, files)

	text, err := os.ReadFile(migrationTableDoc)
	require.NoError(t, err)
	rows := migrationTableRows(string(text))
	require.Empty(t, migrationTableProblems(files, rows), "%s: update the table under %q", migrationTableSource, migrationTableHeading)
}

func TestMigrationTableProblems(t *testing.T) {
	files := []string{"001_init.sql", "002_next.sql", "003_last.sql"}
	row := func(file string) migrationRow { return migrationRow{file: file, description: "Adds a thing."} }

	tests := []struct {
		name string
		rows []migrationRow
		want []string
	}{
		{name: "complete", rows: []migrationRow{row(files[0]), row(files[1]), row(files[2])}},
		{
			name: "missing row",
			rows: []migrationRow{row(files[0]), row(files[2])},
			want: []string{"migration 002_next.sql " + migrationTableNoRowMsg},
		},
		{
			name: "no rows",
			want: []string{
				"migration 001_init.sql " + migrationTableNoRowMsg,
				"migration 002_next.sql " + migrationTableNoRowMsg,
				"migration 003_last.sql " + migrationTableNoRowMsg,
			},
		},
		{
			name: "unknown file",
			rows: []migrationRow{row(files[0]), row(files[1]), row("002_other.sql"), row(files[2])},
			want: []string{"row 002_other.sql names no embedded migration"},
		},
		{
			name: "duplicate row",
			rows: []migrationRow{row(files[0]), row(files[1]), row(files[1]), row(files[2])},
			want: []string{"migration 002_next.sql has more than one row"},
		},
		{
			name: "out of order",
			rows: []migrationRow{row(files[1]), row(files[0]), row(files[2])},
			want: []string{"row 001_init.sql follows 002_next.sql out of order"},
		},
		{
			name: "empty description",
			rows: []migrationRow{row(files[0]), {file: files[1]}, row(files[2])},
			want: []string{"row 002_next.sql has no description"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, migrationTableProblems(files, tc.rows))
		})
	}
}

func TestMigrationTableRows(t *testing.T) {
	text := strings.Join([]string{
		"## Earlier",
		"| `009_before.sql` | Not part of the table. |",
		"## Schema Migrations",
		"",
		"| File | Description |",
		"|---|---|",
		"| `001_init.sql` | Creates it. |",
		"| `002_next.sql` | Adds `a` and `b`; see [guide](guide.md#section). |",
		"| `003_blank.sql` |  |",
		"",
		"Prose after the table.",
		"### Subsection",
		"| `004_below.sql` | Still under the heading. |",
		"## Metrics",
		"| `005_after.sql` | Not part of the table. |",
	}, "\n")

	require.Equal(t, []migrationRow{
		{file: "001_init.sql", description: "Creates it."},
		{file: "002_next.sql", description: "Adds `a` and `b`; see [guide](guide.md#section)."},
		{file: "003_blank.sql"},
		{file: "004_below.sql", description: "Still under the heading."},
	}, migrationTableRows(text))
	require.Empty(t, migrationTableRows("## Other\n| `001_init.sql` | Text. |"))
}
