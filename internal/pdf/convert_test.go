package pdf

import (
	"bytes"
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"testing"
)

func TestObjectAndGenerationNumbers(t *testing.T) {
	for _, tt := range []struct {
		tok     token
		id, gen bool
	}{
		{int64(0), true, true},
		{int64(math.MaxUint16), true, true},
		{int64(math.MaxUint16 + 1), true, false},
		{int64(math.MaxUint32), true, false},
		{int64(math.MaxUint32 + 1), false, false},
		{int64(-1), false, false},
		{float64(1), false, false},
		{keyword("R"), false, false},
		{nil, false, false},
	} {
		if id, ok := objectNumber(tt.tok); ok != tt.id || (ok && int64(id) != tt.tok) {
			t.Errorf("objectNumber(%v) = %d, %v, want %v", tt.tok, id, ok, tt.id)
		}
		if gen, ok := generationNumber(tt.tok); ok != tt.gen || (ok && int64(gen) != tt.tok) {
			t.Errorf("generationNumber(%v) = %d, %v, want %v", tt.tok, gen, ok, tt.gen)
		}
	}
}

func TestKeySuffix(t *testing.T) {
	got := objptr{id: 0xD4C3B2A1, gen: 0xF6E5}.keySuffix()
	if want := []byte{0xA1, 0xB2, 0xC3, 0xE5, 0xF6}; !bytes.Equal(got, want) {
		t.Errorf("keySuffix = % x, want % x", got, want)
	}
}

func TestValueInt(t *testing.T) {
	for _, x := range []int64{0, -7, math.MaxInt32, math.MinInt32, math.MaxInt64, math.MinInt64} {
		want := x
		if strconv.IntSize == 32 {
			want = min(max(x, math.MinInt32), math.MaxInt32)
		}
		if got := (Value{data: x}).Int(); int64(got) != want {
			t.Errorf("Int of %d = %d, want %d", x, got, want)
		}
	}
	if got := (Value{data: "text"}).Int(); got != 0 {
		t.Errorf("Int of a string = %d, want 0", got)
	}
}

// TestClassicEntryRange reads tables of one entry. An entry whose generation
// number is out of range is left out, and the entry of an older table is used.
func TestClassicEntryRange(t *testing.T) {
	read := func(table *xrefTable, gen, offset int64) {
		t.Helper()
		b := newBuffer(strings.NewReader(""), 0)
		tokens := []token{int64(1), int64(1), offset, gen, keyword("n"), keyword("trailer")}
		for i := len(tokens) - 1; i >= 0; i-- {
			b.unreadToken(tokens[i])
		}
		if _, err := readXrefTableData(b, table); err != nil {
			t.Fatalf("generation number %d: %v", gen, err)
		}
	}
	for _, tt := range []struct {
		gen  int64
		want xref
	}{
		{0, xref{ptr: objptr{1, 0}, offset: 9}},
		{math.MaxUint16, xref{ptr: objptr{1, math.MaxUint16}, offset: 9}},
		{math.MaxUint16 + 1, xref{}},
		{-1, xref{}},
	} {
		table := newXrefTable(0)
		read(table, tt.gen, 9)
		if got := table.get(1); got != tt.want {
			t.Errorf("generation number %d: entry = %+v, want %+v", tt.gen, got, tt.want)
		}
		want := tt.want
		if want == (xref{}) {
			want = xref{ptr: objptr{1, 0}, offset: 5}
		}
		read(table, 0, 5)
		if got := table.get(1); got != want {
			t.Errorf("generation number %d, then an older table: entry = %+v, want %+v", tt.gen, got, want)
		}
	}
}

// TestStreamEntryRange reads cross-reference streams of one entry. An entry is
// left out if its generation number or its object stream number is out of range.
func TestStreamEntryRange(t *testing.T) {
	for _, tt := range []struct {
		name          string
		kind          byte
		second, third uint64
		want          xref
	}{
		{"highest generation number", 1, 9, math.MaxUint16, xref{ptr: objptr{1, math.MaxUint16}, offset: 9}},
		{"generation number too high", 1, 9, math.MaxUint16 + 1, xref{}},
		{"generation number negative", 1, 9, math.MaxUint64, xref{}},
		{"offset above 32 bits", 1, 1 << 32, 0, xref{ptr: objptr{1, 0}, offset: 1 << 32}},
		{"highest stream number", 2, math.MaxUint32, 3, xref{ptr: objptr{1, 0}, inStream: true, stream: objptr{math.MaxUint32, 0}, offset: 3}},
		{"stream number too high", 2, math.MaxUint32 + 1, 3, xref{}},
		{"stream number negative", 2, math.MaxUint64, 3, xref{}},
	} {
		data := binary.BigEndian.AppendUint64([]byte{tt.kind}, tt.second)
		data = binary.BigEndian.AppendUint64(data, tt.third)
		r := &Reader{f: bytes.NewReader(data), end: int64(len(data))}
		hdr := dict{
			name("Length"): int64(len(data)),
			name("W"):      array{int64(1), int64(8), int64(8)},
			name("Index"):  array{int64(1), int64(1)},
		}
		table, err := readXrefStreamData(r, stream{hdr, objptr{}, 0}, newXrefTable(0), 2)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if got := table.get(1); got != tt.want {
			t.Errorf("%s: entry = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}
