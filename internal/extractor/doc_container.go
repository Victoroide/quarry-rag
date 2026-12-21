package extractor

import "encoding/binary"

const (
	docSectorSize    = 512
	docSectorLinks   = docSectorSize / 4 // links in one allocation table sector
	docHeaderTables  = 109               // allocation table sectors that the header can list
	docEndOfChain    = 0xFFFFFFFE
	docUnusedSector  = 0xFFFFFFFF
	docSectorShiftAt = 0x1E // header field offsets
	docTableCountAt  = 0x2C
	docDirectoryAt   = 0x30
	docMiniTableAt   = 0x3C
	docExtensionsAt  = 0x48
	docTableSlotsAt  = 0x4C
)

// completeDOCTable returns data with table entries for the sectors at its end when
// it has the layout of the macOS writer, which omits them, and data itself otherwise.
//
// That writer stores the text, then consecutive table sectors, then the directory
// and the small streams, each in file order, and does not count the sectors after
// the text when it sizes the table. The added links therefore follow the file.
func completeDOCTable(data []byte) []byte {
	le := binary.LittleEndian
	if len(data) < docSectorSize || len(data)%docSectorSize != 0 ||
		le.Uint16(data[docSectorShiftAt:]) != 9 || le.Uint32(data[docExtensionsAt:]) != 0 {
		return data
	}
	tables := le.Uint32(data[docTableCountAt:])
	if tables < 1 || tables >= docHeaderTables {
		return data
	}
	slots := data[docTableSlotsAt:docSectorSize]
	if le.Uint32(slots[4*tables:]) != docUnusedSector {
		return data
	}

	// One more table sector must be enough.
	covered := tables * docSectorLinks
	uncovered := len(data)/docSectorSize - 1 - int(covered)
	if uncovered < 1 || uncovered > docSectorLinks {
		return data
	}
	sectors := covered + uint32(uncovered)

	first := le.Uint32(slots)
	if first > covered {
		return data
	}
	for i := range tables {
		if le.Uint32(slots[4*i:]) != first+i {
			return data
		}
	}
	directory := first + tables
	if le.Uint32(data[docDirectoryAt:]) != directory || directory >= sectors {
		return data
	}

	// The added sector must stay out of reach of the links of the upload.
	if le.Uint32(data[docMiniTableAt:]) == sectors {
		return data
	}
	table := data[docSectorSize*int(first+1):][:docSectorSize*int(tables)]
	for i := 0; i < len(table); i += 4 {
		if le.Uint32(table[i:]) == sectors {
			return data
		}
	}

	out := make([]byte, len(data), len(data)+docSectorSize)
	copy(out, data)
	le.PutUint32(out[docTableCountAt:], tables+1)
	le.PutUint32(out[docTableSlotsAt+4*tables:], sectors)
	for sector := covered; sector < covered+docSectorLinks; sector++ {
		next := uint32(docUnusedSector)
		if sector < sectors-1 {
			next = sector + 1
		} else if sector == sectors-1 {
			next = docEndOfChain
		}
		out = le.AppendUint32(out, next)
	}
	return out
}
