package pipeline

import (
	"sort"
	"strings"
	"sync"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const (
	// maxCodeStructureBytes bounds the answer size parsed for Markdown blocks.
	maxCodeStructureBytes = 64 << 10
	// maxCodeStructureDepth bounds the container nesting any line can reach.
	maxCodeStructureDepth = 32
)

// codeStructure is the size and container depth bound of an answer. depth
// is -1 for an answer longer than maxCodeStructureBytes, which is not scanned.
type codeStructure struct{ bytes, depth int }

func measureCodeStructure(answer string) codeStructure {
	if len(answer) > maxCodeStructureBytes {
		return codeStructure{bytes: len(answer), depth: -1}
	}
	return codeStructure{bytes: len(answer), depth: containerDepthBound(answer)}
}

// limited reports whether the answer exceeds the parsing bounds.
func (c codeStructure) limited() bool { return c.depth < 0 || c.depth > maxCodeStructureDepth }

// codeStructureLimited reports whether answer exceeds the parsing bounds. The
// size check comes first, so an oversized answer is never scanned.
func codeStructureLimited(answer string) bool {
	return measureCodeStructure(answer).limited()
}

// lineScanner splits a text into lines. A line ends at a line feed, a carriage
// return and line feed, or a carriage return alone, as in CommonMark 0.31.2.
// It keeps the offsets of the next line feed and the next carriage return that
// strings.IndexByte found and searches again only once a line starts past one,
// so each byte is searched at most once for each terminator. A set search with
// strings.IndexAny would test one byte at a time instead.
type lineScanner struct {
	s      string
	lf, cr int // offset of the next terminator at or after the last search, or len(s)
}

func newLineScanner(s string) lineScanner { return lineScanner{s: s, lf: -1, cr: -1} }

// lineBreak returns the end of the line that starts at start and the start of
// the next line. start must not decrease between calls.
func (l *lineScanner) lineBreak(start int) (end, next int) {
	if l.lf < start {
		l.lf = indexByteFrom(l.s, start, '\n')
	}
	if l.cr < start {
		l.cr = indexByteFrom(l.s, start, '\r')
	}
	end = min(l.lf, l.cr)
	if end == len(l.s) {
		return end, end
	}
	if l.cr == end && end+1 < len(l.s) && l.s[end+1] == '\n' {
		return end, end + 2
	}
	return end, end + 1
}

// indexByteFrom returns the offset of the first c at or after from, or len(s).
func indexByteFrom(s string, from int, c byte) int {
	if i := strings.IndexByte(s[from:], c); i >= 0 {
		return from + i
	}
	return len(s)
}

// containerDepthBound returns an upper bound on the block containers open at
// any line. For each line holding a block quote or list marker in its leading
// container prefix, the bound is the number of such markers plus half the
// indentation columns of the prefix. Tabs advance to the next multiple of four.
// Depth grows only on a line that opens a container, and each container
// continued into such a line needs a quote marker or at least two columns.
// Thematic breaks such as "* * *" count as markers, which is conservative. The
// scan is linear in the length of answer.
func containerDepthBound(answer string) int {
	bound := 0
	lines := newLineScanner(answer)
	for lineStart := 0; lineStart < len(answer); {
		lineEnd, next := lines.lineBreak(lineStart)
		bound = max(bound, linePrefixDepthBound(answer[lineStart:lineEnd]))
		lineStart = next
	}
	return bound
}

func linePrefixDepthBound(line string) int {
	// col is the real column, so tab stops follow the line; indent counts only
	// the columns spent on whitespace.
	col, indent, containers := 0, 0, 0
	for i := 0; i < len(line); {
		switch c := line[i]; {
		case c == ' ':
			col, indent, i = col+1, indent+1, i+1
		case c == '\t':
			width := 4 - col%4
			col, indent, i = col+width, indent+width, i+1
		case c == '>':
			col, containers, i = col+1, containers+1, i+1
		case c == '-' || c == '+' || c == '*':
			if i+1 < len(line) && !markerTerminator(line[i+1]) {
				return markedDepthBound(containers, indent)
			}
			col, containers, i = col+1, containers+1, i+1
		case c >= '0' && c <= '9':
			j := i
			for j < len(line) && j-i < 10 && line[j] >= '0' && line[j] <= '9' {
				j++
			}
			// An ordered marker has one to nine digits and a delimiter.
			if j-i > 9 || j >= len(line) || (line[j] != '.' && line[j] != ')') ||
				(j+1 < len(line) && !markerTerminator(line[j+1])) {
				return markedDepthBound(containers, indent)
			}
			col, containers, i = col+j-i+1, containers+1, j+1
		default:
			return markedDepthBound(containers, indent)
		}
	}
	return markedDepthBound(containers, indent)
}

func markedDepthBound(containers, indent int) int {
	if containers == 0 {
		return 0
	}
	return containers + indent/2
}

// markerTerminator reports whether c may follow a list marker.
func markerTerminator(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r'
}

// fenceSpan locates one fenced code block in the source.
type fenceSpan struct {
	start     int // first delimiter byte of the opener
	openerEnd int // end of the opener line, without its terminator
	closerEnd int // end of the closing delimiter run, or -1 when unclosed
}

// fenceSpans maps each fenced code block of one parse to its source span.
type fenceSpans map[ast.Node]*fenceSpan

var fenceSpansKey = parser.NewContextKey()

// codeFenceRecorder wraps the CommonMark fenced code block parser to record the
// delimiter offsets that the syntax tree does not expose. It keeps no state of
// its own, so one parser serves concurrent parses.
type codeFenceRecorder struct{ inner parser.BlockParser }

func (r codeFenceRecorder) Trigger() []byte { return r.inner.Trigger() }

func (r codeFenceRecorder) Open(parent ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, segment := reader.PeekLine()
	node, state := r.inner.Open(parent, reader, pc)
	if node == nil {
		return nil, state
	}
	// A partly consumed tab shows as padding spaces ahead of the segment.
	base := segment.Start - segment.Padding
	spans, _ := pc.Get(fenceSpansKey).(fenceSpans)
	if spans == nil {
		spans = make(fenceSpans)
		pc.Set(fenceSpansKey, spans)
	}
	spans[node] = &fenceSpan{start: base + pc.BlockOffset(), openerEnd: base + trimmedLineLength(line), closerEnd: -1}
	return node, state
}

func (r codeFenceRecorder) Continue(node ast.Node, reader text.Reader, pc parser.Context) parser.State {
	line, segment := reader.PeekLine()
	state := r.inner.Continue(node, reader, pc)
	if state != parser.Close {
		return state
	}
	if spans, _ := pc.Get(fenceSpansKey).(fenceSpans); spans[node] != nil {
		spans[node].closerEnd = segment.Start - segment.Padding + delimiterRunEnd(line)
	}
	return state
}

func (r codeFenceRecorder) Close(node ast.Node, reader text.Reader, pc parser.Context) {
	r.inner.Close(node, reader, pc)
}

func (r codeFenceRecorder) CanInterruptParagraph() bool { return r.inner.CanInterruptParagraph() }

func (r codeFenceRecorder) CanAcceptIndentedLine() bool { return r.inner.CanAcceptIndentedLine() }

// delimiterRunEnd returns the end of the run of identical bytes that starts at
// the first byte of line other than a space or tab.
func delimiterRunEnd(line []byte) int {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i == len(line) {
		return i
	}
	char := line[i]
	for i < len(line) && line[i] == char {
		i++
	}
	return i
}

// trimmedLineLength returns the length of line without a line feed or a
// carriage return and line feed at its end.
func trimmedLineLength(line []byte) int {
	n := len(line)
	if n > 0 && line[n-1] == '\n' {
		n--
	}
	if n > 0 && line[n-1] == '\r' {
		n--
	}
	return n
}

// blockParser parses block structure only. It has no paragraph transformers
// and no inline parsers, which keeps the cost linear within the bounds above:
// link reference definitions and inline markup cannot change where code blocks
// start or end. The fenced code parser is wrapped to record delimiter offsets,
// and the HTML block parser to start blocks as CommonMark 0.31.2 does.
var blockParser = sync.OnceValue(func() parser.Parser {
	fenced := parser.NewFencedCodeBlockParser()
	html := parser.NewHTMLBlockParser()
	blocks := parser.DefaultBlockParsers()
	for i, block := range blocks {
		switch block.Value {
		case fenced:
			blocks[i] = util.Prioritized(codeFenceRecorder{inner: fenced}, block.Priority)
		case html:
			blocks[i] = util.Prioritized(htmlBlockStarts{inner: html}, block.Priority)
		}
	}
	return parser.NewParser(parser.WithBlockParsers(blocks...))
})

// markdownCodeBlocks returns the sorted byte ranges of fenced and indented code
// blocks in every container, as CommonMark 0.31.2 defines them. A fenced range
// runs from the opening delimiter to the end of the closing delimiter run, or
// to the end of the last content line when the container ends first. An
// indented range runs from the first content byte to the end of the last
// content line. Line terminators are not part of a range. HTML blocks, which
// start as the specification defines them, are not code.
func markdownCodeBlocks(answer string) [][2]int {
	return codeBlocksFrom(blockParser(), answer)
}

// codeBlocksFrom is markdownCodeBlocks with an explicit parser. A parser
// failure treats the whole answer as code, so nothing in it is ever edited.
func codeBlocksFrom(p parser.Parser, answer string) (ranges [][2]int) {
	defer func() {
		if recover() != nil {
			ranges = [][2]int{{0, len(answer)}}
		}
	}()
	// The parser ends lines only at a line feed. It reads a carriage return
	// before a line feed as part of the line, so a marker-only list item such
	// as "12.\r\n" is not a list item to it, and it reads a lone carriage
	// return as an ordinary byte. CommonMark ends a line at either. Parsing a
	// copy with every line ending written as a line feed, and mapping the
	// offsets back, gives CRLF and CR answers the same ranges as LF answers.
	src, dropped := withLineFeeds(answer)
	pc := parser.NewContext()
	pc.Set(fenceSpansKey, make(fenceSpans))
	doc := p.Parse(text.NewReader(src), parser.WithContext(pc))
	spans, _ := pc.Get(fenceSpansKey).(fenceSpans)
	complete := true
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch block := node.(type) {
		case *ast.FencedCodeBlock:
			span := spans[node]
			if span == nil {
				complete = false
				return ast.WalkSkipChildren, nil
			}
			end := span.closerEnd
			if end < 0 {
				end = span.openerEnd
				if n := block.Lines().Len(); n > 0 {
					end = lineContentEnd(src, block.Lines().At(n-1).Stop)
				}
			}
			ranges = append(ranges, [2]int{span.start, end})
		case *ast.CodeBlock:
			lines := block.Lines()
			if lines.Len() == 0 {
				complete = false
				return ast.WalkSkipChildren, nil
			}
			ranges = append(ranges, [2]int{lines.At(0).Start, lineContentEnd(src, lines.At(lines.Len()-1).Stop)})
		}
		return ast.WalkContinue, nil
	})
	if !complete {
		return [][2]int{{0, len(answer)}}
	}
	for i, r := range ranges {
		// A range ends before the carriage return that precedes a line feed.
		ranges[i] = [2]int{r[0] + dropped.before(r[0]+1), r[1] + dropped.before(r[1])}
	}
	return ranges
}

// droppedReturns lists, in ascending order, the offsets in a copy of an answer
// at which a carriage return of the original was dropped.
type droppedReturns []int

// before returns how many carriage returns were dropped at offsets below pos.
func (d droppedReturns) before(pos int) int {
	return sort.SearchInts(d, pos)
}

// withLineFeeds returns answer as bytes with every line ending written as a
// line feed: the carriage return of every CRLF pair is removed, with the
// offsets of those removals, and a lone carriage return becomes a line feed,
// which keeps offsets.
func withLineFeeds(answer string) ([]byte, droppedReturns) {
	if strings.IndexByte(answer, '\r') < 0 {
		return []byte(answer), nil
	}
	src := make([]byte, 0, len(answer))
	var dropped droppedReturns
	for i := 0; i < len(answer); i++ {
		switch {
		case answer[i] != '\r':
			src = append(src, answer[i])
		case i+1 < len(answer) && answer[i+1] == '\n':
			dropped = append(dropped, len(src))
		default:
			src = append(src, '\n')
		}
	}
	return src, dropped
}

// lineContentEnd moves stop back over a line feed or a carriage return and line
// feed that ends the line.
func lineContentEnd(src []byte, stop int) int {
	return trimmedLineLength(src[:stop])
}
