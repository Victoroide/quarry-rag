package chunker

import (
	"strings"
	"unicode"
)

// mathForm tells what the text of a part of an equation is, from the simplest on.
// It decides whether the part needs parentheses beside "/", "^", "_" or "√", which
// replace the bar, the position or the roof that holds the part together on the page. The
// rules are those of the Word extractor, so both write an equation in the same way.
type mathForm uint8

const (
	mathEmpty    mathForm = iota
	mathOperator          // one sign or symbol
	mathTerm              // a number, a word or a group with its own delimiters
	mathSigned            // a term after a sign
	mathFunction          // a name, a space and its argument
	mathIndexed           // with a subscript, also a chemical formula
	mathPower             // also a root
	mathFraction
	mathRow // anything longer
)

// mathKind is what a character is in an equation.
type mathKind uint8

const (
	mathSymbol  mathKind = iota // any character that is none of the others
	mathIgnored                 // without a width
	mathSpace
	mathDigit
	mathLetter
	mathPrefix   // begins a word, as in Δx
	mathConstant // a number that no digit or letter continues, such as π
	mathRaised   // a superscript character
	mathUnit     // follows a number or begins a word, as in 5% and °C
	mathAccent   // belongs to the character before it
	mathStop     // a period or a comma
	mathSign
	mathOpen
	mathClose
	// Only as the last kind of a part.
	mathComma    // after a digit
	mathCallable // a finished structure that can name a function, such as f_1
	mathGroup    // any other finished term
)

func mathKindOf(r rune) mathKind {
	switch {
	case unicode.IsSpace(r), '\u2061' <= r && r <= '\u2064': // invisible operators
		return mathSpace
	case unicode.IsDigit(r):
		return mathDigit
	case strings.ContainsRune("¹²³", r), '\u2070' <= r && r <= '\u207F':
		return mathRaised
	case strings.ContainsRune("Δ∆∂∇", r):
		return mathPrefix
	case strings.ContainsRune("π\U0001D70B∞", r):
		return mathConstant
	case unicode.IsLetter(r), '\u2080' <= r && r <= '\u2089': // subscript digits, as in H₂O
		return mathLetter
	case unicode.Is(unicode.No, r):
		return mathConstant
	case unicode.IsMark(r), strings.ContainsRune("'’′″‴", r):
		return mathAccent
	case strings.ContainsRune("%‰°℃℉", r):
		return mathUnit
	case r == '.', r == ',':
		return mathStop
	case strings.ContainsRune("+-−±∓", r):
		return mathSign
	case strings.ContainsRune("([{⟨⌈⌊", r):
		return mathOpen
	case strings.ContainsRune(")]}⟩⌉⌋", r):
		return mathClose
	case unicode.Is(unicode.Cf, r):
		return mathIgnored
	}
	return mathSymbol
}

// mathPart is what the text of an argument, or of a finished structure, has been
// so far.
type mathPart struct {
	form     mathForm
	tail     mathForm // of its end alone, which a script after it would join
	last     mathKind
	sign     bool // the form is that of a sign
	spaced   bool // a space follows the last character
	named    bool // a name of several letters is last, which a space keeps apart from a word
	applied  bool // the argument of a function comes next
	comma    bool // a number has a comma, which also separates indexes
	operator bool // an operator stands outside of all brackets
	group    bool // has its own delimiters

	// brackets counts the open brackets typed as text. closed is the form after the
	// last one closes, if call, for a function name, only without an operator inside.
	brackets    int
	closed      mathForm
	call, inner bool

	// A chemical formula has only element symbols and counts, and oxygen, since
	// V_2C can also be a product.
	mixed, oxygen, symbol bool
}

func (part *mathPart) addText(text string) {
	for _, r := range text {
		switch kind := mathKindOf(r); kind {
		case mathIgnored:
		case mathSpace:
			part.spaced = part.form != mathEmpty
		default:
			part.addRune(r, kind)
		}
	}
}

func (part *mathPart) addRune(r rune, kind mathKind) {
	spaced := part.spaced || part.named && isMathWord(r)
	applied := part.applied
	call := applied && !part.named && kind == mathOpen
	part.spaced, part.named, part.applied = false, false, false
	part.addSymbol(r, spaced)
	part.tail = mathTerm
	if part.brackets > 0 {
		part.addBracketed(kind)
		return
	}
	if applied && part.isFunction() {
		if call { // f(x) is one term, sin (x) is not
			part.open(part.form, false)
			return
		}
		part.form = mathFunction
	}
	last := part.last
	if r == '!' && part.form == mathTerm && !spaced && last != mathStop && last != mathComma {
		// A factorial goes before "/", but not before "^" and "√".
		part.form, part.tail, part.last = mathPower, mathPower, mathGroup
		return
	}
	part.operator = part.operator || kind == mathSign || kind == mathSymbol
	counts := part.form == mathTerm || part.form == mathSigned
	if kind == mathUnit {
		if counts && last == mathDigit && !spaced {
			part.last = mathGroup
			return
		}
		kind = mathLetter
	}
	starts := kind == mathDigit || kind == mathLetter || kind == mathPrefix || kind == mathConstant
	part.last = kind
	switch {
	case part.form == mathRow:
	case part.form == mathFunction:
		if kind == mathOpen {
			part.open(mathFunction, false)
		} else if kind == mathSign && !applied || kind == mathSymbol || kind == mathClose {
			part.form = mathRow
		}
	case part.form == mathEmpty:
		part.sign = kind == mathSign
		switch {
		case starts:
			part.form = mathTerm
		case kind == mathRaised:
			part.form = mathPower
		case kind == mathOpen:
			part.open(mathTerm, false)
		default:
			part.form = mathOperator
		}
	case part.form == mathOperator && kind == mathAccent:
	case part.form == mathOperator && part.sign && starts:
		part.form = mathSigned
	case part.form == mathOperator && part.sign && kind == mathOpen:
		part.open(mathSigned, false)
	case part.form == mathOperator, spaced:
		part.form = mathRow
	case kind == mathAccent:
		part.last = last
	case kind == mathStop:
		switch {
		case last == mathDigit && r == ',':
			part.last = mathComma
		case r == '.' && (last == mathDigit || last == mathLetter):
			part.last = last
		}
	case last == mathComma && kind == mathDigit:
		part.comma = true
	case kind == mathOpen && part.isName(last):
		part.open(part.form, true)
	case kind == mathRaised && (part.form == mathTerm && last != mathStop && last != mathComma || last == mathRaised):
		part.form = mathPower
	case counts && last == mathDigit && kind == mathDigit:
	case counts && (last == mathLetter || last == mathPrefix) && (kind == mathDigit || kind == mathLetter):
		part.last = mathLetter
	default:
		part.form = mathRow
	}
	if kind == mathRaised {
		part.tail = mathPower
	}
}

// isName reports whether the part is a name, so that a group after it is an argument.
func (part *mathPart) isName(last mathKind) bool {
	return (last == mathLetter || last == mathCallable) &&
		(part.form == mathTerm || part.form == mathSigned || part.form == mathIndexed)
}

func (part *mathPart) open(closed mathForm, call bool) {
	part.form, part.closed, part.call = mathRow, closed, call
	part.brackets, part.inner = 1, false
}

func (part *mathPart) addBracketed(kind mathKind) {
	switch kind {
	case mathOpen:
		part.brackets++
	case mathClose:
		part.brackets--
	case mathSign, mathSymbol:
		part.inner = true
	}
	if part.brackets == 0 {
		part.last = mathGroup
		// a(b+c) can be a product, f(x) is one term.
		if !part.call || !part.inner {
			part.form = part.closed
		}
	}
}

// addSymbol follows whether the part is a chemical formula.
func (part *mathPart) addSymbol(r rune, spaced bool) {
	switch {
	case 'A' <= r && r <= 'Z':
		part.symbol, part.oxygen = true, part.oxygen || r == 'O'
	case 'a' <= r && r <= 'z' && part.symbol:
		part.symbol = false
	default:
		part.mixed = true
	}
	part.mixed = part.mixed || spaced
}

// addPiece adds a finished structure.
func (part *mathPart) addPiece(piece mathPart) {
	if piece.form == mathEmpty {
		return
	}
	spaced := part.spaced || part.named
	call := false
	if part.applied && part.isFunction() {
		if call = piece.group && !part.named; !call {
			part.form = mathFunction
		}
	}
	part.spaced, part.named, part.applied = false, false, false
	part.mixed = part.mixed || piece.mixed || spaced
	part.oxygen, part.symbol = part.oxygen || piece.oxygen, false
	part.tail = piece.tail
	if part.brackets > 0 {
		part.inner = part.inner || piece.operator && !piece.group
		return
	}
	last := part.last
	part.last = piece.last
	switch {
	case part.form == mathEmpty:
		part.form, part.sign, part.comma, part.operator = piece.form, piece.sign, piece.comma, piece.operator
		return
	case call, part.form == mathFunction && (!piece.operator || piece.group):
	case part.form == mathOperator && part.sign && piece.form == mathTerm:
		part.form = mathSigned
	case !spaced && piece.group && !piece.operator && part.isName(last):
	default:
		part.form = mathRow
	}
	part.operator = part.operator || piece.operator && !piece.group
}

// isFunction reports whether the text so far can be the name of an applied function.
func (part *mathPart) isFunction() bool {
	return part.brackets == 0 && !part.operator && (part.form == mathTerm || part.form == mathIndexed || part.form == mathPower)
}

// finished returns the part with the form that its whole text has.
func (part mathPart) finished() mathPart {
	if part.form == mathRow && !part.mixed && part.oxygen {
		part.form = mathIndexed
	}
	return part
}

// piece returns the only part with text of a structure that shows nothing itself.
func (part mathPart) piece() mathPart {
	part.spaced, part.named, part.applied, part.symbol, part.brackets = false, false, false, false, 0
	if part.last == mathLetter {
		part.last = mathCallable
	} else if part.last != mathCallable {
		part.last = mathGroup
	}
	return part
}

// made returns a finished structure.
func made(form, tail mathForm, operator bool) mathPart {
	return mathPart{form: form, tail: tail, last: mathGroup, operator: operator, mixed: true}
}

// isMathCount reports whether a subscript can count the atoms of an element.
func isMathCount(text string) bool {
	return text != "" && text != "1" && text[0] != '0' && strings.Trim(text, "0123456789") == ""
}

func isMathWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\u221E' }
