package extractor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// pageHeadBytes is how much of a page is read for the encoding it declares.
const pageHeadBytes = 1024

// textEncoding is what a page declares about its encoding, if the file is read as one.
type textEncoding struct {
	legacy   bool   // the bytes are read as windows-1252 instead of UTF-8
	declared string // what the page declares instead of UTF-8, to name it if a byte cannot be read
	named    string // what the caller named instead of UTF-8
}

// explain adds to the error of a byte that cannot be read which encoding was asked for.
func (enc textEncoding) explain(err error) error {
	var invalid *InvalidTextError
	if errors.As(err, &invalid) && (enc.declared != "" || enc.named != "") {
		return &InvalidTextError{Offset: invalid.Offset, Declared: enc.declared, Named: enc.named}
	}
	return err
}

type textEncodingKey struct{}

func withTextEncoding(ctx context.Context, enc textEncoding) context.Context {
	if enc == (textEncoding{}) {
		return ctx
	}
	return context.WithValue(ctx, textEncodingKey{}, enc)
}

func textEncodingOf(ctx context.Context) textEncoding {
	enc, _ := ctx.Value(textEncodingKey{}).(textEncoding)
	return enc
}

var (
	xmlEncodingRe = regexp.MustCompile(`(?is)^<\?xml[^>]*?\sencoding\s*=\s*(?:"([^">]*)"|'([^'>]*)')`)
	// pageTagRe finds comments and whole tags in order, so that a declaration in a
	// comment or in an attribute of another element is none. The first group is the
	// attributes of a meta element.
	pageTagRe        = regexp.MustCompile(`(?is)<!--.*?(?:-->|\z)|<meta[\s/]((?:[^>"']|"[^"]*"|'[^']*')*)>|</?[a-z](?:[^>"']|"[^"]*"|'[^']*')*>|<[!/?][^>]*>`)
	pageAttributeRe  = regexp.MustCompile(`(?s)([^\s"'>/=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?`)
	contentCharsetRe = regexp.MustCompile(`(?i)charset\s*=\s*["']?([^\s"';]+)`)
)

// legacyLabels are the names under which a page declares ISO 8859-1 or windows-1252.
// Browsers read both as windows-1252, which differs only in 0x80 to 0x9f.
var legacyLabels = map[string]bool{
	"windows-1252": true, "cp1252": true, "x-cp1252": true,
	"iso-8859-1": true, "iso8859-1": true, "iso88591": true, "iso_8859-1": true, "iso_8859-1:1987": true,
	"iso-ir-100": true, "l1": true, "latin1": true, "csisolatin1": true, "cp819": true, "ibm819": true,
}

var utf8Labels = map[string]bool{"utf-8": true, "utf8": true, "unicode-1-1-utf-8": true}

// The encodings that a caller can name for a text file.
const (
	EncodingUTF8        = "utf-8"
	EncodingWindows1252 = "windows-1252"
)

// Errors about the encoding that a caller names.
var (
	ErrUnknownEncoding      = errors.New("extractor: unknown encoding")
	ErrEncodingNotRead      = errors.New("extractor: a file of this type is not read in a named encoding")
	ErrEncodingContradicted = errors.New("extractor: the byte order mark contradicts the named encoding")
)

// KnownEncoding reports whether a caller can name this encoding, in any case of its letters.
func KnownEncoding(name string) bool {
	name = strings.ToLower(name)
	return name == EncodingUTF8 || name == EncodingWindows1252
}

// ResolveEncoded is ResolveForExtraction for a file whose encoding the caller names, or leaves
// empty. A name holds for plain text, Markdown and tables. HTML pages declare their encoding.
func ResolveEncoded(ctx context.Context, filename string, data []byte, encoding string) (FileType, context.Context, error) {
	encoding = strings.ToLower(encoding)
	switch {
	case encoding == "":
		return ResolveForExtraction(ctx, filename, data)
	case !KnownEncoding(encoding):
		return "", ctx, ErrUnknownEncoding
	case isPage(filename):
		return "", ctx, ErrEncodingNotRead
	}
	ft, ctx, err := ResolveForExtraction(ctx, filename, data)
	if errors.As(err, new(*InvalidTextError)) && encoding == EncodingWindows1252 {
		// These bytes are text in another encoding than UTF-8, so the name of the file decides.
		ft, err = FileTypeText, nil
		if named := extensionTypes[strings.ToLower(filepath.Ext(filename))]; named != "" {
			ft = named
		}
		if ft != FileTypeText && ft != FileTypeCSV {
			err = fmt.Errorf("%w: %s", ErrTypeMismatch, filename)
		}
	}
	switch {
	case err != nil:
		return "", ctx, err
	case ft != FileTypeText && ft != FileTypeCSV:
		return "", ctx, ErrEncodingNotRead
	case encoding == EncodingUTF8:
		return ft, ctx, nil
	case hasByteOrderMark(data):
		return "", ctx, ErrEncodingContradicted
	}
	return ft, withTextEncoding(ctx, textEncoding{legacy: true, named: encoding}), nil
}

// isPage reports whether a file name says that the file is an HTML page.
func isPage(filename string) bool {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".html", ".htm":
		return true
	}
	return false
}

// hasByteOrderMark reports whether data starts with the mark of UTF-8 or UTF-16.
func hasByteOrderMark(data []byte) bool {
	return bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}) || bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff})
}

// pageEncoding returns how to read an HTML page. A byte order mark decides before
// any declaration does. A page that declares windows-1252 or ISO 8859-1 is read
// so unless its bytes are valid UTF-8, because such bytes are hardly ever text of
// that encoding by chance. Another encoding is only kept to name it when the bytes
// turn out not to be UTF-8. Files that are not pages never change.
func pageEncoding(filename string, data []byte) textEncoding {
	if !isPage(filename) || hasByteOrderMark(data) {
		return textEncoding{}
	}
	label := declaredCharset(data[:min(len(data), pageHeadBytes)])
	switch {
	case label == "" || utf8Labels[label]:
		return textEncoding{}
	case legacyLabels[label]:
		if utf8.Valid(data) {
			return textEncoding{}
		}
		return textEncoding{legacy: true, declared: label}
	}
	return textEncoding{declared: label}
}

// declaredCharset returns the lower-case name of the encoding that the start of a
// page declares, or "" if there is none or the name is not made of the letters of an
// encoding name. As in a browser, the first meta element that names one counts, and an
// XML declaration only without such an element. A tag that head cuts off does not count.
func declaredCharset(head []byte) string {
	for _, tag := range pageTagRe.FindAllSubmatch(head, -1) {
		if label := metaCharset(tag[1]); label != "" {
			return encodingLabel(label)
		}
	}
	if match := xmlEncodingRe.FindSubmatch(head); match != nil {
		return encodingLabel(string(match[1]) + string(match[2]))
	}
	return ""
}

// metaCharset returns the encoding that the attributes of a meta element name, or "".
func metaCharset(attributes []byte) string {
	values := make(map[string]string)
	for _, match := range pageAttributeRe.FindAllSubmatch(attributes, -1) {
		name := strings.ToLower(string(match[1]))
		if _, repeated := values[name]; !repeated {
			values[name] = strings.TrimSpace(string(match[2]) + string(match[3]) + string(match[4]))
		}
	}
	if values["charset"] != "" {
		return values["charset"]
	}
	if strings.EqualFold(values["http-equiv"], "content-type") {
		if match := contentCharsetRe.FindStringSubmatch(values["content"]); match != nil {
			return match[1]
		}
	}
	return ""
}

func encodingLabel(name string) string {
	label := strings.ToLower(strings.TrimSpace(name))
	if len(label) > 40 || strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789._:-") != "" {
		return ""
	}
	return label
}
