package extractor

import (
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/pdf"
)

// Font widths in em.
const (
	pdfDefaultSpace   = 0.25 // space width of a font that does not state a usable one
	pdfUnknownAdvance = 0.5  // estimated advance of a glyph whose width is unknown
)

// maxPDFWidthNumbers bounds the composite font width numbers read per document.
const maxPDFWidthNumbers = 1 << 16

// A document keeps the widths of at most maxPDFKeptFonts fonts whose
// dictionaries print in at most maxPDFFontKey bytes. Other fonts are read again
// where they are used.
const (
	maxPDFKeptFonts = 1 << 10
	maxPDFFontKey   = 4 << 10
)

// pdfFont decodes shown strings and gives their advance.
type pdfFont struct {
	encoder *pdfDecoder
	simple  *[256]float64   // advance of each code in em, for a simple font
	wide    []pdfWidthRange // advances of a font with two-byte codes, sorted by first code
	dw      float64         // advance of a two-byte code that no range lists
	twoByte bool            // codes are two bytes and wide and dw hold their advances
	cmap    bool            // a composite font, whose codes may have several bytes
	unicode bool            // two-byte codes are UCS-2 values, not CIDs
	space   float64         // space width in em
	known   bool            // the advances are stated by the font
}

type pdfWidthRange struct {
	first, last int
	widths      []float64 // one advance per code, or one for the whole range
}

// newPDFFont reads the decoder and the widths of a font resource. numbers holds
// the composite font width numbers that the document may still read.
func newPDFFont(font pdf.Value, textOnly bool, numbers *int) *pdfFont {
	f := &pdfFont{encoder: pdfFontDecoder(font, textOnly), space: pdfDefaultSpace}
	switch font.Key("Subtype").Name() {
	case "Type0":
		f.cmap = true
		f.readComposite(font, numbers)
	case "Type1", "MMType1", "TrueType":
		if !f.readSimple(font, 0.001) {
			f.readStandard(font.Key("BaseFont").Name())
		}
	case "Type3":
		if matrix := font.Key("FontMatrix"); matrix.Kind() == pdf.Array && matrix.Len() == 6 {
			if unit, ok := pdfFinite(matrix.Index(0)); ok && unit != 0 {
				f.readSimple(font, unit)
			}
		}
	}
	return f
}

// pdfFinite returns a finite number operand.
func pdfFinite(v pdf.Value) (float64, bool) {
	if v.Kind() != pdf.Integer && v.Kind() != pdf.Real {
		return 0, false
	}
	x := v.Float64()
	return x, !math.IsInf(x, 0) && !math.IsNaN(x)
}

// readSimple reads /Widths, /FirstChar and /MissingWidth in glyph units, and
// reports whether the font states its widths.
func (f *pdfFont) readSimple(font pdf.Value, unit float64) bool {
	widths, first := font.Key("Widths"), font.Key("FirstChar")
	if widths.Kind() != pdf.Array || first.Kind() != pdf.Integer || first.Int64() < 0 || first.Int64() > 255 {
		return false
	}
	missing := 0.0
	if width, ok := pdfFinite(font.Key("FontDescriptor").Key("MissingWidth")); ok {
		missing = width * unit
	}
	table := new([256]float64)
	for code := range table {
		table[code] = missing
	}
	start := int(first.Int64())
	for i := 0; i < widths.Len() && start+i < len(table); i++ {
		if width, ok := pdfFinite(widths.Index(i)); ok {
			table[start+i] = width * unit
		}
	}
	f.simple, f.known = table, true
	if width := table[' ']; width > 0.05 && width < 1 {
		f.space = width
	}
	return true
}

// readStandard uses the built-in ASCII widths of a standard font. Other codes
// get an average advance.
func (f *pdfFont) readStandard(name string) {
	table := new([256]float64)
	switch widths := pdfStandardWidths[name]; {
	case widths != nil:
		for code := range table {
			table[code] = pdfUnknownAdvance
		}
		for i, width := range widths {
			table[' '+i] = float64(width) / 1000
		}
	case pdfCourierFonts[name]:
		for code := range table {
			table[code] = pdfCourierWidth
		}
	default:
		return
	}
	f.simple, f.known, f.space = table, true, table[' ']
}

// readComposite reads /DW and /W of the descendant font of a composite font
// whose codes are two bytes. /W ranges are kept as ranges. Once the document
// has read maxPDFWidthNumbers numbers, the widths of later fonts are unknown.
func (f *pdfFont) readComposite(font pdf.Value, numbers *int) {
	switch font.Key("Encoding").Name() {
	case "Identity-H", "UniGB-UCS2-H":
	default:
		return
	}
	descendant := font.Key("DescendantFonts").Index(0)
	if descendant.Kind() != pdf.Dict || *numbers <= 0 {
		return
	}
	dw := 1.0
	if width, ok := pdfFinite(descendant.Key("DW")); ok {
		dw = width / 1000
	}
	var ranges []pdfWidthRange
	if w := descendant.Key("W"); !w.IsNull() {
		if w.Kind() != pdf.Array {
			return
		}
		for i := 0; i < w.Len(); {
			entry, size, next, ok := pdfWidthEntry(w, i, *numbers)
			if size > *numbers {
				*numbers = 0
				return
			}
			*numbers -= size
			if !ok {
				return
			}
			ranges = append(ranges, entry)
			i = next
		}
	}
	slices.SortStableFunc(ranges, func(a, b pdfWidthRange) int { return a.first - b.first })
	f.wide, f.dw, f.twoByte, f.known = ranges, dw, true, true
	f.unicode = font.Key("Encoding").Name() == "UniGB-UCS2-H"
}

// pdfWidthEntry reads the /W entry at index i, either "first [w1 w2 ...]" or
// "first last w". It returns the count of numbers the entry holds and the index
// of the next entry. An entry with more numbers than limit is not read, and a
// malformed entry is not ok.
func pdfWidthEntry(w pdf.Value, i, limit int) (entry pdfWidthRange, size, next int, ok bool) {
	first, second := w.Index(i), w.Index(i+1)
	if first.Kind() != pdf.Integer || first.Int64() < 0 || first.Int64() > 0xFFFF {
		return entry, 1, i + 1, false
	}
	entry.first = int(first.Int64())
	if second.Kind() == pdf.Array {
		size = 1 + second.Len()
		if size > limit || second.Len() == 0 {
			return entry, size, i + 2, false
		}
		entry.last = entry.first + second.Len() - 1
		entry.widths = make([]float64, second.Len())
		for j := range entry.widths {
			width, finite := pdfFinite(second.Index(j))
			if !finite {
				return entry, size, i + 2, false
			}
			entry.widths[j] = width / 1000
		}
		return entry, size, i + 2, true
	}
	if second.Kind() != pdf.Integer || second.Int64() < first.Int64() || second.Int64() > 0xFFFF {
		return entry, 3, i + 3, false
	}
	width, ok := pdfFinite(w.Index(i + 2))
	entry.last, entry.widths = int(second.Int64()), []float64{width / 1000}
	return entry, 3, i + 3, ok
}

// width returns the advance of a two-byte code.
func (f *pdfFont) width(code int) float64 {
	i := sort.Search(len(f.wide), func(i int) bool { return f.wide[i].first > code }) - 1
	if i < 0 || code > f.wide[i].last {
		return f.dw
	}
	if r := f.wide[i]; len(r.widths) > 1 {
		return r.widths[code-r.first]
	}
	return f.wide[i].widths[0]
}

// codeWidth returns the advance of a two-byte code. /W lists CIDs: the code is
// the CID for Identity-H, and UniGB-UCS2-H maps U+0020 to U+007E to CIDs 1 to
// 95. The CIDs of its other codes are not known here, so they get /DW.
func (f *pdfFont) codeWidth(code int) float64 {
	switch {
	case !f.unicode:
		return f.width(code)
	case code >= 0x20 && code <= 0x7E:
		return f.width(code - 0x1F)
	}
	return f.dw
}

// advance returns the number of codes in a shown string, their widths in em
// and the number of single-byte space codes, which word spacing widens.
func (f *pdfFont) advance(raw string, decoded int) (codes int, em float64, spaces int) {
	switch {
	case f.twoByte:
		for i := 0; i+1 < len(raw); i += 2 {
			em += f.codeWidth(int(raw[i])<<8 | int(raw[i+1]))
			codes++
		}
		return codes, em, 0
	case f.cmap:
		codes = decoded
		return codes, pdfUnknownAdvance * float64(codes), strings.Count(raw, " ")
	}
	for i := range len(raw) {
		if f.simple != nil {
			em += f.simple[raw[i]]
		} else {
			em += pdfUnknownAdvance
		}
	}
	return len(raw), em, strings.Count(raw, " ")
}

// pdfWidths holds the fonts that a document has read, by the printed font
// dictionary, and the composite font width numbers that it may still read. A
// font shared by several pages or forms is read once. A printed dictionary names
// the objects it refers to by number, so equal keys read equal widths.
type pdfWidths struct {
	numbers int
	fonts   map[string]pdfFont
}

func newPDFWidths() *pdfWidths {
	return &pdfWidths{numbers: maxPDFWidthNumbers, fonts: make(map[string]pdfFont)}
}

// font returns a font resource with its own decoder and the widths that the
// document has read for it.
func (w *pdfWidths) font(font pdf.Value, textOnly bool) *pdfFont {
	key := font.String()
	if kept, found := w.fonts[key]; found {
		kept.encoder = pdfFontDecoder(font, textOnly)
		return &kept
	}
	f := newPDFFont(font, textOnly, &w.numbers)
	if len(key) <= maxPDFFontKey && len(w.fonts) < maxPDFKeptFonts {
		kept := *f
		kept.encoder = nil // each use reads its own
		w.fonts[key] = kept
	}
	return f
}
