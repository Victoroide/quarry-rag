package extractor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// legacyDecodeText is the decoder that decodeText replaced, with both limits as
// parameters and without its minimum of ten bytes. It exists only as the test
// oracle: extracted text identifies a document, so decodeText must return the same
// text and errors for every input. It keeps the old replacement of unpaired
// UTF-16 surrogates and refuses a byte that is not UTF-8, as the file has no letter
// to give instead: the text before that byte decides whether the text is too large first.
func legacyDecodeText(ctx context.Context, r io.Reader, contentLimit, sourceLimit int) (string, error) {
	data, err := io.ReadAll(io.LimitReader(contextReader{ctx: ctx, reader: r}, int64(sourceLimit)+1))
	if err != nil {
		return "", fmt.Errorf("extractor: text: %w", err)
	}
	if len(data) > sourceLimit {
		return "", fmt.Errorf("extractor: text: source exceeds maximum size of %d bytes", sourceLimit)
	}
	var text string
	if bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
		var order binary.ByteOrder = binary.LittleEndian
		if data[0] == 0xfe {
			order = binary.BigEndian
		}
		data = data[2:]
		units := make([]uint16, len(data)/2)
		for i := range units {
			units[i] = order.Uint16(data[2*i:])
		}
		text = string(utf16.Decode(units))
		if len(data)%2 != 0 {
			text += "\uFFFD"
		}
	} else {
		body := bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
		at := -1
		for i := 0; i < len(body) && at < 0; {
			r, size := utf8.DecodeRune(body[i:])
			if r == utf8.RuneError && size == 1 {
				at = i
			}
			i += size
		}
		if at >= 0 {
			before := strings.TrimSpace(strings.ReplaceAll(string(body[:at]), "\x00", ""))
			if len(before) > contentLimit {
				return "", ErrContentTooLarge
			}
			return "", &InvalidTextError{Offset: int64(len(data) - len(body) + at)}
		}
		text = string(body)
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\x00", ""))
	if len(text) > contentLimit {
		return "", ErrContentTooLarge
	}
	if text == "" {
		return "", fmt.Errorf("extractor: text: %w", ErrNoText)
	}
	return text, nil
}

// textResultDiff describes how two decoder results differ, or returns "".
func textResultDiff(got string, gotErr error, want string, wantErr error) string {
	if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
		return fmt.Sprintf("error %v, want %v", gotErr, wantErr)
	}
	for _, target := range []error{ErrContentTooLarge, ErrNoText} {
		if errors.Is(gotErr, target) != errors.Is(wantErr, target) {
			return fmt.Sprintf("error %v and the expected one differ on %q", gotErr, target)
		}
	}
	if got != want {
		at := 0
		for at < min(len(got), len(want)) && got[at] == want[at] {
			at++
		}
		return fmt.Sprintf("text of %d bytes differs from the expected %d bytes at byte %d", len(got), len(want), at)
	}
	return ""
}

type chunkReader struct {
	r    io.Reader
	size int
}

func (c chunkReader) Read(p []byte) (int, error) { return c.r.Read(p[:min(len(p), c.size)]) }

func FuzzTextDecodeMatchesLegacy(f *testing.F) {
	for _, data := range []string{
		"Plain text 世界 🌍 with several characters",
		"\xef\xbb\xbfReadable plain text",
		"\xff\xfeH\x00e\x00l\x00l\x00o\x00 \x00w\x00o\x00r\x00l\x00d\x00",
		"\xfe\xff\x00H\x00e\x00l\x00l\x00o\x00 \x00w\x00o\x00r\x00l\x00d",
		"\xff", "\xfe", "\xef\xbb", "\xef\xbbReadable plain text", "\xff\xfe", "\xff\xfea", "",
		"\xff\xfe\x3c\xd8\x0d\xdfplain te",                           // surrogate pair
		"\xff\xfe\x3c\xd8a\x00\x0d\xdfb\x00\x3c\xd8\x3c\xd8\x0d\xdf", // lone high, lone low, high before a pair
		"\xff\xfe\x0d\xdf\x3c\xd8c\x00d\x00",                         // reversed pair
		"\xff\xfea\x00b\x00c\x00d\x00\x3c\xd8",                       // pair cut by the end
		"\xfe\xff\x00a\x00b\x00c\x00d\xd8\x3c\x00",                   // pair cut by the end, odd last byte
		"invalid \xff\xfe\x00\xff runs \xf0\x9f\x8c split by nul \xe4\xb8",
		"replacement \uFFFD\xff\uFFFD character",
		" \t\r\n\v\f\u0085\u00a0\u3000surrounded by white space\u3000\u00a0\u0085 \x00 \n",
		"\x00 \x00 nul around text \x00 \x00",
		strings.Repeat("x", textBufferBytes-1) + "世界 and more text",
		strings.Repeat(" ", textBufferBytes-1) + "🌍 text after white space",
	} {
		size := uint32(len(data)) // #nosec G115 -- the seeds are short.
		for _, content := range []uint32{size, size / 2, 12, domain.MaxContentBytes} {
			f.Add([]byte(data), content, uint32(1<<20), uint16(textBufferBytes))
		}
		f.Add([]byte(data), uint32(domain.MaxContentBytes), size, uint16(1))
		f.Add([]byte(data), uint32(8), size-min(size, 1), uint16(3))
	}
	f.Fuzz(func(t *testing.T, data []byte, content, source uint32, readSize uint16) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		contentLimit, sourceLimit := int(content%(domain.MaxContentBytes+1)), int(source%(1<<20+1))
		want, wantErr := legacyDecodeText(t.Context(), bytes.NewReader(data), contentLimit, sourceLimit)
		chunks := chunkReader{bytes.NewReader(data), int(readSize) + 1}
		got, err := decodeText(t.Context(), chunks, contentLimit, sourceLimit)
		if diff := textResultDiff(got, err, want, wantErr); diff != "" {
			t.Fatalf("content limit %d, source limit %d, read size %d: %s", contentLimit, sourceLimit, chunks.size, diff)
		}
		// The last bytes and the end of the source can arrive in the same read.
		got, err = decodeText(t.Context(), iotest.DataErrReader(bytes.NewReader(data)), contentLimit, sourceLimit)
		if diff := textResultDiff(got, err, want, wantErr); diff != "" {
			t.Fatalf("content limit %d, source limit %d, data with the end of the source: %s", contentLimit, sourceLimit, diff)
		}
	})
}
