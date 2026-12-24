package extractor

import (
	"cmp"
	"encoding/xml"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// slideShape is an open or finished shape of a slide with the range of its paragraphs.
type slideShape struct {
	depth, start, end int
	title, body       bool
	text              bool // Its text has begun.
}

type slideStoryKind uint8

const (
	slideStory   slideStoryKind = iota
	notesStory                  // Only the body of the notes is read.
	diagramStory                // The shapes of a diagram are its points.
)

const (
	chartRelationship   = "chart"
	diagramRelationship = "diagramData"
)

// slideGraphic refers to the part of a chart or diagram by its relationship.
type slideGraphic struct{ kind, id string }

// slideVisitor hands the text of a slide, its notes or a diagram to the reader of Word stories,
// which writes tables, scripts and equations. It gives the text elements of DrawingML
// their Word names and leaves out what the slide does not show as its own content.
type slideVisitor struct {
	kind     slideStoryKind
	hidden   bool           // The whole slide.
	graphics []slideGraphic // Each once, in the order of the slide.
	named    map[slideGraphic]bool

	story    docxStoryParser
	refs     docxStoryReferences
	text     docxText
	numbers  slideNumbers
	symbol   string       // The symbol font of the open run.
	shapes   []slideShape // The open ones, the outermost first.
	finished []slideShape // The outermost ones that have text.

	skipDepth int  // Of the element that is left out, or zero.
	skipOpen  bool // The story reader has seen the start of that element.
}

func newSlideVisitor(kind slideStoryKind, textBytes int) *slideVisitor {
	v := &slideVisitor{kind: kind, refs: docxStoryReferences{stories: docxBody}, text: docxText{textBytes: textBytes}}
	v.story = docxStoryParser{
		root: "document", refs: &v.refs, text: &v.text, capture: true,
		styles: &docxStyles{}, numbering: &docxNumbering{}, counts: []*docxNumberCounts{{}},
	}
	return v
}

func wordName(local string) xml.Name { return xml.Name{Space: docxWordNamespace, Local: local} }

// wordNameOf returns the Word element whose rules apply to an element of a slide. The
// text of a shape is a text box, so its paragraphs stay apart from those of a table
// around it.
func wordNameOf(name xml.Name, depth int) xml.Name {
	switch {
	case depth == 1:
		return wordName("document")
	case depth == 2 && (name.Local == "cSld" || name.Local == "ptLst"):
		return wordName("body")
	case isDOCXWordNamespace(name.Space):
		return xml.Name{Local: name.Local} // Word elements have no meaning in a slide.
	case isPresentationNamespace(name.Space) && name.Local == "txBody", isDiagramNamespace(name.Space) && name.Local == "t":
		return wordName("txbxContent")
	case isDrawingNamespace(name.Space):
		switch name.Local {
		case "p", "r", "t", "tbl", "tr", "tc", "rPr":
			return wordName(name.Local)
		case "fld", "br":
			return wordName("r")
		}
	}
	return name
}

func (v *slideVisitor) visit(token xml.Token, depth int) error {
	if element, ok := token.(xml.EndElement); ok {
		return v.end(element, depth)
	}
	if v.skipDepth > 0 {
		return nil
	}
	switch element := token.(type) {
	case xml.StartElement:
		// A line break and a script give the story reader one level more than the file has.
		if depth >= maxDOCXXMLDepth {
			return fmt.Errorf("XML exceeds maximum depth of %d", maxDOCXXMLDepth)
		}
		return v.start(element, depth)
	case xml.CharData:
		if v.symbol != "" {
			element = slideSymbols(v.symbol, element)
		}
		return v.story.visit(element, depth)
	}
	return nil
}

func (v *slideVisitor) start(element xml.StartElement, depth int) error {
	name := element.Name
	renamed := xml.StartElement{Name: wordNameOf(name, depth), Attr: element.Attr}
	var child *xml.StartElement
	skip := 0
	var err error
	switch {
	case depth == 1:
		show := plainAttr(element, "show")
		v.hidden = show == "0" || show == "false"
	case depth == 2 && (v.hidden || renamed.Name != wordName("body")):
		skip = depth
	case isPresentationNamespace(name.Space):
		skip, err = v.startShape(element, depth)
	case isDrawingNamespace(name.Space):
		skip, child = v.startText(element, depth)
	case isDiagramNamespace(name.Space):
		skip, err = v.startDiagram(element, depth)
	case isChartNamespace(name.Space) && name.Local == "chart":
		v.addGraphic(chartRelationship, docxAttr(element, "id", isDOCXOfficeNamespace))
	}
	if err != nil {
		return err
	}
	if skip != 0 {
		v.skipDepth, v.skipOpen = skip, skip < depth
		return nil
	}
	if err = v.story.visit(renamed, depth); err != nil || child == nil {
		return err
	}
	err = v.story.visit(*child, depth+1)
	return cmp.Or(err, v.story.visit(xml.EndElement{Name: child.Name}, depth+1))
}

func plainAttr(element xml.StartElement, name string) string {
	return docxAttr(element, name, func(namespace string) bool { return namespace == "" })
}

func isXMLTrue(value string) bool { return value == "1" || value == "true" }

// startShape returns the depth of what the element makes invisible, or zero.
func (v *slideVisitor) startShape(element xml.StartElement, depth int) (int, error) {
	switch element.Name.Local {
	case "sp", "pic", "graphicFrame", "grpSp", "cxnSp":
		v.shapes = append(v.shapes, slideShape{depth: depth, start: len(v.text.paragraphs)})
	case "cNvPr":
		if len(v.shapes) == 0 {
			return 0, nil // Of the shape tree itself.
		}
		shape, err := v.untouchedShape(depth)
		if err != nil || !isXMLTrue(plainAttr(element, "hidden")) {
			return 0, err
		}
		return shape.depth, nil
	case "ph":
		shape, err := v.untouchedShape(depth)
		if err != nil {
			return 0, err
		}
		switch plainAttr(element, "type") {
		case "dt", "ftr", "sldNum", "hdr":
			return shape.depth, nil
		case "title", "ctrTitle":
			shape.title = true
		case "body":
			shape.body = true
		}
	case "txBody":
		if v.kind == notesStory && (len(v.shapes) == 0 || !v.shapes[len(v.shapes)-1].body) {
			return depth, nil
		}
		v.beginText()
		v.numbers = slideNumbers{}
	}
	return 0, nil
}

// addGraphic keeps each reference once. Every one is looked up among all relationships
// with its ID, so repeated references and repeated IDs would multiply.
func (v *slideVisitor) addGraphic(kind, id string) {
	graphic := slideGraphic{kind, id}
	if v.named[graphic] {
		return
	}
	if v.named == nil {
		v.named = make(map[slideGraphic]bool)
	}
	v.named[graphic] = true
	v.graphics = append(v.graphics, graphic)
}

// startDiagram reads the reference to a diagram in a slide, and its points in its own
// part. It returns the depth of what is not the text of a person, or zero.
func (v *slideVisitor) startDiagram(element xml.StartElement, depth int) (int, error) {
	switch element.Name.Local {
	case "relIds":
		if v.kind == slideStory {
			v.addGraphic(diagramRelationship, docxAttr(element, "dm", isDOCXOfficeNamespace))
		}
	case "pt":
		switch plainAttr(element, "type") {
		case "", "node", "asst":
			v.shapes = append(v.shapes, slideShape{depth: depth, start: len(v.text.paragraphs)})
		default:
			return depth, nil // The document, its transitions and what the layout adds.
		}
	case "prSet":
		shape, err := v.untouchedShape(depth)
		if err != nil || !isXMLTrue(plainAttr(element, "phldr")) {
			return 0, err
		}
		return shape.depth, nil // The program shows a sample text here.
	case "t":
		v.beginText()
		v.numbers = slideNumbers{}
	}
	return 0, nil
}

// untouchedShape returns the innermost shape for a property of it at the given depth. As
// the schema orders, a property comes before the text of its shape, at most three levels
// below it and only inside elements of PresentationML. Otherwise the story reader would
// keep what it has opened in the shape, such as a run or an equation.
func (v *slideVisitor) untouchedShape(depth int) (*slideShape, error) {
	last := len(v.shapes) - 1
	if last < 0 || v.shapes[last].text || depth > v.shapes[last].depth+3 ||
		slices.ContainsFunc(v.story.elements[v.shapes[last].depth:depth-1], func(name xml.Name) bool { return !isPresentationNamespace(name.Space) }) {
		return nil, errors.New("shape properties outside a shape or after its text")
	}
	return &v.shapes[last], nil
}

func (v *slideVisitor) beginText() {
	for i := range v.shapes {
		v.shapes[i].text = true
	}
}

// startText returns the depth of what the element makes invisible, or zero, and the
// child that the Word reader expects in place of an attribute or of the element itself.
func (v *slideVisitor) startText(element xml.StartElement, depth int) (skip int, child *xml.StartElement) {
	parent, grandparent := v.story.elements[depth-2], v.story.elements[max(depth-3, 0)]
	switch element.Name.Local {
	case "tbl":
		v.beginText()
	case "tc":
		if isXMLTrue(plainAttr(element, "hMerge")) || isXMLTrue(plainAttr(element, "vMerge")) {
			return depth, nil
		}
		v.numbers = slideNumbers{}
	case "p":
		v.beginText()
		v.numbers.open(len(v.text.paragraphs))
	case "pPr":
		if docxElementIs(parent, "p") {
			v.numbers.level, _ = strconv.Atoi(plainAttr(element, "lvl"))
		}
	case "buAutoNum":
		if docxElementIs(grandparent, "p") {
			v.numbers.scheme, v.numbers.first = plainAttr(element, "type"), plainAttr(element, "startAt")
		}
	case "r":
		v.symbol = ""
	case "sym", "latin":
		if font := plainAttr(element, "typeface"); font == "Symbol" || font == "Wingdings" {
			v.symbol = font
		}
	case "fld":
		v.symbol = ""
		if kind := plainAttr(element, "type"); kind == "slidenum" || strings.HasPrefix(kind, "datetime") {
			return depth, nil
		}
	case "br":
		return 0, &xml.StartElement{Name: wordName("br")}
	case "rPr":
		// The offset is a percentage: 30000 in transitional files, 30% in strict ones.
		offset := plainAttr(element, "baseline")
		align := "superscript"
		switch {
		case strings.Trim(offset, "+-0.%") == "":
			return 0, nil
		case strings.HasPrefix(offset, "-"):
			align = "subscript"
		}
		return 0, &xml.StartElement{Name: wordName("vertAlign"), Attr: []xml.Attr{{Name: wordName("val"), Value: align}}}
	}
	return 0, nil
}

func (v *slideVisitor) end(element xml.EndElement, depth int) error {
	if v.skipDepth > 0 {
		if depth != v.skipDepth {
			return nil
		}
		v.skipDepth = 0
		if !v.skipOpen {
			return nil
		}
	}
	name := wordNameOf(element.Name, depth)
	if err := v.story.visit(xml.EndElement{Name: name}, depth); err != nil {
		return err
	}
	if docxElementIs(name, "p") {
		if err := v.numbers.close(&v.text); err != nil {
			return err
		}
	}
	last := len(v.shapes) - 1
	if last < 0 || v.shapes[last].depth != depth {
		return nil
	}
	shape := v.shapes[last]
	v.shapes = v.shapes[:last]
	shape.end = len(v.text.paragraphs)
	if last == 0 && shape.end > shape.start {
		v.finished = append(v.finished, shape)
	}
	return nil
}

// split returns the text of the title and that of all other shapes. These keep the order
// of the file, which ECMA-376 Part 1, 19.3.1.45, makes the navigation order.
func (v *slideVisitor) split() (title, body string) {
	var titles, others []string
	for _, shape := range v.finished {
		text := strings.TrimLeft(strings.Join(v.text.paragraphs[shape.start:shape.end], ""), "\n\t")
		if shape.title {
			titles = append(titles, text)
		} else {
			others = append(others, text)
		}
	}
	return strings.Join(titles, docxParagraphBreak), strings.Join(others, docxParagraphBreak)
}

// slideSymbols writes the characters that a symbol font shows for the private characters
// of a run. The font leaves the letters of the run as they are.
func slideSymbols(font string, text []byte) []byte {
	return []byte(strings.Map(func(r rune) rune {
		if r >= 0xf000 && r <= 0xf0ff {
			return parseWordSymbol(font, strconv.FormatInt(int64(r), 16))
		}
		return r
	}, string(text)))
}
