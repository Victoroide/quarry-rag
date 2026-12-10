package main

import (
	"bytes"
	"unicode/utf8"
)

// recentOutput walks one output chain backwards and records at most one
// selected suffix per backend. Ring indexes are one-based here.
type recentOutput struct {
	ordinal uint64
	ring    bool
	length  int
	text    string

	legacyNext, legacyStart, legacySkip int
	ringChunk, ringNext, ringStart      uint32
	ringSkip                            int

	diskOffset                uint64
	diskNext                  uint64
	diskIndex                 uint64
	diskHeader                spoolHeader
	diskRemaining             uint64
	diskStart                 uint64
	diskFirstHeader           spoolHeader
	diskFirstIndex, diskCount uint64
	diskBytes                 int
	diskSkip                  int
}

func (t *recentOutput) init(s *diagnosticStore, out *diagnosticOutput) {
	if s == nil {
		t.legacyNext, t.legacyStart = len(out.legacy), len(out.legacy)
	} else {
		if s.fallback != nil && out.ref.id != 0 {
			t.ringNext = s.fallback.chains[out.ref.id].last
		}
		t.diskOffset = out.ref.last
		t.diskIndex = out.ref.committedFragments
		t.diskRemaining = out.ref.committedBytes
	}
	t.older(s, out)
}

func (t *recentOutput) dropDisk() {
	t.diskOffset = 0
}

func (t *recentOutput) older(s *diagnosticStore, out *diagnosticOutput) {
	t.ordinal, t.ring = 0, false
	if s == nil {
		if t.legacyNext != 0 {
			t.legacyNext--
			fragment := out.legacy[t.legacyNext]
			t.text, t.length, t.ordinal = fragment.text, len(fragment.text), fragment.ordinal
		}
		return
	}
	if t.ringNext != 0 {
		chunk := s.fallback.chunk(t.ringNext)
		t.ringChunk, t.ringNext = t.ringNext, chunk.chainPrev
		t.ordinal, t.length, t.ring = chunk.seq, int(chunk.length), true
		return
	}
	if t.diskOffset == 0 {
		return
	}
	t.diskIndex--
	h, err := s.header(&out.ref, t.diskOffset, t.diskIndex)
	if err != nil || s.reciprocal(h.next == t.diskNext && (t.diskNext == 0 || h.ordinal < t.diskHeader.ordinal)) != nil {
		t.dropDisk()
		return
	}
	if uint64(h.length) > t.diskRemaining || (uint64(h.length) == t.diskRemaining) != (t.diskIndex == 0) {
		s.fail("read invalid length")
		t.dropDisk()
		return
	}
	t.diskRemaining -= uint64(h.length)
	t.diskHeader, t.diskNext = h, t.diskOffset
	t.diskOffset = h.prev
	t.ordinal, t.length = h.ordinal, int(h.length)
}

func (t *recentOutput) endsLine(s *diagnosticStore, ref *diagnosticRef) bool {
	if t.ring {
		return s.fallback.chunk(t.ringChunk).data[t.length-1] == '\n'
	}
	var suffix [1]byte
	err := s.readAt(ref, suffix[:], t.diskNext+spoolHeaderSize+uint64(t.diskHeader.length)-1)
	return err == nil && suffix[0] == '\n'
}

func (t *recentOutput) start(s *diagnosticStore, ref *diagnosticRef, available int) (int, bool) {
	start := max(0, t.length-available)
	if start == 0 || start == t.length {
		return start, true
	}
	if s == nil {
		for start < t.length && !utf8.RuneStart(t.text[start]) {
			start++
		}
		return start, true
	}
	if t.ring {
		return runeBoundary(s.fallback.chunk(t.ringChunk).data[:t.length], start), true
	}
	var prefix [utf8.UTFMax]byte
	data := prefix[:min(len(prefix), t.length-start)]
	if s.readAt(ref, data, t.diskNext+spoolHeaderSize+uint64(start)) != nil {
		return 0, false
	}
	return start + runeBoundary(data, 0), true
}

func (t *recentOutput) keep(skip int) {
	switch {
	case t.text != "":
		t.legacyStart, t.legacySkip = t.legacyNext, skip
	case t.ring:
		t.ringStart, t.ringSkip = t.ringChunk, skip
	default:
		t.diskStart, t.diskFirstHeader = t.diskNext, t.diskHeader
		t.diskFirstIndex, t.diskSkip = t.diskIndex, skip
		t.diskCount++
		t.diskBytes += t.length - skip
	}
}

func (t *recentOutput) copyTo(w *bytes.Buffer, s *diagnosticStore, out *diagnosticOutput) {
	if s == nil {
		for _, fragment := range out.legacy[t.legacyStart:] {
			_, _ = w.WriteString(fragment.text[t.legacySkip:])
			t.legacySkip = 0
		}
		return
	}

	offset, header, skip := t.diskStart, t.diskFirstHeader, t.diskSkip
	remaining := t.diskBytes
	for i := uint64(0); i < t.diskCount; i++ {
		length := int(header.length) - skip
		if length > remaining || (length == remaining) != (i+1 == t.diskCount) {
			s.fail("read invalid length")
			break
		}
		remaining -= length
		if _, err := s.copyPayload(w, &out.ref, offset, skip, int(header.length)); err != nil {
			break
		}
		if i+1 < t.diskCount {
			next, err := s.header(&out.ref, header.next, t.diskFirstIndex+i+1)
			if err != nil || s.reciprocal(next.prev == offset && next.ordinal > header.ordinal) != nil {
				break
			}
			offset, header, skip = header.next, next, 0
		}
	}
	for index := t.ringStart; index != 0; {
		chunk := s.fallback.chunk(index)
		_, _ = w.Write(chunk.data[t.ringSkip:chunk.length])
		t.ringSkip = 0
		index = chunk.chainNext
	}
}
