package extractor

import (
	"errors"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

const (
	rtfLetter  = `{\rtf1\ansi\ansicpg1252\deff0{\fonttbl{\f0\fswiss Arial;}}\f0\fs24 Dear \b Anna\b0 ,\par see you at 10.\par}`
	postScript = "%!PS-Adobe-3.0\n%%Title: page\n/Times-Roman findfont 12 scalefont setfont\n72 720 moveto (Hello) show\nshowpage\n"
)

func codedFormat(t *testing.T, err error) CodedFormat {
	t.Helper()
	var coded *CodedFileError
	if !errors.As(err, &coded) {
		t.Fatalf("error %v does not name a coded format", err)
	}
	if !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("error %v is not an unsupported type", err)
	}
	return coded.Format
}

func TestResolveRefusesRTFAndPostScriptByTheirFirstBytes(t *testing.T) {
	for _, tt := range []struct {
		name string
		data string
		want CodedFormat
	}{
		{"letter.rtf", rtfLetter, CodedRTF},
		{"letter.doc", rtfLetter, CodedRTF}, // Not a type mismatch: the file is not a DOC.
		{"letter.docx", rtfLetter, CodedRTF},
		{"letter.txt", rtfLetter, CodedRTF},
		{"letter.md", rtfLetter, CodedRTF},
		{"letter", rtfLetter, CodedRTF},
		{"letter.csv", rtfLetter, CodedRTF},
		{"letter.rtf", "\xef\xbb\xbf" + rtfLetter, CodedRTF},
		{"letter.rtf", "\r\n\r\n  \t" + rtfLetter, CodedRTF},
		{"letter.rtf", "\xef\xbb\xbf\n\n" + rtfLetter, CodedRTF},
		{"letter.rtf", rtfLetter + strings.Repeat("\xe4", 10), CodedRTF}, // Legacy bytes after the header.
		{"page.ps", postScript, CodedPostScript},
		{"page.txt", postScript, CodedPostScript},
		{"page.pdf", postScript, CodedPostScript},
		{"page", postScript, CodedPostScript},
		{"page.eps", "\n" + postScript, CodedPostScript},
		{"page.ps", "\x04" + postScript, CodedPostScript}, // As print drivers of Windows write it.
		{"page.prn", "\x1b%-12345X@PJL JOB\n@PJL ENTER LANGUAGE=POSTSCRIPT\n" + postScript, CodedPostScript},
		{"page.eps", "\xc5\xd0\xd3\xc6\x1e\x00\x00\x00\x00\x00", CodedPostScript},
	} {
		t.Run(tt.name+"/"+tt.data[:min(len(tt.data), 12)], func(t *testing.T) {
			ft, err := Resolve(tt.name, []byte(tt.data))
			if ft != "" {
				t.Fatalf("type %q, want none", ft)
			}
			if got := codedFormat(t, err); got != tt.want {
				t.Fatalf("format %q, want %q", got, tt.want)
			}
			if got := Sniff([]byte(tt.data)); got != "" {
				t.Fatalf("Sniff = %q, want none", got)
			}
		})
	}
}

func TestMentioningAnRTFOrPostScriptHeaderLaterKeepsTheTextAsText(t *testing.T) {
	filler := strings.Repeat("The header of a rich text file is a brace and a word. ", 30)
	for _, tt := range []struct{ name, data string }{
		{"notes.txt", "How to read a file\n\nIt starts with {\\rtf1 and goes on.\n"},
		{"notes.txt", "A PostScript file starts with %!PS-Adobe as its first line.\n"},
		{"notes.md", "# Formats\n\n`{\\rtf1` is rich text, `%!PS` is PostScript.\n"},
		{"notes.txt", filler + `{\rtf1 is far past the first 1,024 bytes`},
		{"notes.txt", filler + "%!PS-Adobe far past the first 1,024 bytes"},
		{"notes.txt", "x {\\rtf1 and %!PS on the first line"},
		{"notes", "{rtf is not the signature, nor is {\\rt"},
		{"notes.txt", strings.Repeat("\n", 2000) + rtfLetter}, // The signature is too far from the start.
	} {
		t.Run(tt.data[:min(len(tt.data), 24)], func(t *testing.T) {
			ft, err := Resolve(tt.name, []byte(tt.data))
			if err != nil || ft != FileTypeText {
				t.Fatalf("type %q, error %v; want text", ft, err)
			}
		})
	}
}

func TestResolveRefusesTextWithACodedName(t *testing.T) {
	for name, want := range map[string]CodedFormat{
		"page.mht": CodedWebArchive, "page.mhtml": CodedWebArchive, "PAGE.MHTML": CodedWebArchive,
		"mail.mbox": CodedMailbox, "Mail.MBOX": CodedMailbox,
		"table.xls": CodedOldWorkbook, "TABLE.XLS": CodedOldWorkbook,
		"letter.fodt": CodedFlatODF, "table.FODS": CodedFlatODF,
	} {
		for label, data := range map[string]string{
			"text":      "From a@b.c Mon Jan  1 00:00:00 2024\nSubject: hi\n\nbody\n",
			"tab table": "Name\tPrice\nA\t5\n",
			"binary":    "\x00\x01\x02\xff\xfe",
			"not UTF-8": "caf\xe9 au lait",
		} {
			t.Run(name+"/"+label, func(t *testing.T) {
				ft, err := Resolve(name, []byte(data))
				if ft != "" || codedFormat(t, err) != want {
					t.Fatalf("type %q, error %v; want format %q", ft, err, want)
				}
			})
		}
	}
}

// Many programs export a workbook in the XLSX format and name it .xls.
func TestResolveReadsAKnownFormatWithACodedName(t *testing.T) {
	book := priceBook().Data(t)
	for name := range codedFileNames {
		for want, data := range map[FileType][]byte{FileTypeXLSX: book, FileTypePDF: []byte("%PDF-1.4\n")} {
			if ft, err := Resolve("file"+name, data); err != nil || ft != want {
				t.Fatalf("%s: type %q, error %v; want %q", name, ft, err, want)
			}
		}
	}
}

func TestCodedNamesStillGiveWayToOtherCauses(t *testing.T) {
	if _, err := Resolve("mail.mbox", nil); errors.As(err, new(*CodedFileError)) || !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("an empty file: %v", err)
	}
	// A real binary workbook has the signature of a compound file, which is not a Word file.
	if _, err := Resolve("old.xls", []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}); codedFormat(t, err) != CodedOldWorkbook {
		t.Fatalf("a binary workbook: %v", err)
	}
	// Names that stay as they are.
	for _, name := range []string{"mail.txt", "run.log", "data.json", "conf.yaml", "doc.rst", "main.go", "book.ipynb", "page.ps", "letter.rtf"} {
		if ft, err := Resolve(name, []byte("plain words\n")); err != nil || ft != FileTypeText {
			t.Fatalf("%s: type %q, error %v; want text", name, ft, err)
		}
	}
}

func TestCodedNamesAreNotUploadExtensions(t *testing.T) {
	for name := range codedFileNames {
		if domain.IsUploadExtension(name) {
			t.Fatalf("%s is refused by name and also in the upload extensions", name)
		}
		if _, other := otherOfficeFiles[name]; other {
			t.Fatalf("%s is in both lists of refused names", name)
		}
	}
}
