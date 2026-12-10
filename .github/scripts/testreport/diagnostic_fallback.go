package main

import (
	"math"
	"unicode/utf8"
)

const (
	fallbackChunks     = 1024
	fallbackChunkBytes = spoolPageSize // one chunk holds the same payload as one spool page
)

// fallbackChunk indexes are one-based so zero ends a list.
type fallbackChunk struct {
	data                 [fallbackChunkBytes]byte
	id, position, seq    uint64
	length               uint16
	older, newer         uint32 // global order by seq
	chainPrev, chainNext uint32 // the owning chain in byte order
}

type fallbackChain struct{ first, last uint32 }

type fallbackArena struct {
	chunks         [fallbackChunks]fallbackChunk
	oldest, newest uint32
	free           []uint32 // stack, filled on allocation of the arena
	chains         map[uint64]fallbackChain
	seq            uint64
}

func newFallbackArena() *fallbackArena {
	a := &fallbackArena{
		free:   make([]uint32, fallbackChunks),
		chains: make(map[uint64]fallbackChain),
	}
	for i := range fallbackChunks {
		a.free[i] = uint32(fallbackChunks - i)
	}
	return a
}

func (a *fallbackArena) chunk(index uint32) *fallbackChunk {
	return &a.chunks[index-1]
}

func (a *fallbackArena) unlinkGlobal(index uint32) {
	c := a.chunk(index)
	if c.older != 0 {
		a.chunk(c.older).newer = c.newer
	} else {
		a.oldest = c.newer
	}
	if c.newer != 0 {
		a.chunk(c.newer).older = c.older
	} else {
		a.newest = c.older
	}
	c.older, c.newer = 0, 0
}

func (a *fallbackArena) appendGlobal(index uint32) {
	c := a.chunk(index)
	c.older, c.newer = a.newest, 0
	if a.newest != 0 {
		a.chunk(a.newest).newer = index
	} else {
		a.oldest = index
	}
	a.newest = index
}

func (a *fallbackArena) touchGlobal(index uint32) {
	a.seq = saturatingAdd(a.seq, 1)
	a.chunk(index).seq = a.seq
	if a.newest == index {
		return
	}
	a.unlinkGlobal(index)
	a.appendGlobal(index)
}

func (a *fallbackArena) appendToChain(id uint64, index uint32) {
	chain := a.chains[id]
	c := a.chunk(index)
	c.chainPrev, c.chainNext = chain.last, 0
	if chain.last != 0 {
		a.chunk(chain.last).chainNext = index
	} else {
		chain.first = index
	}
	chain.last = index
	a.chains[id] = chain
}

func (a *fallbackArena) evictOldest() uint32 {
	index := a.oldest
	c := a.chunk(index)
	a.unlinkGlobal(index)
	chain := a.chains[c.id]
	if c.chainPrev != 0 {
		a.chunk(c.chainPrev).chainNext = c.chainNext
	} else {
		chain.first = c.chainNext
	}
	if c.chainNext != 0 {
		a.chunk(c.chainNext).chainPrev = c.chainPrev
	} else {
		chain.last = c.chainPrev
	}
	if chain.first == 0 {
		delete(a.chains, c.id)
	} else {
		a.chains[c.id] = chain
	}
	c.chainPrev, c.chainNext = 0, 0
	return index
}

func (a *fallbackArena) allocChunk() uint32 {
	if last := len(a.free) - 1; last >= 0 {
		index := a.free[last]
		a.free = a.free[:last]
		return index
	}
	return a.evictOldest()
}

func (a *fallbackArena) release(id uint64) {
	chain, ok := a.chains[id]
	if !ok {
		return
	}
	delete(a.chains, id)
	for index := chain.first; index != 0; {
		c := a.chunk(index)
		next := c.chainNext
		a.unlinkGlobal(index)
		c.id, c.position, c.seq, c.length = 0, 0, 0, 0
		c.chainPrev, c.chainNext = 0, 0
		a.free = append(a.free, index)
		index = next
	}
}

func splitFallbackPrefix(output string, limit int) uint16 {
	n := min(len(output), limit, fallbackChunkBytes)
	for n < len(output) && n > 0 && !utf8.RuneStart(output[n]) {
		n--
	}
	if n <= 0 || n > fallbackChunkBytes {
		return 0
	}
	return uint16(n)
}

func (s *diagnosticStore) appendFallback(id, position uint64, output string) {
	if output == "" {
		return
	}
	if s.fallback == nil {
		s.fallback = newFallbackArena()
	}
	a := s.fallback
	for output != "" {
		if lastIndex := a.chains[id].last; lastIndex != 0 {
			last := a.chunk(lastIndex)
			if last.length < fallbackChunkBytes &&
				uint64(last.length) <= math.MaxUint64-last.position &&
				last.position+uint64(last.length) == position {
				if n := splitFallbackPrefix(output, fallbackChunkBytes-int(last.length)); n > 0 {
					copy(last.data[last.length:], output[:n])
					last.length += n
					a.touchGlobal(lastIndex)
					position = saturatingAdd(position, uint64(n))
					output = output[n:]
					continue
				}
			}
		}
		n := splitFallbackPrefix(output, fallbackChunkBytes)
		if n == 0 {
			n = uint16(min(len(output), fallbackChunkBytes))
		}
		index := a.allocChunk()
		c := a.chunk(index)
		copy(c.data[:], output[:n])
		a.seq = saturatingAdd(a.seq, 1)
		c.id, c.position, c.seq, c.length = id, position, a.seq, n
		a.appendToChain(id, index)
		a.appendGlobal(index)
		position = saturatingAdd(position, uint64(n))
		output = output[n:]
	}
}
