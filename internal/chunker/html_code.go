package chunker

import (
	"bytes"
	"regexp"
	"slices"
	"strings"
)

var (
	scriptOpenRe  = regexp.MustCompile(`(?i)^<script\b`)
	styleOpenRe   = regexp.MustCompile(`(?i)^<style\b`)
	scriptCloseRe = regexp.MustCompile(`(?i)</script\s*>`)
	styleCloseRe  = regexp.MustCompile(`(?i)</style\s*>`)

	fenceRe   = regexp.MustCompile("^(?:`{3,}|~{3,})")
	headingRe = regexp.MustCompile(`^#{1,6}(?:[ \t]|$)`)
	setextRe  = regexp.MustCompile(`^(?:=+|-+)[ \t]*$`)
	markerRe  = regexp.MustCompile(`^(?:[-+*]|\d{1,9}[.)])(?:[ \t]|$)`)

	// The lines that start an HTML block in Markdown, as far as a prefix does not
	// tell. A tag alone on its line cannot interrupt a paragraph.
	htmlRawBlockRe   = regexp.MustCompile(`(?i)^<(?:script|pre|style|textarea)(?:[ \t>]|$)`)
	htmlRawEndRe     = regexp.MustCompile(`(?i)</(?:script|pre|style|textarea)\s*>`)
	htmlNamedBlockRe = regexp.MustCompile(`(?i)^</?(?:address|article|aside|base|basefont|blockquote|body|caption|center|col|colgroup|dd|details|dialog|dir|div|dl|dt|fieldset|figcaption|figure|footer|form|frame|frameset|h[1-6]|head|header|hr|html|iframe|legend|li|link|main|menu|menuitem|nav|noframes|ol|optgroup|option|p|param|search|section|summary|table|tbody|td|tfoot|th|thead|title|tr|track|ul)(?:[ \t]|/?>|$)`)
	htmlTagLineRe    = regexp.MustCompile(`^(?:<[A-Za-z][A-Za-z0-9-]*(?:[ \t]+[A-Za-z_:][A-Za-z0-9_.:-]*(?:[ \t]*=[ \t]*(?:[^ \t"'=<>\x60]+|'[^']*'|"[^"]*"))?)*[ \t]*/?>|</[A-Za-z][A-Za-z0-9-]*[ \t]*>)[ \t]*$`)

	autolinkRe = regexp.MustCompile(`^(?:[A-Za-z][A-Za-z0-9+.-]{1,31}:.*|[A-Za-z0-9.!#$%&'*+/=?^_\x60{|}~-]+@[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*)$`)
)

// openerWindow is the number of bytes in which script and style openers are
// matched, so their cost does not depend on the text after them. It holds the
// longest spelling under case folding and one byte for the word boundary.
const openerWindow = len("<\u017fcript") + 1

// region is a byte range of a text.
type region struct{ start, end int }

// codeRegions returns the Markdown code spans, closed fences and lines of indented
// code of s, in order. HTML is often indented too, so indented code counts only in
// text with a backtick or "~~~", and only when a block that is neither indented nor a
// closed fence comes before it, after the last HTML block.
// The construct that starts first wins: code inside markup is not a region, and
// markup inside a region is code.
func codeRegions(s string) []region {
	if !strings.Contains(s, "`") && !strings.Contains(s, "~~~") {
		return nil
	}
	c := newCodeScanner(s)
	c.scan()
	return c.regions
}

// codeScanner reads the block structure of CommonMark 0.31.2 as far as it decides
// where fences and paragraphs start and end.
type codeScanner struct {
	s          string
	content    []byte // s with the quote markers inside paragraphs replaced by spaces
	markup     *markupScanner
	runs       map[int][]int // starts of the backtick runs not passed yet, by length
	regions    []region
	containers []int  // open blocks: the width of a list item's indentation, or quote
	quotes     int    // number of quotes in containers
	emptyItem  bool   // the innermost container is a list item without content
	covered    int    // end of the last markup construct that was skipped
	ends       [4]int // next offsets of inlineEnds, at or after the last search
}

const quote = 0

// inlineEnds end processing instructions, declarations, CDATA sections and comments.
var inlineEnds = [4]string{"?>", ">", "]]>", "-->"}

func newCodeScanner(s string) *codeScanner {
	return &codeScanner{s: s, content: []byte(s), markup: newMarkupScanner(s), runs: backtickRuns(s), ends: [4]int{-1, -1, -1, -1}}
}

func backtickRuns(s string) map[int][]int {
	runs := map[int][]int{}
	for i := 0; i < len(s); {
		k := countPrefix(s[i:], '`')
		if k == 0 {
			i++
			continue
		}
		runs[k] = append(runs[k], i)
		i += k
	}
	return runs
}

func countPrefix(s string, c byte) int {
	n := 0
	for n < len(s) && s[n] == c {
		n++
	}
	return n
}

// isBlank reports whether s holds only spaces and tabs. Markdown does not count
// other white space.
func isBlank(s string) bool { return strings.Trim(s, " \t") == "" }

// line is the part of a line that is not read yet. A tab reaches the next column
// that is a multiple of four.
type line struct {
	s         string
	start     int // of the line in s
	pos       int // first byte that is not a space or tab
	column    int // of pos
	base      int // column where the innermost container starts its content
	end, next int // end without the line terminator, and the start of the next line
	ruleEnds  [len(ruleBytes)]int
	work      *int
}

// ruleBytes are the characters that can form a thematic break.
const ruleBytes = "-*_"

func (c *codeScanner) lineAt(start int) line {
	l := line{s: c.s, start: start, pos: start, end: len(c.s), next: len(c.s), work: &c.markup.work}
	if n := strings.IndexAny(c.s[start:], "\r\n"); n >= 0 {
		l.end = start + n
		l.next = l.end + 1
		if strings.HasPrefix(c.s[l.end:], "\r\n") {
			l.next++
		}
	}
	c.markup.work += l.next - start
	l.skipSpace()
	return l
}

func (l *line) skipSpace() {
	for l.pos < l.end && (l.s[l.pos] == ' ' || l.s[l.pos] == '\t') {
		if l.s[l.pos] == '\t' {
			l.column += 4 - l.column%4
		} else {
			l.column++
		}
		l.pos++
	}
}

func (l *line) blank() bool { return l.pos == l.end }

func (l *line) rest() string { return l.s[l.pos:l.end] }

// indented reports whether the rest is too deep to start any block but code.
func (l *line) indented() bool { return l.column-l.base > 3 }

// openQuote passes a block quote marker.
func (l *line) openQuote() bool {
	if l.blank() || l.indented() || l.s[l.pos] != '>' {
		return false
	}
	l.pos++
	l.column++
	l.base = l.column
	if !l.blank() && (l.s[l.pos] == ' ' || l.s[l.pos] == '\t') {
		l.base++
	}
	l.skipSpace()
	return true
}

// openItem passes a list marker and returns the width of the item, or 0.
func (l *line) openItem() int {
	if l.indented() || l.isRule() {
		return 0
	}
	marker := strings.TrimRight(markerRe.FindString(l.rest()), " \t")
	if marker == "" {
		return 0
	}
	outer := l.base
	l.pos += len(marker)
	l.column += len(marker)
	l.base = l.column + 1
	l.skipSpace()
	if !l.blank() && !l.indented() {
		l.base = l.column
	}
	return l.base - outer
}

// isRule reports whether the rest is a thematic break. It looks once per line and
// character for the place from which the line holds nothing else.
func (l *line) isRule() bool {
	if l.blank() || l.indented() {
		return false
	}
	c := l.s[l.pos]
	k := strings.IndexByte(ruleBytes, c)
	if k < 0 {
		return false
	}
	if l.ruleEnds[k] == 0 {
		l.ruleEnds[k] = l.start + len(strings.TrimRight(l.s[l.start:l.end], string(c)+" \t")) + 1
		*l.work += l.end - l.ruleEnds[k] + 1
	}
	return l.pos+1 >= l.ruleEnds[k] && strings.Count(l.rest(), string(c)) >= 3
}

// match passes the markers and the indentation of the open containers and returns
// how many of them l continues.
func (c *codeScanner) match(l *line) int {
	quotes := 0
	for n, width := range c.containers {
		c.markup.work++
		switch {
		case l.blank() && quotes == c.quotes:
			return len(c.containers)
		case width == quote:
			marker := l.pos
			if !l.openQuote() {
				return n
			}
			c.content[marker] = ' '
			quotes++
		case l.blank():
		case l.column-l.base < width:
			return n
		default:
			l.base += width
		}
	}
	return len(c.containers)
}

func (c *codeScanner) open(width int) {
	c.containers = append(c.containers, width)
	if width == quote {
		c.quotes++
	}
}

// closeTo closes all but the first n containers.
func (c *codeScanner) closeTo(n int) {
	for _, width := range c.containers[n:] {
		if width == quote {
			c.quotes--
		}
	}
	c.containers = c.containers[:n]
}

func (c *codeScanner) scan() {
	paragraph, fences := -1, true
	prose := false // a block that is neither indented nor a closed fence came after the last HTML block
	flush := func(end int) {
		if paragraph >= 0 {
			c.scanParagraph(paragraph, end)
			paragraph = -1
		}
	}
	for pos := 0; pos < len(c.s); {
		// Lines inside markup that crosses blocks keep their Markdown structure, so a
		// fence that opens there still ends at its own closing line.
		l := c.lineAt(pos)
		matched := c.match(&l)
		if l.blank() {
			flush(pos)
			if c.emptyItem && matched == len(c.containers) {
				matched--
			}
			c.emptyItem = false
			c.closeTo(matched)
			pos = l.next
			continue
		}
		c.emptyItem = false
		if paragraph >= 0 {
			inside := matched == len(c.containers)
			switch {
			case inside && !l.indented() && setextRe.MatchString(l.rest()):
				flush(pos)
				pos = l.next
			case interruptsParagraph(l, inside):
				// Markup opened in the paragraph may cover this line, so look again.
				flush(pos)
			default:
				pos = l.next
			}
			continue
		}
		c.closeTo(matched)
		for !l.blank() {
			if l.openQuote() {
				c.open(quote)
				continue
			}
			width := l.openItem()
			if width == 0 {
				break
			}
			c.open(width)
			c.emptyItem = l.blank()
		}
		if l.blank() {
			pos = l.next
			continue
		}
		if fence := fenceOpening(l); fence != "" && fences {
			if closeEnd, after := c.fenceClosing(l, fence); closeEnd >= 0 {
				// A fence that opens inside removed markup is passed, not protected.
				if l.pos >= c.covered {
					c.regions = append(c.regions, region{l.pos, closeEnd})
				}
				pos = after
				continue
			}
			fences = false
		}
		if last, ok := htmlBlock(l, false); ok {
			pos, prose = c.skipHTMLBlock(l, last), false
			continue
		}
		if prose && l.indented() && l.pos >= c.covered {
			c.regions = append(c.regions, region{l.pos, l.end})
			pos = l.next
			continue
		}
		prose = prose || !l.indented() && l.pos >= c.covered
		paragraph = l.pos
		pos = l.next
		if l.indented() || l.isRule() || headingRe.MatchString(l.rest()) {
			flush(l.end)
		}
	}
	flush(len(c.s))
}

// interruptsParagraph reports whether l starts a block where a paragraph is open.
// inside tells that l continues all containers of the paragraph.
func interruptsParagraph(l line, inside bool) bool {
	if l.indented() {
		return false
	}
	if l.s[l.pos] == '>' || l.isRule() || headingRe.MatchString(l.rest()) || fenceOpening(l) != "" {
		return true
	}
	if _, ok := htmlBlock(l, true); ok {
		return true
	}
	start := l.pos
	if l.openItem() == 0 {
		return false
	}
	number := strings.TrimLeft(l.s[start:min(start+9, l.end)], "0")
	return !inside || !l.blank() && (strings.IndexByte("-+*", l.s[start]) >= 0 || strings.HasPrefix(number, "1.") || strings.HasPrefix(number, "1)"))
}

// fenceOpening returns the run of backticks or tildes that opens a fenced code
// block on l, or "".
func fenceOpening(l line) string {
	if l.indented() {
		return ""
	}
	fence := fenceRe.FindString(l.rest())
	if strings.HasPrefix(fence, "`") && strings.Contains(l.rest()[len(fence):], "`") {
		return ""
	}
	return fence
}

// fenceClosing looks for the end of the fence that opens on l: the line that
// closes it, or the last line of its container. It returns the end of that line
// and the start of the next one, or -1 for both at the end of the text.
func (c *codeScanner) fenceClosing(l line, fence string) (closeEnd, after int) {
	for l.next < len(c.s) {
		content := c.lineAt(l.next)
		if c.match(&content) < len(c.containers) {
			return l.end, l.next
		}
		l = content
		if !l.indented() {
			if run := countPrefix(l.rest(), fence[0]); run >= len(fence) && isBlank(l.rest()[run:]) {
				return l.end, l.next
			}
		}
	}
	return -1, -1
}

// htmlBlock reports whether l starts an HTML block, and returns the test for its
// last line, or nil when the block ends before a blank line.
func htmlBlock(l line, inParagraph bool) (last func(string) bool, ok bool) {
	text := l.rest()
	if l.indented() || !strings.HasPrefix(text, "<") {
		return nil, false
	}
	holds := func(end string) func(string) bool {
		return func(line string) bool { return strings.Contains(line, end) }
	}
	switch {
	case htmlRawBlockRe.MatchString(text):
		return htmlRawEndRe.MatchString, true
	case strings.HasPrefix(text, "<!--"):
		return holds("-->"), true
	case strings.HasPrefix(text, "<?"):
		return holds("?>"), true
	case strings.HasPrefix(text, "<![CDATA["):
		return holds("]]>"), true
	case len(text) > 2 && text[1] == '!' && isLetter(text[2]):
		return holds(">"), true
	}
	if htmlNamedBlockRe.MatchString(text) {
		return nil, true
	}
	return nil, !inParagraph && htmlTagLineRe.MatchString(text)
}

// skipHTMLBlock passes the HTML block that starts on l and any construct that
// starts in it. It returns the start of the line after the block.
func (c *codeScanner) skipHTMLBlock(l line, last func(string) bool) int {
	start := l.pos
	for l.next < len(c.s) && (last == nil || !last(l.rest())) {
		content := c.lineAt(l.next)
		if c.match(&content) < len(c.containers) || last == nil && content.blank() {
			break
		}
		l = content
	}
	for i := max(start, min(c.covered, l.end)); i < l.end; {
		n := strings.IndexByte(c.s[i:l.end], '<')
		if n < 0 {
			break
		}
		i = c.skipConstruct(i + n)
	}
	c.covered = max(c.covered, l.end)
	return l.next
}

// skipConstruct passes the markup construct that starts at i, or one byte.
func (c *codeScanner) skipConstruct(i int) int {
	end := c.markup.constructEnd(i)
	if end < 0 {
		return i + 1
	}
	c.covered = max(c.covered, end)
	return end
}

// enterMarkup passes the comment, script or style that starts at i, or one byte. In
// a tag the scan goes on: where Markdown reads no tag, its backticks still pair with
// later ones, but they protect nothing, because the passes remove the tag. Where
// Markdown ends a comment, script or style earlier, no span opens up to end.
func (c *codeScanner) enterMarkup(i, closed, end int) (next, closedTo int) {
	hidden := c.markup.hiddenEnd(i)
	if hidden < 0 {
		c.covered = max(c.covered, c.markup.tagEnd(i))
		return i + 1, closed
	}
	c.covered = max(c.covered, hidden)
	if hidden > closed {
		closed = end
	}
	return hidden, closed
}

// scanParagraph collects the code spans between start and end.
func (c *codeScanner) scanParagraph(start, end int) {
	closed := start        // backticks before this offset open nothing
	inherited := c.covered // end of markup that started in an earlier block
	for i := start; i < end; {
		c.markup.work++
		switch c.s[i] {
		case '<':
			if i < inherited {
				// Markup that started in an earlier block hides nothing from Markdown,
				// but Markdown still reads its own inline HTML here.
				if i >= closed {
					closed = c.inlineEnd(i, end)
				}
				i++
				continue
			}
			if i >= closed {
				closed = c.inlineEnd(i, end)
			}
			i, closed = c.enterMarkup(i, closed, end)
		case '\\':
			// An escaped backtick opens nothing. The rest of its run still can. An
			// escaped "<" starts no Markdown tag, but the passes may still remove it.
			i++
			if i < end && (c.s[i] == '\\' || c.s[i] == '`') {
				i++
			} else if i < end && c.s[i] == '<' {
				if i >= inherited {
					i, closed = c.enterMarkup(i, closed, end)
				} else {
					i++
				}
			}
		case '`':
			k := countPrefix(c.s[i:], '`')
			if i < closed {
				i += k
				continue
			}
			next := i + k
			if closing := c.nextRun(k, next); closing >= 0 && closing < end {
				closed = closing + k
				if i >= c.covered && isCodeSpan(c.s[next:closing], k) {
					c.regions = append(c.regions, region{i, closed})
					next = closed
				}
			}
			i = next
		default:
			i++
		}
	}
}

// inlineEnd returns the end of the autolink, tag, processing instruction,
// declaration, CDATA section or comment that Markdown reads at i in a paragraph that
// ends at end, or i. Backticks in it are not code, also where the passes of
// stripHTML find the end of a tag earlier.
func (c *codeScanner) inlineEnd(i, end int) int {
	text := c.content[i:end]
	switch {
	case bytes.HasPrefix(text, []byte("<!--")):
		// Searching from the first dash also ends "<!-->" and "<!--->".
		return c.inlineEndAfter(3, i, i+2, end)
	case bytes.HasPrefix(text, []byte("<?")):
		return c.inlineEndAfter(0, i, i+2, end)
	case bytes.HasPrefix(text, []byte("<![CDATA[")):
		return c.inlineEndAfter(2, i, i+9, end)
	case len(text) > 2 && text[1] == '!' && isLetter(text[2]):
		return c.inlineEndAfter(1, i, i+2, end)
	}
	n := 1
	for n < len(text) && text[n] > ' ' && text[n] != '<' && text[n] != '>' {
		n++
	}
	c.markup.work += n
	if n < len(text) && text[n] == '>' && autolinkRe.Match(text[1:n]) {
		return i + n + 1
	}
	if len(text) > 1 && isLetter(text[1]) {
		return c.markdownTagEnd(i, end)
	}
	return i
}

// inlineEndAfter returns the end of the first inlineEnds[kind] between from and
// end, or i. The next offset is remembered, so each byte is searched once.
func (c *codeScanner) inlineEndAfter(kind, i, from, end int) int {
	closing := inlineEnds[kind]
	if c.ends[kind] < from {
		n := bytes.Index(c.content[min(from, end):end], []byte(closing))
		if n < 0 {
			n = end - min(from, end)
		}
		c.markup.work += n
		c.ends[kind] = min(from, end) + n
	}
	if next := c.ends[kind] + len(closing); next <= end {
		return next
	}
	return i
}

// markdownTagEnd returns the end of the Markdown opening tag at i, whose quoted values
// can hold "<" and ">", or i. At most three searches read the same byte: each "<"
// outside quotes ends a search, and no two searches that pass the same "<" are
// inside the same kind of quotes there.
func (c *codeScanner) markdownTagEnd(i, end int) int {
	skip := func(from int, in func(byte) bool) int {
		for from < end && in(c.content[from]) {
			from++
		}
		c.markup.work++
		return from
	}
	at := func(j int) byte {
		if j < end {
			return c.content[j]
		}
		return 0
	}
	for j := skip(i+1, isTagNameByte); ; {
		name := skip(j, isSpace)
		c.markup.work += name - j
		switch {
		case at(name) == '>':
			return name + 1
		case at(name) == '/' && at(name+1) == '>':
			return name + 2
		case name == j || !isLetter(at(name)) && at(name) != '_' && at(name) != ':':
			return i
		}
		j = skip(name, isAttributeNameByte)
		value := skip(j, isSpace)
		c.markup.work += value - name
		if at(value) != '=' {
			continue
		}
		value = skip(value+1, isSpace)
		if q := at(value); q == '"' || q == '\'' {
			n := bytes.IndexByte(c.content[value+1:end], q)
			if n < 0 {
				c.markup.work += end - value
				return i
			}
			j = value + n + 2
		} else if j = skip(value, isUnquotedByte); j == value {
			return i
		}
		c.markup.work += j - value
	}
}

func isLetter(c byte) bool { return 'a' <= c|0x20 && c|0x20 <= 'z' }

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

func isSpace(c byte) bool { return strings.IndexByte(" \t\n\r", c) >= 0 }

func isTagNameByte(c byte) bool { return isLetter(c) || isDigit(c) || c == '-' }

func isAttributeNameByte(c byte) bool {
	return isTagNameByte(c) || c == '_' || c == '.' || c == ':'
}

func isUnquotedByte(c byte) bool { return !isSpace(c) && strings.IndexByte("\"'=<>`", c) < 0 }

// nextRun returns the start of the first run of exactly k backticks at or after
// from, or -1. Calls must not go backwards.
func (c *codeScanner) nextRun(k, from int) int {
	starts := c.runs[k]
	for len(starts) > 0 && starts[0] < from {
		starts = starts[1:]
	}
	c.runs[k] = starts
	if len(starts) == 0 {
		return -1
	}
	return starts[0]
}

// isCodeSpan reports whether text between two runs of k backticks is code.
// Single backticks must touch it, so stray ones in prose do not pair.
func isCodeSpan(text string, k int) bool {
	return k > 1 || strings.TrimSpace(text) == text
}

// markupScanner finds where markup constructs end in the original text, as the
// passes of stripHTML read them one after another.
type markupScanner struct {
	s         string
	noComment int // no comment that starts here or later is closed
	script    rawElement
	style     rawElement
	work      int // bytes read, which tests compare with the length of s
}

// rawElement is an element whose whole content is removed.
type rawElement struct {
	open   *regexp.Regexp
	closes [][]int     // closing tags in order
	before *rawElement // removed before this element, so its content is not read
	// failed marks each "<" from which no end was found, while the opening tag was
	// incomplete and after it.
	failed [2][]bool
}

func newMarkupScanner(s string) *markupScanner {
	m := &markupScanner{s: s, noComment: len(s)}
	m.script = rawElement{open: scriptOpenRe, closes: scriptCloseRe.FindAllStringIndex(s, -1)}
	m.style = rawElement{open: styleOpenRe, closes: styleCloseRe.FindAllStringIndex(s, -1), before: &m.script}
	return m
}

func (m *markupScanner) commentEnd(i int) int {
	if i >= m.noComment || !strings.HasPrefix(m.s[i:], "<!--") {
		return -1
	}
	start := i + len("<!--")
	n := strings.Index(m.s[start:], "-->")
	if n < 0 {
		m.work += len(m.s) - start
		m.noComment = i
		return -1
	}
	m.work += n
	return start + n + len("-->")
}

// closesAfter reports whether a closing tag of e starts after i.
func (e *rawElement) closesAfter(i int) bool {
	return len(e.closes) > 0 && e.closes[len(e.closes)-1][0] > i
}

// closingEnd returns the end of the closing tag of e that starts at i, or -1.
func (e *rawElement) closingEnd(i int) int {
	n, found := slices.BinarySearchFunc(e.closes, i, func(tag []int, start int) int { return tag[0] - start })
	if !found {
		return -1
	}
	return e.closes[n][1]
}

// elementEnd returns the end of the element e that starts at i, or -1.
func (m *markupScanner) elementEnd(i int, e *rawElement) int {
	if !e.open.MatchString(m.s[i:min(len(m.s), i+openerWindow)]) || !e.closesAfter(i) {
		return -1
	}
	end := m.searchEnd(i, e, false)
	if end < 0 {
		m.searchEnd(i, e, true)
	}
	return end
}

// searchEnd reads from the opening tag at i to the first closing tag of e that
// is outside the constructs removed before e. The result depends only on the
// offset and on whether the opening tag is complete, so a search stops where an
// earlier one failed. With remember set, it records a failed search.
func (m *markupScanner) searchEnd(i int, e *rawElement, remember bool) int {
	complete := 0
	for j := i + 1; j < len(m.s); {
		m.work++
		switch m.s[j] {
		case '>':
			complete = 1
		case '<':
			failed := e.failed[complete]
			if len(failed) > 0 && failed[j] {
				return -1
			}
			if remember {
				if len(failed) == 0 {
					failed = make([]bool, len(m.s))
					e.failed[complete] = failed
				}
				failed[j] = true
			}
			end := m.commentEnd(j)
			if end < 0 && e.before != nil {
				end = m.elementEnd(j, e.before)
			}
			if end >= 0 {
				j = end
				continue
			}
			if complete == 1 {
				if end = e.closingEnd(j); end >= 0 {
					return end
				}
			}
		}
		j++
	}
	return -1
}

// hiddenEnd returns the end of the comment, script or style at i, or -1.
func (m *markupScanner) hiddenEnd(i int) int {
	if end := m.commentEnd(i); end >= 0 {
		return end
	}
	if end := m.elementEnd(i, &m.script); end >= 0 {
		return end
	}
	return m.elementEnd(i, &m.style)
}

// constructEnd returns the end of the comment, script, style or tag at i, or -1.
func (m *markupScanner) constructEnd(i int) int {
	if end := m.hiddenEnd(i); end >= 0 {
		return end
	}
	return m.tagEnd(i)
}

// tagEnd returns the end of the text at i that has the shape of htmlElementRe
// once the comments, scripts and styles inside it are removed, or -1.
func (m *markupScanner) tagEnd(i int) int {
	const (
		opened = iota
		slashed
		name
		attributes
		closing
	)
	state := opened
	for j := i + 1; j < len(m.s); j++ {
		m.work++
		c := m.s[j]
		if c == '<' {
			end := m.hiddenEnd(j)
			if end < 0 {
				return -1
			}
			j = end - 1
			continue
		}
		letter := isLetter(c)
		switch {
		case state == attributes:
			if c == '>' {
				return j + 1
			}
		case state == opened && c == '/':
			state = slashed
		case (state == opened || state == slashed) && letter:
			state = name
		case state == name && (letter || isDigit(c) || c == ':' || c == '-'):
		case state == name && strings.IndexByte("\t\n\f\r ", c) >= 0:
			state = attributes
		case state == name && c == '/':
			state = closing
		case (state == name || state == closing) && c == '>':
			return j + 1
		default:
			return -1
		}
	}
	return -1
}
