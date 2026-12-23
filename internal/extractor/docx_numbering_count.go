package extractor

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

type docxCountState uint8

const (
	docxNeverCounted docxCountState = iota
	docxRestarted                   // value is the next number.
	docxCounted                     // value is the last number.
)

// docxLevelCount counts the paragraphs of one level. shown is the number that the
// levels below it display.
type docxLevelCount struct {
	value, shown int
	state        docxCountState
}

type docxListCount [docxNumberLevels]docxLevelCount

// storyCounts returns the counts of the story that the root element holds.
func (p *docxPackage) storyCounts(root string) *docxNumberCounts {
	if root == "ftr" {
		root = "hdr"
	}
	if p.counts[root] == nil {
		p.counts[root] = &docxNumberCounts{}
	}
	return p.counts[root]
}

// docxNumberCounts counts the numbered paragraphs of one story. The body, the
// footnotes, the endnotes, the comments, the headers with the footers, and each text box
// count on their own.
type docxNumberCounts struct {
	depth int // Of the element that holds the story.
	lists map[int]*docxListCount
	used  map[int]uint16 // Levels that each instance has numbered, as bits.
}

// next counts a paragraph and returns the numbers that its list shows now. All
// instances of a list continue the same numbers. A start override counts once, for
// the first paragraph of its instance on that level, and again whenever a paragraph
// of the instance restarts the level.
func (counts *docxNumberCounts) next(numbering *docxNumbering, id, index int) *docxListCount {
	if counts.lists == nil {
		counts.lists, counts.used = make(map[int]*docxListCount), make(map[int]uint16)
	}
	instance := numbering.instances[id]
	list := counts.lists[instance.list]
	if list == nil {
		list = &docxListCount{}
		counts.lists[instance.list] = list
	}
	for i := range index {
		// A level above that has no paragraph yet is shown at its start and counts as
		// used, so its first paragraph gets the number after it.
		above := &list[i]
		if above.state == docxCounted || numbering.level(id, i) == nil {
			continue
		}
		above.shown = above.value
		if above.state == docxNeverCounted {
			above.shown = numbering.listStart(id, i)
		}
		above.value, above.state = numbering.start(id, i), docxCounted
	}
	count := &list[index]
	override, bit := instance.override(index), uint16(1)<<index
	switch {
	case override != nil && override.start >= 0 && counts.used[id]&bit == 0:
		count.value = override.start
	case count.state == docxNeverCounted:
		count.value = numbering.start(id, index)
	case count.state == docxCounted:
		count.value++
	}
	count.shown, count.state = count.value, docxCounted
	counts.used[id] |= bit
	for i := index + 1; i < docxNumberLevels; i++ {
		if numbering.restarts(id, i, index) {
			list[i].value, list[i].state = numbering.start(id, i), docxRestarted
		}
	}
	return list
}

// text returns the number of a paragraph as Word shows it before the paragraph. It
// is empty for a bullet, for a format or text that is not understood, and for a level
// that names one below it.
func (n *docxNumbering) text(id, index int, counts *docxListCount) string {
	level := n.level(id, index)
	if level.format == docxBullet || level.format == docxUnknownFormat || level.deepest > index {
		return ""
	}
	var number strings.Builder
	for rest := level.text; rest != ""; {
		named, ok := docxNamedLevel(rest)
		if !ok {
			number.WriteByte(rest[0])
			rest = rest[1:]
			continue
		}
		rest = rest[2:]
		part, ok := n.levelText(id, named, counts[named].shown, level.legal)
		if !ok {
			return ""
		}
		number.WriteString(part)
	}
	text := number.String()
	if utf8.RuneCountInString(text) > maxDOCXNumberRunes || strings.IndexFunc(text, isDOCXNumberRune) < 0 {
		return ""
	}
	return strings.Join(strings.Fields(text), " ")
}

func isDOCXNumberRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// levelText returns the number of one level for the text of another. A level
// without a number adds nothing. It reports false when the number is not known.
func (n *docxNumbering) levelText(id, index, value int, legal bool) (string, bool) {
	level := n.level(id, index)
	if level == nil || level.invalid {
		return "", false
	}
	format := level.format
	if format == docxNoNumber || format == docxBullet || level.deepest > index {
		return "", true
	}
	if legal && format != docxDecimalZero {
		format = docxDecimal
	}
	return docxNumberText(value, format)
}
