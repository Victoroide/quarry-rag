package unit

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	markdownHeadingLine = regexp.MustCompile(`^ {0,3}#{1,6}(\s|$)`)
	markdownListMarker  = regexp.MustCompile(`^(?:[-*+]|\d{1,9}[.)])(?:[ \t]+|$)`)
	markdownCheckbox    = regexp.MustCompile(`^\[[ xX]\](?:[ \t]+|$)`)
)

// markdownSection is what a guarded document section quotes: the bodies of its
// sh and bash code blocks, the code spans of its checklist items, and the
// reasons the section could not be read completely.
type markdownSection struct {
	scripts  []string
	spans    []string
	problems []string
}

// readMarkdownSection reads every section of text whose ATX heading line equals
// heading. A section ends at the next ATX heading outside a code block. Code
// blocks follow CommonMark fences: three or more backticks or tildes, closed by
// the same character at least as many times with nothing after it. Blocks
// labeled sh or bash are scripts, blocks with another label are skipped, and a
// block without a label is a problem because it may hold commands. Checklist
// items are list items that start with [ ], [x] or [X]; their code spans, and
// those of their continuation lines, are collected in order. source names the
// document in problems.
func readMarkdownSection(source, text, heading string) markdownSection {
	return readMarkdown(source, text, heading, false)
}

// readMarkdownTree reads like readMarkdownSection, but the section also covers
// the subsections under the heading: it ends at the next heading of the same or
// a higher level.
func readMarkdownTree(source, text, heading string) markdownSection {
	return readMarkdown(source, text, heading, true)
}

func readMarkdown(source, text, heading string, subsections bool) markdownSection {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	text = strings.TrimSuffix(text, "\n")
	r := &sectionReader{source: source, heading: heading, subsections: subsections, level: headingLevel(heading)}
	for line := range strings.SplitSeq(text, "\n") {
		r.read(line)
	}
	return r.finish()
}

type markdownFence struct {
	char      byte
	length    int
	indent    int
	lenient   bool
	language  string
	inSection bool
	body      []string
}

type markdownItem struct {
	indent int
	text   []string
}

type sectionReader struct {
	source, heading string
	subsections     bool
	level           int

	found     bool
	inSection bool
	fence     *markdownFence
	items     []*markdownItem
	item      *markdownItem
	list      bool
	listBase  int
	afterGap  bool

	out markdownSection
}

func (r *sectionReader) read(line string) {
	indent, body := markdownIndent(line)
	if r.fence != nil {
		r.readFenceLine(line, indent, body)
		return
	}
	if fence := r.openingFence(indent, body); fence != nil {
		r.fence = fence
		r.afterGap = true
		return
	}
	if markdownHeadingLine.MatchString(line) {
		if r.inSection && r.subsections && headingLevel(line) > r.level {
			r.item, r.list, r.afterGap = nil, false, false
			return
		}
		r.inSection = strings.TrimSpace(line) == r.heading
		r.found = r.found || r.inSection
		r.item, r.list, r.afterGap = nil, false, false
		return
	}
	if !r.inSection {
		return
	}
	if strings.TrimSpace(body) == "" {
		r.afterGap = true
		return
	}
	if marker := markdownListMarker.FindString(body); marker != "" {
		r.list, r.listBase = true, indent
		r.item = nil
		rest := strings.TrimLeft(body[len(marker):], " \t")
		if box := markdownCheckbox.FindString(rest); box != "" {
			r.item = &markdownItem{indent: indent, text: []string{rest[len(box):]}}
			r.items = append(r.items, r.item)
		}
		r.afterGap = false
		return
	}
	if r.item != nil && (!r.afterGap || indent > r.item.indent) {
		r.item.text = append(r.item.text, strings.TrimSpace(body))
	} else {
		r.item = nil
		if indent <= r.listBase {
			r.list = false
		}
	}
	r.afterGap = false
}

// openingFence recognizes the start of a fenced code block. A fence is indented
// by at most three spaces, except inside a list item, where it is indented
// relative to the item.
func (r *sectionReader) openingFence(indent int, body string) *markdownFence {
	lenient := r.inSection && r.list && indent > r.listBase
	if indent > 3 && !lenient {
		return nil
	}
	if body == "" || (body[0] != '`' && body[0] != '~') {
		return nil
	}
	char := body[0]
	length := len(body) - len(strings.TrimLeft(body, string(char)))
	if length < 3 {
		return nil
	}
	info := strings.TrimSpace(body[length:])
	if char == '`' && strings.Contains(info, "`") {
		return nil
	}
	language := ""
	if fields := strings.Fields(info); len(fields) > 0 {
		language = strings.ToLower(fields[0])
	}
	return &markdownFence{char: char, length: length, indent: indent, lenient: lenient, language: language, inSection: r.inSection}
}

func (r *sectionReader) readFenceLine(line string, indent int, body string) {
	f := r.fence
	if indent <= 3 || f.lenient {
		run := len(body) - len(strings.TrimLeft(body, string(f.char)))
		if run >= f.length && strings.TrimSpace(body[run:]) == "" {
			r.closeFence()
			return
		}
	}
	f.body = append(f.body, stripMarkdownIndent(line, f.indent))
}

// stripMarkdownIndent removes up to columns columns of leading whitespace from
// line, counting tabs as markdownIndent does and never splitting a tab.
func stripMarkdownIndent(line string, columns int) string {
	width := 0
	for i := 0; i < len(line); i++ {
		next := width + 1
		switch line[i] {
		case ' ':
		case '\t':
			next = width + 4 - width%4
		default:
			return line[i:]
		}
		if next > columns {
			return line[i:]
		}
		width = next
	}
	return ""
}

func (r *sectionReader) closeFence() {
	f := r.fence
	r.fence = nil
	r.afterGap = true
	if !f.inSection {
		return
	}
	switch f.language {
	case "sh", "bash":
		r.out.scripts = append(r.out.scripts, strings.Join(f.body, "\n"))
	case "":
		r.out.problems = append(r.out.problems, fmt.Sprintf("%s: unlabeled code block after %s; label it sh or bash", r.source, r.heading))
	}
}

func (r *sectionReader) finish() markdownSection {
	if r.fence != nil {
		f := r.fence
		if f.inSection {
			r.out.problems = append(r.out.problems, fmt.Sprintf("%s: unclosed code block after %s", r.source, r.heading))
			if f.language == "sh" || f.language == "bash" {
				r.out.scripts = append(r.out.scripts, strings.Join(f.body, "\n"))
			}
		}
	}
	if !r.found {
		r.out.problems = append(r.out.problems, fmt.Sprintf("%s has no %s heading", r.source, r.heading))
	}
	for _, item := range r.items {
		r.out.spans = append(r.out.spans, markdownCodeSpans(strings.Join(item.text, " "))...)
	}
	return r.out
}

// headingLevel returns the number of # characters that open an ATX heading line.
func headingLevel(line string) int {
	trimmed := strings.TrimLeft(line, " ")
	return len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
}

// markdownIndent returns the width of the leading whitespace of line, with tabs
// counted to the next multiple of four, and the rest of the line.
func markdownIndent(line string) (width int, rest string) {
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			width++
		case '\t':
			width += 4 - width%4
		default:
			return width, line[i:]
		}
	}
	return width, ""
}

// markdownCodeSpans returns the inline code spans of text as CommonMark reads
// them: an opening run of N backticks closes at the next run of exactly N
// backticks, one leading and one trailing space are removed when both are
// present and the content is not all spaces, and a run without a closing run is
// literal text. A backslash escapes the character after it.
func markdownCodeSpans(text string) []string {
	var spans []string
	for i := 0; i < len(text); {
		switch {
		case text[i] == '\\' && i+1 < len(text) && strings.IndexByte("\\`", text[i+1]) >= 0:
			i += 2
		case text[i] != '`':
			i++
		default:
			n := backtickRun(text, i)
			end := -1
			for j := i + n; j < len(text); {
				if text[j] != '`' {
					j++
					continue
				}
				m := backtickRun(text, j)
				if m == n {
					end = j
					break
				}
				j += m
			}
			if end < 0 {
				i += n
				continue
			}
			content := strings.ReplaceAll(text[i+n:end], "\n", " ")
			if len(content) >= 2 && content[0] == ' ' && content[len(content)-1] == ' ' && strings.Trim(content, " ") != "" {
				content = content[1 : len(content)-1]
			}
			spans = append(spans, content)
			i = end + n
		}
	}
	return spans
}

func backtickRun(text string, start int) int {
	n := 0
	for start+n < len(text) && text[start+n] == '`' {
		n++
	}
	return n
}

func TestReadMarkdownSection(t *testing.T) {
	tests := []struct {
		name         string
		text         string
		wantScripts  []string
		wantSpans    []string
		wantProblems []string
	}{
		{
			name:        "two sh blocks",
			text:        "## Checks\n\n```sh\nmake vet\n```\n\ntext\n\n```sh\nmake lint\n```\n",
			wantScripts: []string{"make vet", "make lint"},
		},
		{
			name:        "sh and bash are read and text is skipped",
			text:        "## Checks\n```sh\nmake vet\n```\n```bash\nmake lint\n```\n```text\ngo test ./...\n```\n",
			wantScripts: []string{"make vet", "make lint"},
		},
		{
			name:         "block without info string",
			text:         "## Checks\n```\ngo test ./...\n```\n",
			wantProblems: []string{"unlabeled code block after ## Checks; label it sh or bash"},
		},
		{
			name:        "info string with attributes",
			text:        "## Checks\n```sh title=\"x\"\nmake vet\n```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name:        "language is case insensitive",
			text:        "## Checks\n```SH\nmake vet\n```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name:        "tilde fence",
			text:        "## Checks\n~~~sh\nmake vet\n~~~\n",
			wantScripts: []string{"make vet"},
		},
		{
			name:        "longer fence keeps inner backticks",
			text:        "## Checks\n````sh\necho ```\nmake vet\n````\n",
			wantScripts: []string{"echo ```\nmake vet"},
		},
		{
			name:        "closing fence must be as long as the opening one",
			text:        "## Checks\n````sh\nmake vet\n```\nmake lint\n````\n",
			wantScripts: []string{"make vet\n```\nmake lint"},
		},
		{
			name:        "closing fence uses the opening character",
			text:        "## Checks\n```sh\nmake vet\n~~~\nmake lint\n```\n",
			wantScripts: []string{"make vet\n~~~\nmake lint"},
		},
		{
			name:        "closing fence has nothing after it",
			text:        "## Checks\n```sh\nmake vet\n```x\nmake lint\n```\n",
			wantScripts: []string{"make vet\n```x\nmake lint"},
		},
		{
			name:        "fence indented by three spaces",
			text:        "## Checks\n\n   ```sh\n   make vet\n   ```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name: "four spaces is indented code and not a fence",
			text: "## Checks\n\n    ```sh\n    make vet\n    ```\n",
		},
		{
			name:        "fence inside a list item",
			text:        "## Checks\n\n1. Run:\n\n    ```sh\n    make vet\n    ```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name:        "tab indented fence content",
			text:        "## Checks\n\n- [ ] Run:\n\n\t```sh\n\tmake vet\n\t```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name:        "comment line inside a fence does not end the section",
			text:        "## Checks\n```sh\n# lint\nmake lint\n## not a heading\n```\n```sh\nmake vet\n```\n",
			wantScripts: []string{"# lint\nmake lint\n## not a heading", "make vet"},
		},
		{
			name:        "sub heading ends the section",
			text:        "## Checks\n```sh\nmake vet\n```\n### Sub\n```sh\nmake lint\n```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name:        "next heading ends the section",
			text:        "## Checks\n```sh\nmake vet\n```\n## Next\n```sh\nmake lint\n```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name:        "heading inside an earlier fence is not the section",
			text:        "````md\n## Checks\n```sh\nmake lint\n```\n````\n\n## Checks\n```sh\nmake vet\n```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name:        "a repeated heading is read as well",
			text:        "## Checks\n```sh\nmake vet\n```\n## Other\n## Checks\n```sh\nmake lint\n```\n",
			wantScripts: []string{"make vet", "make lint"},
		},
		{
			name:         "missing heading",
			text:         "## Other\n```sh\nmake vet\n```\n",
			wantProblems: []string{"has no ## Checks heading"},
		},
		{
			name:         "unclosed fence",
			text:         "## Checks\n```sh\nmake vet\n",
			wantScripts:  []string{"make vet"},
			wantProblems: []string{"unclosed code block after ## Checks"},
		},
		{
			name:      "unticked and ticked items",
			text:      "## Checklist\n- [ ] `make test` passes.\n- [x] `make vet` passes.\n- [X] `make lint` passes.\n",
			wantSpans: []string{"make test", "make vet", "make lint"},
		},
		{
			name:      "other list markers",
			text:      "## Checklist\n* [ ] `make test`\n+ [x] `make vet`\n1. [ ] `make lint`\n",
			wantSpans: []string{"make test", "make vet", "make lint"},
		},
		{
			name:      "nested and indented items",
			text:      "## Checklist\n  - [ ] `make test`\n    - [x] `make vet`\n",
			wantSpans: []string{"make test", "make vet"},
		},
		{
			name:      "indented continuation line",
			text:      "## Checklist\n- [ ] Tests pass:\n      `go test ./...`\n- [ ] Done.\n",
			wantSpans: []string{"go test ./..."},
		},
		{
			name:      "continuation line after a blank line",
			text:      "## Checklist\n- [ ] Tests pass:\n\n  `go test ./...`\n",
			wantSpans: []string{"go test ./..."},
		},
		{
			name:      "unindented continuation line",
			text:      "## Checklist\n- [ ] Tests pass:\n`go test ./...`\n",
			wantSpans: []string{"go test ./..."},
		},
		{
			name: "paragraph after a blank line is not part of the item",
			text: "## Checklist\n- [ ] Tests pass.\n\n`go test ./...`\n",
		},
		{
			name: "plain list item",
			text: "## Checklist\n- `make vet`\n- [] `make lint`\n- [y] `make test`\n- [ ]`make lint`\n",
		},
		{
			name:      "span between a checkbox and later text",
			text:      "## Checklist\n- [ ] Run `make vet` and `make lint`.\n",
			wantSpans: []string{"make vet", "make lint"},
		},
		{
			name:      "double backtick span with an inner backtick",
			text:      "## Checklist\n- [ ] ``go test `x` ./...``\n",
			wantSpans: []string{"go test `x` ./..."},
		},
		{
			name:      "span padding is trimmed once",
			text:      "## Checklist\n- [ ] `` `make vet` ``\n",
			wantSpans: []string{"`make vet`"},
		},
		{
			name: "unclosed backtick run",
			text: "## Checklist\n- [ ] `make vet\n",
		},
		{
			name:      "mismatched run lengths",
			text:      "## Checklist\n- [ ] ``a` b`` `make lint`\n",
			wantSpans: []string{"a` b", "make lint"},
		},
		{
			name: "escaped backtick opens no span",
			text: "## Checklist\n- [ ] \\`make vet`\n",
		},
		{
			name:        "fences and items in one section",
			text:        "## Checks\n- [ ] `make vet`\n```sh\nmake lint\n```\n",
			wantScripts: []string{"make lint"},
			wantSpans:   []string{"make vet"},
		},
		{
			name: "items after the section are skipped",
			text: "## Checklist\n- [ ] one\n## Next\n- [ ] `make vet`\n",
		},
		{
			name:        "carriage returns",
			text:        "## Checks\r\n\r\n```sh\r\ngo build ./... ./.github/scripts/testreport\r\n```\r\n- [x] `make test` passes.\r\n",
			wantScripts: []string{"go build ./... ./.github/scripts/testreport"},
			wantSpans:   []string{"make test"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			heading := "## Checks"
			if strings.Contains(tt.text, "## Checklist") {
				heading = "## Checklist"
			}
			got := readMarkdownSection("doc.md", tt.text, heading)
			require.Equal(t, tt.wantScripts, got.scripts)
			require.Equal(t, tt.wantSpans, got.spans)
			require.Len(t, got.problems, len(tt.wantProblems), "%v", got.problems)
			for i, want := range tt.wantProblems {
				require.Contains(t, got.problems[i], want)
				require.Contains(t, got.problems[i], "doc.md")
			}
		})
	}
}

func TestReadMarkdownTree(t *testing.T) {
	text := "## Suites\n```sh\nmake vet\n```\n### 1. Unit\n```sh\ngo test ./...\n```\n#### Deeper\n```bash\nmake lint\n```\n```\nunlabeled\n```\n## After\n```sh\nmake test\n```\n"
	got := readMarkdownTree("doc.md", text, "## Suites")
	require.Equal(t, []string{"make vet", "go test ./...", "make lint"}, got.scripts)
	require.Len(t, got.problems, 1)
	require.Contains(t, got.problems[0], "unlabeled code block after ## Suites")

	flat := readMarkdownSection("doc.md", text, "## Suites")
	require.Equal(t, []string{"make vet"}, flat.scripts)

	t.Run("a same level heading ends the section", func(t *testing.T) {
		got := readMarkdownTree("doc.md", "### A\n```sh\nmake vet\n```\n#### B\n```sh\nmake lint\n```\n### C\n```sh\nmake test\n```\n## D\n```sh\nmake ci\n```\n", "### A")
		require.Equal(t, []string{"make vet", "make lint"}, got.scripts)
	})
	t.Run("items after a subheading are read", func(t *testing.T) {
		got := readMarkdownTree("doc.md", "## A\n- [ ] `make vet`\n### B\n- [x] `make lint`\n## C\n- [ ] `make test`\n", "## A")
		require.Equal(t, []string{"make vet", "make lint"}, got.spans)
	})
}

func FuzzReadMarkdownSection(f *testing.F) {
	for _, seed := range []string{
		"",
		"## Checks\n```sh\nmake vet\n```\n",
		"## Checks\n~~~bash\nmake vet\n~~~\n- [x] `go test ./...`\n",
		"## Checks\n````sh\n```\n````\n- [ ] ``a`b``\n",
		"## Checks\r\n- [ ] `unclosed\r\n   ```sh\r\n",
		"## Checks\n1. [ ] x\n\n    ```sh\n    make lint\n",
		"\\`## Checks\n- [ ] \\\\`make vet`\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		got := readMarkdownSection("fuzz.md", text, "## Checks")
		again := readMarkdownSection("fuzz.md", text, "## Checks")
		require.Equal(t, got, again, "reader is not deterministic")

		normalized := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
		for _, script := range got.scripts {
			for line := range strings.SplitSeq(script, "\n") {
				require.Contains(t, normalized, line, "script line is not in the text")
			}
		}
		for _, span := range got.spans {
			require.NotContains(t, span, "\n")
		}

		tree := readMarkdownTree("fuzz.md", text, "## Checks")
		require.Equal(t, tree, readMarkdownTree("fuzz.md", text, "## Checks"), "tree reader is not deterministic")
		require.GreaterOrEqual(t, len(tree.scripts)+len(tree.problems), len(got.scripts)+len(got.problems), "subsections removed commands")
		for _, script := range tree.scripts {
			for line := range strings.SplitSeq(script, "\n") {
				require.Contains(t, normalized, line, "script line is not in the text")
			}
		}
	})
}
