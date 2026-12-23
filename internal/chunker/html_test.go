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

func TestStripHTMLKeepsCellsApart(t *testing.T) {
	for _, tt := range []struct{ name, input, want string }{
		{"row", "<table><tr><th>Plan</th><th>Users</th><th>Price</th></tr><tr><td>Basic</td><td>10</td><td>20 EUR</td></tr></table>", "Plan Users Price\n\nBasic 10 20 EUR"},
		{"attributes and case", `<TR><TD ALIGN="right">2024</TD><Td>150</Td><td class='n'>7</td ></TR>`, "2024 150 7"},
		{"no closing tags", "<tr><td>1<td>2<tr><td>3<td>4", "1 2\n\n3 4"},
		{"no letters between", "<tr><td>薬</td><td>10</td><td>20</td></tr>", "薬 10 20"},
		{"separate lines", "<tr>\n  <td>Basic</td>\n  <td>10</td>\n</tr>", "Basic 10"},
		{"definitions", "<dl><dt>Weight</dt><dd>5 kg</dd><dt>Height</dt><dd>2 m</dd></dl>", "Weight 5 kg Height 2 m"},
		{"options", "<select><option>10</option><option value=20>20</option></select>", "10 20"},
		{"markup in cells", "<tr><td><b>1</b></td><td><a href='#'>2</a></td></tr>", "1 2"},
		{"declared document", "<html><table><tr><td>10</td><td>20</td></tr></table>", "10 20"},

		{"comparison", "<tr><td>if a <b</td><td>12 mg</td><td>dose > 5</td></tr>", "if a <b 12 mg dose > 5"},
		{"comparison on separate lines", "<tr>\n<td>x <p</td>\n<td>7</td>\n<td>8</td>\n<td>y > 2</td>\n</tr>", "x <p 7 8 y > 2"},
		{"comparison in a paragraph", "<tr><td><p>a <b</p></td><td></td><td>7</td><td>c > 5</td></tr>", "a <b\n\n| 7 c > 5"},
		{"comparison without closing tags", "<tr><td>a <b<td>7<tr><td>c > 5", "a <b 7\n\nc > 5"},
		{"comparison in definitions", "<dt>rule: q <s</dt><dd>limit 40</dd><dt>r > 1</dt>", "rule: q <s limit 40 r > 1"},
		{"terms", "<dt>10</dt><dt>20</dt><dd>x</dd>", "10 20 x"},

		{"empty cell", "<tr><td>Basic</td><td></td><td>20 EUR</td></tr>", "Basic | 20 EUR"},
		{"empty cells", "<tr><td>1</td><td></td><td></td><td>2</td></tr>", "1 | | 2"},
		{"empty first cell", "<tr><th></th><th>Users</th></tr>", "| Users"},
		{"empty last cell", "<tr><td>1</td><td></td></tr><tr><td>2</td></tr>", "1\n\n2"},
		{"empty cell on its own line", "<tr>\n<td>1</td>\n<td>\n\n</td>\n<td>2</td>\n</tr>", "1 | 2"},
		{"cell of spaces", "<tr><td>1</td><td>&nbsp; &#160;</td><td>2</td></tr>", "1 | 2"},
		{"cell with a comment", "<tr><td>1</td><td><!-- none --></td><td>2</td></tr>", "1 | 2"},
		{"cell tag with code stays text", "x <td a=`<`></td><td>2</td>", "x <td a=`<`> 2"},
		{"cell with an image", "<tr><td><img src='a.png'></td><td>2</td></tr>", "2"},
		{"empty cells to the end", "<table><tr><td>Total</td><td></td><td></td></tr></table>", "Total"},
		{"empty cells before an image", "<tr><td>Total</td><td></td><td><img src='a.png'></td></tr>", "Total"},
		{"only empty cells", "<table><tr><th></th><th></th></tr><tr><td></td><td>&nbsp;</td></tr></table>", ""},
		{"empty cells of the row before", "<tr><td>1</td><td></td></tr><tr><td></td><td>2</td></tr>", "1\n\n| 2"},
		{"text after the cells", "<tr><td>1</td><td></td> note", "1 note"},
		{"empty cell without a closing tag", "<tr><td>Pro<td><td>90 EUR", "Pro | 90 EUR"},
		{"self-closing cells", "<tr><td>Pro</td><td/><td /><td>90 EUR</td></tr>", "Pro | | 90 EUR"},
		{"cell of a line break", "<tr><td>1</td><td><br></td><td>2</td></tr>", "1 | 2"},
		{"cells of empty elements", "<tr><td>1</td><td><span></span></td><td><b> </b></td><td>2</td></tr>", "1 | | 2"},
		{"cell of an empty paragraph", "<tr><td>1</td><td><p>&nbsp;</p></td><td>2</td></tr>", "1 |\n\n2"},
		{"table section", "<table><tr><td>1</td><td></td><tbody><td>2</td></table>", "1 2"},
		{"table in a cell", "<tr><td></td><td><table><tr><td></td><td>1</td></tr></table></td><td></td><td>2</td></tr>", "|\n\n| 1\n\n| 2"},
		{"text before an empty table in a cell", "<tr><td>1<table><tr><td></td></tr></table></td><td>2</td></tr>", "1\n\n2"},
		{"unclosed table in a cell", "<tr><td></td><td><table><tr><td>1", "|\n\n1"},
		{"image between an empty cell and a text", "<tr><td>1</td><td></td><td><img src='a.png'></td><td>2</td></tr>", "1 | 2"},
		{"empty table in a cell", "<tr><td>1</td><td><table><tr><td></td></tr></table></td></tr>", "1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, textutil.NormalizeForIngest(stripHTML(tt.input)))
		})
	}
}

func TestStripHTMLKeepsSectionsApart(t *testing.T) {
	for _, tag := range []string{
		"address", "aside", "blockquote", "caption", "center", "details", "dialog", "dl", "fieldset", "figcaption", "figure",
		"form", "hgroup", "legend", "main", "menu", "nav", "optgroup", "pre", "search", "summary", "title",
	} {
		first, second := "<"+tag+" open>10</"+tag+">", "<"+strings.ToUpper(tag)+" class='x' open>20</"+strings.ToUpper(tag)+">"
		assert.Equal(t, "10\n\n20\n\n30", textutil.NormalizeForIngest(stripHTML(first+second+"30")), tag)
	}
	for _, tt := range []struct{ name, input, want string }{
		{"question", "<details><summary>Can I return it?</summary>Yes</details>", "Can I return it?\n\nYes"},
		{"comparison", "<summary>a <b</summary>12 mg <pre>c > 5</pre>", "a <b\n\n12 mg\n\nc > 5"},
		{"rule", "<b>10</b><hr>20<hr/>30", "10\n\n20\n\n30"},
		{"name as a word", "<br>Write <summary of the issue> and <title> here.", "Write <summary of the issue> and here."},
		{"buttons", "<button>Save</button><button>Cancel</button>", "Save Cancel"},
		{"button before other markup", "<button>Save</button> 5<b>0</b>", "Save 50"},
		{"label", "<label>Price</label>$20", "Price $20"},
		{"label and number", "<label>10</label><input><label>20</label>", "10 20"},
		{"button in a sentence", "Press (<button>Save</button>), <button>Exit</button>.", "Press (Save), Exit."},
		{"label as a word", "<br>Press<label>Save", "PressSave"},
		{"label and script", "<label>10<sup>6</sup></label>N and x<label><sup>2</sup></label>", "10^6 N and x^2"},
		{"code", "<br>\n\n`<pre>a</pre>b`", "`<pre>a</pre>b`"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, textutil.NormalizeForIngest(stripHTML(tt.input)))
		})
	}
}

func TestStripHTMLAddsNoSpaceAtTheEnds(t *testing.T) {
	for _, tag := range []string{"button", "label", "pre", "summary"} {
		assert.Equal(t, "x", stripHTML("<"+tag+">x</"+tag+">"), tag)
	}
	assert.Equal(t, "a \n\nb", stripHTML("<pre>a</pre> <pre>b</pre>"))
	assert.Equal(t, "a \n\nb", stripHTML("<pre>a</pre> <img></tr>b"))
	assert.Equal(t, "a \n", stripHTML("<pre>a</pre> <br>"))
	assert.Equal(t, "a\n\n b\n\nc\n \nd", stripHTML("<pre>a\n\n</pre> <pre>b</pre>\n\n<pre>c\n \n</pre>d"))
}

func TestStripHTMLReadsTableTagNames(t *testing.T) {
	for _, tag := range []string{"tr", "thead", "tbody", "tfoot"} {
		for _, edge := range []string{"<" + tag + ">", "</" + tag + ">"} {
			assert.Equal(t, "1 2", strings.Join(strings.Fields(stripHTML("<table><td>1</td><td></td>"+edge+"<td>2</td>")), " "), edge)
		}
	}
	for _, tag := range []string{"img", "svg", "picture", "video", "audio", "canvas", "iframe", "object", "embed", "input"} {
		for _, content := range []string{"<" + tag + ">", "<" + strings.ToUpper(tag) + " a='b'/>"} {
			assert.Equal(t, "2", strings.TrimSpace(stripHTML("<tr><td>"+content+"</td><td>2</td></tr>")), content)
		}
		assert.Equal(t, "| 2", strings.Join(strings.Fields(stripHTML("<tr><td></"+tag+"></td><td>2</td></tr>")), " "), tag)
	}
}

func TestStripHTMLKeepsScriptDigitsApart(t *testing.T) {
	for _, tt := range []struct{ input, want string }{
		{"<p>The limit is 50<sup>1</sup> mg per day.</p>", "The limit is 50^1 mg per day."},
		{"<p>The load is 3 x 10<sup>6</sup> N.</p>", "The load is 3 x 10^6 N."},
		{"10<sup>-19</sup> and 10<sup>&minus;9</sup> and s<SUP class=x>\u22121</SUP>", "10^-19 and 10^\u22129 and s^\u22121"},
		{"amd64<sup>1, 3</sup>, a word.<sup>2</sup>", "amd64^1, 3, a word.^2"},
		{"<b>10</b><sup><a href='#n'>1</a></sup>", "10^1"},
		{"word<sup>1</sup><sup>2</sup>", "word^1^2"},
		{"10<sup><sub>6</sub></sup>", "10^6"},
		{"1010<sub>2</sub>", "1010_2"},
		{"10<sup>6</sup>5 and H<sub>2</sub>0", "10^6 5 and H2 0"},
		{"x<sub>1</sub><sup>2</sup>", "x1^2"},
		{"`f`<sup>1</sup>", "`f`^1"},
		{"<html>10<sup>6</sup>", "10^6"},

		{"x<sup>1</sup> 5<b>0</b> mg", "x^1 50 mg"},
		{"10<sup>+3</sup> and 10<sup>&plusmn;3</sup>", "10^+3 and 10^\u00B13"},
		{"10&#0000000032;<sup>6</sup>", "10 6"},

		{"H<sub>2</sub>O and CO<sub>2</sub>", "H2O and CO2"},
		{"1<sup>st</sup>, 2<sup>e</sup>, Name<sup>TM</sup>", "1st, 2e, NameTM"},
		{"word<sup>[1]</sup> and <sup>4</sup>&frasl;<sub>5</sub>", "word[1] and 4\u20445"},
		{"<sup>1</sup> A note", "1 A note"},
		{"10 <sup>6</sup>, 10&nbsp;<sup>6</sup>, 10<sup> 6</sup>", "10 6, 10 6, 10 6"},
		{"10^<sup>6</sup>", "10^6"},
		{"<td>10</td><td><sup>1</sup> note</td>", "10 1 note"},
		{"<p>10</p><sup>1</sup> note", "10\n\n1 note"},
		{"10<sup></sup> kg <superb>1</superb>", "10 kg 1"},
	} {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, tt.want, textutil.NormalizeForIngest(stripHTML(tt.input)))
		})
	}
}

func TestStripHTMLKeepsCellAndScriptTagsInCode(t *testing.T) {
	for _, code := range []string{
		"`<td>1</td><td></td><td>2</td>`", "`10<sup>6</sup>`",
		"```html\n<tr><td>1</td><td></td><td>2</td></tr>\n10<sup>6</sup>\n```",
	} {
		assert.Equal(t, strippedIntro+code, stripHTML(htmlIntro+code))
	}
}

func TestChunksKeepCellsAndScriptsApart(t *testing.T) {
	const input = "# Plans\n\n<table>\n<tr><td>Basic</td><td>10</td><td>20 EUR</td></tr>\n" +
		"<tr><td>Pro</td><td></td><td>90 EUR<sup>1</sup></td></tr>\n</table>\n\n10<sup>6</sup> units\nper year"
	const want = "# Plans\n\nBasic 10 20 EUR\n\nPro | 90 EUR^1\n\n10^6 units per year"
	chunks, err := NewChunker(512, 64).ChunkForEmbeddingWithLineBoundaries(t.Context(), domain.DocumentID("cells"), input, nil)
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	assert.Equal(t, want, chunks[0].Text)
	lineBreak := strings.Index(want, " per year")
	assert.Contains(t, chunks[0].SourceLineBoundaries, domain.SourceLineBoundary{Offset: lineBreak, Kind: domain.SourceLineBreak})
	assert.True(t, domain.ValidateSourceLineBoundaries(chunks[0].Text, chunks[0].SourceLineBoundaries))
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

func TestStripHTMLKeepsTextAfterComparisons(t *testing.T) {
	for _, tt := range []struct{ name, input, want string }{
		{"list", "# Rules\n\n<ul>\n<li>if a <b</li>\n<li>give 12 mg</li>\n<li>stop when c > 5</li>\n</ul>", "# Rules\n\nif a <b\n\ngive 12 mg\n\nstop when c > 5"},
		{"paragraphs", "<p>a <b</p><p>5 > 3</p>", "a <b\n\n5 > 3"},
		{"line breaks", "if a <b<br>12 mg<br>dose > 5", "if a <b 12 mg dose > 5"},
		{"headings", "<h2>x <i</h2>\n<h3>7</h3>\n<h2>y > 2</h2>", "x <i\n\n7\n\ny > 2"},
		{"rows", "<table><tr><td>q <s<tr><td>7<tr><td>r > 1</table>", "q <s\n\n7\n\nr > 1"},
		{"no closing tags", "<p>a <b<p>7<p>c > 5", "a <b\n\n7\n\nc > 5"},
		{"empty blocks", "<div>a <b<p></p><br/></div><div>c > 5</div>", "a <b\n\nc > 5"},
		{"declared document", "<html><p>a <b</p><p>5 > 3</p></html>", "a <b\n\n5 > 3"},
		{"next to code", "Text `<p>` a <b<br>12 mg `x`<br>5 > 3", "Text `<p>` a <b 12 mg `x` 5 > 3"},
		{"spaced comparison", "<p>a < b</p><p>x <y</p><p>5 > 3</p>", "a < b\n\nx <y\n\n5 > 3"},
		{"tag in a tag", "Text <a <p> href='x'>link</a>", "Text <a\n\nhref='x'>link"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, textutil.NormalizeForIngest(stripHTML(tt.input)))
		})
	}
	for _, tag := range []string{
		"p", "div", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "table", "ul", "ol", "section", "article", "header", "footer",
	} {
		for _, edge := range []string{"<" + tag + ">", "</" + strings.ToUpper(tag) + ">", "<" + tag + " class='x'/>"} {
			assert.Equal(t, "a <b\n\n5 > 3", stripHTML("<i></i>a <b"+edge+"5 > 3"), edge)
		}
	}
	for _, edge := range []string{"<br>", "</br>", "<BR clear='all' />"} {
		assert.Equal(t, "a <b\n5 > 3", stripHTML("a <b"+edge+"5 > 3"), edge)
	}
	chunks := NewChunker(512, 64).Chunk(domain.DocumentID("rules"), "<ul>\n<li>if a <b</li>\n<li>give 12 mg</li>\n<li>stop when c > 5</li>\n</ul>")
	require.Len(t, chunks, 1)
	assert.Contains(t, chunks[0].Text, "give 12 mg")
}

func TestStripHTMLKeepsMarkdownAfterComparisons(t *testing.T) {
	for _, tt := range []struct{ name, input string }{
		{"list items", "# Rules\n\n- if a <b\n- give 12 mg\n- stop when c > 5\n"},
		{"paragraphs", "If a <b\n\nGive 12 mg.\n\nStop when c > 5.\n"},
		{"words only", "If a <b\n\ngive aspirin and stop when c > 5"},
		{"one line", "if a <b and c > 5"},
		{"table row", "| a <b | c > 5 |\n|---|---|\n| x <i | y > 2 |"},
		{"quote", "> if a <b\n> then c > 5"},
		{"quote in a list", "1. > if a <b\n   >\n   > then c > 5"},
		{"assignment of a known name", "If a <b\n\nid = 7 > 5"},
		{"attribute of another element", "If a <b\n\nrequired > 5 or open > 3"},
		{"hyphen", "If a <b\n\nhalf-life > 5"},
		{"assignment", "for a <b\nc = 7 > d and e=5 > 3"},
		{"names beside a value", "a <b and c=\"5\" > 3 or a <b href=5 and c > 3"},
		{"longer names", "x <time and y > 5; x <table @user > 5; x <input localhost:80 > 5; x <data y = 5 and z > 3"},
		{"braces", "a <b\n{1, 2} > c"},
		{"punctuation", "a <b, c > 5; a <b (c > 5); a <b\n(c) > 5; a <b\n12 > 5"},
		{"unfinished quote", "a <b x=\"then give 12 mg if c > 5"},
		{"entity", "if a <b write &lt; and if c > 5 write &gt;"},
		{"code", "if a <b then use `c > 5` and `x<i>` now"},
		{"code as a value", "if a <b x=`c > 5` or a <b x=\"`c > 5` now"},
		{"fence", "if a <b\n\n~~~\nc > 5 <i>\n~~~\n"},
		{"indented code", "if a <b then `c`\n\n    c > 5 <i>\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.input, stripHTML(tt.input))
			assert.Equal(t, strippedIntro+tt.input, strings.NewReplacer("write < and", "write &lt; and", "write >", "write &gt;").Replace(stripHTML(htmlIntro+tt.input)))
			chunks := NewChunker(512, 64).Chunk(domain.DocumentID("rules"), tt.input)
			require.Len(t, chunks, 1)
			assert.Equal(t, textutil.NormalizeForIngest(tt.input), chunks[0].Text)
		})
	}
}

// An empty cell gets a "|" and loses the white space behind it, with its line breaks. The
// tags are read in the text as it was, so a tag at the start of a line stays a tag
// whether or not an empty cell stands before it, also in a Markdown quote, where a name
// before a line break and ">" is text.
func TestStripHTMLReadsTagsAtQuoteSignsAfterEmptyCells(t *testing.T) {
	for _, tt := range []struct{ name, input, want string }{
		{"heading cell", "> <td>\n<TH\n> 5 <td>6", "> | 5 6"},
		{"cell", "> <td>\n<TD\n> 5 <td>6", "> | 5 6"},
		{"empty cell with a slash", ">><td/>\n<TH\n>>", ">> | >"},
		{"paragraph", "> <td/>\n<P\n> <td>6", "> |\n\n6"},
		{"list item", "> <td/>\n<LI\n> <td>6", "> |\n\n6"},
		{"several empty cells", "> <td>\n<td/>\n<td>  \n<TH\n> 5 <td>6", "> | | | 5 6"},
		{"quote in a quote", "> > <td>\n<TH\n> > 5 <td>6", "> > | > 5 6"},
		{"line ends of Windows", "> <td>\r\n<TH\r\n> 5 <td>6", "> | 5 6"},
		{"after two cells", "> <td>\n<TH\n> 5 <td>\n<TH\n> 6", "> | 5 | 6"},
		{"list after the cell", "> <td>\n<TH\n> <ol><li>x</li><li>y</li></ol> <td>6", "> |\n\n1. x\n\n2. y\n\n6"},
		{"table in Markdown", "# Prices\n\n> <table><tr><td>\n<TH\n> 5</th></tr></table>", "# Prices\n\n>\n\n| 5"},
		{"declared document", "<!DOCTYPE html>\n<p>> <td>\n<TH\n> 5 <td>6", "<!DOCTYPE html>\n\n> | 5 6"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := stripHTML(tt.input)
			assert.NotContains(t, got, "<TH")
			assert.NotContains(t, got, "<TD")
			assert.NotContains(t, got, "<P")
			assert.NotContains(t, got, "<LI")
			assert.Equal(t, tt.want, textutil.NormalizeForIngest(got))
		})
	}
	for _, tt := range []struct{ name, input string }{
		{"name on the quote line", "> <td> <TH\n> 5 <td>6"},
		{"quote after the cell", "<td>\n<td>a\n> if a <b\n> then c > 5"},
		{"code after the cell", "> <td>\n```\n<TH\n>\n```\n<td>6"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Contains(t, stripHTML(tt.input), "<")
		})
	}
}

func TestStripHTMLRemovesTagsWithAttributes(t *testing.T) {
	for _, tag := range []string{
		"<iframe\n  src='x'\n\n  width=\"5\"\n\n  allowfullscreen>", "<td nowrap>", "<TD NOWRAP align=center>", "<p hidden>",
		"<input type=checkbox checked disabled/>", "<a href=/a/b?c=d>", "<a href=/a/>", "<a href = 'x' >", "<p class=x id=y>",
		"<img alt='a > b' src=x>", "<img alt=\"use `x`\" / >", "<a href=\"x\"\">", "<a href=\"x\"class='y'>", "<a href=\"#x>",
		"<div data-open>", "<div b-t8plk12apk>", "<a b-t8plk12apk href='x'>", "<div {...props}>", "<div {% if x %}hidden{% endif %}>",
		"<b title='x' {y}>", "<span\n  ><b\n  >", "<div style={{ width: 5 }}>", "<time datetime=2026>", "<my-tag flag other></my-tag>",
		"<Tab value='x' default></Tab>", "<a on:click='x' @y='z' [q]=\"r\">", "</p >", "<br/>", "<br clear=all/>",
		"<a href=/x onclick=go()>", "<p onclick=go()>", "<b onmouseover=go()>", "<img src=x onerror>", "<img src=x alt>",
		"<iframe sandbox src=\"x\">", "<table border>", "<input type=\"text\" value>", "<div class id=\"x\">", "<a class href=\"y\">",
		"<a href=/x tabindex=0 role=button hreflang=en itemprop=url>", "<q cite=/x>", "<a href=\"x\" download>",
		"<ng-template #loading></ng-template>", "<template #header>", "<Demo locale=\"en\" client:visible />",
		"<button title aria-checked='false'>", "<span class='x' tooltip>", "<div x-transition:enter.opacity>",
	} {
		assert.Equal(t, "x y", strings.Join(strings.Fields(stripHTML("<i></i>x "+tag+" y")), " "), tag)
	}
	assert.Equal(t, "> x  id='b'>y", stripHTML("> x <a href='a'\n> id='b'>y"))
	for _, start := range []string{"", "<html>"} {
		for _, tag := range []string{"<img src='y'\n  >", "<i\n  >"} {
			got := stripHTML(start + "<b>A</b\n  > " + tag + "\n  Results when c > 5")
			assert.Equal(t, "A Results when c > 5", strings.Join(strings.Fields(got), " "), start+tag)
		}
	}
	for _, text := range []string{
		"<Tab flag, other>", "<b x= >", "<b x==y>", "<b / x>", "<b {x>", "<b \"x\">", "<input 5>",
		"<b \"\">", "<time x=`c>", "<time x=\"`c>", "<time `c`=\"x\">", "<time =\"x\">", "<time =c=\"x\">", "<time `=\"x\">", "<time x=a`c>",
	} {
		assert.Equal(t, text, stripHTML("<i></i>"+text+"</tab>"), text)
	}
}

func TestStripHTMLRemovesAnyTagOfAPage(t *testing.T) {
	for _, tag := range []string{
		"<button type=\"button\" title aria-checked=\"false\">", "<span class=\"devsite-nav-text\" tooltip>", "<div on:visible is:raw>",
		"<button type=button @click=copy()>", "<a class=menu__link tabindex=0 href=/docs/cli>", "<a class=x width=100% z>",
		"<title of the page>", "<b and c >", "<p x=\"two words>", "<img alt='a > b' src=x>", "<option value>", "<b {x>", "<p a, b>",
	} {
		for _, start := range []string{"<!doctype html>", "\n<!-- c --><html lang=en>", "<html @x=y>"} {
			got := strings.TrimPrefix(stripHTML(start+"<p>x "+tag+" y"), "<!doctype html>")
			assert.Equal(t, "x y", strings.Join(strings.Fields(got), " "), start+tag)
		}
	}
}

func TestStripHTMLReadsFormattedTags(t *testing.T) {
	for name, tt := range map[string][2]string{
		"issue":           {"<p>\n  <b>A</b\n  > <a\n    href=\"y\"\n  >Report</a\n  >\n</p>", "A Report"},
		"after a tag end": {"<p\n  ><b\n  >A</b\n  > <i\n  >B</i\n  > <a\n  ><b>C</b></a\n  >\n</p>", "A B C"},
	} {
		for _, start := range []string{"", "<html>"} {
			assert.Equal(t, tt[1], strings.Join(strings.Fields(stripHTML(start+tt[0])), " "), name+start)
		}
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
