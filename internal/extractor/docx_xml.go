package extractor

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
)

var (
	docxWordNamespace          = wordprocessingml.Word
	docxStrictNamespace        = wordprocessingml.StrictWord
	docxCompatibilityNamespace = wordprocessingml.Compatibility
)

const maxDOCXXMLDepth = 256

func readDOCXXML(ctx context.Context, r io.Reader, root string, namespaceOK func(string) bool, visit func(xml.Token, int, map[string]string) error) error {
	source, encoding := docxXMLSource(ctx, r)
	decoder := xml.NewDecoder(source)
	decoder.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		if !encoding.matches(label) {
			return nil, errors.New("XML encoding declaration disagrees with part encoding")
		}
		return input, nil
	}
	scope := docxXMLScope{namespaces: map[string]string{"xml": wordprocessingml.XML}}
	frames := make([]docxXMLFrame, 0, maxDOCXXMLDepth)
	seenRoot, first := false, true
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := decoder.RawToken()
		if errors.Is(err, io.EOF) {
			if !seenRoot || len(frames) != 0 {
				return fmt.Errorf("incomplete %s XML", root)
			}
			return ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("parse XML: %w", err)
		}
		switch element := token.(type) {
		case xml.StartElement:
			if len(frames) == maxDOCXXMLDepth {
				return fmt.Errorf("XML exceeds maximum depth of %d", maxDOCXXMLDepth)
			}
			rawName, bindingStart := element.Name, len(scope.bindings)
			element, err = scope.start(element)
			if err != nil {
				return err
			}
			if len(frames) == 0 {
				if seenRoot || element.Name.Local != root || !namespaceOK(element.Name.Space) {
					return fmt.Errorf("expected a single %s XML root", root)
				}
				seenRoot = true
			}
			frames = append(frames, docxXMLFrame{raw: rawName, expanded: element.Name, bindingStart: bindingStart})
			token = element
		case xml.EndElement:
			if len(frames) == 0 {
				return fmt.Errorf("unexpected XML end element %v", element.Name)
			}
			last := len(frames) - 1
			frame := frames[last]
			if element.Name != frame.raw {
				return fmt.Errorf("unexpected XML end element %v", element.Name)
			}
			if err := visit(xml.EndElement{Name: frame.expanded}, len(frames), scope.namespaces); err != nil {
				return err
			}
			scope.restore(frame.bindingStart)
			frames[last] = docxXMLFrame{}
			frames = frames[:last]
			continue
		case xml.CharData:
			if len(frames) == 0 && len(bytes.Trim(element, " \t\r\n")) > 0 {
				return fmt.Errorf("unexpected text outside %s XML root", root)
			}
		case xml.Directive:
			return errors.New("XML directives are unsupported")
		case xml.ProcInst:
			if strings.EqualFold(element.Target, "xml") {
				if !first || element.Target != "xml" {
					return errors.New("unexpected XML declaration")
				}
				if err := validateDOCXXMLDeclaration(element.Inst, encoding); err != nil {
					return err
				}
			}
		}
		first = false
		if err := visit(token, len(frames), scope.namespaces); err != nil {
			return err
		}
	}
}

func isDOCXWordNamespace(namespace string) bool {
	return namespace == docxWordNamespace || namespace == docxStrictNamespace
}

func docxAttr(element xml.StartElement, local string, namespaceOK func(string) bool) string {
	for _, attr := range element.Attr {
		if attr.Name.Local == local && namespaceOK(attr.Name.Space) {
			return attr.Value
		}
	}
	return ""
}

// docxParagraphBreak separates paragraphs. A label stays on the line before
// the first paragraph of its block.
const docxParagraphBreak = "\n\n"

// docxCell identifies the innermost table row and cell around a paragraph. It
// is zero outside tables and inside text boxes.
type docxCell struct{ row, cell int }

// docxText collects the paragraphs of all stories, each with its leading
// separator. The row and cell counters span stories, so cells never collide.
type docxText struct {
	paragraphs    []string
	textBytes     int
	readableBytes int
	rows, cells   int
	last          docxCell
}

func (text *docxText) addBytes(n int) error {
	text.textBytes += n
	return checkTextLimit(text.textBytes)
}

// addParagraph adds a paragraph with its number. The number does not count as
// readable text.
func (text *docxText) addParagraph(number, value, label string, cell docxCell) error {
	separator := ""
	if len(text.paragraphs) > 0 {
		separator = docxParagraphBreak
		if label == "" && cell.row != 0 && cell.row == text.last.row && cell.cell != text.last.cell {
			separator = "\t"
		}
	}
	if text.readableBytes > 0 && value != "" {
		// The readable-text threshold counts one byte per boundary.
		text.readableBytes++
	}
	if label != "" {
		separator += label + "\n"
	}
	separator += number
	if number != "" && value != "" {
		separator += " "
	}
	if err := text.addBytes(len(separator)); err != nil {
		return err
	}
	text.readableBytes += len(value)
	text.paragraphs = append(text.paragraphs, separator+value)
	text.last = cell
	return nil
}

type docxStoryReferences struct {
	stories          DOCXStories
	headers, footers []string
	sectionIDs       map[string]bool
	comments         map[string]bool
	notes            map[docxNote]docxNoteReference
}

type docxNote struct {
	kind string
	id   string
}

type docxNoteReference uint8

const (
	docxLiveNote docxNoteReference = 1 << iota
	docxDeletedNote
)

func (refs *docxStoryReferences) collectNote(element xml.StartElement, parent xml.Name, reference docxNoteReference) {
	kind := element.Name.Local
	if (kind != "footnoteReference" && kind != "endnoteReference") || !isDOCXWordNamespace(element.Name.Space) || !isDOCXRun(parent) {
		return
	}
	id := docxStoryID(docxAttr(element, "id", isDOCXWordNamespace))
	if id == "" {
		return
	}
	if refs.notes == nil {
		refs.notes = make(map[docxNote]docxNoteReference)
	}
	note := docxNote{strings.TrimSuffix(kind, "Reference"), id}
	refs.notes[note] |= reference
}

func (refs *docxStoryReferences) collect(element xml.StartElement, main bool, parent, grandparent xml.Name) error {
	switch element.Name.Local {
	case "headerReference", "footerReference":
		section := docxElementIs(parent, "sectPr") && (docxElementIs(grandparent, "body") || docxElementIs(grandparent, "pPr"))
		if !main || !section {
			return nil
		}
		ids, story := &refs.headers, docxHeaders
		if element.Name.Local == "footerReference" {
			ids, story = &refs.footers, docxFooters
		}
		if refs.stories&(story|docxComments) == 0 {
			return nil
		}
		id := docxAttr(element, "id", isDOCXOfficeNamespace)
		key := element.Name.Local + "/" + id
		if refs.sectionIDs == nil {
			refs.sectionIDs = make(map[string]bool)
		}
		if !refs.sectionIDs[key] {
			refs.sectionIDs[key] = true
			*ids = append(*ids, id)
		}
	case "commentReference":
		if refs.stories&docxComments == 0 || !isDOCXRun(parent) {
			return nil
		}
		id := docxStoryID(docxAttr(element, "id", isDOCXWordNamespace))
		if id == "" {
			return errors.New("invalid DOCX comment reference ID")
		}
		if refs.comments == nil {
			refs.comments = make(map[string]bool)
		}
		refs.comments[id] = true
	case "footnoteReference", "endnoteReference":
		if main {
			refs.collectNote(element, parent, docxLiveNote)
		}
	}
	return nil
}

// docxStoryID canonicalizes the XML Schema integer lexical form. An empty
// result denotes an invalid ID. The expanded XML limit bounds the input.
func docxStoryID(value string) string {
	value = strings.Trim(value, " \t\r\n")
	if value == "" {
		return ""
	}
	digits := value
	negative := value[0] == '-'
	if negative || value[0] == '+' {
		digits = value[1:]
	}
	if digits == "" {
		return ""
	}
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return ""
		}
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return "0"
	}
	if negative {
		return "-" + digits
	}
	return digits
}

func docxElementIs(name xml.Name, local string) bool {
	return name.Local == local && isDOCXWordNamespace(name.Space)
}

func isDOCXMathNamespace(namespace string) bool {
	return namespace == wordprocessingml.Math || namespace == wordprocessingml.StrictMath
}

func isDOCXRun(name xml.Name) bool {
	return name.Local == "r" && (isDOCXWordNamespace(name.Space) || isDOCXMathNamespace(name.Space))
}

// docxParagraph is an open paragraph. gap is what the next visible text must stay
// apart from, such as a numerator or a script before it. A paragraph that continues
// one whose mark was deleted starts with the tail of that text, so the same rule
// applies across the joined mark. align is the vertical alignment of its last visible
// text. style and number are the paragraph style and the numbering properties set on
// the paragraph itself.
type docxParagraph struct {
	text     *strings.Builder
	joinNext bool
	cell     docxCell
	gap      docxGap
	flow     int
	carry    docxTail
	align    wordAlign
	style    string
	number   docxNumberProperties
	mark     docxRunState // Of the paragraph mark.
	// insertions are the parentheses of equations, and spaces before them, that text
	// does not hold yet. enclosed is the end of the last part in them, and joins are
	// the places where text follows a part without a space.
	insertions []int
	enclosed   int
	joins      []docxJoin
}

// docxTail is what a paragraph inherits from the text it continues: the last
// rune written, what the next visible text must stay apart from, and the
// alignment of the last visible text.
type docxTail struct {
	last  rune
	gap   docxGap
	align wordAlign
}

// last returns the rune that precedes the next text of the paragraph.
func (paragraph *docxParagraph) last() rune {
	if paragraph.text.Len() == 0 {
		return paragraph.carry.last
	}
	if paragraph.enclosed == paragraph.text.Len() {
		return ')'
	}
	last, _ := utf8.DecodeLastRuneInString(paragraph.text.String())
	return last
}

// alignment returns the vertical alignment of the text that precedes the next
// text of the paragraph.
func (paragraph *docxParagraph) alignment() wordAlign {
	if paragraph.text.Len() == 0 {
		return paragraph.carry.align
	}
	return paragraph.align
}

// openGap returns what must stay apart from the next visible text.
func (paragraph *docxParagraph) openGap() docxGap {
	if paragraph.text.Len() == 0 {
		return max(paragraph.gap, paragraph.carry.gap)
	}
	return paragraph.gap
}

type docxStoryParser struct {
	root, label string
	refs        *docxStoryReferences
	text        *docxText
	capture     bool
	noteIsLive  bool

	elements       [maxDOCXXMLDepth]xml.Name
	flowDepths     [maxDOCXXMLDepth]int
	skipDepth      int
	skipDeleted    bool
	skipProperties bool
	textDepth      int
	paragraphs     []docxParagraph
	joins          map[int]docxParagraph
	contexts       [maxDOCXXMLDepth]docxCell
	math           [maxDOCXXMLDepth]docxMathFrame
	mathPending    [maxDOCXXMLDepth]docxMathMark
	mathPendings   int
	mathPart       int // The depth of the innermost open argument, or zero.
	deletions      int
	// styleHides and styleFonts hold, at each depth, whether the style of the
	// enclosing paragraph hides text and its fonts, runs the state of the open run,
	// and runProperties the depth of that run's open properties, or zero.
	styles        *docxStyles
	numbering     *docxNumbering
	counts        []*docxNumberCounts // Of the open stories, the innermost last.
	cells         [maxDOCXXMLDepth]docxCellNumber
	styleHides    [maxDOCXXMLDepth]bool
	styleFonts    [maxDOCXXMLDepth]wordRunFonts
	runs          [maxDOCXXMLDepth]docxRunState
	runProperties int
}

// docxCellNumber is what an open table cell shows when it holds nothing but numbers:
// the number of its first paragraph. start is the count of paragraphs written before it.
type docxCellNumber struct {
	number string
	start  int
}

// docxRunState holds the properties of an open run that change the extracted text.
type docxRunState struct {
	align         wordAlign
	documentHides bool         // Of the document defaults.
	styleHides    bool         // Of the paragraph style.
	runStyleHides bool         // Of the character style.
	hidden        docxToggle   // Set on the run itself.
	fonts         wordRunFonts // Set on the run itself.
	runStyleFonts wordRunFonts // Of the character style.
}

// isHidden reports whether Word neither shows nor prints the run by default. The
// property of the run counts before the styles. Each style whose value differs from
// that of the document defaults reverses it, so two such styles cancel each other.
func (run docxRunState) isHidden() bool {
	if run.hidden != docxToggleUnset {
		return run.hidden == docxToggleOn
	}
	return (run.styleHides != run.runStyleHides) != run.documentHides
}

// docxMathFrame is the state of one open math element. A structure records
// whether an argument has started and one has written text, the deletions seen
// before it, its fraction type, which arguments are hidden, and the delimiter and
// n-ary characters read from its properties. A set character of zero writes nothing.
// An argument also records its paragraph, its text and the depth of the argument
// around it, and a structure what its arguments were: how many had text, the first
// and the second one, whether it wrote scripts, and whether the subscript is a count.
type docxMathFrame struct {
	argument, opened, written        bool
	deletions                        int
	noBar, hideDeg, hideSub, hideSup bool
	hideBase, zeroWidth              bool // Of a phantom.
	beg, sep, end, chr               rune
	begSet, sepSet, endSet, chrSet   bool

	paragraph, outer, parts   int
	part, lead, rest          docxMathPart
	sub, sup, count, operator bool
	degreeOpen                bool   // No radicand has followed it yet.
	accent                    string // The superscript, if it is a degree sign or holds only primes.
}

// docxMathMark is the separator or character that precedes the text of the
// math element at depth. It stays pending until that element writes visible
// text, so an argument without text writes none. Each open element has at most
// one mark, which belongs to the paragraph the element started in.
type docxMathMark struct {
	depth, paragraph int
	separator        string
	character        rune
	spaceAfterWord   bool
	ofName           bool // Only if the argument starts with a name of several letters.
	begins           bool // Its structure starts with it.
}

func (p *docxPackage) readStory(ctx context.Context, name, root, label string, refs *docxStoryReferences, text *docxText, capture bool) error {
	part, err := p.part(name)
	if err != nil {
		return err
	}
	if part == nil {
		return fmt.Errorf("missing DOCX part %q", name)
	}
	parser := docxStoryParser{root: root, label: label, refs: refs, text: text, capture: capture, styles: &p.styles, numbering: &p.numbering, counts: []*docxNumberCounts{p.storyCounts(root)}}
	markup := docxMarkup{visit: parser.visit, understands: understandsDOCXMarkup}
	return readDOCXPart(part, &p.work, maxDocumentXMLBytes, func(r io.Reader) error {
		return readDOCXXML(ctx, r, root, func(namespace string) bool {
			return isDOCXWordNamespace(namespace) || (root == "document" && namespace == "")
		}, markup.token)
	})
}

func (p *docxStoryParser) visit(token xml.Token, depth int) error {
	if p.skipDepth > 0 {
		switch element := token.(type) {
		case xml.StartElement:
			if p.skipDeleted && p.root == "document" {
				p.refs.collectNote(element, p.elements[depth-2], docxDeletedNote)
				p.elements[depth-1] = element.Name
			}
			if p.skipProperties && depth == p.skipDepth+1 && isDOCXWordNamespace(element.Name.Space) {
				p.markProperty(element)
			}
		case xml.EndElement:
			if depth == p.skipDepth {
				p.dropMathMarks(depth)
				p.skipDepth, p.skipDeleted, p.skipProperties = 0, false, false
			}
		}
		return nil
	}
	switch element := token.(type) {
	case xml.StartElement:
		return p.start(element, depth)
	case xml.EndElement:
		if depth == p.runProperties {
			p.runProperties = 0
			return nil
		}
		if depth == p.textDepth {
			p.textDepth = 0
		}
		if isDOCXMathNamespace(element.Name.Space) {
			if err := p.endMath(element.Name.Local, depth); err != nil {
				return err
			}
		}
		if p.capture {
			if err := p.flushJoin(depth); err != nil {
				return err
			}
			if p.counts[len(p.counts)-1].depth == depth {
				p.counts = p.counts[:len(p.counts)-1]
			}
			if cell := p.cells[depth-1]; docxElementIs(element.Name, "tc") && cell.number != "" && cell.start == len(p.text.paragraphs) {
				err := p.text.addParagraph(cell.number, "", p.label, p.contexts[depth-1])
				p.label = ""
				return err
			}
			if docxElementIs(element.Name, "p") {
				p.paragraphs[len(p.paragraphs)-1].mark.styleHides = p.styleHides[depth-1]
				return p.finishParagraph(p.flowDepths[depth-1])
			}
		}
	case xml.CharData:
		if p.textDepth != 0 && depth == p.textDepth {
			text, err := p.shownText(p.textDepth-2, element)
			if err != nil {
				return err
			}
			return p.writeText(p.textDepth-2, text)
		}
	}
	return nil
}

// shownText returns the characters that the run at index run shows for its text. Only
// a symbol font changes them, and never in an equation.
func (p *docxStoryParser) shownText(run int, text []byte) ([]byte, error) {
	state := &p.runs[run]
	if !p.styles.nameSymbol && !state.fonts.nameSymbol() || !docxElementIs(p.elements[run], "r") {
		return text, nil
	}
	defaults := p.styles.defaultFonts
	if p.contexts[run].row != 0 {
		defaults = defaults.underTables()
	}
	fonts := state.fonts.over(state.runStyleFonts).over(p.styleFonts[run]).over(defaults).symbols()
	if fonts == (wordSymbolFonts{}) {
		return text, nil
	}
	return fonts.shown(text, p.text.textBytes)
}

// writeText writes the text of the run at index run. Visible text is preceded by
// the marks and spaces that its position needs.
func (p *docxStoryParser) writeText(run int, text []byte) error {
	paragraph := &p.paragraphs[len(p.paragraphs)-1]
	visible := bytes.TrimSpace(text)
	if p.openMathPart() != nil {
		visible = bytes.TrimFunc(text, func(r rune) bool { return unicode.IsSpace(r) || isDOCXMathInvisible(r) })
	}
	if len(visible) > 0 {
		if err := p.writeMathMarks(visible); err != nil {
			return err
		}
		marked := paragraph.text.Len()
		if err := p.alignText(run, text); err != nil {
			return err
		}
		if err := p.separateText(text, false); err != nil {
			return err
		}
		if part := p.openMathPart(); part != nil {
			part.addText([]byte(paragraph.text.String()[marked:]))
		}
	}
	if err := p.text.addBytes(len(text)); err != nil {
		return err
	}
	if part := p.openMathPart(); part != nil {
		part.addText(text)
	}
	_, _ = paragraph.text.Write(text)
	return nil
}

func (p *docxStoryParser) finishParagraph(flowDepth int) error {
	index := len(p.paragraphs) - 1
	paragraph := p.paragraphs[index]
	p.paragraphs = p.paragraphs[:index]
	paragraph.writeInsertions()
	tail := docxTail{last: paragraph.last(), gap: paragraph.openGap(), align: paragraph.alignment()}
	if joined, ok := p.joins[flowDepth]; ok {
		joined.text.WriteString(paragraph.text.String())
		paragraph.text, paragraph.cell = joined.text, joined.cell
	}
	if paragraph.joinNext {
		paragraph.carry, paragraph.gap = tail, docxGapNone
		if p.joins == nil {
			p.joins = make(map[int]docxParagraph)
		}
		p.joins[flowDepth] = paragraph
		return nil
	}
	delete(p.joins, flowDepth)
	return p.emitParagraph(paragraph)
}

func (p *docxStoryParser) flushJoin(flowDepth int) error {
	joined, ok := p.joins[flowDepth]
	if !ok {
		return nil
	}
	delete(p.joins, flowDepth)
	// The joined text is written as a paragraph of its own, so the open
	// paragraph of this flow no longer continues it.
	for i := range p.paragraphs {
		if p.paragraphs[i].flow == flowDepth {
			p.paragraphs[i].carry = docxTail{}
		}
	}
	return p.emitParagraph(joined)
}

// emitParagraph writes a paragraph with its number. A paragraph without text counts,
// but its number is written only when it is all that its table cell holds, such as the
// number of a row.
func (p *docxStoryParser) emitParagraph(paragraph docxParagraph) error {
	value := strings.TrimSpace(paragraph.text.String())
	number := ""
	// Word shows no paragraph for a deleted or hidden mark without other text.
	if value != "" || !paragraph.joinNext && !paragraph.mark.isHidden() {
		number = p.countParagraph(paragraph)
	}
	if value == "" {
		if cell := &p.cells[paragraph.flow-1]; cell.number == "" {
			cell.number = number
		}
		return nil
	}
	err := p.text.addParagraph(number, value, p.label, paragraph.cell)
	p.label = ""
	return err
}

// countParagraph counts a numbered paragraph and returns its number.
func (p *docxStoryParser) countParagraph(paragraph docxParagraph) string {
	if len(p.numbering.instances) == 0 {
		return ""
	}
	number := p.numbering.resolve(p.styles, paragraph.style, paragraph.number)
	if number.id == 0 || p.numbering.level(number.id, number.level) == nil {
		return ""
	}
	counts := p.counts[len(p.counts)-1].next(p.numbering, number.id, number.level)
	return p.numbering.text(number.id, number.level, counts)
}

// markProperty reads a property of the mark of the open paragraph.
func (p *docxStoryParser) markProperty(element xml.StartElement) {
	paragraph := &p.paragraphs[len(p.paragraphs)-1]
	switch element.Name.Local {
	case "del", "moveFrom":
		paragraph.joinNext = true
	case "vanish":
		paragraph.mark.hidden = docxToggleValue(element, "val")
	case "rStyle":
		paragraph.mark.runStyleHides = p.styles.hides("character", docxAttr(element, "val", isDOCXWordNamespace))
	}
}

func (p *docxStoryParser) start(element xml.StartElement, depth int) error {
	p.elements[depth-1] = element.Name
	if p.runProperties != 0 {
		// Of a run's properties only its own vertical alignment, and its hidden text
		// and fonts, also from its style, are read. Every child is skipped, so
		// formatting recorded before a tracked change is never read.
		if isDOCXWordNamespace(element.Name.Space) {
			run := &p.runs[p.runProperties-2]
			switch element.Name.Local {
			case "vertAlign":
				run.align = docxAlignment(docxAttr(element, "val", isDOCXWordNamespace))
			case "vanish":
				run.hidden = docxToggleValue(element, "val")
			case "rStyle":
				style := docxAttr(element, "val", isDOCXWordNamespace)
				run.runStyleHides = p.styles.hides("character", style)
				run.runStyleFonts = p.styles.fonts("character", style)
			default:
				run.fonts.setDOCX(element)
			}
		}
		p.skipDepth = depth
		return nil
	}
	if depth == 1 {
		p.flowDepths[0] = 1
		// An unqualified legacy document root has no recognized Word text.
		if element.Name.Space == "" {
			p.skipDepth = depth
		}
		return nil
	}
	if depth == 2 {
		active, err := p.storyChild(element)
		if err != nil {
			return err
		}
		if !active {
			p.skipDepth = depth
			return nil
		}
	}
	if isDOCXRun(p.elements[depth-2]) && !docxElementIs(element.Name, "rPr") && p.runs[depth-2].isHidden() {
		// Hidden content counts as deleted, together with its notes and comments.
		if p.root == "document" {
			p.refs.collectNote(element, p.elements[depth-2], docxDeletedNote)
		}
		p.deletions++
		p.skipDepth, p.skipDeleted = depth, true
		return nil
	}
	p.styleHides[depth-1], p.styleFonts[depth-1] = p.styleHides[depth-2], p.styleFonts[depth-2]
	if isDOCXRun(element.Name) {
		p.runs[depth-1] = docxRunState{documentHides: p.styles.defaults, styleHides: p.styleHides[depth-2], runStyleHides: p.styles.defaults, runStyleFonts: p.styles.characterFonts}
	}
	if p.capture {
		flowDepth := p.flowDepths[depth-2]
		if isDOCXWordNamespace(element.Name.Space) {
			// Keep pending joins across block wrappers within the same flow.
			// Tables, cells, text boxes, and individual notes and comments
			// have independent paragraph sequences.
			switch element.Name.Local {
			case "tbl", "tc", "txbxContent", "footnote", "endnote", "comment":
				if err := p.flushJoin(flowDepth); err != nil {
					return err
				}
				flowDepth = depth
				p.cells[depth-1] = docxCellNumber{start: len(p.text.paragraphs)}
				if element.Name.Local == "txbxContent" {
					p.counts = append(p.counts, &docxNumberCounts{depth: depth})
				}
			}
		}
		p.flowDepths[depth-1] = flowDepth
		cell := p.contexts[depth-2]
		if isDOCXWordNamespace(element.Name.Space) {
			switch element.Name.Local {
			case "tr":
				p.text.rows++
				cell = docxCell{row: p.text.rows}
			case "tc":
				p.text.cells++
				cell.cell = p.text.cells
			case "txbxContent":
				cell = docxCell{}
			}
		}
		p.contexts[depth-1] = cell
	}
	if isDOCXMathNamespace(element.Name.Space) {
		p.math[depth-1] = docxMathFrame{}
		if p.capture && len(p.paragraphs) > 0 {
			if p.math[depth-2].hides(p.elements[depth-2].Local, element.Name.Local) {
				p.skipDepth, p.skipDeleted = depth, true
				if frame := &p.math[depth-2]; frame.hideBase && !frame.zeroWidth {
					// Word leaves the place of a phantom blank.
					p.paragraphs[len(p.paragraphs)-1].widenGap(docxGapWords)
				}
				return nil
			}
			p.startMath(element, depth)
		}
		return nil
	}
	if !isDOCXWordNamespace(element.Name.Space) {
		return nil
	}
	parent := p.elements[depth-2]
	var grandparent xml.Name
	if depth > 2 {
		grandparent = p.elements[depth-3]
	}
	switch element.Name.Local {
	case "del", "moveFrom", "cellDel":
		p.deletions++
		p.skipDepth, p.skipDeleted = depth, true
		if structure := p.deletedMathStructure(depth); structure != 0 {
			p.skipDepth = structure
		}
		if docxElementIs(parent, "trPr") && docxElementIs(grandparent, "tr") && element.Name.Local == "del" ||
			docxElementIs(parent, "tcPr") && docxElementIs(grandparent, "tc") && element.Name.Local == "cellDel" {
			p.skipDepth = depth - 2
		}
		return nil
	case "rPr":
		if isDOCXRun(parent) {
			p.runProperties = depth
			return nil
		}
		p.skipDepth = depth
		p.skipProperties = p.capture && len(p.paragraphs) > 0 && docxElementIs(parent, "pPr") && docxElementIs(grandparent, "p")
		return nil
	case "pPrChange", "sectPrChange", "trPrChange", "tcPrChange", "sdtPr", "sdtEndPr":
		p.skipDepth = depth
		return nil
	case "rt":
		// The reading of a phonetic guide repeats the word it explains.
		p.skipDepth = depth
		return nil
	case "p":
		p.styleHides[depth-1], p.styleFonts[depth-1] = p.styles.defaultHides, p.styles.paragraphFonts
	case "pStyle":
		if docxElementIs(parent, "pPr") && docxElementIs(grandparent, "p") {
			style := docxAttr(element, "val", isDOCXWordNamespace)
			p.styleHides[depth-3], p.styleFonts[depth-3] = p.styles.hides("paragraph", style), p.styles.fonts("paragraph", style)
		}
	case "comment", "footnote", "endnote":
		if depth != 2 || p.root != element.Name.Local+"s" {
			p.skipDepth = depth
		}
		return nil
	}
	if p.root != "comments" {
		note := p.root == "footnotes" || p.root == "endnotes"
		if element.Name.Local != "commentReference" || !note || p.noteIsLive {
			if err := p.refs.collect(element, p.root == "document", parent, grandparent); err != nil {
				return err
			}
		}
	}
	if !p.capture {
		return nil
	}
	switch element.Name.Local {
	case "p":
		paragraph := docxParagraph{text: &strings.Builder{}, cell: p.contexts[depth-1], flow: p.flowDepths[depth-1]}
		paragraph.mark = docxRunState{documentHides: p.styles.defaults, runStyleHides: p.styles.defaults}
		if joined, ok := p.joins[paragraph.flow]; ok {
			paragraph.carry = joined.carry
		}
		p.paragraphs = append(p.paragraphs, paragraph)
	case "pStyle":
		if docxElementIs(parent, "pPr") && docxElementIs(grandparent, "p") {
			p.paragraphs[len(p.paragraphs)-1].style = docxAttr(element, "val", isDOCXWordNamespace)
		}
	case "numId", "ilvl":
		if docxElementIs(parent, "numPr") && docxElementIs(grandparent, "pPr") && docxElementIs(p.elements[depth-4], "p") {
			p.paragraphs[len(p.paragraphs)-1].number.set(element)
		}
	case "t":
		if len(p.paragraphs) > 0 && isDOCXRun(parent) {
			p.textDepth = depth
		}
	case "tab", "ptab", "br", "cr", "noBreakHyphen", "sym":
		if len(p.paragraphs) > 0 && isDOCXRun(parent) {
			text := "\n"
			switch element.Name.Local {
			case "tab", "ptab":
				text = "\t"
			case "noBreakHyphen":
				text = "-"
			case "sym":
				text = string(parseWordSymbol(docxAttr(element, "font", isDOCXWordNamespace), docxAttr(element, "char", isDOCXWordNamespace)))
			}
			return p.writeText(depth-2, []byte(text))
		}
	}
	return nil
}

// deletedMathStructure returns the depth of the math structure whose control
// character the deletion at depth marks as deleted, or zero. The mark is a
// child of the control properties, directly or inside a tracked insertion.
func (p *docxStoryParser) deletedMathStructure(depth int) int {
	control := depth - 1
	if control > 0 && docxElementIs(p.elements[control-1], "ins") {
		control--
	}
	if control < 3 {
		return 0
	}
	structure, properties, name := p.elements[control-3], p.elements[control-2], p.elements[control-1]
	if name.Local != "ctrlPr" || !isDOCXMathNamespace(name.Space) || !isDOCXMathNamespace(properties.Space) || !isDOCXMathNamespace(structure.Space) {
		return 0
	}
	if suffix, ok := strings.CutPrefix(properties.Local, structure.Local); !ok || suffix != "Pr" {
		return 0
	}
	return control - 2
}

// startMath writes equations as linear text: each argument of a math structure
// is preceded by a short separator that depends on the structure.
func (p *docxStoryParser) startMath(element xml.StartElement, depth int) {
	p.math[depth-1].deletions = p.deletions
	parent := p.elements[depth-2]
	if !isDOCXMathNamespace(parent.Space) {
		return
	}
	switch element.Name.Local {
	case "t":
		if parent.Local == "r" {
			p.textDepth = depth
		}
		return
	case "type", "degHide", "subHide", "supHide", "show", "zeroWid", "begChr", "sepChr", "endChr", "chr":
		if isDOCXMathNamespace(p.elements[depth-3].Space) {
			p.math[depth-3].setProperty(parent.Local, element)
		}
		return
	case "oMath":
		if parent.Local != "oMathPara" {
			return
		}
	case "e", "num", "den", "sub", "sup", "deg", "lim", "fName", "mr":
	default:
		return
	}
	structure := &p.math[depth-2]
	if !structure.opened {
		structure.opened = true
		switch parent.Local {
		case "d":
			p.addMathMark(docxMathMark{depth: depth - 1, character: docxMathCharacter(structure.beg, structure.begSet, '('), begins: true})
		case "nary":
			p.addMathMark(docxMathMark{depth: depth - 1, character: docxMathCharacter(structure.chr, structure.chrSet, '∫'), begins: true})
		}
	}
	frame := &p.math[depth-1]
	frame.argument, frame.paragraph, frame.outer = true, len(p.paragraphs), p.mathPart
	p.mathPart = depth
	if docxMathOffBaseline(parent.Local, element.Name.Local) {
		p.paragraphs[len(p.paragraphs)-1].widenGap(docxGapDigits)
	}
	mark := structure.mark(parent.Local, element.Name.Local)
	mark.depth = depth
	p.addMathMark(mark)
}

// endMath drops the mark of an argument without text and closes delimiters. A
// structure whose only text was deleted writes none of its own characters.
func (p *docxStoryParser) endMath(name string, depth int) error {
	frame := &p.math[depth-1]
	pending := p.mathPendings > 0 && p.mathPending[p.mathPendings-1].depth == depth
	if frame.argument {
		if frame.opened { // A matrix row.
			if err := p.endMathStructure(name, frame); err != nil {
				return err
			}
		}
		p.mathPart = frame.outer
		if pending {
			p.mathPendings--
		} else {
			p.math[depth-2].written = true
			if err := p.endMathPart(name, depth); err != nil {
				return err
			}
			if docxMathOffBaseline(p.elements[depth-2].Local, name) {
				p.paragraphs[len(p.paragraphs)-1].widenGap(docxGapDigits)
			}
		}
		return nil
	}
	if !frame.opened {
		return nil
	}
	if pending {
		if p.deletions != frame.deletions || !frame.shows(name) {
			p.mathPendings--
			return nil
		}
		if err := p.writeMathMarks(nil); err != nil {
			return err
		}
	}
	if name == "d" {
		if docxMathCharacter(frame.end, frame.endSet, ')') != 0 {
			p.paragraphs[len(p.paragraphs)-1].gap = docxGapNone
		}
		if err := p.writeMathRune(docxMathCharacter(frame.end, frame.endSet, ')')); err != nil {
			return err
		}
	}
	return p.endMathStructure(name, frame)
}

// docxMathOffBaseline reports whether an argument is displayed above, below or
// inside its structure, so its digits never continue a neighboring number.
func docxMathOffBaseline(structure, argument string) bool {
	switch argument {
	case "num", "den", "sub", "sup", "deg", "lim":
		return true
	case "e":
		return structure == "rad" || structure == "mr" || structure == "eqArr"
	}
	return false
}

// docxAlignment maps a vertAlign value. Any other value is the baseline.
func docxAlignment(value string) wordAlign {
	switch value {
	case "superscript":
		return wordSuperscript
	case "subscript":
		return wordSubscript
	}
	return wordBaseline
}

// alignText writes the scriptMark where the alignment of visible text changes,
// before next is written by the run at index run. Digits on both sides of any
// change stay apart.
func (p *docxStoryParser) alignText(run int, next []byte) error {
	paragraph := &p.paragraphs[len(p.paragraphs)-1]
	align := wordBaseline
	if docxElementIs(p.elements[run], "r") {
		align = p.runs[run].align
	}
	// The text continues the alignment it inherits across a deleted paragraph
	// mark, so the paragraph records it even when nothing changes.
	previous := paragraph.alignment()
	paragraph.align = align
	if align == previous {
		return nil
	}
	last := paragraph.last()
	paragraph.widenGap(docxGapDigits)
	first, _ := utf8.DecodeRune(next)
	mark := scriptMark(align, last, first)
	if mark == 0 {
		return nil
	}
	if err := p.text.addBytes(1); err != nil {
		return err
	}
	return paragraph.text.WriteByte(mark)
}

func (frame *docxMathFrame) setProperty(properties string, element xml.StartElement) {
	value := docxAttr(element, "val", isDOCXMathNamespace)
	// Only the first rune counts, and only when it is visible.
	character, _ := utf8.DecodeRuneInString(value)
	on := value != "0" && value != "false" && value != "off"
	if character == utf8.RuneError || character == ' ' || !unicode.IsPrint(character) {
		character = 0
	}
	switch properties {
	case "fPr":
		if element.Name.Local == "type" {
			frame.noBar = value == "noBar"
		}
	case "radPr":
		if element.Name.Local == "degHide" {
			frame.hideDeg = on
		}
	case "dPr":
		switch element.Name.Local {
		case "begChr":
			frame.beg, frame.begSet = character, true
		case "sepChr":
			frame.sep, frame.sepSet = character, true
		case "endChr":
			frame.end, frame.endSet = character, true
		}
	case "phantPr":
		switch element.Name.Local {
		case "show":
			frame.hideBase = !on
		case "zeroWid":
			frame.zeroWidth = on
		}
	case "naryPr":
		switch element.Name.Local {
		case "chr":
			frame.chr, frame.chrSet = character, true
		case "subHide":
			frame.hideSub = on
		case "supHide":
			frame.hideSup = on
		}
	}
}

// hides reports whether Word keeps the argument of the structure but does not show it.
func (frame *docxMathFrame) hides(structure, argument string) bool {
	switch structure {
	case "rad":
		return argument == "deg" && frame.hideDeg
	case "nary":
		return argument == "sub" && frame.hideSub || argument == "sup" && frame.hideSup
	case "phant":
		return argument == "e" && frame.hideBase
	}
	return false
}

// mark returns what precedes an argument of the structure. Scripts, degrees and
// radicands have a prefix. Other separators stand between arguments with text.
// A numerator starts after a space when a word or number precedes it, as function
// names do.
func (frame *docxMathFrame) mark(structure, argument string) docxMathMark {
	if argument == "num" {
		return docxMathMark{spaceAfterWord: true}
	}
	switch structure {
	case "sSup", "sSub", "sSubSup", "sPre", "nary":
		switch argument {
		case "sub":
			return docxMathMark{separator: "_", begins: structure == "sPre"}
		case "sup":
			return docxMathMark{separator: "^", begins: structure == "sPre" && !frame.written}
		}
		if structure != "nary" {
			return docxMathMark{}
		}
	case "rad":
		switch {
		case argument == "deg":
			return docxMathMark{separator: "√_", begins: true}
		case argument == "e" && frame.degreeOpen:
			return docxMathMark{} // A space follows the degree.
		case argument == "e":
			return docxMathMark{separator: "√", begins: true}
		}
		return docxMathMark{}
	case "func":
		if argument == "fName" {
			return docxMathMark{spaceAfterWord: true}
		}
	case "limLow", "limUpp":
		if argument == "e" {
			return docxMathMark{spaceAfterWord: true, ofName: true} // 2 lim n→∞, but 2x n
		}
	}
	if !frame.written {
		return docxMathMark{}
	}
	switch structure {
	case "f":
		if !frame.noBar {
			return docxMathMark{separator: "/"}
		}
	case "d":
		return docxMathMark{character: docxMathCharacter(frame.sep, frame.sepSet, '|')}
	case "m", "eqArr":
		return docxMathMark{separator: "; "}
	case "oMathPara":
		return docxMathMark{separator: "\n"}
	}
	return docxMathMark{separator: " "}
}

func docxMathCharacter(value rune, set bool, fallback rune) rune {
	if set {
		return value
	}
	return fallback
}

func (p *docxStoryParser) addMathMark(mark docxMathMark) {
	mark.paragraph = len(p.paragraphs)
	p.mathPending[p.mathPendings] = mark
	p.mathPendings++
}

// dropMathMarks removes the marks and arguments of skipped elements at or below depth.
func (p *docxStoryParser) dropMathMarks(depth int) {
	for p.mathPart >= depth {
		p.mathPart = p.math[p.mathPart-1].outer
	}
	for p.mathPendings > 0 && p.mathPending[p.mathPendings-1].depth >= depth {
		p.mathPendings--
	}
}

// writeMathMarks writes the pending marks of the current paragraph. Marks of an
// enclosing paragraph wait for that paragraph's own text. next is the text after them.
func (p *docxStoryParser) writeMathMarks(next []byte) error {
	first := p.mathPendings
	for first > 0 && p.mathPending[first-1].paragraph == len(p.paragraphs) {
		first--
	}
	paragraph := &p.paragraphs[len(p.paragraphs)-1]
	for _, mark := range p.mathPending[first:p.mathPendings] {
		separator := mark.separator
		if mark.spaceAfterWord && (!mark.ofName || isDOCXMathName(next)) {
			last := paragraph.lastVisible()
			if unicode.IsLetter(last) || unicode.IsDigit(last) {
				separator = " "
			}
		}
		if err := p.separateText([]byte(separator), mark.begins); err != nil {
			return err
		}
		if separator != "^" { // It counts when its argument ends and keeps it.
			if err := p.text.addBytes(len(separator)); err != nil {
				return err
			}
		}
		_, _ = paragraph.text.WriteString(separator)
		p.math[mark.depth-1].part.start = paragraph.text.Len()
		if mark.character != 0 {
			if err := p.separateText([]byte(string(mark.character)), mark.begins); err != nil {
				return err
			}
		}
		if err := p.writeMathRune(mark.character); err != nil {
			return err
		}
	}
	p.mathPendings = first
	return nil
}

// isDOCXMathName reports whether text starts with a name of several letters, such as lim.
func isDOCXMathName(text []byte) bool {
	first, size := utf8.DecodeRune(text)
	second, _ := utf8.DecodeRune(text[size:])
	return unicode.IsLetter(first) && unicode.IsLetter(second)
}

func (p *docxStoryParser) writeMathRune(value rune) error {
	if value == 0 {
		return nil
	}
	if err := p.text.addBytes(utf8.RuneLen(value)); err != nil {
		return err
	}
	_, _ = p.paragraphs[len(p.paragraphs)-1].text.WriteRune(value)
	return nil
}

func (p *docxStoryParser) storyChild(element xml.StartElement) (bool, error) {
	switch p.root {
	case "document":
		return docxElementIs(element.Name, "body"), nil
	case "footnotes", "endnotes":
		kind := strings.TrimSuffix(p.root, "s")
		p.noteIsLive = false
		noteType := docxAttr(element, "type", isDOCXWordNamespace)
		if !docxElementIs(element.Name, kind) || noteType == "separator" || noteType == "continuationSeparator" {
			return false, nil
		}
		idValue := docxAttr(element, "id", isDOCXWordNamespace)
		if idValue == "" {
			return true, nil
		}
		id := docxStoryID(idValue)
		if id == "" {
			return false, fmt.Errorf("invalid DOCX %s ID", kind)
		}
		reference := p.refs.notes[docxNote{kind, id}]
		p.noteIsLive = reference&docxLiveNote != 0
		return reference != docxDeletedNote, nil
	case "comments":
		if !docxElementIs(element.Name, "comment") {
			return false, nil
		}
		id := docxStoryID(docxAttr(element, "id", isDOCXWordNamespace))
		if id == "" {
			return false, errors.New("invalid DOCX comment ID")
		}
		if !p.refs.comments[id] {
			return false, nil
		}
		delete(p.refs.comments, id)
		p.label = "[DOCX comment]"
	}
	return true, nil
}
