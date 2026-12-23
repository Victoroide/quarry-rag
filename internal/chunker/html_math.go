package chunker

import (
	"html"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// mathLeafNames are the MathML elements that hold text.
	mathLeafNames = `mi mn mo ms mtext annotation annotation-xml`
	// mathRowNames are those that show what they hold in one row.
	mathRowNames = `math maction menclose merror mpadded mphantom mrow msqrt mstyle mtd semantics`
	// mathPartNames are those that set each element in them in a place of its own.
	mathPartNames = `mfenced mfrac mlabeledtr mlongdiv mmultiscripts mover mroot msgroup mstack msub msubsup msup mtable mtr munder
munderover`
	// mathEmptyNames are those that hold nothing.
	mathEmptyNames = `maligngroup malignmark mprescripts mspace none`

	largeOperators = "\u220F\u2210\u2211\u222B\u222C\u222D\u222E\u222F\u2230\u22C0\u22C1\u22C2\u22C3\u2A00\u2A01\u2A02\u2A04\u2A06"
	mathAccents    = "^\u02C6~\u02DC\u00AF\u203E_\u02D9\u00A8\u02C7\u00B4`\u02D8\u2192" // left out, as in Word equations
)

var (
	mathLeaves  = nameSet(strings.Fields(mathLeafNames))
	mathParts   = nameSet(strings.Fields(mathPartNames))
	mathEmpties = nameSet(strings.Fields(mathEmptyNames))
	// What stands directly in one of these belongs to the row around it.
	mathThrough = nameSet(strings.Fields("math mrow mstyle mpadded merror menclose mtd msqrt mphantom " + mathLeafNames))
	mathNames   = nameSet(strings.Fields(mathLeafNames + " " + mathRowNames + " " + mathPartNames + " " + mathEmptyNames))
)

// mathGap tells where a space keeps two texts apart that would else read as one.
type mathGap uint8

const (
	gapDigits mathGap = 1 << iota // between two digits
	gapWords                      // between two letters or digits
	gapAfter                      // after a letter or digit
	gapBefore                     // before a letter, a digit, a unit such as % or an opening bracket
	gapLetter                     // between a letter and a letter or digit
	gapBegins                     // before the sign that a structure starts with
	gapSign                       // before a sign or a typed bar

	gapFunction = gapBefore | gapBegins           // after the argument of a function
	gapLimit    = gapBefore | gapBegins | gapSign // after the text over or under another one
)

// mathPiece is a text, or a gap if it has none, and the index of the next piece.
type mathPiece struct {
	text   string
	gap    mathGap
	begins bool // the text is the sign that a structure starts with
	next   int
}

// mathBegin is the sign that a structure starts with, such as a root.
type mathBegin string

// mathChain is a list of pieces, which joins another one in one step. Zero is empty.
type mathChain struct {
	first, last int
	part        mathPart
	large       bool   // only a large operator with its limits
	sign        string // prime or degree signs that belong to the text before them
}

// mathElement is an open element of an equation.
type mathElement struct {
	name    string
	marks   mathMarks
	into    int // index of the element whose row gets the text
	parts   int // elements in it so far
	row     mathChain
	held    [2]mathChain // the first two parts, or the base and what stands before it
	wide    bool         // the last text of the row is a name of several letters
	calls   bool         // the last part of the row can name a function, unlike lim n→∞
	divides bool         // the row ends with a typed division sign

	// The argument of an applied function is the next element, a number with the letter
	// after it, or all up to a closing bracket.
	awaits   mathArgument
	brackets int  // open ones in the argument
	argument bool // the element is one
	before   int  // last piece of the row before it
	noted    bool // the row shows the text of an annotation
	above    bool // the row has a superscript
	below    bool // the row has a subscript
	signed   bool // the row has a prime or degree sign, which needs no "^"
	counted  bool // which can count atoms
	leading  bool // the scripts come before the base
}

type mathArgument uint8

const (
	argumentNone mathArgument = iota
	argumentNext
	argumentNumber // only a number of it stands in the row
	argumentGroup  // it has a bracket that is not closed yet
)

// mathMarks are what the attributes of an element tell about the marks between its parts.
type mathMarks struct {
	noBar       bool // of a fraction
	open, close string
	separators  []rune
}

func readMathMarks(name, tag string) mathMarks {
	marks := mathMarks{open: "(", close: ")", separators: []rune(",")}
	if name != "mfrac" && name != "mfenced" {
		return marks
	}
	for attribute, text := range attributes(tag) {
		switch value := text.value(); attribute {
		case "linethickness":
			marks.noBar = strings.HasPrefix(value, "0") && !strings.ContainsAny(value, "123456789")
		case "open":
			marks.open = html.EscapeString(value)
		case "close":
			marks.close = html.EscapeString(value)
		case "separators":
			marks.separators = []rune(strings.Join(strings.Fields(value), ""))
		}
	}
	return marks
}

// separator returns what stands before the part at the index at.
func (m mathMarks) separator(at int) string {
	if len(m.separators) == 0 {
		return " "
	}
	return html.EscapeString(string(m.separators[min(at, len(m.separators))-1]))
}

// mathWriter writes equations as one line, with the marks and the parentheses that Word
// equations have after extraction.
type mathWriter struct {
	open    []mathElement
	pieces  []mathPiece // the first one is not used
	changed bool        // the equation holds more than a row
	invalid bool        // text stands where MathML has none
}

// joined returns the chains, texts and gaps one after another. With text it is never
// empty, because an empty part is left out.
func (w *mathWriter) joined(part mathPart, items ...any) mathChain {
	all := mathChain{part: part}
	for _, item := range items {
		next, ok := item.(mathChain)
		text := next.part.form != mathEmpty
		if !ok {
			var piece mathPiece
			switch item := item.(type) {
			case string:
				piece.text, text = item, item != ""
			case mathBegin:
				piece.text, piece.begins, text = string(item), true, item != ""
			case mathGap:
				piece.gap = item
			}
			w.pieces = append(w.pieces, piece)
			next.first, next.last = len(w.pieces)-1, len(w.pieces)-1
		}
		if text && all.part.form == mathEmpty {
			all.part = made(mathRow, mathTerm, true)
		}
		switch {
		case next.first == 0:
		case all.first == 0:
			all.first, all.last = next.first, next.last
		default:
			w.pieces[all.last].next, all.last = next.first, next.last
		}
	}
	return all
}

// enclosed returns c in parentheses.
func (w *mathWriter) enclosed(c mathChain) mathChain {
	return w.joined(made(mathTerm, mathTerm, false), "(", c, ")")
}

// within returns c, in parentheses if it is longer than form.
func (w *mathWriter) within(c mathChain, form mathForm) mathChain {
	if c.part.form <= form {
		return c
	}
	return w.enclosed(c)
}

func (w *mathWriter) start(name, tag string) {
	e := mathElement{name: name, marks: readMathMarks(name, tag), into: len(w.open)}
	if e.into > 0 && mathThrough[w.open[e.into-1].name] && mathThrough[name] && name != "msqrt" && name != "mphantom" && !isMathNote(name) {
		e.into = w.open[e.into-1].into
		if row := &w.open[e.into]; !mathLeaves[name] && row.awaits == argumentNext {
			e.argument, e.before, row.awaits = true, row.row.last, argumentNone
		}
	}
	w.open = append(w.open, e)
	w.changed = w.changed || mathParts[name] || name == "msqrt" || name == "mphantom" || name == "mspace" || isMathNote(name)
	if mathEmpties[name] {
		w.end()
	}
}

// isMathNote reports whether an element holds the equation in another notation.
func isMathNote(name string) bool { return strings.HasPrefix(name, "annotation") }

func (w *mathWriter) addText(text string) {
	text = strings.Trim(text, htmlSpace)
	if text == "" {
		return
	}
	e := &w.open[len(w.open)-1]
	if !mathLeaves[e.name] {
		w.invalid = true
		return
	}
	row := &w.open[e.into]
	part, shown := row.row.part, html.UnescapeString(text)
	if visible := strings.Map(withoutFormat, shown); visible != "" && visible != shown {
		shown, text = visible, html.EscapeString(visible)
	} else if visible == "" && !strings.ContainsAny(shown, "\u2061\u2062\u2063\u2064") {
		return
	} else if visible == "" {
		w.changed = true
		gap := gapDigits
		if strings.Contains(shown, "\u2061") { // a function is applied
			gap = gapWords
			if row.wide {
				gap = gapAfter
			}
			part.applied, row.awaits = true, argumentNext
		} else {
			part.addText(shown)
		}
		row.row = w.joined(part, row.row, gap)
		return
	}
	first, last := mathKindOf(firstRune(text)), mathKindOf(lastRune(text))
	number := last == mathDigit && first == mathDigit
	if row.awaits == argumentNumber && first != mathLetter && first != mathDigit {
		w.endArgument(row)
		part = row.row.part
	}
	row.wide = e.name == "mi" && utf8.RuneCountInString(shown) > 1 // such as sin
	alone, large := row.row.first == 0, utf8.RuneCountInString(shown) == 1 && strings.Contains(largeOperators, shown)
	text = strings.ReplaceAll(text, "<", "&lt;")
	if row.wide {
		part.spaced = part.spaced || isMathWord(w.lastOf(row.row))
		part.addText(shown)
		part.named = true
		row.row = w.joined(part, row.row, gapWords, text, gapWords)
	} else {
		part.addText(shown)
		row.row = w.joined(part, row.row, text)
	}
	row.row.large, row.calls = alone && large, true
	row.divides = strings.ContainsRune("\u00F7/\u2215\u2044", lastRune(strings.TrimRightFunc(shown, unicode.IsSpace)))
	switch {
	case row.awaits == argumentNone:
	case row.awaits == argumentGroup || first == mathOpen:
		row.awaits = argumentGroup
		if row.brackets += countMathBrackets(shown); row.brackets <= 0 {
			w.endArgument(row)
		}
	case row.awaits == argumentNext && first == mathSign && first == last:
	case number:
		row.awaits = argumentNumber
	default:
		w.endArgument(row)
	}
}

// withoutFormat removes the characters without a width, which the cleanup of the text
// removes too, so that they do not stand where a space decides about the next one.
func withoutFormat(r rune) rune {
	if unicode.Is(unicode.Cf, r) {
		return -1
	}
	return r
}

func countMathBrackets(text string) int {
	n := 0
	for _, r := range text {
		switch mathKindOf(r) {
		case mathOpen:
			n++
		case mathClose:
			n--
		}
	}
	return n
}

// endArgument ends the argument of a function in a row.
func (w *mathWriter) endArgument(row *mathElement) {
	row.awaits, row.brackets = argumentNone, 0
	large := row.row.large
	row.row = w.joined(row.row.part, row.row, gapFunction)
	row.row.large = large
}

// lastOf returns the last rune of c, or zero if a gap is last.
func (w *mathWriter) lastOf(c mathChain) rune {
	if text := w.pieces[c.last].text; text != "" {
		return lastRune(text)
	}
	return 0
}

// end closes the innermost element and adds what it shows to the one around it.
func (w *mathWriter) end() {
	at := len(w.open) - 1
	e := w.open[at]
	w.open = w.open[:at]
	if row := &w.open[min(e.into, max(at-1, 0))]; e.argument && row.row.last == e.before {
		row.awaits = argumentNext // it is empty
	} else if e.argument {
		w.endArgument(row)
	}
	if at == 0 || e.into != at {
		return
	}
	e.row.part = e.row.part.finished()
	shown := w.shown(&e)
	if around := &w.open[at-1]; mathThrough[around.name] {
		w.addToRow(&w.open[around.into], shown, isMathNote(e.name))
	} else {
		w.add(around, e.name, shown)
	}
}

// shown returns the text of an element.
func (w *mathWriter) shown(e *mathElement) mathChain {
	first, second := e.held[0], e.held[1]
	both := first.part.form != mathEmpty && second.part.form != mathEmpty // a phantom is only a gap
	switch e.name {
	case "mspace", "mphantom":
		return w.joined(mathPart{}, gapWords)
	case "msqrt":
		return w.root(mathChain{}, e.row)
	case "mroot":
		root := w.root(second, first)
		if e.row.first == 0 {
			return root
		}
		return w.joined(made(mathRow, mathTerm, true), root, e.row) // parts that a root does not have
	case "mfenced":
		return w.fenced(e)
	case "mfrac":
		switch {
		case !both:
			first.part = first.part.piece()
			if first.part.form == mathEmpty {
				first.part = second.part.piece()
			}
			return w.joined(first.part, gapAfter, first, second, gapDigits, e.row)
		case e.marks.noBar:
			return w.joined(made(mathRow, mathFraction, true), gapAfter, first, " ", second, gapDigits, e.row)
		}
		// In sin x/2 the denominator would belong to the argument.
		if first.part.form == mathFunction {
			first = w.enclosed(first)
		}
		return w.joined(made(mathFraction, mathFraction, true), gapAfter, w.within(first, mathPower), "/", w.within(second, mathPower), gapDigits|gapFunction, e.row)
	case "msub", "msup", "msubsup", "mmultiscripts":
		return w.scripts(e)
	case "munder", "mover", "munderover":
		if first.large {
			return w.scripts(e)
		}
		if e.row.first == 0 {
			first.part = first.part.piece()
			return first
		}
		return w.joined(made(mathRow, max(first.part.tail, e.row.part.tail), true), first, e.row, gapLimit)
	case "mtable", "mtr", "mlabeledtr", "mstack", "mlongdiv", "msgroup":
		if e.parts > 1 {
			e.row.part = made(mathRow, mathFraction, true) // a script belongs to all cells
		}
		return w.joined(e.row.part, gapDigits, e.row, gapWords)
	}
	return e.row
}

func (w *mathWriter) root(index, radicand mathChain) mathChain {
	if radicand.part.form == mathEmpty {
		return index
	}
	sign := w.joined(mathPart{}, mathBegin("√"))
	if index.part.form != mathEmpty {
		// 3√27 is also 3 times the root of 27. Brackets would read as a citation.
		sign = w.joined(mathPart{}, mathBegin("√"), "_", w.script(index, true), " ")
	}
	return w.joined(made(mathPower, mathPower, false), sign, w.within(radicand, mathFunction), gapDigits|gapFunction)
}

// fenced writes the brackets of an element. A side without a visible one leaves the
// form of the part open.
func (w *mathWriter) fenced(e *mathElement) mathChain {
	part := e.row.part
	begins, ends := strings.TrimSpace(e.marks.open) != "", strings.TrimSpace(e.marks.close) != ""
	switch {
	case begins && ends:
		operator := part.operator
		part = made(mathTerm, mathTerm, operator)
		part.group = true
	case ends:
		part = made(mathRow, mathTerm, true)
	case begins || e.parts > 1:
		part = made(mathRow, part.tail, true)
	default:
		return e.row
	}
	return w.joined(part, mathBegin(e.marks.open), e.row, e.marks.close)
}

// scripts puts the base before its scripts, in parentheses if a script would join only
// its end, as in (2/3)^2. A base like 2a stays, since the page shows no difference either.
func (w *mathWriter) scripts(e *mathElement) mathChain {
	base, before := e.held[0], e.held[1]
	if tail := base.part.tail; e.row.first != 0 && (tail == mathFraction || (e.above || e.signed) && tail == mathPower) {
		base = w.enclosed(base)
	}
	part := base.part.piece()
	if e.row.first == 0 && before.first == 0 {
		base.part = part
		return base
	}
	form, gap := mathIndexed, gapDigits|gapLetter
	switch {
	case e.above || before.first != 0:
		form = mathPower
	case e.signed && !e.below:
		form = mathOperator // f′ is a name like f, and 20° a term like 20
	}
	if e.above {
		gap |= gapFunction
	}
	part.tail = max(form, part.tail)
	if part.form = max(form, part.form); base.part.form == mathFunction {
		part.form = mathRow
	}
	part.mixed = part.mixed || e.above || !e.counted || before.first != 0
	part.group, part.comma = false, false
	if base.large {
		part, gap = made(mathRow, mathTerm, true), gap|gapWords|gapLimit // what is summed
	}
	all := w.joined(part, before, gapDigits, base, e.row, gap)
	all.large = base.large
	if e.signed && base.first == 0 && !e.above && !e.below {
		all.sign = strings.ReplaceAll(html.UnescapeString(w.raisedSign(e.row)), string(mathRing), "°")
	}
	return all
}

// add adds what an element shows to the element e around it, which sets its parts apart.
func (w *mathWriter) add(e *mathElement, name string, shown mathChain) {
	at := e.parts
	e.parts++
	empty := shown.part.form == mathEmpty
	if name == "mprescripts" && e.name == "mmultiscripts" {
		e.parts, e.leading = 1, true
		return
	}
	if empty && e.name != "mmultiscripts" {
		if at == 0 || at == 1 && (e.name == "mfrac" || e.name == "mroot") {
			e.held[at] = shown
		}
		return
	}
	switch e.name {
	case "maction":
		if at == 0 { // the others are shown after a click
			e.row = shown
		}
	case "semantics":
		if note := isMathNote(name); e.row.first == 0 || e.noted && !note {
			e.row, e.noted = shown, note
		} else if !note {
			w.addToRow(e, shown, false)
		}
	case "mfenced":
		if e.row.first != 0 {
			shown = w.joined(made(mathRow, shown.part.tail, true), e.row, e.marks.separator(at), shown)
		}
		e.row = shown
	case "mfrac", "mroot":
		if at < len(e.held) {
			e.held[at] = shown
		} else {
			e.row = w.joined(shown.part, e.row, " ", shown)
		}
	case "msub", "msup", "msubsup":
		w.addScript(e, shown, at, at == 1 && e.name != "msup")
	case "munder", "mover", "munderover":
		switch {
		case at == 0 || e.held[0].large:
			w.addScript(e, shown, at, at == 1 && e.name != "mover")
		case shown.part.form != mathOperator:
			e.row = w.joined(shown.part, e.row, " ", shown)
		default:
			// The mark over the part can be left out, but it holds the part together.
			e.held[0] = w.within(e.held[0], mathFraction)
			if !w.isAccent(shown) {
				e.held[0] = w.joined(e.held[0].part, e.held[0], shown)
			}
		}
	case "mmultiscripts":
		switch {
		case at == 0 && !e.leading:
			e.held[0] = shown
		case empty:
		case e.leading:
			outer := *e
			e.row = e.held[1]
			w.addScript(e, shown, at, at%2 == 1)
			e.held[1], e.row, e.above, e.below, e.counted = e.row, outer.row, outer.above, outer.below, outer.counted
		default:
			w.addScript(e, shown, at, at%2 == 1)
		}
	case "mtable":
		w.separate(e, shown, "; ")
	default:
		w.separate(e, shown, " ")
	}
}

func (w *mathWriter) separate(e *mathElement, shown mathChain, separator string) {
	if e.row.first == 0 {
		e.row, e.parts = shown, 1
		return
	}
	e.row = w.joined(shown.part, e.row, separator, shown)
}

// script returns a script, in parentheses if it is longer than one term.
func (w *mathWriter) script(c mathChain, below bool) mathChain {
	if below && c.part.comma {
		return w.enclosed(c)
	}
	return w.within(c, mathFunction)
}

// addScript adds the part at the index at to an element with scripts.
func (w *mathWriter) addScript(e *mathElement, shown mathChain, at int, below bool) {
	if at == 0 {
		e.held[0] = shown
		return
	}
	mark, sign := "^", w.raisedSign(shown)
	switch {
	case below:
		mark = "_"
		e.below, e.counted = true, !e.below && isMathCount(w.shortText(shown))
	case !e.above && sign != "":
		if e.leading && e.row.first == 0 {
			e.row = w.joined(shown.part, mathBegin(sign))
			return
		}
		mark, e.signed = "", e.signed || !e.leading
	default:
		e.above = true
	}
	shown = w.script(shown, below)
	if e.leading && e.row.first == 0 {
		e.row = w.joined(shown.part, mathBegin(mark), shown)
		return
	}
	e.row = w.joined(shown.part, e.row, mark, shown)
}

// addToRow adds a finished structure to a row.
func (w *mathWriter) addToRow(e *mathElement, shown mathChain, note bool) {
	part := e.row.part
	switch {
	case note:
		return
	case shown.part.form == mathEmpty && shown.first == 0:
		return
	case shown.part.form == mathEmpty:
		part.spaced = part.spaced || part.form != mathEmpty
		e.row = w.joined(part, e.row, shown)
		return
	case part.applied && e.calls && shown.part.form == mathFraction:
		shown = w.enclosed(shown) // sin x/2 would read as half of sin x
	case e.divides && shown.part.form == mathFraction:
		// 6÷1/2 would divide by the numerator alone.
		shown = w.joined(made(mathTerm, mathTerm, false), w.enclosed(shown), gapDigits|gapBefore)
	}
	if e.awaits == argumentNumber {
		w.endArgument(e)
	}
	first := e.row.first == 0
	if shown.sign != "" {
		part.addText(shown.sign)
	} else {
		part.addPiece(shown.part)
	}
	e.wide, e.calls = false, shown.part.form <= mathPower
	e.row = w.joined(part, e.row, shown)
	e.row.large = first && shown.large
	e.divides = false
	if e.awaits == argumentNext {
		w.endArgument(e)
	}
}

// shortText returns the text of a chain of one piece, or "" if it is longer than one
// symbol can be. Such a text is not decoded, because every element around it asks again.
func (w *mathWriter) shortText(c mathChain) string {
	if text := w.pieces[c.first].text; c.first == c.last && len(text) <= longestEntity {
		return html.UnescapeString(text)
	}
	return ""
}

// mathRing is the sign that LaTeX writes for a degree, as in 90^\circ. As text between
// two terms it is an operator.
const mathRing = '\u2218'

// raisedSign returns the text of a superscript that holds only prime signs, a degree sign
// or a ring, which mean the same without "^", or else "". Longer texts are not read, since
// every script around this one asks again.
func (w *mathWriter) raisedSign(c mathChain) string {
	text, at := w.pieces[c.first].text, c.first
	for n := 0; at != c.last; n++ {
		if n == longestEntity || len(text) > longestEntity {
			return ""
		}
		at = w.pieces[at].next
		text += w.pieces[at].text
	}
	if len(text) > longestEntity {
		return ""
	}
	if signs := html.UnescapeString(text); signs == "°" || signs == string(mathRing) || strings.Trim(signs, "'\u2019\u2032\u2033\u2034") == "" {
		return text
	}
	return ""
}

func (w *mathWriter) isAccent(c mathChain) bool {
	text := w.shortText(c)
	return utf8.RuneCountInString(text) == 1 && strings.Contains(mathAccents, text)
}

// write returns the equation and the gap that is open at its end. last is the rune
// before it.
func (w *mathWriter) write(last rune) (string, mathGap) {
	for len(w.open) > 1 {
		w.end()
	}
	var b strings.Builder
	gap := mathGap(0)
	for i := w.open[0].row.first; i != 0; i = w.pieces[i].next {
		piece := w.pieces[i]
		if piece.text == "" {
			gap |= piece.gap
			continue
		}
		b.WriteString(gap.space(last, firstRune(piece.text), piece.begins) + piece.text)
		last, gap = lastRune(piece.text), 0
	}
	return b.String(), gap
}

// space returns what stands between two runes. begins tells that the first one is the
// sign that a structure starts with.
func (gap mathGap) space(last, first rune, begins bool) string {
	digits := unicode.IsDigit(last) && unicode.IsDigit(first)
	kind := mathKindOf(first)
	switch {
	case begins && (first == '_' || first == '^' || first == mathRing || kind == mathAccent || kind == mathUnit):
		// Leading scripts would belong to any term before them.
		if isMathWord(last) || last == mathRing || slices.Contains([]mathKind{mathClose, mathAccent, mathUnit}, mathKindOf(last)) {
			return " "
		}
	case gap&gapBegins != 0 && (begins || strings.ContainsRune(largeOperators, first)),
		gap&gapSign != 0 && (kind == mathSign || first == '|'):
		return " "
	}
	switch {
	case gap&gapDigits != 0 && digits,
		gap&gapWords != 0 && isMathWord(last) && isMathWord(first),
		gap&gapAfter != 0 && isMathWord(last) && !unicode.IsSpace(first),
		gap&gapBefore != 0 && (isMathWord(first) || kind == mathOpen || kind == mathUnit),
		gap&gapLetter != 0 && unicode.IsLetter(last) && isMathWord(first):
		return " "
	}
	return ""
}

// mathName returns the name of a MathML element without the prefix that XML can have.
func mathName(name string) string {
	if prefix, local, ok := strings.Cut(name, ":"); ok && (prefix == "m" || prefix == "mml") {
		return local
	}
	return name
}

// writeEquations replaces each MathML equation that holds more than a row of symbols by
// its text in one line. An equation without an end ends before the next HTML element.
func writeEquations(s string, markup func(tag string) bool) string {
	var (
		b       strings.Builder
		w       *mathWriter
		written int         // end of what b holds
		begin   int         // of the open equation
		before  = rune(' ') // before the open equation
		last    = 0         // end of the last tag
		tail    = rune(' ') // last rune of the text so far
		gap     mathGap     // after the last equation
		closed  []bool      // for text that is not a page, whether each equation has an end
	)
	if markup != nil {
		closed = closedEquations(s, markup)
	}
	finish := func(end int) {
		if w.changed && !w.invalid {
			text, after := w.write(before)
			b.WriteString(s[written:begin] + text)
			written, gap = end, after
			if text != "" {
				tail = lastRune(text)
			}
		}
		w = nil
	}
	addText := func(start, end int) {
		text := s[start:end]
		if w != nil {
			w.addText(text)
		}
		shown := strings.Map(withoutFormat, html.UnescapeString(text[:min(len(text), longestEntity)]))
		if shown == "" {
			return
		}
		if w == nil {
			first, _ := utf8.DecodeRuneInString(shown)
			if space := gap.space(tail, first, false); space != "" {
				b.WriteString(s[written:start] + space)
				written = start
			}
			gap = 0
		}
		tail = lastRune(text)
	}
	for loc := range elements(s, markup == nil) {
		tag := s[loc[0]:loc[1]]
		if markup != nil && !markup(tag) {
			continue
		}
		addText(last, loc[0])
		last = loc[1]
		name, closing := tagName(tag)
		name = mathName(name)
		if w != nil && !mathNames[name] {
			inLeaf := mathLeaves[w.open[len(w.open)-1].name]
			if inLeaf && !endsEquation(name) {
				continue
			}
			finish(loc[0])
		}
		if name == "math" && !closing && !strings.HasSuffix(tag, "/>") {
			if w != nil {
				finish(loc[0])
			}
			valid := true
			if markup != nil {
				valid, closed = closed[0], closed[1:]
			}
			if valid {
				w, begin, before = &mathWriter{pieces: make([]mathPiece, 1, 16)}, loc[0], tail
				w.start(name, tag)
			}
			continue
		}
		if w == nil {
			continue
		}
		switch {
		case closing && name == "math":
			finish(loc[1])
		case closing:
			w.endNamed(name)
		default:
			w.start(name, tag)
			if strings.HasSuffix(tag, "/>") && !mathEmpties[name] {
				w.end()
			}
		}
	}
	addText(last, len(s))
	if w != nil {
		finish(len(s))
	}
	if written == 0 {
		return s
	}
	b.WriteString(s[written:])
	return b.String()
}

// endNamed closes the innermost element if it has the name, or the elements in one near
// it. Any other end tag is an error that changes nothing.
func (w *mathWriter) endNamed(name string) {
	const near = 8
	names := w.open[max(1, len(w.open)-near):]
	at := -1
	for i := range names {
		if names[i].name == name {
			at = i
		}
	}
	if at < 0 {
		return
	}
	for range len(names) - at {
		w.end()
	}
}

// endsEquation reports whether an element cannot stand in the text of an equation.
func endsEquation(name string) bool {
	return htmlImpliedEnds[name].names != nil || htmlTableParts[name] || slices.Contains([]string{"br", "body", "html"}, name)
}

// closedEquations returns for each start of an equation whether its end follows before
// the next one.
func closedEquations(s string, markup func(tag string) bool) []bool {
	var closed []bool
	for loc := range elements(s, false) {
		tag := s[loc[0]:loc[1]]
		if !markup(tag) || strings.HasSuffix(tag, "/>") {
			continue
		}
		if name, closing := tagName(tag); mathName(name) == "math" {
			if !closing {
				closed = append(closed, false)
			} else if len(closed) > 0 {
				closed[len(closed)-1] = true
			}
		}
	}
	return closed
}
