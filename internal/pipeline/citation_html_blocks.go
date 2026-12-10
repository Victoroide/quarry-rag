package pipeline

import (
	"regexp"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// HTML block start conditions of CommonMark 0.31.2, matched after at most
// three spaces of indentation on a line without its line feed.
var (
	htmlStartRaw      = regexp.MustCompile(`(?i)^<(?:pre|script|style|textarea)(?:[ \t>]|$)`)
	htmlStartComment  = regexp.MustCompile(`^<!--`)
	htmlStartPI       = regexp.MustCompile(`^<\?`)
	htmlStartDecl     = regexp.MustCompile(`^<![A-Za-z]`)
	htmlStartCDATA    = regexp.MustCompile(`^<!\[CDATA\[`)
	htmlStartBlock    = regexp.MustCompile(`(?i)^</?(?:address|article|aside|base|basefont|blockquote|body|caption|center|col|colgroup|dd|details|dialog|dir|div|dl|dt|fieldset|figcaption|figure|footer|form|frame|frameset|h1|h2|h3|h4|h5|h6|head|header|hr|html|iframe|legend|li|link|main|menu|menuitem|nav|noframes|ol|optgroup|option|p|param|search|section|summary|table|tbody|td|tfoot|th|thead|title|tr|track|ul)(?:[ \t>]|/>|$)`)
	htmlStartOpenTag  = regexp.MustCompile(`^<([A-Za-z][A-Za-z0-9-]*)(?:[ \t]+[A-Za-z_:][A-Za-z0-9_.:-]*(?:[ \t]*=[ \t]*(?:[^ \t"'=<>` + "`" + `]+|'[^']*'|"[^"]*"))?)*[ \t]*/?>[ \t]*$`)
	htmlStartCloseTag = regexp.MustCompile(`^</[A-Za-z][A-Za-z0-9-]*[ \t]*>[ \t]*$`)
	htmlRawTagName    = regexp.MustCompile(`(?i)^(?:pre|script|style|textarea)$`)
)

// htmlBlockStart returns the HTML block type that line starts, or zero.
// afterParagraph tells that the line would interrupt a paragraph.
func htmlBlockStart(line []byte, afterParagraph bool) ast.HTMLBlockType {
	if n := len(line); n > 0 && line[n-1] == '\n' {
		line = line[:n-1]
	}
	switch {
	case htmlStartRaw.Match(line):
		return ast.HTMLBlockType1
	case htmlStartComment.Match(line):
		return ast.HTMLBlockType2
	case htmlStartPI.Match(line):
		return ast.HTMLBlockType3
	case htmlStartCDATA.Match(line):
		return ast.HTMLBlockType5
	case htmlStartDecl.Match(line):
		return ast.HTMLBlockType4
	case htmlStartBlock.Match(line):
		return ast.HTMLBlockType6
	case afterParagraph:
		return 0 // type 7 cannot interrupt a paragraph
	}
	if m := htmlStartOpenTag.FindSubmatch(line); len(m) > 1 && !htmlRawTagName.Match(m[1]) {
		return ast.HTMLBlockType7
	}
	if htmlStartCloseTag.Match(line) {
		return ast.HTMLBlockType7
	}
	return 0
}

// htmlBlockStarts replaces the start conditions of the HTML block parser with
// the ones above and keeps its end conditions, which match the specification.
// The parser's own start conditions differ in seven ways: it opens a raw HTML
// block on a self-closing raw tag, treats meta as a block name, accepts a space
// after the slash of a closing tag, misses a declaration with a lowercase name,
// rejects closing raw tags (</script>, </style>, </pre>) as type 7 starts,
// rejects a trailing tab after a complete tag, and accepts any \s whitespace
// (such as a form feed or lone carriage return) after a raw tag name. Whether a
// line is HTML decides whether a following fence can interrupt it, so each
// difference would hide or expose code.
//
// Two tested cases depart from the reference implementations in favor of the
// specification text: the four self-closing raw tags (script, pre, style and
// textarea), which the reference implementations read as complete tags starting
// a type 7 block while the specification excludes those open-tag names from
// type 7; and a form feed or vertical tab after a raw tag name, which they read
// as a type 1 start while the specification allows only a space, a tab, > or
// the end of the line.
type htmlBlockStarts struct{ inner parser.BlockParser }

func (h htmlBlockStarts) Trigger() []byte { return h.inner.Trigger() }

func (h htmlBlockStarts) Open(_ ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, segment := reader.PeekLine()
	offset := pc.BlockOffset()
	if offset < 0 || offset >= len(line) {
		return nil, parser.NoChildren
	}
	typ := htmlBlockStart(line[offset:], ast.IsParagraph(pc.LastOpenedBlock().Node))
	if typ == 0 {
		return nil, parser.NoChildren
	}
	node := ast.NewHTMLBlock(typ)
	reader.AdvanceToEOL()
	node.Lines().Append(segment)
	return node, parser.NoChildren
}

func (h htmlBlockStarts) Continue(node ast.Node, reader text.Reader, pc parser.Context) parser.State {
	return h.inner.Continue(node, reader, pc)
}

func (h htmlBlockStarts) Close(node ast.Node, reader text.Reader, pc parser.Context) {
	h.inner.Close(node, reader, pc)
}

func (h htmlBlockStarts) CanInterruptParagraph() bool { return true }

func (h htmlBlockStarts) CanAcceptIndentedLine() bool { return false }
