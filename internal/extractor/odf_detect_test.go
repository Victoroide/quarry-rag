package extractor

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestResolveReadsOpenDocumentByItsType(t *testing.T) {
	text := odt(t, "", "", `<text:p>A text of words.</text:p>`)
	book := ods(t, "", odsSheet("S", odsRows([]string{"A", "B"}, []string{"x", "#1"})))
	templateText := odfFile{mimetype: odfTextMimetype + "-template", content: odfContent("", `<office:text><text:p>A template.</text:p></office:text>`)}.data(t)
	templateBook := odfFile{mimetype: odfSpreadsheetMimetype + "-template", content: odfContent("", `<office:spreadsheet/>`)}.data(t)
	for _, tt := range []struct {
		name string
		data []byte
		want FileType
	}{
		{"a.odt", text, FileTypeODT}, {"A.ODT", text, FileTypeODT}, {"a.ods", book, FileTypeODS}, {"a.odt", templateText, FileTypeODT}, {"a.ods", templateBook, FileTypeODS},
	} {
		if ft, err := Resolve(tt.name, tt.data); err != nil || ft != tt.want {
			t.Errorf("%s: type %q, error %v; want %q", tt.name, ft, err, tt.want)
		}
		if got := Sniff(tt.data); got != tt.want {
			t.Errorf("%s: sniffed %q, want %q", tt.name, got, tt.want)
		}
	}
}

// A file that is not what its name says gets the answer of a text named .docx or .xlsx.
func TestResolveRefusesAnOpenDocumentNameThatTheContentDoesNotHave(t *testing.T) {
	text := odt(t, "", "", `<text:p>A text of words.</text:p>`)
	book := ods(t, "", odsSheet("S", odsRows([]string{"A", "B"})))
	for name, data := range map[string][]byte{
		"plain.ods": []byte("Name\tPrice\nA\t5\n"), "plain.odt": []byte("A text of words.\n"), "plain.docx": []byte("A text of words.\n"), "plain.xlsx": []byte("A text of words.\n"),
		"text.ods": text, "book.odt": book, "text.docx": text, "book.xlsx": book, "book.docx": book,
	} {
		if _, err := Resolve(name, data); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("%s: error %v, want a type mismatch", name, err)
		}
	}
	if _, err := Resolve("no.ods", []byte("PK\x03\x04 not a package")); err == nil || errors.Is(err, ErrTypeMismatch) {
		t.Errorf("a broken package named .ods: error %v", err)
	}
	// A package of Word or PowerPoint named .odt is a mismatch too.
	if _, err := Resolve("word.odt", docxPartsBytes(t, map[string]string{"word/document.xml": "document"})); !errors.Is(err, ErrTypeMismatch) {
		t.Errorf("a Word file named .odt: error %v", err)
	}
}

func TestResolveTellsAnEncryptedOpenDocumentFileAtTheExtraction(t *testing.T) {
	file := odfFile{mimetype: odfTextMimetype, content: odfContent("", `<office:text/>`), manifest: odfEncryptedManifest}.data(t)
	if ft, err := Resolve("secret.odt", file); err != nil || ft != FileTypeODT {
		t.Fatalf("type %q, error %v", ft, err)
	}
	if _, err := New(FileTypeODT).Extract(context.Background(), bytes.NewReader(file)); !errors.Is(err, ErrEncryptedDocument) {
		t.Fatalf("error %v, want ErrEncryptedDocument", err)
	}
}

func TestOpenDocumentTypesAreKnown(t *testing.T) {
	for name, want := range map[string]FileType{"a.odt": FileTypeODT, "b.ODS": FileTypeODS} {
		if ft, err := DetectFileType(name); err != nil || ft != want {
			t.Errorf("%s: %q, %v", name, ft, err)
		}
	}
	if got := ContentTypeFromFileType(FileTypeODT); got != "application/vnd.oasis.opendocument.text" {
		t.Errorf("content type of a text: %q", got)
	}
	if got := ContentTypeFromFileType(FileTypeODS); got != "application/vnd.oasis.opendocument.spreadsheet" {
		t.Errorf("content type of a workbook: %q", got)
	}
	if !KnownType(FileTypeODT) || !KnownType(FileTypeODS) {
		t.Error("the rules do not know a type")
	}
}

// The separate process reads both formats, and passes on the count of hidden parts, the reason of a
// refusal and the error of an encrypted file.
func TestSandboxReadsOpenDocument(t *testing.T) {
	hiddenSheet := `<style:style style:name="Gone" style:family="table"><style:table-properties table:display="false"/></style:style>`
	book := ods(t, hiddenSheet, odsSheet("Prices", odsRows([]string{"Article", "Price"}, []string{"A17", "#5"}))+`<table:table table:name="Old" table:style-name="Gone">`+odsRows([]string{"x", "#1"})+`</table:table>`)
	letter := odt(t, "", "", `<text:p>A letter about the prices.</text:p>`)
	sandbox, err := NewSandbox(SandboxConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ft, ctx, err := ResolveForExtraction(t.Context(), "book.ods", book)
	if err != nil || ft != FileTypeODS {
		t.Fatalf("type %q, error %v", ft, err)
	}
	text, hidden, err := sandbox.ExtractSheets(ctx, ft, book)
	if err != nil || text != "\"\fPrices\"\nArticle\tPrice\nA17\t5" || hidden.Sheets != 1 {
		t.Fatalf("text %q, hidden %+v, error %v", text, hidden, err)
	}
	if text, err = sandbox.Extract(t.Context(), FileTypeODT, letter); err != nil || text != "A letter about the prices." {
		t.Fatalf("text %q, error %v", text, err)
	}
	long := ods(t, "", odsSheet(strings.Repeat("n", maxSheetNameBytes+1), odsRows([]string{"A", "B"})))
	var refused *TableError
	if _, _, err = sandbox.ExtractSheets(t.Context(), FileTypeODS, long); !errors.As(err, &refused) {
		t.Errorf("a long name of a sheet: error %v", err)
	}
	secret := odfFile{mimetype: odfSpreadsheetMimetype, content: odfContent("", `<office:spreadsheet/>`), manifest: odfEncryptedManifest}.data(t)
	if _, _, err = sandbox.ExtractSheets(t.Context(), FileTypeODS, secret); !errors.Is(err, ErrEncryptedDocument) {
		t.Errorf("an encrypted workbook: error %v", err)
	}
}
