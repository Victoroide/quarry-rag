package chunker

import (
	"html"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Noncharacters that stand for removed tags in stripHTMLPasses.
const (
	passSup   = '\uFDD5'
	passSub   = '\uFDD6'
	passClose = '\uFDD7'
	passCell  = '\uFDD8'
	passBreak = '\uFDD9'
	passWord  = '\uFDDA'
)

var (
	passSpaceEndRe = regexp.MustCompile(`\s*$`)
	passBlocks     = strings.Fields("p div li tr h1 h2 h3 h4 h5 h6 table ul ol section article header footer")
	passSections   = strings.Fields(`address aside blockquote caption center details dialog dl fieldset figcaption figure
		form hgroup legend main menu nav optgroup pre search summary title`)
)

// passName returns the lower-case name of a tag, with a slash before the name of a
// closing tag.
func passName(tag string) string {
	slash, name := "", tag[1:]
	if strings.HasPrefix(name, "/") {
		slash, name = "/", name[1:]
	}
	return slash + strings.ToLower(name[:strings.IndexAny(name, " \t\n\f\r/>")])
}

// stripHTMLPasses removes every tag and decodes every entity, whatever the text
// around it. It is the reference for text that holds no code. It removes the same
// text as stripTagsOnly and then decides what stands between two characters that
// had tags between them.
func stripHTMLPasses(s string) string {
	page := declaresHTML(s)
	if !looksLikeHTML(s, page) {
		return s
	}
	return passSeparators(stripPasses(s, page, passEmptyCells, func(tag string, closed []string) string {
		name := passName(tag)
		switch name {
		case "td", "/td", "th", "/th", "dt", "/dt", "dd", "/dd", "option", "/option":
			return string(passCell)
		case "sup":
			return string(passSup)
		case "sub":
			return string(passSub)
		case "/sup", "/sub":
			return string(passClose)
		case "hr", "/hr":
			return string(passBreak)
		}
		name = strings.TrimPrefix(name, "/")
		switch {
		case name == "br":
			return "\n"
		case slices.Contains(passBlocks, name):
			return "\n\n"
		case !slices.Contains(closed, "/"+name):
			return ""
		case slices.Contains([]string{"button", "label", "select", "textarea"}, name):
			return string(passWord)
		case slices.Contains(passSections, name):
			return string(passBreak)
		}
		return ""
	}))
}

// stripTagsOnly removes tags without a mark or a space in their place.
func stripTagsOnly(s string) string {
	page := declaresHTML(s)
	if !looksLikeHTML(s, page) {
		return s
	}
	return stripPasses(s, page, func(string, [][]int) []int { return nil }, func(string, []string) string { return "" })
}

// stripPasses calls element with each tag that the text holds without its comments,
// scripts, styles and declarations, and with the names of the closing tags. mark returns the ends of
// the tags behind which a "|" replaces the white space. All tags are found in the text
// as it was, because a mark could change whether a "<" stands in a Markdown quote.
func stripPasses(s string, page bool, mark func(s string, tags [][]int) []int, element func(tag string, closed []string) string) string {
	s = removeHidden(s, page, false)
	tags := passTags(s, page)
	marks := mark(s, tags)
	var closed []string
	for _, tag := range tags {
		if name := passName(s[tag[0]:tag[1]]); name[0] == '/' {
			closed = append(closed, name)
		}
	}
	out, last := "", 0
	for _, tag := range tags {
		out += s[last:tag[0]] + element(s[tag[0]:tag[1]], closed)
		last = tag[1]
		if slices.Contains(marks, last) {
			out += "|"
			last = len(s) - len(strings.TrimLeftFunc(s[last:], unicode.IsSpace)) // the white space of the cell
		}
	}
	return html.UnescapeString(out + s[last:])
}

var (
	passElementRe   = regexp.MustCompile(`^</?([A-Za-z][A-Za-z0-9:-]*)`)
	passTagEndRe    = regexp.MustCompile(`^\s*(?:/\s*)?>`)
	passAttributeRe = regexp.MustCompile(`^([^\s"'>/={\x60][^\s>/={\x60]*)(?:\s*=\s*(?:("[^"]*"|'[^']*')|(\{)|([^\s"'>={\x60][^\s>\x60]*)))?`)
	passOpenValueRe = regexp.MustCompile(`^[^\s"'>/={\x60][^\s>/={\x60]*\s*=\s*(?:"[^"\s>\x60]*|'[^'\s>\x60]*)>`)
	passNameRe      = regexp.MustCompile(`^[@:#_]?[A-Za-z](?:[A-Za-z0-9_:.@#-]*[A-Za-z0-9])?$`)
	passMarkedRe    = regexp.MustCompile(`^(?:#|[^-]*-)`)
	passQuotedRe    = regexp.MustCompile(`(?:^|\n)[ \t*+.)0-9-]*>[ \t\f\r>][^\n]*$`)
	passAloneRe     = regexp.MustCompile(`^<[A-Za-z][A-Za-z0-9:-]*\s*\n\s*>$`)
	passSpacedRe    = regexp.MustCompile(`^[^\s=]*(?:\s+=|=\s)`)
	passPlainTagRe  = regexp.MustCompile(`</?[A-Za-z][A-Za-z0-9:-]*(?:\s[^<>]*)?/?>`)
)

// passTags returns the start and end of each tag in s. It cuts s at each "<", so no tag
// can hold another one. In a page, all that passPlainTagRe matches is a tag too.
func passTags(s string, page bool) [][]int {
	var tags [][]int
	before := []byte(s) // without the ">" of each tag, which is no quote marker
	for start := 0; start < len(s); {
		next := len(s)
		if n := strings.Index(s[start+1:], "<"); n >= 0 {
			next = start + 1 + n
		}
		n := passTagLen(s[start:next])
		if !page && n > 0 && passQuotedName(string(before[:start]), s[start:start+n], s[start+n:]) {
			n = -1
		}
		if loc := passPlainTagRe.FindStringIndex(s[start:next]); page && n < 0 && loc != nil && loc[0] == 0 {
			n = loc[1]
		}
		if n > 0 {
			tags = append(tags, []int{start, start + n})
			before[start+n-1] = 'x'
		}
		start = next
	}
	return tags
}

// passQuotedName reports whether tag, a name alone, ends at a marker of the Markdown
// quote that before ends in.
func passQuotedName(before, tag, after string) bool {
	return passAloneRe.MatchString(tag) && passQuotedRe.MatchString(before) && (after == "" || strings.IndexByte(htmlSpace+">", after[0]) >= 0)
}

// passTagLen returns the length of the tag that s starts with, or -1. It takes one
// attribute after the other from s and collects what speaks for a tag and against it.
func passTagLen(s string) int {
	head := passElementRe.FindStringSubmatch(s)
	if head == nil {
		return -1
	}
	name := strings.ToLower(head[1])
	custom, letter := strings.ContainsAny(name, "-:"), len(name) == 1
	listed := func(names, attribute string) bool { return slices.Contains(strings.Fields(names), attribute) }
	proof, doubt, fallback := false, false, -1
	rest, joins := s[len(head[0]):], "" // joins holds what may follow without white space
	for {
		if m := passTagEndRe.FindString(rest); m != "" {
			if doubt && !proof {
				return fallback
			}
			return len(s) - len(rest) + len(m)
		}
		trimmed := strings.TrimLeft(rest, "\t\n\f\r ")
		if trimmed == rest && joins == "any" {
			trimmed = strings.TrimLeft(strings.TrimLeft(rest, `"'`), "\t\n\f\r ")
		} else if trimmed == rest && (joins != "brace" || !strings.HasPrefix(rest, "{")) {
			return fallback
		}
		if rest, joins = trimmed, "brace"; passTagEndRe.MatchString(rest) {
			continue
		}
		if m := passOpenValueRe.FindString(rest); m != "" && fallback < 0 {
			fallback = len(s) - len(rest) + len(m)
		}
		if strings.HasPrefix(rest, "{") {
			doubt = doubt || letter
		} else {
			m := passAttributeRe.FindStringSubmatch(rest)
			if m == nil {
				return fallback
			}
			rest = rest[len(m[0]):]
			attribute, named := strings.ToLower(m[1]), passNameRe.MatchString(m[1])
			marked, spaced := passMarkedRe.MatchString(attribute), passSpacedRe.MatchString(m[0])
			link := marked || listed(htmlLinkNames, attribute)
			switch {
			case m[2] != "":
				proof, joins = true, "any"
				continue
			case m[3] != "":
				proof, rest = true, "{"+rest
			case m[4] != "":
				proof = proof || named && !letter && !spaced
				doubt = doubt || !named || letter && (spaced || !link && !strings.HasPrefix(attribute, "on"))
				continue
			case !named || letter && !link:
				return fallback
			case letter:
				doubt = doubt || attribute != "hidden"
				continue
			default:
				doubt = doubt || !custom && !marked && !listed(htmlBareNames, attribute)
				continue
			}
		}
		end := 0
		for open := 0; end == 0 || open > 0; end++ {
			if end == len(rest) {
				return fallback
			}
			open += strings.Count(rest[end:end+1], "{") - strings.Count(rest[end:end+1], "}")
		}
		rest, joins = rest[end:], "any"
	}
}

// passEmptyCells returns the end of the opening tag of each cell without content that a
// cell with text follows in its row. It reads the tables as a tree.
func passEmptyCells(s string, tags [][]int) []int {
	type cell struct {
		start          int
		text, embedded bool
	}
	var marks []int
	next, last := 0, 0
	var readTable func(nested bool) (text, embedded bool)
	readTable = func(nested bool) (text, embedded bool) {
		var row []cell
		open := false
		add := func(isText, isEmbedded bool) {
			text, embedded = text || isText, embedded || isEmbedded
			if open {
				c := &row[len(row)-1]
				c.text, c.embedded = c.text || isText, c.embedded || isEmbedded
			}
		}
		endRow := func() {
			for i, c := range row {
				if !c.text && !c.embedded && slices.ContainsFunc(row[i+1:], func(later cell) bool { return later.text }) {
					marks = append(marks, c.start)
				}
			}
			row, open = nil, false
		}
		defer endRow()
		for next < len(tags) {
			tag := tags[next]
			next++
			add(strings.TrimSpace(html.UnescapeString(s[last:tag[0]])) != "", false)
			last = tag[1]
			switch passName(s[tag[0]:tag[1]]) {
			case "table":
				add(readTable(true))
			case "/table":
				if nested {
					return text, embedded
				}
				endRow()
			case "tr", "/tr", "thead", "/thead", "tbody", "/tbody", "tfoot", "/tfoot":
				endRow()
			case "td", "th":
				row, open = append(row, cell{start: tag[1]}), true
			case "/td", "/th":
				open = false
			case "img", "svg", "picture", "video", "audio", "canvas", "iframe", "object", "embed", "input":
				add(false, true)
			}
		}
		add(strings.TrimSpace(html.UnescapeString(s[last:])) != "", false)
		last = len(s)
		return text, embedded
	}
	readTable(false)
	return marks
}

// passSeparators replaces each run of placeholders by what separates the characters
// on both sides of it: a space for each cell tag and a paragraph break for each tag of
// a section, or else the mark of a script, or else a space between two words.
func passSeparators(s string) string {
	isTag := func(r rune) bool { return passSup <= r && r <= passWord }
	runes, out := []rune(s), []rune(nil)
	wantBreak := false
	for i := 0; i < len(runes); {
		end := i
		for end < len(runes) && isTag(runes[end]) {
			end++
		}
		if end == i {
			// A break stands before the next word, unless the white space has one.
			if wantBreak && !strings.ContainsRune("\t\n\f\r ", runes[i]) {
				space := passSpaceEndRe.FindString(string(out))
				if len(space) < len(string(out)) && strings.Count(space, "\n") < 2 {
					out = append(out, '\n', '\n')
				}
				wantBreak = false
			}
			out = append(out, runes[i])
			i++
			continue
		}
		tags := runes[i:end]
		i = end
		if slices.Contains(tags, passCell) || slices.Contains(tags, passBreak) {
			wantBreak = wantBreak || slices.Contains(tags, passBreak)
			out = append(out, []rune(strings.Repeat(" ", strings.Count(string(tags), string(passCell))))...)
			continue
		}
		if len(out) == 0 || end == len(runes) {
			continue
		}
		before, after := out[len(out)-1], runes[end]
		joins := func(r rune) bool { return !unicode.IsSpace(r) && !unicode.IsPunct(r) }
		words := slices.Contains(tags, passWord) && joins(before) && joins(after)
		tags = slices.DeleteFunc(slices.Clone(tags), func(r rune) bool { return r == passWord })
		if len(tags) == 0 {
			tags = []rune{passClose}
		}
		opened := tags[len(tags)-1] != passClose
		first := tags[0] // the outermost tag that is still open
		if n := strings.LastIndex(string(tags), string(passClose)); n >= 0 && opened {
			first = []rune(string(tags)[n:])[1]
		}
		starts := unicode.IsDigit(after) || slices.Contains([]rune{'+', '-', '\u2212', '\u00B1'}, after)
		switch {
		case !opened && unicode.IsDigit(before) && unicode.IsDigit(after):
			out = append(out, ' ')
		case opened && first == passSup && starts && !unicode.IsSpace(before) && before != '^':
			out = append(out, '^')
		case opened && first == passSub && starts && unicode.IsDigit(before):
			out = append(out, '_')
		case words:
			out = append(out, ' ')
		}
	}
	return string(out)
}

// withoutSeparators removes everything that may stand in place of a tag.
func withoutSeparators(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || strings.ContainsRune("|^_", r) {
			return -1
		}
		return r
	}, s)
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
		"<td>", "</td>", "<TH\n>", "</th >", "<tr>", "<dd>", "</option>", "&nbsp;", "<sup>", "</sup>", "<SUB a>", "</sub\t>",
		"1", "20", "-", "^", "&minus;",
		"<b ", "<table>", "</table>", "</tr>", "<td/>", "<img>", "<b></b>", "<dt>", "<tbody>",
		"<pre>", "</pre>", "<summary a>", "</Summary >", "<hr>", "<button>", "</button>", "<label>", "$", ".",
		" and", " id=\"x\"", " title='1 > 0'", " x=5", " data-x", " half-life", "- ", "<input ", " checked", "<time ",
		"<![if x]>", "<![endif]>", "<![if ", "]>", "<?xml ", "<select>", "</select>", "<textarea>", "</textarea>", "<option>",
	}
	f.Add([]byte{4, 46, 8})                                  // a closing tag inside an unfinished tag
	f.Add([]byte{52, 36, 35, 48, 8})                         // a comparison in each of two cells
	f.Add([]byte{52, 14, 13, 48, 8})                         // and of two paragraphs
	f.Add([]byte{52, 15, 48, 8})                             // and of two lines
	f.Add([]byte{13, 52, 20, 77, 48, 20, 77, 22, 19, 8, 48}) // a comparison in a list item, ">" in a later item
	f.Add([]byte{13, 52, 21, 48, 21, 71, 19, 8, 48})         // and in paragraphs
	f.Add([]byte{13, 78, 21, 72, 21, 75, 21, 8, 41})         // attributes with blank lines between them
	f.Add([]byte{8, 8, 56, 32, 37, 8})                       // a tag at a quote sign after an empty cell
	f.Add([]byte{8, 8, 37, 8, 56, 32, 56, 48, 37, 8, 48})    // and after a cell with a space and one more tag
	for i := range pieces {
		f.Add([]byte{byte(i), 22, 14, byte(i), 14})
		f.Add([]byte{48, 65, 19, byte(i), 55, 48})             // white space around a break
		f.Add([]byte{35, 47, 36, 35, byte(i), 36, 35, 48, 36}) // a cell between two cells
		f.Add([]byte{47, 43, byte(i), 47, 44, 48})             // a superscript between digits
		f.Add([]byte{47, 45, 48, byte(i), 46, 48})             // a subscript between digits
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
		if got, want := withoutSeparators(stripHTML(input)), withoutSeparators(stripTagsOnly(input)); got != want {
			t.Fatalf("text changed\ninput %q\ngot   %q\nwant  %q", input, got, want)
		}
	})
}

var (
	commentAtRe = regexp.MustCompile(`^(?:` + htmlCommentRe.String() + `)`)
	scriptAtRe  = regexp.MustCompile(`^(?:` + htmlScriptRe.String() + `)`)
	styleAtRe   = regexp.MustCompile(`^(?:` + htmlStyleRe.String() + `)`)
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
		{commentAtRe, htmlCommentRe}, {scriptAtRe, htmlScriptRe}, {styleAtRe, htmlStyleRe},
	} {
		if loc := pass.at.FindStringIndex(rest); loc != nil {
			return offsets[loc[1]-1] + 1
		}
		remove(pass.all)
	}
	if n := strings.Index(rest[min(1, len(rest)):], "<"); n >= 0 {
		rest = rest[:n+1]
	}
	if end := passTagLen(rest); end > 0 {
		return offsets[end-1] + 1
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

func FuzzReadTagMatchesAttributes(f *testing.F) {
	pieces := []string{
		"<", "</", ">", "/>", "/", " ", "\n", "\n\n", "=", "\"", "'", "{", "}", "`",
		"b", "P", "input", "summary", "my-tag", "o:p", "Card", "s1",
		" and", " c", " 5", " - ", " x=5", " x = 5", " CLASS=x", " id=\"x\"", " title='a > b'", " title=\"x>", " data-x",
		" half-life", " #x", " @x", " onclick=x", " x:y", " Hidden", " open", " checked", " {x}", " x={{a}}", ",", ".", "|", "\u00a0", "\u00e9", "<!--", "-->",
		"\n> ", "\n - > ", "> ", "\n>",
	}
	index := map[string]byte{}
	for _, piece := range pieces {
		index[piece] = byte(len(index) & 0xFF)
	}
	seed := func(names ...string) {
		data := make([]byte, len(names))
		for i, name := range names {
			at, ok := index[name]
			if !ok {
				f.Fatalf("no piece %q", name)
			}
			data[i] = at
		}
		f.Add(data)
	}
	seed("<", "b", "\n", " - ", " and", " 5", "\n", " - ", " c", " ", ">", " 5")
	seed("<", "b", "\n\n", " and", " 5", ".", "\n\n", " c", " ", ">", " 5")
	seed("<", "b", " and", " ", "`", " c", " ", ">", " 5", "`")
	seed("<", "b", " title=\"x>", "`", "\"", ">")
	seed("> ", "<", "b", "\n> ", " 5")
	seed("> ", "<", "b", " id=\"x\"", "\n> ", " data-x", ">")
	for _, name := range []string{"b", "P", "input", "summary", "my-tag", "o:p", "Card"} {
		for _, piece := range pieces {
			seed("<", name, piece, ">", " 5", ">")
			seed("<", name, "\n\n", " id=\"x\"", piece, "\n\n", "/>")
			seed("<", name, " x={{a}}", piece, " ", ">")
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 48 {
			t.Skip()
		}
		var b strings.Builder
		for _, c := range data {
			b.WriteString(pieces[int(c)%len(pieces)])
		}
		input := b.String()
		for _, page := range []bool{false, true} {
			var got [][]int
			for loc := range elements(input, page) {
				got = append(got, []int{loc[0], loc[1]})
			}
			if want := passTags(input, page); !slices.EqualFunc(got, want, slices.Equal) {
				t.Fatalf("input %q, page %t: tags at %v, want %v", input, page, got, want)
			}
			for _, plain := range passPlainTagRe.FindAllStringIndex(input, -1) {
				if page && !slices.ContainsFunc(got, func(tag []int) bool { return tag[0] == plain[0] && tag[1] >= plain[1] }) {
					t.Fatalf("input %q: the tag at %v stays in a page", input, plain)
				}
			}
		}
	})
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
