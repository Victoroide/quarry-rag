package extractor

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxMailNameRunes = 200

var (
	mailFieldRe = regexp.MustCompile(`^([^:\s]{1,80})[ \t]*:`)
	// mailParamRe finds the parameters of a value such as text/plain; charset=utf-8. Senders
	// forget semicolons, quotes around spaces and closing quotes.
	mailParamRe = regexp.MustCompile(`(?s)[;\s]\s*([^\s=;"]+)\s*=\s*(?:"((?:[^"\\]|\\.)*)|([^;]*))`)
	mailTypeRe  = regexp.MustCompile(`^[a-z0-9!#$&^_.+-]{1,63}/[a-z0-9!#$&^_.+-]{1,63}$`)
	// mailLatinRe matches the names of a set that the decoder of the standard library reads
	// itself. Windows programs give them to words in windows-1252.
	mailLatinRe = regexp.MustCompile(`(?i)=\?(?:iso-8859-1|us-ascii)\?`)
)

// mailFields are the fields that are read, and others by which a message is known.
var mailFields = map[string]bool{
	"subject": true, "from": true, "to": true, "cc": true, "date": true,
	"content-type": true, "content-disposition": true, "content-transfer-encoding": true,
	"message-id": true, "mime-version": true, "received": true, "return-path": true, "sender": true,
}

// mailHeader holds the fields of mailFields as bytes, each in one line.
type mailHeader map[string][]byte

// readPart divides a part into its header and its body. As in other readers, a line that is
// no field ends the header, because the empty line can be missing. missing is the type of a
// part that names none.
func (r *mailReader) readPart(data []byte, missing string) (mailPart, error) {
	header := make(mailHeader)
	name, at := "", 0 // name is that of the open field, if it is kept
	for at < len(data) {
		end := lineEnd(data, at)
		line := bytes.TrimRight(data[at:end], "\r\n")
		if len(line) == 0 {
			at = end
			break
		}
		field := mailFieldRe.FindSubmatch(line[:min(len(line), 100)])
		folded := line[0] == ' ' || line[0] == '\t'
		if field == nil && !folded {
			break
		}
		if end > maxMailHeaderBytes || r.headers+end > maxMailHeaders {
			return mailPart{}, errMailHeader
		}
		if !folded {
			name, line = strings.ToLower(string(field[1])), line[len(field[0]):]
			_, repeated := header[name]
			switch {
			case !mailFields[name] || repeated && name != "to" && name != "cc":
				name = ""
			case repeated:
				line = append([]byte(", "), line...)
			}
		}
		if name != "" {
			header[name] = append(header[name], line...)
		}
		at = end
	}
	r.headers += at
	part := mailPart{header: header, body: data[at:]}
	part.kind, part.params = header.value("content-type")
	if part.kind == "" {
		part.kind = missing
	}
	return part, nil
}

// value returns a field as its value in lower case and its parameters, of which the first of
// a name counts.
func (h mailHeader) value(name string) (value string, params map[string]string) {
	field := string(bytes.TrimSpace(h[name]))
	params = make(map[string]string)
	for _, match := range mailParamRe.FindAllStringSubmatch(field, -1) {
		key := strings.ToLower(match[1])
		if _, repeated := params[key]; !repeated {
			// A backslash only hides a quote or a backslash, because some senders write a path.
			params[key] = strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(match[2]) + strings.TrimSpace(match[3])
		}
	}
	if n := strings.IndexAny(field, "; \t"); n >= 0 {
		field = field[:n]
	}
	return strings.ToLower(strings.Trim(field, `"'`)), params
}

// fileName returns the name of an attached file, or for a message without one its subject. It
// never holds a path.
func (r *mailReader) fileName(p mailPart) string {
	_, shown := p.header.value("content-disposition")
	name := decodeMailParam(shown, "filename", r.charset)
	if name == "" {
		name = decodeMailParam(p.params, "name", r.charset)
	}
	name = strings.TrimSpace(name[strings.LastIndexAny(name, `/\`)+1:])
	if strings.Trim(name, ".") == "" && p.kind == "message/rfc822" {
		if message, err := r.readPart(p.body, ""); err == nil {
			name = strings.NewReplacer("/", "_", `\`, "_").Replace(decodeMailLine(string(message.header["subject"]), r.charset))
		}
	}
	if strings.Trim(name, ".") == "" {
		return ""
	}
	if runes := []rune(name); len(runes) > maxMailNameRunes {
		return string(runes[len(runes)-maxMailNameRunes:]) // The end says what the file is.
	}
	return name
}

// decodeMailParam returns a parameter as one line. It can be divided, with the name of its
// character set in front of the first piece, or hold encoded words, which is not allowed but
// common.
func decodeMailParam(params map[string]string, name, charset string) string {
	var text strings.Builder
	coded := false
	for i := 0; ; i++ {
		key := name + "*" + strconv.Itoa(i)
		piece, escaped := params[key+"*"]
		if whole, ok := params[name+"*"]; ok && i == 0 {
			piece, escaped = whole, true
		}
		plain, ok := params[key]
		switch {
		case escaped:
			if set := strings.SplitN(piece, "'", 3); len(set) == 3 && i == 0 {
				charset, piece = set[0], set[2] // The language stands between them.
			}
			text.Write(unescapeMail([]byte(piece), '%'))
			coded = true
			continue
		case ok:
			text.WriteString(plain)
			continue
		}
		break
	}
	switch {
	case coded:
		return cleanMailLine(decodeMailText([]byte(text.String()), charset))
	case text.Len() > 0:
		return decodeMailLine(text.String(), charset)
	}
	return decodeMailLine(params[name], charset)
}

// decodeMailLine returns a field as one line and decodes its encoded words, such as
// =?utf-8?Q?M=C3=A4rz?=. Bytes without any coding are UTF-8 or in the given character set.
func decodeMailLine(s, charset string) string {
	if !utf8.ValidString(s) || strings.Contains(s, "\x1b") {
		s = decodeMailText([]byte(s), charset)
	}
	words := mime.WordDecoder{CharsetReader: func(set string, input io.Reader) (io.Reader, error) {
		data, err := io.ReadAll(input)
		set, _, _ = strings.Cut(set, "*") // A language can follow.
		return strings.NewReader(decodeMailText(data, set)), err
	}}
	if text, err := words.DecodeHeader(mailLatinRe.ReplaceAllString(s, "=?windows-1252?")); err == nil {
		s = text
	}
	return cleanMailLine(s)
}

// cleanMailLine writes a text of a stranger as one line, without control characters and
// without the invisible characters that turn the direction of the text. Joiners stay, since
// some languages and signs need them.
func cleanMailLine(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case unicode.Is(unicode.Cf, r) && r != '\u200C' && r != '\u200D':
			return -1
		}
		return r
	}, s)), " ")
}

// size returns the number of bytes in a file.
func (p mailPart) size() int {
	switch p.coding() {
	case "base64":
		letters := len(p.body)
		for _, other := range []string{"\r", "\n", "="} {
			letters -= bytes.Count(p.body, []byte(other))
		}
		return base64.RawStdEncoding.DecodedLen(letters)
	case "quoted-printable":
		return len(unescapeMail(p.body, '='))
	}
	return len(p.body)
}
