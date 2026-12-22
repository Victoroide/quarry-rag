package pdf

import (
	"errors"
	"fmt"
	"io"
	"sync/atomic"
)

// ErrLimitExceeded is the error that every structure limit wraps.
var ErrLimitExceeded = errors.New("PDF structure limit exceeded")

// MaxStreamFilters is the default number of filters allowed on one stream.
const MaxStreamFilters = 8

const (
	maxXrefStreamBytes   = 8 << 20
	maxObjectStreamBytes = 8 << 20
	maxObjectBytes       = 8 << 20
)

// Limits holds what a Reader may decode on its own while it opens a file and
// resolves objects. A limit can be lower than its default, never higher: a
// field that is zero, negative or above the default selects the default.
type Limits struct {
	XrefStreamBytes   int64 // decoded bytes of all cross-reference streams of a file
	XrefEntries       int64 // cross-reference entries stored for a file
	ObjectStreamBytes int64 // decoded bytes of an object stream up to the end of the loaded object
	ObjectBytes       int64 // bytes of all objects loaded from object streams, repeated loads included
	StreamFilters     int64 // filters on one stream
}

func (l Limits) clamped() Limits {
	clamp := func(value, highest int64) int64 {
		if value <= 0 {
			return highest
		}
		return min(value, highest)
	}
	return Limits{
		XrefStreamBytes:   clamp(l.XrefStreamBytes, maxXrefStreamBytes),
		XrefEntries:       clamp(l.XrefEntries, maxXrefEntries),
		ObjectStreamBytes: clamp(l.ObjectStreamBytes, maxObjectStreamBytes),
		ObjectBytes:       clamp(l.ObjectBytes, maxObjectBytes),
		StreamFilters:     clamp(l.StreamFilters, MaxStreamFilters),
	}
}

// limitState is the part of a Reader that applies the limits. Its zero value
// applies the defaults. Objects can be resolved concurrently, so what they
// change is atomic. Cross-reference streams are read only while opening.
type limitState struct {
	requested   Limits
	xrefBytes   int64
	objectBytes atomic.Int64
	exceeded    atomic.Pointer[error] // first limit error
}

// NewReaderLimits opens a file for reading, as NewReader does, with limits
// that can be lower than the defaults.
func NewReaderLimits(f io.ReaderAt, size int64, limits Limits) (*Reader, error) {
	return openReader(f, size, nil, limits)
}

// openReader returns the limit error itself when a limit stops the opening,
// because the parser reduces the errors it meets to text.
func openReader(f io.ReaderAt, size int64, pw func() string, limits Limits) (*Reader, error) {
	r := &Reader{f: f, end: size, limitState: limitState{requested: limits}}
	opened, err := r.open(pw)
	if limitErr := r.LimitError(); limitErr != nil {
		return nil, limitErr
	}
	return opened, err
}

// LimitError returns the first limit error of the file, or nil. The parser
// recovers from some failed reads, so a caller must check it before it uses
// what it read. After a limit error the Reader resolves and decodes nothing.
func (r *Reader) LimitError() error {
	if r == nil {
		return nil
	}
	if err := r.exceeded.Load(); err != nil {
		return *err
	}
	return nil
}

// limits returns the limits in force. A nil Reader has the defaults.
func (r *Reader) limits() Limits {
	if r == nil {
		return Limits{}.clamped()
	}
	return r.requested.clamped()
}

// exceed remembers the first limit error and returns it.
func (r *Reader) exceed(limit int64, what string) error {
	err := fmt.Errorf("%w: more than %d %s", ErrLimitExceeded, limit, what)
	if r == nil {
		return err
	}
	r.exceeded.CompareAndSwap(nil, &err)
	return r.LimitError()
}

// requireWithinLimits panics with the remembered limit error, as the parser
// does with every other error it meets while it resolves an object.
func (r *Reader) requireWithinLimits() {
	if err := r.LimitError(); err != nil {
		panic(err)
	}
}

func (r *Reader) checkFilters(count int) error {
	if limit := r.limits().StreamFilters; int64(count) > limit {
		return r.exceed(limit, "filters on a stream")
	}
	return nil
}

// resolveFilters returns the names and parameters of the filters of a stream.
// It resolves them before the first decoder exists, so that Value.Reader loads
// no object while it holds a decoder.
func resolveFilters(filter, param Value) ([]string, []Value) {
	names, params := make([]string, filter.Len()), make([]Value, filter.Len())
	for i := range names {
		names[i], params[i] = filter.Index(i).Name(), directParams(param.Index(i))
	}
	return names, params
}

// directParams returns the filter parameters that applyFilter reads, already
// resolved. It leaves out all other keys. Value.Key also reads the dictionary
// of a stream.
func directParams(param Value) Value {
	var header dict
	switch data := param.data.(type) {
	case dict:
		header = data
	case stream:
		header = data.hdr
	default:
		return param
	}
	direct := make(dict, 2)
	for _, key := range []name{"Predictor", "Columns"} {
		if _, found := header[key]; found {
			direct[key] = param.Key(string(key)).data
		}
	}
	param.data = direct
	return param
}

// newXrefTable returns a table whose entries count toward the limit of r.
func (r *Reader) newXrefTable(size int64) *xrefTable {
	table := newXrefTable(size)
	table.owner = r
	return table
}

// checkEntries reports whether the table can store one more entry.
func (t *xrefTable) checkEntries() error {
	if limit := t.owner.limits().XrefEntries; int64(t.n) >= limit {
		return t.owner.exceed(limit, "cross-reference entries")
	}
	return nil
}

// limitedReader returns the limit error, never io.EOF, when the source goes on
// past the limit, so that a cut stream is not taken for a complete one. A
// source that ends exactly at the limit is read to its end.
type limitedReader struct {
	reader *Reader
	source io.Reader
	used   *int64
	limit  int64
	fail   func() error
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if err := l.reader.LimitError(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	left := l.limit - *l.used
	if left <= 0 {
		var next [1]byte
		if _, err := io.ReadFull(l.source, next[:]); err != nil {
			return 0, err
		}
		return 0, l.fail()
	}
	n, err := l.source.Read(p[:min(int64(len(p)), left)])
	*l.used += int64(n)
	return n, err
}

// limitXrefStream limits a decoded cross-reference stream. All streams of the
// file share one count.
func (r *Reader) limitXrefStream(decoded io.Reader) io.Reader {
	limit := r.limits().XrefStreamBytes
	return &limitedReader{
		reader: r,
		source: decoded,
		used:   &r.xrefBytes,
		limit:  limit,
		fail:   func() error { return r.exceed(limit, "decoded bytes of cross-reference streams") },
	}
}

// objectBuffer reads an object stream to load one object from it.
type objectBuffer struct {
	*buffer
	decoded *limitedReader
}

func (r *Reader) newObjectBuffer(decoded io.Reader) objectBuffer {
	limit := r.limits().ObjectStreamBytes
	limited := &limitedReader{
		reader: r,
		source: decoded,
		used:   new(int64),
		limit:  limit,
		fail:   func() error { return r.exceed(limit, "decoded bytes of an object stream") },
	}
	return objectBuffer{newBuffer(limited, 0), limited}
}

// load reads the object at the current position. Its bytes, and the tokens that
// the parser reads to find its end, count toward the total of the file even if
// the object cannot be parsed.
func (b objectBuffer) load() object {
	r, start := b.decoded.reader, b.readOffset()
	total := r.limits().ObjectBytes
	fail := func() error { return r.exceed(total, "bytes of objects from object streams") }

	// Stop decoding once the object cannot fit in what is left of the total. One
	// more byte shows the parser where the last token of the object ends.
	left := max(total-r.objectBytes.Load(), 0)
	if end := *b.decoded.used + left + 1; end < b.decoded.limit {
		b.decoded.limit, b.decoded.fail = end, fail
	}
	defer func() {
		if r.objectBytes.Add(b.readOffset()-start) > total {
			panic(fail())
		}
	}()
	return b.readObject()
}
