package pipeline

import (
	"slices"
	"strings"
	"unicode"
)

type numberClass uint8

const (
	numberValue numberClass = iota
	numberQuantity
	numberDate
	numberVersion
	numberPage
	numberCopyright
)

func (c numberClass) incidental() bool {
	return c == numberPage || c == numberCopyright
}

type numberLexemeKind uint8

const (
	numberPunctuation numberLexemeKind = iota
	numberDigits
	numberWord
)

type numberLexeme struct {
	start, end int
	kind       numberLexemeKind
	upper      bool
}

type numberGrammar struct {
	runes   []rune
	lexemes []numberLexeme
	// wrappedInitial marks a line that follows a line break, not a paragraph
	// break, after a previous line that ends in a dotted single letter.
	wrappedInitial bool
}

// maxReferenceLineRunes bounds the lines that may be reference lines.
const maxReferenceLineRunes = 160

// splitQuantityLookahead bounds the runes after a line break that decide
// whether the break separates a number from its quantity: a unit word, a
// symbol, or a separator with its digits.
const splitQuantityLookahead = 12

// lineSpan locates one line of line-preserving runes. before and after are the
// separators that bound it, or zero at a text edge. first and last are the
// line's edge runes before case folding.
type lineSpan struct {
	start, end    int
	before, after rune
	first, last   rune
}

func isLineSeparator(r rune) bool { return r == '\n' || r == paragraphRune }

func lineSpans(runes []rune, spans []lineSpan) []lineSpan {
	start := 0
	var before rune
	for i := 0; i <= len(runes); i++ {
		var after rune
		if i < len(runes) {
			if !isLineSeparator(runes[i]) {
				continue
			}
			after = runes[i]
		}
		span := lineSpan{start: start, end: i, before: before, after: after}
		if start < i {
			span.first, span.last = runes[start], runes[i-1]
		}
		spans = append(spans, span)
		start, before = i+1, after
	}
	return spans
}

// closesSentence reports whether a line ending in r completes its statement.
func closesSentence(r rune) bool {
	return strings.ContainsRune(".!?:;。！？：；)]}»\"'”’」』】）", r)
}

// continuesLine reports whether a line starting with r reads as a wrapped
// continuation of the previous line.
func continuesLine(r rune) bool {
	return unicode.IsLower(r) || unicode.IsDigit(r) || strings.ContainsRune(",，、;；:：)）]】.。", r)
}

// Each stored excerpt line has its own lexical context. Normalize word case
// for alignment after recording the case of each word's initial rune. Proven
// lines come from stored source line boundaries: a line bounded by two
// separators on closed edges may be a reference line, and a text or cut edge
// is never proven.
func (x *meaningSignals) extractNumbers(proven bool) {
	var buffer [64]numberLexeme
	lexemes := buffer[:0]
	if !proven {
		start := 0
		for i, r := range x.runes {
			if isLineSeparator(r) {
				lexemes, _ = x.extractLineNumbers(x.runes[start:i], start, lexemes[:0], false, wrappedAfterInitial(x.runes, start))
				start = i + 1
			}
		}
		x.extractLineNumbers(x.runes[start:], start, lexemes[:0], false, wrappedAfterInitial(x.runes, start))
		return
	}
	var joinBuffer [8]int
	joins := joinBuffer[:0]
	for i, r := range x.runes {
		if r == '\n' && splitsQuantity(x.runes, i) {
			x.runes[i] = ' '
			joins = append(joins, i)
		}
	}
	var spanBuffer [16]lineSpan
	spans := lineSpans(x.runes, spanBuffer[:0])
	previousReference := false
	for i, span := range spans {
		for len(joins) > 0 && joins[0] < span.start {
			joins = joins[1:]
		}
		// A span joined across a split quantity is two source lines read as
		// one, never a single reference line.
		joined := len(joins) > 0 && joins[0] < span.end
		candidate := false
		if !joined && i > 0 && i < len(spans)-1 && span.end-span.start <= maxReferenceLineRunes {
			before := span.before == paragraphRune || closesSentence(spans[i-1].last) || previousReference
			after := span.after == paragraphRune || !continuesLine(spans[i+1].first)
			candidate = before && after
		}
		lexemes, previousReference = x.extractLineNumbers(x.runes[span.start:span.end], span.start, lexemes[:0], candidate, wrappedAfterInitial(x.runes, span.start))
	}
}

// splitsQuantity reports whether the line break at i separates a number from
// a unit, sign, currency symbol, fraction or range that the joined text
// attaches to it. Such a break does not end a line, so the number keeps the
// reading it has in the body, and the joined line is never a reference line.
// A capitalized word that opens a sentence does not attach. The joined copy
// keeps the caller's runes intact.
func splitsQuantity(runes []rune, i int) bool {
	if i == 0 || i+1 >= len(runes) || !unicode.IsDigit(runes[i-1]) {
		return false
	}
	start := i - 1
	for start > 0 && unicode.IsDigit(runes[start-1]) {
		start--
	}
	end := i + 1
	for end < len(runes) && end-i <= splitQuantityLookahead && !isLineSeparator(runes[end]) {
		end++
	}
	var buffer [32]rune
	joined := append(append(append(buffer[:0], runes[start:i]...), ' '), runes[i+1:end]...)
	var lexemeBuffer [8]numberLexeme
	g := numberGrammar{runes: joined, lexemes: lexNumberLine(joined, lexemeBuffer[:0])}
	if g.quantity(0, 1) {
		return !opensSentence(g, runes[start:end])
	}
	next := g.mark(1)
	return (next == '/' || isNumberRangeDash(next) || unicode.Is(unicode.Sm, next)) && g.is(2, numberDigits)
}

// opensSentence reports whether the word after the break in g opens a
// sentence rather than naming a unit. The word is capitalized with no other
// capital letter, and a spaced word starting with a lowercase letter follows
// it, or it takes an attached period before a spaced capitalized word, as an
// initial or a title such as "Ms." does. Lowercase and all-capital symbols
// such as "kg", "KG" and "MHz", and a capital letter before another
// capitalized word, as in "V DC", still name a unit. The lexemes of g index
// original, the unfolded runes of the joined copy.
func opensSentence(g numberGrammar, original []rune) bool {
	const word = 1
	if !g.is(word, numberWord) || !g.lexemes[word].upper {
		return false
	}
	for _, r := range original[g.lexemes[word].start+1 : g.lexemes[word].end] {
		if unicode.IsUpper(r) || unicode.IsTitle(r) {
			return false
		}
	}
	next := word + 1
	if g.mark(next) == '.' && g.attached(word, next) {
		next++
		return g.is(next, numberWord) && !g.attached(next-1, next) && g.lexemes[next].upper
	}
	return g.is(next, numberWord) && !g.attached(word, next) && unicode.IsLower(original[g.lexemes[next].start])
}

// isNumberWordRune reports whether r belongs to a word lexeme: a run of
// letters and marks.
func isNumberWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsMark(r) }

// endsInDottedInitial reports whether runes end in a period attached to a word
// of one rune, the reading abbreviationBoundary gives a dotted single letter.
func endsInDottedInitial(runes []rune) bool {
	n := len(runes)
	return n >= 2 && runes[n-1] == '.' && isNumberWordRune(runes[n-2]) && (n == 2 || !isNumberWordRune(runes[n-3]))
}

// wrappedAfterInitial reports whether the line starting at start follows a line
// break, not a paragraph break, after a line that ends in a dotted single
// letter. Such a break reads like a space between the letter and the line.
func wrappedAfterInitial(runes []rune, start int) bool {
	return start > 0 && runes[start-1] == '\n' && endsInDottedInitial(runes[:start-1])
}

// extractLineNumbers classifies the digit runs of one line. A candidate line
// is a reference line when it is made only of page and copyright references.
// wrappedInitial tells that the line follows a wrapped dotted single letter.
func (x *meaningSignals) extractLineNumbers(runes []rune, offset int, lexemes []numberLexeme, candidate, wrappedInitial bool) ([]numberLexeme, bool) {
	if !slices.ContainsFunc(runes, unicode.IsDigit) {
		for i, r := range runes {
			runes[i] = unicode.ToLower(r)
		}
		return lexemes, false
	}
	lexemes = lexNumberLine(runes, lexemes)
	g := numberGrammar{runes: runes, lexemes: lexemes, wrappedInitial: wrappedInitial}
	if candidate {
		var buffer [8]referenceSegment
		if segments, ok := parseReferenceLine(runes, lexemes, buffer[:0]); ok {
			first := 0
			for _, segment := range segments {
				for first < len(lexemes) && lexemes[first].start < segment.start {
					first++
				}
				end := first
				for end < len(lexemes) && lexemes[end].end <= segment.end {
					end++
				}
				x.addNumberToken(g, offset, first, end, segment.class)
				first = end
			}
			return lexemes, true
		}
	}
	for i := 0; i < len(lexemes); {
		if lexemes[i].kind != numberDigits {
			i++
			continue
		}
		class, end := g.classify(i)
		x.addNumberToken(g, offset, i, end, class)
		i = end
	}
	return lexemes, false
}

// lexNumberLine lowercases a line in place and splits it into lexemes.
func lexNumberLine(runes []rune, lexemes []numberLexeme) []numberLexeme {
	for i := 0; i < len(runes); {
		start := i
		r := runes[i]
		i++
		if r == ' ' {
			continue
		}
		kind := numberPunctuation
		runes[start] = unicode.ToLower(r)
		switch {
		case unicode.IsDigit(r):
			kind = numberDigits
			for i < len(runes) && unicode.IsDigit(runes[i]) {
				i++
			}
		case isNumberWordRune(r):
			kind = numberWord
			for i < len(runes) && isNumberWordRune(runes[i]) {
				i++
			}
			for j := start + 1; j < i; j++ {
				runes[j] = unicode.ToLower(runes[j])
			}
		}
		lexemes = append(lexemes, numberLexeme{start: start, end: i, kind: kind, upper: kind == numberWord && (unicode.IsUpper(r) || unicode.IsTitle(r))})
	}
	return lexemes
}

// addNumberToken records the digit runs of lexemes[from:end] as one token.
func (x *meaningSignals) addNumberToken(g numberGrammar, offset, from, end int, class numberClass) {
	token := numberToken{class: class}
	for i, l := range g.lexemes[from:end] {
		if l.kind != numberDigits {
			continue
		}
		if token.runs == nil {
			token.start = offset + l.start
			if !class.incidental() {
				token.sign = g.sign(from + i)
			}
		}
		run := string(g.runes[l.start:l.end])
		token.runs = append(token.runs, run)
		if x.numbers == nil {
			x.numbers = make(map[string]struct{})
		}
		x.numbers[run] = struct{}{}
		token.end = offset + l.end
	}
	x.tokens = append(x.tokens, token)
}

// sign returns '-' or '+' when a minus or plus sign is attached before the
// digits at, and 0 otherwise. The sign must start a word: it begins the line,
// follows a space after anything but digits, or follows attached opening
// punctuation, a quote or a currency symbol.
func (g numberGrammar) sign(at int) rune {
	s := at - 1
	var sign rune
	switch g.mark(s) {
	case '-', '\u2212':
		sign = '-'
	case '+':
		sign = '+'
	default:
		return 0
	}
	// A dash after a number reads as a range.
	if !g.attached(s, at) || g.is(s-1, numberDigits) {
		return 0
	}
	if !g.attached(s-1, s) {
		return sign
	}
	if r := g.mark(s - 1); unicode.In(r, unicode.Ps, unicode.Pi, unicode.Sc) || r == '"' || r == '\'' {
		return sign
	}
	return 0
}

func (g numberGrammar) is(at int, kind numberLexemeKind) bool {
	return at >= 0 && at < len(g.lexemes) && g.lexemes[at].kind == kind
}

func (g numberGrammar) text(at int) string {
	if at < 0 || at >= len(g.lexemes) {
		return ""
	}
	l := g.lexemes[at]
	return string(g.runes[l.start:l.end])
}

func (g numberGrammar) mark(at int) rune {
	if g.is(at, numberPunctuation) {
		return g.runes[g.lexemes[at].start]
	}
	return 0
}

func (g numberGrammar) attached(left, right int) bool {
	return left >= 0 && right < len(g.lexemes) && g.lexemes[left].end == g.lexemes[right].start
}

func (g numberGrammar) digits(at int) int {
	if !g.is(at, numberDigits) {
		return 0
	}
	return g.lexemes[at].end - g.lexemes[at].start
}

func isNumberRangeDash(r rune) bool {
	return r == '-' || r == '–'
}

// Numeric expressions join compact separator/digit pairs. Free expressions
// also join fractions with spaces around the slash.
func (g numberGrammar) expressionEnd(at int, separators string, spacedFraction bool) int {
	end := at + 1
	for g.is(end+1, numberDigits) && strings.ContainsRune(separators, g.mark(end)) &&
		(spacedFraction && g.mark(end) == '/' || g.attached(end-1, end) && g.attached(end, end+1)) {
		end += 2
	}
	return end
}

func (g numberGrammar) classify(at int) (class numberClass, next int) {
	const separators = ".,:/-–—"
	switch g.text(at - 1) {
	case "v", "version":
		if g.wordBoundary(at - 1) {
			return numberVersion, g.expressionEnd(at, separators, false)
		}
	}
	if end := g.pageEnd(at); end != at {
		return numberPage, end
	}
	if end := g.copyrightEnd(at); end != at {
		return numberCopyright, end
	}
	end := g.expressionEnd(at, separators, true)
	if g.quantity(at, end) {
		return numberQuantity, end
	}
	if g.date(at) {
		return numberDate, end
	}
	return numberValue, end
}

func (g numberGrammar) date(at int) bool {
	separator := g.mark(at + 1)
	if (separator == '-' || separator == '/' || separator == '.') && g.mark(at+3) == separator &&
		g.attached(at, at+1) && g.attached(at+1, at+2) && g.attached(at+2, at+3) && g.attached(at+3, at+4) {
		a, b, c := g.digits(at), g.digits(at+2), g.digits(at+4)
		return b >= 1 && b <= 2 && (a == 4 && c >= 1 && c <= 2 || a >= 1 && a <= 2 && c == 4)
	}
	if g.digits(at) <= 2 && g.digits(at+2) == 4 {
		return !g.attached(at, at+1) && !g.attached(at+1, at+2) && isNumberMonth(g.text(at+1))
	}
	return g.digits(at) == 4 && g.digits(at-2) >= 1 && g.digits(at-2) <= 2 &&
		!g.attached(at-2, at-1) && !g.attached(at-1, at) && isNumberMonth(g.text(at-1))
}

func isNumberMonth(word string) bool {
	switch word {
	case "january", "february", "march", "april", "may", "june", "july", "august", "september", "october", "november", "december":
		return true
	}
	return false
}

func (g numberGrammar) quantity(at, end int) bool {
	after := g.mark(end)
	if unicode.Is(unicode.Sc, g.mark(at-1)) || unicode.Is(unicode.Sc, after) ||
		strings.ContainsRune("°%‰‱", after) {
		return true
	}
	if g.is(end, numberWord) && g.attached(end-1, end) {
		return true
	}
	// Standalone unit symbols also take a space. Symbols that double as
	// words in reference phrases, such as "in", require attachment.
	switch g.text(end) {
	case "kg", "mg", "g", "km", "cm", "mm", "ml", "hz", "khz", "mhz", "ghz", "pa", "kpa", "mpa", "kwh", "mwh",
		"m", "s", "h", "l", "kw", "mw", "bar", "rpm", "ms", "ns", "μs":
		return true
	case "k", "v", "w", "n", "a", "t":
		return g.lexemes[end].upper
	case "usd", "eur", "gbp", "jpy", "cny", "krw":
		return true
	}
	return false
}

// A compact page expression is a dotted number, at most one attached range to
// a second dotted number, and at most one attached slash total.
func (g numberGrammar) pageExpressionEnd(at int) int {
	end := g.expressionEnd(at, ".", false)
	if isNumberRangeDash(g.mark(end)) && g.attached(end-1, end) && g.attached(end, end+1) && g.is(end+1, numberDigits) {
		end = g.expressionEnd(end+1, ".", false)
	}
	if g.mark(end) == '/' && g.attached(end-1, end) && g.attached(end, end+1) && g.is(end+1, numberDigits) {
		end += 2
	}
	return end
}

// A page span requires an explicit label followed by a compact numeric
// expression or an East Asian page ordinal with its required suffix.
func (g numberGrammar) pageEnd(at int) int {
	head := g.pageExpressionEnd(at)
	switch {
	case g.pagePrefix(at) >= 0 && g.referenceBoundary(head) && !g.quantity(at, head):
		return head
	case g.pageOrdinal(at, head):
		return head
	}
	return at
}

func (g numberGrammar) referenceBoundary(end int) bool {
	if end >= len(g.lexemes) || !g.attached(end-1, end) {
		return true
	}
	return g.is(end, numberPunctuation) && strings.ContainsRune(".,;:!?)]}»\"'”’。，、；：！？）】」』—", g.mark(end))
}

func (g numberGrammar) pageOrdinal(at, head int) bool {
	if !g.is(head, numberWord) || g.lexemes[head].start-g.lexemes[head-1].end > 1 {
		return false
	}
	after := g.text(head)
	if strings.HasPrefix(after, "ページ目") {
		return true
	}
	if !g.is(at-1, numberWord) || g.lexemes[at].start-g.lexemes[at-1].end > 1 {
		return false
	}
	before := g.text(at - 1)
	switch {
	case strings.HasSuffix(before, "第"):
		return strings.HasPrefix(after, "页") || strings.HasPrefix(after, "頁") || strings.HasPrefix(after, "ページ")
	case before == "제":
		return strings.HasPrefix(after, "쪽") || strings.HasPrefix(after, "페이지")
	}
	return false
}

func (g numberGrammar) pagePrefix(at int) int {
	label := at - 1
	for g.mark(label) == ':' || g.mark(label) == '#' {
		label--
	}
	switch {
	case g.mark(label) == '.' && g.attached(label-1, label):
		label--
		switch g.text(label) {
		case "p", "pp", "pg", "pág", "pag", "s":
			if g.abbreviationBoundary(label) {
				return label
			}
		}
	case g.is(label, numberWord):
		switch g.text(label) {
		case "page", "pages", "página", "páginas", "pagina", "pagine":
			if g.wordBoundary(label) {
				return label
			}
		}
	}
	return -1
}

// abbreviationBoundary reports whether an abbreviated label starts a word: it
// begins the text, follows a paragraph break, follows a line break or a space
// that does not end a dotted single letter, or follows attached opening
// punctuation.
func (g numberGrammar) abbreviationBoundary(label int) bool {
	before := label - 1
	if before < 0 {
		return !g.wrappedInitial
	}
	if g.attached(before, label) {
		r := g.mark(before)
		return r != 0 && unicode.In(r, unicode.Ps, unicode.Pi)
	}
	return g.mark(before) != '.' || !g.attached(before-1, before) || !g.is(before-1, numberWord) ||
		g.lexemes[before-1].end-g.lexemes[before-1].start != 1
}

func (g numberGrammar) wordBoundary(word int) bool {
	return !g.attached(word-1, word) || g.is(word-1, numberPunctuation)
}

func (g numberGrammar) copyrightEnd(at int) int {
	if g.digits(at) != 4 || !g.copyrightPrefix(at) || g.quantity(at, at+1) {
		return at
	}
	end := at + 1
	if isNumberRangeDash(g.mark(at+1)) && g.attached(at, at+1) && g.attached(at+1, at+2) &&
		(g.digits(at+2) == 4 || g.digits(at+2) == 2) {
		end = at + 3
	}
	if !g.referenceBoundary(end) {
		return at
	}
	return end
}

func (g numberGrammar) copyrightPrefix(at int) bool {
	label := at - 1
	for g.mark(label) == ':' || g.mark(label) == '#' {
		label--
	}
	if g.mark(label) == ')' && g.text(label-1) == "c" && g.mark(label-2) == '(' &&
		g.attached(label-2, label-1) && g.attached(label-1, label) {
		label -= 3
	}
	return g.mark(label) == '©' || g.text(label) == "copyright" && g.wordBoundary(label)
}
