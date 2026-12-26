package extractor

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// odfLevels is the number of levels of a list or of the headings.
const odfLevels = 10

// maxODFNumberBytes bounds the text before and after the number of a level: the number of a
// paragraph has at most maxDOCXNumberRunes characters.
const maxODFNumberBytes = maxDOCXNumberRunes * utf8.UTFMax

// maxODFStyleChain bounds the styles that are followed from a style to its parents.
const maxODFStyleChain = 16

// odfStyle holds what the readers ask of a style, except for hidden text, which is kept as in
// Word files.
type odfStyle struct {
	parent, listName string        // Empty after they have been looked up.
	above            *odfStyle     // The style that parent names.
	list             *odfListStyle // The one that listName names.

	listSet    bool // Also an empty name: the paragraph is in no list.
	alignSet   bool
	align      wordAlign // Raised or lowered text.
	noDisplay  bool      // A table that is not shown.
	zeroLength bool      // A row without height or a column without width.
}

// odfLevel describes one level of a list or of the headings.
type odfLevel struct {
	format         string
	prefix, suffix string
	start, display int
}

type odfListStyle struct {
	levels  [odfLevels + 1]odfLevel
	counter odfCounter // Of the lists of the style, which can continue each other.
}

// odfStyles are the styles of the common and the automatic styles of a file.
type odfStyles struct {
	styles  map[docxStyleKey]*odfStyle
	lists   map[string]*odfListStyle
	outline *odfListStyle
	hidden  docxStyles // Styles that hide text, which a child style can show again.

	outlineName string
}

func newODFStyles() odfStyles {
	return odfStyles{
		styles: make(map[docxStyleKey]*odfStyle),
		lists:  make(map[string]*odfListStyle),
		hidden: docxStyles{byKey: make(map[docxStyleKey]docxStyle)},
	}
}

func (s *odfStyles) count() int { return len(s.styles) + len(s.lists) }

// find returns the style of a family, or nil.
func (s *odfStyles) find(family, name string) *odfStyle {
	return s.styles[docxStyleKey{family, name}]
}

// listStyle returns the list style with a name, or nil. The numbering of the headings is one of
// them: a file names it where a heading stands in a list.
func (s *odfStyles) listStyle(name string) *odfListStyle {
	if s.outline != nil && name == s.outlineName {
		return s.outline
	}
	return s.lists[name]
}

// hidesText reports whether a style of text or of a paragraph hides what it holds.
func (s *odfStyles) hidesText(family, name string) bool {
	return name != "" && s.hidden.hides(family, name)
}

// resolve returns the style of a family, or the first style that it is based on, for which pick
// holds. Each name of a parent is looked up once, because a name can be as long as the file.
func (s *odfStyles) resolve(family, name string, pick func(*odfStyle) bool) *odfStyle {
	style := s.find(family, name)
	for range maxODFStyleChain {
		if style == nil || pick(style) {
			return style
		}
		if style.parent != "" {
			style.above, style.parent = s.find(family, style.parent), ""
		}
		style = style.above
	}
	return nil
}

// listOf returns the list style that a paragraph style, or the style that it is based on, names.
// It reports false if no style names one, and nil with true if it puts its paragraphs in no list.
func (s *odfStyles) listOf(name string) (*odfListStyle, bool) {
	style := s.resolve("paragraph", name, func(st *odfStyle) bool { return st.listSet })
	if style == nil {
		return nil, false
	}
	if style.listName != "" {
		style.list, style.listName = s.listStyle(style.listName), ""
	}
	return style.list, true
}

// alignOf returns whether a style of text raises or lowers it, and false if it says nothing.
func (s *odfStyles) alignOf(name string) (wordAlign, bool) {
	if style := s.resolve("text", name, func(st *odfStyle) bool { return st.alignSet }); style != nil {
		return style.align, true
	}
	return wordBaseline, false
}

// read reads a part of a file for its styles: the common styles and the automatic styles.
func (s *odfStyles) read(ctx context.Context, p *odfPackage, name, root string) error {
	if part, err := p.pkg.part(name); part == nil {
		return err
	}
	walk := odfWalk{styleReader: odfStyleReader{styles: s}, first: 1 << 30}
	return p.readPart(ctx, name, odfNSOffice, root, maxDocumentXMLBytes, walk.visit)
}

// odfStyleReader reads the styles that stand below the root of a part.
type odfStyleReader struct {
	styles *odfStyles
	style  *odfStyle
	key    docxStyleKey
	list   *odfListStyle
}

func (r *odfStyleReader) visit(token xml.Token, depth int) error {
	switch element := token.(type) {
	case xml.StartElement:
		return r.start(element, depth)
	case xml.EndElement:
		if depth == 3 {
			r.style, r.list = nil, nil
		}
	}
	return nil
}

func (r *odfStyleReader) start(element xml.StartElement, depth int) error {
	switch depth {
	case 3:
		return r.open(element)
	case 4:
		r.property(element)
	}
	return nil
}

func (r *odfStyleReader) open(element xml.StartElement) error {
	s := r.styles
	name := odfAttr(element, odfNSStyle, "name")
	isStyle := element.Name.Space == odfNSStyle && element.Name.Local == "style"
	isList := isText(element.Name, "list-style")
	if (isStyle || isList) && s.count() >= maxODFStyles {
		return errors.New("too many styles")
	}
	switch {
	case isStyle:
		r.style = &odfStyle{parent: odfAttr(element, odfNSStyle, "parent-style-name")}
		for _, attr := range element.Attr {
			if attr.Name.Space == odfNSStyle && attr.Name.Local == "list-style-name" {
				r.style.listName, r.style.listSet = attr.Value, true
			}
		}
		r.key = docxStyleKey{odfAttr(element, odfNSStyle, "family"), name}
		s.styles[r.key] = r.style
		s.hidden.byKey[r.key] = docxStyle{base: r.style.parent}
	case isList:
		r.list = &odfListStyle{}
		s.lists[name] = r.list
	case isText(element.Name, "outline-style"):
		r.list = &odfListStyle{}
		s.outline, s.outlineName = r.list, cmp.Or(name, "Outline")
	}
	return nil
}

// property reads a child of a style, or a level of a list.
func (r *odfStyleReader) property(element xml.StartElement) {
	local := element.Name.Local
	switch {
	case r.list != nil && element.Name.Space == odfNSText && (strings.HasPrefix(local, "list-level-style-") || local == "outline-level-style"):
		r.level(element)
	case r.style == nil || element.Name.Space != odfNSStyle:
	case local == "text-properties":
		r.position(odfAttr(element, odfNSStyle, "text-position"))
		if display := odfAttr(element, odfNSText, "display"); display != "" {
			style := r.styles.hidden.byKey[r.key]
			style.hidden = docxToggleOff
			if display == "none" {
				style.hidden = docxToggleOn
			}
			r.styles.hidden.byKey[r.key] = style
		}
	case local == "table-properties":
		r.style.noDisplay = odfAttr(element, odfNSTable, "display") == "false"
	case local == "table-row-properties":
		r.style.zeroLength = isZero(odfAttr(element, odfNSStyle, "row-height"))
	case local == "table-column-properties":
		r.style.zeroLength = isZero(odfAttr(element, odfNSStyle, "column-width"))
	}
}

// position reads the raised or lowered state of a style: super, sub, or a percent of the height of the
// font, above 0 for raised and below for lowered.
func (r *odfStyleReader) position(value string) {
	first, _, _ := strings.Cut(strings.TrimSpace(value), " ")
	percent, err := strconv.ParseFloat(strings.TrimSuffix(first, "%"), 64)
	switch {
	case first == "":
		return
	case first == "super" || err == nil && percent > 0:
		r.style.align = wordSuperscript
	case first == "sub" || err == nil && percent < 0:
		r.style.align = wordSubscript
	}
	r.style.alignSet = true
}

// isZero reports whether a length such as 0cm is 0. A length that is no number is not.
func isZero(length string) bool {
	number, err := strconv.ParseFloat(strings.TrimRightFunc(strings.TrimSpace(length), func(r rune) bool { return unicode.IsLetter(r) || r == '%' }), 64)
	return err == nil && number == 0
}

func (r *odfStyleReader) level(element xml.StartElement) {
	at, err := strconv.Atoi(odfAttr(element, odfNSText, "level"))
	if err != nil || at < 1 || at > odfLevels {
		return
	}
	level := odfLevel{
		format:  odfAttr(element, odfNSStyle, "num-format"),
		prefix:  odfAttr(element, odfNSStyle, "num-prefix"),
		suffix:  odfAttr(element, odfNSStyle, "num-suffix"),
		start:   1,
		display: 1,
	}
	if len(level.prefix) > maxODFNumberBytes || len(level.suffix) > maxODFNumberBytes {
		level.format = "" // No number can be so long: the level shows none, and a paragraph does not build it.
	}
	if n, err := strconv.Atoi(odfAttr(element, odfNSText, "start-value")); err == nil {
		level.start = n
	}
	if n, err := strconv.Atoi(odfAttr(element, odfNSText, "display-levels")); err == nil && n >= 1 {
		level.display = min(n, at)
	}
	r.list.levels[at] = level
}
