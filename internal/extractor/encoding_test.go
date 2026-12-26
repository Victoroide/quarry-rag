package extractor

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestDeclaredCharset(t *testing.T) {
	for _, tt := range []struct{ name, head, want string }{
		{"meta charset", `<!DOCTYPE html><html><head><meta charset="windows-1252">`, "windows-1252"},
		{"upper case and no quotes", `<HTML><HEAD><META CHARSET=ISO-8859-1>`, "iso-8859-1"},
		{"single quotes", `<meta charset='Latin1'>`, "latin1"},
		{"content type", `<meta http-equiv="Content-Type" content="text/html; charset=iso-8859-1">`, "iso-8859-1"},
		{"content type, other order", `<meta content="text/html;charset=windows-1252" http-equiv="Content-Type" />`, "windows-1252"},
		{"xml declaration", `<?xml version="1.0" encoding="ISO-8859-1"?><html>`, "iso-8859-1"},
		{"the first declaration counts", `<meta charset="utf-8"><meta charset="windows-1252">`, "utf-8"},
		{"another tag with the word", `<meta name="description" content="about text">`, ""},
		{"none", `<html><head><title>x</title>`, ""},
		{"comment", `<!-- <meta charset="windows-1252"> --><meta charset="shift_jis">`, "shift_jis"},
		{"comment with an earlier tag", `<!-- <br> <meta charset="windows-1252"> --><meta charset="shift_jis">`, "shift_jis"},
		{"only in a comment", `<!-- <meta charset="windows-1252">`, ""},
		{"description about encodings", `<meta name="description" content="Pages with charset=iso-8859-1"><meta charset="shift_jis">`, "shift_jis"},
		{"attribute with a longer name", `<meta data-charset="latin1" charset="shift_jis">`, "shift_jis"},
		{"attribute of another element", `<p title="<meta charset=latin1>"><meta charset="shift_jis">`, "shift_jis"},
		{"meta element before an XML declaration", `<?xml version="1.0" encoding="ISO-8859-1"?><meta charset="shift_jis">`, "shift_jis"},
		{"empty before another", `<meta charset=""><meta charset="latin1">`, "latin1"},
		{"tag that is cut off", `<meta charset=iso-8859-1`, ""},
		{"label that is too long", `<meta charset="` + strings.Repeat("a", 80) + `">`, ""},
		{"label with other characters", `<meta charset="a b<c">`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := declaredCharset([]byte(tt.head)); got != tt.want {
				t.Fatalf("declared %q, want %q", got, tt.want)
			}
		})
	}
	// Only the first 1,024 bytes are read.
	late := strings.Repeat(" ", 1100) + `<meta charset="windows-1252">`
	if got := pageEncoding("page.html", []byte(late+"caf\xe9")); got.legacy || got.declared != "" {
		t.Fatalf("a declaration past the first 1,024 bytes counts: %+v", got)
	}
}

// extractPage resolves a file name and its content as an upload does, and extracts its text.
func extractPage(t *testing.T, name string, data []byte) (string, error) {
	t.Helper()
	ft, ctx, err := ResolveForExtraction(t.Context(), name, data)
	if err != nil {
		return "", err
	}
	return New(ft).Extract(ctx, bytes.NewReader(data))
}

func TestPageInAnOlderEncodingKeepsItsLetters(t *testing.T) {
	const head = "<!DOCTYPE html><html><head><meta charset=\"%s\"><title>Stra\xdfe</title></head><body><p>"
	for _, label := range []string{"windows-1252", "ISO-8859-1", "latin1", "iso8859-1", "cp1252"} {
		for _, at := range []int{0, 5000, 8190, 8192, 40000, 100000} {
			t.Run(label, func(t *testing.T) {
				filler := strings.Repeat("x ", at/2)
				page := strings.Replace(head, "%s", label, 1) + filler + "f\xfcr Stra\xdfe, caf\xe9, \x80 5 \x93quoted\x94</p>"
				for _, name := range []string{"page.html", "PAGE.HTM", "export"} {
					text, err := extractPage(t, name, []byte(page))
					if name == "export" {
						// The declaration is read for a page by its extension only.
						var invalid *InvalidTextError
						if !errors.As(err, &invalid) {
							t.Fatalf("%s: err=%v", name, err)
						}
						continue
					}
					if err != nil || !strings.HasSuffix(text, "f\u00fcr Stra\u00dfe, caf\u00e9, \u20ac 5 \u201cquoted\u201d</p>") || !strings.Contains(text, "<title>Stra\u00dfe</title>") {
						t.Fatalf("%s: err=%v text ends %q", name, err, text[max(0, len(text)-60):])
					}
				}
			})
		}
	}
}

func TestPageWithBytesThatItsEncodingDoesNotDefineIsRefused(t *testing.T) {
	const head = `<meta charset="windows-1252"><p>caf` + "\xe9"
	for _, c := range []byte{0x81, 0x8d, 0x8f, 0x90, 0x9d} {
		for _, at := range []int{0, 8192, textBufferBytes, 100_000} {
			page := head + strings.Repeat("x", at) + string([]byte{c}) + "</p>"
			_, err := extractPage(t, "page.html", []byte(page))
			var invalid *InvalidTextError
			if !errors.As(err, &invalid) || invalid.Offset != int64(len(head)+at) || invalid.Declared != "windows-1252" {
				t.Errorf("byte %#x after %d letters: %v", c, at, err)
			}
		}
	}
	large := []byte(head + strings.Repeat("x", 1_000_001) + "\x81")
	if _, err := extractPage(t, "page.html", large); !errors.Is(err, ErrContentTooLarge) {
		t.Errorf("text that is too large before the byte: %v", err)
	}
}

func TestPageWithoutADeclarationIsMarkedAsAPage(t *testing.T) {
	data := []byte("<!doctype html><title>Preise</title><p>Gr\xf6\xdfe 5 \x80</p>")
	var invalid *InvalidTextError
	if _, err := extractPage(t, "page.HTML", data); !errors.As(err, &invalid) || !invalid.Page || invalid.Declared != "" {
		t.Fatalf("a page without a declaration: %v", err)
	}
	// A byte order mark decides before a declaration, so a declaration would not help. Other files have no declaration.
	for name, file := range map[string][]byte{"page.html": append([]byte("\xef\xbb\xbf"), data...), "notes.txt": data, "table.csv": data} {
		invalid = nil
		if _, err := extractPage(t, name, file); err == nil || errors.As(err, &invalid) && invalid.Page {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPageDeclarationDoesNotChangeOtherFiles(t *testing.T) {
	data := []byte(`<meta charset="windows-1252"> caf` + "\xe9")
	for _, name := range []string{"notes.txt", "notes.md", "notes.markdown", "notes"} {
		_, err := extractPage(t, name, data)
		var invalid *InvalidTextError
		if !errors.As(err, &invalid) || invalid.Declared != "" {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
	text, err := extractPage(t, "notes.md", []byte(`<meta charset="windows-1252"> café`))
	if err != nil || text != `<meta charset="windows-1252"> café` {
		t.Fatalf("a Markdown file that is UTF-8: %q, %v", text, err)
	}
}

func TestPageThatIsUTF8KeepsItsLettersWhateverItDeclares(t *testing.T) {
	for _, label := range []string{"utf-8", "windows-1252", "iso-8859-2", "shift_jis"} {
		page := `<meta charset="` + label + `"><p>caf` + "é" + ` 世界</p>`
		text, err := extractPage(t, "page.html", []byte(page))
		if err != nil || text != page {
			t.Fatalf("%s: %q, %v", label, text, err)
		}
	}
}

func TestPageWithAMarkIgnoresItsDeclaration(t *testing.T) {
	data := []byte("\xef\xbb\xbf<meta charset=\"windows-1252\"><p>caf\xe9</p>")
	var invalid *InvalidTextError
	if _, err := extractPage(t, "page.html", data); !errors.As(err, &invalid) || invalid.Offset != int64(3+len(`<meta charset="windows-1252"><p>caf`)) {
		t.Fatalf("UTF-8 mark: %v", err)
	}
	text, err := extractPage(t, "page.html", append([]byte{0xff, 0xfe}, []byte("<\x00p\x00>\x00\xe9\x00")...))
	if err != nil || text != "<p>\u00e9" {
		t.Fatalf("UTF-16 mark: %q, %v", text, err)
	}
}

func TestPageWithAnotherEncodingIsRefusedByName(t *testing.T) {
	data := []byte(`<meta http-equiv="Content-Type" content="text/html; charset=Shift_JIS"><p>` + strings.Repeat("x", 9000) + "\x93\xfa\x96\x7b</p>")
	_, err := extractPage(t, "page.html", data)
	var invalid *InvalidTextError
	if !errors.As(err, &invalid) || invalid.Declared != "shift_jis" || invalid.Offset != int64(len(data)-len("\x93\xfa\x96\x7b</p>")) {
		t.Fatalf("err=%v", err)
	}
	if !strings.Contains(err.Error(), "shift_jis") || strings.Contains(err.Error(), "xxx") {
		t.Fatalf("the message does not name the encoding only: %v", err)
	}
	if !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("err=%v is not an unsupported type", err)
	}
	// The same bytes in the first 8 KiB are refused in the same way.
	_, err = extractPage(t, "page.htm", []byte(`<meta charset="shift_jis"><p>`+"\x93\xfa"))
	if !errors.As(err, &invalid) || invalid.Declared != "shift_jis" {
		t.Fatalf("err=%v", err)
	}
}

func TestPageThatDeclaresUTF8WithOtherBytesIsRefusedAtThePosition(t *testing.T) {
	data := []byte(`<meta charset="utf-8"><p>` + strings.Repeat("x", 9000) + "caf\xe9</p>")
	_, err := extractPage(t, "page.html", data)
	var invalid *InvalidTextError
	if !errors.As(err, &invalid) || invalid.Offset != int64(len(data)-len("\xe9</p>")) || invalid.Declared != "" {
		t.Fatalf("err=%v", err)
	}
}

func TestPageIsCheckedLikeAnyTextFile(t *testing.T) {
	for _, name := range []string{"page.html", "page.HTM"} {
		if _, err := Resolve(name, []byte("%PDF-1.4\n")); !errors.Is(err, ErrTypeMismatch) {
			t.Errorf("%s with a PDF: %v", name, err)
		}
		if got, err := Resolve(name, []byte("<p>x</p>")); err != nil || got != FileTypeText {
			t.Errorf("%s: %q, %v", name, got, err)
		}
		// A NUL in the sample marks a binary file also in an older encoding.
		if _, err := Resolve(name, []byte(`<meta charset="windows-1252"><p>caf`+"\xe9\x00")); !errors.Is(err, ErrUnsupportedType) {
			t.Errorf("%s with NUL: %v", name, err)
		}
	}
	if got := Sniff([]byte(`<meta charset="windows-1252"><p>caf` + "\xe9")); got != "" {
		t.Errorf("content alone is not read as an older encoding: %q", got)
	}
}
