package extractor

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const odfNamespaces = ` xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"` +
	` xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0" xmlns:style="urn:oasis:names:tc:opendocument:xmlns:style:1.0"` +
	` xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0" xmlns:svg="urn:oasis:names:tc:opendocument:xmlns:svg-compatible:1.0"` +
	` xmlns:fo="urn:oasis:names:tc:opendocument:xmlns:xsl-fo-compatible:1.0" xmlns:xlink="http://www.w3.org/1999/xlink"` +
	` xmlns:calcext="urn:org:documentfoundation:names:experimental:calc:xmlns:calcext:1.0" xmlns:dc="http://purl.org/dc/elements/1.1/"` +
	` xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"` +
	` xmlns:loext="urn:org:documentfoundation:names:experimental:office:xmlns:loext:1.0"`

// odfFile is the parts of an OpenDocument package that a test sets. An empty part is left out.
type odfFile struct {
	mimetype, content, styles, manifest string
}

func (f odfFile) data(t testing.TB) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, part := range []struct{ name, body string }{
		{"mimetype", f.mimetype}, {"content.xml", f.content}, {"styles.xml", f.styles}, {"META-INF/manifest.xml", f.manifest},
	} {
		if part.body == "" {
			continue
		}
		w, err := zw.Create(part.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(part.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func odfContent(automatic, body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><office:document-content` + odfNamespaces + `><office:automatic-styles>` + automatic +
		`</office:automatic-styles><office:body>` + body + `</office:body></office:document-content>`
}

func odfCommonStyles(common string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><office:document-styles` + odfNamespaces + `><office:styles>` + common +
		`</office:styles></office:document-styles>`
}

// odt returns a text with a body and the styles of its content and of the file.
func odt(t testing.TB, automatic, common, body string) []byte {
	t.Helper()
	f := odfFile{mimetype: odfTextMimetype, content: odfContent(automatic, `<office:text>`+body+`</office:text>`)}
	if common != "" {
		f.styles = odfCommonStyles(common)
	}
	return f.data(t)
}

func readODT(t testing.TB, data []byte) (string, error) {
	t.Helper()
	return (&odtExtractor{}).Extract(context.Background(), bytes.NewReader(data))
}

const odfEncryptedManifest = `<manifest:manifest` + odfNamespaces + `><manifest:file-entry manifest:full-path="/"/>` +
	`<manifest:file-entry manifest:full-path="content.xml"><manifest:encryption-data manifest:checksum-type="SHA1"/></manifest:file-entry></manifest:manifest>`

func TestEncryptedTextIsRefused(t *testing.T) {
	file := odfFile{mimetype: odfTextMimetype, content: odfContent("", `<office:text><text:p>secret text</text:p></office:text>`), manifest: odfEncryptedManifest}
	if _, err := readODT(t, file.data(t)); !errors.Is(err, ErrEncryptedDocument) {
		t.Fatalf("err = %v, want ErrEncryptedDocument", err)
	}
}

// OpenOffice.org 2.0 writes a directive into the manifest, which is no reason to refuse a file.
func TestAManifestWithADirectiveIsRead(t *testing.T) {
	const directive = `<?xml version="1.0"?><!DOCTYPE manifest:manifest PUBLIC "-//OpenOffice.org//DTD Manifest 1.0//EN" "Manifest.dtd">`
	file := odfFile{mimetype: odfTextMimetype, content: odfContent("", `<office:text><text:p>An old text.</text:p></office:text>`), manifest: directive + `<manifest:manifest` + odfNamespaces + `/>`}
	if text, err := readODT(t, file.data(t)); err != nil || text != "An old text." {
		t.Errorf("text = %q, err = %v", text, err)
	}
	file.manifest = directive + odfEncryptedManifest
	if _, err := readODT(t, file.data(t)); !errors.Is(err, ErrEncryptedDocument) {
		t.Errorf("a file with a password: err = %v", err)
	}
}

func TestTextOfAnotherTypeIsRefused(t *testing.T) {
	book := odfFile{mimetype: odfSpreadsheetMimetype, content: odfContent("", `<office:spreadsheet/>`)}
	if _, err := readODT(t, book.data(t)); err == nil || errors.Is(err, ErrNoText) {
		t.Fatalf("a workbook was read as a text: %v", err)
	}
	for name, data := range map[string][]byte{
		"no mimetype": odfFile{content: odfContent("", `<office:text/>`)}.data(t),
		"not a zip":   []byte("plain"),
	} {
		if _, err := readODT(t, data); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestDOCTYPEIsRefused(t *testing.T) {
	content := `<?xml version="1.0"?><!DOCTYPE x [<!ENTITY a "aaaaaaaaaa">]>` + odfContent("", `<office:text><text:p>&a;</text:p></office:text>`)[len(`<?xml version="1.0" encoding="UTF-8"?>`):]
	data := odfFile{mimetype: odfTextMimetype, content: content}.data(t)
	if _, err := readODT(t, data); err == nil || !strings.Contains(err.Error(), "directives") {
		t.Fatalf("err = %v", err)
	}
}

// bounded reads a file and fails if that takes more than a few seconds: every input below is
// one that asks for far more than the limits allow.
func bounded(t *testing.T, ex Extractor, data []byte) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	start := time.Now()
	text, err := ex.Extract(ctx, bytes.NewReader(data))
	// The race detector makes the reader more than ten times slower. Then only the 20 seconds above count.
	if elapsed := time.Since(start); elapsed > 5*time.Second && !raceDetectorEnabled {
		t.Errorf("took %v", elapsed)
	}
	return text, err
}
