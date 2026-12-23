package extractor

import (
	"context"
	"encoding/xml"
	"io"
	"slices"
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
	base     string
	hidden   docxToggle
	number   docxNumberProperties
	linked   string // The nearest style of the chain that a list level is linked to.
	numbered bool   // The numbering is resolved.

	nearestOwner string // The nearest style of the chain that owns a list level.
	ownerKnown   bool   // The nearest owner is resolved.
}

// docxStyles holds what the style sheet says about hidden text and numbering. The
// zero value hides and numbers nothing.
type docxStyles struct {
	defaults         bool // The document defaults hide text.
	defaultHides     bool // The default paragraph style hides text, resolved once.
	defaultParagraph string
	numbered         []string // Styles that name a list, in their order.
	byKey            map[docxStyleKey]docxStyle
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
		style := styles.byKey[key]
		style.hidden = hidden
		styles.byKey[key] = style
	}
	return hidden == docxToggleOn
}

// numbering returns the numbering of a paragraph style and the nearest style of its
// chain that a list level is linked to. Each property comes from the nearest style
// that sets it. Like hides, it stores the result for the whole chain, so each style is
// read once, and styles that are based on each other end the chain.
func (styles *docxStyles) numbering(id string, links map[string]bool) (number docxNumberProperties, linked string) {
	var chain []docxStyleKey
	key := docxStyleKey{"paragraph", id}
	style, exists := styles.byKey[key]
	for exists && !style.numbered {
		chain = append(chain, key)
		style.numbered = true
		styles.byKey[key] = style
		key.id = style.base
		style, exists = styles.byKey[key]
	}
	number, linked = style.number, style.linked
	for _, key := range slices.Backward(chain) {
		style := styles.byKey[key]
		number = style.number.over(number)
		if links[key.id] {
			linked = key.id
		}
		style.number, style.linked = number, linked
		styles.byKey[key] = style
	}
	return number, linked
}

// setOwner records that a paragraph style owns a list level.
func (styles *docxStyles) setOwner(id string) {
	key := docxStyleKey{"paragraph", id}
	style := styles.byKey[key]
	style.nearestOwner, style.ownerKnown = id, true
	styles.byKey[key] = style
}

// owner returns the nearest style of the chain that owns a list level, or nothing. It
// is asked after all owners are set, and stores the result for the whole chain.
func (styles *docxStyles) owner(id string) string {
	var chain []docxStyleKey
	key := docxStyleKey{"paragraph", id}
	style, exists := styles.byKey[key]
	for exists && !style.ownerKnown {
		chain = append(chain, key)
		style.ownerKnown = true
		styles.byKey[key] = style
		key.id = style.base
		style, exists = styles.byKey[key]
	}
	for _, key := range chain {
		member := styles.byKey[key]
		member.nearestOwner = style.nearestOwner
		styles.byKey[key] = member
	}
	return style.nearestOwner
}

// readStyles reads the style sheet of the main part. A sheet that is missing or
// cannot be read hides and numbers nothing and does not fail the document. Only a context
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
		p.styles.defaultHides = p.styles.hides("paragraph", p.styles.defaultParagraph)
	}
	return ctx.Err()
}

// docxStyleParser reads the styles of paragraphs, characters and lists. Formatting
// for parts of a table and formatting before a tracked change have other parents.
type docxStyleParser struct {
	styles docxStyles
	path   docxElementPath
	key    docxStyleKey
	style  docxStyle
}

func (p *docxStyleParser) visit(token xml.Token, depth int) error {
	switch element := token.(type) {
	case xml.StartElement:
		p.path[depth-1] = element.Name
		p.start(element, depth)
	case xml.EndElement:
		if depth == 2 && p.key.id != "" {
			p.styles.byKey[p.key] = p.style
			if p.style.number.id != 0 {
				p.styles.numbered = append(p.styles.numbered, p.key.id)
			}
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
		if kind != "paragraph" && kind != "character" && kind != "numbering" {
			return
		}
		p.key = docxStyleKey{kind, docxAttr(element, "styleId", isDOCXWordNamespace)}
		if kind == "paragraph" && docxAttr(element, "default", isDOCXWordNamespace) != "" && docxToggleValue(element, "default") == docxToggleOn {
			p.styles.defaultParagraph = p.key.id
		}
	case p.path.within(depth, "style") && docxElementIs(element.Name, "basedOn"):
		p.style.base = docxAttr(element, "val", isDOCXWordNamespace)
	case p.path.within(depth, "style", "rPr") && docxElementIs(element.Name, "vanish"):
		p.style.hidden = docxToggleValue(element, "val")
	case p.path.within(depth, "style", "pPr", "numPr") && isDOCXWordNamespace(element.Name.Space):
		p.style.number.set(element)
	case p.path.within(depth, "docDefaults", "rPrDefault", "rPr") && docxElementIs(element.Name, "vanish"):
		p.styles.defaults = docxToggleValue(element, "val") == docxToggleOn
	}
}

// docxElementPath holds the open elements of a part, starting with its root.
type docxElementPath [maxDOCXXMLDepth]xml.Name

// within reports whether the element at depth has exactly these parents below the
// root.
func (path *docxElementPath) within(depth int, parents ...string) bool {
	if depth != len(parents)+2 {
		return false
	}
	for i, parent := range parents {
		if !docxElementIs(path[i+1], parent) {
			return false
		}
	}
	return true
}
