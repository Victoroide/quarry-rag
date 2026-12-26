package textutil

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// MonthNames has the months of the languages of the guides. "may" and "mar" are also words.
var MonthNames = map[string]int{
	"january": 1, "jan": 1, "enero": 1, "ene": 1,
	"february": 2, "feb": 2, "febrero": 2,
	"march": 3, "mar": 3, "marzo": 3,
	"april": 4, "apr": 4, "abril": 4, "abr": 4,
	"may": 5, "mayo": 5,
	"june": 6, "jun": 6, "junio": 6,
	"july": 7, "jul": 7, "julio": 7,
	"august": 8, "aug": 8, "agosto": 8, "ago": 8,
	"september": 9, "sept": 9, "sep": 9, "septiembre": 9, "setiembre": 9,
	"october": 10, "oct": 10, "octubre": 10,
	"november": 11, "nov": 11, "noviembre": 11,
	"december": 12, "dec": 12, "diciembre": 12, "dic": 12,
}

// Written is a number or a day as a text writes it.
type Written struct {
	Text string
	// Plain is the same value as a workbook stores it: a number without separators between
	// its groups of three digits and without zeros at its end, or a day as 2024-03-01.
	Plain string
	// Grouped says that the number has such separators.
	Grouped bool
	Day     bool
}

var (
	// writtenNumber matches digits joined by single separators.
	writtenNumber  = regexp.MustCompile(`\d+(?:[.,'’]\d+|\p{Zs}\d{3}\b)*`)
	groupedNumber  = regexp.MustCompile(`^[1-9]\d{0,2}(?:(?:,\d{3})+(?:\.\d+)?|(?:\.\d{3})+(?:,\d+)?|(?:(?:['’]\d{3})+|(?:\p{Zs}\d{3})+)(?:[.,]\d+)?)$`)
	ungroupedValue = regexp.MustCompile(`^\d+(?:[.,]\d+)?$`)

	digitDay    = regexp.MustCompile(`\d{1,4}(?:-\d{1,2}-|/\d{1,2}/|\.\d{1,2}\.)\d{1,4}`)
	dayAndMonth = regexp.MustCompile(`(\d{1,2})(?:st|nd|rd|th|\.|º)?[\s\p{Zs}]+(?:(?:of|de)[\s\p{Zs}]+)?(\p{L}+)\.?,?[\s\p{Zs}]+(?:del?[\s\p{Zs}]+)?(\d{4})`)
	monthAndDay = regexp.MustCompile(`(\p{L}+)\.?[\s\p{Zs}]+(\d{1,2})(?:st|nd|rd|th)?,?[\s\p{Zs}]+(\d{4})`)
)

// WrittenValues finds the numbers of a text, and the days that have one meaning as they are
// written: 2024-03-01, 01.03.2024, 31/12/2024 and March 1, 2024, but not 01/03/2024. A number
// that belongs to a code or a version, such as B12 or 1.2.3, is left out.
func WrittenValues(text string) []Written {
	var values []Written
	var days [][2]int
	free := func(start, end int, marks string) bool {
		return standsAlone(text, start, end, marks) &&
			!slices.ContainsFunc(days, func(day [2]int) bool { return start < day[1] && day[0] < end })
	}
	addDay := func(m []int, day string) {
		if day != "" && free(m[0], m[1], ".,/-") {
			days = append(days, [2]int{m[0], m[1]})
			values = append(values, Written{Text: text[m[0]:m[1]], Plain: day, Day: true})
		}
	}
	for _, m := range digitDay.FindAllStringIndex(text, -1) {
		addDay(m, dayInDigits(text[m[0]:m[1]]))
	}
	for _, m := range dayAndMonth.FindAllStringSubmatchIndex(text, -1) {
		addDay(m, dayWithName(text[m[6]:m[7]], text[m[4]:m[5]], text[m[2]:m[3]]))
	}
	for _, m := range monthAndDay.FindAllStringSubmatchIndex(text, -1) {
		addDay(m, dayWithName(text[m[6]:m[7]], text[m[2]:m[3]], text[m[4]:m[5]]))
	}
	addNumber := func(start, end int) bool {
		plain, grouped := plainNumber(text[start:end])
		if plain == "" || !free(start, end, ".,'’") {
			return false
		}
		values = append(values, Written{Text: text[start:end], Plain: plain, Grouped: grouped})
		return true
	}
	for _, m := range writtenNumber.FindAllStringIndex(text, -1) {
		if addNumber(m[0], m[1]) {
			continue
		}
		// Otherwise its spaces divide numbers, as in "in 2023 100 units".
		for start := m[0]; start < m[1]; {
			end := m[1]
			if space := strings.IndexFunc(text[start:end], unicode.IsSpace); space >= 0 {
				end = start + space
			}
			addNumber(start, end)
			_, size := utf8.DecodeRuneInString(text[end:])
			start = end + size
		}
	}
	return values
}

// standsAlone reports whether text[start:end] touches no letter or digit and no other digits
// across one of the marks.
func standsAlone(text string, start, end int, marks string) bool {
	before, size := utf8.DecodeLastRuneInString(text[:start])
	outer, _ := utf8.DecodeLastRuneInString(text[:start-size])
	after, size := utf8.DecodeRuneInString(text[end:])
	inner, _ := utf8.DecodeRuneInString(text[end+size:])
	touches := func(next, beyond rune) bool {
		return unicode.In(next, unicode.L, unicode.M, unicode.N) && !IsDenseScript(next) ||
			strings.ContainsRune(marks, next) && unicode.IsDigit(beyond)
	}
	return !touches(before, outer) && !touches(after, inner)
}

// plainNumber returns the number as a workbook stores it, or nothing if its separators do
// not make one number.
func plainNumber(number string) (plain string, grouped bool) {
	grouped = groupedNumber.MatchString(number)
	if !grouped && !ungroupedValue.MatchString(number) {
		return "", false
	}
	first := strings.IndexFunc(number, func(r rune) bool { return !unicode.IsDigit(r) })
	last := strings.LastIndexAny(number, ".,")
	integer, fraction := number, ""
	// The mark of the decimals differs from the one between the groups.
	if last >= 0 && (!grouped || number[last] != number[first]) {
		integer, fraction = number[:last], strings.TrimRight(number[last+1:], "0")
	}
	plain = strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, integer)
	if fraction != "" {
		plain += "." + fraction
	}
	return plain, grouped
}

// dayInDigits reads a day with the year first, or with the year last if only one order of day
// and month is possible. A period stands only behind the day and the month, in this order.
func dayInDigits(written string) string {
	mark := strings.IndexAny(written, "-/.")
	parts := strings.Split(written, written[mark:mark+1])
	if len(parts[0]) == 4 && len(parts[2]) <= 2 {
		return calendarDay(parts[0], parts[1], parts[2])
	}
	if len(parts[2]) != 4 || len(parts[0]) > 2 {
		return ""
	}
	day := calendarDay(parts[2], parts[1], parts[0])
	if other := calendarDay(parts[2], parts[0], parts[1]); written[mark] != '.' && other != "" && other != day {
		if day != "" {
			return ""
		}
		return other
	}
	return day
}

func dayWithName(year, name, day string) string {
	month, ok := MonthNames[strings.ToLower(name)]
	if !ok {
		return ""
	}
	return calendarDay(year, strconv.Itoa(month), day)
}

// calendarDay returns the day as 2024-03-01, or nothing if the calendar has no such day.
func calendarDay(year, month, day string) string {
	y, _ := strconv.Atoi(year)
	m, _ := strconv.Atoi(month)
	d, _ := strconv.Atoi(day)
	written := fmt.Sprintf("%04d-%02d-%02d", y, m, d)
	if _, err := time.Parse(time.DateOnly, written); err != nil || y < 1000 {
		return ""
	}
	return written
}
