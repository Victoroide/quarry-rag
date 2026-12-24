package extractor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf16"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

func TestTextExtractorRejectsTextAboveContentLimit(t *testing.T) {
	for name, text := range map[string]string{
		"ascii":   strings.Repeat("x", domain.MaxContentBytes+1),
		"unicode": strings.Repeat("界", domain.MaxContentBytes/3+1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(FileTypeText).Extract(t.Context(), strings.NewReader(text))
			if !errors.Is(err, ErrContentTooLarge) {
				t.Fatalf("expected the text limit, got %v", err)
			}
		})
	}
}

func TestTextExtractorAcceptsTextAtContentLimit(t *testing.T) {
	text, err := New(FileTypeText).Extract(t.Context(), strings.NewReader(" \n"+strings.Repeat("x", domain.MaxContentBytes)+"\n "))
	if err != nil {
		t.Fatal(err)
	}
	if len(text) != domain.MaxContentBytes {
		t.Fatalf("returned %d text bytes", len(text))
	}
}

func utf16LE(text string) string {
	encoded := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune(text)) {
		encoded = binary.LittleEndian.AppendUint16(encoded, unit)
	}
	return string(encoded)
}

func TestTextDecodeMatchesLegacyAtLimits(t *testing.T) {
	const limit = domain.MaxContentBytes
	full := strings.Repeat("x", limit)
	for _, tt := range []struct {
		name string
		text string
		size int // of the extracted text, or 0 when it is too large
	}{
		{"at the limit", full, limit},
		{"one byte above", full + "x", 0},
		{"inside white space", strings.Repeat(" \n", 500_000) + full + strings.Repeat("\t ", 500_000), limit},
		{"inside wide white space", strings.Repeat("\u3000", 400_000) + full + strings.Repeat("\u3000 ", 400_000), limit},
		{"inner white space up to the limit", full[:limit-3] + "  y", limit},
		{"inner white space across the limit", full[:limit-1] + "  y", 0},
		{"inner white space past the limit", full + "\n y", 0},
		{"wide white space across the limit", full[:limit-1] + "\u3000 ", limit - 1},
		{"character that fits after wide white space past the limit", full[:limit-2] + "\u3000y", 0},
		{"three bytes up to the limit", full[:limit-3] + "界", limit},
		{"three bytes across the limit", full[:limit-2] + "界", 0},
		{"nul at the limit", full + "\x00 \x00", limit},
		{"only white space", strings.Repeat(" ", 2*limit), -1},
	} {
		for encoding, data := range map[string]string{"utf8": tt.text, "utf16": utf16LE(tt.text)} {
			t.Run(tt.name+"/"+encoding, func(t *testing.T) {
				got, err := New(FileTypeText).Extract(t.Context(), strings.NewReader(data))
				var wantErr error
				switch tt.size {
				case 0:
					wantErr = ErrContentTooLarge
				case -1:
					wantErr = ErrNoText
				}
				if !errors.Is(err, wantErr) || wantErr == nil && len(got) != tt.size {
					t.Fatalf("%d bytes, err=%v; want %d bytes, err=%v", len(got), err, tt.size, wantErr)
				}
				want, legacyErr := legacyDecodeText(t.Context(), strings.NewReader(data), limit, maxSourceBytes)
				if diff := textResultDiff(got, err, want, legacyErr); diff != "" {
					t.Fatal(diff)
				}
			})
		}
	}
}

func TestTextDecodeSequencesAcrossReads(t *testing.T) {
	check := func(t *testing.T, name, data string, r io.Reader) {
		t.Helper()
		want, wantErr := legacyDecodeText(t.Context(), strings.NewReader(data), domain.MaxContentBytes, maxSourceBytes)
		got, err := decodeText(t.Context(), r, domain.MaxContentBytes, maxSourceBytes)
		if diff := textResultDiff(got, err, want, wantErr); diff != "" {
			t.Errorf("%s: %s", name, diff)
		}
	}
	for _, tt := range []struct {
		name  string
		mark  string
		unit  string
		parts []string
	}{
		{"utf8", "", "x", []string{
			"é", "世", "🌍", "\uFFFD", "\u3000", "\x00", "\xff", "\xff\xff", "\xff\x00\xff", "\xffa\xff",
			"\xc3", "\xe4\xb8", "\xf0\x9f\x8c", "\xf0\x9f\x8c\xff", "\xe4\xb8世", "\xed\xa0\x80", "\xc0\x80", "\xf4\x90\x80\x80",
		}},
		{"utf16", "\xff\xfe", "x\x00", []string{
			"\x16\x4e", "\x3c\xd8\x0d\xdf", "\x3c\xd8", "\x0d\xdf", "\x0d\xdf\x3c\xd8", "\x3c\xd8\x3c\xd8\x0d\xdf",
			"\x3c\xd8\x00\x00\x0d\xdf", "\x3c\xd8 \x00", "\x00\x30", "\xfd\xff", "\x3c", "\x3c\xd8\x0d",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, part := range tt.parts {
				for _, tail := range []string{"", strings.Repeat(tt.unit, 12), " "} {
					name := fmt.Sprintf("%q then %q", part, tail)
					small := tt.mark + strings.Repeat(tt.unit, 12) + part + tail
					check(t, name+" in single bytes", small, iotest.OneByteReader(strings.NewReader(small)))
					check(t, name+" with the end", small, iotest.DataErrReader(strings.NewReader(small)))
					for before := textBufferBytes - 6; before <= textBufferBytes+1; before++ {
						head := tt.mark + strings.Repeat(tt.unit, (before-len(tt.mark))/len(tt.unit))
						data := head + part + tail
						check(t, fmt.Sprintf("%s at byte %d", name, len(head)), data, strings.NewReader(data))
					}
				}
			}
		})
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestTextDecodeReportsSourceErrorsFirst(t *testing.T) {
	const contentLimit = 100
	text := strings.Repeat("x", 4*textBufferBytes)
	failure := errors.New("connection reset")
	for _, tt := range []struct {
		name        string
		sourceLimit int
		source      func(cancel context.CancelFunc) io.Reader
		want        error
		message     string
	}{
		{"read error", maxSourceBytes, func(context.CancelFunc) io.Reader {
			return io.MultiReader(strings.NewReader(text), iotest.ErrReader(failure))
		}, failure, "extractor: text: connection reset"},
		{"unexpected end after one byte", maxSourceBytes, func(context.CancelFunc) io.Reader {
			return io.MultiReader(strings.NewReader("x"), iotest.ErrReader(io.ErrUnexpectedEOF))
		}, io.ErrUnexpectedEOF, "extractor: text: unexpected EOF"},
		{"canceled request", maxSourceBytes, func(cancel context.CancelFunc) io.Reader {
			return io.MultiReader(strings.NewReader(text), readerFunc(func(p []byte) (int, error) {
				cancel()
				return copy(p, "x"), nil
			}))
		}, context.Canceled, "extractor: text: context canceled"},
		{"oversize source", len(text) - 1, func(context.CancelFunc) io.Reader {
			return strings.NewReader(text)
		}, nil, fmt.Sprintf("extractor: text: source exceeds maximum size of %d bytes", len(text)-1)},
		{"read error past the source limit", len(text) - 1, func(context.CancelFunc) io.Reader {
			return io.MultiReader(strings.NewReader(text), iotest.ErrReader(failure))
		}, nil, fmt.Sprintf("extractor: text: source exceeds maximum size of %d bytes", len(text)-1)},
		{"source at its limit", len(text), func(context.CancelFunc) io.Reader {
			return strings.NewReader(text)
		}, ErrContentTooLarge, ErrContentTooLarge.Error()},
		{"canceled after the end", maxSourceBytes, func(cancel context.CancelFunc) io.Reader {
			return readerFunc(func(p []byte) (int, error) {
				cancel()
				return copy(p, text[:contentLimit+1]), io.EOF
			})
		}, ErrContentTooLarge, ErrContentTooLarge.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for name, decode := range map[string]func(context.Context, io.Reader, int, int) (string, error){
				"decoder": decodeText, "legacy": legacyDecodeText,
			} {
				ctx, cancel := context.WithCancel(t.Context())
				got, err := decode(ctx, tt.source(cancel), contentLimit, tt.sourceLimit)
				cancel()
				if got != "" || err == nil || err.Error() != tt.message {
					t.Fatalf("%s: text=%q err=%v; want %s", name, got, err, tt.message)
				}
				if tt.want != nil && !errors.Is(err, tt.want) || tt.want == nil && errors.Is(err, ErrContentTooLarge) {
					t.Fatalf("%s: error identity of %v", name, err)
				}
			}
		})
	}
}

func TestTextDecodeAllocationIsBounded(t *testing.T) {
	for name, data := range map[string][]byte{
		"utf8":  bytes.Repeat([]byte("a"), 20<<20),
		"utf16": append([]byte{0xff, 0xfe}, bytes.Repeat([]byte("a\x00"), 10<<20)...),
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := New(FileTypeText).Extract(t.Context(), bytes.NewReader(data))
			runtime.ReadMemStats(&after)
			if !errors.Is(err, ErrContentTooLarge) {
				t.Fatalf("expected the text limit, got %v", err)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= 10<<20 {
				t.Fatalf("allocated %d bytes to refuse %d", allocated, len(data))
			}
		})
	}
}

func BenchmarkTextDecode(b *testing.B) {
	const size = 20 << 20
	space := strings.Repeat(" ", 2<<20)
	for _, input := range []struct {
		name string
		data string
	}{
		{"utf8", strings.Repeat("a", size)},
		{"utf16", "\xff\xfe" + strings.Repeat("a\x00", size/2)},
		{"utf8 white space", strings.Repeat(" ", size)},
		{"utf8 wide white space", strings.Repeat("\u3000", size/3)},
		{"utf16 white space", "\xff\xfe" + strings.Repeat(" \x00", size/2)},
		{"accepted inside white space", space + strings.Repeat("a", 950_000) + space},
	} {
		for _, decoder := range []struct {
			name   string
			decode func(context.Context, io.Reader, int, int) (string, error)
		}{{"one pass", decodeText}, {"legacy", legacyDecodeText}} {
			b.Run(input.name+"/"+decoder.name, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(input.data)))
				for b.Loop() {
					_, _ = decoder.decode(b.Context(), strings.NewReader(input.data), domain.MaxContentBytes, maxSourceBytes)
				}
			})
		}
	}
}

// invalidTextCase is a text with a byte that is not UTF-8 and the position of that byte.
type invalidTextCase struct {
	name string
	data string
	at   int64
}

func invalidTextCases() []invalidTextCase {
	cases := []invalidTextCase{
		{"first byte", "\xe9 at the start", 0},
		{"after a byte order mark", "\xef\xbb\xbfcaf\xe9", 6},
		{"lone continuation byte", "ab\x80cd", 2},
		{"byte that no sequence starts with", "ab\xffcd", 2},
		{"overlong letter", "ab\xc0\x80cd", 2},
		{"surrogate", "ab\xed\xa0\x80cd", 2},
		{"above the last code point", "ab\xf4\x90\x80\x80cd", 2},
		{"sequence cut by the next letter", "ab\xe4\xb8cd", 2},
		{"letter cut at the end of the file", "abc\xe4\xb8", 3},
		{"first byte of a letter at the end of the file", "ab\xc3", 2},
		{"cut after a good letter", "世界\xf0\x9f\x8c", 6},
	}
	for _, at := range []int{1, 8191, 8192, 8193, textBufferBytes - 1, textBufferBytes, textBufferBytes + 1, 3*textBufferBytes + 7, 900_000} {
		filler := strings.Repeat("x", at)
		cases = append(cases,
			invalidTextCase{fmt.Sprintf("Latin-1 letter at byte %d", at), filler + "caf\xe9 au lait", int64(at + 3)},
			invalidTextCase{fmt.Sprintf("letter cut at the end after %d bytes", at), filler + "\xf0\x9f\x8c", int64(at)},
		)
	}
	return cases
}

func TestTextDecodeRefusesInvalidUTF8AtItsPosition(t *testing.T) {
	readers := map[string]func(string) io.Reader{
		"whole":       func(s string) io.Reader { return strings.NewReader(s) },
		"single byte": func(s string) io.Reader { return iotest.OneByteReader(strings.NewReader(s)) },
		"with the end": func(s string) io.Reader {
			return iotest.DataErrReader(strings.NewReader(s))
		},
		"three bytes": func(s string) io.Reader { return chunkReader{strings.NewReader(s), 3} },
		"half buffer": func(s string) io.Reader { return chunkReader{strings.NewReader(s), textBufferBytes / 2} },
	}
	for _, tt := range invalidTextCases() {
		for name, reader := range readers {
			if name == "single byte" && len(tt.data) > 1<<16 {
				continue
			}
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				got, err := decodeText(t.Context(), reader(tt.data), domain.MaxContentBytes, maxSourceBytes)
				var invalid *InvalidTextError
				if !errors.As(err, &invalid) || invalid.Offset != tt.at || got != "" {
					t.Fatalf("text of %d bytes, err=%v; want an invalid byte at %d", len(got), err, tt.at)
				}
				if strings.Contains(err.Error(), "caf") || strings.Contains(err.Error(), "lait") {
					t.Fatalf("the error repeats text of the file: %v", err)
				}
			})
		}
	}
}

func TestTextDecodeKeepsLettersThatCrossAReadBorder(t *testing.T) {
	for _, letter := range []string{"é", "世", "🌍", "\uFFFD"} {
		for before := textBufferBytes - 4; before <= textBufferBytes+1; before++ {
			data := strings.Repeat("x", before) + letter + " end"
			for name, r := range map[string]io.Reader{
				"whole":       strings.NewReader(data),
				"single byte": iotest.OneByteReader(strings.NewReader(data)),
				"with the end": iotest.DataErrReader(
					strings.NewReader(data)),
			} {
				got, err := decodeText(t.Context(), r, domain.MaxContentBytes, maxSourceBytes)
				if err != nil || got != data {
					t.Fatalf("%q after %d bytes, %s: %d bytes, err=%v", letter, before, name, len(got), err)
				}
			}
		}
	}
}

func TestTextDecodeReportsTheFirstOfTwoFaults(t *testing.T) {
	const limit = 100
	full := strings.Repeat("x", limit)
	for _, tt := range []struct {
		name string
		data string
		want error
	}{
		{"wrong byte before the text overflows", full[:50] + "\xe9" + full, &InvalidTextError{Offset: 50}},
		{"text overflows before the wrong byte", full + "xx\xe9", ErrContentTooLarge},
		{"wrong byte after white space at the limit", full + "  \xe9", &InvalidTextError{Offset: limit + 2}},
		{"wrong byte after the source limit", strings.Repeat("x", 4*textBufferBytes) + "\xe9", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sourceLimit := maxSourceBytes
			if tt.want == nil {
				sourceLimit = 2 * textBufferBytes
			}
			_, err := decodeText(t.Context(), strings.NewReader(tt.data), limit, sourceLimit)
			var wantInvalid *InvalidTextError
			switch {
			case tt.want == nil:
				if err == nil || !strings.Contains(err.Error(), "source exceeds maximum size") {
					t.Fatalf("err=%v; want the source limit", err)
				}
			case errors.As(tt.want, &wantInvalid):
				var invalid *InvalidTextError
				if !errors.As(err, &invalid) || invalid.Offset != wantInvalid.Offset {
					t.Fatalf("err=%v; want %v", err, tt.want)
				}
			case !errors.Is(err, tt.want):
				t.Fatalf("err=%v; want %v", err, tt.want)
			}
		})
	}
}
