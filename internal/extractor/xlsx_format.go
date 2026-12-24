package extractor

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// builtinNumberFormats are the formats that a workbook names without their code, as far as
// they change what a number means.
var builtinNumberFormats = map[string]string{
	"9": "0%", "10": "0.00%",
	"14": "yyyy-mm-dd", "15": "d-mmm-yy", "16": "d-mmm", "17": "mmm-yy",
	"18": "h:mm AM/PM", "19": "h:mm:ss AM/PM", "20": "h:mm", "21": "h:mm:ss", "22": "yyyy-mm-dd h:mm",
	"27": "yyyy-mm-dd", "28": "yyyy-mm-dd", "29": "yyyy-mm-dd", "30": "yyyy-mm-dd", "31": "yyyy-mm-dd",
	"32": "h:mm", "33": "h:mm:ss", "34": "h:mm", "35": "h:mm:ss", "36": "yyyy-mm-dd",
	"45": "mm:ss", "46": "[h]:mm:ss", "47": "mm:ss.0",
	"50": "yyyy-mm-dd", "51": "yyyy-mm-dd", "52": "yyyy-mm-dd", "53": "yyyy-mm-dd", "54": "yyyy-mm-dd",
	"55": "yyyy-mm-dd", "56": "yyyy-mm-dd", "57": "yyyy-mm-dd", "58": "yyyy-mm-dd",
}

// numberFormat is what the format of a cell says about the meaning of its number.
type numberFormat struct {
	date, clock bool // The number is a day, a time of the day, or both.
	elapsed     bool // The number is a duration, as with [h]:mm.
	percent     bool
	fraction    int // The digits after the point of the seconds, at most 3.
	digits      int // The digits that a format such as 00000 fills with zeros, or 0.
}

// parseNumberFormat reads the first section of a format code, which is that of positive numbers.
// After a condition, such as in [=0]"";yyyy-mm-dd, a later section can say what the number means.
func parseNumberFormat(code string) numberFormat {
	first, conditional, rest := parseFormatSection(code)
	for f := first; conditional; f, _, rest = parseFormatSection(rest) {
		if f.date || f.clock || f.elapsed || f.percent {
			return f
		}
		if rest == "" {
			break
		}
	}
	return first
}

func parseFormatSection(code string) (f numberFormat, conditional bool, rest string) {
	var fields []byte // The letters of dates and times, each run once.
	onlyZeros, zeros := true, 0
	for i := 0; i < len(code); i++ {
		c := code[i]
		if c == ';' {
			rest = code[i+1:]
			break
		}
		switch c {
		case '"':
			end := strings.IndexByte(code[i+1:], '"')
			if end < 0 {
				end = len(code) - i - 1
			}
			i += end + 1
			onlyZeros = false
			continue
		case '\\', '_', '*':
			i++
			onlyZeros = false
			continue
		case '[':
			end := strings.IndexByte(code[i:], ']')
			if end < 0 {
				return numberFormat{}, false, ""
			}
			inside := strings.ToLower(code[i+1 : i+end])
			if inside != "" && (strings.Trim(inside, "h") == "" || strings.Trim(inside, "m") == "" || strings.Trim(inside, "s") == "") {
				f.elapsed = true
				fields = append(fields, inside[0])
			}
			conditional = conditional || strings.ContainsAny(inside, "<>=")
			i += end
			onlyZeros = false
			continue
		case '%':
			f.percent = true
		case '0':
			zeros++
			continue
		case '.':
			if len(fields) > 0 && fields[len(fields)-1] == 's' {
				f.fraction = min(len(code[i+1:])-len(strings.TrimLeft(code[i+1:], "0")), 3)
			}
		}
		onlyZeros = false
		if len(code)-i >= 5 && strings.EqualFold(code[i:i+5], "am/pm") {
			i += 4
			f.clock = true
			continue
		}
		if c |= 0x20; strings.IndexByte("ymdhs", c) >= 0 && (len(fields) == 0 || fields[len(fields)-1] != c) {
			fields = append(fields, c)
		}
	}
	for i, field := range fields {
		switch field {
		case 'y', 'd':
			f.date = true
		case 'h', 's':
			f.clock = true
		case 'm': // Minutes stand after hours or before seconds.
			minutes := i > 0 && fields[i-1] == 'h' || i+1 < len(fields) && fields[i+1] == 's'
			f.date = f.date || !minutes
			f.clock = f.clock || minutes
		}
	}
	if onlyZeros && zeros > 1 {
		f.digits = zeros
	}
	return f, conditional, rest
}

// text writes a number as its format means it: a day as 2024-03-01, a time as 13:45:00, a
// duration in hours, a share with its percent sign. All other formats only round or
// decorate the number, which is written as it is stored.
func (f numberFormat) text(number float64, from1904 bool) string {
	switch {
	case f.elapsed:
		return f.duration(number)
	case f.date || f.clock:
		if text, ok := calendarText(number, f, from1904); ok {
			return text
		}
	case f.percent:
		return decimalText(number, 2) + "%"
	}
	text := decimalText(number, 0)
	if f.digits > len(text) && strings.Trim(text, "0123456789") == "" {
		text = strings.Repeat("0", f.digits-len(text)) + text
	}
	return text
}

// decimalText writes a number times ten to a power with at most 15 digits, which are all
// that a sheet shows. It has a point, no thousands separator, and an exponent only if the
// number would need many zeros.
func decimalText(number float64, power int) string {
	mantissa, exponentText, _ := strings.Cut(strconv.FormatFloat(math.Abs(number), 'e', 14, 64), "e")
	exponent, _ := strconv.Atoi(exponentText)
	exponent += power
	digits := strings.TrimRight(strings.Replace(mantissa, ".", "", 1), "0")
	if digits == "" {
		return "0"
	}
	sign := ""
	if number < 0 {
		sign = "-"
	}
	switch {
	case exponent < -9 || exponent > 20:
		if len(digits) > 1 {
			digits = digits[:1] + "." + digits[1:]
		}
		return fmt.Sprintf("%s%sE%+03d", sign, digits, exponent)
	case exponent < 0:
		return sign + "0." + strings.Repeat("0", -exponent-1) + digits
	case len(digits) <= exponent+1:
		return sign + digits + strings.Repeat("0", exponent+1-len(digits))
	}
	return sign + digits[:exponent+1] + "." + digits[exponent+1:]
}

const (
	daySeconds = 24 * 60 * 60
	// lastSerial is 9999-12-31 when days are counted from 1900.
	lastSerial = 2958465
	// leapSerial is 1900-02-29, a day that never was but that sheets count.
	leapSerial = 60
	// serials1904 is how many days the count from 1904 starts later.
	serials1904 = 1462
)

// calendarText writes the number of days since 1900 or 1904. A number outside the calendar
// of sheets is none.
func calendarText(number float64, f numberFormat, from1904 bool) (string, bool) {
	if number < 0 || number > lastSerial+1 {
		return "", false
	}
	seconds, fraction := f.seconds(number)
	day, clock := seconds/daySeconds, seconds%daySeconds
	clockText := fmt.Sprintf("%02d:%02d:%02d", clock/3600, clock/60%60, clock%60) + fraction
	if day == 0 && !from1904 {
		return clockText, f.clock || clock != 0
	}
	if from1904 {
		if day == 0 && !f.date {
			return clockText, true
		}
		day += serials1904
	}
	if day > lastSerial {
		return "", false
	}
	var text string
	if day == leapSerial {
		text = "1900-02-29"
	} else {
		if day < leapSerial {
			day++
		}
		text = time.Date(1899, time.December, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(day)).Format(time.DateOnly)
	}
	if f.clock || clock != 0 {
		text += " " + clockText
	}
	return text, true
}

// seconds returns the whole seconds in a number of days, and the text of the rest if the format shows it.
func (f numberFormat) seconds(days float64) (seconds int64, fraction string) {
	parts := int64(math.Pow10(f.fraction))
	total := int64(math.Round(days * daySeconds * float64(parts)))
	if f.fraction > 0 {
		fraction = fmt.Sprintf(".%0*d", f.fraction, total%parts)
	}
	return total / parts, fraction
}

func (f numberFormat) duration(days float64) string {
	if math.Abs(days) > lastSerial {
		return decimalText(days, 0)
	}
	seconds, fraction := f.seconds(math.Abs(days))
	sign := ""
	if days < 0 && (seconds > 0 || strings.Trim(fraction, ".0") != "") {
		sign = "-"
	}
	return fmt.Sprintf("%s%d:%02d:%02d", sign, seconds/3600, seconds/60%60, seconds%60) + fraction
}

// isoDate writes a cell that holds its date as text in the same form as the others.
func isoDate(value string) string {
	for _, layout := range []string{"2006-01-02T15:04:05.999999999Z07:00", "2006-01-02T15:04:05.999999999", "2006-01-02T15:04"} {
		if at, err := time.Parse(layout, value); err == nil {
			if at.Hour() == 0 && at.Minute() == 0 && at.Second() == 0 {
				return at.Format(time.DateOnly)
			}
			return at.Format(time.DateTime)
		}
	}
	return value
}
