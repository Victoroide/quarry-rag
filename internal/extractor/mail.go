package extractor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
)

const (
	maxMailParts       = 1000
	maxMailDepth       = 10
	maxMailHeaderBytes = 1 << 20 // of the message, and of each part
	maxMailHeaders     = 4 << 20 // of all headers together
	maxMailBoundary    = 1000    // The standard allows 70. Searching for a long one can take minutes.
	// maxMailTextBytes limits the chosen texts before their markup is removed. A page of this
	// size can need about 240 MB of memory.
	maxMailTextBytes = 4 * domain.MaxContentBytes
)

var (
	errNotMail        = errors.New("extractor: mail: the file does not start with the header of a message")
	errMailHeader     = fmt.Errorf("extractor: mail: a header is longer than %d bytes, or all together are longer than %d", maxMailHeaderBytes, maxMailHeaders)
	errMailParts      = fmt.Errorf("extractor: mail: the message has more than %d parts", maxMailParts)
	errMailDepth      = fmt.Errorf("extractor: mail: the parts are nested in more than %d levels", maxMailDepth)
	errMailBoundary   = errors.New("extractor: mail: the parts of the message cannot be told apart")
	errMailEncryption = fmt.Errorf("extractor: mail: %w", ErrEncryptedDocument)
)

// mailDataTypes are text types that hold data for programs. Readers of mail show them as files.
var mailDataTypes = map[string]bool{
	"text/calendar": true, "text/css": true, "text/csv": true, "text/directory": true, "text/javascript": true,
	"text/rfc822-headers": true, "text/rtf": true, "text/vcard": true, "text/x-vcard": true, "text/xml": true,
}

type mailExtractor struct{}

func (e *mailExtractor) Type() FileType { return FileTypeEML }

// Extract is ExtractMail without the list of files.
func (e *mailExtractor) Extract(ctx context.Context, r io.Reader) (string, error) {
	data, err := readSource(ctx, r)
	if err != nil {
		return "", fmt.Errorf("extractor: mail: %w", err)
	}
	text, _, err := ExtractMail(ctx, data)
	return text, err
}

// mailPart is a message or one of its parts.
type mailPart struct {
	header  mailHeader
	body    []byte // of a text without its coding
	kind    string // the type, in lower case
	params  map[string]string
	charset string // of a text
	root    bool
}

type mailReader struct {
	ctx     context.Context
	charset string // of the first text, for headers without any coding
	files   []mailPart
	parts   int
	headers int  // bytes of all headers
	hasText bool // a text that is not empty was found
}

// ExtractMail returns the text of a message and names its attached files. The text holds the
// subject, the sender, the recipients and the date, then the plain text or else the text of
// the HTML page, and then the names of the files. Its errors never repeat any content.
func ExtractMail(ctx context.Context, data []byte) (string, []domain.Attachment, error) {
	if bytes.IndexByte(data, '\n') < 0 {
		// Without lines, all of an old Macintosh file would be one field, with its coded files.
		data = bytes.ReplaceAll(data, []byte("\r"), []byte("\n"))
	}
	// Some programs write a byte order mark, empty lines or the first line of a mailbox in front.
	data = bytes.TrimLeft(bytes.TrimPrefix(data, []byte("\uFEFF")), "\r\n")
	if bytes.HasPrefix(data, []byte("From ")) || bytes.HasPrefix(data, []byte(">From ")) {
		data = data[lineEnd(data, 0):]
	}
	r := mailReader{ctx: ctx}
	message, err := r.readPart(data, "text/plain")
	if err != nil {
		return "", nil, err
	}
	if len(message.header) == 0 {
		return "", nil, errNotMail
	}
	message.root = true
	texts, err := r.read(message, 0)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	for _, field := range []string{"Subject", "From", "To", "Cc", "Date"} {
		if text := decodeMailLine(string(message.header[strings.ToLower(field)]), r.charset); text != "" {
			b.WriteString(field + ": " + text + "\n")
		}
	}
	source := 0
	for _, text := range texts {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		if source += len(text.body); source > maxMailTextBytes {
			return "", nil, ErrContentTooLarge
		}
		if words := text.words(); words != "" {
			b.WriteString("\n" + words + "\n")
		}
	}
	var files []domain.Attachment
	var names []string
	for _, part := range r.files {
		file := domain.Attachment{Name: r.fileName(part), Type: "application/octet-stream", Size: part.size()}
		if mailTypeRe.MatchString(part.kind) {
			file.Type = part.kind
		}
		if file.Name != "" {
			names = append(names, file.Name)
		}
		files = append(files, file)
	}
	if len(names) > 0 {
		b.WriteString("\nAttached files: " + strings.Join(names, ", ") + "\n")
	}
	text := strings.TrimSpace(b.String())
	if text == "" {
		return "", nil, fmt.Errorf("extractor: mail: %w", ErrNoText)
	}
	if err := checkTextLimit(len(text)); err != nil {
		return "", nil, err
	}
	return text, files, nil
}

// read returns the texts of a part and records its files.
func (r *mailReader) read(p mailPart, depth int) ([]mailPart, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	r.parts++
	if r.parts > maxMailParts {
		return nil, errMailParts
	}
	switch {
	case strings.HasPrefix(p.kind, "multipart/"):
		if depth == maxMailDepth {
			return nil, errMailDepth
		}
		return r.readMultipart(p, depth+1)
	case strings.HasSuffix(p.kind, "/pkcs7-mime") || strings.HasSuffix(p.kind, "/x-pkcs7-mime"):
		// Without a type of its own it is encrypted, and else it can be only signed.
		if smime := strings.ToLower(p.params["smime-type"]); smime == "" || strings.Contains(smime, "enveloped") {
			if !r.hasText {
				return nil, errMailEncryption
			}
		}
	case p.isText():
		text := p.decoded()
		if text.holdsFile() {
			p.kind = "" // The type is wrong.
			break
		}
		start := bytes.TrimSpace(text.body)
		if bytes.HasPrefix(start, []byte("-----BEGIN PGP MESSAGE-----")) {
			if !r.hasText {
				return nil, errMailEncryption
			}
			break // Its code is no text.
		}
		r.hasText = r.hasText || len(start) > 0
		if r.charset == "" {
			r.charset = text.charset
		}
		return []mailPart{text}, nil
	}
	r.files = append(r.files, p)
	return nil, nil
}

// isText reports whether a part belongs to the text of the message. An unknown type such as
// "text" counts as plain text, and so does a text that has a file name but is shown.
func (p mailPart) isText() bool {
	if strings.Contains(p.kind, "/") && !strings.HasPrefix(p.kind, "text/") {
		return false
	}
	shown, _ := p.header.value("content-disposition")
	return p.root || (shown == "" || shown == "inline") && !mailDataTypes[p.kind]
}

func (r *mailReader) readMultipart(p mailPart, depth int) ([]mailPart, error) {
	if p.kind == "multipart/encrypted" && !r.hasText {
		return nil, errMailEncryption
	}
	bodies, err := splitMail(p.body, p.params["boundary"], maxMailParts-r.parts)
	if err != nil {
		return nil, err
	}
	missing := "text/plain"
	switch {
	case p.kind == "multipart/digest":
		missing = "message/rfc822"
	case p.kind == "multipart/signed" && len(bodies) > 0:
		bodies = bodies[:1] // The signature follows.
	case p.kind == "multipart/encrypted" && len(bodies) > 0:
		bodies = bodies[len(bodies)-1:] // The first part only names the method.
	}
	var all, best []mailPart
	bestRank := -1
	for _, body := range bodies {
		part, err := r.readPart(body, missing)
		if err != nil {
			return nil, err
		}
		texts, err := r.read(part, depth)
		if err != nil {
			return nil, err
		}
		if rank := rankMail(texts); rank > bestRank {
			best, bestRank = texts, rank
		}
		all = append(all, texts...)
	}
	if p.kind == "multipart/alternative" {
		return best, nil
	}
	return all, nil
}

// rankMail orders the alternatives of a text: plain text, an HTML page, another text, and no
// text. A mixture counts as the lowest of its texts.
func rankMail(texts []mailPart) int {
	lowest := 0
	for _, text := range texts {
		rank := 1
		switch {
		case len(bytes.TrimSpace(text.body)) == 0:
			continue
		case text.kind == "text/plain":
			rank = 3
		case text.kind == "text/html":
			rank = 2
		}
		if lowest == 0 || rank < lowest {
			lowest = rank
		}
	}
	return lowest
}

// splitMail returns the parts between the lines that hold the boundary. The mark at the end
// can be missing.
func splitMail(body []byte, boundary string, limit int) ([][]byte, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	if len(boundary) > maxMailBoundary {
		return nil, errMailBoundary
	}
	mark := []byte("--" + strings.TrimRight(boundary, " \t"))
	var parts [][]byte
	start, closing := -1, len(mark) == len("--")
	for at := 0; !closing; {
		n := bytes.Index(body[at:], mark)
		if n < 0 {
			break
		}
		line := at + n
		at = line + len(mark)
		if line > 0 && body[line-1] != '\n' {
			continue
		}
		end := lineEnd(body, line)
		rest := bytes.TrimRight(body[at:end], " \t\r\n")
		at, closing = end, string(rest) == "--"
		if len(rest) > 0 && !closing {
			continue
		}
		if start >= 0 {
			parts = append(parts, bytes.TrimSuffix(bytes.TrimSuffix(body[start:line], []byte("\n")), []byte("\r")))
		}
		if len(parts) > limit {
			return nil, errMailParts
		}
		start = end
	}
	if start >= 0 && !closing {
		parts = append(parts, body[start:])
	}
	if len(parts) == 0 {
		return nil, errMailBoundary
	}
	return parts, nil
}

// lineEnd returns the start of the line after the one at at.
func lineEnd(s []byte, at int) int {
	if n := bytes.IndexByte(s[at:], '\n'); n >= 0 {
		return at + n + 1
	}
	return len(s)
}

// words returns a text of the message as it is stored.
func (p mailPart) words() string {
	if p.kind != "text/html" {
		return cleanMailText(mailQuoteRe.ReplaceAllString(decodeMailText(p.body, p.charset), "$1"))
	}
	if p.charset == "" {
		p.charset = declaredCharset(p.body[:min(len(p.body), pageHeadBytes)])
	}
	return cleanMailText(chunker.PageText(decodeMailText(p.body, p.charset)))
}
