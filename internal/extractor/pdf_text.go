package extractor

import (
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/pdf"
)

// pdfMatrix is a PDF transformation matrix [a b c d e f].
type pdfMatrix [6]float64

var pdfIdentity = pdfMatrix{1, 0, 0, 1, 0, 0}

// mul returns the matrix that applies m and then n.
func (m pdfMatrix) mul(n pdfMatrix) pdfMatrix {
	return pdfMatrix{
		m[0]*n[0] + m[1]*n[2], m[0]*n[1] + m[1]*n[3],
		m[2]*n[0] + m[3]*n[2], m[2]*n[1] + m[3]*n[3],
		m[4]*n[0] + m[5]*n[2] + n[4], m[4]*n[1] + m[5]*n[3] + n[5],
	}
}

// translate returns the matrix that moves by tx and ty and then applies m.
func (m pdfMatrix) translate(tx, ty float64) pdfMatrix {
	return pdfMatrix{m[0], m[1], m[2], m[3], tx*m[0] + ty*m[2] + m[4], tx*m[1] + ty*m[3] + m[5]}
}

// pdfMatrixOf reads six number operands.
func pdfMatrixOf(args []pdf.Value) pdfMatrix {
	var m pdfMatrix
	for i := range m {
		m[i] = args[i].Float64()
	}
	return m
}

// Word and line breaks. Sizes are in em.
const (
	pdfWordGapShare   = 0.5  // share of the space width that makes a word gap
	pdfLetterGapShare = 1.5  // share of the line's letter spacing that a word gap exceeds
	pdfWideGap        = 1.0  // a gap of at least this size is always a word gap
	pdfLineShift      = 0.5  // a move across the baseline of more than this starts a line
	pdfJoinLeft       = -0.3 // a new text object may start this far left of the line end
	pdfMinGap         = 0.02 // smaller gaps are not recorded
	pdfTurn           = 0.9  // a smaller cosine between directions starts a line
	pdfScriptShift    = 0.1  // a larger move across the baseline raises or lowers text
)

// maxPDFCoordinate bounds the device coordinates and sizes that position text.
// A larger or non-finite value leaves the position unknown.
const maxPDFCoordinate = 1e9

// pdfGap is a gap before the byte at offset of the buffered line.
type pdfGap struct {
	offset int
	em     float64 // size of the gap
	space  float64 // space width of the font before the gap
	script bool    // the text after the gap is raised or lowered against the text before it
}

// pdfLayout turns text positions into word and line breaks. The line is
// buffered until it ends, because its own letter spacing sets the smallest
// word gap. Its gaps are bounded by the shown strings, and so by the decoded
// content budget.
type pdfLayout struct {
	line   strings.Builder
	gaps   []pdfGap
	breaks int // line breaks that BT, T*, ' and " may request since the last shown text

	placed bool // the end of the last shown text is known
	known  bool // the widths of the last shown text are stated by its font
	// End of the last shown glyph of text and the unit direction of its
	// baseline, in device space, with the size of an em along and across it.
	x, y, dx, dy, em, height float64
	rx, ry                   float64 // offset of the text rise of the last shown text
	space                    float64 // space width of the last font
}

// pdfPosition is the origin of the next glyph in device space, the direction of
// the baseline scaled to one em, and the size of an em along and across it.
type pdfPosition struct {
	x, y, ax, ay, em, height float64
	rx, ry                   float64 // offset of the text rise
}

// place returns the position of the next glyph. ok is false when the position
// is unknown.
func (s *pdfGraphics) place() (pos pdfPosition, ok bool) {
	trm := s.tm.mul(s.ctm)
	pos.x, pos.y = trm[4], trm[5]
	pos.rx, pos.ry = s.rise*trm[2], s.rise*trm[3]
	pos.ax, pos.ay = trm[0]*s.size*s.hscale, trm[1]*s.size*s.hscale
	pos.em = math.Hypot(pos.ax, pos.ay)
	pos.height = math.Hypot(trm[2], trm[3]) * math.Abs(s.size)
	ok = pdfUsable(pos.x) && pdfUsable(pos.y) && pdfUsable(pos.x+pos.rx) && pdfUsable(pos.y+pos.ry) && pdfUsable(pos.em) && pdfUsable(pos.height) && pos.em > 1e-6 && pos.height > 1e-6
	return pos, ok
}

func pdfUsable(v float64) bool {
	return !math.IsNaN(v) && math.Abs(v) <= maxPDFCoordinate
}

// lineBreak records T*, ' or ", which always start a line.
func (p *pdfPaint) lineBreak() {
	p.layout.breaks++
	p.layout.placed = false
}

// newlines ends the buffered line and writes count line breaks.
func (p *pdfPaint) newlines(count int) {
	if count == 0 {
		return
	}
	p.flushLine()
	for range count {
		p.text.WriteByte('\n')
	}
}

// placeText compares the start of shown text with the end of the previous text
// and records line breaks or a gap.
func (p *pdfPaint) placeText(s *pdfGraphics) {
	lines, gap, script := p.measure(s)
	p.newlines(lines)
	if lines == 0 && (gap > pdfMinGap || script) {
		l := &p.layout
		l.gaps = append(l.gaps, pdfGap{offset: l.line.Len(), em: gap, space: l.space, script: script})
	}
}

// measure returns the line breaks before shown text, the gap to the end of the
// previous text when it continues that line, and whether the text is raised or
// lowered against it.
func (p *pdfPaint) measure(s *pdfGraphics) (lines int, gap float64, script bool) {
	l := &p.layout
	breaks := l.breaks
	l.breaks = 0
	pos, ok := s.place()
	if !l.placed || !ok {
		return breaks, 0, false
	}
	mx, my := pos.x-l.x, pos.y-l.y
	along, across := mx*l.dx+my*l.dy, math.Abs(mx*l.dy-my*l.dx)
	// A change of text rise raises or lowers text but does not start a line.
	shift := math.Abs((mx+pos.rx-l.rx)*l.dy - (my+pos.ry-l.ry)*l.dx)
	gap = along / max(pos.em, l.em)
	newLine := (pos.ax*l.dx+pos.ay*l.dy)/pos.em < pdfTurn || across > pdfLineShift*max(pos.height, l.height)
	switch {
	case breaks > 0:
		// A new text object continues the line only where known widths place it.
		if !l.known || newLine || gap > pdfWideGap || gap < pdfJoinLeft {
			return breaks, 0, false
		}
	case newLine:
		return 1, 0, false
	}
	script = shift > pdfScriptShift*max(pos.height, l.height)
	if !l.known && s.moved && gap < pdfWideGap {
		return 0, 0, script // the end of the previous string is only estimated
	}
	return 0, gap, script
}

// advanceText moves the text position past a shown string. For a string that
// shows text it records where the last glyph ended; a string that shows none,
// such as glyphs that cannot be decoded, leaves gaps measured from the text
// before it.
func (p *pdfPaint) advanceText(s *pdfGraphics, raw string, decoded int, visible bool) {
	codes, width, spaces := s.font.advance(raw, decoded)
	s.tm = s.tm.translate((width*s.size+s.charSpace*float64(codes)+s.wordSpace*float64(spaces))*s.hscale, 0)
	if !visible {
		return
	}
	s.moved = false
	l := &p.layout
	pos, ok := s.place()
	if !ok {
		l.placed = false
		return
	}
	l.placed, l.known = true, s.font.known
	l.x, l.y, l.dx, l.dy, l.em, l.height, l.space = pos.x, pos.y, pos.ax/pos.em, pos.ay/pos.em, pos.em, pos.height, s.font.space
	l.rx, l.ry = pos.rx, pos.ry
}

// flushLine writes the buffered line with a space at each word gap.
func (p *pdfPaint) flushLine() {
	l := &p.layout
	line := l.line.String()
	spacing := pdfLetterSpacing(line, l.gaps)
	last := 0
	for _, g := range l.gaps {
		if g.offset == 0 || pdfSpaceNear(line, g.offset) {
			continue
		}
		if g.script && pdfNumberSplit(line, g.offset) {
			// A raised or lowered number, such as a note mark or an exponent,
			// does not extend the number before it.
			p.text.WriteString(line[last:g.offset])
			p.text.WriteByte(' ')
			last = g.offset
			continue
		}
		if g.em < pdfWideGap && (g.em < max(pdfWordGapShare*g.space, pdfLetterGapShare*spacing) || pdfUnspaced(line, g.offset)) {
			continue
		}
		p.text.WriteString(line[last:g.offset])
		p.text.WriteByte(' ')
		last = g.offset
	}
	p.text.WriteString(line[last:])
	l.line.Reset()
	l.gaps = l.gaps[:0]
}

// pdfLetterSpacing returns the median gap between neighboring letters or digits
// of a line. It is zero unless most such pairs are set apart, and punctuation
// does not count, so that dot leaders are not mistaken for it.
func pdfLetterSpacing(line string, gaps []pdfGap) float64 {
	if len(gaps) == 0 {
		return 0
	}
	var sizes []float64
	pairs, next := 0, 0
	var previous rune
	for i, r := range line {
		gap := 0.0
		for next < len(gaps) && gaps[next].offset <= i {
			if gaps[next].offset == i {
				gap = gaps[next].em
			}
			next++
		}
		if pdfLetterOrDigit(previous) && pdfLetterOrDigit(r) {
			pairs++
			if gap > 0 {
				sizes = append(sizes, gap)
			}
		}
		previous = r
	}
	if pairs < 3 || 2*len(sizes) <= pairs {
		return 0
	}
	slices.Sort(sizes)
	// The pairs without a gap sort first, so the median is counted from the top.
	return sizes[len(sizes)-1-(pairs-1)/2]
}

func pdfLetterOrDigit(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// pdfSpaceNear reports white space on either side of offset.
func pdfSpaceNear(line string, offset int) bool {
	before, _ := utf8.DecodeLastRuneInString(line[:offset])
	after, _ := utf8.DecodeRuneInString(line[offset:])
	return unicode.IsSpace(before) || unicode.IsSpace(after)
}

// pdfNumberSplit reports a digit before offset and a number after it: a digit, or a
// sign and a digit.
func pdfNumberSplit(line string, offset int) bool {
	before, _ := utf8.DecodeLastRuneInString(line[:offset])
	after, size := utf8.DecodeRuneInString(line[offset:])
	if strings.ContainsRune("+-\u2212", after) {
		after, _ = utf8.DecodeRuneInString(line[offset+size:])
	}
	return unicode.IsDigit(before) && unicode.IsDigit(after)
}

// pdfUnspaced reports whether both neighbors of offset belong to scripts that
// are written without word spaces.
func pdfUnspaced(line string, offset int) bool {
	before, _ := utf8.DecodeLastRuneInString(line[:offset])
	after, _ := utf8.DecodeRuneInString(line[offset:])
	return pdfUnspacedScript(before) && pdfUnspacedScript(after)
}

func pdfUnspacedScript(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana)
}

// setText sets a text state parameter.
func (s *pdfGraphics) setText(op string, value float64) {
	switch op {
	case "Tc":
		s.charSpace = value
	case "Tw":
		s.wordSpace = value
	case "Tz":
		s.hscale = value / 100
	case "TL":
		s.leading = value
	case "Ts":
		s.rise = value
	}
}
