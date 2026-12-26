package pipeline

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/textutil"
)

// wordKind says what a word does in a number that is written in words.
type wordKind uint8

const (
	wordUnit     wordKind = iota + 1 // one to nine
	wordTeen                         // a number to which no unit is added, also veintiuno and cien
	wordTens                         // twenty to ninety
	wordHundreds                     // ciento, doscientos
	wordHundred                      // multiplies the number before it by a hundred
	wordScale                        // multiplies by a power of ten from a thousand on
	wordZero
	wordArticle // the a of a hundred
	wordAnd
	wordPoint
	wordHalf
	wordOrdinal // ends an ordinal such as twenty-first
	wordPart    // a fraction or a collective word, which changes the value of the number before it
	wordPer     // the por of dos por mil
	wordMonth
	wordEvidence // shows the language of the text
)

type wordLanguage uint8

const (
	wordEnglish wordLanguage = iota + 1
	wordSpanish
	wordOther // only shows that a text is in neither of them
)

// cardinalWord is a word that a number or a date can contain. The value of a scale
// is its number of zeros. A shared word means something else in another language,
// such as once, so it needs a text in its own language.
type cardinalWord struct {
	kind     wordKind
	language wordLanguage
	value    uint64
	shared   bool
}

// maxNumberWordBytes is above the length of every known word.
const maxNumberWordBytes = 16

var numberVocabulary = func() map[string]cardinalWord {
	words := make(map[string]cardinalWord)
	add := func(language wordLanguage, kind wordKind, first, step uint64, list string) {
		for i, word := range strings.Fields(list) {
			words[strings.Map(plainVowel, word)] = cardinalWord{kind: kind, language: language, value: first + uint64(i)*step}
		}
	}
	add(wordEnglish, wordUnit, 1, 1, "one two three four five six seven eight nine")
	add(wordEnglish, wordTeen, 10, 1, "ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen")
	add(wordEnglish, wordTens, 20, 10, "twenty thirty forty fifty sixty seventy eighty ninety")
	add(wordEnglish, wordHundred, 2, 0, "hundred hundreds")
	add(wordEnglish, wordScale, 3, 3, "thousand million billion trillion")
	add(wordEnglish, wordScale, 3, 3, "thousands millions billions trillions")
	add(wordEnglish, wordZero, 0, 0, "zero")
	add(wordEnglish, wordArticle, 1, 0, "a")
	add(wordEnglish, wordAnd, 0, 0, "and")
	add(wordEnglish, wordPoint, 0, 0, "point")
	add(wordEnglish, wordHalf, 0, 0, "half")
	add(wordEnglish, wordOrdinal, 0, 0, "first second third fourth fifth sixth seventh eighth ninth tenth eleventh twelfth thirteenth fourteenth fifteenth sixteenth seventeenth eighteenth nineteenth twentieth thirtieth fortieth fiftieth sixtieth seventieth eightieth ninetieth hundredth thousandth millionth billionth")
	add(wordEnglish, wordPart, 0, 0, "halves thirds quarter quarters fourths fifths sixths sevenths eighths ninths tenths hundredths thousandths millionths dozen dozens quadrillion")
	add(wordEnglish, wordEvidence, 0, 0, "the with from are this that for not must shall which of is be")

	add(wordSpanish, wordUnit, 1, 1, "uno dos tres cuatro cinco seis siete ocho nueve")
	add(wordSpanish, wordUnit, 1, 0, "un una")
	add(wordSpanish, wordTeen, 10, 1, "diez once doce trece catorce quince dieciséis diecisiete dieciocho diecinueve")
	add(wordSpanish, wordTeen, 21, 1, "veintiuno veintidós veintitrés veinticuatro veinticinco veintiséis veintisiete veintiocho veintinueve")
	add(wordSpanish, wordTeen, 21, 0, "veintiún veintiuna")
	add(wordSpanish, wordTeen, 100, 0, "cien")
	add(wordSpanish, wordTens, 20, 10, "veinte treinta cuarenta cincuenta sesenta setenta ochenta noventa")
	add(wordSpanish, wordHundreds, 100, 100, "ciento doscientos trescientos cuatrocientos quinientos seiscientos setecientos ochocientos novecientos")
	add(wordSpanish, wordHundreds, 200, 100, "doscientas trescientas cuatrocientas quinientas seiscientas setecientas ochocientas novecientas")
	add(wordSpanish, wordScale, 3, 3, "mil millón")
	add(wordSpanish, wordScale, 6, 6, "millones billones")
	add(wordSpanish, wordScale, 12, 0, "billón")
	add(wordSpanish, wordZero, 0, 0, "cero")
	add(wordSpanish, wordAnd, 0, 0, "y")
	add(wordSpanish, wordPoint, 0, 0, "coma punto")
	add(wordSpanish, wordHalf, 0, 0, "medio media")
	add(wordSpanish, wordPart, 0, 0, "tercio tercios cuarto cuartos cuartas quintos quintas sextos sextas séptimos séptimas octavos octavas novenos novenas décimos décimas centésimas milésimas docenas decenas centenas centenares millares trillón trillones")
	add(wordSpanish, wordPer, 0, 0, "por")
	add(wordSpanish, wordEvidence, 0, 0, "el los las del con al hasta la en es su sus lo son años")
	// Portuguese, French and Dutch, where dos and ten are no numbers.
	add(wordOther, wordEvidence, 0, 0, "da em ao não uma os na das et du des est une dans pour het een van")
	for _, word := range []string{"ten", "dos", "once", "doce", "quince", "mil"} {
		shared := words[word]
		shared.shared = true
		words[word] = shared
	}
	for word, month := range textutil.MonthNames {
		words[word] = cardinalWord{kind: wordMonth, value: uint64(month)}
	}
	return words
}()

// wordToken is a word of a normalized text. Its kind is 0 when it is not known.
type wordToken struct {
	cardinalWord
	start, end int
}

// readWord finds the first word from i on. Accents and case do not count.
func readWord(s string, i int) (wordToken, bool) {
	var buffer [maxNumberWordBytes + utf8.UTFMax]byte
	key, start := buffer[:0], -1
	for i < len(s) {
		c, size := rune(s[i]), 1
		letter := 'a' <= c|0x20 && c|0x20 <= 'z'
		if letter {
			c |= 0x20
		} else if c >= utf8.RuneSelf {
			c, size = utf8.DecodeRuneInString(s[i:])
			if unicode.IsMark(c) {
				i += size
				continue
			}
			letter = unicode.IsLetter(c)
			c = plainVowel(c)
		}
		if letter {
			if start < 0 {
				start = i
			}
			if len(key) < maxNumberWordBytes {
				key = utf8.AppendRune(key, c)
			}
		} else if start >= 0 {
			break
		}
		i += size
	}
	if start < 0 {
		return wordToken{start: len(s), end: len(s)}, false
	}
	token := wordToken{start: start, end: i}
	if len(key) < maxNumberWordBytes {
		token.cardinalWord = numberVocabulary[string(key)]
	}
	return token, true
}

func plainVowel(r rune) rune {
	switch r {
	case 'á', 'Á':
		return 'a'
	case 'é', 'É':
		return 'e'
	case 'í', 'Í':
		return 'i'
	case 'ó', 'Ó':
		return 'o'
	case 'ú', 'Ú':
		return 'u'
	}
	return r
}

// wordGap returns the start of what follows i after one hyphen or after spaces
// with at most one line end, which do not divide a number.
func wordGap(s string, i int) int {
	at := i
	if at < len(s) && s[at] == '-' {
		at++
		if at < len(s) && s[at] != '\n' {
			return at
		}
	}
	lines := 0
	for at < len(s) && (s[at] == ' ' || s[at] == '\t' || s[at] == '\r' || s[at] == '\n') {
		if s[at] == '\n' {
			lines++
		}
		at++
	}
	if at == i || lines > 1 {
		return len(s)
	}
	return at
}

// wordAfter returns the word that follows i in the same number, or a token
// without kind. It does not search for a word behind other characters.
func wordAfter(s string, i int) wordToken {
	at := wordGap(s, i)
	if r, _ := utf8.DecodeRuneInString(s[at:]); unicode.IsLetter(r) {
		word, _ := readWord(s, at)
		return word
	}
	return wordToken{start: i, end: i}
}

// next returns the word that follows in the same number, or a token without kind.
func (t wordToken) next(s string) wordToken {
	if next := wordAfter(s, t.end); next.language == t.language {
		return next
	}
	return wordToken{start: t.end, end: t.end}
}

func (t wordToken) multiplies() bool { return t.kind == wordHundred || t.kind == wordScale }

// digitFollows reports whether digits continue the number that ends at i. The
// cents of two thousand 00/100 do not.
func digitFollows(s string, i int) bool {
	at := wordGap(s, i)
	end := digitsEnd(s, at)
	return end > at && !strings.HasPrefix(s[end:], "/")
}

// readBelowHundred reads seven, twelve, twenty-five or treinta y cinco, and cien.
func readBelowHundred(s string, t wordToken) (value uint64, last wordToken, ok bool) {
	switch t.kind {
	case wordUnit, wordTeen:
		return t.value, t, true
	case wordTens:
		unit := t.next(s)
		if t.language == wordSpanish && unit.kind == wordAnd {
			unit = unit.next(s)
		}
		if unit.kind == wordUnit {
			return t.value + unit.value, unit, true
		}
		return t.value, t, true
	}
	return 0, t, false
}

// readGroup reads the number before a scale word: two hundred and five, nineteen
// hundred or doscientos cinco. A scale word without a number counts as one.
func readGroup(s string, t wordToken) (value uint64, last wordToken, ok bool) {
	next := t
	switch t.kind {
	case wordHundreds:
		value, last = t.value, t
		if rest, end, found := readBelowHundred(s, t.next(s)); found {
			return value + rest, end, true
		}
		return value, last, value > 100 // ciento needs a number after it
	case wordArticle:
		if next = t.next(s); !next.multiplies() {
			return 0, t, false
		}
		value, last = 1, t
	case wordHundred:
		value = 1
	default:
		if value, last, ok = readBelowHundred(s, t); !ok {
			return 0, t, false
		}
		next = last.next(s)
	}
	if next.kind != wordHundred {
		return value, last, true
	}
	value, last = value*100, next
	if next = last.next(s); next.kind == wordAnd {
		next = next.next(s)
	}
	if rest, end, ok := readBelowHundred(s, next); ok && end.next(s).kind != wordHundred {
		return value + rest, end, true
	}
	return value, last, true
}

// readCardinal reads a whole number. Each scale must be below the one before it,
// so that one thousand and two thousand are two numbers.
func readCardinal(s string, t wordToken) (total uint64, last wordToken, ok bool) {
	var part uint64 // thousands that a scale from a million on can still multiply
	limit := uint64(18)
	for {
		group, end, found := readGroup(s, t)
		scale := end.next(s)
		if !found {
			if t.kind != wordScale {
				return total + part, last, ok
			}
			group, scale = 1, t // mil
		}
		large := scale.kind == wordScale && scale.value > 3
		switch {
		case scale.kind == wordHundred, large && scale.value >= limit, part > 0 && (group >= 1000 || scale.kind == wordScale && !large):
			return total + part, last, ok
		case scale.kind != wordScale:
			return total + part + group, end, true
		case large:
			part += group
		default:
			part, last, ok = group*1000, scale, true
			scale = scale.next(s)
			large = scale.kind == wordScale && scale.value > 3 && scale.value < limit
		}
		if large {
			for range scale.value {
				part *= 10
			}
			total, part, limit, last, ok = total+part, 0, scale.value, scale, true
		}
		t = afterScale(s, last)
	}
}

// afterScale returns the word that can continue a number after a scale word:
// one thousand and five, or one thousand, two hundred.
func afterScale(s string, scale wordToken) wordToken {
	next := scale.next(s)
	if next.kind == wordAnd && scale.language == wordEnglish {
		return next.next(s)
	}
	if next.kind == 0 && scale.language == wordEnglish && scale.end < len(s) && s[scale.end] == ',' {
		comma := scale
		comma.end++
		next = comma.next(s)
		if value, end, ok := readGroup(s, next); !ok || value < 100 && end.next(s).kind != wordScale {
			return wordToken{}
		}
	}
	return next
}

// readDecimals reads the words after a point: two five, or veinticinco.
func readDecimals(s string, t wordToken) (digits string, last wordToken) {
	var out strings.Builder
	for last = t; ; t = last.next(s) {
		value, end, ok := readGroup(s, t)
		if t.kind == wordZero {
			end, ok = t, true
		}
		if !ok || value > 9 && out.Len() > 0 {
			return out.String(), last
		}
		out.WriteString(strconv.FormatUint(value, 10))
		last = end
		if value > 9 {
			return out.String(), last
		}
	}
}

// readNumberWords reads the number that starts with t. The value is empty when
// the words are no number, or when the words around them change what they mean.
func readNumberWords(s string, previous, t wordToken) (value string, last wordToken) {
	last = t
	switch t.kind {
	case wordUnit, wordTeen, wordTens, wordHundreds, wordHundred, wordScale, wordArticle, wordZero:
	default:
		return "", last
	}
	cardinal, end, ok := readCardinal(s, t)
	if t.kind == wordZero {
		end, ok = t, true
	}
	if !ok {
		return "", last
	}
	last = end
	value = strconv.FormatUint(cardinal, 10)

	next := last.next(s)
	joined := next
	if next.kind == wordAnd {
		if joined = next.next(s); joined.kind == wordArticle {
			joined = joined.next(s)
		}
	}
	small := last.kind == wordUnit || last.kind == wordTeen || last.kind == wordTens
	fraction := ""
	if next.kind == wordPoint {
		if digits, end := readDecimals(s, next.next(s)); digits != "" {
			fraction, last = digits, end
		}
	} else if joined.kind == wordHalf && next.kind == wordAnd {
		last = joined
		if !small {
			return "", last // two million and a half
		}
		fraction = "5"
	}
	if fraction != "" {
		value = canonicalNumber(value, fraction)
		next = last.next(s)
		for range 2 { // four point five thousand million
			if next.multiplies() {
				value, last = shiftDecimal(value, next.value), next
				next = last.next(s)
			}
		}
		joined = next
	}

	switch {
	case t.kind == wordHundred, t.kind == wordScale && (t.value > 3 || t.language == wordEnglish):
		return "", last // several hundred and fifty
	case t.kind == wordScale && asciiDigit(s, len(strings.TrimRight(s[:t.start], " \t\r\n-"))-1):
		return "", last // 3 mil
	case previous.kind == wordHalf && t.kind == wordArticle:
		return "", last // half a million
	case previous.kind == wordPer && last.end == t.end && (value == "100" || value == "1000"):
		return "", last // dos por mil
	case joined.kind == wordPart, joined.kind == wordOrdinal && (!small || last.kind == wordTens), next.multiplies():
		return "", last // two thirds, twenty-first
	case last.kind == wordScale && digitFollows(s, last.end):
		return "", last // dos mil 500
	case value == "1":
		return "", last // one is mostly a pronoun or an article
	}
	if year, end, ok := readYear(s, t, last); ok {
		return year, end
	}
	return value, last
}

// readYear reads nineteen ninety-nine after its first word.
func readYear(s string, century, last wordToken) (year string, end wordToken, ok bool) {
	if century.end != last.end || century.language != wordEnglish || century.value < 15 || century.value > 20 || s[last.end:min(last.end+1, len(s))] == "-" {
		return "", last, false
	}
	value, end, ok := readBelowHundred(s, last.next(s))
	if !ok || value < 10 || end.next(s).multiplies() || strings.HasPrefix(s[end.end:], "-") {
		return "", last, false
	}
	return strconv.FormatUint(century.value*100+value, 10), end, true
}

// maxShiftZeros is above the zeros of the scale words that follow a number.
const maxShiftZeros = 36

// shiftDecimal multiplies a canonical number by a power of ten.
func shiftDecimal(value string, zeros uint64) string {
	integer, fraction, _ := strings.Cut(value, ".")
	fraction += strings.Repeat("0", maxShiftZeros)
	return canonicalNumber(integer+fraction[:zeros], fraction[zeros:])
}

// scaledReadings gives the readings of digits before a scale word, such as
// 2.5 million. Digits before "3 mil 500" belong to a longer number.
func scaledReadings(s string, n textNumber) (scaled [][]string) {
	last := wordAfter(s, n.end)
	if !last.multiplies() {
		return nil
	}
	zeros := last.value
	next := last.next(s)
	for ; next.kind == wordScale && zeros < 18; next = last.next(s) {
		zeros += next.value
		last = next
	}
	if next.kind == wordAnd {
		if next = next.next(s); next.kind == wordArticle {
			next = next.next(s)
		}
	}
	if next.kind >= wordUnit && next.kind <= wordZero || next.kind == wordHalf || digitFollows(s, last.end) {
		return nil
	}
	for _, reading := range n.readings {
		if len(reading) == 1 && strings.Count(reading[0], ".") < 2 {
			scaled = append(scaled, []string{shiftDecimal(reading[0], zeros)})
		}
	}
	return scaled
}

// addWords collects the months and the number words of a normalized text.
func (e *excerptNumbers) addWords(s string) {
	var shared [wordOther + 1][]string
	var evidence [wordOther + 1]int
	var previous wordToken
	for at := 0; ; {
		word, ok := readWord(s, at)
		if !ok {
			break
		}
		last := word
		switch word.kind {
		case 0:
		case wordMonth:
			e.months = true
			e.values[monthPrefix+strconv.FormatUint(word.value, 10)] = struct{}{}
		case wordEvidence:
			evidence[word.language]++
		case wordAnd:
			if word.language == wordEnglish { // French also has the word y
				evidence[wordEnglish]++
			}
		default:
			var value string
			value, last = readNumberWords(s, previous, word)
			switch {
			case value == "":
			case !word.shared || last.end > word.end:
				e.values[value] = struct{}{}
			default:
				shared[word.language] = append(shared[word.language], value)
			}
		}
		previous, at = last, last.end
	}
	for language, values := range shared {
		others := evidence
		others[language] = 0
		if evidence[language] <= slices.Max(others[:]) {
			continue
		}
		for _, value := range values {
			e.values[value] = struct{}{}
		}
	}
}
