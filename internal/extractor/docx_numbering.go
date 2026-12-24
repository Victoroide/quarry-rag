package extractor

import (
	"context"
	"encoding/xml"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	docxNumberLevels = 9
	// Word allows at most this many level numbers in the text of a level, this
	// many characters in the finished number, and this start value.
	maxDOCXLevelNumbers = 9
	maxDOCXNumberRunes  = 31
	maxDOCXNumberStart  = 1<<15 - 1
)

type docxNumberFormat uint8

const (
	docxDecimal docxNumberFormat = iota // Also of a level without a format.
	docxDecimalZero
	docxUpperLetter
	docxLowerLetter
	docxUpperRoman
	docxLowerRoman
	docxNoNumber // The level shows its text but has no number.
	docxBullet
	docxUnknownFormat
)

var docxNumberFormats = map[string]docxNumberFormat{
	"decimal":     docxDecimal,
	"decimalZero": docxDecimalZero,
	"upperLetter": docxUpperLetter,
	"lowerLetter": docxLowerLetter,
	"upperRoman":  docxUpperRoman,
	"lowerRoman":  docxLowerRoman,
	"none":        docxNoNumber,
	"bullet":      docxBullet,
}

// docxLevel defines one level of a list. Levels are counted from zero. A paragraph
// of a level before restart makes it start again. deepest is the last level that its
// text names, or -1.
type docxLevel struct {
	text    string
	style   string // The paragraph style linked to the level.
	start   int
	restart int
	deepest int
	format  docxNumberFormat
	legal   bool // Shows the numbers of all levels as decimals.
	invalid bool
}

// docxList is an abstract numbering definition. One without levels can name the
// numbering style that holds them.
type docxList struct {
	levels [docxNumberLevels]*docxLevel
	link   string
}

// docxListLevel names a level of a list.
type docxListLevel struct{ list, level int }

// docxInstance is a numbering instance, which a paragraph names by its numId. All
// instances of a list share its counters.
type docxInstance struct {
	list      int
	overrides []docxLevelOverride
}

// docxLevelOverride changes one level for one instance. A start of -1 is absent.
type docxLevelOverride struct {
	index, start int
	level        *docxLevel
}

// docxNumbering holds the numbering part. The zero value numbers nothing.
type docxNumbering struct {
	lists     map[int]*docxList
	instances map[int]docxInstance
	linked    map[string]bool          // Paragraph styles that a level is linked to.
	owners    map[docxListLevel]string // The first style that uses a level without a link.
}

// docxNumberProperties are the numbering properties of a paragraph or a style.
// Each of them can be absent.
type docxNumberProperties struct {
	id, level       int
	hasID, hasLevel bool
}

// set reads a numId or ilvl element. A malformed value counts as absent.
func (properties *docxNumberProperties) set(element xml.StartElement) {
	value, ok := docxNumberValue(element, "val")
	switch element.Name.Local {
	case "numId":
		properties.id, properties.hasID = value, ok
	case "ilvl":
		properties.level, properties.hasLevel = value, ok
	}
}

// over returns the properties with those of the base where they are absent.
func (properties docxNumberProperties) over(base docxNumberProperties) docxNumberProperties {
	if !properties.hasID {
		properties.id, properties.hasID = base.id, base.hasID
	}
	if !properties.hasLevel {
		properties.level, properties.hasLevel = base.level, base.hasLevel
	}
	return properties
}

func docxNumberValue(element xml.StartElement, attribute string) (int, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(docxAttr(element, attribute, isDOCXWordNamespace)), 10, 32)
	if err != nil || value < 0 {
		return 0, false
	}
	return int(value), true
}

// readNumbering reads the numbering part after the styles. A part that is missing,
// cannot be read or leaves too little of the XML limit for the stories numbers
// nothing and does not fail the document. Only a context error is returned.
func (p *docxPackage) readNumbering(ctx context.Context, main string, relationships docxRelationships) error {
	if p.withoutNumbers {
		return nil
	}
	name, err := relationships.implicit(main, "numbering")
	if err != nil {
		return ctx.Err()
	}
	if relationships.byKind == nil && main == docxDefaultMainPart {
		name = "word/numbering.xml"
	}
	part, err := p.part(name)
	if err != nil || part == nil || !p.leavesRoomForStories(part.UncompressedSize64, main, relationships) {
		return ctx.Err()
	}
	parser := docxNumberingParser{numbering: docxNumbering{
		lists:     make(map[int]*docxList),
		instances: make(map[int]docxInstance),
		linked:    make(map[string]bool),
		owners:    make(map[docxListLevel]string),
	}}
	markup := docxMarkup{visit: parser.visit, understands: understandsDOCXMarkup}
	err = readDOCXPart(part, &p.work, maxDocumentXMLBytes, func(r io.Reader) error {
		return readDOCXXML(ctx, r, "numbering", isDOCXWordNamespace, markup.token)
	})
	if err == nil {
		p.numbering = parser.numbering
		p.numbering.followStyles(&p.styles)
		p.numbering.findOwners(&p.styles)
	}
	return ctx.Err()
}

// leavesRoomForStories reports whether the stories still fit into the XML limit
// after a part of the given size.
func (p *docxPackage) leavesRoomForStories(size uint64, main string, relationships docxRelationships) bool {
	names := map[string]bool{main: true}
	if relationships.byKind == nil {
		names["word/footnotes.xml"], names["word/endnotes.xml"] = true, true
	}
	for _, kind := range []string{"footnotes", "endnotes", "header", "footer", "comments"} {
		for _, link := range relationships.byKind[kind] {
			if target, err := resolveDOCXTarget(main, link.target); err == nil {
				names[target] = true
			}
		}
	}
	room := maxDOCXXMLWorkBytes - p.work
	if size > room {
		return false
	}
	room -= size
	for name := range names {
		if part := p.parts[name]; part != nil {
			if part.UncompressedSize64 > room {
				return false
			}
			room -= part.UncompressedSize64
		}
	}
	return true
}

// followStyles gives each list that names a numbering style the levels of the list
// that this style uses. That list must have levels of its own.
func (n *docxNumbering) followStyles(styles *docxStyles) {
	for _, list := range n.lists {
		if list.link == "" {
			continue
		}
		style := styles.byKey[docxStyleKey{"numbering", list.link}]
		instance, exists := n.instances[style.number.id]
		if source := n.lists[instance.list]; exists && source != nil && source.link == "" {
			list.levels = source.levels
		}
	}
}

// findOwners gives each level without a link the first style of the sheet that names
// its list and uses it. A style based on one that has a link gets no number from such a
// level, so it does not take the level from others.
func (n *docxNumbering) findOwners(styles *docxStyles) {
	for _, id := range styles.numbered {
		number, linked := styles.numbering(id, n.linked)
		level := n.level(number.id, number.level)
		if level == nil || level.style != "" || linked != "" {
			continue
		}
		place := docxListLevel{n.instances[number.id].list, number.level}
		if _, owned := n.owners[place]; !owned {
			n.owners[place] = id
			styles.setOwner(id)
		}
	}
}

// level returns the definition of a level for an instance, or nil.
func (n *docxNumbering) level(id, index int) *docxLevel {
	instance, exists := n.instances[id]
	if !exists || index < 0 || index >= docxNumberLevels {
		return nil
	}
	if override := instance.override(index); override != nil && override.level != nil {
		return override.level
	}
	if list := n.lists[instance.list]; list != nil {
		return list.levels[index]
	}
	return nil
}

func (instance docxInstance) override(index int) *docxLevelOverride {
	for i := range instance.overrides {
		if instance.overrides[i].index == index {
			return &instance.overrides[i]
		}
	}
	return nil
}

// restarts reports whether a paragraph of the level used makes the level at index
// start again. As in Word, only the list sets this and not an override.
func (n *docxNumbering) restarts(id, index, used int) bool {
	if list := n.lists[n.instances[id].list]; list != nil && list.levels[index] != nil {
		return used < list.levels[index].restart
	}
	return used < index
}

// start returns the number at which a level starts for an instance.
func (n *docxNumbering) start(id, index int) int {
	if override := n.instances[id].override(index); override != nil && override.start >= 0 {
		return override.start
	}
	return n.listStart(id, index)
}

// listStart returns the number at which a level starts in the list itself. As in
// Word, the start of a level that replaces one of the list does not count.
func (n *docxNumbering) listStart(id, index int) int {
	if list := n.lists[n.instances[id].list]; list != nil && list.levels[index] != nil {
		return list.levels[index].start
	}
	if level := n.level(id, index); level != nil {
		return level.start
	}
	return 0
}

// resolve returns the numbering of a paragraph from its own properties and those of
// its style, or of the default style when it names none that exists. As in Word, a
// style gives a number only when the level is linked to the nearest linked style of
// its chain. When neither has a link, the level must have no owner or the nearest
// owner of the chain.
func (n *docxNumbering) resolve(styles *docxStyles, style string, own docxNumberProperties) docxNumberProperties {
	if _, exists := styles.byKey[docxStyleKey{"paragraph", style}]; !exists {
		style = styles.defaultParagraph
	}
	inherited, linked := styles.numbering(style, n.linked)
	if inherited.id == 0 {
		return own.over(inherited)
	}
	level := n.level(inherited.id, inherited.level)
	owner, owned := n.owners[docxListLevel{n.instances[inherited.id].list, inherited.level}]
	if level == nil || level.style != linked || owned && owner != styles.owner(style) {
		return own
	}
	return own.over(inherited)
}

// docxNumberingParser reads the lists and their instances.
type docxNumberingParser struct {
	numbering docxNumbering
	path      docxElementPath
	list      *docxList
	id        int
	instance  *docxInstance
	override  *docxLevelOverride
	level     *docxLevel
}

func (p *docxNumberingParser) visit(token xml.Token, depth int) error {
	switch element := token.(type) {
	case xml.StartElement:
		p.path[depth-1] = element.Name
		if isDOCXWordNamespace(element.Name.Space) {
			p.start(element, depth)
		}
	case xml.EndElement:
		switch {
		case p.level != nil && docxElementIs(element.Name, "lvl"):
			if p.level.style != "" {
				p.numbering.linked[p.level.style] = true
			}
			p.level = nil
		case p.override != nil && depth == 3:
			p.instance.addOverride(*p.override)
			p.override = nil
		case p.instance != nil && depth == 2:
			p.numbering.instances[p.id] = *p.instance
			p.instance = nil
		case depth == 2:
			p.list = nil
		}
	}
	return nil
}

func (p *docxNumberingParser) start(element xml.StartElement, depth int) {
	switch {
	case p.level != nil:
		if p.path.within(depth, "abstractNum", "lvl") || p.path.within(depth, "num", "lvlOverride", "lvl") {
			p.level.set(element)
		}
	case depth == 2 && element.Name.Local == "abstractNum":
		if id, ok := docxNumberValue(element, "abstractNumId"); ok {
			p.list = &docxList{}
			p.numbering.lists[id] = p.list
		}
	case depth == 2 && element.Name.Local == "num":
		// The value 0 stands for no list, so an instance with it is never used.
		if id, ok := docxNumberValue(element, "numId"); ok && id != 0 {
			p.id, p.instance = id, &docxInstance{list: -1}
		}
	case p.list != nil && depth == 3:
		switch element.Name.Local {
		case "numStyleLink":
			p.list.link = docxAttr(element, "val", isDOCXWordNamespace)
		case "lvl":
			if index, ok := docxLevelIndex(element); ok {
				p.level = &docxLevel{restart: index, deepest: -1}
				p.list.levels[index] = p.level
			}
		}
	case p.instance != nil && depth == 3:
		switch element.Name.Local {
		case "abstractNumId":
			if id, ok := docxNumberValue(element, "val"); ok {
				p.instance.list = id
			}
		case "lvlOverride":
			if index, ok := docxLevelIndex(element); ok {
				p.override = &docxLevelOverride{index: index, start: -1}
			}
		}
	case p.override != nil && depth == 4:
		switch element.Name.Local {
		case "startOverride":
			if start, ok := docxNumberValue(element, "val"); ok && start <= maxDOCXNumberStart {
				p.override.start = start
			}
		case "lvl":
			p.level = &docxLevel{restart: p.override.index, deepest: -1}
			p.override.level = p.level
		}
	}
}

func docxLevelIndex(element xml.StartElement) (int, bool) {
	index, ok := docxNumberValue(element, "ilvl")
	return index, ok && index < docxNumberLevels
}

func (instance *docxInstance) addOverride(override docxLevelOverride) {
	if previous := instance.override(override.index); previous != nil {
		*previous = override
		return
	}
	instance.overrides = append(instance.overrides, override)
}

// set reads a property of the level. One that cannot be understood makes the level
// invalid, since a wrong number is worse than none.
func (level *docxLevel) set(element xml.StartElement) {
	switch element.Name.Local {
	case "start":
		start, ok := docxNumberValue(element, "val")
		level.start, level.invalid = start, level.invalid || !ok || start > maxDOCXNumberStart
	case "numFmt":
		format, known := docxNumberFormats[docxAttr(element, "val", isDOCXWordNamespace)]
		if !known {
			format = docxUnknownFormat
		}
		level.format = format
	case "lvlRestart":
		// The value is the last level, counted from one, that restarts this one.
		if last, ok := docxNumberValue(element, "val"); ok {
			level.restart = last
		}
	case "isLgl":
		level.legal = docxToggleValue(element, "val") == docxToggleOn
	case "pStyle":
		level.style = docxAttr(element, "val", isDOCXWordNamespace)
	case "lvlText":
		level.setText(docxAttr(element, "val", isDOCXWordNamespace))
	}
}

// setText stores the text of the level with its names of levels, %1 to %9. A text
// that Word does not accept is not kept.
func (level *docxLevel) setText(text string) {
	names, deepest := 0, -1
	for i := range len(text) {
		if index, ok := docxNamedLevel(text[i:]); ok {
			names++
			deepest = max(deepest, index)
		}
	}
	if names > maxDOCXLevelNumbers || utf8.RuneCountInString(text)-2*names > maxDOCXNumberRunes {
		level.text, level.deepest, level.invalid = "", -1, true
		return
	}
	level.text, level.deepest = text, deepest
}

// docxNamedLevel returns the level that text names at its start.
func docxNamedLevel(text string) (int, bool) {
	if len(text) < 2 || text[0] != '%' || text[1] < '1' || text[1] > '9' {
		return 0, false
	}
	return int(text[1] - '1'), true
}

// docxNumberText formats a number. Letters repeat after the alphabet, so 27 is aa.
// It reports false for a number that the format cannot show in the space of a
// finished number.
func docxNumberText(value int, format docxNumberFormat) (string, bool) {
	switch format {
	case docxDecimal:
		return strconv.Itoa(value), true
	case docxDecimalZero:
		if value < 10 {
			return "0" + strconv.Itoa(value), true
		}
		return strconv.Itoa(value), true
	case docxUpperLetter, docxLowerLetter:
		if value < 1 || value > 26*maxDOCXNumberRunes {
			return "", false
		}
		first := 'A'
		if format == docxLowerLetter {
			first = 'a'
		}
		return strings.Repeat(string(first+rune((value-1)%26)), (value-1)/26+1), true
	case docxUpperRoman, docxLowerRoman:
		if value < 1 || value >= 1000*(maxDOCXNumberRunes+1) {
			return "", false
		}
		text := docxRoman(value)
		if format == docxLowerRoman {
			text = strings.ToLower(text)
		}
		return text, true
	}
	return "", false
}

func docxRoman(value int) string {
	var text strings.Builder
	for _, numeral := range []struct {
		value int
		text  string
	}{
		{1000, "M"}, {900, "CM"}, {500, "D"}, {400, "CD"}, {100, "C"}, {90, "XC"},
		{50, "L"}, {40, "XL"}, {10, "X"}, {9, "IX"}, {5, "V"}, {4, "IV"}, {1, "I"},
	} {
		for ; value >= numeral.value; value -= numeral.value {
			text.WriteString(numeral.text)
		}
	}
	return text.String()
}
