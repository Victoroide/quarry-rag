package extractor

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
)

type sniffCase struct {
	name string
	data []byte
	want FileType
}

const textWithPDFMarker = "# PDF internals\n\nEvery file starts with a header such as %PDF-1.7 followed by a binary comment.\n"

// pdfMarkerCases places a PDF header at different offsets of text, PDF and DOCX files.
func pdfMarkerCases(t testing.TB) []sniffCase {
	t.Helper()
	ascii, compressed := fuzzPDF(t, false), fuzzPDF(t, true)
	asciiBody, _, _ := bytes.Cut(ascii, []byte("xref"))
	compressedBody, _, _ := bytes.Cut(compressed, []byte("xref"))
	after := func(prefix string, pdf []byte) []byte { return append([]byte(prefix), pdf...) }
	return []sniffCase{
		{"text that mentions a pdf header", []byte(textWithPDFMarker), FileTypeText},
		{"ascii pdf", ascii, FileTypePDF},
		{"binary pdf", compressed, FileTypePDF},
		{"ascii pdf after text", after("garbage before the header\n", ascii), FileTypePDF},
		{"binary pdf after text", after("garbage before the header\n", compressed), FileTypePDF},
		{"truncated binary pdf after text", after("garbage before the header\n", compressedBody), FileTypePDF},
		{"pdf after http header", after("HTTP/1.1 200 OK\r\nContent-Type: application/pdf\r\n\r\n", ascii), FileTypePDF},
		{"pdf after utf8 bom", after("\xef\xbb\xbf", ascii), FileTypePDF},
		{"pdf after utf16 bom", after("\xff\xfe", ascii), FileTypePDF},
		{"pdf after newlines", after("\n\n", ascii), FileTypePDF},
		{"pdf after binary bytes", after("\x00\x01\x02\x03", ascii), FileTypePDF},
		{"markdown that fences a pdf", []byte("# A minimal PDF\n\n```\n" + string(ascii) + "```\n\nEach object is numbered.\n"), FileTypeText},
		{"docx with a stored pdf", docxWithStoredPDF(t, compressed), FileTypeDOCX},
		{"text that starts with a pdf header", []byte("%PDF- is how every file starts.\n"), FileTypePDF},
		{"text that ends with the pdf end marker", []byte("A file starts with %PDF-1.7 and its last line is\n\n%%EOF\n"), FileTypePDF},
		{"truncated ascii pdf after text", after("garbage before the header\n", asciiBody), FileTypeText},
		{"last marker offset", after(strings.Repeat("a", 1019), ascii), FileTypePDF},
		{"marker past the last offset", after(strings.Repeat("a", 1020), ascii), FileTypeText},
		{"marker at byte 1024", after(strings.Repeat("a", 1024), ascii), FileTypeText},
	}
}

func docxWithStoredPDF(t testing.TB, pdf []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, part := range []struct {
		name   string
		method uint16
		data   []byte
	}{
		{"[Content_Types].xml", zip.Deflate, []byte("<Types/>")},
		{"word/media/attachment.pdf", zip.Store, pdf},
		{"word/document.xml", zip.Deflate, []byte("<document/>")},
	} {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: part.name, Method: part.method})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(part.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(buf.Bytes()[:min(buf.Len(), 1024)], []byte("%PDF-")) {
		t.Fatal("the stored PDF header is not near the start of the package")
	}
	return buf.Bytes()
}

func TestSniffDetectsTypesWithoutExtension(t *testing.T) {
	for _, tt := range append([]sniffCase{
		{"pdf", []byte("%PDF-1.7\n"), FileTypePDF},
		{"pdf prefix", append(bytes.Repeat([]byte{0}, 100), []byte("%PDF-1.7")...), FileTypePDF},
		{"docx", docxPartsBytes(t, map[string]string{"word/document.xml": "document"}), FileTypeDOCX},
		{"relationship", docxPartsBytes(t, map[string]string{"_rels/.rels": docxtest.Relationships(docxtest.Relationship(testDOCXOfficeNS, "officeDocument", "main", "custom/main.xml")), "custom/main.xml": "document"}), FileTypeDOCX},
		{"relationship missing part", docxPartsBytes(t, map[string]string{"_rels/.rels": docxtest.Relationships(docxtest.Relationship(testDOCXOfficeNS, "officeDocument", "main", "word/document.xml"))}), FileTypeDOCX},
		{"doc", buildCFB(t, []cfbStream{{name: "WordDocument", data: []byte("document")}}, cfbOptions{}), FileTypeDOC},
		{"utf8", []byte("Plain text 世界 🌍"), FileTypeText},
		{"utf8 sample boundary", []byte(strings.Repeat("x", 8191) + "世界"), FileTypeText},
		{"utf16le", []byte{0xff, 0xfe, 'a', 0}, FileTypeText},
		{"utf16be", []byte{0xfe, 0xff, 0, 'a'}, FileTypeText},
		{"empty", nil, ""},
		{"nul", []byte("binary\x00file"), ""},
		{"invalid utf8", []byte{0xff, 0x80}, ""},
		{"invalid utf8 at sample boundary", append(bytes.Repeat([]byte{'a'}, 8191), 0xff, 0x80), ""},
		{"other zip", docxPartsBytes(t, map[string]string{"other.xml": "document"}), ""},
		{"other compound", buildCFB(t, []cfbStream{{name: "Workbook", data: []byte("sheet")}}, cfbOptions{}), ""},
		{"truncated zip", []byte("PK\x03\x04"), ""},
		{"truncated compound", []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}, ""},
		{"pdf beyond prefix", append(bytes.Repeat([]byte{0}, 1024), []byte("%PDF-1.7")...), ""},
	}, pdfMarkerCases(t)...) {
		t.Run(tt.name, func(t *testing.T) {
			if got := Sniff(tt.data); got != tt.want {
				t.Fatalf("type=%q, want %q", got, tt.want)
			}
		})
	}
}

func TestSniffPDFEndMarker(t *testing.T) {
	// The end marker lies past the text sample, so only the tail decides.
	body := "The header is %PDF-1.7.\n" + strings.Repeat("x", 8<<10) + "\n%%EOF"
	for _, tt := range []struct {
		name string
		tail string
		want FileType
	}{
		{"no tail", "", FileTypePDF},
		{"nul", "\x00", FileTypePDF},
		{"tab", "\t", FileTypePDF},
		{"line feed", "\n", FileTypePDF},
		{"form feed", "\f", FileTypePDF},
		{"carriage return", "\r", FileTypePDF},
		{"space", " ", FileTypePDF},
		{"vertical tab", "\v", FileTypeText},
		{"no-break space", "\u00a0", FileTypeText},
		{"most white space", strings.Repeat("\n", 1019), FileTypePDF},
		{"white space past the tail", strings.Repeat("\n", 1020), FileTypeText},
		{"only white space in the tail", strings.Repeat("\n", 1025), FileTypeText},
		{"other text", "\nAnd then the file ends.", FileTypeText},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Sniff([]byte(body + tt.tail)); got != tt.want {
				t.Fatalf("type=%q, want %q", got, tt.want)
			}
		})
	}
}

func TestSniffPrefersOLESignatureOverLaterPDFHeader(t *testing.T) {
	data, err := os.ReadFile("testdata/stories.doc")
	if err != nil {
		t.Fatal(err)
	}
	copy(data[512:], "%PDF-")
	if got := Sniff(data); got != FileTypeDOC {
		t.Fatalf("type=%q, want %q", got, FileTypeDOC)
	}
}

func TestResolveReconcilesExtensionAndContent(t *testing.T) {
	ascii, compressed := fuzzPDF(t, false), fuzzPDF(t, true)
	prefixed := append([]byte("garbage before the header\n"), ascii...)
	for _, tt := range []struct {
		name string
		data []byte
		want FileType
		err  error
	}{
		{"file.PDF", []byte("%PDF-1.4"), FileTypePDF, nil},
		{"file", []byte("%PDF-1.4"), FileTypePDF, nil},
		{"file.bin", []byte("plain text"), FileTypeText, nil},
		{"file.txt", []byte("plain text"), FileTypeText, nil},
		{"file.md", []byte("plain text"), FileTypeText, nil},
		{"file.markdown", []byte("plain text"), FileTypeText, nil},
		{"file.docx", []byte("%PDF-1.4"), "", ErrTypeMismatch},
		{"file.pdf", []byte("plain text"), "", ErrTypeMismatch},
		{"file.txt", []byte{0, 0xff}, "", ErrUnsupportedType},
		{"file.pdf", []byte{0, 0xff}, "", ErrUnsupportedType},
		{"file", []byte{0, 0xff}, "", ErrUnsupportedType},
		{"pdf-notes.md", []byte(textWithPDFMarker), FileTypeText, nil},
		{"notes.txt", []byte(textWithPDFMarker), FileTypeText, nil},
		{"pdf-notes", []byte(textWithPDFMarker), FileTypeText, nil},
		{"ascii.txt", ascii, "", ErrTypeMismatch},
		{"ascii.md", ascii, "", ErrTypeMismatch},
		{"binary.txt", compressed, "", ErrTypeMismatch},
		{"binary.md", compressed, "", ErrTypeMismatch},
		{"prefixed.pdf", prefixed, FileTypePDF, nil},
		{"prefixed.txt", prefixed, "", ErrTypeMismatch},
		{"document.docx", docxWithStoredPDF(t, compressed), FileTypeDOCX, nil},
	} {
		t.Run(tt.name+string(tt.data[:min(len(tt.data), 16)]), func(t *testing.T) {
			got, err := Resolve(tt.name, tt.data)
			if got != tt.want || !errors.Is(err, tt.err) {
				t.Fatalf("type=%q err=%v; want %q %v", got, err, tt.want, tt.err)
			}
		})
	}
}

func TestTextExtractorNormalizesEncoding(t *testing.T) {
	for _, tt := range []struct {
		name string
		data []byte
		want string
	}{
		{"utf8 bom", []byte("\xef\xbb\xbf  Readable plain text  "), "Readable plain text"},
		{"nul", []byte("Readable\x00 text \x00"), "Readable text"},
		{"unpaired surrogate in utf16", []byte{0xff, 0xfe, 'a', 0, 0x3c, 0xd8, 'b', 0}, "a\uFFFDb"},
		{"utf16le", []byte{0xff, 0xfe, 'H', 0, 'e', 0, 'l', 0, 'l', 0, 'o', 0, ' ', 0, 'w', 0, 'o', 0, 'r', 0, 'l', 0, 'd', 0}, "Hello world"},
		{"utf16be", []byte{0xfe, 0xff, 0, 'H', 0, 'e', 0, 'l', 0, 'l', 0, 'o', 0, ' ', 0, 'w', 0, 'o', 0, 'r', 0, 'l', 0, 'd'}, "Hello world"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := New(FileTypeText).Extract(t.Context(), bytes.NewReader(tt.data))
			if err != nil || got != tt.want {
				t.Fatalf("text=%q err=%v; want %q", got, err, tt.want)
			}
		})
	}
	if got := ContentTypeFromFileType(FileTypeText); got != "text/plain; charset=utf-8" {
		t.Fatalf("content type=%q", got)
	}
}

func TestEmptyExtractedTextUsesSentinel(t *testing.T) {
	_, err := New(FileTypeText).Extract(t.Context(), strings.NewReader(" "))
	if !errors.Is(err, ErrNoText) {
		t.Fatalf("empty text: %v", err)
	}
	_, err = New(FileTypeDOCX).Extract(t.Context(), bytes.NewReader(docxPartsBytes(t, map[string]string{"word/document.xml": `<document/>`})))
	if !errors.Is(err, ErrNoText) {
		t.Fatalf("empty docx: %v", err)
	}
	_, err = New(FileTypeDOC).Extract(t.Context(), bytes.NewReader(docFixture(t, docCompressedPiece(t, " \r"))))
	if !errors.Is(err, ErrNoText) {
		t.Fatalf("empty doc: %v", err)
	}
}

func TestTextLimitAppliesAfterDecoding(t *testing.T) {
	data := append([]byte{0xff, 0xfe}, bytes.Repeat([]byte{0x4c, 0x75}, domain.MaxContentBytes/3+1)...)
	_, err := New(FileTypeText).Extract(t.Context(), bytes.NewReader(data))
	if !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("decoded text limit: %v", err)
	}
}

func TestSniffRejectsMalformedCompoundDirectory(t *testing.T) {
	data := buildCFB(t, []cfbStream{{name: "WordDocument"}}, cfbOptions{})
	binary.LittleEndian.PutUint32(data[48:], 0xfffffffe)
	if got := Sniff(data); got != "" {
		t.Fatalf("malformed compound type=%q", got)
	}
}

func TestSniffRequiresWordDocumentStream(t *testing.T) {
	data := buildCFB(t, []cfbStream{{name: "WordDocument"}}, cfbOptions{})
	data[2*512+128+66] = 1
	if got := Sniff(data); got != "" {
		t.Fatalf("storage entry identified as %q", got)
	}
}

func TestResolveContextHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ResolveContext(ctx, "notes.txt", []byte("Plain text contents")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled detection: %v", err)
	}
}

// Word, Excel and PowerPoint store a file that needs a password for opening as
// a compound file with these two streams, whatever the extension is.
func TestResolveNamesProtectedPackages(t *testing.T) {
	protected := buildCFB(t, []cfbStream{{name: "EncryptionInfo"}, {name: "EncryptedPackage"}}, cfbOptions{})
	for _, name := range []string{"report.docx", "report", "report.bin", "report.xlsx", "report.doc", "report.pdf"} {
		if _, err := Resolve(name, protected); !errors.Is(err, ErrEncryptedDocument) {
			t.Errorf("%s: %v, want %v", name, err, ErrEncryptedDocument)
		}
	}
	if got := Sniff(protected); got != "" {
		t.Errorf("protected package identified as %q", got)
	}

	other := buildCFB(t, []cfbStream{{name: "Workbook"}, {name: "EncryptionInfo"}}, cfbOptions{})
	for _, name := range []string{"report.docx", "report"} {
		if _, err := Resolve(name, other); !errors.Is(err, ErrUnsupportedType) {
			t.Errorf("other compound file %s: %v, want %v", name, err, ErrUnsupportedType)
		}
	}

	// A DOC file can hold a protected package as an embedded object.
	document := []cfbStream{{name: "WordDocument"}}
	object := cfbOptions{embedded: []cfbStream{{name: "EncryptedPackage"}}}
	if got, err := Resolve("report.doc", buildCFB(t, document, object)); err != nil || got != FileTypeDOC {
		t.Errorf("document with a protected object: %q, %v", got, err)
	}
	reversed := buildCFB(t, []cfbStream{{name: "EncryptedPackage"}, {name: "WordDocument"}}, cfbOptions{})
	if got, err := Resolve("report.doc", reversed); err != nil || got != FileTypeDOC {
		t.Errorf("document after a protected object: %q, %v", got, err)
	}

	storage := bytes.Clone(protected)
	name := docUnicodePiece("EncryptedPackage").data
	storage[bytes.Index(storage, name)+66] = 1
	if _, err := Resolve("report.docx", storage); !errors.Is(err, ErrUnsupportedType) {
		t.Errorf("storage with the name of the stream: %v", err)
	}
	broken := bytes.Clone(protected)
	binary.LittleEndian.PutUint32(broken[48:], 0xfffffffe)
	if _, err := Resolve("report.docx", broken); !errors.Is(err, ErrUnsupportedType) {
		t.Errorf("broken directory: %v", err)
	}
}

func TestResolveNamesTheFirstInvalidByteInTheSample(t *testing.T) {
	for _, tt := range []struct {
		name string
		data []byte
		at   int64
	}{
		{"first byte", []byte{0xff, 0x80}, 0},
		{"Latin-1 letter", []byte("caf\xe9 au lait"), 3},
		{"after a byte order mark", []byte("\xef\xbb\xbfcaf\xe9"), 6},
		{"letter cut by the end of the sample", append(bytes.Repeat([]byte{'a'}, 8191), 0xff, 0x80), 8191},
		{"continuation byte behind the sample", append(bytes.Repeat([]byte{'a'}, 8192), 0x80, 'a'), 8192},
		{"continuation bytes across its end", append(bytes.Repeat([]byte{'a'}, 8190), 0x80, 0x80, 0x80), 8190},
		{"continuation byte after a whole letter", append(bytes.Repeat([]byte{'a'}, 8190), 0xc3, 0xa9, 0x80), 8192},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Resolve("notes.txt", tt.data)
			var invalid *InvalidTextError
			if !errors.As(err, &invalid) || invalid.Offset != tt.at {
				t.Fatalf("err=%v; want an invalid byte at %d", err, tt.at)
			}
			if !errors.Is(err, ErrUnsupportedType) {
				t.Fatalf("err=%v does not keep the identity of an unsupported type", err)
			}
		})
	}
	// A NUL byte marks a binary file, whatever follows it.
	_, err := Resolve("notes.txt", []byte("a\x00\xff"))
	var invalid *InvalidTextError
	if !errors.Is(err, ErrUnsupportedType) || errors.As(err, &invalid) {
		t.Fatalf("binary file: %v", err)
	}
}
