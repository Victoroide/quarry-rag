package pipeline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// referenceBlock is a code block found by goldmark's full default pipeline.
type referenceBlock struct {
	fenced bool
	lines  [][2]int // content line byte ranges, without line terminators
}

// referenceMarkdown is the full default goldmark pipeline, with paragraph
// transformers and inline parsers, and the HTML block start conditions of the
// specification that the block parser under test uses.
var referenceMarkdown = sync.OnceValue(func() goldmark.Markdown {
	html := parser.NewHTMLBlockParser()
	blocks := parser.DefaultBlockParsers()
	for i, b := range blocks {
		if b.Value == html {
			blocks[i] = util.Prioritized(htmlBlockStarts{inner: html}, b.Priority)
		}
	}
	return goldmark.New(goldmark.WithParser(parser.NewParser(
		parser.WithBlockParsers(blocks...),
		parser.WithInlineParsers(parser.DefaultInlineParsers()...),
		parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...),
	)))
})

// referenceCodeBlocks parses src with the full reference pipeline and returns
// its code blocks in document order.
func referenceCodeBlocks(src []byte) []referenceBlock {
	doc := referenceMarkdown().Parser().Parse(text.NewReader(src))
	var blocks []referenceBlock
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		var lines *text.Segments
		switch block := node.(type) {
		case *ast.FencedCodeBlock:
			lines = block.Lines()
		case *ast.CodeBlock:
			lines = block.Lines()
		default:
			return ast.WalkContinue, nil
		}
		ref := referenceBlock{fenced: node.Kind() == ast.KindFencedCodeBlock}
		for i := range lines.Len() {
			segment := lines.At(i)
			ref.lines = append(ref.lines, [2]int{segment.Start, lineContentEnd(src, segment.Stop)})
		}
		blocks = append(blocks, ref)
		return ast.WalkSkipChildren, nil
	})
	return blocks
}

// renderedCodeBlockCount renders src with the full reference pipeline and counts
// the code blocks in its HTML.
func renderedCodeBlockCount(src []byte) int {
	var out bytes.Buffer
	if err := referenceMarkdown().Convert(src, &out); err != nil {
		panic(err)
	}
	return strings.Count(out.String(), "<pre><code")
}

func codeRangeTexts(answer string, ranges [][2]int) []string {
	var got []string
	for _, r := range ranges {
		got = append(got, answer[r[0]:r[1]])
	}
	return got
}

// requireWellFormedCodeRanges asserts the invariants of block ranges.
func requireWellFormedCodeRanges(t testing.TB, answer string, ranges [][2]int) {
	t.Helper()
	valid := utf8.ValidString(answer)
	previous := 0
	for _, r := range ranges {
		require.LessOrEqual(t, previous, r[0], "ranges are sorted and disjoint")
		require.LessOrEqual(t, r[0], r[1])
		require.LessOrEqual(t, r[1], len(answer))
		if valid {
			require.True(t, r[0] == len(answer) || utf8.RuneStart(answer[r[0]]), "start inside a UTF-8 sequence")
			require.True(t, r[1] == len(answer) || utf8.RuneStart(answer[r[1]]), "end inside a UTF-8 sequence")
		}
		previous = r[1]
	}
}

var lineFeedReplacer = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// lineFeedForm replaces every CRLF pair and lone carriage return with a line feed.
func lineFeedForm(answer string) string {
	return lineFeedReplacer.Replace(answer)
}

// requireRangesCoverReference asserts one range per reference block, a fenced
// range starting on its delimiter, and every content line inside its range.
func requireRangesCoverReference(t testing.TB, answer string, ranges [][2]int) {
	t.Helper()
	if strings.Contains(answer, "\r") {
		// The reference parser ends lines only at a line feed, so compare the
		// block count on the answer with LF line endings and leave the
		// equivalence of the offsets to TestMarkdownCodeBlocksLineEndingEquivalence.
		require.Len(t, ranges, len(referenceCodeBlocks([]byte(lineFeedForm(answer)))), "code blocks in %q", answer)
		return
	}
	reference := referenceCodeBlocks([]byte(answer))
	require.Len(t, ranges, len(reference), "code blocks in %q", answer)
	for i, block := range reference {
		r := ranges[i]
		if block.fenced {
			require.Contains(t, "`~", answer[r[0]:r[0]+1], "fenced range starts on a delimiter in %q", answer)
		}
		for _, line := range block.lines {
			if line[0] == line[1] {
				continue
			}
			require.LessOrEqual(t, r[0], line[0], "range covers its content lines in %q", answer)
			require.GreaterOrEqual(t, r[1], line[1], "range covers its content lines in %q", answer)
		}
	}
}

func TestCodeBlocksMatchCommonMarkExamples(t *testing.T) {
	dir, err := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/yuin/goldmark").Output()
	require.NoError(t, err, "locate the pinned parser module")
	raw, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "_test", "spec.json"))
	require.NoError(t, err, "the pinned parser module must ship the CommonMark examples")
	var examples []struct {
		Markdown string `json:"markdown"`
		HTML     string `json:"html"`
		Example  int    `json:"example"`
	}
	require.NoError(t, json.Unmarshal(raw, &examples))
	require.Len(t, examples, 652, "CommonMark 0.31.2 has 652 examples")
	for _, example := range examples {
		t.Run(fmt.Sprintf("example %d", example.Example), func(t *testing.T) {
			ranges := markdownCodeBlocks(example.Markdown)
			require.Len(t, ranges, strings.Count(example.HTML, "<pre><code"))
			requireWellFormedCodeRanges(t, example.Markdown, ranges)
			requireRangesCoverReference(t, example.Markdown, ranges)
		})
	}
}

func TestMarkdownCodeBlocks(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		{"empty", "", nil},
		{"plain text", "Then [1].", nil},
		{"top-level fence", "a\n```go\nx[0]\n```\nb", []string{"```go\nx[0]\n```"}},
		{"tilde fence", "~~~\nx\n~~~\n", []string{"~~~\nx\n~~~"}},
		{"closer longer than the opener", "```\nx\n`````  \ny", []string{"```\nx\n`````"}},
		{"fence in a list item", "1. Run:\n   ```sh\n   ls [01]\n   ```\n2. Done [1].", []string{"```sh\n   ls [01]\n   ```"}},
		{"fence ends with its list item", "- item\n\n  ```\n  code\n- next\nThen [1].", []string{"```\n  code"}},
		{"unclosed fence ends at the answer", "```\ncode [1]", []string{"```\ncode [1]"}},
		{"unclosed fence keeps a trailing blank line", "```\ncode\n\n", []string{"```\ncode\n"}},
		{"lone opener", "```", []string{"```"}},
		{"opener without content at a line feed", "```\n", []string{"```"}},
		{"indented code", "Example:\n\n    raw [1,\n\n    2]\n\nThen [1].", []string{"raw [1,\n\n    2]"}},
		{"indented code drops trailing blank lines", "    a\n\n\nText", []string{"a"}},
		{"indented code cannot interrupt a paragraph", "text\n    not code [1]", nil},
		{"tab indented code", "\tfoo\tbaz", []string{"foo\tbaz"}},
		{"tab inside a block quote", ">\t\tfoo", []string{"foo"}},
		{"block quote fence", "> ```\n> x [01]\n> ```\nThen [1].", []string{"```\n> x [01]\n> ```"}},
		{"lazy line closes a quoted fence", "> ```\n> x\nlazy [1]", []string{"```\n> x"}},
		{"quote in a list item", "- > ```\n  > x\n  > ```", []string{"```\n  > x\n  > ```"}},
		{"CRLF fence", "```\r\nx[0]\r\n```\r\nDone [1].", []string{"```\r\nx[0]\r\n```"}},
		{"CRLF indented code", "    a\r\n    b\r\n\r\nText", []string{"a\r\n    b"}},
		{"CRLF unclosed fence", "```\r\nx\r\n", []string{"```\r\nx"}},
		{"HTML block holds no code", "<div>\n```\nx\n```\n    y\n</div>\n\nText", nil},
		{"HTML comment holds no code", "<!--\n    y\n-->\n", nil},
		{"multibyte info string and content", "```档案\n记录 [0]\n```", []string{"```档案\n记录 [0]\n```"}},
		{"backtick info string is not a fence", "```a`b\nx[0]", nil},
		{"fenced block and indented block", "```\na\n```\n\n    b\n", []string{"```\na\n```", "b"}},
		{"NUL and invalid UTF-8", "```\n\x00\xff\n```", []string{"```\n\x00\xff\n```"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges := markdownCodeBlocks(tc.text)
			var got []string
			for _, r := range ranges {
				got = append(got, tc.text[r[0]:r[1]])
			}
			require.Equal(t, tc.want, got)
			requireWellFormedCodeRanges(t, tc.text, ranges)
			requireRangesCoverReference(t, tc.text, ranges)
		})
	}
}

func TestMarkdownCodeBlocksTabColumns(t *testing.T) {
	// A tab at every column from 0 to 7 before an indented line and a fence.
	for column := range 8 {
		prefix := strings.Repeat("x", column)
		for _, answer := range []string{
			"- " + prefix + "\n  \t\tindented\n\nText [1].",
			"> " + strings.Repeat(" ", column) + "\t```\n> x\n> ```\nText [1].",
			strings.Repeat(" ", column) + "\t```\nx\n```\n",
		} {
			ranges := markdownCodeBlocks(answer)
			requireWellFormedCodeRanges(t, answer, ranges)
			requireRangesCoverReference(t, answer, ranges)
		}
	}
}

func TestMarkdownCodeBlocksConcurrent(t *testing.T) {
	answers := []string{
		"```\na\n```\nb",
		"1. Run:\n   ```\n   x\n2. Next",
		"    indented\n\n> ```\n> q\n",
		"plain [1]",
	}
	want := make([][][2]int, len(answers))
	for i, answer := range answers {
		want[i] = markdownCodeBlocks(answer)
	}
	var wg sync.WaitGroup
	for worker := range 32 {
		wg.Go(func() {
			for round := range 50 {
				i := (worker + round) % len(answers)
				if got := markdownCodeBlocks(answers[i]); fmt.Sprint(got) != fmt.Sprint(want[i]) {
					t.Errorf("answer %d: got %v, want %v", i, got, want[i])
					return
				}
			}
		})
	}
	wg.Wait()
}

type panickingParser struct{ parser.Parser }

func (panickingParser) Parse(text.Reader, ...parser.ParseOption) ast.Node { panic("parser failure") }

func TestCodeBlocksFromTreatsParserFailureAsCode(t *testing.T) {
	answer := "plain [1]"
	require.Equal(t, [][2]int{{0, len(answer)}}, codeBlocksFrom(panickingParser{}, answer))
}

func TestContainerDepthBound(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       int
	}{
		{"empty", "", 0},
		{"plain text", "a\nb", 0},
		{"deep indentation without a marker", strings.Repeat(" ", 100) + "text", 0},
		{"indented fence line without a marker", strings.Repeat(" ", 100) + "```", 0},
		{"one quote", "> a", 1},
		{"bare quote", ">", 1},
		{"quote chain", ">>> a", 3},
		{"spaced quote chain counts its spaces", "> > > a", 3 + 3/2},
		{"bullet", "- a", 1},
		{"bullet at the end of a line", "-\nb", 1},
		{"bullet before a carriage return", "-\r\nb", 1},
		{"bullet before a lone carriage return", "-\rb", 1},
		{"star not followed by a space", "*a", 0},
		{"ordered marker", "1. a", 1},
		{"ordered parenthesis marker", "12) a", 1},
		{"nine digit marker", "123456789. a", 1},
		{"ten digit marker is not a marker", "1234567890. a", 0},
		{"digits without a delimiter", "123", 0},
		{"digits at the end of a line before a feed", "123\n", 0},
		{"delimiter without a space", "1.a", 0},
		{"quote then ordered marker", ">1. a", 2},
		{"spaced mixed prefix", "> - 1. a", 3 + 3/2},
		{"indentation counts half its columns", "      - a", 1 + 3},
		{"tab advances to the next multiple of four", "\t- a", 1 + 2},
		{"tab after a marker follows the real column", "-\t- a", 2 + (3+1)/2},
		{"thematic break counts as markers", "* * *", 3 + 1},
		{"maximum over lines", "> a\n>>> b\nc", 3},
		{"maximum over lines ending at carriage returns", "> a\r>>> b\rc", 3},
		{"maximum over mixed line endings", "> a\r\n>> b\r>>> c\nd", 3},
		{"marker after other text is not a prefix", "a > - 1.", 0},
		{"compact quotes at the limit", strings.Repeat(">", maxCodeStructureDepth), maxCodeStructureDepth},
		{"quotes past the limit after a lone carriage return", "a\r" + strings.Repeat(">", maxCodeStructureDepth+1), maxCodeStructureDepth + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, containerDepthBound(tc.text))
		})
	}
}

func TestMarkdownCodeBlocksLoneCarriageReturn(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		{"before a fence", "Intro\r```\nx = a[7]\n```\nThen [1].", []string{"```\nx = a[7]\n```"}},
		{"inside a fence", "```\na\rb\n```\r\nThen", []string{"```\na\rb\n```"}},
		{"fence lines", "```\rx[0]\r```\rThen [1].", []string{"```\rx[0]\r```"}},
		{"before indented code", "Intro\r\r    a[7]\rThen [1].", []string{"a[7]"}},
		{"in a list item", "- a\r  ```\r  x[0]\r  ```\rThen [1].", []string{"```\r  x[0]\r  ```"}},
		{"in a block quote", "> ```\r> x[0]\r> ```\rThen [1].", []string{"```\r> x[0]\r> ```"}},
		{"marker-only list item", "12.\r    ~~~\r    literal [01]\r      ~~~\rThen [1].", []string{"~~~\r    literal [01]\r      ~~~"}},
		{"mixed with CRLF and LF", "Intro\r\n```\rx[0]\n```\r\nThen [1].", []string{"```\rx[0]\n```"}},
		{"before a CRLF", "x\r\r\n```\r\r\nq[2]\r\r\n```", []string{"```\r\r\nq[2]\r\r\n```"}},
		{"blank line ends a list item paragraph", "- a\r\r  b[3]", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges := markdownCodeBlocks(tc.text)
			require.Equal(t, tc.want, codeRangeTexts(tc.text, ranges))
			requireWellFormedCodeRanges(t, tc.text, ranges)
			require.Len(t, ranges, renderedCodeBlockCount([]byte(lineFeedForm(tc.text))))
			requireRangesCoverReference(t, tc.text, ranges)
		})
	}
}

// requireLineEndingEquivalence asserts that an answer with LF line endings,
// the same answer with CRLF line endings, and the same answer with lone CR
// line endings have the same code, up to those endings.
func requireLineEndingEquivalence(t testing.TB, answer string) {
	t.Helper()
	if strings.Contains(answer, "\r") {
		return
	}
	crlf := strings.ReplaceAll(answer, "\n", "\r\n")
	lf, crlfRanges := markdownCodeBlocks(answer), markdownCodeBlocks(crlf)
	require.Len(t, crlfRanges, len(lf), "CRLF answer %q", crlf)
	for i, r := range lf {
		want := strings.ReplaceAll(answer[r[0]:r[1]], "\n", "\r\n")
		require.Equal(t, want, crlf[crlfRanges[i][0]:crlfRanges[i][1]], "CRLF answer %q", crlf)
	}
	cr := strings.ReplaceAll(answer, "\n", "\r")
	require.Equal(t, lf, markdownCodeBlocks(cr), "CR answer %q", cr)
	require.Equal(t, citationCodeRanges(answer), citationCodeRanges(cr), "CR code ranges %q", cr)
}

func TestMarkdownCodeBlocksLineEndingEquivalence(t *testing.T) {
	for _, answer := range []string{
		"12.\n    ~~~\n    literal [01]\n      ~~~\nThen [1].",
		"-\n  ```\n  x\n```\nThen [1].",
		"1. Run:\n   ```sh\n   ls\n   ```\n\n    indented\n\n> ```\n> q\n",
		"```\nunclosed\n\n",
		"    a\n\n    b\n\nText",
		"> - ```\n>   x\n> ```",
		"\t```\n\tx\n",
	} {
		requireLineEndingEquivalence(t, answer)
	}
}

// referenceLineBreak is the line rule written with a byte-by-byte set search.
func referenceLineBreak(s string, start int) (end, next int) {
	i := strings.IndexAny(s[start:], "\r\n")
	if i < 0 {
		return len(s), len(s)
	}
	end = start + i
	if s[end] == '\r' && end+1 < len(s) && s[end+1] == '\n' {
		return end, end + 2
	}
	return end, end + 1
}

// requireLinesMatchReference compares every (end, next) pair of the scanner
// with the reference split of s.
func requireLinesMatchReference(t *testing.T, s string) {
	t.Helper()
	lines := newLineScanner(s)
	for start := 0; start < len(s); {
		wantEnd, wantNext := referenceLineBreak(s, start)
		end, next := lines.lineBreak(start)
		require.Equal(t, [2]int{wantEnd, wantNext}, [2]int{end, next}, "line at %d of %q", start, s)
		require.Greater(t, next, start, "line at %d of %q must advance", start, s)
		start = next
	}
}

func TestLineScannerMatchesReference(t *testing.T) {
	for _, s := range []string{
		"", "a", "\n", "\r", "\r\n", "a\n", "a\r", "a\r\n", "\na", "\ra", "\r\na",
		"\r\r\n", "\n\r", "\n\r\n", "\r\n\r", "\r\r\r", "\n\n\n", "a\r\nb\rc\nd",
		"a\r\r\nb", "a\n\rb", "\r\n\r\n\r\n",
		strings.Repeat("a", 1000) + "\r\n" + strings.Repeat("b", 1000),
		strings.Repeat("a", 1000) + "\n" + strings.Repeat("b", 1000) + "\r" + "c",
		strings.Repeat("\r", 500), strings.Repeat("\n", 500), strings.Repeat("\r\n", 500),
		strings.Repeat("a", 70) + "\r" + strings.Repeat("a", 70) + "\n" + strings.Repeat("a", 70),
	} {
		requireLinesMatchReference(t, s)
	}
}

// TestLineScannerMatchesReferenceExhaustive covers every string over the three
// bytes that matter to the line rule, up to eight bytes long.
func TestLineScannerMatchesReferenceExhaustive(t *testing.T) {
	const alphabet = "a\r\n"
	var build func(prefix string, left int)
	count := 0
	build = func(prefix string, left int) {
		requireLinesMatchReference(t, prefix)
		count++
		if left == 0 {
			return
		}
		for i := range len(alphabet) {
			build(prefix+string(alphabet[i]), left-1)
		}
	}
	build("", 8)
	require.Equal(t, 9841, count)
}

func TestLineScannerSkipsLinesAheadOfRememberedTerminators(t *testing.T) {
	// A line start may jump past both remembered offsets, as when the caller
	// resumes after a block that spans several lines.
	s := "ab\ncd\r\nef\rgh\nij"
	lines := newLineScanner(s)
	end, next := lines.lineBreak(0)
	require.Equal(t, [2]int{2, 3}, [2]int{end, next})
	end, next = lines.lineBreak(11)
	wantEnd, wantNext := referenceLineBreak(s, 11)
	require.Equal(t, [2]int{wantEnd, wantNext}, [2]int{end, next})
}

func benchmarkLineShapes() []struct {
	name string
	text string
} {
	const size = 64 << 10
	cut := func(unit string) string { return strings.Repeat(unit, size/len(unit)+1)[:size] }
	return []struct {
		name string
		text string
	}{
		{"single line", strings.Repeat("a", size)},
		{"80-byte lines", cut(strings.Repeat("a", 79) + "\n")},
		{"80-byte CRLF lines", cut(strings.Repeat("a", 78) + "\r\n")},
		{"80-byte CR lines", cut(strings.Repeat("a", 79) + "\r")},
		{"1-byte lines", cut("a\n")},
	}
}

func BenchmarkContainerDepthBound(b *testing.B) {
	for _, shape := range benchmarkLineShapes() {
		b.Run(shape.name+"/64KiB", func(b *testing.B) {
			b.SetBytes(int64(len(shape.text)))
			b.ReportAllocs()
			for b.Loop() {
				containerDepthBound(shape.text)
			}
		})
	}
}
