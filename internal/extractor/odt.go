package extractor

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// FileTypeODT is a text of OpenDocument.
const FileTypeODT FileType = "odt"

type odtExtractor struct{}

func (e *odtExtractor) Type() FileType { return FileTypeODT }

// Extract returns the text of a document in the form of a Word file: its paragraphs with the
// numbers of headings and lists, then its footnotes and endnotes.
func (e *odtExtractor) Extract(ctx context.Context, r io.Reader) (string, error) {
	data, err := readSource(ctx, r)
	if err != nil {
		return "", fmt.Errorf("extractor: odt: read: %w", err)
	}
	text, err := odtText(ctx, data)
	if err != nil {
		return "", fmt.Errorf("extractor: odt: %w", err)
	}
	return text, nil
}

func odtText(ctx context.Context, data []byte) (string, error) {
	p, err := openODF(ctx, data, FileTypeODT)
	if err != nil {
		return "", err
	}
	if err := p.styles.read(ctx, p, odfStylesPart, "document-styles"); err != nil {
		return "", err
	}
	reader := odtReader{styles: &p.styles}
	reader.styleReader.styles, reader.body, reader.first = &p.styles, &reader, 3
	if err := p.readPart(ctx, odfContentPart, odfNSOffice, "document-content", maxDocumentXMLBytes, reader.visit); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var parts []string // The body, then the footnotes and the endnotes, as a Word file has them.
	readable := 0
	for _, text := range reader.texts {
		if len(text.paragraphs) > 0 {
			parts = append(parts, strings.Join(text.paragraphs, ""))
		}
		readable += text.readableBytes
	}
	if readable < 10 {
		return "", ErrNoText
	}
	return strings.Join(parts, docxParagraphBreak), nil
}

// The texts that a reader keeps: the body, the footnotes and the endnotes.
const (
	sinkBody = iota
	sinkFootnote
	sinkEndnote
)

type odtKind uint8

const (
	kindOther odtKind = iota
	kindParagraph
	kindInline // An element of text that may hold characters.
	kindItem
)

// odtOpen is an open element, with the state that it changes, which it gives back when it ends.
type odtOpen struct {
	kind  odtKind
	cells int       // The cells of tables that enclose it.
	lists []odtList // Those outside a note or a frame, which has lists of its own.
	sink  int
	align wordAlign // Of the text outside a span that raises or lowers it.
}

type odtParagraph struct {
	odfLine
	number string
	sink   int
	cell   docxCell
	hidden bool
	align  wordAlign // Of the last visible text, which a new alignment follows.
}

type odtList struct {
	style    *odfListStyle
	counter  *odfCounter
	level    int
	sublists int // Those that the open item has started.
}

// odtItemStart is an item of a list that waits for its first paragraph, which has its number. An
// item that only holds another list, as in a list that goes on, is not counted.
type odtItemStart struct{ start *int }

// odtReader collects the paragraphs of the body of a text. A row or a cell that a file repeats is
// written once.
type odtReader struct {
	odfWalk
	styles  *odfStyles
	open    []odtOpen
	paras   []*odtParagraph
	lists   []odtList
	cells   []docxCell
	item    *odtItemStart
	sink    int
	align   wordAlign   // Of the open span.
	texts   [3]docxText // Of the body, the footnotes and the endnotes.
	pending int         // The bytes of paragraphs that are not written yet.
	rowIDs  int
	cellIDs int
	spaces  int // What all text:s elements asked for.
}

// push opens an element. Call it before the element changes the state that it gives back.
func (o *odtReader) push(kind odtKind) {
	o.open = append(o.open, odtOpen{kind: kind, cells: len(o.cells), lists: o.lists, sink: o.sink, align: o.align})
}

// enter opens an element that has a cell, lists and an alignment of its own, as a frame or a note does.
func (o *odtReader) enter(sink int) {
	o.push(kindOther)
	o.cells, o.lists, o.item, o.sink, o.align = append(o.cells, docxCell{}), nil, nil, sink, wordBaseline
}

// inText reports whether characters belong to the text of the open element.
func (o *odtReader) inText() bool {
	n := len(o.open)
	return len(o.paras) > 0 && n > 0 && (o.open[n-1].kind == kindParagraph || o.open[n-1].kind == kindInline)
}

func (o *odtReader) start(element xml.StartElement, depth int) error {
	space := element.Name.Space
	if space == odfNSExt && strings.Contains(element.Name.Local, "table") {
		space = odfNSTable // LibreOffice writes a table in a shape like this.
	}
	switch space {
	case odfNSText:
		return o.startText(element, depth)
	case odfNSTable:
		return o.startTable(element, depth)
	case odfNSOffice:
		if element.Name.Local == "text" && depth == 3 {
			o.push(kindOther)
			return nil
		}
		return o.leave(depth) // Comments, forms and data.
	case odfNSDraw:
		switch element.Name.Local {
		case "a", "frame", "text-box", "custom-shape", "g", "rect", "ellipse", "circle", "line", "polygon", "polyline", "path", "regular-polygon", "caption", "connector":
			o.enter(o.sink)
			return nil
		}
	default: // An element that is not of the format, inside a paragraph, adds its text to it.
		if o.inText() {
			o.push(kindInline)
			return nil
		}
	}
	return o.leave(depth) // Pictures, objects, formulas and the text of other formats.
}

// leftOutText names the elements of text whose content is no text of the document.
func leftOutText(local string) bool {
	switch local {
	case "tracked-changes", "sequence-decls", "variable-decls", "user-field-decls", "dde-connection-decls",
		"alphabetical-index-auto-mark-file", "note-citation", "ruby-text", "script":
		return true
	}
	return strings.HasSuffix(local, "-source")
}

func (o *odtReader) startText(element xml.StartElement, depth int) error {
	local := element.Name.Local
	if o.styles.hides(element) || leftOutText(local) {
		return o.leave(depth)
	}
	switch local {
	case "p", "h":
		return o.startParagraph(element, depth)
	case "list":
		o.startList(element)
	case "list-item", "list-header":
		o.startItem(element)
	case "span":
		o.push(kindInline)
		if align, set := o.styles.alignOf(odfAttr(element, odfNSText, "style-name")); set {
			o.align = align
		}
	case "s", "tab", "line-break":
		o.push(kindInline)
		if len(o.paras) > 0 {
			return o.paras[len(o.paras)-1].element(element)
		}
	case "section", "note-body", "index-body", "table-of-content", "alphabetical-index", "illustration-index", "table-index", "object-index", "user-index", "bibliography", "index-title":
		o.push(kindOther) // They hold paragraphs, and no characters of their own.
	case "hidden-paragraph":
		if xmlTrue(odfAttr(element, odfNSText, "is-hidden")) && len(o.paras) > 0 {
			o.paras[len(o.paras)-1].hidden = true
		}
		o.push(kindInline)
	case "note":
		if odfAttr(element, odfNSText, "note-class") == "endnote" {
			o.enter(sinkEndnote)
		} else {
			o.enter(sinkFootnote)
		}
	default:
		o.push(kindInline)
	}
	return nil
}

func (o *odtReader) startParagraph(element xml.StartElement, depth int) error {
	item, number := o.item, ""
	o.item = nil
	if o.styles.hidesText("paragraph", odfAttr(element, odfNSText, "style-name")) {
		return o.leave(depth)
	}
	switch {
	case xmlTrue(odfAttr(element, odfNSText, "is-list-header")): // A heading without its number.
	case item != nil:
		list := o.lists[len(o.lists)-1]
		list.counter.next(list.style, list.level, item.start)
		number = list.style.number(list.counter, list.level)
	case element.Name.Local == "h" && len(o.lists) == 0:
		number = o.headingNumber(element)
	}
	o.paras = append(o.paras, &odtParagraph{odfLine: newLine(o, &o.spaces), number: number, sink: o.sink, cell: o.cell()})
	o.push(kindParagraph)
	return nil
}

func (o *odtReader) cell() docxCell {
	if len(o.cells) == 0 {
		return docxCell{}
	}
	return o.cells[len(o.cells)-1]
}

// headingNumber returns the number of a heading that is in no list: the one of its list
// style, if its paragraph style names one, and else of the numbering of the headings.
func (o *odtReader) headingNumber(element xml.StartElement) string {
	level := min(max(odfCount(odfAttr(element, odfNSText, "outline-level")), 1), odfLevels)
	list := o.styles.outline
	if named, set := o.styles.listOf(odfAttr(element, odfNSText, "style-name")); set {
		list = named
	}
	if list == nil {
		return ""
	}
	var restart *int
	if xmlTrue(odfAttr(element, odfNSText, "restart-numbering")) {
		restart = startValue(element)
	}
	list.counter.next(list, level, restart)
	return list.number(&list.counter, level)
}

func startValue(element xml.StartElement) *int {
	n, err := strconv.Atoi(odfAttr(element, odfNSText, "start-value"))
	if err != nil || n < 0 {
		return nil
	}
	return &n
}

func (o *odtReader) startList(element xml.StartElement) {
	style := odfAttr(element, odfNSText, "style-name")
	continued := xmlTrue(odfAttr(element, odfNSText, "continue-numbering")) || odfAttr(element, odfNSText, "continue-list") != ""
	list := odtList{level: min(len(o.lists)+1, odfLevels)}
	if len(o.lists) > 0 {
		parent := &o.lists[len(o.lists)-1]
		list.style, list.counter = parent.style, parent.counter
		// The first list in an item goes on with what the item counts, and only another starts again.
		continued = continued || parent.sublists == 0
		parent.sublists++
		if style != "" {
			list.style = o.styles.listStyle(style)
			if list.counter == nil && list.style != nil {
				list.counter = &odfCounter{} // The list that holds this one has no numbers.
			}
		}
	} else if list.style = o.styles.listStyle(style); list.style != nil {
		list.counter = &list.style.counter
	}
	if list.counter != nil && !continued {
		list.counter.restart(list.level)
	}
	o.push(kindOther)
	o.lists = append(o.lists, list)
}

func (o *odtReader) startItem(element xml.StartElement) {
	o.push(kindItem)
	o.item = nil
	if len(o.lists) == 0 {
		return
	}
	list := &o.lists[len(o.lists)-1]
	list.sublists = 0
	if element.Name.Local != "list-header" && list.style != nil && list.counter != nil {
		o.item = &odtItemStart{startValue(element)}
	}
}

func (o *odtReader) startTable(element xml.StartElement, depth int) error {
	switch element.Name.Local {
	case "table", "sub-table", "table-header-rows", "table-rows", "table-row-group":
		o.push(kindOther)
	case "table-row":
		o.push(kindOther)
		o.rowIDs++
		o.cells = append(o.cells, docxCell{row: o.rowIDs})
	case "table-cell":
		o.push(kindOther)
		o.cellIDs++
		o.cells = append(o.cells, docxCell{row: o.cell().row, cell: o.cellIDs})
	default:
		return o.leave(depth) // Columns, covered cells and the rest of a table.
	}
	return nil
}

func (o *odtReader) end(int) error {
	if len(o.open) == 0 {
		return nil
	}
	open := o.open[len(o.open)-1]
	o.open = o.open[:len(o.open)-1]
	o.cells, o.lists, o.sink, o.align = o.cells[:open.cells], open.lists, open.sink, open.align
	switch open.kind {
	case kindParagraph:
		return o.finishParagraph()
	case kindItem:
		o.item = nil
	}
	return nil
}

// check refuses what would make the text longer than the limit.
func (o *odtReader) check(extra int) error {
	if err := checkTextLimit(extra); err != nil { // Before the sum could wrap around.
		return err
	}
	return checkTextLimit(o.texts[0].textBytes + o.texts[1].textBytes + o.texts[2].textBytes + o.pending + extra)
}

// reserve counts the bytes that the open paragraph is going to hold.
func (o *odtReader) reserve(n int) error {
	if err := o.check(n); err != nil {
		return err
	}
	o.pending += n
	return nil
}

// characters adds the text of the file. Where the text of a span is raised or lowered, it follows
// the marks that Word files use, as in 10^2.
func (o *odtReader) characters(data []byte) error {
	if !o.inText() {
		return nil
	}
	para := o.paras[len(o.paras)-1]
	text, space := collapseSpace(data, para.space)
	if strings.TrimSpace(text) != "" {
		if o.align != para.align {
			var last rune
			if before := para.String(); before != "" {
				last, _ = utf8.DecodeLastRuneInString(before)
			}
			first, _ := utf8.DecodeRuneInString(text)
			if mark := scriptMark(o.align, last, first); mark != 0 {
				if err := para.write(string(mark), false); err != nil {
					return err
				}
			}
		}
		para.align = o.align
	}
	if text == "" {
		return nil
	}
	return para.write(text, space)
}

func (o *odtReader) finishParagraph() error {
	para := o.paras[len(o.paras)-1]
	o.paras = o.paras[:len(o.paras)-1]
	o.pending -= para.Len()
	value := strings.TrimSpace(para.String())
	if para.hidden || value == "" {
		return nil
	}
	if err := o.check(len(para.number) + len(value) + len(docxParagraphBreak)); err != nil {
		return err
	}
	// The text of Word files counts as it is written, and so does this.
	text := &o.texts[para.sink]
	if err := text.addParagraph(para.number, value, "", para.cell); err != nil {
		return err
	}
	return text.addBytes(len(value))
}
