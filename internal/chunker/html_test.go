package chunker

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlainTextComparisonsArePreserved(t *testing.T) {
	const measured = "Rule: if a < b then the result is valid. Many pages later the threshold x > y applies."
	for _, input := range []string{measured, "a < b && b > c", "Vector <T> and &amp; remain literal.", ""} {
		assert.Equal(t, input, stripHTML(input))
	}
	chunks := NewChunker(100, 0).Chunk(domain.DocumentID("comparison"), measured)
	require.Len(t, chunks, 1)
	assert.Equal(t, measured, chunks[0].Text)
}

func TestHTMLTagsScriptsAndEntities(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"elements", `<SPAN class="note">Fish &amp; chips &lt; 10 &gt; 2 &#189;</SPAN>`, "Fish & chips < 10 > 2 ½"},
		{"hidden content", "<p>Visible<!-- hidden --> text<script type=\"text/javascript\">\nsecret <b>code</b>\n</script ><style media=\"all\">\nhidden\n</style ></p>", "Visible text"},
		{"case", "<P>Visible<SCRIPT>secret</SCRIPT><STYLE>hidden</STYLE></P>", "Visible"},
		{"closing tag detection", "<widget>Text &amp; value</widget>", "Text & value"},
		{"comparisons in markup", "<p>Rule: a < b, x > y.</p>", "Rule: a < b, x > y."},
		{"line break", "<span>First<br />second</span>", "First second"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, textutil.NormalizeForIngest(stripHTML(tt.input)))
		})
	}
}

func TestBlockTagsBecomeParagraphBreaks(t *testing.T) {
	for _, tag := range []string{"p", "div", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "table", "ul", "ol", "section", "article", "header", "footer"} {
		t.Run(tag, func(t *testing.T) {
			input := "<" + tag + ">First.</" + tag + "><" + tag + ">Second.</" + tag + ">"
			assert.Equal(t, "First.\n\nSecond.", textutil.NormalizeForIngest(stripHTML(input)))
		})
	}
	assert.Equal(t, "First\nsecond", stripHTML("First<br>second"))
	chunks := NewChunker(100, 0).Chunk(domain.DocumentID("paragraphs"), "<p>First.</p><p>Second.</p>")
	require.Len(t, chunks, 1)
	assert.Equal(t, "First.\n\nSecond.", chunks[0].Text)
}

// A tag in the text makes stripHTML run, and the blank line ends its paragraph.
const (
	htmlIntro     = "Intro<br>\n\n"
	strippedIntro = "Intro\n\n\n"
)

func TestStripHTMLKeepsMarkdownCode(t *testing.T) {
	want := strings.Join([]string{
		"# Usage",
		"Declare the cache as `Map<String, Integer>` and the queue as `List<String>`.",
		"In C++ use `std::vector<int> ids;` and `template <typename T> T max(T a, T b);`.",
		"Escape an ampersand as `&amp;` in HTML.",
	}, "\n\n")
	input := "<p align=\"center\"><img src=\"logo.png\" alt=\"logo\"></p>\n\n" + want + "\n"
	chunks := NewChunker(512, 0).Chunk(domain.DocumentID("usage"), input)
	require.Len(t, chunks, 1)
	assert.Equal(t, want, chunks[0].Text)

	alone := "Declare the queue as `List<String>` and escape an ampersand as `&amp;`."
	assert.Equal(t, alone, stripHTML(alone))
	assert.Equal(t, strippedIntro+"Fish & `&amp;` & chips", stripHTML(htmlIntro+"Fish &amp; `&amp;` &amp; chips"))
}

func TestStripHTMLKeepsFencedCode(t *testing.T) {
	const body = "<script src=\"a.js\"></script>\n<!-- note -->\n\n<div id=\"app\">&amp; List<String></div>\n"
	tests := []struct{ name, fence string }{
		{"backticks", "```html\n" + body + "```"},
		{"tildes", "~~~ a`b\n" + body + "~~~"},
		{"three spaces", "   ```\n" + body + "   ```"},
		{"longer closing fence", "```\n" + body + "`````  "},
		{"inner shorter fence", "````\n```\n" + body + "```\n````"},
		{"inner fence of the other character", "```\n~~~\n" + body + "```"},
		{"inner fence with text", "```\n``` go\n" + body + "```"},
		{"two fences without a gap", "```\n" + body + "```\n~~~\n" + body + "~~~"},
		{"CRLF", strings.ReplaceAll("```\n"+body+"```", "\n", "\r\n")},
		{"CR", strings.ReplaceAll("```\n"+body+"```", "\n", "\r")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, strippedIntro+"Text &\n"+tt.fence+"\nend &", stripHTML(htmlIntro+"Text &amp;\n"+tt.fence+"\nend &amp;"))
		})
	}
}

func TestStripHTMLKeepsCommentsAndTagsInCodeSpans(t *testing.T) {
	for _, span := range []string{
		"`<!-- note -->`", "`<!-- open`", "`<details>`", "`</script>`", "`<script>`", "``a ` <b>``", "`` `<b>` ``",
		"`<b>\nnext</b>`", "```<i>```",
	} {
		t.Run(span, func(t *testing.T) {
			input := htmlIntro + "Use " + span + " with <b>care</b> and `<i>`."
			assert.Equal(t, strippedIntro+"Use "+span+" with care and `<i>`.", stripHTML(input))
		})
	}
}

func TestStripHTMLRemovesCommentWhenTagsAreOnlyInCode(t *testing.T) {
	assert.Equal(t, "Use `<b>x</b>`  here", stripHTML("Use `<b>x</b>` <!-- hidden --> here"))
}

func TestStripHTMLKeepsGenericsInPlainText(t *testing.T) {
	for _, text := range []string{
		"A List<String> names = new ArrayList<>(); maps use Map<String, Object> and Optional<Path> or List<Object>.",
		"template <typename T> class Box { std::vector<std::string> names; Vec<u8> bytes; Promise<void> p; };",
		"quarry ingest <file> [--collection <name>] <command>",
		"if a < b && c > d",
		"when a <b use `Map<K, V>` here, or a </b use `<i>`",
		"List<Section> and <\u017fection>",
	} {
		assert.Equal(t, strippedIntro+text, stripHTML(htmlIntro+text))
	}
	// Names that are HTML elements, or whose closing tag is present, are markup.
	for input, want := range map[string]string{
		"List<object>":                   "List",
		"Option<A>":                      "Option",
		"<source> and <dir>":             " and ",
		"<File>a</file> <FILE> <Name/>b": "a  b",
		"<Div>":                          "<Div>",
		"<DIV>":                          "\n\n",
		"<foo>":                          "<foo>",
	} {
		assert.Equal(t, strippedIntro+want, stripHTML(htmlIntro+input), input)
	}
}

func TestStripHTMLRemovesMarkupAsBefore(t *testing.T) {
	for name, input := range map[string]string{
		"blog page":           "<!DOCTYPE html><html><head><title>Post</title><style>p{color:red}</style><script>var t=`<b>${x}</b>`;</script></head><body><nav><a href=\"/\">Home</a></nav><article><h1>Title</h1><p>Use the <code>grep</code> tool &amp; friends.</p><svg viewBox=\"0 0 1 1\"><path d=\"M0 0\"/><g><circle r=\"1\"></circle></g></svg><my-widget data-x=\"1\">Widget</my-widget><math><mi>x</mi><mo>=</mo></math></article><!-- footer --></body></html>",
		"word export":         "<html xmlns:o=\"urn:schemas-microsoft-com:office:office\"><body><p class=MsoNormal>Report<o:p></o:p></p><v:shape id=\"x\"><v:imagedata src=\"a.png\"/></v:shape><st1:City>Lima</st1:City></body></html>",
		"upper case":          "<HTML><BODY><P>First paragraph<P>Second<BR>line<FONT SIZE=2>small</FONT><CENTER>c</CENTER></BODY></HTML>",
		"upper-case fragment": "<P>First paragraph<P>Second<BR>line<FONT SIZE=2>small</FONT>",
		"android layout":      "Layout:\n<LinearLayout android:orientation=\"vertical\">\n  <TextView android:text=\"Hello\" />\n</LinearLayout>\n",
		"maven file":          "Add:\n<dependency>\n  <groupId>org.example</groupId>\n  <artifactId>lib</artifactId>\n</dependency>\n",
		"stray backticks":     "<div>Press ` to open the console</div><div>then ` again to close it</div>\n<p>Done</p>",
		"declared backticks":  "<!DOCTYPE html>\n<html>\n<body>\n<p>\nPress ` to open <b>the</b> console, then <foo> it `again`.\n</p>\n</body>\n</html>\n",
		"malformed":           "<p>a</p><div title=\"1 > 0\">x</div><span class=\"y\" unclosed <!-- c",
		"interrupted tag":     "Text <a <p> href='x'>link</a> <div <br> class='y'>z",
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, stripHTMLPasses(input), stripHTML(input))
		})
	}
}

func TestStripHTMLDeclaredDocumentsIgnoreBackticks(t *testing.T) {
	const body = "\n\nUse `<b>x</b> &amp;` and List<String>\n\n```\n<i>y</i>\n```\n"
	for _, start := range []string{
		"<!doctype html>", "<!DOCTYPE HTML PUBLIC \"-//W3C//DTD HTML 4.01//EN\">", "<html>", "<HTML lang=en>", "<html\nlang=en>",
		"\uFEFF<html>", " \r\n\t<html>", "<?xml version=\"1.0\"?>\n<!DOCTYPE html>", "\uFEFF\n<?xml version='1.0'?><html>",
		"<!-- one\n\ntwo -->\n<!-- `three -->\n<html>",
	} {
		t.Run(start, func(t *testing.T) {
			assert.Equal(t, stripHTMLPasses(start+body), stripHTML(start+body))
		})
	}
	for _, start := range []string{
		"<htmlx></htmlx>", "<!doctype htmlx>", "Text <html>", "<header>",
		"<!-- toc -->\n\nText\n\n```\n<!-- x -->\n<html>\n```",
	} {
		t.Run("not "+start, func(t *testing.T) {
			assert.Contains(t, stripHTML(start+body), "Use `<b>x</b> &amp;` and List<String>\n\n```\n<i>y</i>\n```\n")
		})
	}
}

func TestStripHTMLOverlappingConstructs(t *testing.T) {
	const code = "`<KEEP>`"
	for name, markup := range map[string]string{
		"comment":                        "<!-- a `b -->",
		"comment over paragraphs":        "<!-- a\n\n```\n`b -->",
		"script":                         "<script>a `b</script>",
		"script over a fence line":       "<script>\n\n```\na</script>",
		"closing tag in a comment":       "<script><!-- </script> --> a `b</script>",
		"comment in a script opener":     "<script <!-- > </script> --> src>a `b</script>",
		"folded letter in a script":      "<\u017fcript>a `b</\u017fcript>",
		"style":                          "<style>a `b</style>",
		"closing tag in a script":        "<style><script></style></script>a `b</style>",
		"attribute":                      "<a title=\"`\">",
		"attribute over paragraphs":      "<a\n\ntitle=\"`\">",
		"tag with a comment":             "<a <!-- > ` --> title='`'>",
		"tag with a comment in its name": "<a<!-- > ` --> title='`'>",
	} {
		t.Run(name, func(t *testing.T) {
			got := stripHTML(htmlIntro + "Text " + markup + "," + code + ".")
			assert.Equal(t, strippedIntro+"Text ,"+code+".", got)
		})
	}
	t.Run("code in an HTML block is markup", func(t *testing.T) {
		assert.Equal(t, strippedIntro+"\n\n`&` \n\n\n\n`<KEEP>`", stripHTML(htmlIntro+"<div>`&amp;` </div>\n\n`<KEEP>`"))
		assert.Equal(t, strippedIntro+"a\n\n`&`\n\n`&amp;`", stripHTML(htmlIntro+"<pre>a\n\n`&amp;`</pre>\n\n`&amp;`"))
	})
}

// A closing tag inside a comment does not end an element. If it did, the
// backtick after it would open a code span and the next tag would remain.
func TestStripHTMLUnclosedScriptsBeforeClosingTagInComment(t *testing.T) {
	input := "x <br> a <script> b <script> <!-- </script> `a --> b <b title=MARK>y</b>` z"
	assert.Equal(t, "x \n a  b   b y` z", stripHTML(input))
}

func TestStripHTMLUnclosedStylesBeforeClosingTagInComment(t *testing.T) {
	input := "x <br> a <style> b <style> <!-- </style> `a --> b <b title=MARK>y</b>` z"
	assert.Equal(t, "x \n a  b   b y` z", stripHTML(input))
}

func TestStripHTMLAutolinks(t *testing.T) {
	const text = "See <https://example.com/a?b=1&c=2> or <user@example.com> or <urn:isbn:0451450523>."
	assert.Equal(t, strippedIntro+text, stripHTML(htmlIntro+text))
}

func TestStripHTMLUnclosedConstructsStayText(t *testing.T) {
	for input, want := range map[string]string{
		"a <!-- b `<KEEP>` &amp;":             "a <!-- b `<KEEP>` &",
		"a <script> b `<KEEP>` &amp;":         "a  b `<KEEP>` &",
		"a <style> b `<KEEP>` &amp;":          "a  b `<KEEP>` &",
		"a <b title='`<KEEP>` &amp;":          "a <b title='`<KEEP>` &",
		"```\n<b>x</b>\n\n~~~\n<i>y</i>\n~~~": "```\nx\n\n~~~\ny\n~~~",
		"a ``<b>x</b>` &amp;":                 "a ``x` &",
		"a `<b>x</b>\n\ny`":                   "a `x\n\ny`",
		"a `<b>x</b>\r\ry`":                   "a `x\r\ry`",
	} {
		assert.Equal(t, strippedIntro+want, stripHTML(htmlIntro+input), input)
	}
}

func TestStripHTMLSingleBacktickSpanNeedsTouchingText(t *testing.T) {
	assert.Equal(t, "Press ` to open the console and ` again.", stripHTML("Press ` to open <b>the</b> console and ` again."))
	assert.Equal(t, "Press ` to open the console`.", stripHTML("Press ` to open <b>the</b> console`."))
	assert.Equal(t, "Press `open the console ` again.", stripHTML("Press `open <b>the</b> console ` again."))
}

func TestStripHTMLEscapedBackticks(t *testing.T) {
	tests := []struct{ name, input, want string }{
		{"one backslash", "a \\`<b>x</b>\\` &amp;", "a \\`x\\` &"},
		{"one backslash before a later span", "a \\`<b>x</b>,`<i>`", "a \\`x,`<i>`"},
		{"two backslashes", "a \\\\`<b>x</b>` &amp;", "a \\\\`<b>x</b>` &"},
		{"three backslashes", "a \\\\\\`<b>x</b>\\` &amp;", "a \\\\\\`x\\` &"},
		{"rest of an escaped run opens a span", "a \\``<b>x</b>` &amp;", "a \\``<b>x</b>` &"},
		{"rest of an escaped run has no partner", "a \\``<b>x</b>`` &amp;", "a \\``x`` &"},
		{"backslash before the closing run", "a `<b>\\` <i>y</i>", "a `<b>\\` y"},
		{"backslash before a tag", "a \\<b>x</b> `<i>`", "a \\x `<i>`"},
		{"backslashes before a line end", "a \\\\\\\n\\\\`<b>x</b>` &amp;", "a \\\\\\\n\\\\`<b>x</b>` &"},
		{"escaped fence of backticks", "\\```\na <b>x</b>\n```", "\\```\na x\n```"},
		{"escaped fence of tildes", "\\~~~\na <b>x</b>\n~~~", "\\~~~\na x\n~~~"},
		{"escaped run does not close a fence", "```\n<b>\n\\```\n<i>\n```", "```\n<b>\n\\```\n<i>\n```"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, strippedIntro+tt.want, stripHTML(htmlIntro+tt.input))
		})
	}
}

func TestStripHTMLPlaceholderInInput(t *testing.T) {
	for _, placeholder := range []string{codeLess, codeAmpersand} {
		input := htmlIntro + "Use `<b>x</b> &amp;` " + placeholder + "."
		assert.Equal(t, stripHTMLPasses(input), stripHTML(input))
		assert.Contains(t, stripHTML(input), placeholder)
	}
	assert.Equal(t, "\uFDD0b> \uFDD2amp; `<i>`", stripHTML("&#xFDD0;<b>b</b>> &#64978;amp; `<i>`"))
}

func TestHTMLElementNames(t *testing.T) {
	names := strings.Fields(htmlElementNames)
	assert.Len(t, names, 144)
	assert.Len(t, htmlElements, len(names))
	for _, name := range names {
		assert.Equal(t, strings.ToLower(name), name)
	}
}

// The scanner must read each text a bounded number of times, also when openers
// repeat and their closing tag is missing or hidden.
func TestCodeRegionsReadBoundedWork(t *testing.T) {
	rep := func(unit string, size int) string {
		return "<p>x</p>\n\n" + strings.Repeat(unit, size/len(unit))
	}
	distinct := func(size int) string {
		var b strings.Builder
		for n := 1; b.Len() < size-2*n; n++ {
			b.WriteString(strings.Repeat("`", n) + " a ")
		}
		return b.String()
	}
	// inherited repeats unit in a paragraph that starts inside a comment.
	inherited := func(unit string) func(int) string {
		return func(n int) string { return "a <!-- b\n\n" + strings.Repeat(unit, n/len(unit)) + "-->" }
	}
	tests := []struct {
		name string
		text func(size int) string
	}{
		{"backtick runs of distinct lengths", distinct},
		{"single backticks", func(n int) string { return rep("` a ", n) }},
		{"unclosed comments", func(n int) string { return rep("a <!-- b ", n) }},
		{"unclosed scripts", func(n int) string { return rep("a <script> b ", n) }},
		{"unclosed styles", func(n int) string { return rep("a <style> b ", n) }},
		{"unterminated script openers", func(n int) string { return rep("a <script b ", n) }},
		{"scripts closed inside one comment", func(n int) string {
			return rep("a <script> b ", n/2) + "<!-- </script> -->" + rep("<!-- c --> ", n/2)
		}},
		{"styles over many scripts", func(n int) string {
			return rep("a <style> b ", n/2) + "<!-- </style> -->" + rep("<script></script> ", n/2)
		}},
		{"tags interrupted by comments", func(n int) string { return rep("<a <!-- b --> ", n) }},
		{"tags never closed", func(n int) string { return rep("<a b ", n) }},
		{"unclosed fence, many openers", func(n int) string { return rep("````\n~~~\n", n) }},
		{"fences closed pairwise", func(n int) string { return rep("```\n<a>\n```\n", n) }},
		{"HTML block lines", func(n int) string { return rep("<b\n\n", n) }},
		{"unclosed comment block lines", func(n int) string { return rep("<!--\n\n", n) }},
		{"long tag name", func(n int) string { return "<p>x</p>\n\n<" + strings.Repeat("a", n) }},
		{"script openers completed at the end", func(n int) string { return rep("<script <!-- b --> ", n) + "<!-- </script> -->>" }},
		{"script openers closed in the last opener", func(n int) string { return rep("<script b ", n) + "</script>" }},
		{"scripts and styles closed inside one comment", func(n int) string {
			return rep("<style><script> ", n/2) + "<!-- </style></script> -->" + rep("<!-- c --> ", n/2)
		}},
		{"script openers in style openers", func(n int) string {
			return rep("<style <script <!-- b --> ", n) + "<!-- </style></script> -->>"
		}},
		{"backslashes", func(n int) string { return rep("\\", n) }},
		{"escaped backticks", func(n int) string { return rep("\\`` ", n) }},
		{"unclosed instructions", func(n int) string { return rep("a <? b ", n) }},
		{"unclosed declarations", func(n int) string { return rep("a <!X b ", n) }},
		{"unclosed CDATA", func(n int) string { return rep("a <![CDATA[ b ", n) }},
		{"unclosed attribute value", func(n int) string { return rep("<a b=\"c\" d='e' ", n) + "f=\"" }},
		{"tags inside attribute values", func(n int) string { return rep("<a b=\"<a c='\" d='\" e=\"' ", n) }},
		{"attributes after tags in values", func(n int) string {
			return rep("<a b='<a ' ", n/2) + strings.Repeat("c ", n/4)
		}},
		{"addresses never closed", func(n int) string { return rep("<a:b@c", n) }},
		{"paragraphs of one letter", func(n int) string { return rep("a\n\n", n) }},
		{"list items", func(n int) string { return rep("- a\n", n) }},
		{"deep list, blank lines", func(n int) string { return rep("- ", n/2) + "a" + strings.Repeat("\n", n/2) }},
		{"deep list, paragraphs", func(n int) string { return rep("- ", n/2) + "a" + strings.Repeat("\n\nb", n/6) }},
		{"deep quote, blank lines", func(n int) string { return rep("> ", n/2) + "a" + strings.Repeat("\n>", n/4) }},
		{"quotes of the same depth", func(n int) string { return rep(strings.Repeat(">", 99)+"a\n", n) }},
		{"markers that could be rules", func(n int) string { return rep("- * ", n/2) + strings.Repeat("- ", n/4) + "\n" }},
		{"fences in list items", func(n int) string { return rep("- ```\n", n) }},
		{"blank lines", func(n int) string { return rep("\n", n) }},
		{"one long span", func(n int) string { return "`" + strings.Repeat(" ", n) + "` `" }},
		{"inherited quoted values", inherited("c <a t=\"`")},
		{"inherited comments", inherited("c <!-- ")},
		{"inherited comments closed after the paragraph", func(n int) string {
			return "a <!-- b\n\n" + strings.Repeat("c <!-- ", n/7) + "\n\n-->"
		}},
		{"inherited instructions", inherited("c <? ")},
		{"inherited CDATA", inherited("c <![CDATA[ ")},
		{"inherited single-quoted values", inherited("<a b='`")},
		{"inherited escaped tags", inherited("\\<a ")},
		{"escaped comments", func(n int) string { return rep("\\<!-- a --> ` ", n) }},
		{"short comments", func(n int) string { return rep("<!--> ` ", n) }},
		{"short comments closed at the end", func(n int) string { return rep("<!--> ` ", n) + "-->" }},
		{"inherited short comments", func(n int) string {
			return "a <!-- b\n\n" + strings.Repeat("c <!--> <!---> ` ", n/17) + "\n\n-->"
		}},
		{"scripts and spans in a paragraph", func(n int) string { return rep("<script>`</script> `<b>` ", n) }},
		{"comments in declarations", func(n int) string { return rep("a<!X <!--`<b>`-->`c` ", n) }},
		{"mixed openers", func(n int) string { return rep("c <!-- <? <![CDATA[ <!X <a t=\"` ", n) }},
		{"inherited mixed openers", func(n int) string {
			return "a <!-- b\n\n" + strings.Repeat("c <!-- <? <![CDATA[ <!X <a t=\"` ", n/32) + "\n\n-->"
		}},
		{"indented lines", func(n int) string { return "a\n\n" + strings.Repeat("    <b>\n", n/8) }},
		{"indented blocks", func(n int) string { return rep("a\n\n    <b>\n\n", n) }},
		{"indented backticks", func(n int) string { return "a\n\n" + strings.Repeat("    ` <b> `\n", n/12) }},
		{"lines indented by tabs", func(n int) string { return "a\n\n" + strings.Repeat("\t<\n", n/3) }},
		{"indented lines in a deep list", func(n int) string {
			return strings.Repeat("- ", 100) + "a\n\n" + strings.Repeat(strings.Repeat(" ", 204)+"<b>\n", n/208)
		}},
		{"indented lines after HTML blocks", func(n int) string { return rep("<div>\n\n    <b>\n\na\n\n    <b>\n\n", n) }},
		{"script from prose over fences", func(n int) string { return "a <script> b\n\n" + rep("```\nx\n```\n", n) + "</script>" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The small size reports a quadratic search before the large one runs.
			for _, size := range []int{5_000, 100_000} {
				text := tt.text(size) + " `a`"
				scanner := newCodeScanner(text)
				scanner.scan()
				require.LessOrEqual(t, scanner.markup.work, 10*len(text), "%d bytes", len(text))
			}
		})
	}
}

// The closing line of a fence must never open a region, wherever the fence started.
func TestStripHTMLFenceClosingLineOpensNothing(t *testing.T) {
	const tail = "\n\nText <!-- MARK --> <i title='MARK'>x</i>.\n\n```\n<KEEP>&amp;\n```\n"
	for name, fence := range map[string]string{
		"on a bullet line":           "- ```\n  a\n  ```",
		"on a number line":           "1. ```bash\n   a\n   ```",
		"deep opener, near closer":   "* a\n\n    ```bash\n    a\n   ```",
		"near opener, deep closer":   "- a\n\n  ```\n  a\n    ```",
		"ended by its list item":     "- a\n\n  ```\n  a",
		"after a line with a tag":    "<b>Example</b>\n```\na\n\nb\n```",
		"after a line break tag":     "a<br>\n<br>\n```\na\n\nb\n```",
		"after an autolink":          "<https://example.com>\n```\na\n\nb\n```",
		"after a placeholder":        "<name> is set here:\n```\na\n\nb\n```",
		"after a declaration":        "<!DOCTYPE note>\n```\na\n\nb\n```",
		"after a processing line":    "<?php echo 1 ?>\n```\na\n\nb\n```",
		"closer with no-break space": "```\na\n```\u00a0\nb\n```",
	} {
		got := stripHTML(htmlIntro + fence + tail)
		assert.NotContains(t, got, "MARK", name)
		assert.Contains(t, got, "```\n<KEEP>&amp;\n```", name)
	}
}

func TestStripHTMLMarkdownTagsHideBackticks(t *testing.T) {
	for name, text := range map[string]string{
		"attribute with >": "See <a title=\"a > `b\">x</a> <!-- MARK --> and` z",
		"autolink":         "See <https://example.com/`a> <!-- MARK --> and` z",
		"heading":          "# The `key\nText <!-- MARK --> and the` end",
		"list items":       "- don`t x (`a`)\n- use <!-- MARK -->`b` x",
	} {
		assert.NotContains(t, stripHTML(htmlIntro+"Text\n"+text), "MARK", name)
	}
}

// Only what Markdown reads as code is kept. MARK is outside code, KEEP is code.
func TestStripHTMLFollowsMarkdownBlocks(t *testing.T) {
	const mark, keep = "<b title='MARK'>", "`<i>KEEP</i>`"
	for name, text := range map[string]string{
		"fence in a quote":                    "> ```\n> <i>KEEP</i>\n> ```\n\n" + mark + "\n\n```\n<i>KEEP</i>\n```",
		"fence ended by its quote":            "> ```\n> a\n" + mark + " b\n\n" + keep,
		"fence in nested lists":               "- 1. ```\n     a\n     ```\n\nx " + mark + "\n\n" + keep,
		"fence in a list in a quote":          "> - ```\n>   a\n>   ```\n\nx " + mark + "\n\n" + keep,
		"list item indented by a tab":         "-\t```\n\ta\n\t```\n\nx " + mark + "\n\n" + keep,
		"list in a quote after a tab":         "> \t- ```\n>       a\n>       ```\n\nx " + mark + "\n\n" + keep,
		"empty list item":                     "-\n\n  ```\n  a\n  ```\n\nx " + mark + "\n\n" + keep,
		"empty list item after an item":       "- -\n\n   <u>\n- ```\n  a\n\nx " + mark + "\n\n" + keep,
		"blank line in a list item":           "- a\n\n\n  ```\n  a\n\n  b\n  ```\n\nx " + mark + "\n\n" + keep,
		"number that continues a line":        "a `b\n2. c` " + keep + " " + mark,
		"number that starts a list":           "a `b\n1. c " + mark + "`x\n\n" + keep,
		"line after an indented line":         "    a `b\nx " + mark + "c` d\n\n" + keep,
		"setext heading of equal signs":       "a `b\n===\nx " + mark + "c` d\n\n" + keep,
		"HTML block ended by its item":        "- <pre>\n  a\nx " + mark + " " + keep,
		"escaped declaration":                 "x \\<!X a `b>`" + mark + "`c`\n\n" + keep,
		"empty item, then a numbered one":     "-\n   2) a\n  <? " + mark + "\n- " + keep,
		"item that stays empty":               "-\n\n  ```\na\n  ```\n\nx " + mark + "\n\n```\n<i>KEEP</i>\n```",
		"fence indented by a tab":             "a\n\n\t```\n\nx " + mark + "\n\n```\n<i>KEEP</i>\n```",
		"item that starts with indented code": "-      a\n\n    ```\n    <i>KEEP</i>\n    ```\n\nx " + mark,
		"setext heading":                      "a `b\n---\nx " + mark + "c` d\n\n" + keep,
		"thematic break":                      "a `b\n* * *\nx " + mark + "c` d\n\n" + keep,
		"quote after a line":                  "a `b\n> x " + mark + "c` d\n\n" + keep,
		"span over quoted lines":              "> a `b\n> c` " + mark + " " + keep,
		"line that continues a quote":         "> a `b\nc` " + mark + " " + keep,
		"declaration over quoted lines":       "> a <!X\n> `b> " + mark + "` x\n\n" + keep,
		"closing raw tag on its line":         "x\n\n</pre>\n```\na\n\nb\n```\n\nx " + mark + "\n\n" + keep,
		"empty raw tag on its line":           "x\n\n<pre/>\n```\na\n\nb\n```\n\nx " + mark + "\n\n" + keep,
		"tag line in a paragraph":             "x\n<u>\n```\na\n```\nx " + mark + "\n\n" + keep,
		"block name in a paragraph":           "x `a\n<hr>\n" + mark + "` x\n\n" + keep,
		"CDATA block":                         "<![CDATA[\n\n`a ]]>\nx " + mark + "b` x\n\n" + keep,
		"instruction in a line":               "x <?a > `b?> " + mark + "` x\n\n" + keep,
		"CDATA in a line":                     "x <![CDATA[ > `b]]> " + mark + "` x\n\n" + keep,
		"mail address":                        "x <a`b@c.d> " + mark + "` x\n\n" + keep,
		"escaped tag":                         "x \\<u title='`b'> " + mark + "` x\n\n" + keep,
		"quoted value that never ends":        "x <u t='```> ```" + mark + " ```\n\n" + keep,
		"spaces inside single backticks":      "x ` a `" + mark + "`b` " + keep,
		"tag in a value of a tag":             "x <u t=\"<u s='`\" v=\"' > `\"> " + mark + "` x\n\n" + keep,
		"space after a quote marker":          ">    ```\n>    <i>KEEP</i>\n>    ```\n\nx " + mark,
		"blank line ends a quote":             "> ```\n> a\n\n> " + mark + "\n> ```\n\n" + keep,
		"blank line keeps an item open":       "-   > a\n\n    ```\n    <i>KEEP</i>\n    ```\n\nx " + mark,
		"number with leading zeros":           "a `b\n01. c " + mark + "`x\n\n" + keep,
		"empty item in a paragraph":           "a `b\n*\nc <i>KEEP</i>` " + mark,
		"item on a lazy line":                 "> a `b\n2. c " + mark + "`x\n\n" + keep,
		"comment block":                       "<!-- a --> `" + mark + "`\n\n" + keep,
		"instruction block":                   "<?a ?> `" + mark + "`\n\n" + keep,
		"declaration block":                   "<!X a> `" + mark + "`\n\n" + keep,
		"tag line block":                      "<u>\n`" + mark + "`\n\n" + keep,
		"self-closing tag":                    "x <u a=\"`\"/> " + keep + " " + mark,
		"backtick in a fence info string":     "```a`b\n" + mark + "\n````\n\n" + keep,
		"closing line four columns deep":      "```\na\n    ```\n```\n\nx " + mark + "\n\n```\n<i>KEEP</i>\n```",
		"tag line after a rule":               "---\n<u>\n- a`" + mark + "`\n\n" + keep,
		// Markup that crosses a blank line is removed whole. Markdown still reads the
		// blocks under it, so a fence that opens there ends at its own closing line.
		"comment from a span with a space":      "Text `a <!-- b ` c.\n\n```go\nx := \"-->\"\n```\n\nText <!-- MARK --> here.\n\n```\n<i>KEEP</i>\n```",
		"comment from prose":                    "An HTML comment starts with <!-- and ends later.\n\n```html\n<p>a</p> -->\n```\n\nText <!-- MARK --> here.\n\n```\n<i>KEEP</i>\n```",
		"script from prose":                     "Embed it with <script> as shown.\n\n```html\n<script src=\"a.js\"></script>\n```\n\nText " + mark + "x</b> here.\n\n```\n<i>KEEP</i>\n```",
		"style from prose":                      "Style it with <style> as shown.\n\n```css\n</style>\n```\n\nText " + mark + "x</b> here.\n\n```\n<i>KEEP</i>\n```",
		"attributes over a blank line":          "x <u title='a\n\n```\nb'>\n```\n\nText " + mark + "x</b> here.\n\n```\n<i>KEEP</i>\n```",
		"comment from an interrupted paragraph": "x <!-- a\n# b\n\n- ```\n  -->\n  ```\n\nText " + mark + "x</b> here.\n\n```\n<i>KEEP</i>\n```",
		"comment from a quote":                  "> <!-- a\n\n<!-- b --> `" + mark + "y</b>`\n\n" + keep,
		"script in a comment from a block":      "<div>\n<!-- a\n\nb <script> --> " + keep + " x </script> " + mark,
		"script in a comment from prose":        "A <!-- b\n\nc <script> --> " + keep + " x </script> " + mark,
		"escaped script in a comment":           "A <!-- b\n\nc \\<script> --> " + keep + " x </script> " + mark,
		"backticks in a comment from prose":     "A <!-- b\n\nc `d --> e`" + mark + "`x`\n\n" + keep,
		"HTML block in a comment from prose":    "x <!-- a\n\n<div> <script>\n-->\n\n" + keep + " </script> " + mark,
	} {
		t.Run(name, func(t *testing.T) {
			got := stripHTML(htmlIntro + text)
			assert.NotContains(t, got, "MARK")
			assert.Contains(t, got, "<i>KEEP</i>")
			assert.Equal(t, strings.Count(text, "<i>KEEP</i>"), strings.Count(got, "<i>KEEP</i>"))
		})
	}
}

// Markup from an earlier block hides nothing from Markdown, but markup that starts
// in the paragraph still does, and the backticks after it pair as Markdown pairs them.
func TestStripHTMLMarkupInTheSameParagraph(t *testing.T) {
	got := stripHTML("w <br> x <a <!-- > MARK ` --> href='MARK'> x `</script>KEEP` x")
	assert.NotContains(t, got, "MARK")
	assert.Contains(t, got, "`</script>KEEP`")
}

// A paragraph that starts inside markup from an earlier block still holds the
// inline HTML that Markdown reads in it, which hides the backticks inside it.
func TestStripHTMLReadsInlineHTMLInsideEarlierMarkup(t *testing.T) {
	const comment, script = "An HTML comment starts with <!-- in prose.\n\n", "Embed it with <script> as shown.\n\n"
	for name, text := range map[string]string{
		"tag value that holds a comment end": htmlIntro + comment + "See <a title=\"-->`\"><i>MARK</i>` here.",
		"tag value that holds a backtick":    htmlIntro + comment + "See <a title=\"` -->\"> `x`<i>MARK</i>` end.",
		"comment in a script from prose":     script + "Text <!-- ` --> </script> `x`<i>MARK</i>` end.",
		"instruction":                        htmlIntro + comment + "See <? -->`?><i>MARK</i>` here.",
		"CDATA section":                      htmlIntro + comment + "See <![CDATA[ -->`]]><i>MARK</i>` here.",
		"tag value that holds a script end":  script + "See <a title=\"</script>`\"><i>MARK</i>` here.",
		"autolink":                           htmlIntro + comment + "See <http://a.b/`> --> `x`<i>MARK</i>` end.",
		"declaration":                        htmlIntro + comment + "See <!X ` > --> `x`<i>MARK</i>` end.",
		"comment of two dashes":              htmlIntro + comment + "See <!--> `x --> `<i>MARK</i>` end.",
		"quote":                              htmlIntro + "> Starts with <!-- in prose.\n>\n> See <a title=\"-->`\"><i>MARK</i>` here.",
	} {
		t.Run(name, func(t *testing.T) {
			assert.NotContains(t, stripHTML(text), "<i>MARK</i>")
		})
	}
	t.Run("escaped tag", func(t *testing.T) {
		text := htmlIntro + comment + "See \\<a title=\"` -->\"> `x`<i>MARK</i>` end."
		assert.Contains(t, stripHTML(text), "`<i>MARK</i>`")
	})
}

// Where Markdown ends a comment, script or style before the passes do, it reads the
// backticks in the rest of it, so later ones in the paragraph open no code.
func TestStripHTMLReadsMarkdownInsideRemovedMarkup(t *testing.T) {
	for name, text := range map[string]string{
		"script":                   "x <script> `a</script> `<b>MARK</b>` y",
		"style":                    "x <style> `a</style> `<b>MARK</b>` y",
		"escaped comment":          "x \\<!-- `a --> `<b>MARK</b>` y",
		"escaped script":           "x \\<script> `a</script> `<b>MARK</b>` y",
		"comment of two dashes":    "x <!--> `a --> `<b>MARK</b>` y",
		"comment of three dashes":  "x <!---> `a --> `<b>MARK</b>` y",
		"comment in a declaration": "- a<!X <!--`<b>`-->`<b>MARK</b>`",
		"script on a later line":   "x\n<b>y</b> <script> `a\n</script> `<b>MARK</b>` y",
		"script from a tag value":  "x <a t=\"<script> `\"> `a</script> `<b>MARK</b>` y",
		"script after a code span": "x `<b>a` <script> `b</script> `<b>MARK</b>` y",
	} {
		t.Run(name, func(t *testing.T) {
			got := stripHTML(htmlIntro + text)
			assert.Contains(t, got, "MARK")
			assert.NotContains(t, got, "<b>MARK")
			assert.NotContains(t, got, "MARK</b>")
		})
	}
	for name, text := range map[string]string{
		"comment":                        "x <!-- `a --> `<b>KEEP</b>` y",
		"comment over two lines":         "x <!-- `a\n--> `<b>KEEP</b>` y",
		"comment in a spaced code span":  "x ` <!-- a --> ` `<b>KEEP</b>` y",
		"script in a tag value":          "x <a t=\"<script>`</script>\"> `<b>KEEP</b>` y",
		"script in an earlier paragraph": "x <script> `a</script> y\n\nz `<b>KEEP</b>` y",
		"script after the code":          "x `<b>KEEP</b>` <script> `a</script> y",
		"fence under a script":           "x <script> `a</script> y\n```\n<b>KEEP</b>\n```",
	} {
		t.Run("keeps code with "+name, func(t *testing.T) {
			assert.Contains(t, stripHTML(htmlIntro+text), "<b>KEEP</b>")
		})
	}
}

// The passes remove markup that crosses a blank line whole, also where Markdown
// reads a fence under it, as they did before code was kept.
func TestStripHTMLRemovesMarkupThatCrossesBlocks(t *testing.T) {
	got := stripHTML(htmlIntro + "x <!-- a\n\n```\n--> <b title='MARK'>\n```\n\n```\n<i>KEEP</i>\n```")
	assert.NotContains(t, got, "MARK")
	assert.Contains(t, got, "```\n<i>KEEP</i>\n```")
}

// Indented code is kept in text that holds a backtick or a "~~~" fence, if a block that
// is neither indented nor a closed fence comes before it, after the last HTML block.
func TestStripHTMLKeepsIndentedCode(t *testing.T) {
	const intro = "Install<br>\n\nRun `make` first.\n\n"
	const block = "<div id=\"app\">&amp;</div>"
	for name, tt := range map[string]struct{ text, want string }{
		"after a code span":            {intro + "    " + block + "\n\nDone.", "    " + block + "\n\nDone."},
		"before a code span":           {"Install<br>\n\n    " + block + "\n\nRun `make`.", "    " + block + "\n\nRun `make`."},
		"with a tilde fence":           {"Install<br>\n\n    " + block + "\n\n~~~\na\n~~~", "    " + block + "\n\n~~~"},
		"indented by a tab":            {intro + "\t" + block + "\n\nDone.", "\t" + block + "\n\nDone."},
		"blank line between lines":     {intro + "    <b>&lt;\n\n    " + block, "    <b>&lt;\n\n    " + block},
		"blank line after a CRLF":      {intro + "    <b>&lt;\r\n\r\n    " + block, "    " + block},
		"deeper second line":           {intro + "    <ul>\n      <li>&amp;</li>\n    </ul>", "    <ul>\n      <li>&amp;</li>\n    </ul>"},
		"after a heading":              {intro + "# Page\n    " + block, "# Page\n    " + block},
		"after a setext heading":       {intro + "Page\n===\n    " + block, "===\n    " + block},
		"after a fence":                {intro + "```\na\n```\n    " + block, "```\n    " + block},
		"in a quote":                   {intro + "> a\n>\n>     " + block, ">     " + block},
		"in a list item":               {intro + "- a\n\n      " + block, "      " + block},
		"first in a list item":         {intro + "-     " + block, "-     " + block},
		"after an HTML block and text": {intro + "<div>\n\n    <p>x</p>\n\n</div>\n\nText\n\n    " + block, "Text\n\n    " + block},
		"holding a comment opener":     {intro + "    <!-- a\n\nText <i>b</i> -->", "    <!-- a\n\nText b -->"},
		"at the end of the text":       {intro + "    " + block, "    " + block},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, stripHTML(tt.text), tt.want)
		})
	}
	for name, text := range map[string]string{
		"line that continues a paragraph":              intro + "Text\n    <b>MARK</b>",
		"line that continues a quote":                  intro + "> Text\n    <b>MARK</b>",
		"second paragraph of a list item":              intro + "- a\n\n    <b>MARK</b>",
		"paragraph of a nested list item":              intro + "- a\n  - b\n\n    <b>MARK</b>",
		"three spaces":                                 intro + "   <b>MARK</b>",
		"tags after an HTML block":                     intro + "<div>\n\n    <b>MARK</b>\n\n</div>",
		"second tag after an HTML block":               intro + "<div>\n\n    <i>a</i>\n\n    <b>MARK</b>\n\n</div>",
		"page that begins with indentation":            "    <div>\n\n    <b>MARK</b>\n\n    </div>\n\nRun `make`.",
		"tags after a comment that holds a blank line": "<div>\n  <!-- `a`\n\n  b -->\n\n    <b>MARK</b>\n</div>",
		"tags after an HTML block and a closed fence":  "<hr>\n\n```\na\n```\n\n    <b>MARK</b>",
		"text without a backtick or fence":             "Install<br>\n\n    <b>MARK</b>\n\nDone.",
	} {
		t.Run("removes the markup of a "+name, func(t *testing.T) {
			got := stripHTML(text)
			assert.Contains(t, got, "MARK")
			assert.NotContains(t, got, "<b>MARK")
			assert.NotContains(t, got, "MARK</b>")
		})
	}
	t.Run("removes a comment that started earlier", func(t *testing.T) {
		got := stripHTML(intro + "Text <!-- a\n\n    <b>MARK</b> --> b")
		assert.NotContains(t, got, "MARK")
		assert.Contains(t, got, "Text  b")
	})
	t.Run("ends a script that started earlier", func(t *testing.T) {
		got := stripHTML(intro + "Text <script>a()\n\n    </script> b")
		assert.NotContains(t, got, "script")
		assert.NotContains(t, got, "a()")
		assert.Contains(t, got, "Text  b")
	})
	t.Run("keeps a declared document as HTML", func(t *testing.T) {
		assert.NotContains(t, stripHTML("<!doctype html>\n"+intro+"    <b>MARK</b>"), "<b>")
	})
}
