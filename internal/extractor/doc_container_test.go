package extractor

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func docShortTableFixture(t testing.TB) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/short-table.doc")
	require.NoError(t, err)
	return data
}

func docShortTableText() string {
	paragraphs := make([]string, 514)
	for i := range paragraphs {
		paragraphs[i] = fmt.Sprintf("Paragraph %d: the area is %d square meters.", i, i*i)
	}
	return strings.Join(paragraphs, "\n\n")
}

func docSectorOffset(sector uint32) int { return 512 * int(sector+1) }

// docTableAt rebuilds the fixture with its allocation table in the given number
// of sectors from first on, as the writer places it after a longer text. The
// sectors between the text and the table are unused.
func docTableAt(t testing.TB, first, tables uint32) []byte {
	t.Helper()
	const textSectors, tailSectors = 127, 4
	source := docShortTableFixture(t)
	le := binary.LittleEndian

	directory := first + tables
	data := make([]byte, docSectorOffset(directory+tailSectors))
	copy(data, source[:docSectorOffset(textSectors)])
	copy(data[docSectorOffset(directory):], source[docSectorOffset(textSectors+1):])
	le.PutUint32(data[docTableCountAt:], tables)
	le.PutUint32(data[docDirectoryAt:], directory)
	le.PutUint32(data[0x3C:], directory+2)
	le.PutUint32(data[docSectorOffset(directory)+116:], directory+3)
	for i := range tables {
		le.PutUint32(data[docTableSlotsAt+4*i:], first+i)
	}

	table := bytes.Repeat([]byte{0xFF}, 512*int(tables))
	copy(table, source[docSectorOffset(textSectors):][:4*textSectors])
	for sector := first; sector < min(directory+tailSectors, 128*tables); sector++ {
		next := uint32(0xFFFFFFFE)
		if sector == directory {
			next = directory + 1
		}
		le.PutUint32(table[4*sector:], next)
	}
	copy(data[docSectorOffset(first):], table)
	return data
}

// docTableLayout returns a file without content that has only the header fields
// and the size of the writer's layout.
func docTableLayout(tables, uncovered uint32) []byte {
	covered := 128 * tables
	data := make([]byte, docSectorOffset(covered+uncovered))
	le := binary.LittleEndian
	le.PutUint16(data[docSectorShiftAt:], 9)
	le.PutUint32(data[docTableCountAt:], tables)
	le.PutUint32(data[docDirectoryAt:], covered)
	for i := range uint32(109) {
		sector := uint32(0xFFFFFFFF)
		if i < tables {
			sector = covered - tables + i
		}
		le.PutUint32(data[docTableSlotsAt+4*i:], sector)
	}
	return data
}

func requireSameSlice(t testing.TB, data []byte) {
	t.Helper()
	got := completeDOCTable(data)
	require.Len(t, got, len(data))
	if len(data) > 0 {
		require.Same(t, &data[0], &got[0])
	}
}

func TestDOCShortTable(t *testing.T) {
	want := docShortTableText()
	extract := func(t *testing.T, data []byte) {
		t.Helper()
		original := bytes.Clone(data)
		got, err := New(FileTypeDOC).Extract(t.Context(), bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, want, got)
		completeDOCTable(data)
		require.True(t, bytes.Equal(original, data), "the source bytes changed")
	}
	t.Run("directory past the table", func(t *testing.T) {
		extract(t, docShortTableFixture(t))
	})
	// Two table sectors cover 256 sectors. From 251 to 256 the first uncovered
	// sector moves from the last stream to the table itself.
	for first := uint32(251); first <= 256; first++ {
		t.Run(fmt.Sprintf("two table sectors from %d", first), func(t *testing.T) {
			data := docTableAt(t, first, 2)
			require.NotEqual(t, len(data), len(completeDOCTable(data)))
			extract(t, data)
		})
	}
	t.Run("covered file", func(t *testing.T) {
		data := docTableAt(t, 250, 2)
		requireSameSlice(t, data)
		extract(t, data)
	})
}

func TestDOCShortTableOtherLayouts(t *testing.T) {
	field := func(offset int, value uint32) func([]byte) []byte {
		return func(data []byte) []byte {
			binary.LittleEndian.PutUint32(data[offset:], value)
			return data
		}
	}
	for _, tc := range []struct {
		name   string
		data   []byte
		change func([]byte) []byte
	}{
		{"4096-byte sectors", docShortTableFixture(t), func(data []byte) []byte {
			binary.LittleEndian.PutUint16(data[docSectorShiftAt:], 12)
			return data
		}},
		{"extension table sector", docShortTableFixture(t), field(docExtensionsAt, 1)},
		{"partial last sector", docShortTableFixture(t), func(data []byte) []byte { return data[:len(data)-1] }},
		{"no table sector", docShortTableFixture(t), field(docTableCountAt, 0)},
		{"table count past the header", docShortTableFixture(t), field(docTableCountAt, 0xFFFFFFFF)},
		{"used slot after the table", docShortTableFixture(t), field(docTableSlotsAt+4, 126)},
		{"table sectors out of order", docTableAt(t, 253, 2), field(docTableSlotsAt+4, 252)},
		{"table sectors with a gap", docTableAt(t, 253, 2), field(docTableSlotsAt+4, 256)},
		{"directory before the table", docShortTableFixture(t), field(docDirectoryAt, 126)},
		{"directory after a gap", docShortTableFixture(t), field(docDirectoryAt, 129)},
		{"table past the covered sectors", docTableAt(t, 257, 2), nil},
		{"directory past the file", docTableAt(t, 256, 2), func(data []byte) []byte { return data[:docSectorOffset(258)] }},
		{"129 uncovered sectors", docShortTableFixture(t), func(data []byte) []byte {
			return append(data, make([]byte, docSectorOffset(128+129)-len(data))...)
		}},
		// Sector 258 is the first one past the file, where the added table sector goes.
		{"text links to the added sector", docTableAt(t, 252, 2), func(data []byte) []byte {
			// The text ends inside sector 98, whose link the reader does not need.
			binary.LittleEndian.PutUint32(data[docSectorOffset(254)+2*128+120:], 100*512-1)
			binary.LittleEndian.PutUint32(data[docSectorOffset(252)+4*98:], 258)
			return data
		}},
		{"table stream links to the added sector", docTableAt(t, 252, 2), field(docSectorOffset(252)+4*109, 258)},
		{"small streams start at the added sector", docTableAt(t, 252, 2), field(docMiniTableAt, 258)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := tc.data
			if tc.change != nil {
				data = tc.change(data)
			}
			requireSameSlice(t, data)
			_, err := New(FileTypeDOC).Extract(t.Context(), bytes.NewReader(data))
			require.ErrorIs(t, err, errDOCCorrupt)
		})
	}
}

func TestDOCShortTableKeepsContainerChecks(t *testing.T) {
	// The table sectors are 252 and 253, and the directory is 254 and 255.
	link := func(sector, next uint32) func([]byte) {
		return func(data []byte) {
			binary.LittleEndian.PutUint32(data[docSectorOffset(252)+4*int(sector):], next)
		}
	}
	for _, tc := range []struct {
		name, want string
		change     func([]byte)
	}{
		{"directory loop", errDOCCorrupt.Error(), link(255, 254)},
		{"directory leaves the file", errDOCCorrupt.Error(), link(255, 5000)},
		{"text leaves the file", errDOCCorrupt.Error(), link(10, 5000)},
		{"text ends early", errDOCCorrupt.Error(), link(10, 0xFFFFFFFE)},
		{"stream larger than the source", "WordDocument stream size exceeds the file size", func(data []byte) {
			// One byte more than the 258 sectors and the header of the source. The
			// copy is one sector larger.
			binary.LittleEndian.PutUint32(data[docSectorOffset(254)+2*128+120:], 259*512+1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := docTableAt(t, 252, 2)
			tc.change(data)
			require.Len(t, data, 259*512)
			require.Len(t, completeDOCTable(data), 260*512)
			_, err := New(FileTypeDOC).Extract(t.Context(), bytes.NewReader(data))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestDOCShortTableBounds(t *testing.T) {
	le := binary.LittleEndian
	for _, tc := range []struct{ tables, uncovered uint32 }{{1, 1}, {1, 128}, {108, 1}, {108, 112}, {108, 128}} {
		t.Run(fmt.Sprintf("%d table sectors and %d uncovered", tc.tables, tc.uncovered), func(t *testing.T) {
			data := docTableLayout(tc.tables, tc.uncovered)
			covered := 128 * tc.tables
			sectors := covered + tc.uncovered

			want := bytes.Clone(data)
			le.PutUint32(want[docTableCountAt:], tc.tables+1)
			le.PutUint32(want[docTableSlotsAt+4*tc.tables:], sectors)
			for sector := covered; sector < covered+128; sector++ {
				next := uint32(0xFFFFFFFF)
				switch {
				case sector < sectors-1:
					next = sector + 1
				case sector == sectors-1:
					next = 0xFFFFFFFE
				}
				want = le.AppendUint32(want, next)
			}
			require.True(t, bytes.Equal(want, completeDOCTable(data)))
		})
	}
	for _, tc := range []struct{ tables, uncovered uint32 }{{1, 0}, {1, 129}, {108, 0}, {108, 129}, {109, 1}} {
		t.Run(fmt.Sprintf("%d table sectors and %d uncovered are left", tc.tables, tc.uncovered), func(t *testing.T) {
			requireSameSlice(t, docTableLayout(tc.tables, tc.uncovered))
		})
	}
}

func TestDOCCompleteTableUnchanged(t *testing.T) {
	stories, err := os.ReadFile("testdata/stories.doc")
	require.NoError(t, err)
	for name, data := range map[string][]byte{
		"built file":   docFixture(t, docCompressedPiece(t, "Document preservation requires stable storage.")),
		"stories":      stories,
		"empty":        nil,
		"short header": docShortTableFixture(t)[:511],
		"header only":  docShortTableFixture(t)[:512],
	} {
		t.Run(name, func(t *testing.T) { requireSameSlice(t, data) })
	}
}
