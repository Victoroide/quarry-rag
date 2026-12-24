package extractor

import (
	"strconv"
	"strings"
)

// slideLevels is the number of paragraph levels of DrawingML.
const slideLevels = 9

// slideList identifies a list: its paragraphs share the scheme and the first number.
type slideList struct{ scheme, first string }

// slideNumbers counts the numbered paragraphs of one text body. It reads only numbers
// that are set on the paragraph itself, not those of a layout or master.
type slideNumbers struct {
	slideList // Of the open paragraph.
	level     int
	before    int // Paragraphs written before the open one.
	lists     [slideLevels]slideList
	counts    [slideLevels]int
}

func (n *slideNumbers) open(paragraphs int) {
	n.slideList, n.level, n.before = slideList{}, 0, paragraphs
}

// close writes the number of the paragraph that ends. As in PowerPoint, a paragraph
// without text has no number and does not count.
func (n *slideNumbers) close(text *docxText) error {
	if len(text.paragraphs) == n.before {
		return nil
	}
	level := min(max(n.level, 0), slideLevels-1)
	clear(n.lists[level+1:])
	if n.lists[level] != n.slideList {
		first, _ := strconv.Atoi(n.first)
		n.lists[level], n.counts[level] = n.slideList, max(first, 1)-1
	}
	n.counts[level]++
	number := slideNumber(n.scheme, n.counts[level])
	if number == "" {
		return nil
	}
	if err := text.addBytes(len(number) + 1); err != nil {
		return err
	}
	last := &text.paragraphs[len(text.paragraphs)-1]
	value := strings.TrimLeft(*last, "\n\t")
	separator := strings.TrimSuffix(*last, value)
	*last = separator + number + " " + value
	return nil
}

var slideNumberFormats = []struct {
	prefix string
	format docxNumberFormat
}{
	{"arabic", docxDecimal},
	{"alphaLc", docxLowerLetter},
	{"alphaUc", docxUpperLetter},
	{"romanLc", docxLowerRoman},
	{"romanUc", docxUpperRoman},
}

// slideNumber writes a number in a scheme such as arabicPeriod or romanLcParenBoth. It
// is empty for other schemes, such as circled numbers, and for no scheme at all.
func slideNumber(scheme string, count int) string {
	for _, known := range slideNumberFormats {
		marks, found := strings.CutPrefix(scheme, known.prefix)
		if !found {
			continue
		}
		number, shown := docxNumberText(count, known.format)
		if !shown {
			return ""
		}
		switch marks {
		case "Plain":
			return number
		case "Period":
			return number + "."
		case "ParenR":
			return number + ")"
		case "ParenBoth":
			return "(" + number + ")"
		}
	}
	return ""
}
