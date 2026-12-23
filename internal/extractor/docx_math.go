package extractor

import (
	"bytes"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// docxMathForm tells what the text of a part of an equation is, from the simplest on.
// It decides whether the part needs parentheses beside "/", "^", "_" or "√", which
// replace the bar, the position or the roof that holds the part together in Word.
type docxMathForm uint8

const (
	docxMathEmpty    docxMathForm = iota
	docxMathOperator              // One sign or symbol.
	docxMathTerm                  // A number, a word or a group with its own delimiters.
	docxMathSigned                // A term after a sign.
	docxMathFunction              // A name, a space and its argument.
	docxMathIndexed               // With a subscript, also a chemical formula.
	docxMathPower                 // Also a root.
	docxMathFraction
	docxMathRow // Anything longer.
)

// docxMathKind is what a character is in an equation.
type docxMathKind uint8

const (
	docxMathSymbol  docxMathKind = iota // Any character that is none of the others.
	docxMathIgnored                     // Without a width.
	docxMathSpace
	docxMathDigit
	docxMathLetter
	docxMathPrefix   // Begins a word, as in Δx.
	docxMathConstant // A number that no digit or letter continues, such as π.
	docxMathRaised   // A superscript character.
	docxMathUnit     // Follows a number or begins a word, as in 5% and °C.
	docxMathAccent   // Belongs to the character before it.
	docxMathStop     // A period or a comma.
	docxMathSign
	docxMathOpen
	docxMathClose
	// Only as the last kind of a part.
	docxMathComma // After a digit.
	docxMathName  // A finished structure that can name a function, such as f_1.
	docxMathGroup // Any other finished term.
)

func docxMathKindOf(r rune) docxMathKind {
	switch {
	case unicode.IsSpace(r), '\u2061' <= r && r <= '\u2064': // Invisible operators.
		return docxMathSpace
	case unicode.IsDigit(r):
		return docxMathDigit
	case strings.ContainsRune("¹²³", r), '\u2070' <= r && r <= '\u207F':
		return docxMathRaised
	case strings.ContainsRune("Δ∆∂∇", r):
		return docxMathPrefix
	case strings.ContainsRune("π\U0001D70B∞", r):
		return docxMathConstant
	case unicode.IsLetter(r), '\u2080' <= r && r <= '\u2089': // Subscript digits, as in H₂O.
		return docxMathLetter
	case unicode.Is(unicode.No, r):
		return docxMathConstant
	case unicode.IsMark(r), strings.ContainsRune("'’′″‴", r):
		return docxMathAccent
	case strings.ContainsRune("%‰°℃℉", r):
		return docxMathUnit
	case r == '.', r == ',':
		return docxMathStop
	case strings.ContainsRune("+-−±∓", r):
		return docxMathSign
	case strings.ContainsRune("([{⟨⌈⌊", r):
		return docxMathOpen
	case strings.ContainsRune(")]}⟩⌉⌋", r):
		return docxMathClose
	case unicode.Is(unicode.Cf, r):
		return docxMathIgnored
	}
	return docxMathSymbol
}

// docxMathPart is what the text of an argument, or of a finished structure, has been
// so far. start and end are its place in the paragraph.
type docxMathPart struct {
	start, end int
	form       docxMathForm
	tail       docxMathForm // Of its end alone, which a script after it would join.
	last       docxMathKind
	sign       bool // The form is that of a sign.
	spaced     bool // A space follows the last character.
	comma      bool // A number has a comma, which also separates indexes.
	operator   bool // An operator stands outside of all brackets.
	group      bool // Has its own delimiters.

	// brackets counts the open brackets typed as text. closed is the form after the
	// last one closes, if call, for a function name, only without an operator inside.
	brackets    int
	closed      docxMathForm
	call, inner bool

	// A chemical formula has only element symbols and counts, and oxygen, since
	// V_2C can also be a product.
	mixed, oxygen, symbol bool
}

func (part *docxMathPart) addText(text []byte) {
	for len(text) > 0 {
		r, size := utf8.DecodeRune(text)
		text = text[size:]
		switch kind := docxMathKindOf(r); kind {
		case docxMathIgnored:
		case docxMathSpace:
			part.spaced = part.form != docxMathEmpty
		default:
			part.addRune(r, kind)
		}
	}
}

func (part *docxMathPart) addRune(r rune, kind docxMathKind) {
	spaced := part.spaced
	part.spaced = false
	part.addSymbol(r, spaced)
	part.tail = docxMathTerm
	if part.brackets > 0 {
		part.addBracketed(kind)
		return
	}
	last := part.last
	if r == '!' && part.form == docxMathTerm && !spaced && last != docxMathStop && last != docxMathComma {
		// A factorial goes before "/", but not before "^" and "√".
		part.form, part.tail, part.last = docxMathPower, docxMathPower, docxMathGroup
		return
	}
	part.operator = part.operator || kind == docxMathSign || kind == docxMathSymbol
	counts := part.form == docxMathTerm || part.form == docxMathSigned
	if kind == docxMathUnit {
		if counts && last == docxMathDigit && !spaced {
			part.last = docxMathGroup
			return
		}
		kind = docxMathLetter
	}
	starts := kind == docxMathDigit || kind == docxMathLetter || kind == docxMathPrefix || kind == docxMathConstant
	part.last = kind
	switch {
	case part.form == docxMathRow:
	case part.form == docxMathEmpty:
		part.sign = kind == docxMathSign
		switch {
		case starts:
			part.form = docxMathTerm
		case kind == docxMathRaised:
			part.form = docxMathPower
		case kind == docxMathOpen:
			part.open(docxMathTerm, false)
		default:
			part.form = docxMathOperator
		}
	case part.form == docxMathOperator && kind == docxMathAccent:
	case part.form == docxMathOperator && part.sign && starts:
		part.form = docxMathSigned
	case part.form == docxMathOperator && part.sign && kind == docxMathOpen:
		part.open(docxMathSigned, false)
	case part.form == docxMathOperator, spaced:
		part.form = docxMathRow
	case kind == docxMathAccent:
		part.last = last
	case kind == docxMathStop:
		switch {
		case last == docxMathDigit && r == ',':
			part.last = docxMathComma
		case r == '.' && (last == docxMathDigit || last == docxMathLetter):
			part.last = last
		}
	case last == docxMathComma && kind == docxMathDigit:
		part.comma = true
	case kind == docxMathOpen && part.isName(last):
		part.open(part.form, true)
	case kind == docxMathRaised && (part.form == docxMathTerm && last != docxMathStop && last != docxMathComma || last == docxMathRaised):
		part.form = docxMathPower
	case counts && last == docxMathDigit && kind == docxMathDigit:
	case counts && (last == docxMathLetter || last == docxMathPrefix) && (kind == docxMathDigit || kind == docxMathLetter):
		part.last = docxMathLetter
	default:
		part.form = docxMathRow
	}
	if kind == docxMathRaised {
		part.tail = docxMathPower
	}
}

// isName reports whether the part is a name, so that a group after it is an argument.
func (part *docxMathPart) isName(last docxMathKind) bool {
	return (last == docxMathLetter || last == docxMathName) &&
		(part.form == docxMathTerm || part.form == docxMathSigned || part.form == docxMathIndexed)
}

func (part *docxMathPart) open(closed docxMathForm, call bool) {
	part.form, part.closed, part.call = docxMathRow, closed, call
	part.brackets, part.inner = 1, false
}

func (part *docxMathPart) addBracketed(kind docxMathKind) {
	switch kind {
	case docxMathOpen:
		part.brackets++
	case docxMathClose:
		part.brackets--
	case docxMathSign, docxMathSymbol:
		part.inner = true
	}
	if part.brackets == 0 {
		part.last = docxMathGroup
		// a(b+c) can be a product, f(x) is one term.
		if !part.call || !part.inner {
			part.form = part.closed
		}
	}
}

// addSymbol follows whether the part is a chemical formula.
func (part *docxMathPart) addSymbol(r rune, spaced bool) {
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
func (part *docxMathPart) addPiece(piece docxMathPart) {
	if piece.form == docxMathEmpty {
		return
	}
	spaced := part.spaced
	part.spaced = false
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
	case part.form == docxMathEmpty:
		part.form, part.sign, part.comma, part.operator = piece.form, piece.sign, piece.comma, piece.operator
		return
	case part.form == docxMathOperator && part.sign && piece.form == docxMathTerm:
		part.form = docxMathSigned
	case !spaced && piece.group && !piece.operator && part.isName(last):
	default:
		part.form = docxMathRow
	}
	part.operator = part.operator || piece.operator && !piece.group
}

// finished returns the part with the form that its whole text has.
func (part docxMathPart) finished(end int) docxMathPart {
	part.end = end
	if part.form == docxMathRow && !part.mixed && part.oxygen {
		part.form = docxMathIndexed
	}
	return part
}

// piece returns the only part with text of a structure that shows nothing itself.
func (part docxMathPart) piece() docxMathPart {
	part.spaced, part.symbol, part.brackets = false, false, 0
	if part.last == docxMathLetter {
		part.last = docxMathName
	} else if part.last != docxMathName {
		part.last = docxMathGroup
	}
	return part
}

// docxGap tells which text would continue the part before it, so that a space has to
// keep them apart. A wider gap includes the others.
type docxGap uint8

const (
	docxGapNone     docxGap = iota
	docxGapDigits           // A digit after a digit, as in 1 1/2.
	docxGapWords            // Also a letter or digit after a letter, as in x_i y.
	docxGapTerms            // Any letter, digit, bracket or structure that starts with a sign, as in 1/2 √3.
	docxGapLimit            // Also a sign, as in lim n→∞ -n.
	docxGapRadicand         // Any text, as in √_3 27.
)

// docxJoin is a place where text follows a part without a space. If the text gets
// parentheses, it needs one.
type docxJoin struct {
	at     int
	spaced bool
}

// isDOCXMathInvisible reports whether a character has no width in an equation.
func isDOCXMathInvisible(r rune) bool {
	return docxMathKindOf(r) == docxMathIgnored || '\u2061' <= r && r <= '\u2064'
}

// lastVisible is last without the invisible characters of equations.
func (paragraph *docxParagraph) lastVisible() rune {
	text := strings.TrimRightFunc(paragraph.text.String(), isDOCXMathInvisible)
	if text == "" {
		return paragraph.last()
	}
	if paragraph.enclosed >= len(text) {
		return ')'
	}
	last, _ := utf8.DecodeLastRuneInString(text)
	return last
}

func (paragraph *docxParagraph) widenGap(gap docxGap) {
	paragraph.gap = max(paragraph.gap, gap)
}

// separateText writes a space where next would otherwise continue the part before it.
// begins is true for the sign that a structure starts with, such as a root.
func (p *docxStoryParser) separateText(next []byte, begins bool) error {
	paragraph := &p.paragraphs[len(p.paragraphs)-1]
	gap := paragraph.openGap()
	if begins && gap < docxGapWords && (string(next) == "_" || string(next) == "^") {
		// Leading scripts would belong to any term before them.
		if last := paragraph.last(); unicode.IsLetter(last) || unicode.IsDigit(last) || last == docxMathRing || slices.Contains([]docxMathKind{docxMathClose, docxMathAccent, docxMathUnit}, docxMathKindOf(last)) {
			gap = docxGapWords
		}
	}
	if gap == docxGapNone {
		return nil
	}
	next = bytes.TrimLeftFunc(next, isDOCXMathInvisible)
	if len(next) == 0 {
		return nil // The gap waits for text that shows.
	}
	last := paragraph.last()
	if gap > docxGapDigits { // After an equation.
		last = paragraph.lastVisible()
	}
	paragraph.gap, paragraph.carry.gap = docxGapNone, docxGapNone
	first, _ := utf8.DecodeRune(next)
	if last == 0 || unicode.IsSpace(last) || unicode.IsSpace(first) {
		return nil
	}
	kind := docxMathKindOf(first)
	word := kind == docxMathDigit || kind == docxMathLetter || kind == docxMathPrefix || kind == docxMathConstant
	switch {
	case unicode.IsDigit(last) && unicode.IsDigit(first), gap == docxGapRadicand:
	case gap >= docxGapWords && unicode.IsLetter(last) && word:
	case gap >= docxGapTerms && (word || kind == docxMathOpen || kind == docxMathUnit):
	case begins && (gap >= docxGapTerms || gap >= docxGapWords && (first == '_' || first == '^')): // Leading scripts.
	case gap == docxGapLimit && kind == docxMathSign:
	case gap >= docxGapTerms:
		paragraph.joins = append(paragraph.joins, docxJoin{at: paragraph.text.Len()})
		return nil
	default:
		return nil
	}
	if err := p.text.addBytes(1); err != nil {
		return err
	}
	return paragraph.text.WriteByte(' ')
}

// docxMathHasScripts reports whether "_" and "^" precede the sub and sup arguments.
func docxMathHasScripts(structure string) bool {
	switch structure {
	case "sSup", "sSub", "sSubSup", "sPre", "nary":
		return true
	}
	return false
}

// openMathPart returns the innermost argument that the next text belongs to, or nil.
func (p *docxStoryParser) openMathPart() *docxMathPart {
	if p.mathPart == 0 {
		return nil
	}
	if frame := &p.math[p.mathPart-1]; frame.paragraph == len(p.paragraphs) {
		return &frame.part
	}
	return nil
}

// endMathPart hands an argument with text over to its structure. A script and a
// radicand always follow their mark, so they get their parentheses here.
func (p *docxStoryParser) endMathPart(name string, depth int) error {
	frame, structure := &p.math[depth-1], &p.math[depth-2]
	paragraph := &p.paragraphs[len(p.paragraphs)-1]
	part := frame.part.finished(paragraph.text.Len())
	parent := p.elements[depth-2].Local
	enclosed := false
	switch {
	case (name == "sub" || name == "sup") && docxMathHasScripts(parent):
		if name == "sup" {
			if accent := docxMathAccentOf(paragraph.text.String()[part.start:part.end]); accent != "" {
				structure.accent = accent
				paragraph.insertions = append(paragraph.insertions, docxDropMark.at(part.start-len("^")))
				return nil
			}
			structure.sup = true
			if err := p.text.addBytes(len("^")); err != nil {
				return err
			}
		} else {
			structure.sub = true
			structure.count = isDOCXMathCount(paragraph.text.String()[part.start:part.end])
		}
		if part.form > docxMathFunction || name == "sub" && part.comma {
			return p.encloseMath(part)
		}
		return nil
	case parent == "rad" && name == "deg":
		enclosed = part.form > docxMathFunction || part.comma
	case parent == "rad" && name == "e":
		enclosed = part.form > docxMathFunction
	case (parent == "acc" || parent == "bar") && name == "e":
		// The mark over the part is not written, but it holds the part together.
		enclosed = part.form == docxMathRow
	}
	if enclosed {
		if err := p.encloseMath(part); err != nil {
			return err
		}
		part = docxMathPart{form: docxMathTerm, tail: docxMathTerm, last: docxMathGroup, mixed: true}
	}
	if parent == "rad" {
		structure.degreeOpen = name == "deg"
	}
	if structure.degreeOpen {
		paragraph.widenGap(docxGapRadicand)
	}
	structure.parts++
	structure.operator = structure.operator || part.operator
	if name == "den" || name == "lim" || name == "e" && (parent == "func" || parent == "rad") {
		structure.rest = part
	} else {
		structure.lead = part
	}
	return nil
}

// docxMathRing is the sign that LaTeX writes for a degree, as in 90^\circ.
const docxMathRing = '\u2218'

// docxMathAccentOf returns the text of a superscript that is a degree sign or a ring or
// holds only primes, which stand high without "^", as in 90° and f′(x). Any other is empty.
func docxMathAccentOf(text string) string {
	text = strings.TrimFunc(text, func(r rune) bool { return unicode.IsSpace(r) || isDOCXMathInvisible(r) })
	if text == "°" || text == string(docxMathRing) || strings.Trim(text, "'’′″‴") == "" {
		return text
	}
	return ""
}

// isDOCXMathCount reports whether a subscript can count the atoms of an element.
func isDOCXMathCount(text string) bool {
	return text != "" && text != "1" && text[0] != '0' &&
		!strings.ContainsFunc(text, func(r rune) bool { return r < '0' || r > '9' })
}

// endMathStructure adds the parentheses that depend on more than one argument and
// tells the argument around the structure what the structure is.
func (p *docxStoryParser) endMathStructure(name string, frame *docxMathFrame) error {
	paragraph := &p.paragraphs[len(p.paragraphs)-1]
	lead, rest := frame.lead, frame.rest
	piece := lead.piece()
	if lead.form == docxMathEmpty {
		piece = rest.piece()
	}
	both := lead.form != docxMathEmpty && rest.form != docxMathEmpty
	made := func(form, tail docxMathForm, operator bool) docxMathPart {
		return docxMathPart{form: form, tail: tail, last: docxMathGroup, operator: operator, mixed: true}
	}
	switch name {
	case "f":
		if !both {
			break
		}
		piece = made(docxMathRow, docxMathFraction, true)
		if frame.noBar {
			paragraph.widenGap(docxGapTerms)
			break
		}
		piece.form = docxMathFraction
		// In sin x/2 the denominator would belong to the argument.
		if lead.form > docxMathPower || lead.form == docxMathFunction {
			if err := p.encloseMath(lead); err != nil {
				return err
			}
		}
		if rest.form > docxMathPower {
			if err := p.encloseMath(rest); err != nil {
				return err
			}
		}
		piece.start = lead.start
		paragraph.widenGap(docxGapTerms)
	case "sSup", "sSub", "sSubSup", "sPre":
		return p.endMathScripts(name, frame, piece)
	case "rad":
		if lead.form == docxMathEmpty && rest.form == docxMathEmpty {
			break
		}
		if frame.degreeOpen {
			paragraph.gap = docxGapNone // No radicand took the space.
		}
		piece = made(docxMathPower, docxMathPower, false)
		paragraph.widenGap(docxGapTerms)
	case "nary":
		piece = made(docxMathRow, max(lead.tail, docxMathTerm), true)
		if lead.form == docxMathEmpty {
			paragraph.widenGap(frame.scriptGap())
		}
	case "func":
		if !both {
			if lead.form != docxMathEmpty {
				paragraph.widenGap(docxGapWords)
			}
			break
		}
		piece = made(docxMathFunction, rest.tail, rest.operator)
		switch {
		case rest.form == docxMathFraction && lead.form <= docxMathPower:
			// sin x/2 would read as half of sin x. A limit names its variable first.
			piece.tail, piece.operator = docxMathTerm, false
			if err := p.encloseMath(rest); err != nil {
				return err
			}
		case rest.operator && rest.form >= docxMathFraction:
			piece.form = docxMathRow
		}
		paragraph.widenGap(docxGapTerms)
	case "d":
		begins, ends := docxMathCharacter(frame.beg, frame.begSet, '(') != 0, docxMathCharacter(frame.end, frame.endSet, ')') != 0
		switch {
		case begins && ends:
			piece = made(docxMathTerm, docxMathTerm, frame.operator)
			piece.group = true
		case ends:
			piece = made(docxMathRow, docxMathTerm, true)
		case begins || frame.parts > 1:
			piece = made(docxMathRow, lead.tail, true)
		}
	default:
		if (name == "limLow" || name == "limUpp") && rest.form != docxMathEmpty {
			paragraph.widenGap(docxGapLimit)
		}
		if frame.parts < 2 {
			break
		}
		piece = made(docxMathRow, max(lead.tail, rest.tail), true)
		if name == "m" || name == "mr" || name == "eqArr" {
			piece.tail = docxMathFraction // A script belongs to all cells.
		}
	}
	// Typed division, as in 6÷(1/2), would divide by the numerator alone.
	if piece.form == docxMathFraction && paragraph.divides(p.openMathPart(), piece.start) {
		if err := p.encloseMath(docxMathPart{start: piece.start, end: paragraph.text.Len()}); err != nil {
			return err
		}
		paragraph.widenGap(docxGapTerms)
	}
	p.addMathPiece(piece)
	return nil
}

// divides reports whether the text before start, in the argument part or in the whole
// paragraph, ends with a typed division sign.
func (paragraph *docxParagraph) divides(part *docxMathPart, start int) bool {
	begin := 0
	if part != nil {
		begin = part.start
	}
	before := strings.TrimRightFunc(paragraph.text.String()[min(begin, start):start], unicode.IsSpace)
	sign, _ := utf8.DecodeLastRuneInString(before)
	return strings.ContainsRune("÷/∕⁄", sign)
}

// endMathScripts puts a base in parentheses if the script would join only its end, as
// in (2/3)^2. A base like 2a stays, since Word shows no difference either.
func (p *docxStoryParser) endMathScripts(name string, frame *docxMathFrame, piece docxMathPart) error {
	base := frame.lead
	if name != "sPre" && ((frame.sup || frame.accent != "") && (base.tail == docxMathPower || base.tail == docxMathFraction) || frame.sub && base.tail == docxMathFraction) {
		if err := p.encloseMath(base); err != nil {
			return err
		}
		piece = docxMathPart{form: docxMathTerm, last: docxMathGroup, mixed: true}
	}
	if frame.accent != "" {
		piece.mixed = true
		if part := p.openMathPart(); part != nil && piece.form == docxMathEmpty {
			// It belongs to the text before it. A ring there is a degree sign, not an operator.
			part.addText([]byte(strings.ReplaceAll(frame.accent, string(docxMathRing), "°")))
		}
	}
	if !frame.sub && !frame.sup && name != "sPre" {
		p.addMathPiece(piece)
		return nil
	}
	if name != "sPre" {
		p.paragraphs[len(p.paragraphs)-1].widenGap(frame.scriptGap())
	}
	form := docxMathIndexed
	if frame.sup || name == "sPre" {
		form = docxMathPower
	}
	piece.tail = max(form, piece.tail)
	switch piece.form {
	case docxMathRow, docxMathFunction:
		piece.form = docxMathRow
	default:
		piece.form = max(form, piece.form)
	}
	piece.mixed = piece.mixed || frame.sup || !frame.count || name == "sPre"
	piece.group, piece.comma = false, false
	p.addMathPiece(piece)
	return nil
}

// shows reports whether an operator or delimiters write a character of their own.
func (frame *docxMathFrame) shows(name string) bool {
	if name == "nary" {
		return docxMathCharacter(frame.chr, frame.chrSet, '∫') != 0
	}
	return docxMathCharacter(frame.beg, frame.begSet, '(') != 0 || docxMathCharacter(frame.end, frame.endSet, ')') != 0
}

// scriptGap returns the gap after the scripts of a structure. A subscript that ends in
// a digit stays joined, as in H_2O.
func (frame *docxMathFrame) scriptGap() docxGap {
	switch {
	case frame.sup:
		return docxGapTerms
	case frame.sub:
		return docxGapWords
	}
	return docxGapNone
}

func (p *docxStoryParser) addMathPiece(piece docxMathPart) {
	if part := p.openMathPart(); part != nil {
		part.addPiece(piece)
	}
}

// encloseMath puts parentheses around a part of the open paragraph. They are written
// when the paragraph ends, so nested parts do not move the text again and again.
func (p *docxStoryParser) encloseMath(part docxMathPart) error {
	if err := p.text.addBytes(len("()")); err != nil {
		return err
	}
	paragraph := &p.paragraphs[len(p.paragraphs)-1]
	if last, _ := utf8.DecodeLastRuneInString(paragraph.text.String()[:part.end]); !unicode.IsSpace(last) {
		paragraph.enclosed = max(paragraph.enclosed, part.end)
		if part.end == paragraph.text.Len() {
			paragraph.gap = docxGapNone
		}
	}
	paragraph.insertions = append(paragraph.insertions, docxInsertOpen.at(part.start), docxInsertClose.at(part.end))
	i, joined := slices.BinarySearchFunc(paragraph.joins, part.start, func(join docxJoin, at int) int { return join.at - at })
	if !joined || paragraph.joins[i].spaced {
		return nil
	}
	paragraph.joins[i].spaced = true
	paragraph.insertions = append(paragraph.insertions, docxInsertSpace.at(part.start))
	return p.text.addBytes(1)
}

// docxInsertion is a character that an equation adds to the text or takes back, in the
// order of those at the same place.
type docxInsertion int

const (
	docxInsertClose docxInsertion = iota
	docxInsertSpace
	docxInsertOpen
	docxDropMark   // The "^" before a prime.
	docxInsertions // How many there are.
)

// at returns a number that sorts insertions by their place in the text.
func (insertion docxInsertion) at(offset int) int {
	return offset*int(docxInsertions) + int(insertion)
}

// writeInsertions writes the parentheses of the equations into the text. Spaces at the
// ends of a part stay outside.
func (paragraph *docxParagraph) writeInsertions() {
	if len(paragraph.insertions) == 0 {
		return
	}
	slices.Sort(paragraph.insertions)
	text := paragraph.text.String()
	enclosed := &strings.Builder{}
	enclosed.Grow(len(text) + len(paragraph.insertions))
	written, closed := 0, 0 // Ends of the text written, and of the last part closed.
	for _, insertion := range paragraph.insertions {
		at, kind := insertion/int(docxInsertions), docxInsertion(insertion%int(docxInsertions))
		switch kind {
		case docxInsertOpen:
			at = max(at, written)
			at += len(text[at:]) - len(strings.TrimLeftFunc(text[at:], unicode.IsSpace))
		case docxInsertClose:
			visible := len(strings.TrimRightFunc(text[closed:at], unicode.IsSpace))
			at, closed = max(closed+visible, written), at
			if visible == 0 {
				at = written // Beside the parenthesis before it.
			}
		}
		enclosed.WriteString(text[written:at])
		written = at
		if kind == docxDropMark {
			written++
			continue
		}
		enclosed.WriteByte(") ("[kind])
	}
	enclosed.WriteString(text[written:])
	paragraph.text, paragraph.insertions, paragraph.enclosed, paragraph.joins = enclosed, nil, 0, nil
}
