package extractor

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

const textBufferBytes = 32 << 10

type textExtractor struct{}

func (e *textExtractor) Type() FileType { return FileTypeText }

// Extract reads UTF-8, or UTF-16 with a byte order mark. A page that declares
// windows-1252 or ISO 8859-1, which ResolveForExtraction found, is read as windows-1252.
func (e *textExtractor) Extract(ctx context.Context, r io.Reader) (string, error) {
	enc := textEncodingOf(ctx)
	text, err := decodeText(ctx, r, domain.MaxContentBytes, maxSourceBytes)
	var invalid *InvalidTextError
	if errors.As(err, &invalid) && enc.declared != "" {
		err = &InvalidTextError{Offset: invalid.Offset, Declared: enc.declared}
	}
	return text, err
}

// decodeText decodes UTF-8, or UTF-16 with a byte order mark, in one pass that
// keeps at most contentLimit bytes of text. A byte that is not UTF-8 refuses the
// file with an InvalidTextError, also when it is the first byte of a letter that the
// file ends in; the first of that and ErrContentTooLarge in the file is reported. A
// source error, including a source longer than sourceLimit, is reported before both.
func decodeText(ctx context.Context, r io.Reader, contentLimit, sourceLimit int) (string, error) {
	return textDecoder{limit: contentLimit, legacy: textEncodingOf(ctx).legacy}.read(ctx, r, sourceLimit)
}

// textDecoder keeps the text between the first and the last character that is
// not white space, or with spaces all of it. Its state carries sequences that span two reads.
type textDecoder struct {
	spaces   bool             // white space at both ends and NUL are kept
	order    binary.ByteOrder // nil for UTF-8 and windows-1252
	legacy   bool             // windows-1252
	out      []byte
	limit    int
	end      int   // length of out up to its last character that is not white space
	high     rune  // high surrogate that waits for its low surrogate, or 0
	offset   int64 // bytes of the source before the bytes that decode gets
	full     bool  // white space past the limit was left out
	tooLarge bool
	err      *InvalidTextError
}

// read decodes one source. decodeText describes the errors.
func (d textDecoder) read(ctx context.Context, r io.Reader, sourceLimit int) (string, error) {
	src := &io.LimitedReader{R: contextReader{ctx: ctx, reader: r}, N: int64(sourceLimit) + 1}
	buf := make([]byte, textBufferBytes)
	pending := 0 // bytes at the start of buf that are not decoded yet
	marked, eof := false, false
	for !eof && !d.tooLarge && d.err == nil {
		n, err := src.Read(buf[pending:])
		pending += n
		eof = err == io.EOF
		if err != nil && !eof {
			return "", fmt.Errorf("extractor: text: %w", err)
		}
		used := 0
		if !marked {
			if pending < 3 && !eof {
				continue
			}
			used = d.readMark(buf[:pending])
			d.offset += int64(used)
			marked = true
		}
		decoded := d.decode(buf[used:pending], eof)
		d.offset += int64(decoded)
		used += decoded
		pending = copy(buf, buf[used:pending])
	}
	if !eof {
		if _, err := io.Copy(io.Discard, src); err != nil {
			return "", fmt.Errorf("extractor: text: %w", err)
		}
	}
	if src.N == 0 {
		return "", fmt.Errorf("extractor: text: source exceeds maximum size of %d bytes", sourceLimit)
	}
	if d.err != nil {
		return "", d.err
	}
	if d.tooLarge {
		return "", ErrContentTooLarge
	}
	if d.end == 0 {
		return "", fmt.Errorf("extractor: text: %w", ErrNoText)
	}
	return string(d.out[:d.end]), nil
}

// readMark selects the encoding and returns the length of the byte order mark.
func (d *textDecoder) readMark(p []byte) int {
	switch {
	case len(p) >= 2 && p[0] == 0xff && p[1] == 0xfe:
		d.order = binary.LittleEndian
		return 2
	case len(p) >= 2 && p[0] == 0xfe && p[1] == 0xff:
		d.order = binary.BigEndian
		return 2
	case len(p) >= 3 && p[0] == 0xef && p[1] == 0xbb && p[2] == 0xbf:
		return 3
	}
	return 0
}

// decode returns how many bytes of p it used. Only an incomplete sequence at the
// end of p stays unused, and only while more input can follow.
func (d *textDecoder) decode(p []byte, eof bool) int {
	if d.order != nil {
		return d.decodeUTF16(p, eof)
	}
	if d.legacy {
		return d.decodeLegacy(p)
	}
	return d.decodeUTF8(p, eof)
}

// decodeLegacy stops at the first byte that windows-1252 does not define and records
// its position, because the page then declares an encoding that it is not written in.
func (d *textDecoder) decodeLegacy(p []byte) int {
	i := 0
	for ; i < len(p) && !d.tooLarge; i++ {
		r := charmap.Windows1252.DecodeByte(p[i])
		if r == utf8.RuneError {
			d.err = &InvalidTextError{Offset: d.offset + int64(i)}
			break
		}
		d.add(r)
	}
	return i
}

// decodeUTF8 stops at the first byte that is not UTF-8 and records its position.
func (d *textDecoder) decodeUTF8(p []byte, eof bool) int {
	i := 0
	for i < len(p) && !d.tooLarge && d.err == nil {
		if c := p[i]; c < utf8.RuneSelf {
			i++
			if !d.spaces && isASCIISpace(c) && (len(d.out) == 0 || d.full) {
				for i < len(p) && isASCIISpace(p[i]) {
					i++
				}
				continue
			}
			d.add(rune(c))
			continue
		}
		if !eof && len(p)-i < utf8.UTFMax && !utf8.FullRune(p[i:]) {
			break
		}
		r, size := utf8.DecodeRune(p[i:])
		if r == utf8.RuneError && size == 1 {
			d.err = &InvalidTextError{Offset: d.offset + int64(i)}
			break
		}
		i += size
		d.add(r)
	}
	return i
}

// decodeUTF16 replaces each unpaired surrogate and an odd last byte with U+FFFD.
func (d *textDecoder) decodeUTF16(p []byte, eof bool) int {
	i := 0
	for ; i+1 < len(p) && !d.tooLarge; i += 2 {
		r := rune(d.order.Uint16(p[i:]))
		if d.high != 0 {
			pair := utf16.DecodeRune(d.high, r)
			d.high = 0
			d.add(pair)
			if pair != utf8.RuneError {
				continue
			}
		}
		switch {
		case !utf16.IsSurrogate(r):
			d.add(r)
		case r < 0xdc00:
			d.high = r
		default:
			d.add(utf8.RuneError)
		}
	}
	if eof {
		if d.high != 0 {
			d.add(utf8.RuneError)
		}
		if i < len(p) {
			d.add(utf8.RuneError)
		}
	}
	return i
}

// add appends r unless it is leading white space or NUL, which only a table keeps, because its
// reader refuses it: a cell without it can be another value. White space past the
// limit is left out because it may be trailing; any later character then proves
// that the text does not fit.
func (d *textDecoder) add(r rune) {
	space := !d.spaces && unicode.IsSpace(r)
	if r == 0 && !d.spaces || space && len(d.out) == 0 {
		return
	}
	if d.full || len(d.out)+utf8.RuneLen(r) > d.limit {
		if space {
			d.full = true
		} else {
			d.tooLarge = true
		}
		return
	}
	d.out = utf8.AppendRune(d.out, r)
	if !space {
		d.end = len(d.out)
	}
}

func isASCIISpace(c byte) bool { return c == ' ' || c >= '\t' && c <= '\r' }
