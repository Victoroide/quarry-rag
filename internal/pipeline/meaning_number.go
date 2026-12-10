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
}

func isLineSeparator(r rune) bool { return r == '\n' || r == paragraphRune }

// Each stored excerpt line has its own lexical context. Normalize word case
// for alignment after recording the case of each word's initial rune.
func (x *meaningSignals) extractNumbers(_ bool) {
	var buffer [64]numberLexeme
	lexemes := buffer[:0]
	start := 0
	for i, r := range x.runes {
		if isLineSeparator(r) {
			lexemes = x.extractLineNumbers(x.runes[start:i], start, lexemes[:0])
			start = i + 1
		}
	}
	x.extractLineNumbers(x.runes[start:], start, lexemes[:0])
}

// extractLineNumbers classifies the digit runs of one line.
func (x *meaningSignals) extractLineNumbers(runes []rune, offset int, lexemes []numberLexeme) []numberLexeme {
	if !slices.ContainsFunc(runes, unicode.IsDigit) {
		for i, r := range runes {
			runes[i] = unicode.ToLower(r)
		}
		return lexemes
	}
	lexemes = lexNumberLine(runes, lexemes)
	g := numberGrammar{runes: runes, lexemes: lexemes}
	for i := 0; i < len(lexemes); {
		if lexemes[i].kind != numberDigits {
			i++
			continue
		}
		class, end := g.classify(i)
		x.addNumberToken(g, offset, i, end, class)
		i = end
	}
	return lexemes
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
		case unicode.IsLetter(r) || unicode.IsMark(r):
			kind = numberWord
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsMark(runes[i])) {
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
	for _, l := range g.lexemes[from:end] {
		if l.kind != numberDigits {
			continue
		}
		if token.runs == nil {
			token.start = offset + l.start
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
	case g.pagePrefix(at) >= 0 && g.referenceBoundary(head):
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
			if g.wordBoundary(label) {
				return label
			}
		}
	case g.is(label, numberWord):
		switch g.text(label) {
		case "page", "pages", "página", "páginas", "pagina", "pagine", "seite", "seiten":
			if g.wordBoundary(label) {
				return label
			}
		}
	}
	return -1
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
	return g.mark(label) == '©' || g.text(label) == "copyright" && g.wordBoundary(label) ||
		g.mark(label) == ')' && g.text(label-1) == "c" && g.mark(label-2) == '(' &&
			g.attached(label-2, label-1) && g.attached(label-1, label)
}
