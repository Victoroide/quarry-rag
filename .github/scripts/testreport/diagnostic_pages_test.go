package main

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func newProbedDiagnosticStore(t *testing.T, limit uint64) (*diagnosticStore, *spoolProbe, *int) {
	t.Helper()
	dir := t.TempDir()
	var creates int
	probe := &spoolProbe{}
	s := newDiagnosticStore(func() (spoolFile, func() error, error) {
		creates++
		f, err := os.CreateTemp(dir, "spool-*")
		if err != nil {
			return nil, nil, err
		}
		probe.spoolFile = f
		return probe, func() error { return os.Remove(f.Name()) }, nil
	})
	s.limit = limit
	t.Cleanup(s.close)
	return s, probe, &creates
}

func TestDiagnosticPageAccounting(t *testing.T) {
	s, probe, creates := newProbedDiagnosticStore(t, 3*spoolPageSize)
	var first, next diagnosticRef
	s.append(&first, "")
	if *creates != 0 || first.id != 0 {
		t.Fatal("empty output allocated storage")
	}
	prefix := strings.Repeat("a", spoolPageSize-spoolHeaderSize-10)
	s.append(&first, prefix)
	s.append(&next, "other")
	s.append(&first, strings.Repeat("b", spoolPageSize-spoolHeaderSize+10))
	if !reflect.DeepEqual(first.pages, []uint32{0, 2}) || probe.highWater != 3*spoolPageSize {
		t.Fatalf("exact cap: pages %v, high water %d, failure %q", first.pages, probe.highWater, s.failure)
	}
	verifyPageOutput(t, s, &first, prefix+strings.Repeat("b", spoolPageSize-spoolHeaderSize+10))
	nextID := next.id
	s.discard(&next)
	s.discard(&next)
	s.append(&next, "recycled")
	if next.id <= nextID || !reflect.DeepEqual(next.pages, []uint32{1}) {
		t.Fatalf("recycled ref: id %d, pages %v", next.id, next.pages)
	}
	before := probe.writes
	s.append(&first, "over budget")
	if s.failure != "write quota exceeded" || probe.writes != before || len(first.pages) != 2 {
		t.Fatalf("quota overflow: writes %d (was %d), pages %v, failure %q", probe.writes, before, first.pages, s.failure)
	}
	s.discard(&next)
	s.append(&next, "ring only")
	verifyPageOutput(t, s, &next, "ring only")
	if probe.writes != before || *creates != 1 {
		t.Fatal("discard restarted the disk writer")
	}
}

func TestDiagnosticPageRejectsInvalidRanges(t *testing.T) {
	for _, offset := range []uint64{0, math.MaxUint64, spoolPageSize} {
		t.Run(fmt.Sprint(offset), func(t *testing.T) {
			s, probe, _ := newProbedDiagnosticStore(t, spoolPageSize)
			var ref diagnosticRef
			s.append(&ref, "x")
			writes, reads := probe.writes, probe.reads
			if s.readAt(&ref, make([]byte, 2), offset) == nil || s.writeAt(ref.spoolPages, []byte("zz"), offset) {
				t.Fatal("invalid range accepted")
			}
			if probe.writes != writes || probe.reads != reads {
				t.Fatal("invalid range reached the spool file")
			}
		})
	}
	s, _, creates := newProbedDiagnosticStore(t, spoolPageSize-1)
	var ref diagnosticRef
	s.append(&ref, "x")
	if *creates != 0 || s.failure != "write quota exceeded" {
		t.Fatal("zero-page quota opened the spool")
	}
}

func TestDiagnosticPagePhysicalCap(t *testing.T) {
	s, probe, _ := newProbedDiagnosticStore(t, spoolLimit)
	pages, ok := s.reservePages(spoolPages{}, spoolLimit)
	if !ok || pages.end != spoolLimit+1 || s.nextPage != spoolLimit/spoolPageSize {
		t.Fatalf("exact extent reservation: accepted = %t, end = %d, pages = %d", ok, pages.end, s.nextPage)
	}
	if !s.open() || !s.writeAt(pages, []byte("x"), spoolLimit) || probe.highWater != spoolLimit {
		t.Fatalf("write at exact cap: failure %q, high water %d", s.failure, probe.highWater)
	}
	if _, ok := s.reservePages(pages, 1); ok || s.writeAt(pages, []byte("x"), spoolLimit+1) || probe.writes != 1 {
		t.Fatal("accepted writes beyond the real cap")
	}
}

func TestDiagnosticPageCoalescesContiguousIO(t *testing.T) {
	s, probe, _ := newProbedDiagnosticStore(t, spoolLimit)
	var ref diagnosticRef
	payload := volumeChunkText("contiguous")
	for range 3 {
		probe.writes, probe.reads = 0, 0
		s.append(&ref, payload)
		verifyPageOutput(t, s, &ref, payload)
		if probe.writes != 2 || probe.reads != 2 {
			t.Fatalf("contiguous fragment: %d writes, %d reads", probe.writes, probe.reads)
		}
		s.discard(&ref)
	}
}

// pageSlice returns length distinct pages starting at base inside an array of
// the given capacity.
func pageSlice(base uint32, length, capacity int) []uint32 {
	pages := make([]uint32, length, capacity)
	for i := range pages {
		pages[i] = base + uint32(i)
	}
	return pages
}

// discardChain discards a ref that owns pages, the way the reporter releases a
// finished diagnostic.
func discardChain(s *diagnosticStore, pages []uint32) {
	ref := diagnosticRef{spoolPages: spoolPages{pages: pages}}
	s.discard(&ref)
}

func TestReleaseChainMatchesCopiedRelease(t *testing.T) {
	const (
		viaFree  = "free list array"
		viaChain = "chain array"
		viaCopy  = "new array"
	)
	for _, tc := range []struct {
		name                           string
		free, freeCap, chain, chainCap int
		array                          string
	}{
		{"empty chain", 3, 3, 0, 0, viaFree},
		{"empty chain and empty free list", 0, 0, 0, 0, viaFree},
		{"empty free list exact cap", 0, 0, 5, 5, viaChain},
		{"free below chain length", 3, 3, 5, 8, viaChain},
		{"free equals chain length", 4, 4, 4, 8, viaChain},
		{"free above chain length", 7, 7, 3, 10, viaChain},
		{"chain one short", 3, 3, 5, 7, viaCopy},
		{"free list has room", 3, 8, 2, 8, viaFree},
		{"free list exactly fits", 3, 5, 2, 9, viaFree},
		{"single page", 0, 0, 1, 1, viaChain},
		{"single page behind free entries", 2, 2, 1, 3, viaChain},
		{"empty free list chain with spare", 0, 0, 6, 11, viaChain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			free := pageSlice(1000, tc.free, tc.freeCap)
			chain := pageSlice(0, tc.chain, tc.chainCap)
			wantFree, wantChain := slices.Clone(free), slices.Clone(chain)
			want := referenceRelease(wantFree, wantChain)

			s := &diagnosticStore{}
			s.freePages = free
			discardChain(s, chain)

			if !slices.Equal(s.freePages, want) {
				t.Fatalf("free pages = %v, want %v", s.freePages, want)
			}
			if len(want) == 0 {
				return
			}
			got := &s.freePages[0]
			switch tc.array {
			case viaFree:
				if len(free) == 0 || got != &free[0] {
					t.Fatalf("free pages are not backed by the free list array")
				}
			case viaChain:
				if got != &chain[0] {
					t.Fatalf("free pages are not backed by the chain array")
				}
			case viaCopy:
				if got == &chain[0] || len(free) != 0 && got == &free[0] {
					t.Fatalf("free pages reuse an array, want a new one")
				}
			}
			if tc.array != viaChain && !slices.Equal(chain, wantChain) {
				t.Fatalf("chain changed to %v, want %v", chain, wantChain)
			}
		})
	}
}

func TestReleaseChainAllocatesNothingWhenChainHasRoom(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		free, freeCap, chain, chainCap int
		want                           float64
	}{
		{"128 MiB stream", 320, 320, 262336, 266240, 0},
		{"16 MiB stream", 64, 64, 32792, 33280, 0},
		{"empty free list", 0, 0, 32792, 32792, 0},
		{"no room in the chain", 3, 3, 5, 5, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// AllocsPerRun calls the function once to warm up and once to
			// measure, and each call consumes the chain it releases.
			stores := make([]*diagnosticStore, 2)
			chains := make([][]uint32, len(stores))
			for i := range stores {
				stores[i] = &diagnosticStore{}
				stores[i].freePages = pageSlice(1000000, tc.free, tc.freeCap)
				chains[i] = pageSlice(0, tc.chain, tc.chainCap)
			}
			var call int
			got := testing.AllocsPerRun(1, func() {
				discardChain(stores[call], chains[call])
				call++
			})
			if got != tc.want {
				t.Fatalf("allocations = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDiscardedChainPagesReturnInOrder(t *testing.T) {
	s, probe, _ := newProbedDiagnosticStore(t, spoolLimit)
	const fragment = spoolPageSize - spoolHeaderSize
	var first, held, next diagnosticRef
	for range 4 {
		s.append(&first, strings.Repeat("a", fragment))
	}
	s.append(&held, "held")
	if !reflect.DeepEqual(first.pages, []uint32{0, 1, 2, 3}) || !reflect.DeepEqual(held.pages, []uint32{4}) {
		t.Fatalf("setup pages: first %v, held %v", first.pages, held.pages)
	}
	s.discard(&first)
	if !reflect.DeepEqual(s.freePages, []uint32{3, 2, 1, 0}) {
		t.Fatalf("free pages after discard = %v", s.freePages)
	}
	payload := strings.Repeat("b", 4*spoolPageSize-spoolHeaderSize)
	probe.writes, probe.reads = 0, 0
	s.append(&next, payload)
	if !reflect.DeepEqual(next.pages, []uint32{0, 1, 2, 3}) {
		t.Fatalf("reused pages = %v, want the discarded pages in forward order", next.pages)
	}
	if probe.writes != 2 {
		t.Fatalf("%d writes, want a header write and one contiguous payload write", probe.writes)
	}
	verifyPageOutput(t, s, &next, payload)
	verifyPageOutput(t, s, &held, "held")
	assertPageOwners(t, s, []diagnosticRef{next, held})
}

func TestFailedWriteReleasesOnlyNewPages(t *testing.T) {
	s, probe, _ := newProbedDiagnosticStore(t, 8*spoolPageSize)
	const fragment = spoolPageSize - spoolHeaderSize
	var ref diagnosticRef
	for range 3 {
		s.append(&ref, strings.Repeat("a", fragment))
	}
	// Growing one page at a time leaves a spare slot after the live prefix, so
	// the next reservation extends the same array.
	if len(ref.pages) != 3 || cap(ref.pages) <= len(ref.pages) {
		t.Fatalf("setup: %d pages with capacity %d, want spare capacity", len(ref.pages), cap(ref.pages))
	}
	prefix := slices.Clone(ref.pages)
	spare := &ref.pages[:len(ref.pages)+1][len(ref.pages)]
	probe.write = failWriteAt(int64(ref.pages[len(ref.pages)-1]+1)*spoolPageSize, 0)
	s.append(&ref, strings.Repeat("b", fragment))
	if s.failure != "write failed" {
		t.Fatalf("failure = %q, want a failed write", s.failure)
	}
	if !slices.Equal(ref.pages, prefix) {
		t.Fatalf("pages after failed append = %v, want %v", ref.pages, prefix)
	}
	if !reflect.DeepEqual(s.freePages, []uint32{3}) {
		t.Fatalf("free pages = %v, want only the new page", s.freePages)
	}
	if &s.freePages[0] == spare {
		t.Fatal("free list adopted the live chain's spare capacity")
	}
}

func FuzzDiagnosticPageAllocator(f *testing.F) {
	f.Add([]byte{0, 252, 1, 16, 0, 21, 5, 0, 2, 220, 3, 255})
	f.Add([]byte{4, 0, 4, 0, 0, 0, 3, 250, 7, 0, 3, 250})
	// Discards a three-page chain with spare capacity while another released
	// chain already holds a free entry.
	f.Add([]byte{0, 20, 1, 20, 0, 160, 0, 160, 5, 0, 4, 0, 2, 150})
	f.Fuzz(func(t *testing.T, ops []byte) {
		const limit = 8 * spoolPageSize
		s, probe, creates := newProbedDiagnosticStore(t, limit)
		var refs [4]diagnosticRef
		var model [4]string
		var logical [4]int
		var free []uint32
		for i := 0; i+1 < min(len(ops), 256); i += 2 {
			chain := int(ops[i] % byte(len(refs)))
			ref := &refs[chain]
			before := len(ref.pages)
			if ops[i]&4 != 0 {
				free = referenceRelease(free, slices.Clone(ref.pages))
				s.discard(ref)
				model[chain] = ""
				logical[chain] = 0
			} else {
				length := int(ops[i+1]) * 3
				part := strings.Repeat(string(rune('a'+chain)), length)
				s.append(ref, part)
				model[chain] += part
				if part != "" {
					logical[chain] += spoolHeaderSize + length
				}
				free = free[:len(free)-min(len(ref.pages)-before, len(free))]
			}
			if !slices.Equal(s.freePages, free) {
				t.Fatalf("free pages = %v, want %v", s.freePages, free)
			}
			var allocated int
			for _, size := range logical {
				allocated += (size + spoolPageSize - 1) / spoolPageSize
			}
			if (allocated > limit/spoolPageSize) != (s.failure != "") {
				t.Fatalf("model needs %d pages, allocator reported %q", allocated, s.failure)
			}
			if s.failure != "" {
				if s.failure != "write quota exceeded" || probe.highWater > limit {
					t.Fatalf("unexpected allocator failure %q or extent %d", s.failure, probe.highWater)
				}
				verifyPageOutput(t, s, ref, model[chain])
				break
			}
			assertPageOwners(t, s, refs[:])
			for j := range refs {
				verifyPageOutput(t, s, &refs[j], model[j])
			}
		}
		if *creates > 1 || probe.highWater > limit {
			t.Fatalf("creates %d, extent %d", *creates, probe.highWater)
		}
	})
}

func TestDiagnosticPageOrdinalOverflow(t *testing.T) {
	s, probe, creates := newProbedDiagnosticStore(t, spoolPageSize)
	s.ordinal = math.MaxUint64 - 1
	var ref diagnosticRef
	s.append(&ref, "last disk ordinal\n")
	writes := probe.writes
	s.append(&ref, "first fallback fragment\n")
	verifyPageOutput(t, s, &ref, "last disk ordinal\nfirst fallback fragment\n")
	if s.ordinal != math.MaxUint64 || s.failure != "write record limit exceeded" || probe.writes != writes || *creates != 1 {
		t.Fatalf("ordinal overflow: ordinal %d, writes %d, failure %q", s.ordinal, probe.writes, s.failure)
	}
}

func assertPageOwners(t *testing.T, s *diagnosticStore, refs []diagnosticRef) {
	t.Helper()
	owned := make(map[uint32]bool)
	for _, ref := range refs {
		for _, page := range ref.pages {
			if owned[page] || page >= s.nextPage {
				t.Fatalf("duplicate or invalid live page %d", page)
			}
			owned[page] = true
		}
	}
	for _, page := range s.freePages {
		if owned[page] || page >= s.nextPage {
			t.Fatalf("duplicate or invalid free page %d", page)
		}
		owned[page] = true
	}
	if len(owned) != int(s.nextPage) {
		t.Fatalf("%d accounted pages, %d reserved", len(owned), s.nextPage)
	}
}

func verifyPageOutput(t *testing.T, s *diagnosticStore, ref *diagnosticRef, want string) {
	t.Helper()
	var got bytes.Buffer
	s.replay(&diagnosticWriter{Writer: &got}, ref, &diagnosticCursor{})
	if got.String() != want {
		t.Fatalf("replay: got %q, want %q", got.String(), want)
	}
}
