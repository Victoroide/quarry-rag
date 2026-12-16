package unit

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// changelogSubsections lists the accepted ### headings in their required
// order. A heading named "Upgrade from <version>" precedes all of them.
var changelogSubsections = []string{"Documentation", "Added", "Changed", "Deprecated", "Removed", "Fixed", "Security"}

const changelogUpgradePrefix = "Upgrade from "

// changelogRank returns the position of a subsection heading in the required
// order, or -1 when the heading is not accepted.
func changelogRank(name string) int {
	if strings.HasPrefix(name, changelogUpgradePrefix) && strings.TrimSpace(strings.TrimPrefix(name, changelogUpgradePrefix)) != "" {
		return 0
	}
	for i, accepted := range changelogSubsections {
		if name == accepted {
			return i + 1
		}
	}
	return -1
}

type changelogSection struct {
	name        string
	headings    map[string]int
	bullets     map[string]int
	openings    map[string]int // changelogOpeningWords openings of the subsection, by first line
	highestRank int
	highestName string
}

// changelogOpeningWords is how many leading words two entries of one
// subsection may not share. A rebase can leave an older entry next to its
// longer rewrite, and both start with the same words.
const changelogOpeningWords = 8

// changelogOpening returns the first changelogOpeningWords words of an entry,
// or an empty string when the entry is shorter.
func changelogOpening(entry string) string {
	words := strings.Fields(strings.TrimPrefix(entry, "- "))
	if len(words) < changelogOpeningWords {
		return ""
	}
	return strings.Join(words[:changelogOpeningWords], " ")
}

// changelogHeadingErrors checks every ## section of a changelog: each ###
// heading must be accepted, appear once and follow the required order, no
// bullet may repeat within a section, and no two bullets in one subsection may
// start with the same changelogOpeningWords words. It ignores lines inside
// fenced code blocks and joins wrapped bullet lines. Errors are returned in
// file order.
func changelogHeadingErrors(text string) []string {
	var errs []string
	var section *changelogSection
	var bullet []string
	bulletLine := 0
	fence := ""

	flush := func() {
		if bulletLine == 0 {
			return
		}
		key := strings.Join(bullet, " ")
		if section != nil {
			opening := changelogOpening(key)
			if first, ok := section.bullets[key]; ok {
				errs = append(errs, fmt.Sprintf("line %d: section %s: entry repeats line %d", bulletLine, section.name, first))
			} else if first, ok := section.openings[opening]; ok && opening != "" {
				errs = append(errs, fmt.Sprintf("line %d: section %s: entry starts with the same %d words as line %d", bulletLine, section.name, changelogOpeningWords, first))
			}
			if _, ok := section.bullets[key]; !ok {
				section.bullets[key] = bulletLine
			}
			if _, ok := section.openings[opening]; !ok && opening != "" {
				section.openings[opening] = bulletLine
			}
		}
		bullet, bulletLine = nil, 0
	}

	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i, raw := range lines {
		number := i + 1
		trimmed := strings.TrimLeft(raw, " ")
		if marker := fenceMarker(trimmed); marker != "" {
			flush()
			switch {
			case fence == "":
				fence = marker
			case strings.HasPrefix(trimmed, fence):
				fence = ""
			}
			continue
		}
		if fence != "" {
			continue
		}
		switch {
		case strings.HasPrefix(raw, "## "):
			flush()
			section = &changelogSection{
				name:     strings.TrimSpace(strings.TrimPrefix(raw, "## ")),
				headings: map[string]int{},
				bullets:  map[string]int{},
				openings: map[string]int{},
			}
		case strings.HasPrefix(raw, "### "):
			flush()
			name := strings.TrimSpace(strings.TrimPrefix(raw, "### "))
			if section == nil {
				errs = append(errs, fmt.Sprintf("line %d: subsection %q before any section", number, name))
				continue
			}
			section.openings = map[string]int{}
			rank := changelogRank(name)
			if rank < 0 {
				errs = append(errs, fmt.Sprintf("line %d: section %s: unknown subsection %q", number, section.name, name))
				continue
			}
			if first, ok := section.headings[name]; ok {
				errs = append(errs, fmt.Sprintf("line %d: section %s: subsection %q repeats line %d", number, section.name, name, first))
			} else {
				section.headings[name] = number
			}
			if rank < section.highestRank {
				errs = append(errs, fmt.Sprintf("line %d: section %s: subsection %q follows %q", number, section.name, name, section.highestName))
			} else {
				section.highestRank, section.highestName = rank, name
			}
		case strings.HasPrefix(raw, "- "):
			flush()
			bullet, bulletLine = []string{strings.TrimSpace(raw)}, number
		case strings.TrimSpace(raw) == "" || strings.HasPrefix(raw, "#"):
			flush()
		default:
			if bulletLine != 0 {
				bullet = append(bullet, strings.TrimSpace(raw))
			}
		}
	}
	flush()
	return errs
}

// fenceMarker returns the fence opener at the start of a trimmed line, or an
// empty string when the line does not open or close a fenced code block.
func fenceMarker(trimmed string) string {
	for _, marker := range []string{"```", "~~~"} {
		if strings.HasPrefix(trimmed, marker) {
			return marker
		}
	}
	return ""
}

func TestChangelogSectionsListEachChangeTypeOnce(t *testing.T) {
	data, err := os.ReadFile("../../CHANGELOG.md")
	require.NoError(t, err)

	require.Empty(t, changelogHeadingErrors(string(data)), "CHANGELOG.md subsections")
}

func TestChangelogHeadingErrors(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []string
	}{
		{
			name: "released order",
			text: "## [0.2.0]\n\n### Upgrade from 0.1.0\n\n1. Apply it.\n\n### Added\n\n- One.\n\n### Changed\n\n- Two.\n\n### Fixed\n\n- Three.\n\n### Security\n\n- Four.\n",
		},
		{
			name: "full order",
			text: "## [Unreleased]\n### Documentation\n### Added\n### Changed\n### Deprecated\n### Removed\n### Fixed\n### Security\n",
		},
		{
			name: "repeated fixed",
			text: "## [Unreleased]\n\n### Fixed\n\n- One.\n\n### Fixed\n\n- Two.\n",
			want: []string{`line 7: section [Unreleased]: subsection "Fixed" repeats line 3`},
		},
		{
			name: "misordered",
			text: "## [Unreleased]\n\n### Security\n\n### Changed\n",
			want: []string{`line 5: section [Unreleased]: subsection "Changed" follows "Security"`},
		},
		{
			name: "repeated and misordered",
			text: "## [Unreleased]\n### Changed\n### Security\n### Changed\n",
			want: []string{
				`line 4: section [Unreleased]: subsection "Changed" repeats line 2`,
				`line 4: section [Unreleased]: subsection "Changed" follows "Security"`,
			},
		},
		{
			name: "unknown heading",
			text: "## [Unreleased]\n### Notes\n### Added\n",
			want: []string{`line 2: section [Unreleased]: unknown subsection "Notes"`},
		},
		{
			name: "upgrade heading needs a version",
			text: "## [0.3.0]\n### Upgrade from \n",
			want: []string{`line 2: section [0.3.0]: unknown subsection "Upgrade from"`},
		},
		{
			name: "trailing space heading",
			text: "## [Unreleased]\n### Fixed  \n- One.\n### Fixed\n",
			want: []string{`line 4: section [Unreleased]: subsection "Fixed" repeats line 2`},
		},
		{
			name: "fenced heading ignored",
			text: "## [Unreleased]\n### Added\n```\n### Fixed\n### Fixed\n- dup\n- dup\n```\n~~~\n### Notes\n~~~\n### Fixed\n",
		},
		{
			name: "fence needs its own closer",
			text: "## [Unreleased]\n```\n~~~\n### Notes\n```\n### Fixed\n",
		},
		{
			name: "heading before section",
			text: "### Added\n\n## [Unreleased]\n### Added\n",
			want: []string{`line 1: subsection "Added" before any section`},
		},
		{
			name: "two upgrade headings allowed",
			text: "## [0.3.0]\n### Upgrade from 0.1.0\n### Upgrade from 0.2.0\n### Added\n",
		},
		{
			name: "same upgrade heading repeats",
			text: "## [0.3.0]\n### Upgrade from 0.1.0\n### Upgrade from 0.1.0\n",
			want: []string{`line 3: section [0.3.0]: subsection "Upgrade from 0.1.0" repeats line 2`},
		},
		{
			name: "upgrade heading after added",
			text: "## [0.3.0]\n### Added\n### Upgrade from 0.2.0\n",
			want: []string{`line 3: section [0.3.0]: subsection "Upgrade from 0.2.0" follows "Added"`},
		},
		{
			name: "duplicate bullet",
			text: "## [Unreleased]\n### Fixed\n- One.\n- Two.\n- One.\n",
			want: []string{"line 5: section [Unreleased]: entry repeats line 3"},
		},
		{
			name: "duplicate wrapped bullet",
			text: "## [Unreleased]\n### Fixed\n- One two\n  three.\n\n- One\n  two three.\n- One two three.\n",
			want: []string{
				"line 6: section [Unreleased]: entry repeats line 3",
				"line 8: section [Unreleased]: entry repeats line 3",
			},
		},
		{
			name: "duplicate bullet across subsections",
			text: "## [Unreleased]\n### Added\n- One.\n### Fixed\n- One.\n",
			want: []string{"line 5: section [Unreleased]: entry repeats line 3"},
		},
		{
			name: "entry extending an earlier one",
			text: "## [Unreleased]\n### Fixed\n- A b c d e f g h one.\n- Other.\n- A b c d e f g h one, and two.\n",
			want: []string{"line 5: section [Unreleased]: entry starts with the same 8 words as line 3"},
		},
		{
			name: "three entries with one opening",
			text: "## [Unreleased]\n### Fixed\n- A b c d e f g h one.\n- A b c d e f g h two.\n- A b c d e f g h three.\n",
			want: []string{
				"line 4: section [Unreleased]: entry starts with the same 8 words as line 3",
				"line 5: section [Unreleased]: entry starts with the same 8 words as line 3",
			},
		},
		{
			name: "wrapped opening",
			text: "## [Unreleased]\n### Fixed\n- A b c d\n  e f g h one.\n- A b c d e f g h two.\n",
			want: []string{"line 5: section [Unreleased]: entry starts with the same 8 words as line 3"},
		},
		{
			name: "seven shared words allowed",
			text: "## [Unreleased]\n### Fixed\n- A b c d e f g one.\n- A b c d e f g two.\n",
		},
		{
			name: "same opening in another subsection allowed",
			text: "## [Unreleased]\n### Added\n- A b c d e f g h one.\n### Fixed\n- A b c d e f g h two.\n",
		},
		{
			name: "same opening in another section allowed",
			text: "## [Unreleased]\n### Fixed\n- A b c d e f g h one.\n\n## [0.2.0]\n### Fixed\n- A b c d e f g h two.\n",
		},
		{
			name: "short entries compare whole",
			text: "## [Unreleased]\n### Fixed\n- A b c.\n- A b c d.\n",
		},
		{
			name: "exact repeat reported once",
			text: "## [Unreleased]\n### Fixed\n- A b c d e f g h one.\n- A b c d e f g h one.\n",
			want: []string{"line 4: section [Unreleased]: entry repeats line 3"},
		},
		{
			name: "same bullet other section allowed",
			text: "## [Unreleased]\n### Fixed\n- One.\n\n## [0.2.0]\n### Fixed\n- One.\n",
		},
		{
			name: "trailing space bullet repeats",
			text: "## [Unreleased]\n### Fixed\n- One.\n- One. \n- Onex.\n",
			want: []string{"line 4: section [Unreleased]: entry repeats line 3"},
		},
		{
			name: "crlf",
			text: "## [Unreleased]\r\n### Fixed\r\n- One.\r\n### Fixed\r\n- One.\r\n",
			want: []string{
				`line 4: section [Unreleased]: subsection "Fixed" repeats line 2`,
				"line 5: section [Unreleased]: entry repeats line 3",
			},
		},
		{
			name: "not level three",
			text: "## [Unreleased]\n###Fixed\n#### Fixed\n#### Fixed\n### Added\n",
		},
		{
			name: "empty unreleased",
			text: "# Changelog\n\n## [Unreleased]\n\n## [0.2.0]\n### Added\n",
		},
		{
			name: "each section is checked on its own",
			text: "## [Unreleased]\n### Fixed\n\n## [0.2.0]\n### Added\n### Fixed\n### Fixed\n",
			want: []string{`line 7: section [0.2.0]: subsection "Fixed" repeats line 6`},
		},
		{
			name: "no trailing newline",
			text: "## [Unreleased]\n### Fixed\n- One.\n- One.",
			want: []string{"line 4: section [Unreleased]: entry repeats line 3"},
		},
	}
	for _, tt := range tests {
		t.Run(strings.ReplaceAll(tt.name, " ", "_"), func(t *testing.T) {
			require.Equal(t, tt.want, changelogHeadingErrors(tt.text))
		})
	}
}
