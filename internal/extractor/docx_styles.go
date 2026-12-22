package extractor

import (
	"context"
	"encoding/xml"
	"io"
)

// docxToggle is an on/off property that can be absent.
type docxToggle uint8

const (
	docxToggleUnset docxToggle = iota
	docxToggleOff
	docxToggleOn
)

// docxToggleValue reads the value of an on/off property that is present.
func docxToggleValue(element xml.StartElement, attribute string) docxToggle {
	switch docxAttr(element, attribute, isDOCXWordNamespace) {
	case "0", "false", "off":
		return docxToggleOff
	}
	return docxToggleOn
}

type docxStyleKey struct{ kind, id string }

type docxStyle struct {
	base   string
	hidden docxToggle
}

// docxStyles holds what the style sheet says about hidden text. The zero value
// hides nothing.
type docxStyles struct {
	defaults     bool // The document defaults hide text.
	defaultHides bool // The default paragraph style hides text, resolved once.
	byKey        map[docxStyleKey]docxStyle
}

// hides reports whether a paragraph or character style hides its text. The value
// nearest to the style counts, and then that of the document defaults, also for a
// style that does not exist. It is stored for the whole chain of styles, so each
// style is read once, and styles that are based on each other change nothing.
func (styles *docxStyles) hides(kind, id string) bool {
	var chain []docxStyleKey
	unset := docxToggleOff
	if styles.defaults {
		unset = docxToggleOn
	}
	hidden := unset
	for key := (docxStyleKey{kind, id}); ; {
		style, exists := styles.byKey[key]
		if !exists {
			break
		}
		if style.hidden != docxToggleUnset {
			hidden = style.hidden
			break
		}
		chain = append(chain, key)
		style.hidden = unset
		styles.byKey[key] = style
		key.id = style.base
	}
	for _, key := range chain {
		styles.byKey[key] = docxStyle{hidden: hidden}
	}
	return hidden == docxToggleOn
}

// readStyles reads the style sheet of the main part. A sheet that is missing or
// cannot be read hides nothing and does not fail the document. Only a context
// error is returned.
func (p *docxPackage) readStyles(ctx context.Context, main string, relationships docxRelationships) error {
	name, err := relationships.implicit(main, "styles")
	if err != nil {
		return ctx.Err()
	}
	if relationships.byKind == nil && main == docxDefaultMainPart {
		name = "word/styles.xml"
	}
	part, err := p.part(name)
	if err != nil || part == nil {
		return ctx.Err()
	}
	parser := docxStyleParser{styles: docxStyles{byKey: make(map[docxStyleKey]docxStyle)}}
	markup := docxMarkup{visit: parser.visit}
	err = readDOCXPart(part, &p.work, maxDocumentXMLBytes, func(r io.Reader) error {
		return readDOCXXML(ctx, r, "styles", isDOCXWordNamespace, markup.token)
	})
	if err == nil {
		p.styles = parser.styles
		p.styles.defaultHides = p.styles.hides("paragraph", parser.defaultParagraph)
	}
	return ctx.Err()
}

// docxStyleParser reads the styles of paragraphs and characters. Formatting for
// parts of a table and formatting before a tracked change have other parents.
type docxStyleParser struct {
	styles           docxStyles
	defaultParagraph string
	elements         [maxDOCXXMLDepth]xml.Name
	key              docxStyleKey
	style            docxStyle
}

func (p *docxStyleParser) visit(token xml.Token, depth int) error {
	switch element := token.(type) {
	case xml.StartElement:
		p.elements[depth-1] = element.Name
		p.start(element, depth)
	case xml.EndElement:
		if depth == 2 && p.key.id != "" {
			p.styles.byKey[p.key] = p.style
			p.key = docxStyleKey{}
		}
	}
	return nil
}

func (p *docxStyleParser) start(element xml.StartElement, depth int) {
	switch {
	case depth == 2 && docxElementIs(element.Name, "style"):
		kind := docxAttr(element, "type", isDOCXWordNamespace)
		p.key, p.style = docxStyleKey{}, docxStyle{}
		if kind != "paragraph" && kind != "character" {
			return
		}
		p.key = docxStyleKey{kind, docxAttr(element, "styleId", isDOCXWordNamespace)}
		if kind == "paragraph" && docxAttr(element, "default", isDOCXWordNamespace) != "" && docxToggleValue(element, "default") == docxToggleOn {
			p.defaultParagraph = p.key.id
		}
	case p.within(depth, "style") && docxElementIs(element.Name, "basedOn"):
		p.style.base = docxAttr(element, "val", isDOCXWordNamespace)
	case p.within(depth, "style", "rPr") && docxElementIs(element.Name, "vanish"):
		p.style.hidden = docxToggleValue(element, "val")
	case p.within(depth, "docDefaults", "rPrDefault", "rPr") && docxElementIs(element.Name, "vanish"):
		p.styles.defaults = docxToggleValue(element, "val") == docxToggleOn
	}
}

// within reports whether the element at depth has exactly these parents below the
// root.
func (p *docxStyleParser) within(depth int, parents ...string) bool {
	if depth != len(parents)+2 {
		return false
	}
	for i, parent := range parents {
		if !docxElementIs(p.elements[i+1], parent) {
			return false
		}
	}
	return true
}
