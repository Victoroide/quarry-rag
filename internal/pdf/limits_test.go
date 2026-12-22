package pdf

import (
	"bytes"
	"compress/zlib"
	"encoding/ascii85"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// recordingSource records the offsets of the reads that reach the file.
type recordingSource struct {
	*bytes.Reader
	offsets []int64
}

func (s *recordingSource) ReadAt(p []byte, offset int64) (int, error) {
	s.offsets = append(s.offsets, offset)
	return s.Reader.ReadAt(p, offset)
}

const (
	firstLoaded  = 10 // number of the first object in the object stream
	xrefRowBytes = 4
)

// objectStreamFile is a file whose objects from firstLoaded on are in object
// stream 1. Object 2 is a plain stream, and object 3 the cross-reference stream.
type objectStreamFile struct {
	data          []byte
	objectStream  int // decoded length of the object stream
	xrefStream    int // decoded length of the cross-reference stream
	storedEntries int
}

func newObjectStreamFile(plainStream string, objects ...string) objectStreamFile {
	var header, body strings.Builder
	for i, object := range objects {
		fmt.Fprintf(&header, "%d %d ", firstLoaded+i, body.Len())
		body.WriteString(object)
		if i < len(objects)-1 {
			body.WriteByte(' ')
		}
	}
	content := header.String() + body.String()

	var file bytes.Buffer
	file.WriteString("%PDF-1.5\n")
	streamOffset := file.Len()
	fmt.Fprintf(&file, "1 0 obj\n<</Type/ObjStm/N %d/First %d/Length %d>>\nstream\n%s\nendstream\nendobj\n",
		len(objects), header.Len(), len(content), content)
	plainOffset := file.Len()
	fmt.Fprintf(&file, "2 0 obj\n%s\nendobj\n", plainStream)

	xrefOffset := file.Len()
	rows := xrefRow(1, streamOffset, 0) + xrefRow(1, plainOffset, 0) + xrefRow(1, xrefOffset, 0)
	for i := range objects {
		rows += xrefRow(2, 1, i)
	}
	fmt.Fprintf(&file, "3 0 obj\n<</Type/XRef/Size %d/W[1 2 1]/Index[1 3 %d %d]/Root %d 0 R/Length %d>>\nstream\n",
		firstLoaded+len(objects), firstLoaded, len(objects), firstLoaded, len(rows))
	file.WriteString(rows)
	fmt.Fprintf(&file, "\nendstream\nendobj\nstartxref\n%d\n%%%%EOF\n", xrefOffset)
	return objectStreamFile{file.Bytes(), len(content), len(rows), 3 + len(objects)}
}

// xrefRow encodes a cross-reference entry for /W[1 2 1].
func xrefRow(kind, field, index int) string {
	row, err := hex.DecodeString(fmt.Sprintf("%02x%04x%02x", kind, field, index))
	if err != nil {
		panic(err)
	}
	return string(row)
}

const emptyPlainStream = "<</Length 0>>\nstream\n\nendstream"

func openWithLimits(data []byte, limits Limits) (*Reader, error) {
	return NewReaderLimits(bytes.NewReader(data), int64(len(data)), limits)
}

// loadObject resolves object id and returns what the parser panicked with. The
// parser can reduce an error to text, so only LimitError identifies a limit.
func loadObject(r *Reader, id uint32) (value Value, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("resolve: %v", recovered)
			if cause, ok := recovered.(error); ok {
				err = cause
			}
		}
	}()
	return r.resolve(objptr{}, objptr{id, 0}), nil
}

func requireLimitError(t *testing.T, r *Reader, err error) {
	t.Helper()
	if err == nil {
		t.Error("the operation succeeded over the limit")
	}
	if !errors.Is(r.LimitError(), ErrLimitExceeded) {
		t.Errorf("LimitError() = %v, want one that wraps ErrLimitExceeded", r.LimitError())
	}
}

func TestLimitsWhileOpening(t *testing.T) {
	streams := newObjectStreamFile(emptyPlainStream, "<</A 1>>", "<</B 2>>")
	const classicEntries = 5
	var classic bytes.Buffer
	classic.WriteString("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n")
	xrefOffset := classic.Len()
	fmt.Fprintf(&classic, "xref\n0 %d\n0000000000 65535 f \n", classicEntries+2)
	classic.WriteString(strings.Repeat("0000000009 00000 n \n", classicEntries))
	fmt.Fprintf(&classic, "0000000000 00000 f \ntrailer\n<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", classicEntries+2, xrefOffset)

	first, chained := chainedXrefFile()
	tests := []struct {
		name  string
		data  []byte
		limit int
		set   func(*Limits, int64)
	}{
		{"cross-reference stream bytes", streams.data, streams.xrefStream, func(l *Limits, n int64) { l.XrefStreamBytes = n }},
		{"bytes of two cross-reference streams", chained, 2 * first, func(l *Limits, n int64) { l.XrefStreamBytes = n }},
		{"entries of a cross-reference stream", streams.data, streams.storedEntries, func(l *Limits, n int64) { l.XrefEntries = n }},
		{"entries of a classic table", classic.Bytes(), classicEntries, func(l *Limits, n int64) { l.XrefEntries = n }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var limits Limits
			tt.set(&limits, int64(tt.limit))
			r, err := openWithLimits(tt.data, limits)
			if err != nil || r.LimitError() != nil {
				t.Fatalf("at the limit: error = %v, LimitError() = %v", err, r.LimitError())
			}
			tt.set(&limits, int64(tt.limit-1))
			r, err = openWithLimits(tt.data, limits)
			if r != nil || !errors.Is(err, ErrLimitExceeded) {
				t.Errorf("over the limit: reader = %v, error = %v, want one that wraps ErrLimitExceeded", r, err)
			}
		})
	}
}

// chainedXrefFile returns a file with two cross-reference streams of the same
// decoded length, and that length.
func chainedXrefFile() (length int, data []byte) {
	var file bytes.Buffer
	file.WriteString("%PDF-1.5\n1 0 obj\n<<>>\nendobj\n")
	section := func(number int, extra string) int {
		offset := file.Len()
		fmt.Fprintf(&file, "%d 0 obj\n<</Type/XRef/Size 4/W[1 2 1]/Index[%d 1]/Root 1 0 R/Length %d%s>>\nstream\n", number, number, xrefRowBytes, extra)
		file.WriteString(xrefRow(1, offset, 0))
		file.WriteString("\nendstream\nendobj\n")
		return offset
	}
	previous := section(2, "")
	last := section(3, fmt.Sprintf("/Prev %d", previous))
	fmt.Fprintf(&file, "startxref\n%d\n%%%%EOF\n", last)
	return xrefRowBytes, file.Bytes()
}

func TestLimitsWhileLoadingObjects(t *testing.T) {
	const object = "<</Key(value)>>"
	file := newObjectStreamFile(emptyPlainStream, "<<>>", object)
	tests := []struct {
		name  string
		limit int
		set   func(*Limits, int64)
	}{
		{"object stream bytes", file.objectStream, func(l *Limits, n int64) { l.ObjectStreamBytes = n }},
		{"object bytes", len(object), func(l *Limits, n int64) { l.ObjectBytes = n }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var limits Limits
			tt.set(&limits, int64(tt.limit))
			r, err := openWithLimits(file.data, limits)
			if err != nil {
				t.Fatal(err)
			}
			value, err := loadObject(r, firstLoaded+1)
			if err != nil || value.Key("Key").RawString() != "value" || r.LimitError() != nil {
				t.Fatalf("at the limit: value = %v, error = %v, LimitError() = %v", value, err, r.LimitError())
			}
			tt.set(&limits, int64(tt.limit-1))
			if r, err = openWithLimits(file.data, limits); err != nil {
				t.Fatal(err)
			}
			_, err = loadObject(r, firstLoaded+1)
			requireLimitError(t, r, err)
		})
	}
}

func TestObjectTotalCountsEveryLoad(t *testing.T) {
	const object, broken = "<</Key(value)>>", "<</Key(value) 5>>"
	const loads = 20
	// The parser reads one token past a dictionary, so load the last object.
	valid := newObjectStreamFile(emptyPlainStream, "<<>>", object)
	invalid := newObjectStreamFile(emptyPlainStream, "<<>>", broken)

	t.Run("repeated loads", func(t *testing.T) {
		r, err := openWithLimits(valid.data, Limits{ObjectBytes: int64(loads * len(object))})
		if err != nil {
			t.Fatal(err)
		}
		for i := range loads {
			if _, err = loadObject(r, firstLoaded+1); err != nil {
				t.Fatalf("load %d: %v", i+1, err)
			}
		}
		_, err = loadObject(r, firstLoaded+1)
		requireLimitError(t, r, err)
	})

	t.Run("failed loads", func(t *testing.T) {
		r, err := openWithLimits(invalid.data, Limits{ObjectBytes: int64(loads * len(broken))})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = loadObject(r, firstLoaded+1); err == nil || r.LimitError() != nil {
			t.Fatalf("first failed load: error = %v, LimitError() = %v, want only a parse error", err, r.LimitError())
		}
		if r.objectBytes.Load() == 0 {
			t.Fatal("the bytes of a failed load were not counted")
		}
		for range 2 * loads {
			_, err = loadObject(r, firstLoaded+1)
		}
		requireLimitError(t, r, err)
	})
}

// TestObjectTotalWhileDecoding loads a name that starts where the buffer ends
// and is followed by more data.
func TestObjectTotalWhileDecoding(t *testing.T) {
	const before, object = "10 0 ", "/NameOfAnObject"
	load := func(total int) (r *Reader, b objectBuffer, loaded any, err error) {
		file := newObjectStreamFile(emptyPlainStream, "<<>>")
		r, err = openWithLimits(file.data, Limits{ObjectBytes: int64(total)})
		if err != nil {
			t.Fatal(err)
		}
		b = r.newObjectBuffer(io.MultiReader(strings.NewReader(before), strings.NewReader(object+" "+object)))
		b.seekForward(int64(len(before)))
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("load: %v", recovered)
			}
		}()
		return r, b, b.load(), nil
	}

	r, _, loaded, err := load(len(object))
	if err != nil || loaded != name(object[1:]) || r.LimitError() != nil {
		t.Errorf("at the total: object = %v, error = %v, LimitError() = %v", loaded, err, r.LimitError())
	}
	r, _, _, err = load(len(object) - 1)
	requireLimitError(t, r, err)

	const small = 4
	r, b, _, err := load(small)
	requireLimitError(t, r, err)
	if used, most := *b.decoded.used, int64(len(before)+small+1); used > most {
		t.Errorf("decoded %d bytes, want at most %d", used, most)
	}
}

// TestFiltersAreResolvedBeforeDecoding checks that the reader loads no object
// between the first read of a stream and the end of Value.Reader.
func TestFiltersAreResolvedBeforeDecoding(t *testing.T) {
	const text = "stream data"
	// deflate compresses one row that a PNG Up predictor restores.
	deflate := func(row string) string {
		var out bytes.Buffer
		w := zlib.NewWriter(&out)
		_, _ = io.WriteString(w, "\x02"+row)
		_ = w.Close()
		return out.String()
	}
	var encoded bytes.Buffer
	w := ascii85.NewEncoder(&encoded)
	_, _ = io.WriteString(w, text)
	_ = w.Close()
	encoded.WriteString("~>")

	for _, tt := range []struct{ name, filters, row string }{
		{"one filter", "/Filter 11 0 R/DecodeParms 13 0 R", text},
		{"two filters", "/Filter[11 0 R 12 0 R]/DecodeParms[13 0 R null]", encoded.String()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := deflate(tt.row)
			file := newObjectStreamFile(fmt.Sprintf("<<%s/Length %d>>\nstream\n%s\nendstream", tt.filters, len(data), data),
				"<<>>", "/FlateDecode", "/ASCII85Decode", "<</Predictor 14 0 R/Columns 15 0 R>>", "12", strconv.Itoa(len(tt.row)))
			source := &recordingSource{Reader: bytes.NewReader(file.data)}
			r, err := NewReader(source, int64(len(file.data)))
			if err != nil {
				t.Fatal(err)
			}
			stream, err := loadObject(r, 2)
			if err != nil {
				t.Fatal(err)
			}
			source.offsets = nil
			decoded := stream.Reader()
			start := int64(bytes.Index(file.data, []byte(data)))
			first := slices.Index(source.offsets, start)
			if first < 1 {
				t.Fatalf("reads at %v, want loaded objects and then the stream at %d", source.offsets, start)
			}
			for _, offset := range source.offsets[first:] {
				if offset < start || offset >= start+int64(len(data)) {
					t.Errorf("read at %d after the stream at %d was opened", offset, start)
				}
			}
			if got, err := io.ReadAll(decoded); err != nil || string(got) != text {
				t.Errorf("data = %q, error = %v, want %q", got, err, text)
			}
		})
	}
}

func TestStreamFilterLimit(t *testing.T) {
	const text = "stream data"
	filtered := func(count int) string {
		data := text
		for range count {
			var encoded bytes.Buffer
			w := ascii85.NewEncoder(&encoded)
			_, _ = io.WriteString(w, data)
			_ = w.Close()
			data = encoded.String() + "~>"
		}
		return fmt.Sprintf("<</Length %d/Filter[%s]>>\nstream\n%s\nendstream", len(data), strings.Repeat("/ASCII85Decode", count), data)
	}
	for _, limits := range []Limits{{}, {StreamFilters: 2}} {
		allowed := int(limits.clamped().StreamFilters)
		t.Run(fmt.Sprintf("limit %d", allowed), func(t *testing.T) {
			read := func(count int) (*Reader, string, error) {
				r, err := openWithLimits(newObjectStreamFile(filtered(count), "<<>>").data, limits)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(r.resolve(objptr{}, objptr{2, 0}).Reader())
				return r, string(data), err
			}
			r, data, err := read(allowed)
			if err != nil || data != text || r.LimitError() != nil {
				t.Fatalf("at the limit: data = %q, error = %v, LimitError() = %v", data, err, r.LimitError())
			}
			r, data, err = read(allowed + 1)
			if data != "" {
				t.Errorf("over the limit: data = %q, want none", data)
			}
			requireLimitError(t, r, err)
		})
	}
}

func TestLimitErrorStaysInForce(t *testing.T) {
	const object = "<</Key(value)>>"
	file := newObjectStreamFile("<</Length 5>>\nstream\nplain\nendstream", object)
	source := &recordingSource{Reader: bytes.NewReader(file.data)}
	r, err := NewReaderLimits(source, int64(len(file.data)), Limits{ObjectBytes: int64(len(object) - 1)})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := loadObject(r, 2)
	if err != nil {
		t.Fatal(err)
	}
	opened := r.newObjectBuffer(strings.NewReader("decoded data"))
	_, err = loadObject(r, firstLoaded)
	requireLimitError(t, r, err)
	first, reads := r.LimitError(), len(source.offsets)

	for _, id := range []uint32{firstLoaded, 1, 2} {
		if _, err := loadObject(r, id); !errors.Is(err, first) {
			t.Errorf("object %d: error = %v, want the first limit error", id, err)
		}
	}
	if _, err := io.ReadAll(stream.Reader()); !errors.Is(err, first) {
		t.Errorf("stream: error = %v, want the first limit error", err)
	}
	if data, err := io.ReadAll(opened.decoded); len(data) != 0 || !errors.Is(err, first) {
		t.Errorf("reader opened before the limit error: data = %q, error = %v, want only the first limit error", data, err)
	}
	if got := len(source.offsets); got != reads {
		t.Errorf("the source was read %d times after the limit error", got-reads)
	}
	if !errors.Is(r.LimitError(), first) {
		t.Errorf("LimitError() = %v, want the first limit error", r.LimitError())
	}
}

func TestLimitsCannotBeRaised(t *testing.T) {
	defaults := Limits{
		XrefStreamBytes:   8 << 20,
		XrefEntries:       1 << 20,
		ObjectStreamBytes: 8 << 20,
		ObjectBytes:       8 << 20,
		StreamFilters:     8,
	}
	higher := Limits{
		XrefStreamBytes:   defaults.XrefStreamBytes + 1,
		XrefEntries:       defaults.XrefEntries + 1,
		ObjectStreamBytes: defaults.ObjectStreamBytes + 1,
		ObjectBytes:       defaults.ObjectBytes + 1,
		StreamFilters:     defaults.StreamFilters + 1,
	}
	for name, limits := range map[string]Limits{
		"zero":     {},
		"negative": {-1, -1, -1, -1, -1},
		"higher":   higher,
	} {
		if got := limits.clamped(); got != defaults {
			t.Errorf("%s: limits in force = %+v, want the defaults", name, got)
		}
	}
	file := newObjectStreamFile(emptyPlainStream, "<<>>")
	r, err := openWithLimits(file.data, higher)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.limits(); got != defaults {
		t.Errorf("limits of the reader = %+v, want the defaults", got)
	}
	lower := Limits{1, 2, 3, 4, 5}
	if got := lower.clamped(); got != lower {
		t.Errorf("limits in force = %+v, want %+v", got, lower)
	}
}

func TestDirectParamsKeepsOnlyWhatFiltersRead(t *testing.T) {
	header := dict{"Predictor": int64(12), "Columns": int64(4), "Colors": int64(3)}
	for _, data := range []any{header, stream{hdr: header}} {
		params := directParams(Value{data: data})
		got, ok := params.data.(dict)
		if !ok || len(got) != 2 {
			t.Fatalf("directParams(%T) = %v, want a dictionary with two keys", data, params.data)
		}
		if p, c := params.Key("Predictor").Int64(), params.Key("Columns").Int64(); p != 12 || c != 4 {
			t.Errorf("directParams(%T) gives predictor %d and columns %d, want 12 and 4", data, p, c)
		}
	}
	if params := directParams(Value{}); params.data != nil {
		t.Errorf("directParams of a missing value = %v, want none", params.data)
	}
}
