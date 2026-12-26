package extractor

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// The names of the XML namespaces of OpenDocument. A file of an older program that uses
// other names is not read.
const (
	odfNSOffice  = "urn:oasis:names:tc:opendocument:xmlns:office:1.0"
	odfNSText    = "urn:oasis:names:tc:opendocument:xmlns:text:1.0"
	odfNSTable   = "urn:oasis:names:tc:opendocument:xmlns:table:1.0"
	odfNSStyle   = "urn:oasis:names:tc:opendocument:xmlns:style:1.0"
	odfNSDraw    = "urn:oasis:names:tc:opendocument:xmlns:drawing:1.0"
	odfNSCalcExt = "urn:org:documentfoundation:names:experimental:calc:xmlns:calcext:1.0"
	odfNSExt     = "urn:org:documentfoundation:names:experimental:office:xmlns:loext:1.0"

	odfMimetypePart = "mimetype"
	odfManifestPart = "meta-inf/manifest.xml"
	odfContentPart  = "content.xml"
	odfStylesPart   = "styles.xml"

	odfTextMimetype        = "application/vnd.oasis.opendocument.text"
	odfSpreadsheetMimetype = "application/vnd.oasis.opendocument.spreadsheet"

	maxODFMimetypeBytes = 128
	// maxODFStyles bounds the styles that a file defines. Each of them holds a few words.
	maxODFStyles = 1 << 17
	// maxODSContentBytes bounds the part with all sheets of a workbook: as much as the parts of
	// an Excel workbook can have together.
	maxODSContentBytes = 3 * maxDocumentXMLBytes
)

// odfPackage is an open OpenDocument file: a package of the same kind as a Word file, so
// the limits for the parts and for the XML are those of Word.
type odfPackage struct {
	pkg    *docxPackage
	styles odfStyles
}

// openODF opens the package and checks the type of the file and that it is not encrypted.
func openODF(ctx context.Context, data []byte, want FileType) (*odfPackage, error) {
	zr, err := openDOCXPackage(data)
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}
	if odfFileType(zr) != want {
		return nil, fmt.Errorf("the file is no %s file", want)
	}
	p := &odfPackage{pkg: newDOCXPackage(zr), styles: newODFStyles()}
	p.pkg.work = docxDetectionWork(ctx)
	if err := p.checkEncryption(); err != nil {
		return nil, err
	}
	return p, nil
}

// odfFileType returns the type of an OpenDocument package, from its mimetype part, or "". A
// template has the type of what it makes: programs also open one under the name of a text or a
// workbook.
func odfFileType(zr *zip.Reader) FileType {
	part := docxPart(zr, odfMimetypePart)
	if part == nil || part.UncompressedSize64 > maxODFMimetypeBytes {
		return ""
	}
	in, err := part.Open()
	if err != nil {
		return ""
	}
	defer func() { _ = in.Close() }()
	got, _ := io.ReadAll(io.LimitReader(in, maxODFMimetypeBytes))
	switch strings.TrimSuffix(strings.TrimSpace(string(got)), "-template") {
	case odfTextMimetype:
		return FileTypeODT
	case odfSpreadsheetMimetype:
		return FileTypeODS
	}
	return ""
}

// checkEncryption returns ErrEncryptedDocument for a file with a password: the manifest
// then names the encryption of its parts. A file without a manifest has none. The manifest is not
// read as XML, because that of OpenOffice.org 2.0 has a directive.
func (p *odfPackage) checkEncryption() error {
	part, err := p.pkg.part(odfManifestPart)
	if part == nil {
		return err
	}
	return readDOCXPart(part, &p.pkg.work, maxDOCXRelationshipsBytes, func(in io.Reader) error {
		manifest, err := io.ReadAll(in)
		if bytes.Contains(manifest, []byte(":encryption-data")) {
			return ErrEncryptedDocument
		}
		return err
	})
}

// readPart reads the XML of a part of at most limit bytes. The root is named by its namespace and
// its local name.
func (p *odfPackage) readPart(ctx context.Context, name, namespace, root string, limit uint64, visit func(xml.Token, int) error) error {
	part, err := p.pkg.part(name)
	if part == nil {
		return cmp.Or(err, fmt.Errorf("missing part %q", name))
	}
	return readDOCXPart(part, &p.pkg.work, limit, func(in io.Reader) error {
		return readDOCXXML(ctx, in, root, func(ns string) bool { return ns == namespace }, func(token xml.Token, depth int, _ map[string]string) error {
			return visit(token, depth)
		})
	})
}

func odfAttr(element xml.StartElement, namespace, local string) string {
	for _, attr := range element.Attr {
		if attr.Name.Local == local && attr.Name.Space == namespace {
			return attr.Value
		}
	}
	return ""
}

func isText(name xml.Name, local string) bool { return name.Space == odfNSText && name.Local == local }

// odfCount reads the number of repetitions of a cell, a row or a space. A value that is absent
// or no count is 1, and one too large for a number is the largest number, which the limit of the
// text refuses when something is written.
func odfCount(value string) int {
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if errors.Is(err, strconv.ErrRange) {
		return int(^uint(0) >> 1)
	}
	return max(n, 1)
}

// collapseSpace gives the characters of a file as OpenDocument reads them: a run of white
// space is one space, and none follows another or starts a paragraph. space tells whether
// the text before it ends with a space.
func collapseSpace(data []byte, space bool) (string, bool) {
	var b strings.Builder
	for _, c := range data {
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if !space {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		b.WriteByte(c)
		space = false
	}
	return b.String(), space
}

// noOtherControl keeps the line feed and the tab of a text, and gives the other control
// characters, which XML does not have, the place of a space.
func noOtherControl(r rune) rune {
	if unicode.IsControl(r) && r != '\n' && r != '\t' {
		return ' '
	}
	return r
}

// odfOwner is a reader that holds the bytes of the paragraph or cell that a line builds.
type odfOwner interface{ reserve(n int) error }

// odfLine is the text of a paragraph or a cell, built from the characters of the file and from
// the elements text:s, text:tab and text:line-break.
type odfLine struct {
	strings.Builder
	space  bool // The text is empty or ends with a space, so a space of the file adds nothing.
	owner  odfOwner
	spaces *int // What all text:s elements of the file asked for.
}

func newLine(owner odfOwner, spaces *int) odfLine {
	return odfLine{space: true, owner: owner, spaces: spaces}
}

func (l *odfLine) write(s string, space bool) error {
	if err := l.owner.reserve(len(s)); err != nil {
		return err
	}
	_, _ = l.WriteString(s)
	l.space = space
	return nil
}

// characters adds the text of the file. Runs of white space are one space, and a line does not
// start with one: only text:s adds more.
func (l *odfLine) characters(data []byte) error {
	text, space := collapseSpace(data, l.space)
	if text == "" {
		return nil
	}
	return l.write(text, space)
}

// element writes what text:s, text:tab and text:line-break stand for. The spaces of all text:s
// elements count together toward the limit, also those that are trimmed or left out later, so a
// file of many blank paragraphs cannot ask for a megabyte of spaces for each.
func (l *odfLine) element(element xml.StartElement) error {
	switch element.Name.Local {
	case "s":
		n := odfCount(odfAttr(element, odfNSText, "c"))
		if err := l.owner.reserve(n); err != nil {
			return err
		}
		if *l.spaces += n; *l.spaces > domain.MaxContentBytes {
			return ErrContentTooLarge
		}
		_, _ = l.WriteString(strings.Repeat(" ", n))
		l.space = false
	case "tab":
		return l.write("\t", false)
	case "line-break":
		return l.write("\n", false)
	}
	return nil
}

// odfBody is a reader of the body of a content part.
type odfBody interface {
	start(element xml.StartElement, depth int) error
	end(depth int) error
	characters(data []byte) error
}

// odfWalk gives the tokens of a content part to the readers: the styles to a style reader, and
// the elements of the body, from the depth first, to the body, except for the content of an
// element that the body leaves out.
type odfWalk struct {
	styleReader odfStyleReader
	body        odfBody
	first       int
	section     string
	skip        int // The depth of the element whose content is left out, or 0.
}

func (w *odfWalk) leave(depth int) error {
	w.skip = depth
	return nil
}

func (w *odfWalk) visit(token xml.Token, depth int) error {
	if depth >= 2 {
		if element, ok := token.(xml.StartElement); ok && depth == 2 {
			w.section = ""
			if element.Name.Space == odfNSOffice {
				w.section = element.Name.Local
			}
		}
		switch w.section {
		case "styles", "automatic-styles":
			return w.styleReader.visit(token, depth)
		case "body":
		default:
			return nil
		}
	}
	if w.skip != 0 {
		if _, ok := token.(xml.EndElement); ok && depth == w.skip {
			w.skip = 0
		}
		return nil
	}
	switch element := token.(type) {
	case xml.StartElement:
		if depth >= w.first {
			return w.body.start(element, depth)
		}
	case xml.EndElement:
		if depth >= w.first {
			return w.body.end(depth)
		}
	case xml.CharData:
		if depth >= w.first {
			return w.body.characters(element)
		}
	}
	return nil
}

// hides reports whether the file marks an element of text as hidden: by the style of a span, by
// the state of a field, or by the display of a section.
func (s *odfStyles) hides(element xml.StartElement) bool {
	local := element.Name.Local
	if element.Name.Space != odfNSText {
		return false
	}
	if odfAttr(element, odfNSText, "display") == "none" || local != "hidden-paragraph" && xmlTrue(odfAttr(element, odfNSText, "is-hidden")) {
		return true
	}
	return local == "span" && s.hidesText("text", odfAttr(element, odfNSText, "style-name"))
}
