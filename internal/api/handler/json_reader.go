package handler

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
)

const (
	jsonWindowBytes = 4 << 10
	// maxRawFieldNameBytes has room for every known name with each character escaped.
	maxRawFieldNameBytes = 512
	// A longer string has more than 80 characters, too many for an identifier or
	// a mode. A number with more digits stays out of range or too precise.
	maxShortStringBytes = 1024
	maxShortDigits      = 400
	// A condition on metadata compares its texts and numbers with stored ones. It
	// has room for the longest text with each byte escaped, and for a number with
	// the most digits after the point.
	maxConditionStringBytes = 6*domain.MaxMetadataTextBytes + 2
	maxConditionDigits      = maxNumberScale + maxShortDigits
)

// textLimit tells how a field that may hold a long text is read. The value keeps
// enough of a text over the limit for its validation to refuse it as before.
type textLimit struct {
	bytes   int
	trimmed bool // surrounding white space does not count
	dropNUL bool
}

var textLimits = map[string]textLimit{
	"content":         {bytes: domain.MaxContentBytes, dropNUL: true},
	"query":           {bytes: maxQueryBytes},
	"doc_type":        {bytes: textutil.MaxRawLabelBytes, trimmed: true},
	"filter_doc_type": {bytes: textutil.MaxRawLabelBytes, trimmed: true},
	"collection":      {bytes: textutil.MaxRawLabelBytes, trimmed: true},
}

// rawField is a field whose names and texts are kept as sent, with the most bytes
// that a value can have and the refusal of a longer one.
type rawField struct {
	bytes    int
	tooLarge string
}

var rawFields = map[string]rawField{
	"metadata":        {maxRawMetadataBytes, metadataTooLarge},
	"set_metadata":    {maxRawMetadataBytes, setMetadataTooLarge},
	"remove_metadata": {maxRawMetadataBytes, removeMetadataTooLarge},
	"history":         {maxRawHistoryBytes, historyTooLarge},
}

// overlongString stands for a long string where only a short one can be valid. It
// is too long for each of these fields.
var overlongString = []byte(`"` + strings.Repeat("x", domain.MaxMetadataTextBytes+1) + `"`)

// damagedString stands for a long string that is not UTF-8. The decoder gets it in
// its place, so an earlier syntax error is still reported first.
var damagedString = []byte("\"\xff\"")

// jsonReader passes a JSON body to a decoder as it arrives. The decoder holds
// every token as a whole, so the reader decodes long strings itself, piece by
// piece, and shortens long numbers and white space. No Read goes past the start
// or the end of a string, so nothing of the next field is read before begin.
type jsonReader struct {
	src     io.Reader
	srcErr  error
	buf     []byte // one byte of room on each side of the window
	window  []byte // the unread part of buf
	out     []byte // what the next Read returns first
	tooLong error  // what follows out, if a field name is too long
	refused error  // the decoder can ask again after an error, so the first one stays

	name     bool // the next string is a field name
	started  bool // the value has started
	keep     bool
	kept     []byte // what the decoder got since the value began
	limit    textLimit
	text     *string // the value, if it is a long text
	strings  int     // the longest string that is passed on unchanged
	digits   int     // the longest run of digits that is passed on unchanged
	fewer    bool    // digits of the value were left out
	raw      string  // if set, the value is passed on unchanged up to rawLeft bytes, and this refuses a longer one
	rawLeft  int
	inString bool
	escaped  bool
	runKind  byte
	run      int
}

func newJSONReader(src io.Reader) *jsonReader {
	return &jsonReader{src: src, buf: make([]byte, jsonWindowBytes+2), strings: maxShortStringBytes, digits: maxShortDigits}
}

func (r *jsonReader) beginName() {
	r.name = true
	r.stopKeeping()
}

func (r *jsonReader) stopKeeping() { r.keep, r.kept = false, nil }

// keptValue returns the JSON of the value, without the unread bytes after it.
func (r *jsonReader) keptValue(unread int) []byte {
	return bytes.TrimLeft(r.kept[:len(r.kept)-unread], " \t\r\n:")
}

func (r *jsonReader) beginValue(field string) {
	r.name, r.started, r.text = false, false, nil
	r.inString, r.escaped = false, false
	r.limit = textLimits[field]
	r.raw, r.rawLeft = rawFields[field].tooLarge, rawFields[field].bytes
	r.strings, r.digits, r.fewer = maxShortStringBytes, maxShortDigits, false
	if field == "filter_metadata" {
		r.strings, r.digits = maxConditionStringBytes, maxConditionDigits
		// The window must hold a whole string to pass it on.
		buf := make([]byte, 2*jsonWindowBytes+2)
		r.window = buf[1 : 1+copy(buf[1:], r.window)]
		r.buf = buf
	}
	r.keep, r.kept = true, nil
}

// fill returns the window with at least size bytes, or with fewer at the end.
func (r *jsonReader) fill(size int) []byte {
	if len(r.window) < size && r.srcErr == nil {
		r.window = r.buf[1 : 1+copy(r.buf[1:], r.window)]
	}
	for len(r.window) < size && r.srcErr == nil {
		var n int
		n, r.srcErr = r.src.Read(r.buf[1+len(r.window) : len(r.buf)-1])
		r.window = r.buf[1 : 1+len(r.window)+n]
	}
	return r.window
}

func (r *jsonReader) Read(p []byte) (int, error) {
	n, err := r.read(p)
	if r.keep {
		if size := len(r.kept) + n; size > cap(r.kept) {
			most := maxRawMetadataBytes
			if r.raw != "" {
				most = size + r.rawLeft
			}
			size = max(2*size, min(8*size, most+1024))
			r.kept = append(make([]byte, 0, size), r.kept...)
		}
		r.kept = append(r.kept, p[:n]...)
	}
	return n, err
}

func (r *jsonReader) read(p []byte) (int, error) {
	if r.refused != nil {
		return 0, r.refused
	}
	for len(r.out) == 0 {
		if r.tooLong != nil {
			r.refused = r.tooLong
			return 0, r.refused
		}
		window := r.fill(1)
		if len(window) == 0 {
			return 0, r.srcErr
		}
		outside := isJSONSpace(window[0]) || window[0] == ':'
		if r.raw != "" && (r.started || !outside) {
			r.started = true
			return r.readRaw(p)
		}
		if window[0] == '"' {
			if r.refused = r.readString(); r.refused != nil {
				return 0, r.refused
			}
		} else if n := r.readPlain(p); n > 0 {
			return n, nil
		}
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

func isJSONSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }

// readPlain passes on what stands between strings.
func (r *jsonReader) readPlain(p []byte) int {
	read, written := 0, 0
	for ; read < len(r.window) && written < len(p); read++ {
		c := r.window[read]
		kind, longest := byte(0), 0
		switch {
		case isJSONSpace(c):
			kind, longest = ' ', 1
		case '0' <= c && c <= '9':
			kind, longest = '0', r.digits
		}
		if c == '"' || r.raw != "" && kind != ' ' && c != ':' {
			break
		}
		r.started = r.started || kind != ' ' && c != ':'
		if kind != r.runKind {
			r.runKind, r.run = kind, 0
		}
		r.run++
		if kind != 0 && r.run > longest {
			r.fewer = r.fewer || kind == '0'
			continue
		}
		p[written] = c
		written++
	}
	r.window = r.window[read:]
	return written
}

func (r *jsonReader) readRaw(p []byte) (int, error) {
	if r.rawLeft == 0 {
		r.refused = fieldError{r.raw}
		return 0, r.refused
	}
	n := 0
	for ; n < min(len(p), len(r.window), r.rawLeft); n++ {
		c := r.window[n]
		p[n] = c
		switch {
		case r.escaped:
			r.escaped = false
		case r.inString && c == '\\':
			r.escaped = true
		case c == '"' && !r.inString && n > 0:
			return r.passed(n), nil
		case c == '"':
			r.inString = !r.inString
		}
	}
	return r.passed(n), nil
}

func (r *jsonReader) passed(n int) int {
	r.window = r.window[n:]
	r.rawLeft -= n
	return n
}

func (r *jsonReader) readString() error {
	direct := !r.started
	r.started, r.runKind = true, 0
	size := r.strings
	if r.name {
		size = maxRawFieldNameBytes
	}
	start := r.fill(size + 1)
	whole := len(start) <= size
	start = start[:min(size, len(start))]
	end := 1
	for end < len(start) && start[end] != '"' {
		if start[end] == '\\' {
			end++
		}
		end++
	}
	if end < len(start) || whole {
		r.out = start[:min(end+1, len(start))]
		r.window = r.window[len(r.out):]
		return nil
	}
	if r.name {
		r.tooLong = fmt.Errorf("json: unknown field %q", start[1:])
		r.out = start
		return nil
	}
	if !direct || r.limit.bytes == 0 {
		valid, err := r.readText(func([]byte) {})
		if r.out = overlongString; !valid {
			r.out = damagedString
		}
		return err
	}
	text := limitedText{limit: r.limit}
	r.out = []byte(`""`)
	valid, err := r.readText(text.add)
	if err != nil {
		return err
	}
	if !valid {
		r.out = damagedString
		return nil
	}
	value := text.value()
	r.text = &value
	return nil
}

// readText decodes the string at the start of the window piece by piece, and
// reports whether it is UTF-8.
func (r *jsonReader) readText(add func([]byte)) (valid bool, err error) {
	r.window = r.window[1:]
	valid = true
	var decoded []byte
	for {
		// A surrogate pair is the longest character, with twelve bytes.
		n, closed := splitJSONString(r.fill(12))
		if n == 0 && !closed {
			return false, errors.New("unterminated JSON string")
		}
		first := cap(r.buf) - cap(r.window)
		last := first + n
		next := r.buf[last]
		r.buf[first-1], r.buf[last] = '"', '"'
		piece := r.buf[first-1 : last+1]
		if !json.Valid(piece) {
			return false, errors.New("invalid JSON string")
		}
		valid = valid && utf8.Valid(piece)
		// The syntax is valid, so an error only reports replaced characters.
		decoded, _ = jsontext.AppendUnquote(decoded[:0], piece)
		add(decoded)
		r.buf[last] = next
		r.window = r.window[n:]
		if closed {
			r.window = r.window[1:]
			return valid, nil
		}
	}
}

// splitJSONString returns how much of the inside of a string can be decoded on
// its own, and whether the string ends there. It cuts no character, escape or
// surrogate pair.
func splitJSONString(inside []byte) (n int, closed bool) {
	for i := 0; i < len(inside); {
		size, high := 1, false
		switch c := inside[i]; {
		case c == '"':
			return i, true
		case c == '\\':
			size = 2
			if i+1 < len(inside) && inside[i+1] == 'u' {
				size = 6
			}
			if i+size > len(inside) {
				return n, false
			}
			high = size == 6 && inside[i+2]|0x20 == 'd' && strings.IndexByte("89abAB", inside[i+3]) >= 0
		case c >= utf8.RuneSelf:
			if !utf8.FullRune(inside[i:]) {
				return n, false
			}
			_, size = utf8.DecodeRune(inside[i:])
		}
		if n = i; !high {
			n += size
		}
		i += size
	}
	return n, false
}

// limitedText collects a text up to a little more than its limit.
type limitedText struct {
	limit textLimit
	kept  strings.Builder
	more  bool // the rest is not only white space
}

func (t *limitedText) add(piece []byte) {
	if t.limit.dropNUL && bytes.IndexByte(piece, 0) >= 0 {
		piece = slices.DeleteFunc(piece, func(c byte) bool { return c == 0 })
	}
	if t.limit.trimmed && t.kept.Len() == 0 {
		piece = bytes.TrimLeftFunc(piece, unicode.IsSpace)
	}
	// With room for one more character, a text cut between two is still too long.
	size := t.limit.bytes + utf8.UTFMax
	if room := size - t.kept.Len(); len(piece) > room {
		for room > 0 && !utf8.RuneStart(piece[room]) {
			room--
		}
		t.more = t.more || len(bytes.TrimSpace(piece[room:])) > 0
		piece = piece[:room]
	}
	if need := t.kept.Len() + len(piece); need > t.kept.Cap() {
		old := t.kept.String()
		t.kept = strings.Builder{}
		t.kept.Grow(min(8*need, size+1))
		t.kept.WriteString(old)
	}
	t.kept.Write(piece)
}

func (t *limitedText) value() string {
	if t.more {
		t.kept.WriteByte('x')
	}
	return t.kept.String()
}
