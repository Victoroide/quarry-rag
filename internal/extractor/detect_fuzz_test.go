package extractor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func FuzzResolveContext(f *testing.F) {
	for _, seed := range extractorFuzzSeeds(f) {
		mismatch := "document.pdf"
		if seed.name == "document.pdf" {
			mismatch = "document.docx"
		}
		for _, name := range []string{seed.name, mismatch, ""} {
			f.Add(name, seed.data)
		}
	}
	for _, seed := range pdfMarkerCases(f) {
		for _, name := range []string{"document.pdf", "document.md", "document.docx", ""} {
			f.Add(name, seed.data)
		}
	}
	for _, seed := range []string{rtfLetter, postScript, "\xef\xbb\xbf\n" + rtfLetter, "\n\n" + postScript, "notes about {\\rtf1 and %!PS"} {
		for _, name := range []string{"letter.rtf", "letter.doc", "notes.txt", "mail.mbox", "table.xls", ""} {
			f.Add(name, []byte(seed))
		}
	}
	for _, name := range []string{"letter.odt", "book.ods", ""} {
		f.Add(name, odt(f, "", "", `<text:p>A text of words.</text:p>`))
		f.Add(name, ods(f, "", odsSheet("S", odsRows([]string{"A", "B"}, []string{"x", "#1"}))))
	}
	for _, name := range []string{"note.eml", "prices.csv", "prices.tsv"} {
		f.Add(name, []byte("Subject: a\n\nM\u00e4rz"))
		f.Add(name, []byte("Subject: a\n\nM\xe4rz\x00"))
	}
	for _, name := range []string{"page.png", "page.jpg", "page.tif", "page.pdf", ""} {
		f.Add(name, realPNG(f, 5, 3))
		f.Add(name, realJPEG(f, 5, 3))
		f.Add(name, tiffFile(binary.LittleEndian, sizeEntries(5, 3)))
	}
	f.Fuzz(func(t *testing.T, name string, data []byte) {
		if len(data) > 1<<20 || len(name) > 64<<10 {
			t.Skip()
		}
		resolve := func() (FileType, error) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			return ResolveContext(ctx, name, data)
		}
		got, err := resolve()
		if err == nil {
			switch got {
			case FileTypeText, FileTypePDF, FileTypeDOCX, FileTypeDOC, FileTypePPTX, FileTypeXLSX, FileTypeCSV, FileTypeEML, FileTypeODT, FileTypeODS, FileTypePNG, FileTypeJPEG, FileTypeTIFF:
			default:
				t.Fatalf("unsupported successful type %q", got)
			}
		}
		again, againErr := resolve()
		if got != again || (err == nil) != (againErr == nil) {
			t.Fatalf("resolve is not deterministic: %q/%t then %q/%t", got, err == nil, again, againErr == nil)
		}
		sniffed := Sniff(data)
		if sniffed != Sniff(data) {
			t.Fatal("sniff is not deterministic")
		}
		if bytes.HasPrefix(data, []byte("%PDF-")) && sniffed != FileTypePDF {
			t.Fatalf("content that starts with a PDF header sniffs as %q", sniffed)
		}
		var coded *CodedFileError
		isCoded := errors.As(err, &coded)
		if isCoded && !errors.Is(err, ErrUnsupportedType) {
			t.Fatalf("coded file %q is not an unsupported type", coded.Format)
		}
		if bytes.HasPrefix(data, []byte(`{\rtf`)) || bytes.HasPrefix(data, []byte("%!PS")) {
			if !isCoded || sniffed != "" {
				t.Fatalf("content with an RTF or PostScript signature resolves as %q, %v", sniffed, err)
			}
		}
		if _, byName := codedFileNames[strings.ToLower(filepath.Ext(name))]; byName && got == FileTypeText {
			t.Fatal("a text with a coded name resolves as text")
		}
		byName := got == FileTypeCSV || got == FileTypeEML // Their content is text, or for a message anything unknown.
		if err == nil && got != sniffed && !byName {
			t.Fatalf("resolved %q but the content sniffs as %q", got, sniffed)
		}
	})
}
