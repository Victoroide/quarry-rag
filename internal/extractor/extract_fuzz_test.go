package extractor

import (
	"bytes"
	"compress/zlib"
	"context"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/docxtest"
	"github.com/Victoroide/quarry-rag/internal/wordprocessingml"
)

func FuzzExtractors(f *testing.F) {
	for _, seed := range extractorFuzzSeeds(f) {
		f.Add(seed.data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		for _, ft := range []FileType{FileTypeText, FileTypePDF, FileTypeDOCX, FileTypeDOC, FileTypePPTX, FileTypeXLSX, FileTypeCSV, FileTypeODT, FileTypeODS} {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			type result struct {
				text string
				err  error
			}
			done := make(chan result, 1)
			go func() {
				text, err := New(ft).Extract(ctx, bytes.NewReader(data))
				done <- result{text, err}
			}()
			timer := time.NewTimer(5 * time.Second)
			select {
			case got := <-done:
				timer.Stop()
				cancel()
				if got.err != nil {
					continue
				}
				if !utf8.ValidString(got.text) || len(got.text) > domain.MaxContentBytes {
					t.Fatalf("%s returned invalid UTF-8 or excessive text (%d bytes)", ft, len(got.text))
				}
				if strings.ContainsRune(got.text, 0) {
					t.Fatalf("%s extraction returned NUL", ft)
				}
			case <-timer.C:
				cancel()
				t.Fatalf("%s extraction exceeded 5 seconds", ft)
			}
		}
	})
}

func extractorFuzzSeeds(t testing.TB) []struct {
	name string
	data []byte
} {
	t.Helper()
	testdata := func(name string) []byte {
		data, err := fs.ReadFile(os.DirFS("testdata"), name)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	xml := `<w:document xmlns:w="` + docxWordNamespace + `"><w:body><w:p><w:r><w:t>Document preservation requires stable storage.</w:t></w:r></w:p></w:body></w:document>`
	return []struct {
		name string
		data []byte
	}{
		{"document.pdf", fuzzPDF(t, false)},
		{"document.pdf", fuzzPDF(t, true)},
		{"document.pdf", testutil.PDFWithPageStreams(pdfArchiveText, `BT [(Opening \q hours)] TJ ET`)},
		{"document.pdf", testutil.PDFWithPageStreams(pdfArchiveText + "BI /W 1 /H 1 ID x EI Q")},
		{"document.pdf", fuzzContentPDF("BT /F2 12 Tf 72 720 Td [<0057006F>-250<00720064>] TJ 30 0 Td <0073> Tj /F3 12 Tf ( Type3) Tj ET /Scaled Do")},
		{"document.docx", docxBytes(t, xml)},
		{"document.docx", docxPartsBytes(t, map[string]string{
			"_rels/.rels":     docxtest.Relationships(docxtest.Relationship(testDOCXOfficeNS, "officeDocument", "main", "custom/main.xml")),
			"custom/main.xml": xml,
		})},
		{"document.docx", docxBytes(t, docxWithMath(wordprocessingml.Math, docxtest.Document(docxWordNamespace, testDOCXOfficeNS, docxEquationBody)))},
		{"document.docx", docxBytes(t, docxtest.Document(docxWordNamespace, testDOCXOfficeNS,
			`<w:p><w:r><w:t>Area 10</w:t></w:r><w:r><w:rPr><w:vertAlign w:val="superscript"/></w:rPr><w:t>2</w:t></w:r><w:r><w:t xml:space="preserve"> square meters.</w:t></w:r></w:p>`))},
		{"document.xlsx", testutil.XLSXBook{Sheets: []string{testutil.XLSXRows([]string{"Document preservation"}, []string{"It requires stable storage."})}}.Data(t)},
		{"document.pptx", testutil.PPTXPackage(t, testutil.PPTXTitle("Document preservation"), testutil.PPTXBox("It requires stable storage."))},
		{"document.doc", docFixture(t, docCompressedPiece(t, "Document preservation requires stable storage."))},
		{"document.doc", docFixture(t, docCompressedPiece(t, "Para one.\rPara two\x0bline\r\r\x0c\x07cell\x07\x07after\r"))},
		{"document.doc", docFixture(t, docUnicodePiece("Document preservation 世界 🌍."))},
		{"document.doc", buildCFB(t, []cfbStream{{name: "WordDocument", data: bytes.Repeat([]byte("x"), 512)}}, cfbOptions{cyclic: true})},
		{"document.doc", testdata("scripts.doc")},
		{"document.doc", testdata("tracked.doc")},
		{"document.docx", testdata("tracked.docx")},
		{"document.doc", docMalformedScripts(t, func(page []byte) { page[511] = 102 })},
		{"document.doc", docMalformedScripts(t, func(page []byte) { page[4*4+1] = 1 })},
		{"document.doc", docShortTableFixture(t)},
		{"document.txt", []byte("Plain text 世界 🌍")},
		{"document.md", []byte("# Document\nReadable text with a paragraph.")},
		{"document.txt", []byte("\xef\xbb\xbfReadable plain text")},
		{"document.txt", []byte{0xff, 0xfe, 'H', 0, 'e', 0, 'l', 0, 'l', 0, 'o', 0, ' ', 0, 'w', 0, 'o', 0, 'r', 0, 'l', 0, 'd', 0}},
		{"document.txt", []byte{0xfe, 0xff, 0, 'H', 0, 'e', 0, 'l', 0, 'l', 0, 'o', 0, ' ', 0, 'w', 0, 'o', 0, 'r', 0, 'l', 0, 'd'}},
		{"document.txt", []byte("Readable\x00 text \xff")},
		{"document.txt", []byte(strings.Repeat("x", 8191) + "世界")},
		{"document.txt", nil},
		{"document.pdf", []byte("%PDF-1.7\n")},
		{"document.docx", []byte("PK\x03\x04")},
		{"document.doc", []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}},
	}
}

func fuzzPDF(t testing.TB, compressed bool) []byte {
	t.Helper()
	data := []byte("BT /F1 12 Tf (Document preservation requires stable storage.) Tj ET")
	filter := ""
	if compressed {
		var encoded bytes.Buffer
		writer := zlib.NewWriter(&encoded)
		if _, err := writer.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		data, filter = encoded.Bytes(), " /Filter /FlateDecode"
	}
	objects := [][]byte{
		[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
		[]byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>"),
		[]byte("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>"),
		fmt.Appendf(nil, "<< /Length %d%s >>\nstream\n%s\nendstream", len(data), filter, data),
		[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"),
	}
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, object := range objects {
		offsets[i] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return out.Bytes()
}

// fuzzContentPDF returns one page with the content and the resources F1
// (Helvetica), F2 (a composite font with widths in both /W forms), F3 (a Type3
// font), Scan (an image), Heading (a form) and Scaled (a form with a matrix).
func fuzzContentPDF(content string) []byte {
	return testutil.PDFWithObjects([][]byte{
		[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
		[]byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>"),
		[]byte("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R /F2 9 0 R /F3 12 0 R >> " +
			"/XObject << /Scan 6 0 R /Heading 7 0 R /Scaled 8 0 R >> >> >>"),
		fmt.Appendf(nil, "<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"),
		[]byte("<< /Type /XObject /Subtype /Image /Width 1 /Height 1 /ColorSpace /DeviceGray /BitsPerComponent 8 /Length 1 >>\nstream\n\x00\nendstream"),
		pdfForm("", "BT /F1 12 Tf (Quarterly revenue form) Tj ET"),
		pdfForm("/Matrix [2 0 0 2 10 -360]", "BT /F2 6 Tf 0 360 Td <0057006F00720064> Tj ET"),
		[]byte("<< /Type /Font /Subtype /Type0 /BaseFont /Unicode /Encoding /Identity-H /DescendantFonts [10 0 R] /ToUnicode 11 0 R >>"),
		[]byte("<< /Type /Font /Subtype /CIDFontType2 /BaseFont /Unicode /DW 900 /W [32 [278 300] 40 126 500 1 [600]] " +
			"/CIDSystemInfo << /Registry (Adobe) /Ordering (Identity) /Supplement 0 >> >>"),
		fmt.Appendf(nil, "<< /Length %d >>\nstream\n%s\nendstream", len(pdfTextFontMap), pdfTextFontMap),
		[]byte("<< /Type /Font /Subtype /Type3 /FontMatrix [0.001 0 0 0.001 0 0] /FontBBox [0 0 0 0] /CharProcs << >> /Resources << >> " +
			"/FirstChar 32 /LastChar 34 /Widths [250 500 750] /Encoding /WinAnsiEncoding >>"),
	})
}

// FuzzPDFContent places the input in a page and compares the default text with
// the page-aware text wherever the page-aware path reads the page as text.
func FuzzPDFContent(f *testing.F) {
	for _, seed := range []string{
		pdfArchiveText,
		pdfSafetyNotice,
		"/Heading Do " + pdfArchiveText,
		"BT /F1 12 Tf 14 TL (First line) Tj (Second line) ' 2 1 (Third line) \" [(Archive) -250 (hours)] TJ ET",
		"BT /F1 12 Tf (Before) Tj ET q 8 0 0 8 0 0 cm BI /W 8 /H 8 /CS /G /BPC 8 ID \x00\x01[(<EI Q\nEI Q BT /F1 12 Tf (After the logo) Tj ET",
		"/Scan Do /Missing Do /GS1 gs 1 w 0 0 m 1 1 l S /P <</MCID 0 /A [1 [2 3]]>> BDC EMC " + pdfArchiveText,
		"BT /F9 12 Tf (Undefined font name) Tj /F1 12 Tf (Known font text) Tj ET",
		"q q q " + pdfArchiveText + " Q Q Q Q",
		"BT /F1 12 Tf 72 720 Td (The service restarts the) Tj 0 -14 Td (worker after a failure.) Tj 1 0 0 1 72 692 Tm [(Total)-3000(1,250)] TJ ET",
		"BT /F1 12 Tf 72 720 Td (Re) Tj ET BT /F1 12 Tf 87.34 720 Td (start) Tj ET /Scaled Do",
		"0 0 0 0 0 0 cm BT /F1 0 Tf 0 0 0 0 0 0 Tm 0 Tz 0 Tc 0 Tw 0 TL 0 Ts (Zero operands) Tj 0 0 Td 0 0 TD T* (next) ' 0 0 (last) \" ET",
		"-1 0 0 -1 612 792 cm BT /F1 -12 Tf -1 0 0 -1 72 720 Tm -100 Tz -2 Tc -6 Tw -14 TL -3 Ts [(Negative)-333(operands)] TJ -10 -14 TD T* (next) ' -1 -1 (last) \" ET",
		pdfHuge + " 0 0 " + pdfHuge + " 0 0 cm BT /F1 " + pdfHuge + " Tf " + pdfHuge + " 0 0 1 0 0 Tm " + pdfHuge + " Tz " + pdfHuge + " Tc " + pdfHuge + " Tw " +
			pdfHuge + " TL " + pdfHuge + " Ts [(Huge)-" + pdfHuge + "(operands)] TJ " + pdfHuge + " 1 TD T* (next) ' 1 " + pdfHuge + " (last) \" ET",
		"BT /F1 12 Tf Td Tm TD TL Tc Tw Tz Ts cm (Missing operands) Tj T* ET",
		"BT /F1 12 Tf 72 720 Td (1998) Tj /F1 7 Tf 4 Ts (1) Tj 0 Ts ET BT /F1 7 Tf 100 716 Td (-19) Tj ET",
		"BT /F2 12 Tf 72 720 Td [<0057006F>-250<00720064>] TJ 30 0 Td <0073> Tj 0 -14 Td <0001FFFF> Tj ET",
		"BT /F3 12 Tf 72 720 Td (Type3 text) Tj 20 0 Td (moved) Tj /F1 12 Tf 2 Tc q 4 Tc (inner) Tj Q (outer) Tj ET",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, content []byte) {
		if len(content) > 64<<10 {
			t.Skip()
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		data := fuzzContentPDF(string(content))
		text, err := New(FileTypePDF).Extract(ctx, bytes.NewReader(data))
		pages, pagesErr := ExtractPDFPages(ctx, bytes.NewReader(data))
		if err == nil && (!utf8.ValidString(text) || strings.ContainsRune(text, 0) || len(text) > domain.MaxContentBytes) {
			t.Fatalf("default extraction returned invalid text (%d bytes)", len(text))
		}
		if pagesErr != nil || len(pages) != 1 || pages[0].Evidence == domain.PDFUnreadable || len(pages.Text()) < domain.MinPDFTextBytes {
			return
		}
		if err != nil {
			t.Fatalf("page-aware text %q, default error %v", pages.Text(), err)
		}
		if text != pages.Text() {
			t.Fatalf("default text %q, page-aware text %q", text, pages.Text())
		}
	})
}
