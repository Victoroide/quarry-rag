package extractor

import (
	"strings"
	"unicode/utf8"
)

// odfCounter counts the paragraphs of the levels of one list or of the headings.
type odfCounter struct {
	value [odfLevels + 1]int
	set   [odfLevels + 1]bool
}

// restart makes the level and all below it start again.
func (c *odfCounter) restart(level int) {
	for i := level; i <= odfLevels; i++ {
		c.set[i] = false
	}
}

// next counts a paragraph of a level. A start value that the paragraph names replaces the
// count. A level above that has no paragraph yet is shown at its start and counts as used.
func (c *odfCounter) next(list *odfListStyle, level int, override *int) {
	for i := 1; i < level; i++ {
		if !c.set[i] {
			c.value[i], c.set[i] = list.levels[i].start, true
		}
	}
	switch {
	case override != nil:
		c.value[level] = *override
	case c.set[level]:
		c.value[level]++
	default:
		c.value[level] = list.levels[level].start
	}
	c.set[level] = true
	c.restart(level + 1)
}

// number returns the number that a program shows before a paragraph of the level, or "" for
// a bullet, for a level without a number and for a format that is not known.
func (l *odfListStyle) number(c *odfCounter, level int) string {
	if level < 1 || level > odfLevels {
		return ""
	}
	at := l.levels[level]
	if at.format == "" {
		return ""
	}
	parts := make([]string, 0, at.display)
	for i := level - at.display + 1; i <= level; i++ {
		part := l.levels[i]
		if part.format == "" {
			continue // A level above without a number adds nothing.
		}
		text, ok := odfNumberText(c.value[i], part.format)
		if !ok {
			return ""
		}
		parts = append(parts, text)
	}
	number := at.prefix + strings.Join(parts, ".") + at.suffix
	if utf8.RuneCountInString(number) > maxDOCXNumberRunes || strings.IndexFunc(number, isDOCXNumberRune) < 0 {
		return ""
	}
	return strings.Join(strings.Fields(number), " ")
}

// odfFormats are the formats of numbers that Word files have under another name.
var odfFormats = map[string]docxNumberFormat{
	"1": docxDecimal, "01, 02, 03, ...": docxDecimalZero, "a": docxLowerLetter, "A": docxUpperLetter, "i": docxLowerRoman, "I": docxUpperRoman,
}

// odfNumberText writes a number in a format of OpenDocument. A format that is not known has none.
func odfNumberText(value int, format string) (string, bool) {
	known, ok := odfFormats[format]
	if !ok {
		return "", false
	}
	return docxNumberText(value, known)
}
