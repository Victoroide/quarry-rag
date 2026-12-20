package extractor

import (
	"context"
	"encoding/binary"
	"iter"
)

// maxDOCScriptRuns bounds the script runs kept for a document, at 12 bytes each.
const maxDOCScriptRuns = 1 << 20

const (
	docPropertyPageSize = 512
	docMaxPageRuns      = 101
	// docPageNumberMask selects the page number in an entry of the page list.
	docPageNumberMask = 0x3FFFFF
)

// Property modifiers (Sprm).
const (
	docModifierScript          = 0x2A48 // sprmCIss
	docModifierTableDefinition = 0xD608 // sprmTDefTable
	docModifierTabChanges      = 0xC615 // sprmPChgTabs
)

// docScriptRun is text set as a superscript or subscript. The offsets are byte
// offsets in the WordDocument stream.
type docScriptRun struct {
	start, end uint32
	align      wordAlign
}

// readDOCScripts returns the script runs of the document, sorted by offset, or
// none when the property data cannot be read. Only a context error is returned.
func readDOCScripts(ctx context.Context, word, table []byte, fib docFIB) ([]docScriptRun, error) {
	var runs []docScriptRun
	ok, err := readDOCCharacterRuns(ctx, word, table, fib, func(start, end uint32, modifiers []byte) bool {
		align := docScriptAlignment(modifiers)
		if align == wordBaseline || start == end {
			return true
		}
		if last := len(runs) - 1; last >= 0 && runs[last].end == start && runs[last].align == align {
			runs[last].end = end
			return true
		}
		if len(runs) == maxDOCScriptRuns {
			return false
		}
		runs = append(runs, docScriptRun{start: start, end: end, align: align})
		return true
	})
	if err != nil || !ok {
		return nil, err
	}
	return runs, nil
}

// readDOCCharacterRuns calls visit for each run of character properties, sorted
// by offset, with the modifiers that the run sets. It reports false when the
// property data is malformed or visit returns false, and the runs visited until
// then must not be used. A document without character properties has no runs.
func readDOCCharacterRuns(ctx context.Context, word, table []byte, fib docFIB, visit func(start, end uint32, modifiers []byte) bool) (bool, error) {
	list, ok := fib.tableRange(table, 12) // PlcfBteChpx
	if !ok || len(list) == 0 {
		return ok, nil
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
		if end, ok = readDOCPropertyPage(page, end, visit); !ok {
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

// docScriptAlignment returns the alignment that the modifiers set. The last one
// counts, and an unknown value is the baseline.
func docScriptAlignment(modifiers []byte) wordAlign {
	align := wordBaseline
	for modifier, operand := range docModifiers(modifiers) {
		if modifier != docModifierScript {
			continue
		}
		switch operand[0] {
		case 1:
			align = wordSuperscript
		case 2:
			align = wordSubscript
		default:
			align = wordBaseline
		}
	}
	return align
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
