package pipeline

import (
	"strings"
	"unicode/utf8"
)

// A reference line holds only page and copyright references. Its grammar is
// closed: a line with any other token is not a reference line, so a reference
// can never absorb a quantity, unit or count from other text.
//
//	line    = segment { sep segment } [ "." ]                  the period attached
//	sep     = "|" | "·" | "•" | "," | ";" | SP dash SP        dash = "-" | "–" | "—"
//	segment = page | cjk | copy | framed
//	page    = label num [ total ] [ [ "," ] continued ]
//	label   = pageWord [ ":" ] | pageAbbreviation "." [ ":" ]
//	num     = dotted [ rangeDash dotted ]                       rangeDash = "-" | "–"
//	dotted  = DIGITS { "." DIGITS }                             dots attached
//	total   = "/" DIGITS | totalWord DIGITS
//	cjk     = ordinal [ [ "/" | "," ] "共" DIGITS ( "页" | "頁" ) ]
//	ordinal = ( "第" | "제" ) DIGITS suffix | DIGITS ( suffix | "ページ目" )
//	copy    = cue [ cue2 ] YEAR4 [ rangeDash ( YEAR4 | YEAR2 ) ]
//	cue     = "copyright" | "©"                                 cue2 = "©" | "(" "c" ")"
//	framed  = dash ( DIGITS | page ) dash                       the same dash twice
//
// Words are lowercase, and the only whitespace is one space.

type referenceKind uint8

const (
	referenceDigits referenceKind = iota
	referencePunctuation
	referenceWord
)

type referenceToken struct {
	start, end int
	kind       referenceKind
	spaced     bool
}

// referenceSegment is the rune span of one reference and the class of its
// digit runs.
type referenceSegment struct {
	start, end int
	class      numberClass
}

var (
	referencePageWords        = []string{"page", "pages", "página", "páginas", "pagina", "pagine", "seite", "seiten"}
	referencePageAbbreviation = []string{"p", "pp", "pg", "pág", "pag", "s"}
	referenceTotalWords       = []string{"of", "de", "di", "von", "sur"}
	referenceContinuations    = []string{"continued", "continúa", "continuación", "continuação", "continua", "fortsetzung", "fortgesetzt", "suite"}
	referenceChinesePages     = []string{"页", "頁"}
	referenceChineseSuffixes  = []string{"页", "頁", "ページ"}
	referenceKoreanSuffixes   = []string{"쪽", "페이지"}
	// Longest morphemes first: word lexemes join adjacent letters, so a CJK
	// word such as 页共 splits greedily into these closed morphemes.
	referenceMorphemes = []string{"ページ目", "ページ", "페이지", "第", "页", "頁", "제", "쪽", "共"}
)

type referenceParser struct {
	runes  []rune
	tokens []referenceToken
}

// parseReferenceLine parses the whole line and appends its segments. It reports
// false when any rune is outside the grammar.
func parseReferenceLine(runes []rune, lexemes []numberLexeme, segments []referenceSegment) ([]referenceSegment, bool) {
	if !startsReference(runes, lexemes) {
		return segments, false
	}
	p := referenceParser{runes: runes, tokens: make([]referenceToken, 0, len(lexemes)+2)}
	p.tokenize(lexemes)
	for i := 0; ; {
		end, class := p.segment(i)
		if end < 0 {
			return segments, false
		}
		segments = append(segments, referenceSegment{p.tokens[i].start, p.tokens[end-1].end, class})
		if end == len(p.tokens) {
			return segments, true
		}
		// One attached period may end the line.
		if end == len(p.tokens)-1 && p.mark(end) == '.' && p.attached(end) {
			segments[len(segments)-1].end = p.tokens[end].end
			return segments, true
		}
		if i = p.separator(end); i < 0 || i == len(p.tokens) {
			return segments, false
		}
	}
}

// startsReference is a cheap test of the first lexeme, so prose lines are
// rejected before they are tokenized.
func startsReference(runes []rune, lexemes []numberLexeme) bool {
	if len(lexemes) == 0 {
		return false
	}
	first := lexemes[0]
	text := runes[first.start:first.end]
	switch first.kind {
	case numberDigits:
		return true
	case numberPunctuation:
		return strings.ContainsRune("©-–—", text[0])
	}
	for _, words := range [][]string{referencePageWords, referencePageAbbreviation, {"copyright", "第", "제"}} {
		for _, w := range words {
			if runesEqual(text, w) {
				return true
			}
		}
	}
	return false
}

func (p *referenceParser) tokenize(lexemes []numberLexeme) {
	previousEnd := -1
	for _, l := range lexemes {
		spaced := previousEnd >= 0 && l.start > previousEnd
		previousEnd = l.end
		switch l.kind {
		case numberDigits:
			p.tokens = append(p.tokens, referenceToken{l.start, l.end, referenceDigits, spaced})
		case numberPunctuation:
			p.tokens = append(p.tokens, referenceToken{l.start, l.end, referencePunctuation, spaced})
		default:
			if !p.splitMorphemes(l, spaced) {
				p.tokens = append(p.tokens, referenceToken{l.start, l.end, referenceWord, spaced})
			}
		}
	}
}

// splitMorphemes appends one token per morpheme when the word is made only of
// two or more closed CJK morphemes.
func (p *referenceParser) splitMorphemes(l numberLexeme, spaced bool) bool {
	first := len(p.tokens)
	for at := l.start; at < l.end; {
		next := at
		for _, m := range referenceMorphemes {
			if n := utf8.RuneCountInString(m); at+n <= l.end && runesEqual(p.runes[at:at+n], m) {
				next = at + n
				break
			}
		}
		if next == at {
			p.tokens = p.tokens[:first]
			return false
		}
		p.tokens = append(p.tokens, referenceToken{at, next, referenceWord, spaced && at == l.start})
		at = next
	}
	if len(p.tokens)-first < 2 {
		p.tokens = p.tokens[:first]
		return false
	}
	return true
}

func runesEqual(runes []rune, s string) bool {
	i := 0
	for _, r := range s {
		if i >= len(runes) || runes[i] != r {
			return false
		}
		i++
	}
	return i == len(runes)
}

func (p *referenceParser) mark(at int) rune {
	if at < 0 || at >= len(p.tokens) || p.tokens[at].kind != referencePunctuation {
		return 0
	}
	return p.runes[p.tokens[at].start]
}

func (p *referenceParser) digits(at int) int {
	if at < 0 || at >= len(p.tokens) || p.tokens[at].kind != referenceDigits {
		return 0
	}
	return p.tokens[at].end - p.tokens[at].start
}

func (p *referenceParser) word(at int, words ...string) bool {
	if at < 0 || at >= len(p.tokens) || p.tokens[at].kind != referenceWord {
		return false
	}
	for _, w := range words {
		if runesEqual(p.runes[p.tokens[at].start:p.tokens[at].end], w) {
			return true
		}
	}
	return false
}

func (p *referenceParser) attached(at int) bool {
	return at >= 0 && at < len(p.tokens) && !p.tokens[at].spaced
}

func isReferenceDash(r rune) bool { return r == '-' || r == '–' || r == '—' }

// segment returns the end of the segment that starts at i, or -1.
func (p *referenceParser) segment(i int) (end int, class numberClass) {
	switch {
	case p.word(i, referencePageWords...) || p.word(i, referencePageAbbreviation...):
		return p.page(i), numberPage
	case p.word(i, "第", "제") || p.digits(i) > 0:
		return p.cjk(i), numberPage
	case p.mark(i) == '©' || p.word(i, "copyright"):
		return p.copyright(i), numberCopyright
	case isReferenceDash(p.mark(i)):
		return p.framed(i), numberPage
	}
	return -1, 0
}

// separator returns the index after the separator at i, or -1.
func (p *referenceParser) separator(i int) int {
	switch r := p.mark(i); {
	case r == '|' || r == '·' || r == '•' || r == ',' || r == ';':
		return i + 1
	case isReferenceDash(r) && !p.attached(i) && i+1 < len(p.tokens) && !p.attached(i+1):
		return i + 1
	}
	return -1
}

func (p *referenceParser) page(i int) int {
	j := i + 1
	if !p.word(i, referencePageWords...) {
		if p.mark(j) != '.' || !p.attached(j) {
			return -1
		}
		j++
	}
	if p.mark(j) == ':' {
		j++
	}
	if j = p.dotted(j); j < 0 {
		return -1
	}
	if r := p.mark(j); r == '-' || r == '–' {
		if k := p.dotted(j + 1); k >= 0 {
			j = k
		}
	}
	switch {
	case p.mark(j) == '/' && p.digits(j+1) > 0:
		j += 2
	case p.word(j, referenceTotalWords...) && p.digits(j+1) > 0:
		j += 2
	}
	k := j
	if p.mark(k) == ',' {
		k++
	}
	if end := p.continuation(k); end >= 0 {
		return end
	}
	return j
}

// dotted returns the end of DIGITS { "." DIGITS }, or -1.
func (p *referenceParser) dotted(i int) int {
	if p.digits(i) == 0 {
		return -1
	}
	i++
	for p.mark(i) == '.' && p.digits(i+1) > 0 && p.attached(i) && p.attached(i+1) {
		i += 2
	}
	return i
}

func (p *referenceParser) continuation(i int) int {
	switch {
	case p.word(i, referenceContinuations...):
		return i + 1
	case p.word(i, "cont") && p.mark(i+1) == '.' && p.attached(i+1):
		return i + 2
	case p.mark(i) == '(' && p.word(i+1, "continued", "suite") && p.mark(i+2) == ')':
		return i + 3
	}
	return -1
}

func (p *referenceParser) cjk(i int) int {
	var j int
	switch {
	case p.word(i, "第"):
		if p.digits(i+1) == 0 || !p.word(i+2, referenceChineseSuffixes...) {
			return -1
		}
		j = i + 3
	case p.word(i, "제"):
		if p.digits(i+1) == 0 || !p.word(i+2, referenceKoreanSuffixes...) {
			return -1
		}
		j = i + 3
	case p.word(i+1, "ページ目"):
		j = i + 2
	case p.word(i+1, referenceChineseSuffixes...) || p.word(i+1, referenceKoreanSuffixes...):
		j = i + 2
	default:
		return -1
	}
	k := j
	if r := p.mark(k); r == '/' || r == ',' {
		k++
	}
	if p.word(k, "共") && p.digits(k+1) > 0 && p.word(k+2, referenceChinesePages...) {
		return k + 3
	}
	return j
}

func (p *referenceParser) copyright(i int) int {
	j := p.copyrightCue(i)
	if j < 0 {
		return -1
	}
	if k := p.symbolCue(j); k >= 0 {
		j = k
	}
	if p.digits(j) != 4 {
		return -1
	}
	j++
	if r := p.mark(j); (r == '-' || r == '–') && (p.digits(j+1) == 4 || p.digits(j+1) == 2) {
		j += 2
	}
	return j
}

func (p *referenceParser) copyrightCue(i int) int {
	switch {
	case p.word(i, "copyright"), p.mark(i) == '©':
		return i + 1
	}
	return -1
}

// symbolCue returns the end of a © sign or a (c) mark at i, or -1.
func (p *referenceParser) symbolCue(i int) int {
	switch {
	case p.mark(i) == '©':
		return i + 1
	case p.mark(i) == '(' && p.word(i+1, "c") && p.mark(i+2) == ')' && p.attached(i+1) && p.attached(i+2):
		return i + 3
	}
	return -1
}

// framed returns the end of a number or a labeled page framed by the same
// dash on both sides, or -1.
func (p *referenceParser) framed(i int) int {
	j := i + 1
	switch {
	case p.digits(j) > 0:
		j++
	case p.word(j, referencePageWords...) || p.word(j, referencePageAbbreviation...):
		if j = p.page(j); j < 0 {
			return -1
		}
	default:
		return -1
	}
	if p.mark(j) != p.mark(i) {
		return -1
	}
	return j + 1
}
