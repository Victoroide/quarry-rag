package extractor

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/pdf"
)

const (
	maxPDFFontMapBytes = 256 << 10

	// maxPDFFontMapReplacement is the size in bytes of the longest text that a
	// Unicode map may give for one character code: four UTF-16 code units.
	maxPDFFontMapReplacement = 8

	// pdfTextPiece is the number of string bytes decoded between two checks of
	// the text limit.
	pdfTextPiece = 64
)

// pdfDecoder decodes the strings shown in one font.
type pdfDecoder struct {
	encoding pdf.TextEncoding
	// pieces reports that a code can stand for more than one character or needs
	// a search. Every other encoding gives at most one character for each byte,
	// so its strings are decoded whole.
	pieces    bool
	toUnicode pdf.Value            // Unicode map that sets the length of the codes, or null for one byte
	ranges    *[4][]pdfFontMapCode // read from toUnicode for the first string longer than a piece
}

func newPDFDecoder(value pdf.Value) *pdfDecoder {
	f := pdf.Font{V: value}
	decoder := &pdfDecoder{encoding: f.Encoder()}
	encoding := value.Key("Encoding")
	switch {
	case encoding.Kind() == pdf.Dict:
		decoder.pieces = true
	case (encoding.IsNull() || encoding.Name() == "Identity-H") && value.Key("ToUnicode").Kind() == pdf.Stream:
		// The library returns the bytes unchanged when it cannot read the map.
		// They can hold UTF-8, which must stay whole.
		decoder.pieces = decoder.encoding.Decode("\xff") != "\xff"
		decoder.toUnicode = value.Key("ToUnicode")
	}
	return decoder
}

// decode passes the text of raw to write in pieces of limited size. It stops at
// the first error of write and when the context ends.
func (d *pdfDecoder) decode(ctx context.Context, raw string, write func(text string) error) error {
	for raw != "" {
		if err := ctx.Err(); err != nil {
			return err
		}
		size := len(raw)
		if d.pieces && size > pdfTextPiece {
			var err error
			if size, err = d.piece(ctx, raw); err != nil {
				return err
			}
		}
		if err := write(d.encoding.Decode(raw[:size])); err != nil {
			return err
		}
		raw = raw[size:]
	}
	return nil
}

// piece returns the length of the first codes of raw that fill a piece.
func (d *pdfDecoder) piece(ctx context.Context, raw string) (int, error) {
	if d.toUnicode.IsNull() {
		return pdfTextPiece, nil
	}
	if d.ranges == nil {
		data, err := readPDFFontMap(ctx, d.toUnicode, maxPDFFontMapBytes)
		if err != nil {
			return 0, err
		}
		fontMap := parsePDFFontMap(data)
		d.ranges = &fontMap.ranges
	}
	size := 0
	for size < pdfTextPiece && size < len(raw) {
		size += pdfCodeLength(d.ranges, raw[size:])
	}
	return size, nil
}

// pdfFontMapCode is a range of character codes of the same length.
type pdfFontMapCode struct{ low, high string }

// pdfCodeLength returns the length of the first code of raw. The shortest
// matching range decides, and a byte outside every range is a code.
func pdfCodeLength(ranges *[4][]pdfFontMapCode, raw string) int {
	for n := 1; n <= len(ranges) && n <= len(raw); n++ {
		for _, codes := range ranges[n-1] {
			if codes.low <= raw[:n] && raw[:n] <= codes.high {
				return n
			}
		}
	}
	return 1
}

func readPDFFontMap(ctx context.Context, value pdf.Value, limit int64) ([]byte, error) {
	reader, err := openPDFStream(value)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(contextReader{ctx: ctx, reader: reader}, limit+1))
	closeErr := reader.Close()
	if err != nil {
		return nil, fmt.Errorf("extractor: pdf: read font map: %w", err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("extractor: pdf: close font map: %w", closeErr)
	}
	return data, nil
}

// maxPDFFontMapResources limits the dictionaries that a map opens. Documents
// use two.
const maxPDFFontMapResources = 16

type pdfFontMap struct {
	ranges      [4][]pdfFontMapCode // code ranges by code length
	replacement int                 // size in bytes of the longest replacement
	resources   int                 // number of dictionaries opened
}

// parsePDFFontMap reads the operators of a Unicode map as the library does, so
// that a replacement counts in whatever notation the map writes it. The result
// of a map that the library cannot read holds what precedes the failure.
func parsePDFFontMap(data []byte) (result pdfFontMap) {
	// The first operators receive an empty dictionary each, which stand for
	// the resources that a map opens.
	content := &pdfContent{}
	content.file.WriteString(pdfContentHead + strings.Repeat("0 dict resource\n", maxPDFFontMapResources))
	content.file.Write(data)
	content.file.WriteByte('\n')
	stream, err := content.stream()
	if err != nil {
		return result
	}
	defer func() { _ = recover() }()
	resources := make([]pdf.Value, 0, maxPDFFontMapResources)
	open := func(stack *pdf.Stack) {
		var resource pdf.Value
		if result.resources < len(resources) {
			resource = resources[result.resources]
		}
		result.resources++
		stack.Push(resource)
	}
	count := 0
	pdf.Interpret(stream, func(stack *pdf.Stack, op string) {
		switch op {
		case "resource":
			if len(resources) < maxPDFFontMapResources {
				resources = append(resources, stack.Pop())
			}
		case "findresource":
			stack.Pop()
			stack.Pop()
			open(stack)
		case "begincmap":
			open(stack)
		case "endcmap":
			stack.Pop()
		case "defineresource":
			stack.Pop()
			value := stack.Pop()
			stack.Pop()
			stack.Push(value)
		case "begincodespacerange", "beginbfchar", "beginbfrange":
			count = int(stack.Pop().Int64())
		case "endcodespacerange":
			for ; count > 0 && stack.Len() > 0; count-- {
				high, low := stack.Pop().RawString(), stack.Pop().RawString()
				if n := len(low); n > 0 && n <= len(result.ranges) && n == len(high) {
					result.ranges[n-1] = append(result.ranges[n-1], pdfFontMapCode{low, high})
				}
			}
		case "endbfchar", "endbfrange":
			for ; count > 0 && stack.Len() > 0; count-- {
				replacement := stack.Pop()
				result.replacement = max(result.replacement, len(replacement.RawString()))
				// The last byte of a code selects one of 256 replacements.
				for i := range min(replacement.Len(), 256) {
					result.replacement = max(result.replacement, len(replacement.Index(i).RawString()))
				}
				stack.Pop()
				if op == "endbfrange" {
					stack.Pop()
				}
			}
		}
	})
	return result
}
