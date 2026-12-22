package pdf

import (
	"encoding/binary"
	"math"
)

// Int returns v's int64 value as an int. A value that does not fit becomes the
// nearest int, which can only happen where int has 32 bits.
func (v Value) Int() int {
	x := v.Int64()
	if x > math.MaxInt {
		return math.MaxInt
	}
	if x < math.MinInt {
		return math.MinInt
	}
	return int(x)
}

// objectNumber returns tok as an object number and reports whether it is one.
func objectNumber(tok token) (uint32, bool) {
	x, ok := tok.(int64)
	if !ok || x < 0 || x > math.MaxUint32 {
		return 0, false
	}
	return uint32(x), true
}

// generationNumber returns tok as a generation number and reports whether it is
// one.
func generationNumber(tok token) (uint16, bool) {
	x, ok := tok.(int64)
	if !ok || x < 0 || x > math.MaxUint16 {
		return 0, false
	}
	return uint16(x), true
}

// keySuffix returns the low 3 bytes of the object number and the 2 bytes of the
// generation number, which are part of the key of an encrypted object.
func (ptr objptr) keySuffix() []byte {
	id := binary.LittleEndian.AppendUint32(nil, ptr.id)
	return binary.LittleEndian.AppendUint16(id[:3], ptr.gen)
}
