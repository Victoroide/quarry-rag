package extractor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pdf"
)

// readPDFPageList walks the page tree once, which keeps the cost of finding each
// page constant. A panic of the parser becomes an error.
func readPDFPageList(ctx context.Context, root pdf.Value) (pages []pdf.Page, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			pages, err = nil, fmt.Errorf("extractor: pdf: invalid page tree: %v", recovered)
		}
	}()
	if treeErr := readPDFPageTree(ctx, root, &pages, 0); treeErr != nil {
		return nil, treeErr
	}
	return pages, nil
}

// Verify the declared count against the tree before using it as a submission budget.
func readPDFPageTree(ctx context.Context, node pdf.Value, pages *[]pdf.Page, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > 64 || len(*pages) >= domain.MaxPDFPages || node.Kind() != pdf.Dict {
		return errors.New("extractor: pdf: invalid or over-budget page tree")
	}
	switch node.Key("Type").Name() {
	case "Page":
		if depth == 0 {
			return errors.New("extractor: pdf: missing page tree")
		}
		*pages = append(*pages, pdf.Page{V: node})
	case "Pages":
		count, kids := node.Key("Count").Int64(), node.Key("Kids")
		if count < 1 || count > domain.MaxPDFPages || kids.Kind() != pdf.Array || kids.Len() < 1 || int64(kids.Len()) > count {
			return errors.New("extractor: pdf: invalid or over-budget page count")
		}
		start := len(*pages)
		for i := 0; i < kids.Len(); i++ {
			if err := readPDFPageTree(ctx, kids.Index(i), pages, depth+1); err != nil {
				return err
			}
		}
		if int64(len(*pages)-start) != count {
			return errors.New("extractor: pdf: page count does not match page tree")
		}
	default:
		return errors.New("extractor: pdf: missing page in page tree")
	}
	return nil
}

type pdfPaint struct {
	text                       strings.Builder
	layout                     pdfLayout
	image, other, decodingLoss bool
	// textOnly reads only text for the default path: content that cannot hide
	// text is skipped, and annotations are not examined.
	textOnly bool
	shown    bool // the page showed text
	decoded  bool // some of the shown text could be decoded
	source   *pdfSource
	limit    int // bytes of text at which reading stops
	// widths holds the font widths that the document has read; nil gives the
	// page its own.
	widths *pdfWidths
}

// checkText counts the written text and the buffered line.
func (p *pdfPaint) checkText() error {
	if p.text.Len()+p.layout.line.Len() > p.limit {
		return fmt.Errorf("maximum text size exceeded: %w", ErrContentTooLarge)
	}
	return nil
}

const (
	pdfAnnotationHidden = 1 << 1
	pdfAnnotationPrint  = 1 << 2
)

// maxPDFPageText stops reading a page whose text exceeds the text limit by more
// than removed control characters and blank lines can account for.
const maxPDFPageText = domain.MaxContentBytes + 8<<20

// pdfDocEncoding decodes text with PDFDocEncoding in the default path when the
// content selects no font or a font that the resources do not define, as viewers
// substitute one.
var pdfDocEncoding = &pdfDecoder{encoding: new(pdf.Font).Encoder()}

// pdfDefaultFont decodes text when no font is selected or the selected name is
// not defined, as viewers substitute a font. Its widths are unknown.
var pdfDefaultFont = &pdfFont{encoder: pdfDocEncoding, space: pdfDefaultSpace}

// errPDFStopContent ends the interpretation of content after its first error.
var errPDFStopContent = errors.New("stop content")

// pageState returns the graphics state at the start of a page.
func (p *pdfPaint) pageState() pdfGraphics {
	state := pdfGraphics{width: 1, scale: 1, hscale: 1, ctm: pdfIdentity, tm: pdfIdentity, tlm: pdfIdentity}
	if p.textOnly {
		state.font = pdfDefaultFont
	}
	return state
}

// newFont reads a font resource, taking its widths from an earlier page or form
// of the document where one read them.
func (p *pdfPaint) newFont(font pdf.Value) *pdfFont {
	if p.widths == nil {
		p.widths = newPDFWidths()
	}
	return p.widths.font(font, p.textOnly)
}

func (p *pdfPaint) inspectPage(ctx context.Context, page pdf.Page, content *pdfContent, budget *int64) error {
	contents := page.V.Key("Contents")
	if !p.textOnly {
		switch contents.Kind() {
		case pdf.Null:
		case pdf.Array:
			for i := range contents.Len() {
				if contents.Index(i).Kind() != pdf.Stream {
					return errors.New("invalid content stream array")
				}
			}
		case pdf.Stream:
		default:
			return errors.New("invalid content stream")
		}
	}
	if !contents.IsNull() {
		if err := checkPDFFonts(ctx, page.Resources(), budget); err != nil {
			return err
		}
		if err := p.inspect(ctx, content, page.Resources(), budget, 0, p.pageState()); err != nil {
			return err
		}
	}
	if p.textOnly {
		return nil
	}
	annots := page.V.Key("Annots")
	if annots.Len() > 4096 {
		return errors.New("maximum annotation count exceeded")
	}
	for i := range annots.Len() {
		annotation := annots.Index(i)
		flags := annotation.Key("F").Int64()
		if flags&pdfAnnotationHidden != 0 {
			continue
		}
		if !annotation.Key("AP").IsNull() {
			p.other = true
		} else if flags&pdfAnnotationPrint != 0 && annotation.Key("Subtype").Name() == "FreeText" &&
			strings.TrimSpace(annotation.Key("Contents").Text()) != "" {
			// A reader can synthesize a text appearance from nonblank Contents and DA.
			// The rendered text is unresolved until detection.
			p.decodingLoss = true
		}
	}
	return nil
}

func (p *pdfPaint) evidence(text string) domain.PDFPageEvidence {
	switch {
	case p.decodingLoss || text == "" && p.other:
		return domain.PDFUnreadable
	case text == "" && p.image:
		return domain.PDFImage
	case text == "":
		return domain.PDFBlank
	case p.image || p.other:
		return domain.PDFMixed
	case !domain.PDFTextReadable(text):
		return domain.PDFSparse
	default:
		return domain.PDFEmbedded
	}
}

type pdfGraphics struct {
	font  *pdfFont
	width float64
	scale float64

	// Text state: font size, character and word spacing, horizontal scaling
	// as a factor, leading and rise.
	size, charSpace, wordSpace, hscale, leading, rise float64
	ctm, tm, tlm                                      pdfMatrix
	moved                                             bool // BT, Td, TD, Tm or T* since the last shown string
}

// move starts a new line at an offset from the start of the current line.
func (s *pdfGraphics) move(tx, ty float64) {
	s.tlm = s.tlm.translate(tx, ty)
	s.tm, s.moved = s.tlm, true
}

// pdfFontDecoder returns nil for a missing font or a composite font without a
// Unicode map, which leaves every shown string undecodable. In text-only mode a
// composite font whose predefined encoding is Unicode-based keeps its text.
func pdfFontDecoder(font pdf.Value, textOnly bool) *pdfDecoder {
	if font.IsNull() {
		return nil
	}
	if font.Key("Subtype").Name() == "Type0" && font.Key("ToUnicode").Kind() != pdf.Stream &&
		(!textOnly || !pdfUnicodeCMap(font.Key("Encoding").Name())) {
		return nil
	}
	return newPDFDecoder(font)
}

// pdfUnicodeCMap reports a predefined composite font encoding whose codes the
// library decodes to Unicode without a ToUnicode map.
func pdfUnicodeCMap(name string) bool {
	switch name {
	case "UniGB-UCS2-H", "GBK-EUC-H", "GBK-EUC-V":
		return true
	}
	return strings.HasPrefix(name, "Uni") && (strings.HasSuffix(name, "-UTF8-H") || strings.HasSuffix(name, "-UTF8-V"))
}

// pdfExtGState holds the parameters of a graphics state dictionary that the
// page classifier tracks: the font that Tf would select and the line width that
// w would set.
type pdfExtGState struct {
	font              *pdfFont
	size              float64
	width             float64
	hasFont, hasWidth bool
}

func (g pdfExtGState) apply(state *pdfGraphics) {
	if g.hasFont {
		state.font, state.size = g.font, g.size
	}
	if g.hasWidth {
		state.width = g.width
	}
}

// Fonts selected through graphics state dictionaries use the same bounds as the
// font resource dictionary.
const maxPDFGraphicsStateFonts = 128

// pdfMalformedState reports a graphics state that is missing or malformed, as
// opposed to one that exceeds a limit.
type pdfMalformedState string

func (e pdfMalformedState) Error() string { return string(e) }

// graphicsState resolves a named graphics state dictionary of the active
// resources. A selected font is validated against the work limits once per name.
func (p *pdfPaint) graphicsState(ctx context.Context, resources pdf.Value, name string, budget *int64, fonts map[string]pdfExtGState) (pdfExtGState, error) {
	if cached, found := fonts[name]; found {
		return cached, nil
	}
	dict := resources.Key("ExtGState").Key(name)
	if dict.Kind() != pdf.Dict {
		return pdfExtGState{}, pdfMalformedState("missing or invalid graphics state")
	}
	var selected pdfExtGState
	if width := dict.Key("LW"); !width.IsNull() {
		if !pdfNumbers([]pdf.Value{width}, 1, 1) {
			return pdfExtGState{}, pdfMalformedState("invalid graphics state line width")
		}
		selected.width, selected.hasWidth = width.Float64(), true
	}
	if entry := dict.Key("Font"); !entry.IsNull() {
		if entry.Kind() != pdf.Array || entry.Len() != 2 || entry.Index(0).Kind() != pdf.Dict || !pdfNumbers([]pdf.Value{entry.Index(1)}, 1, 1) {
			return pdfExtGState{}, pdfMalformedState("invalid graphics state font")
		}
		if len(fonts) >= maxPDFGraphicsStateFonts {
			return pdfExtGState{}, errors.New("maximum graphics state font count exceeded")
		}
		if err := checkPDFFont(ctx, entry.Index(0), budget); err != nil {
			return pdfExtGState{}, err
		}
		selected.font, selected.size, selected.hasFont = p.newFont(entry.Index(0)), entry.Index(1).Float64(), true
		fonts[name] = selected
	}
	return selected, nil
}

func (s *pdfGraphics) transform(a, b, c, d float64) {
	// Path classification needs the upper bound on transformed stroke width.
	s.scale *= max(math.Abs(a)+math.Abs(c), math.Abs(b)+math.Abs(d))
}

type pdfPath struct {
	x, y     float64
	moves    int
	segments int
	complex  bool
	rect     bool
}

func (p *pdfPath) operator(op string, args []pdf.Value, count int, scale float64) {
	switch op {
	case "m":
		p.moves++
		if pdfNumbers(args, count, 2) {
			p.x, p.y = args[0].Float64(), args[1].Float64()
		} else {
			p.complex = true
		}
	case "l":
		p.segments++
		if !pdfNumbers(args, count, 2) || p.moves != 1 || p.segments != 1 {
			p.complex = true
			return
		}
		x, y := args[0].Float64(), args[1].Float64()
		p.complex = p.complex || (p.x == x) == (p.y == y)
	case "c", "v", "y", "h":
		p.complex = true
	case "re":
		p.rect = true
		p.moves++
		p.segments++
		if !pdfNumbers(args, count, 4) || p.moves != 1 || p.segments != 1 {
			p.complex = true
			return
		}
		w, h := math.Abs(args[2].Float64()), math.Abs(args[3].Float64())
		p.complex = w == 0 || h == 0 || min(w, h)*scale > maxPDFRuleWidth
	}
}

const maxPDFRuleWidth = 3

func pdfNumbers(args []pdf.Value, count, want int) bool {
	if count != want {
		return false
	}
	for _, arg := range args[:want] {
		if arg.Kind() != pdf.Integer && arg.Kind() != pdf.Real {
			return false
		}
	}
	return true
}

// inspect expects the fonts of resources to be checked. It stops at the first
// error, and a panic of the content parser becomes that error.
func (p *pdfPaint) inspect(ctx context.Context, content *pdfContent, resources pdf.Value, budget *int64, depth int, state pdfGraphics) (err error) {
	if depth > 16 {
		return errors.New("maximum form nesting exceeded")
	}
	if p.textOnly {
		content.blankInlineImages()
	}
	stream, err := content.stream()
	if err != nil {
		return err
	}
	defer func() {
		if recovered := recover(); recovered != nil && err == nil {
			if recoveredErr, ok := recovered.(error); ok {
				err = recoveredErr
			} else {
				err = fmt.Errorf("invalid content: %v", recovered)
			}
		}
	}()
	var path pdfPath
	var saved []pdfGraphics
	unsaved := 0 // levels that text-only reading did not save beyond the limit
	fonts := make(map[string]*pdfFont)
	states := make(map[string]pdfExtGState)
	pdf.Interpret(stream, func(stack *pdf.Stack, op string) {
		if ctx.Err() != nil {
			panic(ctx.Err())
		}
		defer func() {
			if err != nil {
				panic(errPDFStopContent)
			}
		}()
		n := stack.Len()
		var args [6]pdf.Value
		for i := n - 1; i >= 0; i-- {
			arg := stack.Pop()
			if i < len(args) {
				args[i] = arg
			}
		}
		switch op {
		case "BT":
			state.tm, state.tlm, state.moved = pdfIdentity, pdfIdentity, true
			p.layout.breaks++
		case "T*":
			state.move(0, -state.leading)
			p.lineBreak()
		case "Td", "TD":
			if pdfNumbers(args[:], n, 2) {
				if op == "TD" {
					state.leading = -args[1].Float64()
				}
				state.move(args[0].Float64(), args[1].Float64())
			}
		case "Tm":
			if pdfNumbers(args[:], n, 6) {
				state.tlm = pdfMatrixOf(args[:])
				state.tm, state.moved = state.tlm, true
			}
		case "Tc", "Tw", "Tz", "TL", "Ts":
			if pdfNumbers(args[:], n, 1) {
				state.setText(op, args[0].Float64())
			}
		case "Tf":
			if n != 2 || args[0].Kind() != pdf.Name || !pdfNumbers(args[1:], n-1, 1) {
				err = errors.New("invalid font operands")
				return
			}
			name := args[0].Name()
			if _, found := fonts[name]; !found {
				font := resources.Key("Font").Key(name)
				if p.textOnly && font.IsNull() {
					fonts[name] = pdfDefaultFont
				} else {
					fonts[name] = p.newFont(font)
				}
			}
			state.font, state.size = fonts[name], args[1].Float64()
		case "gs":
			if n != 1 || args[0].Kind() != pdf.Name {
				if !p.textOnly {
					err = errors.New("invalid graphics state operands")
				}
				return
			}
			selected, stateErr := p.graphicsState(ctx, resources, args[0].Name(), budget, states)
			var malformed pdfMalformedState
			switch {
			case stateErr == nil:
				selected.apply(&state)
			case !p.textOnly || !errors.As(stateErr, &malformed):
				err = stateErr
			}
		case "Tj", "'", "\"", "TJ":
			err = p.showText(ctx, op, args[:], n, &state)
		case "Do":
			if n != 1 || args[0].Kind() != pdf.Name {
				if n != 1 || !p.textOnly {
					err = errors.New("invalid painted object reference")
				}
				return
			}
			err = p.paintObject(ctx, resources, args[0].Name(), budget, depth, state)
		case "BI":
			// Text-only reading has replaced every inline image that has an end.
			err = errors.New("inline image cannot be inspected safely")
		case "q":
			if len(saved) >= 64 {
				if p.textOnly {
					unsaved++
					return
				}
				err = errors.New("maximum graphics state nesting exceeded")
				return
			}
			saved = append(saved, state)
		case "Q":
			switch {
			case unsaved > 0:
				unsaved--
			case len(saved) > 0:
				state = saved[len(saved)-1]
				saved = saved[:len(saved)-1]
			}
		case "w":
			if pdfNumbers(args[:], n, 1) {
				state.width = args[0].Float64()
			}
		case "cm":
			if pdfNumbers(args[:], n, 6) {
				state.transform(args[0].Float64(), args[1].Float64(), args[2].Float64(), args[3].Float64())
				state.ctm = pdfMatrixOf(args[:]).mul(state.ctm)
			}
		case "m", "l", "c", "v", "y", "h", "re":
			path.operator(op, args[:], n, state.scale)
		case "S", "s":
			p.other = p.other || path.complex || path.moves != 1 || path.segments != 1 || state.width < 0 || state.width*state.scale > maxPDFRuleWidth
			path = pdfPath{}
		case "f", "F", "f*", "B", "B*", "b", "b*":
			p.other = p.other || path.complex || path.moves != 1 || path.segments != 1 || !path.rect
			path = pdfPath{}
		case "n":
			path = pdfPath{}
		case "sh":
			p.other = true
		}
		if err == nil {
			err = p.checkText()
		}
	})
	if err == nil && depth == 0 {
		p.flushLine()
		err = p.checkText()
	}
	return err
}

// showText reads one text operator. Text-only reading ignores an operand that
// should hold text and does not; any other invalid operand is an error.
func (p *pdfPaint) showText(ctx context.Context, op string, args []pdf.Value, n int, state *pdfGraphics) error {
	switch op {
	case "TJ":
		if n != 1 || args[0].Kind() != pdf.Array {
			if n == 1 && p.textOnly {
				return nil
			}
			return errors.New("invalid text array")
		}
		for i := range args[0].Len() {
			item := args[0].Index(i)
			switch item.Kind() {
			case pdf.String:
				if err := p.decodeText(ctx, item.RawString(), state); err != nil {
					return err
				}
			case pdf.Integer, pdf.Real:
				state.tm = state.tm.translate(-item.Float64()/1000*state.size*state.hscale, 0)
			default:
				if !p.textOnly {
					return errors.New("invalid text array element")
				}
			}
		}
	case "\"":
		if n != 3 || !pdfNumbers(args, 2, 2) || args[2].Kind() != pdf.String {
			if n == 3 && pdfNumbers(args, 2, 2) && p.textOnly {
				return nil
			}
			return errors.New("invalid double-quote text operands")
		}
		state.wordSpace, state.charSpace = args[0].Float64(), args[1].Float64()
		state.move(0, -state.leading)
		p.lineBreak()
		return p.decodeText(ctx, args[2].RawString(), state)
	default:
		if n != 1 || args[0].Kind() != pdf.String {
			if n == 1 && p.textOnly {
				return nil
			}
			return errors.New("invalid text operands")
		}
		if op == "'" {
			state.move(0, -state.leading)
			p.lineBreak()
		}
		return p.decodeText(ctx, args[0].RawString(), state)
	}
	return nil
}

// decodeText buffers the decoded text of a shown string in the current line.
func (p *pdfPaint) decodeText(ctx context.Context, raw string, state *pdfGraphics) error {
	if raw == "" {
		return nil
	}
	p.shown = true
	if state.font == nil {
		p.decodingLoss = true
		return nil
	}
	runes, visible := 0, false
	if state.font.encoder != nil {
		err := state.font.encoder.decode(ctx, raw, func(text string) error {
			for _, r := range text {
				runes++
				if !pdfKeptRune(r) {
					p.decodingLoss = true
					continue
				}
				if !visible {
					p.placeText(state)
					visible = true
				}
				p.decoded = true
				p.layout.line.WriteRune(r)
			}
			return p.checkText()
		})
		if err != nil {
			return err
		}
	}
	if runes == 0 {
		p.decodingLoss = true
	}
	p.advanceText(state, raw, runes, visible)
	return p.checkText()
}

// pdfKeptRune reports a decoded character that the text keeps.
func pdfKeptRune(r rune) bool {
	return r != utf8.RuneError && (!unicode.IsControl(r) || r == '\t' || r == '\n' || r == '\r')
}

func (p *pdfPaint) paintObject(ctx context.Context, resources pdf.Value, name string, budget *int64, depth int, state pdfGraphics) error {
	object := resources.Key("XObject").Key(name)
	if p.textOnly && (object.Kind() != pdf.Stream || object.Key("Subtype").Name() != "Form") {
		return nil // only forms can hold text
	}
	if object.Kind() != pdf.Stream {
		return errors.New("missing or invalid painted object")
	}
	switch object.Key("Subtype").Name() {
	case "Image":
		if err := checkPDFImage(ctx, p.source, object, resources, budget, 0); err != nil {
			return err
		}
		p.image = true
		return nil
	case "Form":
		content, err := checkPDFStream(ctx, object, budget)
		if err != nil {
			return err
		}
		formResources := object.Key("Resources")
		if formResources.IsNull() {
			formResources = resources
		}
		if matrix := object.Key("Matrix"); !matrix.IsNull() {
			var args [6]pdf.Value
			for i := range min(matrix.Len(), len(args)) {
				args[i] = matrix.Index(i)
			}
			switch {
			case matrix.Kind() == pdf.Array && matrix.Len() == 6 && pdfNumbers(args[:], len(args), 6):
				state.transform(args[0].Float64(), args[1].Float64(), args[2].Float64(), args[3].Float64())
				state.ctm = pdfMatrixOf(args[:]).mul(state.ctm)
			case p.textOnly:
				// Text-only reading keeps the text of the form without its position.
				state.ctm = pdfMatrix{}
			default:
				return errors.New("invalid form matrix")
			}
		}
		if err := checkPDFFonts(ctx, formResources, budget); err != nil {
			return err
		}
		return p.inspect(ctx, content, formResources, budget, depth+1, state)
	default:
		return errors.New("unsupported painted object")
	}
}
