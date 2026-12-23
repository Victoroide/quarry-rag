package unit

import (
	"bytes"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"golang.org/x/net/html"
)

const (
	markdownMaxParagraphWords = 100
	markdownMaxListItemWords  = 80
	markdownMaxTableCellChars = 160
	markdownMaxTableColumns   = 4
)

var mermaidCharacterCode = regexp.MustCompile(`#\w+;`)

type markdownShapeIssue struct {
	line    int
	message string
}

func TestMarkdownShape(t *testing.T) {
	tree, root := openTrackedMarkdown(t, "Markdown shape checks")

	for _, source := range tree.sources {
		t.Run(source, func(t *testing.T) {
			if _, err := tree.checkPath(root, source); err != nil {
				t.Fatalf("%s: read Markdown: %v", source, err)
			}
			data, err := root.ReadFile(filepath.FromSlash(source))
			if err != nil {
				t.Fatalf("%s: read Markdown: %v", source, err)
			}
			issues := checkMarkdownShape(data, source == "CHANGELOG.md")
			for _, issue := range issues {
				t.Errorf("%s:%d: %s", source, issue.line, issue.message)
			}
		})
	}
}

func checkMarkdownShape(source []byte, isChangelog bool) []markdownShapeIssue {
	lineStarts := markdownLineStarts(source)

	root := goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser().Parse(text.NewReader(source))
	var issues []markdownShapeIssue
	inReleasedChangelog := false

	for child := root.FirstChild(); child != nil; child = child.NextSibling() {
		if isChangelog {
			if heading, ok := child.(*ast.Heading); ok && heading.Level == 2 {
				title, _ := visibleMarkdownText(heading, source)
				trimmed := strings.TrimSpace(title)
				inReleasedChangelog = !strings.EqualFold(trimmed, "[Unreleased]") && !strings.EqualFold(trimmed, "Unreleased")
			}
		}
		walkMarkdownShape(child, source, lineStarts, inReleasedChangelog, &issues)
	}

	sort.SliceStable(issues, func(i, j int) bool {
		return issues[i].line < issues[j].line
	})
	return issues
}

func walkMarkdownShape(node ast.Node, source []byte, lineStarts []int, releasedOnly bool, issues *[]markdownShapeIssue) {
	switch n := node.(type) {
	case *ast.FencedCodeBlock:
		if string(n.Language(source)) == "mermaid" {
			checkMermaidStatements(n, source, lineStarts, issues)
		}
		return
	case *ast.HTMLBlock, *ast.CodeBlock:
		return
	case *ast.Paragraph:
		checkBlockLineBreaks(n, "paragraph", source, lineStarts, issues)
		if !releasedOnly && !isDirectListItemChild(n) {
			visible, _ := visibleMarkdownText(n, source)
			if words := len(strings.Fields(visible)); words > markdownMaxParagraphWords {
				*issues = append(*issues, markdownShapeIssue{
					line:    markdownNodeLine(n, lineStarts),
					message: fmt.Sprintf("paragraph has %d words (limit %d)", words, markdownMaxParagraphWords),
				})
			}
		}
		return
	case *ast.TextBlock:
		kind := "list item"
		if !isDirectListItemChild(n) {
			kind = "paragraph"
		}
		checkBlockLineBreaks(n, kind, source, lineStarts, issues)
		return
	case *ast.ListItem:
		if !releasedOnly {
			words := listItemOwnWords(n, source)
			if words > markdownMaxListItemWords {
				*issues = append(*issues, markdownShapeIssue{
					line:    markdownNodeLine(n, lineStarts),
					message: fmt.Sprintf("list item has %d words (limit %d)", words, markdownMaxListItemWords),
				})
			}
		}
	case *east.Table:
		if !releasedOnly && len(n.Alignments) > markdownMaxTableColumns {
			*issues = append(*issues, markdownShapeIssue{
				line:    markdownNodeLine(n, lineStarts),
				message: fmt.Sprintf("table has %d columns (limit %d)", len(n.Alignments), markdownMaxTableColumns),
			})
		}
	case *east.TableCell:
		if brLine, brCount := countInlineBR(n, source, lineStarts); brCount > 0 {
			*issues = append(*issues, markdownShapeIssue{
				line:    brLine,
				message: fmt.Sprintf("table cell has %d <br> line break(s) (limit 0)", brCount),
			})
		}
		if !releasedOnly {
			visible, hasImage := visibleMarkdownText(n, source)
			trimmed := strings.TrimSpace(visible)
			chars := utf8.RuneCountInString(trimmed)
			if chars == 0 && !hasImage {
				*issues = append(*issues, markdownShapeIssue{
					line:    markdownNodeLine(n, lineStarts),
					message: "table cell is empty (limit non-empty; measured 0 visible characters)",
				})
			} else if chars > markdownMaxTableCellChars {
				*issues = append(*issues, markdownShapeIssue{
					line:    markdownNodeLine(n, lineStarts),
					message: fmt.Sprintf("table cell has %d visible characters (limit %d)", chars, markdownMaxTableCellChars),
				})
			}
		}
		return
	}

	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		walkMarkdownShape(child, source, lineStarts, releasedOnly, issues)
	}
}

// checkMermaidStatements refuses a semicolon in the text of a diagram. Mermaid ends
// a statement there, and the diagram is not shown. A character code such as "#59;"
// is allowed.
func checkMermaidStatements(block *ast.FencedCodeBlock, source []byte, lineStarts []int, issues *[]markdownShapeIssue) {
	for i := range block.Lines().Len() {
		segment := block.Lines().At(i)
		if bytes.Contains(mermaidCharacterCode.ReplaceAll(segment.Value(source), nil), []byte(";")) {
			*issues = append(*issues, markdownShapeIssue{
				line:    sort.SearchInts(lineStarts, segment.Start+1),
				message: "Mermaid diagram has a semicolon, which ends a statement (write two sentences or #59;)",
			})
		}
	}
}

func isDirectListItemChild(node ast.Node) bool {
	if node == nil || node.Parent() == nil {
		return false
	}
	_, ok := node.Parent().(*ast.ListItem)
	return ok
}

func listItemOwnWords(item *ast.ListItem, source []byte) int {
	var total int
	for child := item.FirstChild(); child != nil; child = child.NextSibling() {
		switch c := child.(type) {
		case *ast.List, *ast.CodeBlock, *ast.FencedCodeBlock, *ast.HTMLBlock, *east.Table:
			continue
		case *ast.Paragraph, *ast.TextBlock:
			visible, _ := visibleMarkdownText(c, source)
			total += len(strings.Fields(visible))
		default:
			total += nonNestedListWords(c, source)
		}
	}
	return total
}

func nonNestedListWords(node ast.Node, source []byte) int {
	switch node.(type) {
	case *ast.List, *ast.CodeBlock, *ast.FencedCodeBlock, *ast.HTMLBlock, *east.Table:
		return 0
	case *ast.Paragraph, *ast.TextBlock:
		visible, _ := visibleMarkdownText(node, source)
		return len(strings.Fields(visible))
	}
	total := 0
	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		total += nonNestedListWords(child, source)
	}
	return total
}

func checkBlockLineBreaks(node ast.Node, kind string, source []byte, lineStarts []int, issues *[]markdownShapeIssue) {
	lines := node.Lines()
	lineCount := 0
	if lines != nil {
		lineCount = lines.Len()
	}

	if lineCount > 1 {
		breakKind := classifyLineBreaks(node, source)
		if breakKind != "newline" || !isImageOnlyBlock(node, source) {
			*issues = append(*issues, markdownShapeIssue{
				line:    markdownNodeLine(node, lineStarts),
				message: fmt.Sprintf("%s has %d lines (limit 1, line break: %s)", kind, lineCount, breakKind),
			})
		}
	} else if lineCount == 1 {
		seg := lines.At(0)
		rawLine := rawSourceLine(source, seg.Start, lineStarts)
		if hasTrailingDoubleSpace(rawLine) {
			*issues = append(*issues, markdownShapeIssue{
				line:    markdownNodeLine(node, lineStarts),
				message: fmt.Sprintf("%s ends with trailing double space (limit 0 line breaks)", kind),
			})
		}
	}

	if brLine, brCount := countInlineBR(node, source, lineStarts); brCount > 0 {
		*issues = append(*issues, markdownShapeIssue{
			line:    brLine,
			message: fmt.Sprintf("%s has %d <br> line break(s) (limit 0)", kind, brCount),
		})
	}
}

func classifyLineBreaks(node ast.Node, source []byte) string {
	lines := node.Lines()
	hasTrailingSpaces := false
	hasTrailingBackslash := false
	for i := range lines.Len() - 1 {
		seg := lines.At(i)
		line := trimLineEnding(seg.Value(source))
		if hasTrailingDoubleSpace(line) {
			hasTrailingSpaces = true
		}
		if hasTrailingBackslashBreak(line) {
			hasTrailingBackslash = true
		}
	}
	switch {
	case hasTrailingSpaces && hasTrailingBackslash:
		return "trailing spaces and trailing backslash"
	case hasTrailingSpaces:
		return "trailing spaces"
	case hasTrailingBackslash:
		return "trailing backslash"
	default:
		return "newline"
	}
}

func trimLineEnding(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte{'\n'})
	return bytes.TrimSuffix(line, []byte{'\r'})
}

func hasTrailingDoubleSpace(line []byte) bool {
	return bytes.HasSuffix(line, []byte("  "))
}

func hasTrailingBackslashBreak(line []byte) bool {
	count := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		count++
	}
	return count%2 == 1
}

func rawSourceLine(source []byte, pos int, lineStarts []int) []byte {
	idx := sort.SearchInts(lineStarts, pos+1) - 1
	if idx < 0 {
		idx = 0
	}
	start := lineStarts[idx]
	end := len(source)
	if idx+1 < len(lineStarts) {
		end = lineStarts[idx+1]
	}
	return trimLineEnding(source[start:end])
}

// isImageOnlyBlock reports whether a block's non-whitespace content consists
// solely of images or links that wrap only images (such as README badge lines).
func isImageOnlyBlock(node ast.Node, source []byte) bool {
	hasImage := false
	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		switch c := child.(type) {
		case *ast.Image:
			hasImage = true
		case *ast.Link:
			if !isImageOnlyLink(c, source) {
				return false
			}
			hasImage = true
		case *ast.Text:
			if strings.TrimSpace(string(c.Value(source))) != "" {
				return false
			}
		default:
			return false
		}
	}
	return hasImage
}

func isImageOnlyLink(link *ast.Link, source []byte) bool {
	hasImage := false
	for child := link.FirstChild(); child != nil; child = child.NextSibling() {
		switch c := child.(type) {
		case *ast.Image:
			hasImage = true
		case *ast.Text:
			if strings.TrimSpace(string(c.Value(source))) != "" {
				return false
			}
		default:
			return false
		}
	}
	return hasImage
}

func countInlineBR(node ast.Node, source []byte, lineStarts []int) (firstLine, count int) {
	_ = ast.Walk(node, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		if _, isImage := n.(*ast.Image); isImage {
			return ast.WalkSkipChildren, nil
		}
		rawHTML, ok := n.(*ast.RawHTML)
		if !ok {
			return ast.WalkContinue, nil
		}
		segments := rawHTML.Segments.Sliced(0, rawHTML.Segments.Len())
		var raw []byte
		ends := make([]int, len(segments))
		for i, seg := range segments {
			raw = append(raw, seg.Value(source)...)
			ends[i] = len(raw)
		}
		tokens := html.NewTokenizer(bytes.NewReader(raw))
		offset := 0
		for kind := tokens.Next(); kind != html.ErrorToken; kind = tokens.Next() {
			start := offset
			offset += len(tokens.Raw())
			if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
				continue
			}
			if tokens.Token().Data == "br" {
				count++
				if firstLine == 0 {
					firstLine = markdownSegmentLine(segments, ends, lineStarts, start)
				}
			}
		}
		return ast.WalkContinue, nil
	})
	return firstLine, count
}

// visibleMarkdownText returns the visible text of node: link targets, raw HTML,
// and image alt text are omitted, formatting markers are stripped, and code
// spans contribute their text without backtick delimiters.
func visibleMarkdownText(node ast.Node, source []byte) (string, bool) {
	var b strings.Builder
	hasImage := false
	_ = ast.Walk(node, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Image:
			hasImage = true
			return ast.WalkSkipChildren, nil
		case *ast.RawHTML, *ast.HTMLBlock, *ast.CodeBlock, *ast.FencedCodeBlock:
			return ast.WalkSkipChildren, nil
		case *ast.Text:
			value := n.Value(source)
			if _, code := n.Parent().(*ast.CodeSpan); code && bytes.HasSuffix(value, []byte{'\n'}) {
				b.Write(bytes.TrimSuffix(bytes.TrimSuffix(value, []byte{'\n'}), []byte{'\r'}))
				b.WriteByte(' ')
			} else if code || n.IsRaw() {
				b.Write(value)
			} else {
				b.WriteString(unescapeMarkdown(value))
			}
			if n.SoftLineBreak() || n.HardLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.String:
			b.Write(n.Value)
		case *ast.AutoLink:
			b.Write(n.Label(source))
		}
		return ast.WalkContinue, nil
	})
	return b.String(), hasImage
}

func markdownLineStarts(source []byte) []int {
	starts := []int{0}
	for offset, b := range source {
		if b == '\n' {
			starts = append(starts, offset+1)
		}
	}
	return starts
}

func markdownNodeLine(node ast.Node, lineStarts []int) int {
	for cur := node; cur != nil; cur = cur.Parent() {
		if cur.Type() == ast.TypeBlock {
			if lines := cur.Lines(); lines != nil && lines.Len() > 0 {
				return sort.SearchInts(lineStarts, lines.At(0).Start+1)
			}
		}
		if pos := cur.Pos(); pos >= 0 {
			return sort.SearchInts(lineStarts, pos+1)
		}
		if first := cur.FirstChild(); first != nil {
			if first.Type() == ast.TypeBlock {
				if lines := first.Lines(); lines != nil && lines.Len() > 0 {
					return sort.SearchInts(lineStarts, lines.At(0).Start+1)
				}
			}
			if t, ok := first.(*ast.Text); ok {
				return sort.SearchInts(lineStarts, t.Segment.Start+1)
			}
			if pos := first.Pos(); pos >= 0 {
				return sort.SearchInts(lineStarts, pos+1)
			}
		}
	}
	return 1
}

func repeatWords(n int) string {
	words := make([]string, n)
	for i := range n {
		words[i] = "word"
	}
	return strings.Join(words, " ")
}

func TestCheckMarkdownShape(t *testing.T) {
	t.Run("paragraph word limit at and above", func(t *testing.T) {
		atLimit := repeatWords(97) + " [two words](docs/very-long-target-path-that-is-not-counted.md#anchor) `code`.\n"
		require.Empty(t, checkMarkdownShape([]byte(atLimit), false))

		aboveLimit := repeatWords(98) + " [two words](docs/api.md) `code`.\n"
		issues := checkMarkdownShape([]byte(aboveLimit), false)
		require.Len(t, issues, 1)
		require.Equal(t, 1, issues[0].line)
		require.Contains(t, issues[0].message, "101 words")
		require.Contains(t, issues[0].message, "limit 100")
	})

	t.Run("code span counts by its words", func(t *testing.T) {
		doc := repeatWords(98) + " `one two three`.\n"
		issues := checkMarkdownShape([]byte(doc), false)
		require.Len(t, issues, 1)
		require.Contains(t, issues[0].message, "101 words")
	})

	t.Run("list item word limit at and above", func(t *testing.T) {
		atLimit := "- " + repeatWords(80) + "\n"
		require.Empty(t, checkMarkdownShape([]byte(atLimit), false))

		aboveLimit := "- " + repeatWords(81) + "\n"
		issues := checkMarkdownShape([]byte(aboveLimit), false)
		require.Len(t, issues, 1)
		require.Equal(t, 1, issues[0].line)
		require.Contains(t, issues[0].message, "81 words")
		require.Contains(t, issues[0].message, "limit 80")
	})

	t.Run("nested list and code block do not count toward parent list item", func(t *testing.T) {
		doc := "- " + repeatWords(50) + "\n  - " + repeatWords(50) + "\n\n  ```text\n  " + repeatWords(120) + "\n  ```\n"
		require.Empty(t, checkMarkdownShape([]byte(doc), false))
	})

	t.Run("semicolon in a mermaid diagram", func(t *testing.T) {
		doc := "Text.\n\n```mermaid\nsequenceDiagram\n    A->>B: One#59; two\n    Note over A: One; two\n```\n"
		issues := checkMarkdownShape([]byte(doc), false)
		require.Len(t, issues, 1)
		require.Equal(t, 6, issues[0].line)
		require.Contains(t, issues[0].message, "semicolon")
		require.Empty(t, checkMarkdownShape([]byte("```sh\na; b\n```\n"), false))
	})

	t.Run("table cell character limit at and above", func(t *testing.T) {
		// Formatted visible text is exactly 160 runes; raw source is longer because of link URL and backticks.
		cellAtLimit := "[ab](docs/long-target.md#section) `" + strings.Repeat("x", 157) + "`"
		docAtLimit := "| Key | Value |\n| --- | --- |\n| k | " + cellAtLimit + " |\n"
		require.Empty(t, checkMarkdownShape([]byte(docAtLimit), false))

		cellAboveLimit := "[ab](docs/long-target.md#section) `" + strings.Repeat("x", 158) + "`"
		docAboveLimit := "| Key | Value |\n| --- | --- |\n| k | " + cellAboveLimit + " |\n"
		issues := checkMarkdownShape([]byte(docAboveLimit), false)
		require.Len(t, issues, 1)
		require.Equal(t, 3, issues[0].line)
		require.Contains(t, issues[0].message, "161 visible characters")
		require.Contains(t, issues[0].message, "limit 160")
	})

	t.Run("table column limit at and above", func(t *testing.T) {
		fourCols := "| A | B | C | D |\n| --- | --- | --- | --- |\n| 1 | 2 | 3 | 4 |\n"
		require.Empty(t, checkMarkdownShape([]byte(fourCols), false))

		fiveCols := "| A | B | C | D | E |\n| --- | --- | --- | --- | --- |\n| 1 | 2 | 3 | 4 | 5 |\n"
		issues := checkMarkdownShape([]byte(fiveCols), false)
		require.Len(t, issues, 1)
		require.Equal(t, 1, issues[0].line)
		require.Contains(t, issues[0].message, "5 columns")
		require.Contains(t, issues[0].message, "limit 4")
	})

	t.Run("empty table cell", func(t *testing.T) {
		doc := "| Key | Value |\n| --- | --- |\n| k |   |\n"
		issues := checkMarkdownShape([]byte(doc), false)
		require.Len(t, issues, 1)
		require.Equal(t, 3, issues[0].line)
		require.Contains(t, issues[0].message, "empty")

		shortRow := "| Key | Value |\n| --- | --- |\n| k |\n"
		issues = checkMarkdownShape([]byte(shortRow), false)
		require.Len(t, issues, 1)
		require.Equal(t, 3, issues[0].line)
		require.Contains(t, issues[0].message, "empty")

		noneDoc := "| Key | Value |\n| --- | --- |\n| k | none |\n"
		require.Empty(t, checkMarkdownShape([]byte(noneDoc), false))
	})

	t.Run("line breaks by kind", func(t *testing.T) {
		cases := []struct {
			name string
			doc  string
			want string
		}{
			{
				name: "newline in paragraph",
				doc:  "First line\nsecond line.\n",
				want: "newline",
			},
			{
				name: "newline in list item",
				doc:  "- First line\n  second line.\n",
				want: "newline",
			},
			{
				name: "two trailing spaces",
				doc:  "First line  \nsecond line.\n",
				want: "trailing spaces",
			},
			{
				name: "two trailing spaces at end of single line",
				doc:  "Single line.  \n",
				want: "trailing double space",
			},
			{
				name: "trailing backslash",
				doc:  "First line\\\nsecond line.\n",
				want: "trailing backslash",
			},
			{
				name: "br in paragraph",
				doc:  "First line.<br>Second line.\n",
				want: "<br>",
			},
			{
				name: "br in list item",
				doc:  "- First line.<br/>Second line.\n",
				want: "<br>",
			},
			{
				name: "br in table cell",
				doc:  "| Key | Value |\n| --- | --- |\n| k | first<BR />second |\n",
				want: "<br>",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				issues := checkMarkdownShape([]byte(tc.doc), false)
				require.Len(t, issues, 1)
				require.Contains(t, issues[0].message, tc.want)
			})
		}

		// Literal <br> inside a code span is not an HTML break.
		require.Empty(t, checkMarkdownShape([]byte("Use `<br>` in code.\n"), false))
	})

	t.Run("html blocks fenced code and images", func(t *testing.T) {
		doc := strings.Join([]string{
			"<picture>",
			"  <img alt=\"" + repeatWords(120) + "\" src=\"diagram.svg\">",
			"</picture>",
			"",
			"```text",
			repeatWords(120),
			"line two",
			"```",
			"",
			"[![A](a.svg)](a.md)",
			"[![B](b.svg)](b.md)",
			"",
			"See ![" + repeatWords(120) + "](diagram.svg) in context.",
			"",
			"First line",
			"second line.",
		}, "\n") + "\n"
		issues := checkMarkdownShape([]byte(doc), false)
		require.Len(t, issues, 1)
		require.Equal(t, 15, issues[0].line)
		require.Contains(t, issues[0].message, "newline")

		// A leading thematic break does not hide the text after it.
		thematic := "---\n\nFirst line\nsecond line.\n\n---\n"
		issues = checkMarkdownShape([]byte(thematic), false)
		require.Len(t, issues, 1)
		require.Equal(t, 3, issues[0].line)

		// Hard breaks inside an image-only paragraph are still rejected.
		hardBadge := "[![A](a.svg)](a.md)  \n[![B](b.svg)](b.md)\n"
		issues = checkMarkdownShape([]byte(hardBadge), false)
		require.Len(t, issues, 1)
		require.Contains(t, issues[0].message, "trailing spaces")

		// Prose alongside an image still forbids soft line breaks.
		proseImage := "See ![A](a.svg)\nnext line.\n"
		issues = checkMarkdownShape([]byte(proseImage), false)
		require.Len(t, issues, 1)
		require.Contains(t, issues[0].message, "newline")
	})

	t.Run("containers and loose items", func(t *testing.T) {
		quote := "> First line\n> second line.\n"
		issues := checkMarkdownShape([]byte(quote), false)
		require.Len(t, issues, 1)
		require.Contains(t, issues[0].message, "newline")

		longQuote := "> " + repeatWords(101) + "\n"
		issues = checkMarkdownShape([]byte(longQuote), false)
		require.Len(t, issues, 1)
		require.Contains(t, issues[0].message, "101 words")

		// Paragraphs of one loose item add up; the nested item counts on its own.
		loose := "- " + repeatWords(50) + "\n\n  " + repeatWords(31) + "\n\n  - " + repeatWords(80) + "\n"
		issues = checkMarkdownShape([]byte(loose), false)
		require.Len(t, issues, 1)
		require.Equal(t, 1, issues[0].line)
		require.Contains(t, issues[0].message, "81 words")

		nested := "- short\n  - " + repeatWords(81) + "\n"
		issues = checkMarkdownShape([]byte(nested), false)
		require.Len(t, issues, 1)
		require.Equal(t, 2, issues[0].line)

		inList := "- item\n\n  | A | B | C | D | E |\n  | - | - | - | - | - |\n  | 1 | 2 | 3 | 4 | 5 |\n"
		issues = checkMarkdownShape([]byte(inList), false)
		require.Len(t, issues, 1)
		require.Equal(t, 3, issues[0].line)
		require.Contains(t, issues[0].message, "5 columns")
	})

	t.Run("carriage returns and multibyte text", func(t *testing.T) {
		issues := checkMarkdownShape([]byte("First line\r\nsecond line.\r\n"), false)
		require.Len(t, issues, 1)
		require.Contains(t, issues[0].message, "newline")
		require.Empty(t, checkMarkdownShape([]byte("Single line.\r\n"), false))

		atLimit := "| Key | Value |\n| --- | --- |\n| k | " + strings.Repeat("é", 160) + " |\n"
		require.Empty(t, checkMarkdownShape([]byte(atLimit), false))
		aboveLimit := "| Key | Value |\n| --- | --- |\n| k | " + strings.Repeat("é", 161) + " |\n"
		issues = checkMarkdownShape([]byte(aboveLimit), false)
		require.Len(t, issues, 1)
		require.Contains(t, issues[0].message, "161 visible characters")
	})

	t.Run("changelog heading forms and released line breaks", func(t *testing.T) {
		// A reference definition turns the heading into a link; it is still Unreleased.
		linked := "## [Unreleased]\n\n- " + repeatWords(81) + "\n\n[Unreleased]: changelog.md\n"
		issues := checkMarkdownShape([]byte(linked), true)
		require.Len(t, issues, 1)
		require.Contains(t, issues[0].message, "81 words")

		released := "## [0.1.0] - 2026-01-01\n\n- First<br>second.\n\n| A | B |\n| - | - |\n| a<br>b | c |\n"
		issues = checkMarkdownShape([]byte(released), true)
		require.Len(t, issues, 2)
		require.Contains(t, issues[0].message, "<br>")
		require.Contains(t, issues[1].message, "<br>")
	})

	t.Run("released changelog sections check line breaks only", func(t *testing.T) {
		doc := strings.Join([]string{
			"# Changelog",
			"",
			"## [Unreleased]",
			"",
			"### Documentation",
			"",
			"- " + repeatWords(81),
			"",
			"## [0.3.0] - 2026-12-21",
			"",
			"### Fixed",
			"",
			"- " + repeatWords(95),
			"- Wrapped released",
			"  bullet.",
		}, "\n") + "\n"
		issues := checkMarkdownShape([]byte(doc), true)
		require.Len(t, issues, 2)
		require.Equal(t, 7, issues[0].line)
		require.Contains(t, issues[0].message, "81 words")
		require.Equal(t, 14, issues[1].line)
		require.Contains(t, issues[1].message, "newline")
	})
}
