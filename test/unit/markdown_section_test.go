package unit

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	gmtext "github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
)

var markdownHeadingLine = regexp.MustCompile(`^ {0,3}#{1,6}(\s|$)`)

// closingFenceParser wraps goldmark's fenced code block parser to mark blocks
// that end at a closing fence line rather than at the end of their container or
// document.
type closingFenceParser struct{ parser.BlockParser }

func (p closingFenceParser) Continue(node ast.Node, reader gmtext.Reader, pc parser.Context) parser.State {
	state := p.BlockParser.Continue(node, reader, pc)
	if state == parser.Close {
		node.SetAttributeString("closed", true)
	}
	return state
}

var guardMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithBlockParsers(
		util.Prioritized(closingFenceParser{parser.NewFencedCodeBlockParser()}, 699),
	)),
)

// markdownSection is what a guarded document section quotes: the bodies of its
// sh, bash, shell and zsh code blocks, the code spans of its checklist items,
// and the reasons the section could not be read completely.
type markdownSection struct {
	scripts  []string
	spans    []string
	problems []string
}

// readMarkdownSection parses text as GitHub-flavored Markdown with goldmark and
// reads every section whose ATX heading line equals heading. Because the
// document is parsed as a whole, lists, block quotes, fences, paragraphs and
// HTML blocks open and end, and HTML blocks hide what they hold, as the
// document renders. A section ends at the next ATX heading line outside a block
// that hides it; setext headings do not start or end a section. Fenced code
// blocks labeled sh, bash, shell or zsh are collected as scripts; blocks
// labeled console or shell-session are problems because their prompts would
// need stripping; unlabeled fenced blocks, indented code blocks, HTML pre
// blocks and fenced code blocks inside a block quote are problems. Raw HTML, in
// an HTML block, a heading or inline text, that ends inside an HTML comment or
// a tag is a problem because the page hides what follows it or reads it as part
// of the tag: inside the section it is reported after the heading, and earlier
// in the document at the heading. A fence without a closing fence line is
// reported as unclosed (and its body is still collected when it has a script
// language). Blocks with any other label are skipped. Checklist items are list
// items whose first block is a paragraph starting with [ ], [x] or [X] followed
// by a space, a tab or the line end; every inline code span inside a checklist
// item (including its nested items and later paragraphs, excluding image
// alternative text) is collected in order. source names the document in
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
	src := []byte(text)
	doc := guardMarkdown.Parser().Parse(gmtext.NewReader(src))
	level := headingLevel(heading)
	var out markdownSection
	found, inSection, hiddenAhead, tagAhead := false, false, false, false
	// commentLeftOpen records raw HTML that ends inside an HTML comment. The
	// page hides everything after it up to the next raw -->, which may be in a
	// later block, so inside the section it is a problem, and earlier in the
	// document it is reported at the next guarded heading.
	commentLeftOpen := func() {
		if inSection {
			out.problems = append(out.problems, fmt.Sprintf("%s: unclosed HTML comment after %s; end it with -->", source, heading))
		} else {
			hiddenAhead = true
		}
	}
	// tagLeftOpen records raw HTML that ends inside a tag. The page reads
	// what follows as part of the tag, up to its next > outside a quoted
	// value, so like a comment left open it is a problem inside the section
	// and is reported at the next guarded heading when it comes earlier.
	tagLeftOpen := func() {
		if inSection {
			out.problems = append(out.problems, fmt.Sprintf("%s: unclosed HTML tag after %s; close any open quote and end it with >", source, heading))
		} else {
			tagAhead = true
		}
	}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Heading:
			// Only ATX headings start or end sections.
			line := markdownLineAt(src, v.Pos())
			if markdownHeadingLine.MatchString(line) && (!inSection || !subsections || v.Level <= level) {
				inSection = strings.TrimSpace(line) == heading
				found = found || inSection
				if inSection && hiddenAhead {
					out.problems = append(out.problems, fmt.Sprintf("%s: unclosed HTML comment before %s; end it with -->", source, heading))
					hiddenAhead = false
				}
				if inSection && tagAhead {
					out.problems = append(out.problems, fmt.Sprintf("%s: unclosed HTML tag before %s; close any open quote and end it with >", source, heading))
					tagAhead = false
				}
			}
			// The heading text is not walked, but its raw HTML reaches the
			// page like raw HTML anywhere else.
			if inlineHTMLLeftOpen(src, v, htmlCommentLeftOpen) {
				commentLeftOpen()
			}
			if inlineHTMLLeftOpen(src, v, htmlTagLeftOpen) {
				tagLeftOpen()
			}
			return ast.WalkSkipChildren, nil
		case *ast.FencedCodeBlock:
			if !inSection {
				return ast.WalkSkipChildren, nil
			}
			lang := ""
			if v.Info != nil {
				if f := strings.Fields(string(v.Info.Segment.Value(src))); len(f) > 0 {
					lang = strings.ToLower(f[0])
				}
			}
			if hasAncestor(n, isBlockquote) {
				out.problems = append(out.problems, fmt.Sprintf("%s: code block inside a block quote after %s; move it out of the quote", source, heading))
				return ast.WalkSkipChildren, nil
			}
			body := fencedCodeBody(src, v.Lines())
			if _, closed := v.AttributeString("closed"); !closed {
				out.problems = append(out.problems, fmt.Sprintf("%s: unclosed code block after %s", source, heading))
				if scriptLanguage(lang) {
					out.scripts = append(out.scripts, body)
				}
				return ast.WalkSkipChildren, nil
			}
			switch {
			case scriptLanguage(lang):
				out.scripts = append(out.scripts, body)
			case promptLanguage(lang):
				out.problems = append(out.problems, fmt.Sprintf("%s: %s code block after %s holds shell prompts; quote the commands in an sh or bash block", source, lang, heading))
			case lang == "":
				out.problems = append(out.problems, fmt.Sprintf("%s: unlabeled code block after %s; label it sh or bash", source, heading))
			}
			return ast.WalkSkipChildren, nil
		case *ast.CodeBlock:
			if inSection {
				out.problems = append(out.problems, fmt.Sprintf("%s: indented code block after %s; use a fenced sh or bash block", source, heading))
			}
			return ast.WalkSkipChildren, nil
		case *ast.HTMLBlock:
			raw := htmlBlockText(src, v)
			if htmlCommentLeftOpen(raw) {
				commentLeftOpen()
			}
			if htmlTagLeftOpen(raw) {
				tagLeftOpen()
			}
			if inSection && v.HTMLBlockType == ast.HTMLBlockType1 && v.Lines().Len() > 0 {
				seg := v.Lines().At(0)
				first := strings.ToLower(strings.TrimLeft(string(seg.Value(src)), " \t"))
				if strings.HasPrefix(first, "<pre") {
					out.problems = append(out.problems, fmt.Sprintf("%s: HTML pre block after %s; use a fenced sh or bash block", source, heading))
				}
			}
			return ast.WalkSkipChildren, nil
		case *ast.RawHTML:
			raw := rawHTMLText(src, v)
			if htmlCommentLeftOpen(raw) {
				commentLeftOpen()
			}
			if htmlTagLeftOpen(raw) {
				tagLeftOpen()
			}
			return ast.WalkSkipChildren, nil
		case *ast.Image:
			// Image text is the image's alternative text, not a code span on
			// the page.
			return ast.WalkSkipChildren, nil
		case *ast.CodeSpan:
			if inSection && hasAncestor(n, func(p ast.Node) bool { return isChecklistItem(src, p) }) {
				out.spans = append(out.spans, codeSpanText(src, v))
			}
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	if !found {
		out.problems = append(out.problems, fmt.Sprintf("%s has no %s heading", source, heading))
	}
	return out
}

// htmlCommentLeftOpen reports whether raw HTML ends inside an HTML comment. A
// comment opens at <!-- and ends at the next -->, so <!--> and <!---> end at
// once. A <!-- that a browser reads as part of a tag, a processing
// instruction or a declaration also counts, and --!> does not end a comment
// here, so the check can refuse raw HTML that hides nothing but never passes
// raw HTML that leaves a comment open.
func htmlCommentLeftOpen(raw []byte) bool {
	for {
		open := bytes.Index(raw, []byte("<!--"))
		if open < 0 {
			return false
		}
		raw = raw[open+2:]
		end := bytes.Index(raw, []byte("-->"))
		if end < 0 {
			return true
		}
		raw = raw[end+3:]
	}
}

// htmlTagLeftOpen reports whether raw HTML, read by an HTML tokenizer that
// starts outside any markup, ends inside a start or end tag: in its name,
// between its attributes, or in an attribute name or value. The page then
// reads what follows as part of the tag up to the next > outside a quoted
// value, so a value left open swallows the page up to its next quote. The
// tokenizer drops a tag that the end of its input cuts off, so its tokens then
// cover less than raw. The content of raw text elements such as textarea,
// whose openers GitHub's tag filter turns into text, is read for tags like any
// other text.
func htmlTagLeftOpen(raw []byte) bool {
	z := html.NewTokenizer(bytes.NewReader(raw))
	read := 0
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			return read < len(raw)
		}
		read += len(z.Raw())
		// The tokenizer starts raw text after a self-closed opener too.
		if tt == html.StartTagToken || tt == html.SelfClosingTagToken {
			z.NextIsNotRawText()
		}
	}
}

// htmlBlockText returns the raw text that the page receives for an HTML block:
// its lines and its closing line. The block ends at its end condition, at a
// blank line or at the end of its list item or block quote, even inside a
// comment.
func htmlBlockText(src []byte, block *ast.HTMLBlock) []byte {
	var text []byte
	lines := block.Lines()
	for i := range lines.Len() {
		seg := lines.At(i)
		text = append(text, src[seg.Start:seg.Stop]...)
	}
	if block.HasClosure() {
		text = append(text, block.ClosureLine.Value(src)...)
	}
	return text
}

// rawHTMLText returns the raw text of an inline HTML tag, comment, processing
// instruction, declaration or CDATA section.
func rawHTMLText(src []byte, raw *ast.RawHTML) []byte {
	var text []byte
	for i := range raw.Segments.Len() {
		seg := raw.Segments.At(i)
		text = append(text, seg.Value(src)...)
	}
	return text
}

// inlineHTMLLeftOpen reports whether leftOpen holds for any inline raw HTML
// under n outside image text.
func inlineHTMLLeftOpen(src []byte, n ast.Node, leftOpen func([]byte) bool) bool {
	open := false
	_ = ast.Walk(n, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := c.(type) {
		case *ast.Image:
			return ast.WalkSkipChildren, nil
		case *ast.RawHTML:
			if leftOpen(rawHTMLText(src, v)) {
				open = true
				return ast.WalkStop, nil
			}
		}
		return ast.WalkContinue, nil
	})
	return open
}

func markdownLineAt(src []byte, offset int) string {
	if offset < 0 || offset > len(src) {
		return ""
	}
	start := bytes.LastIndexByte(src[:offset], '\n') + 1
	end := bytes.IndexByte(src[offset:], '\n')
	if end < 0 {
		return string(src[start:])
	}
	return string(src[start : offset+end])
}

func fencedCodeBody(src []byte, lines *gmtext.Segments) string {
	n := lines.Len()
	if n == 0 {
		return ""
	}
	parts := make([]string, n)
	for i := range n {
		seg := lines.At(i)
		parts[i] = strings.TrimSuffix(string(src[seg.Start:seg.Stop]), "\n")
	}
	return strings.Join(parts, "\n")
}

func codeSpanText(src []byte, span *ast.CodeSpan) string {
	var b strings.Builder
	for c := span.FirstChild(); c != nil; c = c.NextSibling() {
		switch t := c.(type) {
		case *ast.Text:
			b.Write(t.Segment.Value(src))
		case *ast.String:
			b.Write(t.Value)
		}
	}
	return strings.ReplaceAll(b.String(), "\n", " ")
}

func hasAncestor(n ast.Node, match func(ast.Node) bool) bool {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if match(p) {
			return true
		}
	}
	return false
}

func isBlockquote(n ast.Node) bool {
	_, ok := n.(*ast.Blockquote)
	return ok
}

func isChecklistItem(src []byte, n ast.Node) bool {
	item, ok := n.(*ast.ListItem)
	if !ok || item.FirstChild() == nil {
		return false
	}
	// The page shows a checkbox only for an item whose first block is a
	// paragraph; a heading keeps the brackets as text.
	switch item.FirstChild().(type) {
	case *ast.Paragraph, *ast.TextBlock:
	default:
		return false
	}
	if _, ok := item.FirstChild().FirstChild().(*extast.TaskCheckBox); !ok {
		return false
	}
	lines := item.FirstChild().Lines()
	if lines.Len() == 0 {
		return false
	}
	start := lines.At(0).Start
	if start < 0 || start+3 > len(src) {
		return false
	}
	if src[start] != '[' || strings.IndexByte(" xX", src[start+1]) < 0 || src[start+2] != ']' {
		return false
	}
	return start+3 == len(src) || strings.IndexByte(" \t\n", src[start+3]) >= 0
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

// headingLevel returns the number of # characters that open an ATX heading line.
func headingLevel(line string) int {
	trimmed := strings.TrimLeft(line, " ")
	return len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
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
			name:         "quote four columns past an ordered item content is indented code",
			text:         "## Checks\n\n1. a\n\n       >```sh\n       >make vet\n       >```\n",
			wantProblems: []string{"indented code block after ## Checks"},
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
			name:         "a comment that never closes hides the rest",
			text:         "## Checks\n<!--\n```sh\nmake vet\n```\n    go test ./...\n",
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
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
			name:         "a comment inside an item ends with the item",
			text:         "## Checks\n- [ ] a\n  <!-- x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		{
			name:         "a comment that never closes inside an item is refused before a later fence",
			text:         "## Checks\n- [ ] a\n  <!-- x\n\n- [ ] b `make vet`\n```sh\nmake lint\n```\n",
			wantScripts:  []string{"make lint"},
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		{
			name:         "a comment at indented-code depth inside an item is indented code",
			text:         "## Checks\n- [ ] a\n\n      <!-- x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"indented code block after ## Checks"},
		},
		{
			name:         "a comment under a nested item ends at the next item at its marker",
			text:         "## Checks\n- [ ] a\n  - b\n    <!-- x\n  - [ ] c `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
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
			name:         "a comment that never closes inside an item hides the rest of the item",
			text:         "## Checks\n- [ ] a\n  <!-- x\n  y `no`\n",
			wantSpans:    nil,
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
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
		var probs []string
		if opener == "<!-- x" {
			probs = []string{"unclosed HTML comment after ## Checks; end it with -->"}
		}
		tests = append(tests, struct {
			name         string
			text         string
			wantScripts  []string
			wantSpans    []string
			wantProblems []string
		}{
			name:         "opener " + opener + " inside an item ends with the item",
			text:         "## Checks\n- [ ] a\n  " + opener + "\n\n- [ ] b `make vet`\n```sh\nmake lint\n```\n",
			wantScripts:  []string{"make lint"},
			wantSpans:    []string{"make vet"},
			wantProblems: probs,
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
			name:         "a comment in an item ends at a sibling left of the item content",
			text:         "## Checks\n- [ ] a\n  <!-- x\n - [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment in an item ends at a fence left of the item content",
			text:         "## Checks\n- [ ] a\n  <!-- x\n\n ```sh\nmake lint\n```\n",
			wantScripts:  []string{"make lint"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment in a nested item ends at an item left of its content",
			text:         "## Checks\n- [ ] a\n  - b\n    <!-- x\n   - [ ] c `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment in a widely spaced item ends left of the item content",
			text:         "## Checks\n-   [ ] a\n    <!-- x\n  - [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment in an ordered item ends left of the item content",
			text:         "## Checks\n1. [ ] a\n   <!-- x\n  2. [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "an item whose marker is followed by five spaces starts with indented code",
			text:         "## Checks\n-     [ ] a\n   <!-- x\n  - [ ] b `make vet`\n",
			wantProblems: []string{"indented code block after ## Checks", "unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment in an item that starts blank ends left of the item content",
			text:         "## Checks\n-\n   <!-- x\n - [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment in an item that starts blank runs to the item content",
			text:         "## Checks\n-\n   <!-- x\n  - [ ] b `make vet`\n",
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment in an item of another section ends with the item",
			text:         "## Other\n- a\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:         "a comment in an item between guarded sections ends with the item",
			text:         "## Checks\n- [ ] a `make lint`\n## Other\n- a\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make lint", "make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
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
			name:         "a comment after a lazy line in an item of another section ends with the item",
			text:         "## Other\n- a\nlazy\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name: "a paragraph after a lazy line stays in its item",
			text: "## Checks\n- a\nlazy\n\n    c\n",
		},
		row{
			name:         "a comment in an item of another section after its nested list ends with the item",
			text:         "## Other\n- a\n  - b\n\n  c\n  <!-- x\n## Checks\n- [ ] d `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:         "a comment after a break in an item of another section ends with the item",
			text:         "## Other\n- a\n  - b\n  ---\n  <!-- x\n## Checks\n- [ ] d `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:         "a comment after a closed comment in an item of another section ends with the item",
			text:         "## Other\n1. a\n   - b\n   <!-- c -->\n   <!-- x\n## Checks\n- [ ] d `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:         "a comment in an item after its nested list ends with the item",
			text:         "## Checks\n- a\n  - b\n\n  c\n  <!-- x\n- [ ] d `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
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
			name:         "a comment at a nested marker ends with the outer item",
			text:         "## Checks\n- [ ] a\n  - b\n  <!-- x\n- [ ] c `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment at a nested marker runs to the outer item content",
			text:         "## Checks\n- [ ] a\n  - b\n  <!-- x\n  - [ ] c `make vet`\n",
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment at a nested marker of another section ends with the outer item",
			text:         "## Other\n- a\n  - b\n  <!-- x\n## Checks\n- [ ] c `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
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
			name:         "a comment in an item after a paragraph in another section ends with the item",
			text:         "## Other\ntext\n- a\n  <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:         "a paragraph indented less than the content of an open checklist item ends its list",
			text:         "## Checks\n- [ ] a\n\n b `x`\n\n    c `y`\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		// List item content columns and block-quoted checklist items.
		row{
			name:      "a paragraph of an item after a list nested four columns deep is read",
			text:      "## Checks\n- [ ] a\n    - b\n\n    c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a paragraph of an item after a closed comment in its nested list is read",
			text:      "## Checks\n- [ ] a\n    - b\n      <!-- x -->\n    c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a paragraph of an item after a gap and a closed comment in its nested list is read",
			text:      "## Checks\n- [ ] a\n    - b\n\n      <!-- x -->\n    c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "an ordered item with a wide marker keeps its paragraph after a nested list",
			text:      "## Checks\n1.  [ ] a\n    - b\n\n    c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "wide marker spacing keeps a paragraph after a nested list",
			text:      "## Checks\n-   [ ] a\n      - b\n\n      c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:         "a line four columns past the item content is indented code",
			text:         "## Checks\n- [ ] a\n\n      c `x`\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		row{
			name: "a marker indented less than the item content is a sibling",
			text: "## Checks\n- [ ] a\n - b `x`\n",
		},
		row{
			name: "a plain item after a paragraph that ended the checklist is not read",
			text: "## Checks\n- [ ] a\n\n b\n\n  - c `x`\n",
		},
		row{
			name:      "a paragraph at the outer content after a nested list is read",
			text:      "## Checks\n- [ ] a\n  - b\n\n   c `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a checklist item inside a block quote is read",
			text:      "## Checks\n> - [ ] a `x`\n",
			wantSpans: []string{"x"},
		},
		// Indented markers after a paragraph stay paragraph text.
		row{
			name:         "an indented marker after a paragraph opens no list before a setext underline",
			text:         "## Checks\nb\n    - c\n-\n    d `y`\n",
			wantProblems: []string{"indented code block after ## Checks"},
		},
		row{
			name: "an indented checklist marker after a paragraph is paragraph text",
			text: "## Checks\nb\n    - [ ] c `x`\n",
		},
		row{
			name:        "an indented marker after a paragraph in another section hides no heading",
			text:        "## Other\nb\n    - c\n-\n    <!-- x\n  ## Checks\n  ```sh\n  x\n  ```\n",
			wantScripts: []string{"x"},
		},
		row{
			name:      "an indented ordered marker after a paragraph lets a checklist item interrupt it",
			text:      "## Checks\nb\n    10) c `x`\n- [ ] e `z`\n",
			wantSpans: []string{"z"},
		},
		row{
			name:      "an indented star marker before an equals underline",
			text:      "## Checks\nb\n    * c `x`\n=\n- [ ] e `z`\n",
			wantSpans: []string{"z"},
		},
		row{
			name:         "a tab-indented checklist marker after a paragraph is paragraph text",
			text:         "## Checks\nb\n\t- [ ] c `x`\n-\n\t<!-- y\n## Checks\n```sh\nx\n```\n",
			wantScripts:  []string{"x"},
			wantProblems: []string{"indented code block after ## Checks"},
		},
		// HTML blocks that open on a list marker line and inline raw HTML.
		row{
			name:         "a comment on a marker line ends with its item",
			text:         "## Checks\n- [ ] a\n  - <!-- x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name: "a comment on a nested marker line hides the lines until its end marker",
			text: "## Checks\n- [ ] a\n  - <!-- x\n    `make vet`\n    -->\n",
		},
		row{
			name:         "a comment on an ordered marker line ends at the next item",
			text:         "## Checks\n1. <!-- x\n   `make vet`\n2. [ ] b `make lint`\n",
			wantSpans:    []string{"make lint"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment on a marker line in another section ends before the heading",
			text:         "## Other\n- <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:         "a comment on a marker line ends before a fence at the margin",
			text:         "## Checks\n- <!-- x\n```sh\nmake lint\n```\n",
			wantScripts:  []string{"make lint"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name: "inline html after a checkbox hides its code span",
			text: "## Checks\n- [ ] a <!-- `make vet` -->\n",
		},
		row{
			name: "inline html across lines after a checkbox hides its code span",
			text: "## Checks\n- [ ] <!-- x\n  `make vet`\n  -->\n",
		},
		row{
			name: "a type 6 html block without blank lines holds no checks",
			text: "## Checks\n<div>\n- [ ] a `x`\n```sh\nmake vet\n```\n</div>\n",
		},
		row{
			name:      "a type 6 html block with blank lines lets an item through",
			text:      "## Checks\n<div>\n\n- [ ] a `x`\n\n</div>\n",
			wantSpans: []string{"x"},
		},
		// Fenced code blocks inside list items end with the item.
		row{
			name:         "a fence in an item ends with the item",
			text:         "## Checks\n- [ ] a\n  ```sh\n  make vet\nb\n```\n",
			wantScripts:  []string{"make vet"},
			wantProblems: []string{"unclosed code block after ## Checks", "unclosed code block after ## Checks"},
		},
		row{
			name:         "a text fence in an item is unclosed when its item ends",
			text:         "## Checks\n- a\n    ```text\n## Next\n```sh\nx\n```\n",
			wantProblems: []string{"unclosed code block after ## Checks"},
		},
		row{
			name:        "a fence in an item of another section ends before the guarded heading",
			text:        "## Other\n- a\n  ```text\n## Checks\n```sh\nx\n```\n",
			wantScripts: []string{"x"},
		},
		row{
			name:        "a closed fence in an item",
			text:        "## Checks\n- [ ] a\n  ```sh\n  make vet\n  ```\n",
			wantScripts: []string{"make vet"},
		},
		row{
			name:        "a closed fence in an item after a gap",
			text:        "## Checks\n- [ ] a\n\n    ```sh\n    make vet\n    ```\n",
			wantScripts: []string{"make vet"},
		},
		row{
			name:        "a text fence in an item of a subsection ends before the next guarded heading",
			text:        "## Checks\n### S\n- a\n    ```text\n## Checks\n```sh\nx\n```\n",
			wantScripts: []string{"x"},
		},
		row{
			name:         "an unlabeled fence in an item of a subsection ends before the next guarded heading",
			text:         "## Checks\n###\n*\n    ```\n## Checks\n```sh",
			wantScripts:  []string{""},
			wantProblems: []string{"unclosed code block after ## Checks"},
		},
		// Checklist items require a paragraph first block and skip image alternative text.
		row{
			name: "a checkbox above a setext underline is heading text",
			text: "## Checks\n- [ ] a\n  ---\n\n  later `x`\n",
		},
		row{
			name: "a checkbox above an equals underline is heading text",
			text: "## Checks\n- [x] a\n  ===\n  `make vet`\n",
		},
		row{
			name: "an ordered checkbox above a setext underline is heading text",
			text: "## Checks\n1. [ ] a\n   ---\n   `make vet`\n",
		},
		row{
			name: "an empty checkbox above a setext underline is heading text",
			text: "## Checks\n- [ ]\n  ---\n  `make vet`\n",
		},
		row{
			name:      "a thematic break after a blank line keeps the checklist item",
			text:      "## Checks\n- [ ] a\n\n  ---\n  `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name: "a code span in image text is not read",
			text: "## Checks\n- [ ] ![`make vet`](x.png)\n",
		},
		row{
			name:      "an image beside a code span keeps only the span",
			text:      "## Checks\n- [ ] a ![`no`](x.png) `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "an image paragraph in an item keeps the later span",
			text:      "## Checks\n- [ ] a\n\n  ![`no`](x.png)\n  `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a code span in link text is read",
			text:      "## Checks\n- [ ] [`make vet`](x)\n",
			wantSpans: []string{"make vet"},
		},
		// Unclosed HTML comment blocks are refused.
		row{
			name:         "a comment that never closes inside an item is refused",
			text:         "## Checks\n- [ ] a\n  - <!-- x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment that never closes in a block quote is refused",
			text:         "## Checks\n> <!-- x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment that never closes before the section is refused",
			text:         "## Other\n- <!-- x\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:      "a comment that never closes after the section hides nothing guarded",
			text:      "## Checks\n- [ ] a `make vet`\n## Other\n<!-- x\n",
			wantSpans: []string{"make vet"},
		},
		// Paragraph text --> is escaped on the page and ends no comment.
		row{
			name:         "a comment followed by --> in paragraph text is refused",
			text:         "## Checks\n- <!-- x\n\ntext -->\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:      "an empty comment is closed",
			text:      "## Checks\n<!-->\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment of one dash is closed",
			text:      "## Checks\n<!--->\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment closed on a later line inside an item is closed",
			text:      "## Checks\n- [ ] a\n  <!-- x\n  -->\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "an unclosed comment inside a paragraph is text",
			text:      "## Checks\n- [ ] a <!-- x\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		// Raw HTML that leaves a comment open is refused, whatever its block type.
		row{
			name:         "a comment reopened after its end on the opener line is refused",
			text:         "## Checks\n- [ ] a\n  <!-- a --> <!-- b\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment reopened on the closing line is refused",
			text:         "## Checks\n- [ ] a\n  <!-- a\n  --> <!-- b\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open in a div block is refused",
			text:         "## Checks\n<div>\n<!-- x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open after a processing instruction block is refused",
			text:         "## Checks\n- [ ] a\n  <? y ?> <!-- x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open after a declaration block is refused",
			text:         "## Checks\n<!X y> <!-- x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open after a cdata block is refused",
			text:         "## Checks\n<![CDATA[ y ]]> <!-- x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open on the closing line of a script block is refused",
			text:         "## Checks\n<script>\n</script> <!-- x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:      "a comment left open on the closing line of a pre block is refused with the pre block",
			text:      "## Checks\n<pre>\n</pre> <!-- x\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
			wantProblems: []string{
				"unclosed HTML comment after ## Checks; end it with -->",
				"HTML pre block after ## Checks; use a fenced sh or bash block",
			},
		},
		row{
			name:         "a comment left open in a tag block is refused",
			text:         "## Checks\n<span>\n<!-- x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open in a div block in a block quote is refused",
			text:         "## Checks\n> <div>\n> <!-- x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment split by a line break is not closed",
			text:         "## Checks\n<div>\n<!-- a --\n> b\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment reopened before the section is refused",
			text:         "## Other\n- <!-- a --> <!-- b\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open in a div block before the section is refused",
			text:         "## Other\n<div>\n<!-- x\n\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:      "a comment left open in a div block after the section hides nothing guarded",
			text:      "## Checks\n- [ ] b `make vet`\n## Other\n<div>\n<!-- x\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:         "a comment opener in an attribute value is refused",
			text:         "## Checks\n<div title=\"<!--\">\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment opener inside a processing instruction is refused",
			text:         "## Checks\n<? <!-- ?>\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment ended by --!> is refused",
			text:         "## Checks\n<div>\n<!-- a --!>\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		// Conservative refusal: a raw --> in a later HTML block ends the comment
		// on the page, but the block that left it open is still refused.
		row{
			name:         "a comment closed only in a later html block is refused",
			text:         "## Checks\n<div>\n<!-- x\n\n<div>\n-->\n</div>\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:      "a closed comment before text in an item is not refused",
			text:      "## Checks\n- [ ] a\n  <!-- a --> b\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a closed comment in a div block is not refused",
			text:      "## Checks\n<div><!-- a --></div>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "two closed comments on one line of a div block are not refused",
			text:      "## Checks\n<div>\n<!-- a --> <!-- b -->\n</div>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a second opener inside a comment ends with the comment",
			text:      "## Checks\n<div>\n<!-- a <!-- b -->\n</div>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "an empty comment in a div block is closed",
			text:      "## Checks\n<div><!--> x</div>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment of one dash in a div block is closed",
			text:      "## Checks\n<div><!---> x</div>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a second comment closed on the opener line is not refused",
			text:      "## Checks\n- [ ] a\n  <!-- a --> <!-- b -->\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment reopened and closed on the closing line is not refused",
			text:      "## Checks\n- [ ] a\n  <!-- a\n  --> b <!-- c -->\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:         "a comment left open by an inline processing instruction is refused",
			text:         "## Checks\n- [ ] a <? x > <!-- y ?>\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open by an inline cdata section is refused",
			text:         "## Checks\n- [ ] a <![CDATA[ x > <!-- y ]]>\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open by inline html in link text is refused",
			text:         "## Checks\n- [ ] [<? x > <!-- y ?>](u) `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open by inline html in a table cell is refused",
			text:         "## Checks\n| a |\n| - |\n| <? x > <!-- y ?> |\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open in a setext heading in the section is refused",
			text:         "## Checks\nt <? x > <!-- y ?>\n---\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open by inline html before the section is refused",
			text:         "## Other\n- a <? x > <!-- y ?>\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:         "a comment left open in a heading before the section is refused",
			text:         "## Other <? x > <!-- y ?>\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment before ## Checks; end it with -->"},
		},
		row{
			name:         "a comment opener in an inline attribute value is refused",
			text:         "## Checks\n- [ ] a <span title=\"<!--\">s</span> `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML comment after ## Checks; end it with -->"},
		},
		row{
			name:      "a closed inline processing instruction is not refused",
			text:      "## Checks\n- [ ] a <? x ?> `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "inline html in image text of a heading is not refused",
			text:      "## Other ![<? x > <!-- y ?>](a.png)\n## Checks\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "inline html in image text is not refused",
			text:      "## Checks\n- [ ] ![<? x > <!-- y ?>](a.png) `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		// Raw HTML that leaves a tag open is refused: the page reads what
		// follows as part of the tag.
		row{
			name:         "an attribute value left open in a div block is refused",
			text:         "## Checks\n<div title=\"x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a single-quoted attribute value left open is refused",
			text:         "## Checks\n<div title='x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "an unquoted attribute value left open is refused",
			text:         "## Checks\n<div title=x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "an unfinished tag name is refused",
			text:         "## Checks\n<div\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open after an attribute name is refused",
			text:         "## Checks\n<div title\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "an end tag left open is refused",
			text:         "## Checks\n</div title=\"x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open in a tag block is refused",
			text:         "## Checks\n<span>\n<i title=\"x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open in an item is refused",
			text:         "## Checks\n- [ ] a\n  <div title=\"x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open in a block quote is refused",
			text:         "## Checks\n> <div title=\"x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open after a closed comment on its line is refused",
			text:         "## Checks\n- [ ] a\n  <!-- a --> <i title=\"x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open after a processing instruction block is refused",
			text:         "## Checks\n<? y ?> <i title=\"x\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:      "a tag left open on the closing line of a pre block is refused with the pre block",
			text:      "## Checks\n<pre>\n</pre> <i title=\"x\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
			wantProblems: []string{
				"unclosed HTML tag after ## Checks; close any open quote and end it with >",
				"HTML pre block after ## Checks; use a fenced sh or bash block",
			},
		},
		row{
			name:         "a tag left open after a comment ended by --!> is refused",
			text:         "## Checks\n<div>\n<!-- a --!> <i title=\"x -->\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open after an empty comment is refused",
			text:         "## Checks\n<div><!--> <i title=\"x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a quoted > does not end a tag left open",
			text:         "## Checks\n<div title=\"a > b\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a quoted value after a line break is read",
			text:         "## Checks\n<div title=\n\"a >\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		// GitHub's tag filter shows a textarea opener as text, so the tag after
		// it is read as a tag.
		row{
			name:         "a tag left open after a textarea opener is refused",
			text:         "## Checks\n<textarea>\n<i title=\"x\n</textarea>\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		// A self-closed textarea opener still starts raw text in a tokenizer.
		row{
			name:         "a tag left open after a self-closed textarea opener is refused",
			text:         "## Checks\n<div><textarea/><i title=\"x\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:      "a comment opener in an attribute value left open is refused twice",
			text:      "## Checks\n<div title=\"<!--\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
			wantProblems: []string{
				"unclosed HTML comment after ## Checks; end it with -->",
				"unclosed HTML tag after ## Checks; close any open quote and end it with >",
			},
		},
		row{
			name:         "a tag left open before the section is refused",
			text:         "## Other\n<div title=\"x\n\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag before ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "two tags left open before the section are refused once",
			text:         "## Other\n<div title=\"x\n\n<div title=\"y\n\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag before ## Checks; close any open quote and end it with >"},
		},
		row{
			name:      "a comment and a tag left open before the section are both refused",
			text:      "## Other\n- <!-- a --> <!-- b\n- <? x > <i title=\"y ?>\n## Checks\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
			wantProblems: []string{
				"unclosed HTML comment before ## Checks; end it with -->",
				"unclosed HTML tag before ## Checks; close any open quote and end it with >",
			},
		},
		row{
			name:      "a tag left open after the section hides nothing guarded",
			text:      "## Checks\n- [ ] b `make vet`\n## Other\n<div title=\"x\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a closed tag with a quoted > is not refused",
			text:      "## Checks\n<div title=\"a > b\">\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "an attribute value closed on a later line is not refused",
			text:      "## Checks\n<div title=\"a\nb\">\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a tag inside a comment is not refused",
			text:      "## Checks\n<div>\n<!-- a > <i title=\"x -->\n</div>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a comment that starts with !> is not ended by it",
			text:      "## Checks\n<div>\n<!--!> <i title=\"x -->\n</div>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a tag inside a processing instruction block is not refused",
			text:      "## Checks\n<? <i title=\"x ?>\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "a less-than sign in text is not refused",
			text:      "## Checks\n<div>\na < b\n</div>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "an equals sign before an attribute name opens no value",
			text:      "## Checks\n<div =\"x>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "an unquoted attribute value ended by > is not refused",
			text:      "## Checks\n<div title=x>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "attribute values without spaces between them are not refused",
			text:      "## Checks\n<div a=\"1\"b='2'/>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "an empty end tag and a bogus comment are not refused",
			text:      "## Checks\n<div>\n</>\n<!x>\n</div>\n\n- [ ] b `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:         "a tag left open by an inline processing instruction is refused",
			text:         "## Checks\n- [ ] a <? x > <i title=\"y ?>\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open by an inline cdata section is refused",
			text:         "## Checks\n- [ ] a <![CDATA[ x > <i title=\"y ]]>\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open by an inline comment ended by --!> is refused",
			text:         "## Checks\n- [ ] a <!-- x --!> <i title=\"y -->\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open by inline html in link text is refused",
			text:         "## Checks\n- [ ] [<? x > <i title=\"y ?>](u) `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open by inline html in a table cell is refused",
			text:         "## Checks\n| a |\n| - |\n| <? x > <i title=\"y ?> |\n\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open in a setext heading in the section is refused",
			text:         "## Checks\nt <? x > <i title=\"y ?>\n---\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag after ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open by inline html before the section is refused",
			text:         "## Other\n- a <? x > <i title=\"y ?>\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag before ## Checks; close any open quote and end it with >"},
		},
		row{
			name:         "a tag left open in a heading before the section is refused",
			text:         "## Other <? x > <i title=\"y ?>\n## Checks\n- [ ] b `make vet`\n",
			wantSpans:    []string{"make vet"},
			wantProblems: []string{"unclosed HTML tag before ## Checks; close any open quote and end it with >"},
		},
		row{
			name:      "a closed inline tag is not refused",
			text:      "## Checks\n- [ ] a <span title=\"x\">s</span> `make vet`\n",
			wantSpans: []string{"make vet"},
		},
		row{
			name:      "an inline tag without its closing quote is text",
			text:      "## Checks\n- [ ] a <span title=\"x `make vet`\n",
			wantSpans: []string{"make vet"},
		},
	)
	for _, opener := range []string{"<!-- x", "<? x", "<!X x", "<![CDATA[ x", "<script>", "<style>", "<textarea>", "<pre>"} {
		var probs []string
		switch opener {
		case "<pre>":
			probs = []string{"HTML pre block after ## Checks"}
		case "<!-- x":
			probs = []string{"unclosed HTML comment after ## Checks; end it with -->"}
		}
		tests = append(tests,
			row{
				name:         fmt.Sprintf("opener %s on a nested marker line hides the next line", opener),
				text:         "## Checks\n- [ ] a\n  - " + opener + "\n    `make vet`\n",
				wantProblems: probs,
			},
			row{
				name:         fmt.Sprintf("opener %s on a marker nested in a plain item hides the next line", opener),
				text:         "## Checks\n- [ ] a\n  - b\n    - " + opener + "\n      `make vet`\n",
				wantProblems: probs,
			},
			row{
				name:         fmt.Sprintf("opener %s on an ordered marker hides the next line", opener),
				text:         "## Checks\n- [ ] a\n  1. " + opener + "\n     `make vet`\n",
				wantProblems: probs,
			},
		)
	}
	for _, tc := range lazyMarkerAfterParagraphCases() {
		tests = append(tests, row{
			name:         tc.name,
			text:         tc.text,
			wantScripts:  tc.section.scripts,
			wantSpans:    tc.section.spans,
			wantProblems: tc.section.problems,
		})
	}
	// Each marker and the column its item content starts at. A marker followed
	// by five or more spaces starts its item with an indented code block.
	for _, m := range []struct {
		marker   string
		content  int
		indented bool
	}{
		{"- ", 2, false}, {"* ", 2, false}, {"+ ", 2, false}, {"-   ", 4, false}, {"-\t", 4, false}, {"1. ", 3, false}, {"1)  ", 4, false}, {"10) ", 4, false}, {"-      ", 2, true},
	} {
		var indented []string
		if m.indented {
			indented = []string{"indented code block after ## Checks"}
		}
		for _, opener := range []string{"<!-- x", "<? x", "<!X x", "<![CDATA[ x", "<script>", "<style>", "<textarea>"} {
			afterProblems := indented
			var beforeProblems []string
			if opener == "<!-- x" {
				afterProblems = append(append([]string(nil), indented...), "unclosed HTML comment after ## Checks; end it with -->")
				beforeProblems = []string{"unclosed HTML comment before ## Checks; end it with -->"}
			}
			for indent := 0; indent < m.content && indent < 4; indent++ {
				pad := strings.Repeat(" ", indent)
				tests = append(tests,
					row{
						name:         fmt.Sprintf("opener %s in a %q item ends at an item at %d", opener, m.marker, indent),
						text:         "## Checks\n" + m.marker + "[ ] a\n" + strings.Repeat(" ", m.content) + opener + "\n\n" + pad + "- [ ] b `make vet`\n",
						wantSpans:    []string{"make vet"},
						wantProblems: afterProblems,
					},
					row{
						name:         fmt.Sprintf("opener %s in a %q item ends at a fence at %d", opener, m.marker, indent),
						text:         "## Checks\n" + m.marker + "[ ] a\n" + strings.Repeat(" ", m.content) + opener + "\n" + pad + "```sh\nmake lint\n" + pad + "```\n",
						wantScripts:  []string{"make lint"},
						wantProblems: afterProblems,
					},
					row{
						name:         fmt.Sprintf("opener %s in a %q item of another section ends at a heading after %d", opener, m.marker, indent),
						text:         "## Other\n" + m.marker + "a\n" + strings.Repeat(" ", m.content) + opener + "\n" + pad + "x\n## Checks\n- [ ] b `make vet`\n",
						wantSpans:    []string{"make vet"},
						wantProblems: beforeProblems,
					},
				)
			}
			tests = append(tests,
				row{
					name:         fmt.Sprintf("opener %s in a %q item hides an item at its content", opener, m.marker),
					text:         "## Checks\n" + m.marker + "[ ] a\n" + strings.Repeat(" ", m.content) + opener + "\n\n" + strings.Repeat(" ", m.content) + "- [ ] b `make vet`\n",
					wantProblems: afterProblems,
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

type lazyMarkerCase struct {
	name    string
	text    string
	section markdownSection
	tree    markdownSection
}

func lazyMarkerAfterParagraphCases() []lazyMarkerCase {
	placements := []struct {
		name   string
		prefix string
	}{
		{"section", "## Checks\n"},
		{"subsection", "## Checks\n### S\n"},
		{"other", "## Other\n"},
	}
	indents := []struct {
		name string
		pad  string
	}{
		{"4sp", "    "},
		{"5sp", "     "},
		{"6sp", "      "},
		{"tab", "\t"},
		{"sp+tab", " \t"},
	}
	markers := []string{
		"- c `x`",
		"* c `x`",
		"+ c `x`",
		"1. c `x`",
		"10) c `x`",
		"- [ ] c `x`",
	}
	followers := []struct {
		name string
		body string
	}{
		{"dash+code", "-\n    d `y`\n"},
		{"eq+code", "=\n    d `y`\n"},
		{"dash+comment+heading", "-\n    <!-- y\n  ## Checks\n  ```sh\n  z\n  ```\n"},
		{"checklist", "- [ ] e `z`\n"},
	}
	indentedProblem := []string{"indented code block after ## Checks"}
	missingProblem := []string{"has no ## Checks heading"}

	cases := make([]lazyMarkerCase, 0, len(placements)*len(indents)*len(markers)*len(followers))
	for _, p := range placements {
		for _, ind := range indents {
			for _, m := range markers {
				for _, f := range followers {
					var sec, tree markdownSection
					switch p.name {
					case "section":
						switch f.name {
						case "dash+code", "eq+code":
							sec.problems, tree.problems = indentedProblem, indentedProblem
						case "dash+comment+heading":
							sec.scripts, tree.scripts = []string{"z"}, []string{"z"}
							sec.problems, tree.problems = indentedProblem, indentedProblem
						case "checklist":
							sec.spans, tree.spans = []string{"z"}, []string{"z"}
						}
					case "subsection":
						switch f.name {
						case "dash+code", "eq+code":
							tree.problems = indentedProblem
						case "dash+comment+heading":
							sec.scripts, tree.scripts = []string{"z"}, []string{"z"}
							tree.problems = indentedProblem
						case "checklist":
							tree.spans = []string{"z"}
						}
					case "other":
						switch f.name {
						case "dash+code", "eq+code", "checklist":
							sec.problems, tree.problems = missingProblem, missingProblem
						case "dash+comment+heading":
							sec.scripts, tree.scripts = []string{"z"}, []string{"z"}
						}
					}
					cases = append(cases, lazyMarkerCase{
						name:    fmt.Sprintf("lazy marker %q at %s in %s before %s", m, ind.name, p.name, f.name),
						text:    p.prefix + "b\n" + ind.pad + m + "\n" + f.body,
						section: sec,
						tree:    tree,
					})
				}
			}
		}
	}
	return cases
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
		text := "## Checks\n### S\n- a\nlazy\n  <!-- x\n## Checks\n```sh\nx\n```\n"
		require.Equal(t, []string{"x"}, readMarkdownTree("doc.md", text, "## Checks").scripts)
		require.Equal(t, []string{"x"}, readMarkdownSection("doc.md", text, "## Checks").scripts)
	})
	t.Run("an HTML block that interrupts a paragraph hides the guarded heading in both readers", func(t *testing.T) {
		for _, text := range []string{
			"## Checks\n### S\n* \n0\n <!A0\n## Checks\n```sh\nx\n```\n",
			"## Checks\n### S\n1. a\n> b\n   <? x\n## Checks\n```sh\nx\n```\n",
		} {
			require.Empty(t, readMarkdownTree("doc.md", text, "## Checks").scripts, "%q", text)
			require.Empty(t, readMarkdownSection("doc.md", text, "## Checks").scripts, "%q", text)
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
	t.Run("a comment on a marker line in a subsection ends with its item in both readers", func(t *testing.T) {
		text := "## Checks\n### S\n- a\n  - <!-- x\n## Checks\n```sh\nx\n```\n"
		tree := readMarkdownTree("doc.md", text, "## Checks")
		flat := readMarkdownSection("doc.md", text, "## Checks")
		require.Equal(t, []string{"x"}, tree.scripts)
		require.Equal(t, []string{"x"}, flat.scripts)
		require.Len(t, tree.problems, 1, "%v", tree.problems)
		require.Contains(t, tree.problems[0], "unclosed HTML comment after ## Checks; end it with -->")
		require.Len(t, flat.problems, 1, "%v", flat.problems)
		require.Contains(t, flat.problems[0], "unclosed HTML comment before ## Checks; end it with -->")
	})
	t.Run("a comment that never closes between two guarded sections is refused once", func(t *testing.T) {
		text := "## Checks\n- [ ] a `make vet`\n## Other\n- <!-- x\n## Checks\n- [ ] b `make lint`\n"
		got := readMarkdownTree("doc.md", text, "## Checks")
		require.Equal(t, []string{"make vet", "make lint"}, got.spans)
		require.Len(t, got.problems, 1, "%v", got.problems)
		require.Contains(t, got.problems[0], "unclosed HTML comment before ## Checks; end it with -->")
		require.Contains(t, got.problems[0], "doc.md")

		withThird := text + "## Other\n## Checks\n- [ ] c `make test`\n"
		gotThird := readMarkdownTree("doc.md", withThird, "## Checks")
		require.Equal(t, []string{"make vet", "make lint", "make test"}, gotThird.spans)
		require.Len(t, gotThird.problems, 1, "%v", gotThird.problems)
		require.Contains(t, gotThird.problems[0], "unclosed HTML comment before ## Checks; end it with -->")
	})
	t.Run("a comment left open in a div block of a subsection is refused in both readers", func(t *testing.T) {
		text := "## Checks\n### S\n<div>\n<!-- x\n\n## Checks\n- [ ] b `make vet`\n"
		flat := readMarkdownSection("doc.md", text, "## Checks")
		tree := readMarkdownTree("doc.md", text, "## Checks")
		require.Equal(t, []string{"make vet"}, flat.spans)
		require.Equal(t, []string{"make vet"}, tree.spans)
		require.Len(t, flat.problems, 1, "%v", flat.problems)
		require.Contains(t, flat.problems[0], "unclosed HTML comment before ## Checks; end it with -->")
		require.Len(t, tree.problems, 1, "%v", tree.problems)
		require.Contains(t, tree.problems[0], "unclosed HTML comment after ## Checks; end it with -->")
	})
	t.Run("a comment left open in a subsection heading is refused in both readers", func(t *testing.T) {
		text := "## Checks\n### S <? x > <!-- y ?>\n## Checks\n- [ ] b `make vet`\n"
		flat := readMarkdownSection("doc.md", text, "## Checks")
		tree := readMarkdownTree("doc.md", text, "## Checks")
		require.Equal(t, []string{"make vet"}, flat.spans)
		require.Equal(t, []string{"make vet"}, tree.spans)
		require.Len(t, flat.problems, 1, "%v", flat.problems)
		require.Contains(t, flat.problems[0], "unclosed HTML comment before ## Checks; end it with -->")
		require.Len(t, tree.problems, 1, "%v", tree.problems)
		require.Contains(t, tree.problems[0], "unclosed HTML comment after ## Checks; end it with -->")
	})
	t.Run("a comment left open in a subsection heading hides only the tree's rest", func(t *testing.T) {
		text := "## Checks\n- [ ] a `make vet`\n### S <? x > <!-- y ?>\n- [ ] b `make lint`\n"
		flat := readMarkdownSection("doc.md", text, "## Checks")
		tree := readMarkdownTree("doc.md", text, "## Checks")
		require.Equal(t, []string{"make vet"}, flat.spans)
		require.Empty(t, flat.problems)
		require.Equal(t, []string{"make vet", "make lint"}, tree.spans)
		require.Len(t, tree.problems, 1, "%v", tree.problems)
		require.Contains(t, tree.problems[0], "unclosed HTML comment after ## Checks; end it with -->")
	})
	t.Run("a tag left open in a div block of a subsection is refused in both readers", func(t *testing.T) {
		text := "## Checks\n### S\n<div title=\"x\n\n## Checks\n- [ ] b `make vet`\n"
		flat := readMarkdownSection("doc.md", text, "## Checks")
		tree := readMarkdownTree("doc.md", text, "## Checks")
		require.Equal(t, []string{"make vet"}, flat.spans)
		require.Equal(t, []string{"make vet"}, tree.spans)
		require.Len(t, flat.problems, 1, "%v", flat.problems)
		require.Contains(t, flat.problems[0], "unclosed HTML tag before ## Checks; close any open quote and end it with >")
		require.Len(t, tree.problems, 1, "%v", tree.problems)
		require.Contains(t, tree.problems[0], "unclosed HTML tag after ## Checks; close any open quote and end it with >")
	})
	t.Run("a tag left open in a subsection heading hides only the tree's rest", func(t *testing.T) {
		text := "## Checks\n- [ ] a `make vet`\n### S <? x > <i title=\"y ?>\n- [ ] b `make lint`\n"
		flat := readMarkdownSection("doc.md", text, "## Checks")
		tree := readMarkdownTree("doc.md", text, "## Checks")
		require.Equal(t, []string{"make vet"}, flat.spans)
		require.Empty(t, flat.problems)
		require.Equal(t, []string{"make vet", "make lint"}, tree.spans)
		require.Len(t, tree.problems, 1, "%v", tree.problems)
		require.Contains(t, tree.problems[0], "unclosed HTML tag after ## Checks; close any open quote and end it with >")
	})
	t.Run("a fence in an item of a subsection ends with the item in both readers", func(t *testing.T) {
		text := "## Checks\n### S\n- a\n    ```text\n## Checks\n```sh\nx\n```\n"
		tree := readMarkdownTree("doc.md", text, "## Checks")
		flat := readMarkdownSection("doc.md", text, "## Checks")
		require.Equal(t, []string{"x"}, tree.scripts)
		require.Equal(t, []string{"x"}, flat.scripts)
		require.Len(t, tree.problems, 1, "%v", tree.problems)
		require.Contains(t, tree.problems[0], "unclosed code block after ## Checks")
		require.Empty(t, flat.problems)

		fuzzInput := "## Checks\n###\n*\n    ```\n## Checks\n```sh"
		tree = readMarkdownTree("doc.md", fuzzInput, "## Checks")
		flat = readMarkdownSection("doc.md", fuzzInput, "## Checks")
		require.Equal(t, []string{""}, flat.scripts)
		require.Len(t, flat.problems, 1, "%v", flat.problems)
		require.Contains(t, flat.problems[0], "unclosed code block after ## Checks")
		require.Equal(t, []string{""}, tree.scripts)
		require.Len(t, tree.problems, 2, "%v", tree.problems)
		require.Contains(t, tree.problems[0], "unclosed code block after ## Checks")
		require.Contains(t, tree.problems[1], "unclosed code block after ## Checks")
		require.GreaterOrEqual(t, len(tree.scripts)+len(tree.problems), len(flat.scripts)+len(flat.problems))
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
	t.Run("an indented marker after a paragraph in a subsection opens no list in either reader", func(t *testing.T) {
		text := parityInputs[4]
		tree := readMarkdownTree("doc.md", text, "## Checks")
		flat := readMarkdownSection("doc.md", text, "## Checks")
		require.Equal(t, []string{"x"}, tree.scripts)
		require.Equal(t, []string{"x"}, flat.scripts)
		require.Len(t, tree.problems, 1, "%v", tree.problems)
		require.Contains(t, tree.problems[0], "indented code block after ## Checks")
		require.Empty(t, flat.problems)
	})
	t.Run("an indented marker after a paragraph is paragraph text in the tree reader", func(t *testing.T) {
		for _, tc := range lazyMarkerAfterParagraphCases() {
			got := readMarkdownTree("doc.md", tc.text, "## Checks")
			require.Equal(t, tc.tree.scripts, got.scripts, "%s", tc.name)
			require.Equal(t, tc.tree.spans, got.spans, "%s", tc.name)
			require.Len(t, got.problems, len(tc.tree.problems), "%s: %v", tc.name, got.problems)
			for i, want := range tc.tree.problems {
				require.Contains(t, got.problems[i], want, "%s", tc.name)
				require.Contains(t, got.problems[i], "doc.md", "%s", tc.name)
			}
		}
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
