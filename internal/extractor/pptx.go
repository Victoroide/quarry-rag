package extractor

import (
	"archive/zip"
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
)

const (
	pptxNotesLabel = "[Notes]"
	// maxPPTXRootBytes bounds what detection reads of a main part to find its root.
	maxPPTXRootBytes = 64 << 10
)

type pptxExtractor struct{}

func (e *pptxExtractor) Type() FileType { return FileTypePPTX }

// Extract returns the text of all slides, each apart from the next by a slide break. A
// slide that is hidden or has no text leaves its place empty, so the number of breaks
// before a text is the position of its slide.
func (e *pptxExtractor) Extract(ctx context.Context, r io.Reader) (string, error) {
	data, err := readSource(ctx, r)
	if err != nil {
		return "", fmt.Errorf("extractor: pptx: read: %w", err)
	}
	zr, err := openDOCXPackage(data)
	if err != nil {
		return "", fmt.Errorf("extractor: pptx: open zip: %w", err)
	}
	reader := pptxReader{pkg: newDOCXPackage(zr), read: make(map[string]bool)}
	reader.pkg.work = docxDetectionWork(ctx)
	slides, err := reader.slides(ctx)
	if err != nil {
		return "", fmt.Errorf("extractor: pptx: %w", err)
	}
	if reader.readable < 10 {
		return "", fmt.Errorf("extractor: pptx: %w", ErrNoText)
	}
	text := strings.Join(slides, domain.SlideBreak)
	if err := checkTextLimit(len(text)); err != nil {
		return "", fmt.Errorf("extractor: pptx: %w", err)
	}
	return text, nil
}

type pptxReader struct {
	pkg      *docxPackage
	read     map[string]bool // The parts that were read, by name.
	bytes    int             // Of the text of all slides, before labels and slide breaks.
	readable int             // Of the text of all slides, without separators.
}

// slides returns the text of each slide in the order of the slide list.
func (r *pptxReader) slides(ctx context.Context) ([]string, error) {
	main, err := r.pkg.relatedMainPart(ctx)
	if err != nil {
		return nil, err
	}
	rels, err := r.pkg.relationships(ctx, docxRelationshipsName(main))
	if err != nil {
		return nil, err
	}
	var ids []string
	err = r.readPart(ctx, main, "presentation", isPresentationNamespace, func(token xml.Token, depth int) error {
		element, ok := token.(xml.StartElement)
		if !ok || depth != 3 || element.Name.Local != "sldId" || !isPresentationNamespace(element.Name.Space) {
			return nil
		}
		if len(ids) == domain.MaxPDFPages {
			return fmt.Errorf("presentation exceeds maximum of %d slides", domain.MaxPDFPages)
		}
		ids = append(ids, docxAttr(element, "id", isDOCXOfficeNamespace))
		return nil
	})
	if err != nil {
		return nil, err
	}
	slides := make([]string, len(ids))
	for i, id := range ids {
		name, err := rels.explicit(main, "slide", id)
		if err != nil {
			return nil, err
		}
		if r.read[name] {
			return nil, fmt.Errorf("slide %q is listed twice", name)
		}
		if slides[i], err = r.slide(ctx, name); err != nil {
			return nil, err
		}
	}
	return slides, nil
}

// slide returns the title, the other text, the charts and diagrams, and the notes of one
// slide, or nothing for a hidden slide.
func (r *pptxReader) slide(ctx context.Context, name string) (string, error) {
	view := newSlideVisitor(slideStory, r.bytes)
	err := r.visitStory(ctx, name, "sld", isPresentationNamespace, view)
	if err != nil || view.hidden {
		return "", err
	}
	rels, err := r.pkg.relationships(ctx, docxRelationshipsName(name))
	if err != nil {
		return "", err
	}
	title, body := view.split()
	parts := []string{title, body}
	for _, graphic := range view.graphics {
		text, graphicErr := r.graphic(ctx, rels, name, graphic)
		if graphicErr != nil {
			return "", graphicErr
		}
		parts = append(parts, text)
	}
	target, err := rels.implicit(name, "notesSlide")
	if err != nil {
		return "", err
	}
	// Notes that another slide has already shown are not repeated.
	if target != "" && !r.read[target] {
		notes := newSlideVisitor(notesStory, r.bytes)
		if err := r.visitStory(ctx, target, "notes", isPresentationNamespace, notes); err != nil {
			return "", err
		}
		if _, text := notes.split(); text != "" {
			parts = append(parts, pptxNotesLabel+"\n"+text)
		}
	}
	parts = slices.DeleteFunc(parts, func(part string) bool { return part == "" })
	return strings.Join(parts, docxParagraphBreak), nil
}

// graphic returns the text of a chart or diagram, which has a part of its own.
func (r *pptxReader) graphic(ctx context.Context, rels docxRelationships, slide string, graphic slideGraphic) (string, error) {
	target, err := rels.explicit(slide, graphic.kind, graphic.id)
	if err != nil || r.read[target] {
		return "", err
	}
	if graphic.kind == chartRelationship {
		chart := slideChart{textBytes: r.bytes}
		err = r.readPart(ctx, target, "chartSpace", isChartNamespace, chart.visit)
		r.bytes = chart.textBytes
		r.readable += chart.written
		return chart.text(), err
	}
	diagram := newSlideVisitor(diagramStory, r.bytes)
	err = r.visitStory(ctx, target, "dataModel", isDiagramNamespace, diagram)
	_, text := diagram.split()
	return text, err
}

func (r *pptxReader) visitStory(ctx context.Context, name, root string, namespaceOK func(string) bool, visitor *slideVisitor) error {
	err := r.readPart(ctx, name, root, namespaceOK, visitor.visit)
	r.bytes = visitor.text.textBytes
	r.readable += visitor.text.readableBytes
	return err
}

func (r *pptxReader) readPart(ctx context.Context, name, root string, namespaceOK func(string) bool, visit func(xml.Token, int) error) error {
	part, err := r.pkg.part(name)
	if part == nil {
		return cmp.Or(err, fmt.Errorf("missing part %q", name))
	}
	r.read[name] = true
	markup := docxMarkup{visit: visit, understands: understandsPPTXMarkup}
	return readDOCXPart(part, &r.pkg.work, maxDocumentXMLBytes, func(in io.Reader) error {
		return readDOCXXML(ctx, in, root, namespaceOK, markup.token)
	})
}

func isPresentationNamespace(namespace string) bool {
	return namespace == wordprocessingml.Presentation || namespace == wordprocessingml.StrictPresentation
}

func isDrawingNamespace(namespace string) bool {
	return namespace == wordprocessingml.Drawing || namespace == wordprocessingml.StrictDrawing
}

func isDiagramNamespace(namespace string) bool {
	return namespace == wordprocessingml.Diagram || namespace == wordprocessingml.StrictDiagram
}

func isChartNamespace(namespace string) bool {
	return namespace == wordprocessingml.Chart || namespace == wordprocessingml.StrictChart
}

// understandsPPTXMarkup includes the namespace of equations. Without it, a shape with an
// equation would be replaced by its picture.
func understandsPPTXMarkup(namespace string) bool {
	return isPresentationNamespace(namespace) || isDrawingNamespace(namespace) || isDiagramNamespace(namespace) ||
		isChartNamespace(namespace) || isDOCXMathNamespace(namespace) ||
		isDOCXOfficeNamespace(namespace) || namespace == wordprocessingml.Drawing2010
}

// officeFileType tells presentations and workbooks from a Word document by the root of the main part.
// A main part whose root cannot be read counts as Word, whose reader reports the error.
func officeFileType(ctx context.Context, part *zip.File) FileType {
	root, err := officeRoot(ctx, part)
	switch {
	case err != nil || root.Local == "document":
		return FileTypeDOCX
	case root.Local == "presentation" && isPresentationNamespace(root.Space):
		return FileTypePPTX
	case root.Local == "workbook" && isSpreadsheetNamespace(root.Space):
		return FileTypeXLSX
	}
	return ""
}

func officeRoot(ctx context.Context, part *zip.File) (xml.Name, error) {
	if part == nil {
		return xml.Name{}, io.ErrUnexpectedEOF
	}
	rc, err := part.Open()
	if err != nil {
		return xml.Name{}, err
	}
	defer func() { _ = rc.Close() }()
	source, _ := docxXMLSource(ctx, io.LimitReader(rc, maxPPTXRootBytes))
	decoder := xml.NewDecoder(source)
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	for {
		token, err := decoder.RawToken()
		if err != nil {
			return xml.Name{}, err
		}
		if element, ok := token.(xml.StartElement); ok {
			scope := docxXMLScope{namespaces: map[string]string{"xml": wordprocessingml.XML}}
			element, err = scope.start(element)
			return element.Name, err
		}
	}
}
