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
// with [ ], [x] or [X]; a plain list item nested under any open checklist item
// is read as an item of its own, and so is each paragraph that follows a blank
// line inside an open item. The code spans of each item, and of its
// continuation lines, are collected in order. A block quote marker inside a
// list item may be indented by any width, as a fence is. A thematic break or a
// setext underline ends a paragraph, so an indented block after one is
// reported, and a break that leaves every open item also closes the list. An
// HTML block that ends on a marker (a comment, a processing instruction, a
// declaration, a CDATA section, or a pre, script, style or textarea block) is
// skipped, wherever it opens, so that it hides the headings and fences inside
// it. A block that opens inside a list item, in any section, also ends at the
// first line indented less than the content of that item. An indented block
// after an HTML block is reported, and a pre block is a problem. A line after a
// blank line ends the list items it is indented less than the content of. Lists,
// paragraphs and blank lines are tracked the same way in every section, so that
// a block opens and ends at the same line whichever section is read. source
// names the document in problems.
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

// markdownListLevel is an open list item: the column of its marker and the
// column where its content starts.
type markdownListLevel struct {
	base, content int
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
	// lists holds the list items that are open, outer first, and list,
	// listBase and listContent describe the innermost: listBase is the column
	// of its marker and listContent the column where its content starts, so
	// that a line indented less than listContent is not part of it.
	lists       []markdownListLevel
	list        bool
	listBase    int
	listContent int
	afterGap    bool
	// inParagraph is true after a line of text, a list item or a continuation
	// line, and false after a blank line, a heading and a fence.
	inParagraph bool
	// indented is true while an indented code block that was reported is open.
	indented bool
	// quoteFence is the fence open inside a block quote.
	quoteFence *markdownFence
	// open holds the items being read, in increasing indent: a checklist item
	// at the bottom and the items nested under it. A plain item is read only
	// when it is nested under an open checklist item.
	open []*markdownItem
	// html lists the markers that end the open HTML block, which is empty when
	// no HTML block is open.
	html []string
	// htmlNested and htmlBase describe an open HTML block that opened inside a
	// list item: the block ends at the first line indented less than htmlBase,
	// the content column of that item or the opener's indent if that is less.
	htmlNested bool
	htmlBase   int

	out markdownSection
}

func (r *sectionReader) read(line string) {
	indent, body := markdownIndent(line)
	if r.fence != nil {
		r.readFenceLine(line, indent, body)
		return
	}
	if r.html != nil {
		if r.htmlNested && strings.TrimSpace(body) != "" && indent < r.htmlBase {
			// The item the block opened in ends here, and a block has no lazy
			// continuation, so the line is read as the first line after it.
			r.html = nil
			r.afterGap, r.inParagraph, r.indented = true, false, false
		} else {
			if htmlBlockCloses(line, r.html) {
				r.html = nil
				r.afterGap, r.inParagraph, r.indented = true, false, false
			}
			return
		}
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
			r.open = nil
		}
		return
	}
	if markdownHeadingLine.MatchString(line) {
		r.inParagraph, r.indented, r.open = false, false, nil
		r.item, r.afterGap = nil, false
		r.leaveLists(func(markdownListLevel) bool { return false })
		if r.inSection && r.subsections && headingLevel(line) > r.level {
			return
		}
		r.inSection = strings.TrimSpace(line) == r.heading
		r.found = r.found || r.inSection
		return
	}
	// An HTML block hides what is inside it wherever it opens, as a fence does,
	// so one that opens outside the section is tracked too, and so is the list
	// it may open in: the innermost list item left open after the block closes
	// the items it is not indented under. Every line below is read the same way
	// in every section, so that the list, paragraph and gap state never depends
	// on where the section starts; only what is collected is limited to it.
	if ends, pre, ok := htmlBlockStart(body); ok && (indent < 4 || (r.list && indent > r.lists[0].base)) {
		r.inParagraph, r.indented, r.afterGap = false, false, true
		r.closeItemsAt(indent)
		htmlNested := r.list
		if pre && r.inSection {
			r.out.problems = append(r.out.problems, fmt.Sprintf("%s: HTML pre block after %s; use a fenced sh or bash block", r.source, r.heading))
		}
		if !htmlBlockCloses(line, ends) {
			r.html, r.htmlNested, r.htmlBase = ends, htmlNested, min(indent, r.listContent)
		}
		return
	}
	if strings.TrimSpace(body) == "" {
		r.afterGap, r.inParagraph = true, false
		return
	}
	if indent < 4 && (markdownThematicBreak.MatchString(body) || (r.inParagraph && !r.list && markdownSetextUnderline.MatchString(body))) {
		r.inParagraph, r.indented, r.afterGap = false, false, true
		r.closeItemsAt(indent)
		return
	}
	if indent < 4 {
		r.indented = false
	} else if !r.inParagraph && (!r.list || indent <= r.listBase) {
		if !r.indented {
			r.indented = true
			if r.inSection {
				r.out.problems = append(r.out.problems, fmt.Sprintf("%s: indented code block after %s; use a fenced sh or bash block", r.source, r.heading))
			}
		}
		r.item, r.open = nil, nil
		return
	}
	r.inParagraph = true
	if marker := markdownListMarker.FindString(body); marker != "" {
		r.openList(indent, marker)
		r.item = nil
		rest := strings.TrimLeft(body[len(marker):], " \t")
		r.popOpen(indent)
		switch box := markdownCheckbox.FindString(rest); {
		case box != "" && r.inSection:
			r.item = &markdownItem{indent: indent, text: []string{rest[len(box):]}}
			r.items = append(r.items, r.item)
			r.open = append(r.open, r.item)
		case len(r.open) > 0:
			// A plain item nested under a checklist item is read as an item of
			// its own, so that a code span never joins text across two items.
			r.item = &markdownItem{indent: indent, text: []string{rest}}
			r.items = append(r.items, r.item)
			r.open = append(r.open, r.item)
		}
		r.afterGap = false
		return
	}
	if r.item != nil && !r.afterGap {
		r.item.text = append(r.item.text, strings.TrimSpace(body))
		return
	}
	// A line after a blank line starts a paragraph. It belongs to the deepest
	// open item that it is indented under, as a unit of its own, so that a code
	// span never joins text across two paragraphs. It closes the list items
	// that it is indented less than the content of; a line without a blank line
	// before it is a lazy continuation and keeps them.
	r.popOpen(indent)
	r.item = nil
	if n := len(r.open); n > 0 {
		r.item = &markdownItem{indent: r.open[n-1].indent, text: []string{strings.TrimSpace(body)}}
		r.items = append(r.items, r.item)
	}
	if r.afterGap {
		r.leaveLists(func(l markdownListLevel) bool { return indent >= l.content })
	}
	r.afterGap = false
}

// listContentColumn returns the column where the content of a list item
// starts: after the marker and one to four spaces, or one column after the
// marker when the item starts blank or with five or more spaces. indent is the
// column of the marker, and marker is the marker with the whitespace after it.
func listContentColumn(indent int, marker string) int {
	w := len(strings.TrimRight(marker, " \t"))
	start := indent + w
	col := start
	for _, c := range marker[w:] {
		if c == '\t' {
			col += 4 - col%4
		} else {
			col++
		}
	}
	if col == start || col-start > 4 {
		return start + 1
	}
	return col
}

// closeItemsAt closes the open items that a block at indent leaves, and the
// list items that the block is not indented under the marker of.
func (r *sectionReader) closeItemsAt(indent int) {
	r.popOpen(indent)
	r.leaveListsAt(indent)
	if !r.list {
		r.item = nil
	}
}

// openList opens the list item whose marker is at indent, after closing the
// list items that the marker is not indented under the marker of.
func (r *sectionReader) openList(indent int, marker string) {
	r.leaveListsAt(indent)
	r.lists = append(r.lists, markdownListLevel{base: indent, content: listContentColumn(indent, marker)})
	r.list, r.listBase, r.listContent = true, indent, r.lists[len(r.lists)-1].content
}

// leaveListsAt closes the list items that a line at indent is not indented
// under the marker of.
func (r *sectionReader) leaveListsAt(indent int) {
	r.leaveLists(func(l markdownListLevel) bool { return indent > l.base })
}

// leaveLists closes list items from the innermost out while keep returns false
// for them, and then describes the innermost item that is left.
func (r *sectionReader) leaveLists(keep func(markdownListLevel) bool) {
	for len(r.lists) > 0 && !keep(r.lists[len(r.lists)-1]) {
		r.lists = r.lists[:len(r.lists)-1]
	}
	r.list, r.listBase, r.listContent = len(r.lists) > 0, 0, 0
	if r.list {
		top := r.lists[len(r.lists)-1]
		r.listBase, r.listContent = top.base, top.content
	}
}

// popOpen closes the open items that are indented by at least indent.
func (r *sectionReader) popOpen(indent int) {
	for len(r.open) > 0 && r.open[len(r.open)-1].indent >= indent {
		r.open = r.open[:len(r.open)-1]
	}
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
		{
			name:      "a comment inside an item ends with the item",
			text:      "## Checks\n- [ ] a\n  <!-- x\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:        "a comment inside an item does not hide a later fence",
			text:        "## Checks\n- [ ] a\n  <!-- x\n\n- [ ] b `make vet`\n```sh\nmake lint\n```\n",
			wantScripts: []string{"make lint"},
			wantSpans:   []string{"make vet"},
		},
		{
			name:      "a comment at indented-code depth inside an item ends with the item",
			text:      "## Checks\n- [ ] a\n\n      <!-- x\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "a comment under a nested item ends at the next item at its marker",
			text:      "## Checks\n- [ ] a\n  - b\n    <!-- x\n  - [ ] c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "blank and deeper lines keep a comment inside an item open",
			text:      "## Checks\n- [ ] a\n  <!-- x\n\n  y `no`\n  -->\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "a closed comment inside an item keeps the item",
			text:      "## Checks\n- [ ] a\n  <!-- x -->\n  y `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "a comment that never closes inside an item hides the rest of the item",
			text:      "## Checks\n- [ ] a\n  <!-- x\n  y `no`\n",
			wantSpans: nil,
		},
		{
			name:        "a comment that hides a subsection heading hides the guarded heading",
			text:        "## Checks\n### S\n<!--\n## Checks\n```sh\nx\n```\n",
			wantScripts: nil,
		},
		{
			name: "a comment outside the section hides the guarded heading",
			text: "## Checks\n- [ ] a\n## Other\n<!--\n## Checks\n```sh\nx\n```\n-->\n",
		},
		{
			name:        "a closed comment outside the section hides nothing after it",
			text:        "## Other\n<!-- x -->\n## Checks\n```sh\nx\n```\n",
			wantScripts: []string{"x"},
		},
		{
			name:      "a thematic break at a nested item keeps the checklist item",
			text:      "## Checks\n- [ ] a\n  - b\n  ---\n  c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "a comment at a nested item keeps the checklist item",
			text:      "## Checks\n- [ ] a\n  - b\n  <!-- x -->\n  c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "a comment between paragraphs at a nested item keeps the checklist item",
			text:      "## Checks\n- [ ] a\n  - b\n\n  <!-- x -->\n\n  c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name: "a thematic break at the checklist item closes it",
			text: "## Checks\n- [ ] a\n  - b\n---\n  c `make vet`\n",
		},
		{
			name:      "plain item after a deeper checklist item",
			text:      "## Checklist\n- [ ] a\n  - b\n    - [ ] c\n  - d `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "plain item after a deeper plain item under a checklist item",
			text:      "## Checklist\n- [ ] a\n  - b\n    - c `make vet`\n  - d `make lint`\n",
			wantSpans: []string{"make vet", "make lint"},
		},
		{
			name:      "plain item after two deeper checklist items",
			text:      "## Checklist\n- [ ] a\n  - b\n    - [ ] c\n      - [ ] e\n  - d `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "continuation line of a plain item after a deeper checklist item",
			text:      "## Checklist\n- [ ] a\n  - b\n    - [ ] c\n  - d\n    `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "plain item after the next checklist item",
			text:      "## Checklist\n- [ ] a\n  - b\n- [ ] c\n  - d `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "plain item beside a nested checklist item is read under its parent",
			text:      "## Checklist\n- [ ] a\n    - [ ] c\n    - d `make vet`\n- e `make lint`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name: "sibling plain item closes nested checklist items",
			text: "## Checklist\n- [ ] a\n    - [ ] c\n- d `make vet`\n",
		},
		{
			name:      "paragraph continuing a checklist item",
			text:      "## Checklist\n- [ ] a\n  - b\n\n  c `go vet ./...`\n",
			wantSpans: []string{"go vet ./..."},
		},
		{
			name:      "paragraph continuing a checklist item after a nested checklist item",
			text:      "## Checklist\n- [ ] a\n  - [ ] b\n\n  c `go vet ./...`\n",
			wantSpans: []string{"go vet ./..."},
		},
		{
			name:      "paragraph of a deeper checklist item",
			text:      "## Checklist\n- [ ] a\n  - [ ] c\n\n    e `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "paragraph of a plain sub-item",
			text:      "## Checklist\n- [ ] a\n  - b\n\n    c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "paragraph indented by a tab",
			text:      "## Checklist\n- [ ] a\n  - b\n\n\tc `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name:      "paragraph lines and another paragraph",
			text:      "## Checklist\n- [ ] a\n  - b\n\n  c `go\n  vet`\n\n  d `make vet`\n",
			wantSpans: []string{"go vet", "make vet"},
		},
		{
			name:      "plain item after a paragraph of a checklist item",
			text:      "## Checklist\n- [ ] a\n\n  c\n  - d `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name: "paragraph at the margin ends every checklist item",
			text: "## Checklist\n- [ ] a\n  - b\n\nc `make lint`\n  - d `make vet`\n",
		},
		{
			name: "paragraph of a plain item that is not under a checklist item",
			text: "## Checklist\n- a\n\n  c `make vet`\n",
		},
		{
			name: "paragraph after a sibling plain item is not read",
			text: "## Checklist\n- [ ] a\n- b\n\n  c `make vet`\n",
		},
		{
			name: "spans do not cross paragraphs",
			text: "## Checklist\n- [ ] a `x\n\n  y` z\n",
		},
		{
			name:      "an open run does not hide a later paragraph",
			text:      "## Checklist\n- [ ] a `x\n\n  y `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		{
			name: "checklist and its paragraph after a thematic break are not read",
			text: "## Checklist\n- [ ] a\n  - b\n---\n\n  c `make vet`\n",
		},
		{
			name: "heading ends the checklist stack",
			text: "## Checklist\n- [ ] a\n  - b\n## Next\n  - c `make vet`\n",
		},
	}
	for _, opener := range []string{"<!-- x", "<? x", "<!X x", "<![CDATA[ x", "<script>", "<style>", "<textarea>", "<SCRIPT src=x>"} {
		tests = append(tests, struct {
			name         string
			text         string
			wantScripts  []string
			wantSpans    []string
			wantProblems []string
		}{
			name:        "opener " + opener + " inside an item ends with the item",
			text:        "## Checks\n- [ ] a\n  " + opener + "\n\n- [ ] b `make vet`\n```sh\nmake lint\n```\n",
			wantScripts: []string{"make lint"},
			wantSpans:   []string{"make vet"},
		})
	}
	for _, rule := range []string{"---", "***", "___", "- - -", "* * *", "_ _ _"} {
		tests = append(tests, struct {
			name         string
			text         string
			wantScripts  []string
			wantSpans    []string
			wantProblems []string
		}{
			name:      "break " + rule + " at a nested item keeps the checklist item",
			text:      "## Checks\n- [ ] a\n  - b\n  " + rule + "\n  c `make vet`\n",
			wantSpans: []string{"make vet"},
		})
	}
	tests = append(tests, struct {
		name         string
		text         string
		wantScripts  []string
		wantSpans    []string
		wantProblems []string
	}{
		name:         "pre block inside an item ends with the item",
		text:         "## Checks\n- [ ] a\n  <pre>\n  x\n- [ ] b `make vet`\n",
		wantSpans:    []string{"make vet"},
		wantProblems: []string{"HTML pre block after ## Checks"},
	})
	type row = struct {
		name         string
		text         string
		wantScripts  []string
		wantSpans    []string
		wantProblems []string
	}
	tests = append(tests,
		row{
			name:      "a comment in an item ends at a sibling left of the item content",
			text:      "## Checks\n- [ ] a\n  <!-- x\n - [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:        "a comment in an item ends at a fence left of the item content",
			text:        "## Checks\n- [ ] a\n  <!-- x\n\n ```sh\nmake lint\n```\n",
			wantScripts: []string{"make lint"},
		},
		row{
			name:      "a comment in a nested item ends at an item left of its content",
			text:      "## Checks\n- [ ] a\n  - b\n    <!-- x\n   - [ ] c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment in a widely spaced item ends left of the item content",
			text:      "## Checks\n-   [ ] a\n    <!-- x\n  - [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment in an ordered item ends left of the item content",
			text:      "## Checks\n1. [ ] a\n   <!-- x\n  2. [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name: "a comment in an item that starts with five spaces runs to the item content",
			text: "## Checks\n-     [ ] a\n   <!-- x\n  - [ ] b `make vet`\n",
		},
		row{
			name:      "a comment in an item that starts blank ends left of the item content",
			text:      "## Checks\n-\n   <!-- x\n - [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name: "a comment in an item that starts blank runs to the item content",
			text: "## Checks\n-\n   <!-- x\n  - [ ] b `make vet`\n",
		},
		row{
			name:      "a comment in an item of another section ends with the item",
			text:      "## Other\n- a\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment in an item between guarded sections ends with the item",
			text:      "## Checks\n- [ ] a `make lint`\n## Other\n- a\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantSpans: []string{"make lint", "make vet"},
		},
		row{
			name:         "a comment after a break that ends a list in another section hides the heading",
			text:         "## Other\n- a\n---\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantProblems: []string{"has no ## Checks heading"},
		},
		row{
			name:         "a comment after a paragraph that ends a list in another section hides the heading",
			text:         "## Other\n- a\n\n b\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantProblems: []string{"has no ## Checks heading"},
		},
		row{
			name:         "a comment after a closed comment that ends a list in another section hides the heading",
			text:         "## Other\n- a\n<!-- c -->\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantProblems: []string{"has no ## Checks heading"},
		},
		row{
			name:      "a comment after a lazy line in an item of another section ends with the item",
			text:      "## Other\n- a\nlazy\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name: "a paragraph after a lazy line stays in its item",
			text: "## Checks\n- a\nlazy\n\n    c\n",
		},
		row{
			name:      "a comment in an item of another section after its nested list ends with the item",
			text:      "## Other\n- a\n  - b\n\n  c\n  <!-- x\n## Checks\n- [ ] d `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment after a break in an item of another section ends with the item",
			text:      "## Other\n- a\n  - b\n  ---\n  <!-- x\n## Checks\n- [ ] d `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment after a closed comment in an item of another section ends with the item",
			text:      "## Other\n1. a\n   - b\n   <!-- c -->\n   <!-- x\n## Checks\n- [ ] d `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment in an item after its nested list ends with the item",
			text:      "## Checks\n- a\n  - b\n\n  c\n  <!-- x\n- [ ] d `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:        "a fence in an item after its nested list is read",
			text:        "## Checks\n- a\n  - b\n\n  c\n\n    ```sh\n    make lint\n    ```\n",
			wantScripts: []string{"make lint"},
		},
		row{
			name:         "a paragraph after a nested list that leaves every item ends the list",
			text:         "## Checks\n- a\n  - b\n\nc\n\n    make lint\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		row{
			name:         "a heading ends the list of another section before a comment",
			text:         "## Other\n- a\n### Next\n  <!-- x\n## Checks\n- [ ] d `make vet`\n",
			wantProblems: []string{"has no ## Checks heading"},
		},
		row{
			name:         "a heading ends the list before a fence",
			text:         "## Checks\n- a\n## Checks\n    ```sh\n    make lint\n    ```\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		row{
			name:      "a comment at a nested marker ends with the outer item",
			text:      "## Checks\n- [ ] a\n  - b\n  <!-- x\n- [ ] c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name: "a comment at a nested marker runs to the outer item content",
			text: "## Checks\n- [ ] a\n  - b\n  <!-- x\n  - [ ] c `make vet`\n",
		},
		row{
			name:      "a comment at a nested marker of another section ends with the outer item",
			text:      "## Other\n- a\n  - b\n  <!-- x\n## Checks\n- [ ] c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment at a doubly nested marker of another section ends with the outer item",
			text:      "## Other\n- a\n  - b\n    - c\n    <? x\n## Checks\n- [ ] d `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment in a nested item of another section ends with the item",
			text:      "## Other\n- a\n  - b\n\n        <!-- x\n## Checks\n- [ ] c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment in an item after a paragraph in another section ends with the item",
			text:      "## Other\ntext\n- a\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:         "a paragraph indented less than the content of an open checklist item ends its list",
			text:         "## Checks\n- [ ] a\n\n b `x`\n\n    c `y`\n",
			wantSpans:    []string{"x"},
			wantProblems: []string{"indented code block after ## Checks"},
		},
	)
	// Each marker and the column its item content starts at.
	for _, m := range []struct {
		marker  string
		content int
	}{
		{"- ", 2}, {"* ", 2}, {"+ ", 2}, {"-   ", 4}, {"-\t", 4}, {"1. ", 3}, {"1)  ", 4}, {"10) ", 4}, {"-      ", 2},
	} {
		for _, opener := range []string{"<!-- x", "<? x", "<!X x", "<![CDATA[ x", "<script>", "<style>", "<textarea>"} {
			for indent := 0; indent < m.content && indent < 4; indent++ {
				pad := strings.Repeat(" ", indent)
				tests = append(tests,
					row{
						name:      fmt.Sprintf("opener %s in a %q item ends at an item at %d", opener, m.marker, indent),
						text:      "## Checks\n" + m.marker + "[ ] a\n" + strings.Repeat(" ", m.content) + opener + "\n\n" + pad + "- [ ] b `make vet`\n",
						wantSpans: []string{"make vet"},
					},
					row{
						name:        fmt.Sprintf("opener %s in a %q item ends at a fence at %d", opener, m.marker, indent),
						text:        "## Checks\n" + m.marker + "[ ] a\n" + strings.Repeat(" ", m.content) + opener + "\n" + pad + "```sh\nmake lint\n" + pad + "```\n",
						wantScripts: []string{"make lint"},
					},
					row{
						name:      fmt.Sprintf("opener %s in a %q item of another section ends at a heading after %d", opener, m.marker, indent),
						text:      "## Other\n" + m.marker + "a\n" + strings.Repeat(" ", m.content) + opener + "\n" + pad + "x\n## Checks\n- [ ] b `make vet`\n",
						wantSpans: []string{"make vet"},
					},
				)
			}
			tests = append(tests,
				row{
					name: fmt.Sprintf("opener %s in a %q item hides an item at its content", opener, m.marker),
					text: "## Checks\n" + m.marker + "[ ] a\n" + strings.Repeat(" ", m.content) + opener + "\n\n" + strings.Repeat(" ", m.content) + "- [ ] b `make vet`\n",
				},
				row{
					name:         fmt.Sprintf("opener %s in a %q item of another section hides a heading at its content", opener, m.marker),
					text:         "## Other\n" + m.marker + "a\n" + strings.Repeat(" ", m.content) + opener + "\n" + strings.Repeat(" ", m.content) + "## Checks\n" + strings.Repeat(" ", m.content) + "- [ ] b `make vet`\n",
					wantProblems: []string{"has no ## Checks heading"},
				},
			)
		}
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

// parityInputs end a list of a subsection, or keep it, by a line after a gap,
// a break, a setext underline or a lazy marker, and then open a comment that
// is inside an item only if the list is still open. The guarded heading after
// the comment must be read, or hidden, by both readers alike.
var parityInputs = []string{
	"## Checks\n### S\n- a\n\n c\n\n    <!-- x\n  ## Checks\n  ```sh\n  x\n  ```\n",
	"## Checks\n### S\n- a\n\n c\n    <!-- x\n  ## Checks\n  ```sh\n  x\n  ```\n",
	"## Checks\n### S\n- a\n  - b\n   ---\n c\n    <!-- x\n  ## Checks\n  ```sh\n  x\n  ```\n",
	"## Checks\n### S\nb\n-\n <!-- x\n## Checks\n```sh\nx\n```\n",
	"## Checks\n### S\nb\n    - c\n-\n    <!-- x\n  ## Checks\n  ```sh\n  x\n  ```\n",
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
	t.Run("a comment in a subsection hides the guarded heading in both readers", func(t *testing.T) {
		text := "## Checks\n### S\n<!--\n## Checks\n```sh\nx\n```\n"
		require.Empty(t, readMarkdownTree("doc.md", text, "## Checks").scripts)
		require.Empty(t, readMarkdownSection("doc.md", text, "## Checks").scripts)
	})
	t.Run("a comment in an item of a subsection hides the guarded heading in both readers", func(t *testing.T) {
		for _, text := range []string{
			"## Checks\n### S\n- a\n\n    <!-- x\n  ## Checks\n  ```sh\n  x\n  ```\n",
			"## Checks\n### S\n- a\n  - b\n\n      <? x\n    ## Checks\n    ```sh\n    x\n    ```\n",
			"## Checks\n### S\n1. a\n\n    <script>\n   ## Checks\n   ```sh\n   x\n   ```\n",
		} {
			require.Empty(t, readMarkdownTree("doc.md", text, "## Checks").scripts, "%q", text)
			require.Empty(t, readMarkdownSection("doc.md", text, "## Checks").scripts, "%q", text)
		}
	})
	t.Run("a list that a subsection ends does not nest a comment in either reader", func(t *testing.T) {
		for _, text := range []string{
			"## Checks\n### S\n- a\n---\n  <!-- x\n## Checks\n```sh\nx\n```\n",
			"## Checks\n### S\n- a\n- - -\n  <!-- x\n## Checks\n```sh\nx\n```\n",
			"## Checks\n### S\n  - a\n ***\n   <!-- x\n## Checks\n```sh\nx\n```\n",
			"## Checks\n### S\n- a\n<!-- c -->\n  <!-- x\n## Checks\n```sh\nx\n```\n",
			"## Checks\n### S\n- a\n<? c\n?>\n  <!-- x\n## Checks\n```sh\nx\n```\n",
		} {
			require.Empty(t, readMarkdownTree("doc.md", text, "## Checks").scripts, "%q", text)
			require.Empty(t, readMarkdownSection("doc.md", text, "## Checks").scripts, "%q", text)
		}
	})
	t.Run("a lazy line keeps the list of a subsection in both readers", func(t *testing.T) {
		for _, text := range []string{
			"## Checks\n### S\n- a\nlazy\n  <!-- x\n## Checks\n```sh\nx\n```\n",
			"## Checks\n### S\n* \n0\n <!A0\n## Checks\n```sh\nx\n```\n",
			"## Checks\n### S\n1. a\n> b\n   <? x\n## Checks\n```sh\nx\n```\n",
		} {
			require.Equal(t, []string{"x"}, readMarkdownTree("doc.md", text, "## Checks").scripts, "%q", text)
			require.Equal(t, []string{"x"}, readMarkdownSection("doc.md", text, "## Checks").scripts, "%q", text)
		}
	})
	t.Run("a comment in an item of a subsection after its nested list ends with the item in both readers", func(t *testing.T) {
		for _, text := range []string{
			"## Checks\n### S\n- a\n  - b\n\n  c\n  <!-- x\n## Checks\n```sh\nx\n```\n",
			"## Checks\n### S\n- a\n  - b\n  ***\n  <!-- x\n## Checks\n```sh\nx\n```\n",
			"## Checks\n### S\n1. a\n   - b\n   <!-- c -->\n   <? x\n## Checks\n```sh\nx\n```\n",
		} {
			require.Equal(t, []string{"x"}, readMarkdownTree("doc.md", text, "## Checks").scripts, "%q", text)
			require.Equal(t, []string{"x"}, readMarkdownSection("doc.md", text, "## Checks").scripts, "%q", text)
		}
	})
	t.Run("a comment at a nested marker of a subsection ends with the outer item in both readers", func(t *testing.T) {
		for _, text := range []string{
			"## Checks\n### S\n- a\n  - b\n  <!-- x\n## Checks\n```sh\nx\n```\n",
			"## Checks\n### S\n- [ ] a\n  - [ ] b\n  <script>\n## Checks\n```sh\nx\n```\n",
		} {
			require.Equal(t, []string{"x"}, readMarkdownTree("doc.md", text, "## Checks").scripts, "%q", text)
			require.Equal(t, []string{"x"}, readMarkdownSection("doc.md", text, "## Checks").scripts, "%q", text)
		}
	})
	t.Run("a comment in an item of a subsection ends with the item in both readers", func(t *testing.T) {
		text := "## Checks\n### S\n- a\n  <!-- x\n## Checks\n```sh\nx\n```\n"
		require.Equal(t, []string{"x"}, readMarkdownTree("doc.md", text, "## Checks").scripts)
		require.Equal(t, []string{"x"}, readMarkdownSection("doc.md", text, "## Checks").scripts)
	})
	t.Run("lists, paragraphs and gaps of a subsection nest a comment the same way in both readers", func(t *testing.T) {
		for _, text := range parityInputs {
			tree, flat := readMarkdownTree("doc.md", text, "## Checks"), readMarkdownSection("doc.md", text, "## Checks")
			require.Equal(t, tree.scripts, flat.scripts, "%q", text)
		}
	})
	t.Run("a line after a gap that ends a list of a subsection keeps a comment out of it", func(t *testing.T) {
		for _, text := range parityInputs[:3] {
			require.Equal(t, []string{"x"}, readMarkdownTree("doc.md", text, "## Checks").scripts, "%q", text)
			require.Equal(t, []string{"x"}, readMarkdownSection("doc.md", text, "## Checks").scripts, "%q", text)
		}
	})
	t.Run("a setext underline in a subsection is not a list marker in either reader", func(t *testing.T) {
		text := parityInputs[3]
		require.Empty(t, readMarkdownTree("doc.md", text, "## Checks").scripts)
		require.Empty(t, readMarkdownSection("doc.md", text, "## Checks").scripts)
	})
	t.Run("items after a subheading are read", func(t *testing.T) {
		got := readMarkdownTree("doc.md", "## A\n- [ ] `make vet`\n### B\n- [x] `make lint`\n## C\n- [ ] `make test`\n", "## A")
		require.Equal(t, []string{"make vet", "make lint"}, got.spans)
	})
}

// TestReadMarkdownReadersAgree builds every sequence of three lines that open,
// continue or end a list, a paragraph or a gap in a subsection, and follows it
// with a comment opener at each indent and then with the guarded heading and a
// script, at the margin and indented. The tree reader must read at least what
// the section reader reads, so that no line of a subsection hides a guarded
// heading from one reader only.
func TestReadMarkdownReadersAgree(t *testing.T) {
	lines := []string{"", "- a", "- [ ] a", "  - b", "  - [ ] b", "    - c", "1. a", "b", " b", "  b", "   b", "    b", "---", "  ---", "<!-- c -->", "  <!-- c -->", "> q", "-", "- ", "* a", "10) a", "\t- a", "-   a", "=", "    b `y`"}
	var walk func(prefix string, depth int)
	walk = func(prefix string, depth int) {
		if depth < 3 {
			for _, line := range lines {
				walk(prefix+line+"\n", depth+1)
			}
			return
		}
		for indent := 0; indent <= 6; indent++ {
			for _, pad := range []string{"", "  "} {
				text := "## Checks\n### S\n" + prefix + strings.Repeat(" ", indent) + "<!-- x\n" + pad + "## Checks\n" + pad + "```sh\n" + pad + "x\n" + pad + "```\n"
				tree, flat := readMarkdownTree("doc.md", text, "## Checks"), readMarkdownSection("doc.md", text, "## Checks")
				if len(tree.scripts)+len(tree.problems) < len(flat.scripts)+len(flat.problems) {
					t.Fatalf("the tree reader read less than the section reader in %q", text)
				}
			}
		}
	}
	walk("", 0)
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
		"## Checks\n- [ ] a\n  - b\n    - [ ] c\n  - d `make vet`\n",
		"## Checks\n- [ ] a\n  - b\n\n  c `go vet ./...`\n",
		"## Checks\n- [ ] a `x\n\n  y` z\n",
		"## Checks\n- [ ] a\n  <!-- x\n\n- [ ] b `make vet`\n```sh\nmake lint\n```\n",
		"## Checks\n### S\n<!--\n## Checks\n```sh\nx\n```\n",
		"## Checks\n- [ ] a\n  - b\n  ---\n  c `make vet`\n",
		"## Checks\n- [ ] a\n  <!-- x\n\n ```sh\nmake lint\n```\n",
		"## Other\n- a\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
		"## Checks\n### S\n- a\n\n    <!-- x\n  ## Checks\n  ```sh\n  x\n  ```\n",
		"## Checks\n### S\n- a\n---\n  <!-- x\n## Checks\n```sh\nx\n```\n",
	} {
		f.Add(seed)
	}
	for _, seed := range parityInputs {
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
		if !strings.Contains(text, "`") {
			require.Empty(t, got.spans, "spans without a backtick")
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
