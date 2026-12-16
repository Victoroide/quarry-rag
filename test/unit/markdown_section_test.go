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
	// markdownThematicBreak matches three or more of one of -, * and _, which
	// may be separated by spaces or tabs, in a line without its indent.
	markdownThematicBreak = regexp.MustCompile(`^(?:(?:\*[ \t]*){3,}|(?:-[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	// markdownSetextUnderline matches a line of = or - that underlines a
	// paragraph, in a line without its indent.
	markdownSetextUnderline = regexp.MustCompile(`^(?:=+|-+)[ \t]*$`)
)

// markdownSection is what a guarded document section quotes: the bodies of its
// sh, bash, shell and zsh code blocks, the code spans of its checklist items,
// and the reasons the section could not be read completely.
type markdownSection struct {
	scripts  []string
	spans    []string
	problems []string
}

// readMarkdownSection reads every section of text whose ATX heading line equals
// heading. A section ends at the next ATX heading outside a code block. Code
// blocks follow CommonMark fences: three or more backticks or tildes, closed by
// the same character at least as many times with nothing after it. Blocks
// labeled sh, bash, shell or zsh are scripts, and blocks labeled console or
// shell-session are problems because their prompts would need stripping. A
// block without a label is a problem because it may hold commands, and so is an
// indented code block outside a list and a fence inside a block quote. Blocks
// with another label are skipped. Checklist items are list items that start
// with [ ], [x] or [X]; a plain list item nested under one is read as an item
// of its own. The code spans of each item, and of its continuation lines, are
// collected in order. A block quote marker inside a list item may be indented
// by any width, as a fence is. A thematic break or a setext underline ends a
// paragraph, so an indented block after one is reported, and a break outside a
// list item also closes the list. An HTML block that ends on a marker (a
// comment, a processing instruction, a declaration, a CDATA section, or a pre,
// script, style or textarea block) is skipped, an indented block after it is
// reported, and a pre block is a problem. source names the document in
// problems.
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
	// inParagraph is true after a line of text, a list item or a continuation
	// line, and false after a blank line, a heading and a fence.
	inParagraph bool
	// indented is true while an indented code block that was reported is open.
	indented bool
	// quoteFence is the fence open inside a block quote.
	quoteFence *markdownFence
	// checklist is the last checklist item, whose plain sub-items are read.
	checklist *markdownItem
	// html lists the markers that end the open HTML block, which is empty when
	// no HTML block is open.
	html []string

	out markdownSection
}

func (r *sectionReader) read(line string) {
	indent, body := markdownIndent(line)
	if r.fence != nil {
		r.readFenceLine(line, indent, body)
		return
	}
	if r.html != nil {
		if htmlBlockCloses(line, r.html) {
			r.html = nil
			r.afterGap, r.inParagraph, r.indented = true, false, false
		}
		return
	}
	nested := r.inSection && r.list && indent > r.listBase
	if content, quoted := blockQuoteContent(line, nested); quoted {
		if r.readQuoteLine(content) {
			return
		}
	} else {
		r.quoteFence = nil
	}
	if fence := r.openingFence(indent, body, nested); fence != nil {
		r.fence = fence
		r.afterGap, r.inParagraph, r.indented = true, false, false
		if !fence.lenient {
			r.checklist = nil
		}
		return
	}
	if markdownHeadingLine.MatchString(line) {
		r.inParagraph, r.indented, r.checklist = false, false, nil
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
		r.afterGap, r.inParagraph = true, false
		return
	}
	if ends, pre, ok := htmlBlockStart(body); ok && (indent < 4 || nested) {
		r.inParagraph, r.indented, r.afterGap = false, false, true
		if !nested {
			r.item, r.list, r.checklist = nil, false, nil
		}
		if pre {
			r.out.problems = append(r.out.problems, fmt.Sprintf("%s: HTML pre block after %s; use a fenced sh or bash block", r.source, r.heading))
		}
		if !htmlBlockCloses(line, ends) {
			r.html = ends
		}
		return
	}
	if indent < 4 && (markdownThematicBreak.MatchString(body) || (r.inParagraph && !r.list && markdownSetextUnderline.MatchString(body))) {
		r.inParagraph, r.indented, r.afterGap = false, false, true
		if !nested {
			r.item, r.list, r.checklist = nil, false, nil
		}
		return
	}
	if indent < 4 {
		r.indented = false
	} else if !r.inParagraph && (!r.list || indent <= r.listBase) {
		if !r.indented {
			r.indented = true
			r.out.problems = append(r.out.problems, fmt.Sprintf("%s: indented code block after %s; use a fenced sh or bash block", r.source, r.heading))
		}
		r.item, r.checklist = nil, nil
		return
	}
	r.inParagraph = true
	if marker := markdownListMarker.FindString(body); marker != "" {
		r.list, r.listBase = true, indent
		r.item = nil
		rest := strings.TrimLeft(body[len(marker):], " \t")
		switch box := markdownCheckbox.FindString(rest); {
		case box != "":
			r.item = &markdownItem{indent: indent, text: []string{rest[len(box):]}}
			r.items = append(r.items, r.item)
			r.checklist = r.item
		case r.checklist != nil && indent > r.checklist.indent:
			// A plain item nested under a checklist item is read as an item of
			// its own, so that a code span never joins text across two items.
			r.item = &markdownItem{indent: indent, text: []string{rest}}
			r.items = append(r.items, r.item)
		default:
			r.checklist = nil
		}
		r.afterGap = false
		return
	}
	if r.item != nil && (!r.afterGap || indent > r.item.indent) {
		r.item.text = append(r.item.text, strings.TrimSpace(body))
	} else {
		r.item = nil
		if r.checklist != nil && indent <= r.checklist.indent {
			r.checklist = nil
		}
		if indent <= r.listBase {
			r.list = false
		}
	}
	r.afterGap = false
}

// blockQuoteContent returns the line without its block quote markers: each is a
// ">" that is indented by at most three spaces and followed by one optional
// space. The first marker may be indented by any width when lenient is true,
// which is the case inside a list item. ok is false for a line that is not
// block-quoted.
func blockQuoteContent(line string, lenient bool) (content string, ok bool) {
	for {
		indent, body := markdownIndent(line)
		if !strings.HasPrefix(body, ">") || (indent > 3 && (ok || !lenient)) {
			return line, ok
		}
		line, ok = strings.TrimPrefix(strings.TrimPrefix(body, ">"), " "), true
	}
}

// readQuoteLine reads a block-quoted line: it closes or skips the fence open in
// the quote, and reports a fence that opens in it. It returns false for a line
// that holds no fence, which is read as plain text.
func (r *sectionReader) readQuoteLine(content string) bool {
	indent, body := markdownIndent(content)
	if f := r.quoteFence; f != nil {
		if indent <= 3 {
			run := len(body) - len(strings.TrimLeft(body, string(f.char)))
			if run >= f.length && strings.TrimSpace(body[run:]) == "" {
				r.quoteFence = nil
			}
		}
		return true
	}
	fence := parseFence(indent, body, false)
	if fence == nil {
		return false
	}
	fence.inSection = r.inSection
	r.quoteFence = fence
	r.afterGap, r.inParagraph, r.indented = true, false, false
	if r.inSection {
		r.out.problems = append(r.out.problems, fmt.Sprintf("%s: code block inside a block quote after %s; move it out of the quote", r.source, r.heading))
	}
	return true
}

// openingFence recognizes the start of a fenced code block. A fence is indented
// by at most three spaces, except inside a list item (nested), where it is
// indented relative to the item.
func (r *sectionReader) openingFence(indent int, body string, nested bool) *markdownFence {
	fence := parseFence(indent, body, nested)
	if fence != nil {
		fence.inSection = r.inSection
	}
	return fence
}

// htmlBlockStart reports whether body, a line without its indent, opens an HTML
// block that ends on a marker (CommonMark types 1 to 5). It returns the lower
// case markers of which one ends the block, and whether it is a pre block.
// Blocks of the other types end at a blank line and are read as paragraphs.
func htmlBlockStart(body string) (ends []string, pre, ok bool) {
	if !strings.HasPrefix(body, "<") {
		return nil, false, false
	}
	lower := strings.ToLower(body)
	for _, tag := range []string{"pre", "script", "style", "textarea"} {
		rest, found := strings.CutPrefix(lower, "<"+tag)
		if found && (rest == "" || strings.IndexByte(" \t>", rest[0]) >= 0) {
			return []string{"</pre>", "</script>", "</style>", "</textarea>"}, tag == "pre", true
		}
	}
	switch {
	case strings.HasPrefix(body, "<!--"):
		return []string{"-->"}, false, true
	case strings.HasPrefix(body, "<?"):
		return []string{"?>"}, false, true
	case strings.HasPrefix(body, "<![CDATA["):
		return []string{"]]>"}, false, true
	case len(body) > 2 && body[1] == '!' && isASCIILetter(body[2]):
		return []string{">"}, false, true
	}
	return nil, false, false
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// htmlBlockCloses reports whether line holds one of the markers that end an
// HTML block.
func htmlBlockCloses(line string, ends []string) bool {
	lower := strings.ToLower(line)
	for _, end := range ends {
		if strings.Contains(lower, end) {
			return true
		}
	}
	return false
}

func parseFence(indent int, body string, lenient bool) *markdownFence {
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
	return &markdownFence{char: char, length: length, indent: indent, lenient: lenient, language: language}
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
	switch {
	case scriptLanguage(f.language):
		r.out.scripts = append(r.out.scripts, strings.Join(f.body, "\n"))
	case promptLanguage(f.language):
		r.out.problems = append(r.out.problems, fmt.Sprintf("%s: %s code block after %s holds shell prompts; quote the commands in an sh or bash block", r.source, f.language, r.heading))
	case f.language == "":
		r.out.problems = append(r.out.problems, fmt.Sprintf("%s: unlabeled code block after %s; label it sh or bash", r.source, r.heading))
	}
}

// scriptLanguage reports whether a fence label marks shell code to read.
func scriptLanguage(language string) bool {
	switch language {
	case "sh", "bash", "shell", "zsh":
		return true
	}
	return false
}

// promptLanguage reports whether a fence label marks a terminal session, whose
// lines start with prompts that the reader does not strip.
func promptLanguage(language string) bool {
	return language == "console" || language == "shell-session"
}

func (r *sectionReader) finish() markdownSection {
	if r.fence != nil {
		f := r.fence
		if f.inSection {
			r.out.problems = append(r.out.problems, fmt.Sprintf("%s: unclosed code block after %s", r.source, r.heading))
			if scriptLanguage(f.language) {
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
			name:         "four spaces is indented code and not a fence",
			text:         "## Checks\n\n    ```sh\n    make vet\n    ```\n",
			wantProblems: []string{"indented code block after ## Checks; use a fenced sh or bash block"},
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
			name:        "shell and zsh fences are scripts",
			text:        "## Checks\n```shell\nmake vet\n```\n```zsh\nmake lint\n```\n```Shell\nmake test\n```\n",
			wantScripts: []string{"make vet", "make lint", "make test"},
		},
		{
			name:         "console fence is a problem",
			text:         "## Checks\n```console\n$ go test ./...\n```\n",
			wantProblems: []string{"console code block after ## Checks holds shell prompts; quote the commands in an sh or bash block"},
		},
		{
			name:         "shell-session fence is a problem",
			text:         "## Checks\n```shell-session\n$ go test ./...\n```\n",
			wantProblems: []string{"shell-session code block after ## Checks holds shell prompts"},
		},
		{
			name:         "tilde console fence is a problem",
			text:         "## Checks\n~~~Console\n$ go test ./...\n~~~\n",
			wantProblems: []string{"console code block after ## Checks holds shell prompts"},
		},
		{
			name:         "unclosed zsh fence",
			text:         "## Checks\n```zsh\nmake vet\n",
			wantScripts:  []string{"make vet"},
			wantProblems: []string{"unclosed code block after ## Checks"},
		},
		{
			name:         "unclosed console fence",
			text:         "## Checks\n```console\n$ make vet\n",
			wantProblems: []string{"unclosed code block after ## Checks"},
		},
		{
			name: "yaml json go and text fences stay skipped",
			text: "## Checks\n```yaml\na: 1\n```\n```json\n{}\n```\n```go\nx := 1\n```\n```text\ngo test ./...\n```\n",
		},
		{
			name: "console fence outside the section is skipped",
			text: "```console\n$ go test ./...\n```\n## Checks\n",
		},
		{
			name:         "indented block after the heading",
			text:         "## Checks\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks; use a fenced sh or bash block"},
		},
		{
			name:         "indented block after a blank line",
			text:         "## Checks\ntext\n\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block over two chunks is one problem",
			text:         "## Checks\n\n    a\n\n    b\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block ended by a paragraph and another block",
			text:         "## Checks\n\n    a\n\ntext\n\n    b\n",
			wantProblems: []string{"indented code block", "indented code block"},
		},
		{
			name: "indented line continuing a paragraph",
			text: "## Checks\nRun this\n    go test ./...\n",
		},
		{
			name: "indented line inside a list",
			text: "## Checks\n- [ ] item\n\n    go test ./...\n",
		},
		{
			name:         "indented block after a fence",
			text:         "## Checks\n```sh\nmake vet\n```\n    go test ./...\n",
			wantScripts:  []string{"make vet"},
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "tab indented block",
			text:         "## Checks\n\n\tgo test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block after a list ended by text",
			text:         "## Checks\n- [ ] item\n\ntext\n\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name: "indented block outside the section is skipped",
			text: "\n    go test ./...\n## Checks\n",
		},
		{
			name:         "indented block does not join a checklist item",
			text:         "## Checklist\n- [ ] run `make vet`\n\ntext\n\n    `go test ./...`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"indented code block after ## Checklist"},
		},
		{
			name:         "block-quoted fence",
			text:         "## Checks\n> ```sh\n> go test ./...\n> ```\n",
			wantProblems: []string{"code block inside a block quote after ## Checks; move it out of the quote"},
		},
		{
			name:         "block-quoted fence without a space after the marker",
			text:         "## Checks\n>```sh\n>go test ./...\n>```\n",
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name:         "nested block quote markers",
			text:         "## Checks\n>> ```sh\n>> go test ./...\n>> ```\n",
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name:         "block quote markers separated by spaces",
			text:         "## Checks\n> > ```sh\n> > go test ./...\n> > ```\n",
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name:         "block-quoted tilde fence with another label",
			text:         "## Checks\n> ~~~text\n> x\n> ~~~\n",
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name:         "block-quoted fence with spans inside",
			text:         "## Checklist\n- [ ] a\n> ```sh\n> `make vet`\n> ```\n",
			wantProblems: []string{"code block inside a block quote after ## Checklist"},
		},
		{
			name:         "block-quoted fence ended by a plain line",
			text:         "## Checks\n> ```sh\n> make vet\ntext\n```sh\nmake lint\n```\n",
			wantScripts:  []string{"make lint"},
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name:         "block-quoted fence closed by a longer run",
			text:         "## Checks\n> ```sh\n> make vet\n> `````\n```sh\nmake lint\n```\n",
			wantScripts:  []string{"make lint"},
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name: "block quote without a fence",
			text: "## Checks\n> note: run `make vet`\n",
		},
		{
			name:        "block-quoted fence outside the section is skipped",
			text:        "> ```sh\n> go test ./...\n> ```\n## Checks\n```sh\nmake vet\n```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name: "block-quoted fence after the section is skipped",
			text: "## Checks\n## Next\n> ```sh\n> go test ./...\n> ```\n",
		},
		{
			name:         "block-quoted fence indented by three spaces",
			text:         "## Checks\n   > ```sh\n   > make vet\n   > ```\n",
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name:         "indented block, block-quoted fence and console fence together",
			text:         "## Checks\n\n    a\n\n> ```sh\n> b\n> ```\n\n```console\n$ c\n```\n",
			wantProblems: []string{"indented code block", "code block inside a block quote", "console code block"},
		},
		{
			name:         "crlf indented block and block-quoted fence",
			text:         "## Checks\r\n\r\n    go test ./...\r\n\r\n> ```sh\r\n> go test ./...\r\n> ```\r\n",
			wantProblems: []string{"indented code block", "code block inside a block quote"},
		},
		{
			name:      "plain sub-item under a checklist item",
			text:      "## Checklist\n- [ ] Checks pass\n  - run `go test ./...`\n",
			wantSpans: []string{"go test ./..."},
		},
		{
			name:      "deeper plain sub-item",
			text:      "## Checklist\n- [ ] a\n  - b\n    - c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "ordered plain sub-item",
			text:      "## Checklist\n- [ ] a\n  1. run `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "plain sub-item indented by four spaces",
			text:      "## Checklist\n- [ ] a\n    - run `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "plain sub-item indented by a tab",
			text:      "## Checklist\n- [ ] a\n\t- run `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "sub-item continuation line",
			text:      "## Checklist\n- [ ] a\n  - run it:\n    `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "sub-item continuation line at the indent of the sub-item",
			text:      "## Checklist\n- [ ] a\n  - run it:\n  `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "sub-item after a blank line",
			text:      "## Checklist\n- [ ] a\n\n  - run `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "plain sub-items and checklist items together",
			text:      "## Checklist\n- [ ] a `make vet`\n  - b `make lint`\n- [x] c `make test`\n  - d `go build ./...`\n",
			wantSpans: []string{"make vet", "make lint", "make test", "go build ./..."},
		},
		{
			name: "sibling plain item after a checklist item",
			text: "## Checklist\n- [ ] a\n- b `make vet`\n",
		},
		{
			name: "plain item under a plain item",
			text: "## Checklist\n- a\n  - b `make vet`\n",
		},
		{
			name: "sub-item of a sibling plain item",
			text: "## Checklist\n- [ ] a\n- b\n  - c `make vet`\n",
		},
		{
			name: "plain item after a paragraph that ends the checklist item",
			text: "## Checklist\n- [ ] a\n\ntext\n  - b `make vet`\n",
		},
		{
			name:        "plain item after a fence at the margin",
			text:        "## Checklist\n- [ ] a\n```sh\nx\n```\n  - b `make vet`\n",
			wantScripts: []string{"x"},
		},
		{
			name: "plain sub-item after the section",
			text: "## Checklist\n- [ ] a\n## Next\n  - b `make vet`\n",
		},
		{
			name: "spans never join across items",
			text: "## Checklist\n- [ ] a `x\n  - b` y\n",
		},
		{
			name:      "span in a sub-item next to an open run in its parent",
			text:      "## Checklist\n- [ ] a `x\n  - b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "crlf plain sub-item",
			text:      "## Checklist\r\n- [ ] a\r\n  - run `make vet`\r\n    `make lint`\r\n",
			wantSpans: []string{"make vet", "make lint"},
		},
		{
			name:        "carriage returns",
			text:        "## Checks\r\n\r\n```sh\r\ngo build ./... ./.github/scripts/testreport\r\n```\r\n- [x] `make test` passes.\r\n",
			wantScripts: []string{"go build ./... ./.github/scripts/testreport"},
			wantSpans:   []string{"make test"},
		},
		{
			name:         "block-quoted fence in a list item",
			text:         "## Checks\n\n- [ ] a\n\n    > ```sh\n    > go test ./...\n    > ```\n",
			wantProblems: []string{"code block inside a block quote after ## Checks; move it out of the quote"},
		},
		{
			name:         "block-quoted fence under a nested item",
			text:         "## Checks\n\n- [ ] a\n  - b\n\n      > ```sh\n      > make vet\n      > ```\n",
			wantProblems: []string{"code block inside a block quote after ## Checks; move it out of the quote"},
		},
		{
			name:         "block-quoted fence in an ordered item",
			text:         "## Checks\n\n1. a\n\n       >```sh\n       >make vet\n       >```\n",
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name:         "block-quoted fence in a list item indented by a tab",
			text:         "## Checks\n\n- [ ] a\n\n\t> ```sh\n\t> make vet\n\t> ```\n",
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name:         "nested quote markers in a list item",
			text:         "## Checks\n\n- [ ] a\n\n    > > ```sh\n    > > make vet\n    > > ```\n",
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name:      "quoted text in a list item keeps its spans",
			text:      "## Checklist\n- [ ] a\n\n    > run `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:         "block quote indented by four spaces outside a list is indented code",
			text:         "## Checks\ntext\n\n    > ```sh\n    > make vet\n    > ```\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name: "block-quoted fence in a list item outside the section is skipped",
			text: "- [ ] a\n\n    > ```sh\n    > make vet\n    > ```\n## Checks\n",
		},
		{
			name:         "block-quoted fence ends at a line that is not quoted",
			text:         "## Checks\n- [ ] a\n\n    > ```sh\n    > make vet\n  text\n    ```sh\n    make lint\n    ```\n",
			wantScripts:  []string{"make lint"},
			wantProblems: []string{"code block inside a block quote after ## Checks"},
		},
		{
			name:         "indented block after a thematic break",
			text:         "## Checks\ntext\n\n---\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks; use a fenced sh or bash block"},
		},
		{
			name:         "indented block after asterisk and underscore breaks",
			text:         "## Checks\n***\n    a\n\ntext\n___\n    b\n",
			wantProblems: []string{"indented code block", "indented code block"},
		},
		{
			name:         "indented block after a spaced dash break",
			text:         "## Checks\n- - -\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block after a spaced asterisk break",
			text:         "## Checks\n* * *\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block after an indented break",
			text:         "## Checks\n ---\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block after a break with trailing whitespace",
			text:         "## Checks\n_ _ _ \t\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name: "a break needs three characters of one kind",
			text: "## Checks\ntext\n-*-\n    go test ./...\n",
		},
		{
			name:         "indented block after a setext underline",
			text:         "## Checks\ntext\n===\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block after a setext underline of dashes",
			text:         "## Checks\ntext\n--\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name: "an underline without a paragraph is a paragraph line",
			text: "## Checks\n===\n    go test ./...\n",
		},
		{
			name: "thematic break inside an item keeps the list",
			text: "## Checks\n- [ ] a\n  ---\n    go test ./...\n",
		},
		{
			name: "thematic break closes the checklist",
			text: "## Checklist\n- [ ] a\n---\n  - b `make vet`\n",
		},
		{
			name:         "indented block after an html comment",
			text:         "## Checks\n<!-- note -->\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block after a multi-line comment",
			text:         "## Checks\n<!--\nnote\n-->\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block after a processing instruction",
			text:         "## Checks\n<?x?>\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block after a declaration",
			text:         "## Checks\n<!DOCTYPE x>\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block after a cdata section",
			text:         "## Checks\n<![CDATA[x]]>\n    go test ./...\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "indented block after a script and a style block",
			text:         "## Checks\n<script>x</script>\n    a\n\n<STYLE>\ny\n</style>\n    b\n",
			wantProblems: []string{"indented code block", "indented code block"},
		},
		{
			name: "a comment that never closes hides the rest",
			text: "## Checks\n<!--\n```sh\nmake vet\n```\n    go test ./...\n",
		},
		{
			name: "commented-out item is not read",
			text: "## Checklist\n<!--\n- [ ] `make vet`\n-->\n",
		},
		{
			name: "commented-out fence is not read",
			text: "## Checks\n<!--\n```sh\nmake vet\n```\n-->\n",
		},
		{
			name: "commented-out block-quoted fence is not read",
			text: "## Checks\n<!--\n> ```sh\n> make vet\n> ```\n-->\n",
		},
		{
			name:        "heading inside a comment does not end the section",
			text:        "## Checks\n<!--\n## Other\n-->\n```sh\nmake vet\n```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name:        "text after a closed comment is read",
			text:        "## Checks\n<!-- a\n-->\n```sh\nmake vet\n```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name:         "pre block is refused",
			text:         "## Checks\n<pre>\ngo test ./...\n</pre>\n",
			wantProblems: []string{"HTML pre block after ## Checks; use a fenced sh or bash block"},
		},
		{
			name:         "single-line upper case pre block is refused",
			text:         "## Checks\n<PRE>go test ./...</PRE>\n",
			wantProblems: []string{"HTML pre block after ## Checks; use a fenced sh or bash block"},
		},
		{
			name:         "pre block with attributes and a blank line is refused once",
			text:         "## Checks\n<pre class=\"x\">\na\n\nb\n</pre>\n",
			wantProblems: []string{"HTML pre block after ## Checks"},
		},
		{
			name:         "pre block closed by another raw text tag",
			text:         "## Checks\n<pre>\na\n</script>\n    b\n",
			wantProblems: []string{"HTML pre block after ## Checks", "indented code block after ## Checks"},
		},
		{
			name: "a tag that only starts with pre is not a block",
			text: "## Checks\n<prefix>\n    go test ./...\n",
		},
		{
			name: "script and style blocks are skipped",
			text: "## Checks\n<script>\nx\n</script>\n<style>y</style>\n",
		},
		{
			name: "comment at the margin closes the list",
			text: "## Checklist\n- [ ] a\n<!-- x -->\n  `make vet`\n",
		},
		{
			name:      "comment inside an item keeps the item",
			text:      "## Checklist\n- [ ] a\n  <!-- x -->\n  `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:         "pre block inside an item is refused",
			text:         "## Checks\n- [ ] a\n  <pre>\n  go test ./...\n  </pre>\n",
			wantProblems: []string{"HTML pre block after ## Checks"},
		},
		{
			name:        "an html opener indented by four spaces outside a list is text",
			text:        "## Checks\ntext\n    <!--\n```sh\nmake vet\n```\n",
			wantScripts: []string{"make vet"},
		},
		{
			name: "block tags keep the paragraph reading",
			text: "## Checks\n<details>\n    go test ./...\n",
		},
		{
			name: "html block outside the section is skipped",
			text: "<pre>\nx\n</pre>\n## Checks\n",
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
	t.Run("a console fence in a subsection is a problem", func(t *testing.T) {
		got := readMarkdownTree("doc.md", "## A\n```sh\nmake vet\n```\n### B\n```console\n$ make lint\n```\n## C\n```console\n$ make test\n```\n", "## A")
		require.Equal(t, []string{"make vet"}, got.scripts)
		require.Len(t, got.problems, 1, "%v", got.problems)
		require.Contains(t, got.problems[0], "console code block after ## A holds shell prompts")
	})
	t.Run("an indented block in a subsection is a problem", func(t *testing.T) {
		got := readMarkdownTree("doc.md", "## A\n### B\n\n    make lint\n## C\n\n    make test\n", "## A")
		require.Len(t, got.problems, 1, "%v", got.problems)
		require.Contains(t, got.problems[0], "indented code block after ## A")
	})
	t.Run("a plain sub-item after a subheading is read", func(t *testing.T) {
		got := readMarkdownTree("doc.md", "## A\n### B\n- [ ] `make vet`\n  - run `make lint`\n## C\n- [ ] x\n  - run `make test`\n", "## A")
		require.Equal(t, []string{"make vet", "make lint"}, got.spans)
	})
	t.Run("a subheading ends the scope of a checklist item", func(t *testing.T) {
		got := readMarkdownTree("doc.md", "## A\n- [ ] x\n### B\n  - run `make vet`\n", "## A")
		require.Empty(t, got.spans)
	})
	t.Run("a subheading inside a comment is not a subsection", func(t *testing.T) {
		got := readMarkdownTree("doc.md", "## A\n<!--\n### B\n```console\n$ make lint\n```\n-->\n```sh\nmake vet\n```\n", "## A")
		require.Equal(t, []string{"make vet"}, got.scripts)
		require.Empty(t, got.problems)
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
		"## Checks\n```console\n$ x\n```\n",
		"## Checks\n\n    go test ./...\n",
		"## Checks\n> ```sh\n> x\n> ```\n",
		"## Checks\n>> ```sh\n> x\ny\n```zsh\nmake vet\n```\n",
		"## Checks\n- [ ] a\n  - `make vet`\n",
		"## Checks\n- [ ] a `x\n  - b` y\n    `z`\n",
		"## Checks\n- [ ] a\n\n    > ```sh\n    > go test ./...\n    > ```\n",
		"## Checks\n---\n    go test ./...\n",
		"## Checks\n- - -\n    go test ./...\n",
		"## Checks\ntext\n===\n    go test ./...\n",
		"## Checks\n<!-- note -->\n    go test ./...\n",
		"## Checks\n<!--\n## Other\n-->\n```sh\nmake vet\n```\n",
		"## Checks\n<pre>\ngo test ./...\n</pre>\n",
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
