package extractor

import (
	"context"
	"encoding/binary"
	"iter"
	"sort"
	"unicode/utf16"
)

// maxDOCFormatRuns bounds the format runs kept for a document, at 16 bytes each.
const maxDOCFormatRuns = 1 << 20

const (
	docPropertyPageSize = 512
	docMaxPageRuns      = 101
	// docPageNumberMask selects the page number in an entry of the page list.
	docPageNumberMask = 0x3FFFFF
)

// Property modifiers (Sprm).
const (
	docModifierDeleted         = 0x0800 // sprmCFRMarkDel
	docModifierHidden          = 0x083C // sprmCFVanish
	docModifierStyle           = 0x4A30 // sprmCIstd
	docModifierScript          = 0x2A48 // sprmCIss
	docModifierSymbol          = 0x6A09 // sprmCSymbol
	docModifierSpecial         = 0x0855 // sprmCFSpec
	docModifierTableDefinition = 0xD608 // sprmTDefTable
	docModifierTabChanges      = 0xC615 // sprmPChgTabs
)

// Operands of a toggle.
const (
	docToggleOff     = 0x00
	docToggleOn      = 0x01
	docStyleValue    = 0x80
	docStyleOpposite = 0x81
)

// docFormat holds the character properties that change the extracted text. The
// zero value is current text at the baseline.
type docFormat struct {
	align   wordAlign
	deleted bool // Removed by a tracked change that was not accepted.
	hidden  bool // Neither shown nor printed by default.
	special bool // Not text when the character has a special meaning.
	symbol  rune // Shown in place of each docSymbolMark, or zero.
}

// docSymbolMark is the character that a document stores for a symbol. Its format
// has the font and the code.
const docSymbolMark = '('

// docFormatRun is text with a format other than the zero value. The offsets are
// byte offsets in the WordDocument stream.
type docFormatRun struct {
	start, end uint32
	docFormat
}

// readDOCFormatRuns returns the format runs of the document, sorted by offset, or
// none when the property data cannot be read. Only a context error is returned.
func readDOCFormatRuns(ctx context.Context, word, table []byte, fib docFIB) ([]docFormatRun, error) {
	fonts, styles := readDOCFontNames(table, fib), readDOCStyles(table, fib)
	hidden, err := readDOCHiddenParagraphs(ctx, word, table, fib, styles)
	if err != nil {
		return nil, err
	}
	var runs []docFormatRun
	add := func(start, end uint32, format docFormat) bool {
		if format == (docFormat{}) {
			return true
		}
		if last := len(runs) - 1; last >= 0 && runs[last].end == start && runs[last].docFormat == format {
			runs[last].end = end
			return true
		}
		if len(runs) == maxDOCFormatRuns {
			return false
		}
		runs = append(runs, docFormatRun{start: start, end: end, docFormat: format})
		return true
	}
	ok, err := readDOCCharacterRuns(ctx, word, table, fib, func(start, end uint32, modifiers []byte) bool {
		// A run can span paragraphs with different styles.
		for start < end {
			for len(hidden) > 0 && hidden[0].end <= start {
				hidden = hidden[1:]
			}
			inHidden, stop := false, end
			if len(hidden) > 0 {
				if inHidden = hidden[0].start <= start; inHidden {
					stop = min(end, hidden[0].end)
				} else {
					stop = min(end, hidden[0].start)
				}
			}
			if !add(start, stop, readDOCFormat(modifiers, fonts, styles, inHidden)) {
				return false
			}
			start = stop
		}
		return true
	})
	if err != nil || !ok {
		return nil, err
	}
	return runs, nil
}

// docDeletedAt reports whether the character that starts at a byte offset of the
// WordDocument stream is deleted.
func docDeletedAt(runs []docFormatRun, offset uint64) bool {
	return docFormatAt(runs, offset).deleted
}

// docFormatAt returns the format of the character that starts at a byte offset of
// the WordDocument stream.
func docFormatAt(runs []docFormatRun, offset uint64) docFormat {
	i := sort.Search(len(runs), func(i int) bool { return uint64(runs[i].end) > offset })
	if i == len(runs) || uint64(runs[i].start) > offset {
		return docFormat{}
	}
	return runs[i].docFormat
}

// readDOCCharacterRuns calls visit for each run of character properties, sorted
// by offset, with the modifiers that the run sets. It reports false when the
// property data is malformed or visit returns false, and the runs visited until
// then must not be used. A document without character properties has no runs.
func readDOCCharacterRuns(ctx context.Context, word, table []byte, fib docFIB, visit func(start, end uint32, modifiers []byte) bool) (bool, error) {
	list, ok := fib.tableRange(table, 12) // PlcfBteChpx
	if !ok {
		return false, nil
	}
	return readDOCPropertyPages(ctx, word, list, func(page []byte, previous uint32) (uint32, bool) {
		return readDOCPropertyPage(page, previous, visit)
	})
}

// readDOCPropertyPages calls read for each property page in list with the end of
// the previous page. It reports false when the list is malformed or read does.
func readDOCPropertyPages(ctx context.Context, word, list []byte, read func(page []byte, previous uint32) (uint32, bool)) (bool, error) {
	if len(list) == 0 {
		return true, nil
	}
	if len(list) < 12 || (len(list)-4)%8 != 0 {
		return false, nil
	}
	count := (len(list) - 4) / 8
	if count > len(word)/docPropertyPageSize {
		return false, nil
	}
	var end uint32 // End of the previous page's last run.
	for i := range count {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if docUint32(list, i) > docUint32(list, i+1) {
			return false, nil
		}
		number := docUint32(list, count+1+i) & docPageNumberMask
		page, ok := docRange(word, uint64(number)*docPropertyPageSize, docPropertyPageSize)
		if !ok {
			return false, nil
		}
		if end, ok = read(page, end); !ok {
			return false, nil
		}
	}
	return true, nil
}

// readDOCPropertyPage visits the runs of one page, which must not start before
// previous, and returns the end of its last run.
func readDOCPropertyPage(page []byte, previous uint32, visit func(start, end uint32, modifiers []byte) bool) (uint32, bool) {
	const last = docPropertyPageSize - 1 // The run count follows the properties.
	count := int(page[last])
	if count < 1 || count > docMaxPageRuns {
		return 0, false
	}
	propertyOffsets := page[4*(count+1):][:count]
	start := docUint32(page, 0)
	if start < previous {
		return 0, false
	}
	for i, half := range propertyOffsets {
		end := docUint32(page, i+1)
		if end < start {
			return 0, false
		}
		var modifiers []byte
		if offset := 2 * int(half); offset != 0 {
			if offset < 4*(count+1)+count || offset >= last {
				return 0, false
			}
			size := int(page[offset])
			if offset+1+size > last {
				return 0, false
			}
			modifiers = page[offset+1:][:size]
		}
		if !visit(start, end, modifiers) {
			return 0, false
		}
		start = end
	}
	return start, true
}

// readDOCFormat returns the format that the modifiers set. The last modifier of
// each property counts. An unknown alignment is the baseline. No style deletes text
// or gives it a special meaning. hidden is whether the style of the paragraph
// hides the text. A character style replaces what the modifiers before it say
// about hidden text.
func readDOCFormat(modifiers []byte, fonts []string, styles docStyles, hidden bool) docFormat {
	format, styleHidden := docFormat{hidden: hidden}, hidden
	for modifier, operand := range docModifiers(modifiers) {
		switch modifier {
		case docModifierDeleted:
			format.deleted = docToggle(operand[0], false)
		case docModifierStyle:
			styleHidden = styles.hides(binary.LittleEndian.Uint16(operand), docCharacterStyle, hidden)
			format.hidden = styleHidden
		case docModifierHidden:
			format.hidden = docToggle(operand[0], styleHidden)
		case docModifierSpecial:
			format.special = docToggle(operand[0], false)
		case docModifierScript:
			switch operand[0] {
			case 1:
				format.align = wordSuperscript
			case 2:
				format.align = wordSubscript
			default:
				format.align = wordBaseline
			}
		case docModifierSymbol:
			var font string
			if index := int(binary.LittleEndian.Uint16(operand)); index < len(fonts) {
				font = fonts[index]
			}
			format.symbol = wordSymbol(font, binary.LittleEndian.Uint16(operand[2:]))
		}
	}
	return format
}

// docToggle returns the value that the operand of a toggle sets, which can also be
// the value of the style or its opposite. An unknown operand turns it off.
func docToggle(operand byte, style bool) bool {
	switch operand {
	case docToggleOn:
		return true
	case docStyleValue:
		return style
	case docStyleOpposite:
		return !style
	}
	return false
}

// readDOCFontNames returns the names of the font table, SttbfFfn, by their index.
// The names after an entry that cannot be read are missing.
func readDOCFontNames(table []byte, fib docFIB) []string {
	const (
		headerSize = 4  // Entry count and size of the extra data, which is zero.
		nameOffset = 39 // The name follows the metrics of a font.
	)
	data, ok := fib.tableRange(table, 15)
	if !ok || len(data) < headerSize || binary.LittleEndian.Uint16(data[2:]) != 0 {
		return nil
	}
	count := int(binary.LittleEndian.Uint16(data))
	data = data[headerSize:]
	var names []string
	for range count {
		if len(data) == 0 || int(data[0]) > len(data)-1 {
			break
		}
		font := data[1:][:data[0]]
		data = data[1+len(font):]
		var units []uint16
		for at := nameOffset; at+1 < len(font); at += 2 {
			unit := binary.LittleEndian.Uint16(font[at:])
			if unit == 0 {
				break
			}
			units = append(units, unit)
		}
		names = append(names, string(utf16.Decode(units)))
	}
	return names
}

// docModifiers yields each modifier with its operand, without the size byte of a
// variable operand. It ends at the first modifier whose operand does not fit, and
// at the table and tab modifiers, whose sizes follow other rules and which never
// apply to characters.
func docModifiers(data []byte) iter.Seq2[uint16, []byte] {
	return func(yield func(uint16, []byte) bool) {
		for len(data) >= 2 {
			modifier := binary.LittleEndian.Uint16(data)
			data = data[2:]
			if modifier == docModifierTableDefinition || modifier == docModifierTabChanges {
				return
			}
			var size int
			switch modifier >> 13 {
			case 0, 1:
				size = 1
			case 2, 4, 5:
				size = 2
			case 3:
				size = 4
			case 7:
				size = 3
			case 6:
				if len(data) == 0 {
					return
				}
				size = int(data[0])
				data = data[1:]
			}
			if size > len(data) || !yield(modifier, data[:size]) {
				return
			}
			data = data[size:]
		}
	}
}
