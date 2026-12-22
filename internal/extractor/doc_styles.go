package extractor

import (
	"context"
	"encoding/binary"
	"slices"
)

const (
	docParagraphStyle = 1
	docCharacterStyle = 2
	docNormalStyle    = 0
	docMaxStyles      = 0x0FFE
)

// docStyle is an entry of the style sheet. hidden is the toggle operand that the
// style, together with the styles it is based on, applies to hidden text.
type docStyle struct {
	kind, base uint16
	hidden     byte
}

type docStyles []docStyle

// hides returns whether text is hidden after a style of the given kind is applied
// to it. A style that does not exist or has another kind changes nothing.
func (styles docStyles) hides(index, kind uint16, hidden bool) bool {
	if int(index) >= len(styles) || styles[index].kind != kind {
		return hidden
	}
	return docToggle(styles[index].hidden, hidden)
}

// readDOCStyles reads the style sheet, STSH. The styles after an entry that cannot
// be read are missing.
func readDOCStyles(table []byte, fib docFIB) docStyles {
	sheet, ok := fib.tableRange(table, 1)
	if !ok {
		return nil
	}
	info, sheet, ok := docSizedRecord(sheet)
	if !ok || len(info) < 4 {
		return nil
	}
	count := min(int(binary.LittleEndian.Uint16(info)), docMaxStyles)
	baseSize := int(binary.LittleEndian.Uint16(info[2:]))
	var styles docStyles
	for range count {
		var record []byte
		if record, sheet, ok = docSizedRecord(sheet); !ok {
			break
		}
		styles = append(styles, readDOCStyle(record, baseSize))
	}
	styles.inherit()
	return styles
}

// inherit combines the operand of each style with those of the styles it is based
// on. Each style is resolved once, after its base. Styles that are based on each
// other, without one that sets a value, change nothing.
func (styles docStyles) inherit() {
	resolved := make([]bool, len(styles))
	position := make([]int, len(styles)) // In the chain, counted from one.
	var chain []int
	for i := range styles {
		chain = chain[:0]
		index, base := i, byte(docStyleValue)
		for index < len(styles) && styles[index].kind == styles[i].kind {
			operand := styles[index].hidden
			if resolved[index] || operand != docStyleValue && operand != docStyleOpposite {
				base = operand
				break
			}
			if first := position[index]; first != 0 {
				for _, looped := range chain[first-1:] {
					styles[looped].hidden = docStyleValue
				}
				break
			}
			chain = append(chain, index)
			position[index] = len(chain)
			index = int(styles[index].base)
		}
		for _, index := range slices.Backward(chain) {
			if styles[index].hidden == docStyleOpposite {
				base = oppositeDOCToggle(base)
			}
			styles[index].hidden, resolved[index] = base, true
		}
	}
}

// oppositeDOCToggle returns the operand with the opposite effect.
func oppositeDOCToggle(operand byte) byte {
	switch operand {
	case docStyleValue:
		return docStyleOpposite
	case docStyleOpposite:
		return docStyleValue
	case docToggleOn:
		return docToggleOff
	}
	return docToggleOn
}

// readDOCStyle reads the properties of one style, STD. An empty or malformed
// record is a style without a kind.
func readDOCStyle(record []byte, baseSize int) docStyle {
	const minBaseSize = 10
	if baseSize < minBaseSize || len(record) < baseSize+2 {
		return docStyle{}
	}
	style := docStyle{hidden: docStyleValue}
	kind := binary.LittleEndian.Uint16(record[2:])
	style.kind, style.base = kind&0xF, kind>>4
	sets := int(binary.LittleEndian.Uint16(record[4:]) & 0xF)
	nameSize := 2*int(binary.LittleEndian.Uint16(record[baseSize:])) + 2 // With its terminator.
	record = record[baseSize+2:]
	if nameSize > len(record) {
		return docStyle{}
	}
	record = record[nameSize:]
	position := 0 // The character properties follow those of the paragraph.
	if style.kind == docParagraphStyle {
		position = 1
	}
	for i := range sets {
		set, rest, ok := docSizedRecord(record)
		if !ok {
			return docStyle{}
		}
		if i == position {
			for modifier, operand := range docModifiers(set) {
				if modifier == docModifierHidden {
					style.hidden = operand[0]
				}
			}
			break
		}
		record = rest
	}
	return style
}

// docSizedRecord splits data after the record that follows its two-byte size. The
// next record starts at an even offset.
func docSizedRecord(data []byte) (record, rest []byte, ok bool) {
	if len(data) < 2 {
		return nil, nil, false
	}
	size := int(binary.LittleEndian.Uint16(data))
	data = data[2:]
	if size > len(data) {
		return nil, nil, false
	}
	return data[:size], data[min(size+size%2, len(data)):], true
}

// docByteRange is a range of byte offsets in the WordDocument stream.
type docByteRange struct{ start, end uint32 }

// readDOCHiddenParagraphs returns the paragraphs whose style hides their text,
// sorted by offset, or none when their properties cannot be read. Only a context
// error is returned.
func readDOCHiddenParagraphs(ctx context.Context, word, table []byte, fib docFIB, styles docStyles) ([]docByteRange, error) {
	hides := false
	for i := range styles {
		hides = hides || styles.hides(uint16(i&0xFFFF), docParagraphStyle, false)
	}
	list, ok := fib.tableRange(table, 13) // PlcfBtePapx
	if !hides || !ok {
		return nil, nil
	}
	var hidden []docByteRange
	ok, err := readDOCPropertyPages(ctx, word, list, func(page []byte, previous uint32) (uint32, bool) {
		return readDOCParagraphPage(page, previous, func(start, end uint32, style uint16) bool {
			if !styles.hides(style, docParagraphStyle, false) || start == end {
				return true
			}
			if last := len(hidden) - 1; last >= 0 && hidden[last].end == start {
				hidden[last].end = end
				return true
			}
			if len(hidden) == maxDOCFormatRuns {
				return false
			}
			hidden = append(hidden, docByteRange{start: start, end: end})
			return true
		})
	})
	if err != nil || !ok {
		return nil, err
	}
	return hidden, nil
}

// readDOCParagraphPage visits the paragraphs of one page, which must not start
// before previous, with the index of their style, and returns the end of the last.
func readDOCParagraphPage(page []byte, previous uint32, visit func(start, end uint32, style uint16) bool) (uint32, bool) {
	const (
		last      = docPropertyPageSize - 1 // The paragraph count follows the properties.
		entrySize = 13
		maxCount  = 29
	)
	count := int(page[last])
	if count < 1 || count > maxCount {
		return 0, false
	}
	entries := 4 * (count + 1)
	start := docUint32(page, 0)
	if start < previous {
		return 0, false
	}
	for i := range count {
		end := docUint32(page, i+1)
		if end < start {
			return 0, false
		}
		style := uint16(docNormalStyle)
		if offset := 2 * int(page[entries+entrySize*i]); offset != 0 {
			if offset < entries+entrySize*count {
				return 0, false
			}
			// A zero size is followed by another one, which counts whole words.
			size := 2*int(page[offset]) - 1
			offset++
			if size < 0 {
				size = 2 * int(page[offset])
				offset++
			}
			if size < 2 || offset+size > last {
				return 0, false
			}
			style = binary.LittleEndian.Uint16(page[offset:])
		}
		if !visit(start, end, style) {
			return 0, false
		}
		start = end
	}
	return start, true
}
