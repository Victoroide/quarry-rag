package pipeline

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/width"
)

// minCompactDigits is the length from which a digit sequence, such as a phone
// number, also matches when it is grouped in another way.
const minCompactDigits = 7

// The list of a citation repeats for each excerpt of a run, so its length and
// the bytes of a number are bounded. A longer number is not compared.
const (
	maxUnmatchedNumbers     = 32
	maxUnmatchedNumberBytes = 64
)

// maxNumberParts bounds the parts of a version that also count alone, and of a
// chain that can be a date.
const maxNumberParts = 4

// textNumber is a number as a text writes it. Each reading holds the values
// that the other text needs for the number to count as contained.
type textNumber struct {
	text       string
	start, end int // offsets in the normalized text
	readings   [][]string
	implied    []string // further values that an excerpt with this number contains
	flattened  string   // a power as an excerpt without raised digits writes it, such as 106
	name       bool     // part of a name or a code, such as B12
}

// citedNumbers collects the numbers before a run of adjacent markers. The
// excerpts of the run are evidence for the same words, so a number is missing
// only when none of them contains it.
type citedNumbers struct {
	numbers   []textNumber
	compact   []string // the digit sequence around each number, or empty
	excerpts  []int
	citations []int // the first citation of each excerpt
}

func newCitedNumbers(text string, lineStart bool) *citedNumbers {
	if lineStart {
		text = text[len(listNumber.FindString(text)):]
	}
	text = citationMarker.ReplaceAllStringFunc(text, func(marker string) string { return strings.Repeat(" ", len(marker)) })
	normalized, numbers := scanNumbers(text)
	cited := &citedNumbers{}
	digits, end := "", 0
	for _, n := range numbers {
		if n.name || len(n.text) > maxUnmatchedNumberBytes {
			continue
		}
		if n.start >= end {
			digits, end = digitSequence(normalized, n.start)
		}
		cited.numbers = append(cited.numbers, n)
		cited.compact = append(cited.compact, digits)
	}
	return cited
}

// dropRows leaves out the numbers of a sentence such as "47 of the 137 rows", which the
// prompt gives for a table of a cited excerpt. Some languages name all rows first. Neither
// number counts alone, because it would also prove an amount. If the prompt names the
// excerpts of the table, their numbers can stand in front, as in "Excerpts 3 and 4 show".
func (c *citedNumbers) dropRows(tables []partialTable) {
	for _, table := range tables {
		// If only cells of a row are missing, the prompt gives one number.
		if table.rows >= table.total || !slices.ContainsFunc(c.excerpts, func(number int) bool { return slices.Contains(table.excerpts, number) }) {
			continue
		}
		rows, total := newExcerptNumbers(strconv.Itoa(table.rows)), newExcerptNumbers(strconv.Itoa(table.total))
		for i := 0; i+1 < len(c.numbers); i++ {
			a, b := c.numbers[i], c.numbers[i+1]
			if (!rows.contains(a, "") || !total.contains(b, "")) && (!total.contains(a, "") || !rows.contains(b, "")) {
				continue
			}
			from := i - len(table.excerpts)
			if table.alone || from < 0 || !slices.EqualFunc(c.numbers[from:i], table.excerpts, func(n textNumber, excerpt int) bool { return n.text == strconv.Itoa(excerpt) }) {
				from = i
			}
			c.numbers, c.compact = slices.Delete(c.numbers, from, i+2), slices.Delete(c.compact, from, i+2)
			break
		}
	}
}

// missing lists the first numbers that no excerpt of the run contains, as written.
func (c *citedNumbers) missing(excerpts []domain.ScoredChunk, seen map[int]*excerptNumbers) []string {
	var missing []string
	for i, n := range c.numbers {
		if len(missing) == maxUnmatchedNumbers {
			break
		}
		if slices.Contains(missing, n.text) {
			continue
		}
		if !slices.ContainsFunc(c.excerpts, func(number int) bool {
			if seen[number] == nil {
				seen[number] = newExcerptNumbers(excerpts[number-1].Chunk.Text)
			}
			return seen[number].contains(n, c.compact[i])
		}) {
			missing = append(missing, n.text)
		}
	}
	return missing
}

// excerptNumbers holds every value that a number of an excerpt can have.
type excerptNumbers struct {
	values  map[string]struct{}
	months  bool
	compact string
	// sequences remembers which digit sequences compact contains.
	sequences map[string]bool
}

func newExcerptNumbers(text string) *excerptNumbers {
	e := &excerptNumbers{values: make(map[string]struct{}), sequences: make(map[string]bool)}
	normalized, numbers := scanNumbers(text)
	add := func(values []string) {
		for _, value := range values {
			e.values[value] = struct{}{}
			e.months = e.months || strings.HasPrefix(value, monthPrefix)
		}
	}
	for _, n := range numbers {
		for _, reading := range n.readings {
			add(reading)
		}
		add(n.implied)
	}
	e.addWords(normalized)
	var compact strings.Builder
	for i := 0; i < len(normalized); {
		if !asciiDigit(normalized, i) {
			i++
			continue
		}
		digits, end := digitSequence(normalized, i)
		compact.WriteString(digits)
		compact.WriteByte('|')
		i = end
	}
	e.compact = compact.String()
	return e
}

func (e *excerptNumbers) contains(n textNumber, compact string) bool {
	for _, reading := range n.readings {
		if !slices.ContainsFunc(reading, func(value string) bool {
			_, ok := e.values[value]
			// A month in a language without known names cannot be compared.
			return !ok && (e.months || !strings.HasPrefix(value, monthPrefix))
		}) {
			return true
		}
	}
	if _, ok := e.values[n.flattened]; ok {
		return true
	}
	if len(compact) < minCompactDigits {
		return false
	}
	found, ok := e.sequences[compact]
	if !ok {
		found = strings.Contains(e.compact, compact)
		e.sequences[compact] = found
	}
	return found
}

const monthPrefix = "month:"

var (
	listNumber = regexp.MustCompile(`^[\s>#*_+-]*\(?\d{1,3}[.)][*_]*(?:\s|$)`)
	halfDay    = regexp.MustCompile(`^\s?([aApP])\.?\s?[mM]\b`)
)

// normalizeNumberText writes digits and their separators in ASCII. origins maps
// each byte of the result to the offset of its rune in text.
func normalizeNumberText(text string) (normalized string, origins []int) {
	out := make([]byte, 0, len(text))
	origins = make([]int, 0, len(text))
	var previous rune
	for i, r := range text {
		var replacement string
		switch {
		case r < utf8.RuneSelf:
			replacement = text[i : i+1]
		case unicode.Is(unicode.Cf, r):
			continue
		case unicode.IsDigit(r):
			value := 0
			for unicode.IsDigit(r - rune(value) - 1) {
				value++
			}
			replacement = strconv.Itoa(value % 10)
		case unicode.Is(unicode.No, r) || r == '⁻':
			replacement = numberForm(r, previous)
		case unicode.Is(unicode.Zs, r) || r == '№':
			replacement = " "
		case strings.ContainsRune("‐‑‒–−", r): // an em dash also divides clauses
			replacement = "-"
		case r == '’':
			replacement = "'"
		case r == '٫':
			replacement = "."
		case r == '٬':
			replacement = ","
		case r == '×':
			replacement = "x"
		case r == '⁄':
			replacement = "/"
		case r == '，' && (previous < '０' || previous > '９'):
			replacement = "，" // between clauses, not between digits
		default:
			replacement = width.Fold.String(string(r))
		}
		out = append(out, replacement...)
		for range len(replacement) {
			origins = append(origins, i)
		}
		previous = r
	}
	return string(out), origins
}

// numberForm rewrites a fraction such as ½ and an exponent such as the ⁶ of 10⁶.
// Raised digits after a word are units or notes, and other forms are list marks.
func numberForm(r, previous rune) string {
	form := norm.NFKC.String(string(r))
	if strings.ContainsRune(form, '⁄') {
		return " " + strings.ReplaceAll(form, "⁄", "/")
	}
	if !strings.ContainsRune("⁰¹²³⁴⁵⁶⁷⁸⁹⁻", r) {
		return " "
	}
	if r == '⁻' {
		form = "-"
	}
	switch {
	case unicode.IsDigit(previous):
		return "^" + form
	case strings.ContainsRune("⁰¹²³⁴⁵⁶⁷⁸⁹⁻", previous):
		return form
	}
	return ""
}

func asciiDigit(s string, i int) bool { return i >= 0 && i < len(s) && '0' <= s[i] && s[i] <= '9' }

func digitsEnd(s string, i int) int {
	for asciiDigit(s, i) {
		i++
	}
	return i
}

// digitSequence joins the digits from i on that only spaces, hyphens, periods
// and parentheses separate, as in a phone number.
func digitSequence(s string, i int) (digits string, end int) {
	var out strings.Builder
	for {
		end = digitsEnd(s, i)
		out.WriteString(s[i:end])
		i = end
		for i < len(s) && i-end < 2 && strings.IndexByte(" -.()", s[i]) >= 0 {
			i++
		}
		if !asciiDigit(s, i) || s[end:i] == ". " {
			return out.String(), end
		}
	}
}

// scanNumbers finds the numbers of text in order.
func scanNumbers(text string) (string, []textNumber) {
	s, origins := normalizeNumberText(text)
	var numbers []textNumber
	for i := 0; i < len(s); {
		if !asciiDigit(s, i) {
			i++
			continue
		}
		n := readNumber(s, i)
		n.name = n.name || raisedAfterLetter(s, n)
		last := origins[n.end-1]
		_, size := utf8.DecodeRuneInString(text[last:])
		n.text = text[origins[n.start]:min(last+size, len(text))]
		numbers = append(numbers, n)
		i = n.end
	}
	return s, numbers
}

// readNumber reads the date, time, fraction, power or plain number at i.
func readNumber(s string, i int) textNumber {
	n := readNumeral(s, i)
	if letterBefore(s, i) {
		n.name = true
		return n
	}
	first := s[i:n.end]
	if digitsEnd(s, i) == n.end {
		for _, read := range []func(string, int, string) (textNumber, bool){readDate, readPower, readClock, readFraction} {
			if joined, ok := read(s, n.end, first); ok {
				joined.start = i
				return joined
			}
		}
	}
	if half := halfDay.FindStringSubmatch(s[n.end:]); half != nil {
		for _, hour := range halfDayHour(first, half[1]) {
			n.readings = append(n.readings, []string{hour})
		}
	}
	if next, _ := utf8.DecodeRuneInString(s[n.end:]); next == '月' || next == '월' {
		n.implied = append(n.implied, monthPrefix+canonicalNumber(first, ""))
	}
	n.readings = append(n.readings, scaledReadings(s, n)...)
	n.name = digitAfterLetters(s, n.end)
	return n
}

// letterBefore reports whether a letter touches the digits at i. The v of a
// version, a multiplication sign and scripts without word spaces do not count.
func letterBefore(s string, i int) bool {
	before, size := utf8.DecodeLastRuneInString(s[:i])
	if !unicode.IsLetter(before) && !unicode.IsMark(before) || textutil.IsDenseScript(before) {
		return false
	}
	outer, _ := utf8.DecodeLastRuneInString(s[:i-size])
	switch before {
	case 'v', 'V':
		return citationWordRune(outer)
	case 'x', 'X':
		return unicode.IsLetter(outer)
	}
	return true
}

// raisedAfterLetter reports whether markup raises or lowers n after a letter, as
// in m^2, s^{-1}, cm<sup>3</sup> and CO_2. An underscore also joins the words of
// a file name, so only one digit counts as lowered.
func raisedAfterLetter(s string, n textNumber) bool {
	before := strings.TrimRight(s[max(0, n.start-12):n.start], "-{")
	for _, mark := range []string{"^", "<sup>", "_", "<sub>"} {
		if word, ok := strings.CutSuffix(before, mark); ok {
			last, _ := utf8.DecodeLastRuneInString(strings.TrimRight(word, "}$"))
			return unicode.IsLetter(last) && (mark == "^" || mark == "<sup>" || n.end-n.start == 1)
		}
	}
	return false
}

// digitAfterLetters reports whether the letters at i lead to another digit, as
// in 3f2, which makes the digits before them part of a code.
func digitAfterLetters(s string, i int) bool {
	rest := strings.TrimLeftFunc(s[i:], func(r rune) bool { return unicode.IsLetter(r) && !textutil.IsDenseScript(r) })
	letters := s[i : len(s)-len(rest)]
	return letters != "" && letters != "x" && letters != "X" && asciiDigit(rest, 0)
}

// readNumeral reads digits with grouping and decimal separators.
func readNumeral(s string, i int) textNumber {
	end := digitsEnd(s, i)
	groups := []string{s[i:end]}
	var separators []byte
	for asciiDigit(s, end+1) {
		next := digitsEnd(s, end+1)
		separator := s[end]
		switch separator {
		case '.', ',':
		case ' ', '\'':
			if len(groups[0]) > 3 || next-end-1 != 3 || len(separators) > 0 && separators[len(separators)-1] != separator {
				separator = 0
			}
		default:
			separator = 0
		}
		if separator == 0 {
			break
		}
		groups, separators = append(groups, s[end+1:next]), append(separators, separator)
		end = next
	}
	n := textNumber{start: i, end: end}
	n.readings, n.implied = readGroups(groups, separators)
	if len(groups) == 1 && i > 0 && (s[i-1] == '.' || s[i-1] == ',') {
		if before, _ := utf8.DecodeLastRuneInString(s[:i-1]); i == 1 || unicode.IsSpace(before) || unicode.In(before, unicode.Ps, unicode.Pd, unicode.Sc, unicode.Sm) {
			n.readings = append(n.readings, []string{canonicalNumber("0", groups[0])}) // .5 or p<.05
		}
	}
	return n
}

// readGroups gives every reading of digit groups with separators between them.
func readGroups(groups []string, separators []byte) (readings [][]string, implied []string) {
	if len(separators) == 0 {
		return [][]string{{canonicalNumber(groups[0], "")}}, nil
	}
	last := len(groups) - 1
	separator := separators[0]
	uniform := true
	for i, other := range separators {
		if other != separator {
			uniform = false
			if i == last-1 && thousands(groups[:last], separator) {
				readings = append(readings, []string{canonicalNumber(strings.Join(groups[:last], ""), groups[last])})
			}
			break
		}
	}
	if uniform && thousands(groups, separator) {
		readings = append(readings, []string{canonicalNumber(strings.Join(groups, ""), "")})
	}
	if last == 1 && (separator == '.' || separator == ',') {
		readings = append(readings, []string{canonicalNumber(groups[0], groups[1])})
		if separator == ',' && len(readings) == 1 {
			implied = []string{canonicalNumber(groups[0], ""), canonicalNumber(groups[1], "")}
		}
		return readings, implied
	}
	if uniform && separator == '.' {
		// A version or section also names the ones that contain it.
		readings = append(readings, []string{strings.Join(groups, ".")})
		for i := 2; i <= min(last, maxNumberParts); i++ {
			implied = append(implied, strings.Join(groups[:i], "."))
		}
		implied = append(implied, canonicalNumber(groups[0], groups[1]))
		if last == 2 {
			for _, date := range dateReadings(groups) {
				readings = append(readings, date)
				implied = append(implied, dateValues(groups)...)
			}
		}
		return readings, implied
	}
	// Otherwise the separators divide a list: 1,2,5 or 1.5,2.5 or 100 200.
	var list []string
	for start := 0; start <= last; {
		end := start
		for end < last && separators[end] == '.' {
			end++
		}
		if end == start+1 {
			list = append(list, canonicalNumber(groups[start], groups[end]))
		} else {
			for _, group := range groups[start : end+1] {
				list = append(list, canonicalNumber(group, ""))
			}
		}
		start = end + 1
	}
	return append(readings, list), implied
}

// thousands reports whether groups are one integer with grouping separators,
// also with the pairs of 12,34,567.
func thousands(groups []string, separator byte) bool {
	last := len(groups) - 1
	if last < 1 || len(groups[0]) > 3 || groups[0][0] == '0' || len(groups[last]) != 3 {
		return false
	}
	return !slices.ContainsFunc(groups[1:last], func(group string) bool {
		return len(group) != 3 && (separator != ',' || len(group) != 2)
	})
}

// canonicalNumber drops the zeros that do not change a value.
func canonicalNumber(integer, fraction string) string {
	integer, fraction = strings.TrimLeft(integer, "0"), strings.TrimRight(fraction, "0")
	if integer == "" {
		integer = "0"
	}
	if fraction != "" {
		return integer + "." + fraction
	}
	return integer
}

func smallNumber(digits string) int {
	if len(digits) > 4 {
		return -1
	}
	value, _ := strconv.Atoi(digits)
	return value
}

// calendarYear returns the year that four digits, or two short ones, name.
func calendarYear(digits string) (string, bool) {
	year := smallNumber(digits)
	switch {
	case len(digits) == 4 && year >= 1000 && year < 3000:
		return digits, true
	case len(digits) == 2:
		return "20" + digits, true
	}
	return "", false
}

// dateReadings reads three groups as year, month and day or with the year last,
// and then with the day or the month first.
func dateReadings(groups []string) (readings [][]string) {
	add := func(year, month, day string) {
		full, ok := calendarYear(year)
		m, d := smallNumber(month), smallNumber(day)
		if !ok || len(month) > 2 || len(day) > 2 || m < 1 || m > 12 || d < 1 || d > 31 {
			return
		}
		values := []string{monthPrefix + strconv.Itoa(m), strconv.Itoa(d)}
		readings = append(readings, append([]string{full}, values...))
		if len(year) == 2 {
			readings = append(readings, append([]string{"19" + year}, values...))
		}
	}
	if len(groups[0]) == 4 {
		add(groups[0], groups[1], groups[2])
		return readings
	}
	add(groups[2], groups[1], groups[0])
	if groups[0] != groups[1] {
		add(groups[2], groups[0], groups[1])
	}
	return readings
}

func dateValues(groups []string) []string {
	values := make([]string, 0, len(groups))
	for _, group := range groups {
		values = append(values, canonicalNumber(group, ""))
	}
	return values
}

// readDate reads 2024-05-03, 3/5/2024, 05/2024, 2024-05 and the season 2024/25.
func readDate(s string, at int, first string) (textNumber, bool) {
	groups := []string{first}
	end := at
	for len(groups) < maxNumberParts && at < len(s) && (s[at] == '-' || s[at] == '/') && asciiDigit(s, end+1) && s[end] == s[at] {
		next := digitsEnd(s, end+1)
		groups = append(groups, s[end+1:next])
		end = next
	}
	if asciiDigit(s, end+1) && (s[end] == '.' || s[end] == ',') {
		return textNumber{}, false
	}
	n := textNumber{end: end, implied: dateValues(groups)}
	switch len(groups) {
	case 3:
		n.readings = dateReadings(groups)
	case 2:
		a, b := groups[0], groups[1]
		if len(a) != 4 {
			a, b = b, a
		}
		year, ok := calendarYear(a)
		if !ok || len(a) != 4 || len(b) > 2 {
			return n, false
		}
		other := smallNumber(b)
		if other >= 1 && other <= 12 {
			n.readings = append(n.readings, []string{year, monthPrefix + strconv.Itoa(other)})
		}
		n.readings = append(n.readings, []string{year, canonicalNumber(b, "")})
		if len(b) == 2 && len(groups[0]) == 4 {
			n.readings = append(n.readings, []string{year, year[:2] + b})
		}
	}
	return n, len(n.readings) > 0
}

// readPower reads 10^6, which an excerpt can also write as 1000000 or, without
// the raised position, as 106.
func readPower(s string, at int, base string) (textNumber, bool) {
	if at >= len(s) || s[at] != '^' {
		return textNumber{}, false
	}
	start := at + 1
	negative := start < len(s) && s[start] == '-'
	if negative {
		start++
	}
	if !asciiDigit(s, start) {
		return textNumber{}, false
	}
	end := digitsEnd(s, start)
	exponent := s[start:end]
	n := textNumber{end: end, readings: [][]string{{canonicalNumber(base, ""), canonicalNumber(exponent, "")}}, flattened: canonicalNumber(base+exponent, "")}
	if zeros := smallNumber(exponent); base == "10" && zeros > 0 && zeros <= 18 {
		value := "1" + strings.Repeat("0", zeros)
		if negative {
			value = canonicalNumber("0", strings.Repeat("0", zeros-1)+"1")
		}
		n.readings = append(n.readings, []string{value})
	}
	return n, true
}

// readClock reads 14:30 and 14:30:05. Zero minutes need no evidence, so that
// 9:00 matches 9 am, and an excerpt implies the hour of the other clock.
func readClock(s string, at int, hour string) (textNumber, bool) {
	h := smallNumber(hour)
	if len(hour) > 2 || h > 24 {
		return textNumber{}, false
	}
	n := textNumber{end: at}
	reading := []string{canonicalNumber(hour, "")}
	minutes := ""
	for part := 0; part < 2 && n.end < len(s) && s[n.end] == ':'; part++ {
		next := digitsEnd(s, n.end+1)
		value := s[n.end+1 : next]
		if len(value) != 2 || smallNumber(value) > 59 {
			break
		}
		if part == 0 {
			minutes = value
			n.implied = append(n.implied, canonicalNumber(hour, value)) // 14.30
		} else {
			minutes = "" // 14.30 has no seconds
		}
		if smallNumber(value) > 0 {
			reading = append(reading, canonicalNumber(value, ""))
		}
		n.end = next
	}
	if n.end == at {
		return textNumber{}, false
	}
	n.readings = [][]string{reading}
	hours := []string{hour}
	half := halfDay.FindStringSubmatch(s[n.end:])
	switch {
	case half != nil:
		for _, other := range halfDayHour(hour, half[1]) {
			hours = append(hours, other)
			n.readings = append(n.readings, append([]string{other}, reading[1:]...))
		}
	case h > 12:
		n.implied = append(n.implied, strconv.Itoa(h-12))
	case h == 0:
		n.implied = append(n.implied, "12")
	}
	if minutes != "" {
		for _, hour := range hours {
			n.readings = append(n.readings, []string{canonicalNumber(hour, minutes)}) // 14.30
		}
	}
	return n, true
}

func halfDayHour(hour, half string) []string {
	h := smallNumber(hour)
	afternoon := half == "p" || half == "P"
	switch {
	case afternoon && h >= 1 && h < 12:
		return []string{strconv.Itoa(h + 12)}
	case !afternoon && h == 12:
		return []string{"0"}
	}
	return nil
}

// readFraction reads 3/4. Longer chains and decimals are separate numbers.
func readFraction(s string, at int, numerator string) (textNumber, bool) {
	if at >= len(s) || s[at] != '/' || !asciiDigit(s, at+1) {
		return textNumber{}, false
	}
	end := digitsEnd(s, at+1)
	if asciiDigit(s, end+1) && strings.IndexByte("/.,", s[end]) >= 0 {
		return textNumber{}, false
	}
	return textNumber{end: end, readings: [][]string{{canonicalNumber(numerator, ""), canonicalNumber(s[at+1:end], "")}}}, true
}
