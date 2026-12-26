package extractor

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	textunicode "golang.org/x/text/encoding/unicode"
)

const base64Letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

var (
	// mailQuoteRe matches the marks of an answer in front of a line, one for each level. In
	// ">10 pieces" and ">= 5" the sign is a part of the text.
	mailQuoteRe = regexp.MustCompile(`(?m)^(?: ?>)+(?: |$|([^0-9= ]))`)
	// codedFileRe matches ten and more lines of base64. They stand in a text if the header or a
	// line between two parts is broken. Keys and tokens in a text are shorter. A short last line
	// counts only with its padding, because it can also be a word.
	codedFileRe = regexp.MustCompile(`(?m)(?:^[A-Za-z0-9+/]{60,76}\n){9,}[A-Za-z0-9+/]{60,76}(?:\n[A-Za-z0-9+/]{2,76}={1,2}|\n[A-Za-z0-9+/]{20,76})?$`)
)

// mailCharsets are names in messages that the tables of golang.org/x/text do not hold, and
// UTF-16, which they read without its mark.
var mailCharsets = map[string]encoding.Encoding{
	"cp932": japanese.ShiftJIS, "cp50220": japanese.ISO2022JP, "iso-2022-jp-ms": japanese.ISO2022JP,
	"cp936": simplifiedchinese.GBK, "cp949": korean.EUCKR, "cp950": traditionalchinese.Big5,
	"utf-16": textunicode.UTF16(textunicode.BigEndian, textunicode.UseBOM),
}

func (p mailPart) coding() string {
	coding, _ := p.header.value("content-transfer-encoding")
	return coding
}

// decoded returns a text part without its coding.
func (p mailPart) decoded() mailPart {
	if !strings.Contains(p.kind, "/") {
		p.kind = "text/plain"
	}
	if set := strings.Fields(p.params["charset"]); len(set) > 0 {
		p.charset = encodingLabel(strings.Trim(set[0], `"'`))
	}
	switch p.coding() {
	case "base64":
		p.body = decodeMailBase64(p.body)
	case "quoted-printable":
		p.body = unescapeMail(p.body, '=')
	}
	return p
}

// decodeMailBase64 decodes line by line and skips a single wrong character. A line with more
// of them and all that follows stay as they are, because mailing lists add plain lines.
func decodeMailBase64(s []byte) []byte {
	text := make([]byte, 0, base64.StdEncoding.DecodedLen(len(s)))
	var letters []byte // that are not decoded yet
	flush := func() {
		if len(letters)%4 == 1 {
			letters = letters[:len(letters)-1]
		}
		text, _ = base64.RawStdEncoding.AppendDecode(text, letters)
		letters = letters[:0]
	}
	for at := 0; at < len(s); {
		end := lineEnd(s, at)
		line := bytes.TrimSpace(s[at:end])
		wrong := 0
		for _, c := range line {
			if c != '=' && strings.IndexByte(base64Letters, c) < 0 {
				wrong++
			}
		}
		if wrong > 1 {
			flush()
			return append(append(text, '\n'), s[at:]...)
		}
		for _, c := range line {
			if strings.IndexByte(base64Letters, c) >= 0 {
				letters = append(letters, c)
			}
			if len(letters) == 4<<10 {
				flush()
			}
		}
		if bytes.HasSuffix(line, []byte("=")) {
			flush() // Another text can follow.
		}
		at = end
	}
	flush()
	return text
}

// unescapeMail decodes the bytes that stand as mark and two digits, such as =C3 or %C3. A mark
// without them stays, except for the "=" that joins two lines.
func unescapeMail(s []byte, mark byte) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == mark {
			var c [1]byte
			if i+2 < len(s) {
				if _, err := hex.Decode(c[:], s[i+1:i+3]); err == nil {
					out = append(out, c[0])
					i += 2
					continue
				}
			}
			if rest := bytes.TrimLeft(s[i+1:], " \t\r"); mark == '=' && (len(rest) == 0 || rest[0] == '\n') {
				i = len(s) - len(rest)
				continue
			}
		}
		out = append(out, s[i])
	}
	return out
}

// decodeMailText decodes the bytes of a character set. Text without a name, with an unknown
// name or with that of a Western set is UTF-8 if its bytes are, and else windows-1252.
func decodeMailText(s []byte, charset string) string {
	charset = strings.ToLower(charset)
	if charset == "" && bytes.Contains(s, []byte("\x1b$")) {
		charset = "iso-2022-jp"
	}
	set := mailCharsets[charset]
	if set == nil {
		set, _ = htmlindex.Get(charset)
	}
	if set == nil || set == encoding.Replacement {
		set, _ = ianaindex.MIME.Encoding(charset)
	}
	if set == nil || set == textunicode.UTF8 || set == charmap.Windows1252 {
		valid := strings.ToValidUTF8(string(s), "\uFFFD")
		letter := func(r rune) bool { return r >= utf8.RuneSelf && r != utf8.RuneError }
		if utf8.Valid(s) || set == textunicode.UTF8 && strings.IndexFunc(valid, letter) >= 0 {
			return valid
		}
		set = charmap.Windows1252
	}
	text, _ := set.NewDecoder().Bytes(s) // What cannot be read is U+FFFD.
	return string(text)
}

// holdsFile reports whether a text is a file with a wrong type: more than one of fifty
// characters at its start controls something. A few can stand in a text by mistake.
func (p mailPart) holdsFile() bool {
	letters, control := 0, 0
	for _, r := range decodeMailText(p.body[:min(len(p.body), 4<<10)], p.charset) {
		letters++
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			control++
		}
	}
	return control > 3 && control*50 > letters
}

// cleanMailText removes control characters and the coded bytes of files. As in other texts, a
// control character between two words keeps them apart.
func cleanMailText(text string) string {
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\f", "\n", "\v", "\n", "\u0085", "\n", "\x00", "").Replace(text)
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, text)
	return strings.TrimSpace(codedFileRe.ReplaceAllStringFunc(text, func(lines string) string {
		if lines == strings.ToLower(lines) || lines == strings.ToUpper(lines) {
			return lines // Digests and gene sequences have letters of one case.
		}
		return ""
	}))
}
