package testutil

import (
	"archive/zip"
	"bytes"
	"testing"
)

const (
	// ODTMimetype is the type that a text of OpenDocument states.
	ODTMimetype = "application/vnd.oasis.opendocument.text"
	// ODSMimetype is the type that a workbook of OpenDocument states.
	ODSMimetype = "application/vnd.oasis.opendocument.spreadsheet"

	odfNamespaces = ` xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"` +
		` xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0" xmlns:style="urn:oasis:names:tc:opendocument:xmlns:style:1.0"` +
		` xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0"`

	// odfEncryption is a manifest that names an encrypted part.
	odfEncryption = `<manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0"><manifest:file-entry manifest:full-path="content.xml">` +
		`<manifest:encryption-data manifest:checksum-type="SHA1"/></manifest:file-entry></manifest:manifest>`
)

// OpenDocument returns a package with the given type, automatic styles and content of the body, which
// holds office:text or office:spreadsheet.
func OpenDocument(t testing.TB, mimetype, automatic, body string) []byte {
	t.Helper()
	return odfPackage(t, mimetype, automatic, body, "")
}

// EncryptedOpenDocument is OpenDocument for a file with a password: its manifest names the encryption.
func EncryptedOpenDocument(t testing.TB, mimetype, body string) []byte {
	t.Helper()
	return odfPackage(t, mimetype, "", body, odfEncryption)
}

func odfPackage(t testing.TB, mimetype, automatic, body, manifest string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	content := `<?xml version="1.0" encoding="UTF-8"?><office:document-content` + odfNamespaces + `><office:automatic-styles>` + automatic +
		`</office:automatic-styles><office:body>` + body + `</office:body></office:document-content>`
	parts := []struct{ name, data string }{{"mimetype", mimetype}, {"content.xml", content}}
	if manifest != "" {
		parts = append(parts, struct{ name, data string }{"META-INF/manifest.xml", manifest})
	}
	for _, part := range parts {
		w, err := zw.Create(part.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write([]byte(part.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
