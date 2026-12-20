package chunker

import (
	"html"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// stripHTMLPasses removes every tag and decodes every entity, whatever the text
// around it. It is the reference for text that holds no code.
func stripHTMLPasses(s string) string {
	if !looksLikeHTML(s) {
		return s
	}
	s = htmlCommentRe.ReplaceAllString(s, "")
	s = htmlScriptRe.ReplaceAllString(s, "")
	s = htmlStyleRe.ReplaceAllString(s, "")
	s = htmlBlockTagRe.ReplaceAllString(s, "\n\n")
	s = htmlBreakTagRe.ReplaceAllString(s, "\n")
	s = htmlElementRe.ReplaceAllString(s, "")
	return html.UnescapeString(s)
}

// fuzzRead holds complete constructs whose comments end where Markdown ends them.
var fuzzRead = []string{
	"<!-- MARK ` -->", "<!-- ```\n\nMARK -->", "<!-- `MARK` -->", "<!-- MARK `a -->",
	"<a href=\"MARK`\">", "<a href='`MARK'>", "</p>", "<br>", "<DIV class='MARK'>",
	"<my-tag x='MARK`'></my-tag>", "<o:p/>",
	"<a <!-- > MARK ` --> href='MARK'>", "<a<!-- > MARK `a --> href='MARK'>",
	"\\`<b title='MARK'>y</b>\\`", "\\\\\\`<b title='MARK'>y</b>\\`", "\\`` <b title='MARK'>y</b>\\`",
}

// fuzzUnread holds complete constructs with a comment, script or style that Markdown
// ends earlier. Code spans after one in its paragraph are processed as text.
var fuzzUnread = []string{
	"<script>MARK `</script>", "<script>\n\n```\nMARK</script>", "<script type='MARK'>a `\n\n` b < c</script>",
	"<script><!-- </script> --> MARK</script>", "<script <!-- > </script> --> src>MARK `a</script>",
	"<style>MARK ` { }</style>", "<style><script></style></script>MARK `</style>",
	"<style><!-- ` </style> --> MARK</style>", "<style <script>></style></script> media>MARK `a</style>",
	"<a <script>MARK > `</script> title='MARK'>", "<!--> MARK `a -->", "<!---> MARK `a -->", "\\<!-- MARK `a -->",
}

// fuzzMarkup holds both kinds. None of their MARK text may remain.
var fuzzMarkup = slices.Concat(fuzzRead, fuzzUnread)

// fuzzCode holds complete code spans and fences. Each one must remain unchanged.
var fuzzCode = []string{
	"`<KEEP>`", "`<!-- KEEP -->`", "``a ` <KEEP>``", "`</script>KEEP`", "`&amp;KEEP`", "`<b>KEEP</b>`",
	"`<!-- KEEP`", "`<script>KEEP`", "`KEEP</style>`", "`&#xFDD0;KEEP`",
	"\\\\`<KEEP>`", "\\``<KEEP>`", "`<KEEP>\\`", "``<KEEP>\\`\\``",
	"\n\n```\n<KEEP> & </script> -->\n```\n\n", "\n\n~~~~ html\n<!-- KEEP\n```\n\n<p>\n~~~~\n\n",
	"\n\n   ```go\nList<KEEP>\n`\n  ````\n\n", "\r\n\r\n```\r\n<KEEP>\r\n```\r\n\r\n",
}

// fuzzUnclosed holds openers without an end and comments that hide one.
var fuzzUnclosed = []string{"<script>", "<style>", "<script ", "<style ", "<!-- </script> `a -->", "<!-- </style> `a -->"}

// crossesBlankLine reports whether s holds a line of only spaces and tabs between
// two line breaks.
func crossesBlankLine(s string) bool {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(s, "\n")
	for i := 1; i+1 < len(lines); i++ {
		if strings.Trim(lines[i], " \t") == "" {
			return true
		}
	}
	return false
}

func FuzzStripHTML(f *testing.F) {
	cases := 2*len(fuzzMarkup) + len(fuzzCode) + len(fuzzUnclosed)
	for i := range cases {
		f.Add([]byte{byte(i), 0, 0, 1, byte(i), 2})
		f.Add([]byte{byte(i), 0, 0, 3, byte(i), 3})
	}
	f.Add([]byte("Y0y0X0x0")) // code that is not kept opens a comment that a later piece ends
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64 {
			t.Skip()
		}
		var b, plain strings.Builder // plain is the input with "code" for each kept code
		write := func(s string) {
			b.WriteString(s)
			plain.WriteString(s)
		}
		write("w <br>")
		want, unclosed := map[string]int{}, false
		unread := false // the paragraph holds one of fuzzUnread
		decoded := 0    // placeholders decoded in code that is not kept
		for i := 0; i+1 < len(data); i += 2 {
			sep := []string{" x ", "\nx ", "\n\nx ", ","}[int(data[i+1])%4]
			unread = unread && sep != "\n\nx "
			n := int(data[i]) % cases
			if n < len(fuzzCode) {
				unread = unread && !strings.Contains(fuzzCode[n], "\n") // a fence ends the paragraph
				if unread {
					decoded += strings.Count(fuzzCode[n], "&#xFDD0;")
					write(sep + fuzzCode[n])
				} else {
					want[fuzzCode[n]]++
					b.WriteString(sep + fuzzCode[n])
					plain.WriteString(sep + "code")
				}
				continue
			}
			n -= len(fuzzCode)
			switch {
			case n < len(fuzzMarkup):
				unread = unread || n >= len(fuzzRead)
				write(sep + fuzzMarkup[n])
			case n < 2*len(fuzzMarkup):
				unread = false
				write("\n\n" + fuzzMarkup[n-len(fuzzMarkup)] + "\n\nx")
			default:
				unclosed = true
				write(sep + fuzzUnclosed[n-2*len(fuzzMarkup)])
			}
		}
		write(" x")
		input := b.String()
		// Where a construct crosses a blank line, Markdown ends it at the blank line and
		// still reads a fence line that the passes remove, so the pieces after it no
		// longer keep the role they were written with. FuzzCodeRegionsAreMarkdownCode
		// checks these inputs against a Markdown parser instead.
		for i := range len(input) {
			if input[i] != '<' {
				continue
			}
			if end := newMarkupScanner(input).constructEnd(i); end >= 0 && crossesBlankLine(input[i:end]) {
				t.Skip()
			}
		}
		got := stripHTML(input)
		// An unclosed opener can end in later code or markup and leave half of it,
		// so it is checked without code, for text that the plain passes remove.
		if unclosed && (len(want) > 0 || strings.Contains(stripHTMLPasses(input), "MARK")) {
			t.Skip()
		}
		// Code that is not kept can hold half of a construct, as an unclosed opener does,
		// so MARK may remain where the passes leave it too.
		if strings.Contains(got, "MARK") && !strings.Contains(stripHTMLPasses(plain.String()), "MARK") {
			t.Fatalf("markup remains\ninput  %q\noutput %q", input, got)
		}
		for code, n := range want {
			if strings.Count(got, strings.TrimSpace(code)) < n {
				t.Fatalf("code %q changed\ninput  %q\noutput %q", code, input, got)
			}
		}
		if strings.Count(got, codeLess)+strings.Count(got, codeAmpersand) > decoded {
			t.Fatalf("placeholder remains in %q", got)
		}
		if again := stripHTML(input); again != got {
			t.Fatalf("output is not deterministic: %q and %q", got, again)
		}
	})
}

func FuzzStripHTMLMatchesPlainHTML(f *testing.F) {
	pieces := []string{
		"<!--", "-->", "<script>", "</script>", "<script ", "<style>", "</style >", "<", ">", "</", "/>", "<a ", "<div ",
		"<P>", "</p>", "<br/>", "<BR>", "&lt;", "&amp;lt;", " ", "\n", "\n\n", " x", "'", "<!doctype html>", "<html>", "<li>",
		"<td a=b>", "<span\n", "!--", "script>", "    ", "\r\n", "\r", "&#xFDD0;",
	}
	for i := range pieces {
		f.Add([]byte{byte(i), 22, 14, byte(i), 14})
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64 {
			t.Skip()
		}
		var b strings.Builder
		for _, c := range data {
			b.WriteString(pieces[int(c)%len(pieces)])
		}
		input := b.String()
		if got, want := stripHTML(input), stripHTMLPasses(input); got != want {
			t.Fatalf("input %q\ngot   %q\nwant  %q", input, got, want)
		}
	})
}

var (
	commentAtRe = regexp.MustCompile(`^(?:` + htmlCommentRe.String() + `)`)
	scriptAtRe  = regexp.MustCompile(`^(?:` + htmlScriptRe.String() + `)`)
	styleAtRe   = regexp.MustCompile(`^(?:` + htmlStyleRe.String() + `)`)
	tagAtRe     = regexp.MustCompile(`^(?:` + htmlElementRe.String() + `)`)
)

// constructEndByPasses finds the end of the construct at i by running the passes
// of stripHTML on the rest of the text. It remembers nothing between calls.
func constructEndByPasses(s string, i int) int {
	rest := s[i:]
	offsets := make([]int, len(rest)) // offsets in s of the bytes of rest
	for k := range offsets {
		offsets[k] = i + k
	}
	remove := func(re *regexp.Regexp) {
		kept, keptOffsets, last := "", []int(nil), 0
		for _, loc := range re.FindAllStringIndex(rest, -1) {
			kept += rest[last:loc[0]]
			keptOffsets = append(keptOffsets, offsets[last:loc[0]]...)
			last = loc[1]
		}
		rest, offsets = kept+rest[last:], append(keptOffsets, offsets[last:]...)
	}
	for _, pass := range []struct{ at, all *regexp.Regexp }{
		{commentAtRe, htmlCommentRe}, {scriptAtRe, htmlScriptRe}, {styleAtRe, htmlStyleRe}, {tagAtRe, nil},
	} {
		if loc := pass.at.FindStringIndex(rest); loc != nil {
			return offsets[loc[1]-1] + 1
		}
		if pass.all != nil {
			remove(pass.all)
		}
	}
	return -1
}

// markdownInlineRe matches what Markdown reads at "<" in a paragraph instead of text.
var markdownInlineRe = regexp.MustCompile(`(?s)^(?:` + strings.Join([]string{
	`<[A-Za-z][A-Za-z0-9-]*(?:\s+[A-Za-z_:][A-Za-z0-9_.:-]*(?:\s*=\s*(?:[^\s"'=<>\x60]+|'[^']*'|"[^"]*"))?)*\s*/?>`,
	`<!---?>`, `<!--.*?-->`, `<\?.*?\?>`, `<![A-Za-z][^>]*>`, `<!\[CDATA\[.*?\]\]>`,
	`<[A-Za-z][A-Za-z0-9+.-]{1,31}:[^\x00-\x20<>]*>`, "<[A-Za-z0-9.!#$%&'*+/=?^_`{|}~-]+@[A-Za-z0-9-]+(?:[.][A-Za-z0-9-]+)*>",
}, "|") + `)`)

// codeSpansByRule finds the code spans of a paragraph by reading back and ahead at
// each run of backticks. It remembers nothing. ends holds the ends of the markup
// constructs.
func codeSpansByRule(s string, ends map[int]int) []region {
	var spans []region
	markupEnd, closed := 0, 0
	for i := 0; i < len(s); {
		before := s[:i]
		escaped := (len(before)-len(strings.TrimRight(before, "\\")))%2 == 1
		if s[i] == '<' {
			if i >= closed && !escaped {
				closed = i + len(markdownInlineRe.FindString(s[i:]))
			}
			markupEnd = max(markupEnd, ends[i])
			if newMarkupScanner(s).hiddenEnd(i) >= 0 {
				if ends[i] > closed {
					return spans // Markdown reads the rest of the construct
				}
				i = ends[i]
				continue
			}
		}
		run := countPrefix(s[i:], '`')
		if run == 0 {
			i++
			continue
		}
		if i < closed {
			i += run
			continue
		}
		if escaped {
			i++
			run--
		}
		next := i + run
		for j := next; run > 0 && j < len(s); j++ {
			closing := countPrefix(s[j:], '`')
			if closing == run {
				closed = j + run
				if content := s[next:j]; i >= markupEnd && (run > 1 || strings.TrimSpace(content) == content) {
					spans = append(spans, region{i, closed})
					next = closed
				}
				break
			}
			j += closing
		}
		i = next
	}
	return spans
}

func FuzzMarkupScannerMatchesPasses(f *testing.F) {
	pieces := []string{
		"<!-- ", " -->", "<!---->", "<script>", "</script>", "<script ", "<SCRIPT\n", "</script >", "<style>", "</style>",
		"<style ", "</style\t>", "<a ", "<b>", "</p>", "<br/>", " < ", " > ", ">", "x", " / ", "`", "\n\n", "<\u017fcript>",
		"</\u017fcript>", "<scripted>", "<a:b-1 ",
		"``", "\\", "\\\\", "`y", "<a b=\"", "\" c='", "'>", "<?", "?>", "<!X", "<![CDATA[", "]]>", "<s:x",
		// A comment can join these with their neighbors into a new construct, which
		// only the passes see. They are compared with a scanner that has no memory.
		"<", "</", "script", "/>", "-->", "!--",
	}
	const separate = 40
	f.Add([]byte{3, 19, 3, 0, 4, 1, 12, 18})
	f.Add([]byte{8, 19, 8, 0, 9, 1, 12, 18})
	f.Add([]byte{5, 0, 18, 4, 1, 18, 19, 4})
	f.Add([]byte{8, 3, 9, 4, 19, 9})
	f.Add([]byte{10, 5, 0, 1, 10, 5, 0, 9, 4, 1, 18})
	f.Add([]byte{10, 0, 10, 1, 11})
	f.Add([]byte{19, 28, 21, 13, 19, 14, 28, 21, 19})
	f.Add([]byte{28, 27, 13, 21, 19, 29, 21, 13, 21})
	for i := range pieces {
		f.Add([]byte{8, byte(i), 3, byte(i), 0, 4, 1, byte(i), 9, 18})
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 48 {
			t.Skip()
		}
		var b strings.Builder
		joins := false
		for _, c := range data {
			n := int(c) % len(pieces)
			joins = joins || n >= separate
			b.WriteString(pieces[n])
		}
		input := b.String()
		scanner := newMarkupScanner(input)
		ends := map[int]int{}
		for i := range len(input) {
			if input[i] != '<' {
				continue
			}
			got := scanner.constructEnd(i)
			want := newMarkupScanner(input).constructEnd(i)
			if got != want {
				t.Fatalf("input %q offset %d: end %d after earlier searches, %d without them", input, i, got, want)
			}
			if !joins {
				if want = constructEndByPasses(input, i); got != want {
					t.Fatalf("input %q offset %d: end %d, passes end at %d", input, i, got, want)
				}
			}
			if want >= 0 {
				ends[i] = want
			}
		}
		paragraph := newCodeScanner(input)
		paragraph.scanParagraph(0, len(input))
		if want := codeSpansByRule(input, ends); !slices.Equal(paragraph.regions, want) {
			t.Fatalf("input %q: code spans %v, want %v", input, paragraph.regions, want)
		}
	})
}

var markdownParser = parser.NewParser(
	parser.WithBlockParsers(parser.DefaultBlockParsers()...),
	parser.WithInlineParsers(
		util.Prioritized(parser.NewCodeSpanParser(), 100),
		util.Prioritized(parser.NewAutoLinkParser(), 300),
		util.Prioritized(parser.NewRawHTMLParser(), 400),
	),
)

// markdownCode marks the bytes of s that a Markdown parser reads as code.
func markdownCode(s string) []bool {
	code := make([]bool, len(s))
	mark := func(segment text.Segment) {
		for i := segment.Start; i < segment.Stop; i++ {
			code[i] = true
		}
	}
	lines := func(segments *text.Segments) {
		for i := range segments.Len() {
			mark(segments.At(i))
		}
	}
	_ = ast.Walk(markdownParser.Parse(text.NewReader([]byte(s))), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch block := node.(type) {
		case *ast.FencedCodeBlock:
			if block.Info != nil {
				mark(block.Info.Segment)
			}
			lines(block.Lines())
		case *ast.CodeBlock:
			lines(block.Lines())
		case *ast.CodeSpan:
			for child := block.FirstChild(); child != nil; child = child.NextSibling() {
				if content, ok := child.(*ast.Text); ok {
					mark(content.Segment)
				}
			}
		}
		return ast.WalkContinue, nil
	})
	return code
}

var (
	trailingBlankRe     = regexp.MustCompile(`(?m)[ \t]+$`)
	trailingBackslashRe = regexp.MustCompile(`(?m)\\{3,}$`)
	emptyItemRe         = regexp.MustCompile(`(?m)(^|[ >])[-*]$`)
)

// Every character that is kept as code must be code for a Markdown parser too.
func FuzzCodeRegionsAreMarkdownCode(f *testing.F) {
	pieces := []string{
		"\n", "\n\n", "\n  ", "\n   ", "\n    ", "\n> ", "> ", ">", "- a", "* ", "1. a", "2) a", "# ", " ", "\n- ```\n",
		"```", "~~~", "````", "`", "``", "a", "<b>", "</b>", "<div>", "<br>", "&amp;", "<!-- c -->", "<pre>", "</pre>x",
		"<a t=\"", "\">", "<a t='", "'>", "<? ", "?>", "<!X ", "<![CDATA[", "]]>", "<https://e/", "<a@b.c>", "\\", "---", "===",
		"\u00a0", "`<b>`", "\n```\n", "\n~~~\n", "-", "\n- a", "\n1. a",
		"<!--", "-->", "<script>", "x</script>", "<style>", "x</style>",
	}
	for i := range pieces {
		f.Add([]byte{20, 24, byte(i), 15, 0, 21, 45, byte(i), 18, 21, 18, 1, 26, 15})
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 48 {
			t.Skip()
		}
		var b strings.Builder
		for _, c := range data {
			b.WriteString(pieces[int(c)%len(pieces)])
		}
		// goldmark departs from CommonMark for tags with trailing blanks, closing tags
		// with a raw name, some tabs, empty list items and three or more backslashes
		// at the end of a line, so these are not generated.
		input := trailingBlankRe.ReplaceAllString(b.String(), "")
		input = trailingBackslashRe.ReplaceAllLiteralString(input, `\`)
		input = emptyItemRe.ReplaceAllString(input, "${1}a")
		code := markdownCode(input)
		for _, r := range codeRegions(input) {
			for i := r.start; i < r.end; i++ {
				if (input[i] == '<' || input[i] == '&') && !code[i] {
					t.Fatalf("input %q: offset %d is kept in %q but is not code", input, i, input[r.start:r.end])
				}
			}
		}
	})
}
