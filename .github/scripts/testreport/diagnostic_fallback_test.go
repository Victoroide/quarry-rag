package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func newFailingDiagnosticStore() *diagnosticStore {
	return newDiagnosticStore(func() (spoolFile, func() error, error) {
		return nil, nil, errTestSpool
	})
}

func assertFallbackInvariants(t testing.TB, a *fallbackArena) int {
	t.Helper()
	if a == nil {
		return 0
	}
	var seen [fallbackChunks + 1]bool
	for _, idx := range a.free {
		if idx == 0 || idx > fallbackChunks {
			t.Fatalf("free stack contains invalid chunk index %d", idx)
		}
		if seen[idx] {
			t.Fatalf("chunk %d appears twice on free stack", idx)
		}
		seen[idx] = true
	}

	var globalLive [fallbackChunks + 1]bool
	var liveCount int
	var prev uint32
	var prevSeq uint64
	if a.oldest == 0 && a.newest != 0 || a.oldest != 0 && a.newest == 0 {
		t.Fatalf("global endpoints inconsistent: oldest=%d newest=%d", a.oldest, a.newest)
	}
	for idx := a.oldest; idx != 0; {
		if idx > fallbackChunks {
			t.Fatalf("global list contains invalid chunk index %d", idx)
		}
		if seen[idx] {
			t.Fatalf("chunk %d is both free and live, or global list has a cycle", idx)
		}
		seen[idx] = true
		globalLive[idx] = true
		c := a.chunk(idx)
		if c.older != prev {
			t.Fatalf("chunk %d older=%d, want %d", idx, c.older, prev)
		}
		if c.length == 0 || c.length > fallbackChunkBytes {
			t.Fatalf("live chunk %d has invalid length %d", idx, c.length)
		}
		if c.seq == 0 {
			t.Fatalf("live chunk %d has zero seq", idx)
		}
		if prev != 0 && c.seq <= prevSeq {
			t.Fatalf("global seq not strictly increasing: chunk %d seq=%d after %d", idx, c.seq, prevSeq)
		}
		prev, prevSeq = idx, c.seq
		liveCount++
		idx = c.newer
	}
	if prev != a.newest {
		t.Fatalf("global walk ended at %d, want newest=%d", prev, a.newest)
	}
	if len(a.free)+liveCount != fallbackChunks {
		t.Fatalf("free(%d) + live(%d) != %d", len(a.free), liveCount, fallbackChunks)
	}

	if len(a.chains) > fallbackChunks {
		t.Fatalf("chains map has %d entries, exceeds %d", len(a.chains), fallbackChunks)
	}
	var chainLive [fallbackChunks + 1]bool
	var chainCount int
	for id, chain := range a.chains {
		if chain.first == 0 || chain.last == 0 {
			t.Fatalf("chain %d has empty endpoint: %+v", id, chain)
		}
		var cPrev uint32
		var cPrevSeq uint64
		for idx := chain.first; idx != 0; {
			if idx > fallbackChunks || !globalLive[idx] {
				t.Fatalf("chain %d references non-live chunk %d", id, idx)
			}
			if chainLive[idx] {
				t.Fatalf("chunk %d appears in multiple chains or cycle", idx)
			}
			chainLive[idx] = true
			c := a.chunk(idx)
			if c.id != id {
				t.Fatalf("chunk %d in chain %d has id %d", idx, id, c.id)
			}
			if c.chainPrev != cPrev {
				t.Fatalf("chunk %d chainPrev=%d, want %d", idx, c.chainPrev, cPrev)
			}
			if cPrev != 0 && c.seq <= cPrevSeq {
				t.Fatalf("chain %d seq not strictly increasing: %d after %d", id, c.seq, cPrevSeq)
			}
			cPrev, cPrevSeq = idx, c.seq
			chainCount++
			idx = c.chainNext
		}
		if cPrev != chain.last {
			t.Fatalf("chain %d ended at %d, want last=%d", id, cPrev, chain.last)
		}
	}
	if chainCount != liveCount {
		t.Fatalf("chain chunk count %d != global live count %d", chainCount, liveCount)
	}
	return liveCount
}

func chainChunkCount(a *fallbackArena, id uint64) int {
	if a == nil {
		return 0
	}
	count := 0
	for idx := a.chains[id].first; idx != 0; idx = a.chunk(idx).chainNext {
		count++
	}
	return count
}

func replayString(s *diagnosticStore, ref *diagnosticRef, cursor *diagnosticCursor) string {
	var out bytes.Buffer
	s.replay(&diagnosticWriter{Writer: &out}, ref, cursor)
	return out.String()
}

func TestDiagnosticFallbackReleasesDiscardedChains(t *testing.T) {
	s := newFailingDiagnosticStore()
	var held, transient diagnosticRef
	s.append(&held, "held failure\n")
	beforeLive := assertFallbackInvariants(t, s.fallback)
	if beforeLive != 1 {
		t.Fatalf("live chunks before cycles = %d, want 1", beforeLive)
	}

	for range 10_000 {
		s.append(&transient, "passing output\n")
		s.discard(&transient)
	}

	afterLive := assertFallbackInvariants(t, s.fallback)
	if afterLive != beforeLive {
		t.Fatalf("live chunks after cycles = %d, want %d", afterLive, beforeLive)
	}
	if len(s.fallback.chains) != 1 {
		t.Fatalf("len(chains) = %d, want 1", len(s.fallback.chains))
	}
	if got := replayString(s, &held, &diagnosticCursor{}); got != "held failure\n" {
		t.Fatalf("held replay = %q, want %q", got, "held failure\n")
	}
}

func TestDiagnosticFallbackPacksShortFragments(t *testing.T) {
	s := newFailingDiagnosticStore()
	var ref diagnosticRef
	var want strings.Builder
	for i := range 1_000 {
		frag := string([]byte{byte('a' + i%26), '\n'})
		s.append(&ref, frag)
		want.WriteString(frag)
	}

	live := assertFallbackInvariants(t, s.fallback)
	if live != 4 {
		t.Fatalf("live chunks = %d, want 4", live)
	}
	if got := replayString(s, &ref, &diagnosticCursor{}); got != want.String() {
		t.Fatalf("replayed %d bytes (match=%t), want %d bytes", len(got), got == want.String(), want.Len())
	}
}

func TestDiagnosticFallbackPacksInterleavedChains(t *testing.T) {
	s := newFailingDiagnosticStore()
	var a, b diagnosticRef
	var wantA, wantB strings.Builder
	for i := range 1_000 {
		if i%2 == 0 {
			frag := string([]byte{byte('a' + (i/2)%26), '\n'})
			s.append(&a, frag)
			wantA.WriteString(frag)
		} else {
			frag := string([]byte{byte('A' + (i/2)%26), '\n'})
			s.append(&b, frag)
			wantB.WriteString(frag)
		}
	}

	live := assertFallbackInvariants(t, s.fallback)
	if live != 4 {
		t.Fatalf("live chunks = %d, want 4", live)
	}
	if gotA, gotB := chainChunkCount(s.fallback, a.id), chainChunkCount(s.fallback, b.id); gotA != 2 || gotB != 2 {
		t.Fatalf("chain chunk counts = (%d, %d), want (2, 2)", gotA, gotB)
	}
	if got := replayString(s, &a, &diagnosticCursor{}); got != wantA.String() {
		t.Fatalf("chain A replay mismatch: got %d bytes, want %d bytes", len(got), wantA.Len())
	}
	if got := replayString(s, &b, &diagnosticCursor{}); got != wantB.String() {
		t.Fatalf("chain B replay mismatch: got %d bytes, want %d bytes", len(got), wantB.Len())
	}
}

func TestDiagnosticFallbackStartsChunkAfterGap(t *testing.T) {
	s := newFailingDiagnosticStore()
	var ref diagnosticRef
	s.append(&ref, "first\n")
	const gap = 94
	s.appendFallback(ref.id, ref.bytes+gap, "after\n")
	ref.bytes += gap + uint64(len("after\n"))

	assertFallbackInvariants(t, s.fallback)
	if count := chainChunkCount(s.fallback, ref.id); count != 2 {
		t.Fatalf("chunk count = %d, want 2", count)
	}
	want := fmt.Sprintf("first\n--- DIAGNOSTIC OUTPUT OMITTED: %d bytes\nafter\n", gap)
	if got := replayString(s, &ref, &diagnosticCursor{}); got != want {
		t.Fatalf("replay = %q, want %q", got, want)
	}
}

func TestDiagnosticFallbackSplitsAtRuneBoundaries(t *testing.T) {
	runes := []struct {
		name string
		r    string
	}{
		{"2-byte", "é"},
		{"3-byte", "界"},
		{"4-byte", "😀"},
	}
	offsets := []int{509, 510, 511}
	for _, rc := range runes {
		for _, offset := range offsets {
			for _, pack := range []bool{false, true} {
				mode := "alloc"
				if pack {
					mode = "pack"
				}
				name := fmt.Sprintf("%s/offset-%d/%s", rc.name, offset, mode)
				t.Run(name, func(t *testing.T) {
					s := newFailingDiagnosticStore()
					var ref diagnosticRef
					prefix := strings.Repeat("a", offset)
					suffix := rc.r + "tail\n"
					if pack {
						s.append(&ref, prefix)
						s.append(&ref, suffix)
					} else {
						s.append(&ref, prefix+suffix)
					}
					assertFallbackInvariants(t, s.fallback)
					for idx := s.fallback.chains[ref.id].first; idx != 0; idx = s.fallback.chunk(idx).chainNext {
						c := s.fallback.chunk(idx)
						if c.length > fallbackChunkBytes {
							t.Fatalf("chunk %d length = %d, exceeds %d", idx, c.length, fallbackChunkBytes)
						}
						if !utf8.Valid(c.data[:c.length]) {
							t.Fatalf("chunk %d payload is invalid UTF-8: %q", idx, c.data[:c.length])
						}
					}
					want := prefix + suffix
					if got := replayString(s, &ref, &diagnosticCursor{}); got != want {
						t.Fatalf("replay mismatch: got %d bytes, want %d bytes", len(got), len(want))
					}
				})
			}
		}
	}

	t.Run("invalid", func(t *testing.T) {
		s := newFailingDiagnosticStore()
		var ref diagnosticRef
		raw := strings.Repeat("\x80", fallbackChunkBytes*2+76)
		s.append(&ref, raw)
		assertFallbackInvariants(t, s.fallback)
		var lengths []uint16
		for idx := s.fallback.chains[ref.id].first; idx != 0; idx = s.fallback.chunk(idx).chainNext {
			lengths = append(lengths, s.fallback.chunk(idx).length)
		}
		if len(lengths) != 3 || lengths[0] != fallbackChunkBytes || lengths[1] != fallbackChunkBytes || lengths[2] != 76 {
			t.Fatalf("invalid UTF-8 chunk lengths = %v, want [512 512 76]", lengths)
		}
		if got := replayString(s, &ref, &diagnosticCursor{}); got != raw {
			t.Fatalf("invalid UTF-8 replay mismatch: got %d bytes, want %d bytes", len(got), len(raw))
		}
	})
}

func TestDiagnosticFallbackEvictsOldestWhenFull(t *testing.T) {
	s := newFailingDiagnosticStore()
	var a, b diagnosticRef
	var wantA, wantB strings.Builder

	const fragSize = 4096
	const fragCount = 75 // 75 * 4096 = 307,200 bytes = 300 KiB = 600 chunks
	for i := range fragCount {
		fragA := fmt.Sprintf("A%03d:", i) + strings.Repeat("a", fragSize-6) + "\n"
		s.append(&a, fragA)
		wantA.WriteString(fragA)
	}
	for i := range fragCount {
		fragB := fmt.Sprintf("B%03d:", i) + strings.Repeat("b", fragSize-6) + "\n"
		s.append(&b, fragB)
		wantB.WriteString(fragB)
	}

	live := assertFallbackInvariants(t, s.fallback)
	if live != fallbackChunks {
		t.Fatalf("live chunks = %d, want %d", live, fallbackChunks)
	}
	const evictedBytes = 176 * fallbackChunkBytes // 90,112 bytes
	const retainedA = 300*1024 - evictedBytes     // 217,088 bytes
	wantReplayA := fmt.Sprintf("--- DIAGNOSTIC OUTPUT OMITTED: %d bytes\n", evictedBytes) + wantA.String()[evictedBytes:]
	gotA := replayString(s, &a, &diagnosticCursor{})
	if len(wantA.String()[evictedBytes:]) != retainedA || gotA != wantReplayA {
		t.Fatalf("chain A replay length = %d (want %d), prefix = %q", len(gotA), len(wantReplayA), gotA[:min(len(gotA), 80)])
	}
	if gotB := replayString(s, &b, &diagnosticCursor{}); gotB != wantB.String() {
		t.Fatalf("chain B replay mismatch: got %d bytes, want %d bytes", len(gotB), wantB.Len())
	}
}

func TestDiagnosticFallbackOversizedFragment(t *testing.T) {
	s := newFailingDiagnosticStore()
	var ref diagnosticRef
	const total = 600_001
	var buf strings.Builder
	buf.Grow(total)
	for i := range total {
		buf.WriteByte(byte('a' + i%26))
	}
	input := buf.String()
	s.append(&ref, input)

	assertFallbackInvariants(t, s.fallback)
	if len(s.fallback.chains) != 1 {
		t.Fatalf("len(chains) = %d, want 1", len(s.fallback.chains))
	}
	got := replayString(s, &ref, &diagnosticCursor{})
	line, suffix, ok := strings.Cut(got, "\n")
	if !ok {
		t.Fatalf("missing omission marker in replay: %q", got[:min(len(got), 80)])
	}
	if len(suffix) > fallbackChunks*fallbackChunkBytes {
		t.Fatalf("retained suffix = %d bytes, exceeds %d", len(suffix), fallbackChunks*fallbackChunkBytes)
	}
	omitted := ref.bytes - uint64(len(suffix))
	wantLine := fmt.Sprintf("--- DIAGNOSTIC OUTPUT OMITTED: %d bytes", omitted)
	if line != wantLine {
		t.Fatalf("omission line = %q, want %q", line, wantLine)
	}
	if suffix != input[omitted:] {
		t.Fatalf("retained suffix does not match input tail")
	}
}

func TestDiagnosticFallbackEvictsWholeChain(t *testing.T) {
	s := newFailingDiagnosticStore()
	var doomed, filler diagnosticRef
	const payload = "doomed chain\n"
	s.append(&doomed, payload)
	doomedID := doomed.id

	s.append(&filler, strings.Repeat("x", fallbackChunks*fallbackChunkBytes))

	assertFallbackInvariants(t, s.fallback)
	if _, exists := s.fallback.chains[doomedID]; exists {
		t.Fatalf("evicted chain %d still present in chains map", doomedID)
	}
	want := fmt.Sprintf("--- DIAGNOSTIC OUTPUT OMITTED: %d bytes\n", len(payload))
	if got := replayString(s, &doomed, &diagnosticCursor{}); got != want {
		t.Fatalf("replay = %q, want %q", got, want)
	}
}

func TestDiagnosticFallbackDiscardEdgeCases(t *testing.T) {
	s := newFailingDiagnosticStore()
	var zero diagnosticRef
	s.discard(&zero) // before arena allocation
	if s.fallback != nil {
		t.Fatal("discard of zero ref allocated fallback arena")
	}

	var a, b diagnosticRef
	s.append(&a, "live\n")
	assertFallbackInvariants(t, s.fallback)

	// id 0 and unknown id directly on arena.
	s.discard(&zero)
	s.fallback.release(0)
	s.fallback.release(99_999)
	assertFallbackInvariants(t, s.fallback)

	// Discard twice (second call has id == 0, plus direct release of old id).
	oldID := a.id
	s.discard(&a)
	assertFallbackInvariants(t, s.fallback)
	s.discard(&a)
	s.fallback.release(oldID)
	assertFallbackInvariants(t, s.fallback)

	// Discard after partial eviction.
	s.append(&a, strings.Repeat("a", 300*1024))
	s.append(&b, strings.Repeat("b", 300*1024))
	assertFallbackInvariants(t, s.fallback)
	s.discard(&a)
	live := assertFallbackInvariants(t, s.fallback)
	if live != 600 {
		t.Fatalf("live chunks after discarding partially evicted chain = %d, want 600", live)
	}

	// Discard after full eviction.
	s.append(&a, "short\n")
	s.append(&b, strings.Repeat("c", fallbackChunks*fallbackChunkBytes))
	assertFallbackInvariants(t, s.fallback)
	s.discard(&a)
	live = assertFallbackInvariants(t, s.fallback)
	if live != fallbackChunks {
		t.Fatalf("live chunks after discarding fully evicted chain = %d, want %d", live, fallbackChunks)
	}
}

func TestDiagnosticFallbackResumesReplay(t *testing.T) {
	s := newFailingDiagnosticStore()
	var a, b diagnosticRef
	var cursor diagnosticCursor

	s.append(&a, "part1\n")
	s.append(&a, "part2\n")
	if got := replayString(s, &a, &cursor); got != "part1\npart2\n" {
		t.Fatalf("first replay = %q", got)
	}

	// Append packed into the same chunk; resumed replay must emit only the new suffix.
	s.append(&a, "part3\n")
	if got := replayString(s, &a, &cursor); got != "part3\n" {
		t.Fatalf("resumed packed replay = %q, want %q", got, "part3\n")
	}

	// Append 4 more chunks (2048 bytes) to A, then evict the oldest 3 chunks of A
	// (the first chunk containing part1..part3 + 494 bytes of 'x', plus 2 more chunks).
	unread := strings.Repeat("x", 4*fallbackChunkBytes)
	s.append(&a, unread)
	// A currently occupies 5 chunks (first chunk has 18+494=512 bytes, then 3 chunks of 512, then 1 chunk of 18).
	// Writing 1022 chunks to B evicts the oldest 3 chunks of A (bytes [0, 1536)).
	s.append(&b, strings.Repeat("y", (fallbackChunks-2)*fallbackChunkBytes))
	assertFallbackInvariants(t, s.fallback)

	// Cursor was at 18 bytes ("part1\npart2\npart3\n"). Bytes [18, 1536) were evicted (1518 bytes).
	// Bytes [1536, 2066) remain (530 bytes of 'x').
	got := replayString(s, &a, &cursor)
	const evictedUnread = 3*fallbackChunkBytes - len("part1\npart2\npart3\n")
	retainedTail := len(unread) - evictedUnread
	want := fmt.Sprintf("--- DIAGNOSTIC OUTPUT OMITTED: %d bytes\n", evictedUnread) + strings.Repeat("x", retainedTail)
	if got != want {
		t.Fatalf("resumed replay after eviction:\ngot  %d bytes (prefix %q)\nwant %d bytes (prefix %q)",
			len(got), got[:min(len(got), 80)], len(want), want[:min(len(want), 80)])
	}
	if cursor.bytes != a.bytes {
		t.Fatalf("cursor.bytes = %d, want %d", cursor.bytes, a.bytes)
	}
	// Replaying again with no new data emits nothing.
	if again := replayString(s, &a, &cursor); again != "" {
		t.Fatalf("idempotent replay emitted %q", again)
	}
}

func TestRecentOutputUsesLatestAppend(t *testing.T) {
	s := newFailingDiagnosticStore()
	r := newRun()
	r.store = s

	older := &testResult{name: "TestOlderGetsLatest"}
	// Give bulk a long test name so headings + omission marker reduce payloadBudget
	// below bulk's 1023 full chunks (523,776 bytes).
	bulk := &testResult{name: "TestBulk_" + strings.Repeat("n", 1024)}

	s.append(&older.output.ref, "initial line\n")
	s.append(&bulk.output.ref, strings.Repeat("b", (fallbackChunks-1)*fallbackChunkBytes))
	// Pack a newer append into older's existing chunk (chunk count stays 1, seq becomes newest).
	s.append(&older.output.ref, "newest packed append\n")

	assertFallbackInvariants(t, s.fallback)
	if got := chainChunkCount(s.fallback, older.output.ref.id); got != 1 {
		t.Fatalf("older chain chunks = %d, want 1 (packed)", got)
	}

	var out bytes.Buffer
	r.writeIncompleteDetails(&diagnosticWriter{Writer: &out}, []*testResult{older, bulk})
	if out.Len() > maxIncompleteBytes {
		t.Fatalf("incomplete output = %d bytes, exceeds %d", out.Len(), maxIncompleteBytes)
	}
	requireOnce(t, out.String(),
		"--- INCOMPLETE: TestOlderGetsLatest\ninitial line\nnewest packed append\n",
		"--- INCOMPLETE OUTPUT OMITTED:",
	)
}

func TestRecentOutputPackedChunkBoundaries(t *testing.T) {
	t.Run("endsLine reflects packed suffix", func(t *testing.T) {
		s := newFailingDiagnosticStore()
		var out diagnosticOutput
		s.append(&out.ref, "line1\n")
		s.append(&out.ref, "partial")
		if chainChunkCount(s.fallback, out.ref.id) != 1 {
			t.Fatal("expected fragments to pack into one chunk")
		}
		var tail recentOutput
		tail.init(s, &out)
		if !tail.ring || tail.endsLine(s, &out.ref) {
			t.Fatalf("endsLine = %t (ring=%t), want false", tail.endsLine(s, &out.ref), tail.ring)
		}

		s.append(&out.ref, "\n")
		if chainChunkCount(s.fallback, out.ref.id) != 1 {
			t.Fatal("expected newline to pack into the same chunk")
		}
		var tail2 recentOutput
		tail2.init(s, &out)
		if !tail2.ring || !tail2.endsLine(s, &out.ref) {
			t.Fatalf("endsLine after packed newline = %t (ring=%t), want true", tail2.endsLine(s, &out.ref), tail2.ring)
		}
	})

	t.Run("start advances to rune boundary in packed chunk", func(t *testing.T) {
		s := newFailingDiagnosticStore()
		var out diagnosticOutput
		s.append(&out.ref, "abc")
		s.append(&out.ref, "界😀tail\n")
		if chainChunkCount(s.fallback, out.ref.id) != 1 {
			t.Fatal("expected fragments to pack into one chunk")
		}
		// Full packed payload: "abc" (3) + "界" (3) + "😀" (4) + "tail\n" (5) = 15 bytes.
		// available = 11 -> raw start = 4 (middle of "界" at [3..6)), must advance to 6 ("😀tail\n").
		var tail recentOutput
		tail.init(s, &out)
		start, ok := tail.start(s, &out.ref, 11)
		if !ok || start != 6 {
			t.Fatalf("start = (%d, %t), want (6, true)", start, ok)
		}
		tail.keep(start)
		var buf bytes.Buffer
		tail.copyTo(&buf, s, &out)
		if buf.String() != "😀tail\n" || !utf8.Valid(buf.Bytes()) {
			t.Fatalf("copied suffix = %q, want %q", buf.String(), "😀tail\n")
		}
	})
}

func TestDiagnosticFallbackAllocatedOnlyAfterFailure(t *testing.T) {
	s, _, creates := newProbedDiagnosticStore(t, spoolLimit)
	var ref diagnosticRef
	s.append(&ref, "healthy output\n")
	verifyPageOutput(t, s, &ref, "healthy output\n")
	s.discard(&ref)
	if s.fallback != nil || s.failure != "" || *creates != 1 {
		t.Fatalf("fallback=%v, failure=%q, creates=%d", s.fallback, s.failure, *creates)
	}
}

func TestDiagnosticFallbackKeepsLiveOutputAfterPrintedFailure(t *testing.T) {
	const (
		pkgA = module + "/failfirst"
		pkgB = module + "/longlive"
		pkgC = module + "/waitlast"
	)
	makeLines := func(prefix string, count int) ([]string, string) {
		lines := make([]string, count)
		var full strings.Builder
		full.Grow(count * 1024)
		for i := range count {
			tag := fmt.Sprintf("%s-%03d:", prefix, i)
			switch i {
			case 0:
				tag = prefix + "-first:"
			case count - 1:
				tag = prefix + "-last:"
			}
			line := tag + strings.Repeat("x", 1024-len(tag)-1) + "\n"
			lines[i] = line
			full.WriteString(line)
		}
		return lines, full.String()
	}

	linesB, fullB := makeLines("pkgB", 160)
	linesA, fullA := makeLines("pkgA", 300)
	linesC, fullC := makeLines("pkgC", 200)

	events := make([]event, 0, len(linesB)+len(linesA)+len(linesC)+12)
	events = append(events,
		event{Action: "start", Package: pkgB},
		event{Action: "run", Package: pkgB, Test: "TestLong"},
	)
	for _, line := range linesB {
		events = append(events, event{Action: "output", Package: pkgB, Test: "TestLong", Output: line})
	}
	events = append(events,
		event{Action: "start", Package: pkgA},
		event{Action: "run", Package: pkgA, Test: "TestFail"},
	)
	for _, line := range linesA {
		events = append(events, event{Action: "output", Package: pkgA, Test: "TestFail", Output: line})
	}
	events = append(events,
		event{Action: "fail", Package: pkgA, Test: "TestFail", Elapsed: 0.5},
		event{Action: "fail", Package: pkgA, Elapsed: 0.5},
		event{Action: "start", Package: pkgC},
		event{Action: "run", Package: pkgC, Test: "TestWait"},
	)
	for _, line := range linesC {
		events = append(events, event{Action: "output", Package: pkgC, Test: "TestWait", Output: line})
	}
	events = append(events,
		event{Action: "fail", Package: pkgB, Test: "TestLong", Elapsed: 1.5},
		event{Action: "fail", Package: pkgB, Elapsed: 1.5},
		event{Action: "fail", Package: pkgC, Test: "TestWait", Elapsed: 2.0},
		event{Action: "fail", Package: pkgC, Elapsed: 2.0},
	)

	var stdout, stderr bytes.Buffer
	factory := func() (spoolFile, func() error, error) {
		return nil, nil, errTestSpool
	}
	code := executeWithSpool([]string{"-diagnostic-spill"}, strings.NewReader(stream(t, events...)), &stdout, &stderr, factory)
	if code != 1 {
		t.Fatalf("exit status = %d, want 1\nstderr:\n%s", code, stderr.String())
	}
	got := stderr.String()
	for name, section := range map[string]string{
		"pkgA": "FAIL \t" + pkgA + "\t0.50s\n--- FAIL: TestFail\n" + fullA,
		"pkgB": "FAIL \t" + pkgB + "\t1.50s\n--- FAIL: TestLong\n" + fullB,
		"pkgC": "FAIL \t" + pkgC + "\t2.00s\n--- FAIL: TestWait\n" + fullC,
	} {
		if count := strings.Count(got, section); count != 1 {
			t.Errorf("%s full output count = %d, want 1", name, count)
		}
	}
	requireOnce(t, got,
		"pkgB-first:", "pkgB-last:",
		"pkgA-first:", "pkgA-last:",
		"pkgC-first:", "pkgC-last:",
		"testreport: "+pkgA+" failed\n",
		"testreport: "+pkgB+" failed\n",
		"testreport: "+pkgC+" failed\n",
		"testreport: diagnostic storage: create failed\n",
	)
	requireAbsent(t, got, "OMITTED", errTestSpool.Error())
}

func FuzzFallbackChunks(f *testing.F) {
	f.Fuzz(func(t *testing.T, ops []byte) {
		const (
			numChains    = 8
			maxOps       = 600
			maxTotalData = fallbackChunks*fallbackChunkBytes + 128*1024
		)
		s := newFailingDiagnosticStore()
		var refs [numChains]diagnosticRef
		var model [numChains][]byte
		var validUTF8 [numChains]bool
		var cursors [numChains]diagnosticCursor
		for i := range validUTF8 {
			validUTF8[i] = true
		}
		discarded := make(map[uint64]bool)
		totalAppended := 0
		var wantBuf, gotBuf bytes.Buffer

		verifyState := func(didAppend bool, freeBefore int, hasBefore [numChains]bool, firstPosBefore [numChains]uint64) {
			a := s.fallback
			if a == nil {
				return
			}
			assertFallbackInvariants(t, a)
			for id := range discarded {
				if _, ok := a.chains[id]; ok {
					t.Fatalf("discarded id %d still present in chains", id)
				}
			}
			for idx := a.oldest; idx != 0; idx = a.chunk(idx).newer {
				if discarded[a.chunk(idx).id] {
					t.Fatalf("live chunk %d belongs to discarded id %d", idx, a.chunk(idx).id)
				}
			}

			evicted := false
			for k := range numChains {
				id := refs[k].id
				chain, has := a.chains[id]
				if hasBefore[k] && (!has || a.chunk(chain.first).position > firstPosBefore[k]) {
					evicted = true
				}
				if !has {
					continue
				}
				var expectPos uint64
				first := true
				for idx := chain.first; idx != 0; idx = a.chunk(idx).chainNext {
					c := a.chunk(idx)
					if !first && c.position != expectPos {
						t.Fatalf("chain %d non-contiguous chunks: pos %d after %d", k, c.position, expectPos)
					}
					first = false
					end := c.position + uint64(c.length)
					if end > uint64(len(model[k])) {
						t.Fatalf("chain %d chunk [%d,%d) exceeds model len %d", k, c.position, end, len(model[k]))
					}
					if !bytes.Equal(c.data[:c.length], model[k][c.position:end]) {
						t.Fatalf("chain %d chunk bytes mismatch at [%d,%d)", k, c.position, end)
					}
					if validUTF8[k] && !utf8.Valid(c.data[:c.length]) {
						t.Fatalf("chain %d valid UTF-8 input produced invalid chunk UTF-8", k)
					}
					expectPos = end
				}
				if expectPos != uint64(len(model[k])) {
					t.Fatalf("chain %d suffix ends at %d, want %d", k, expectPos, len(model[k]))
				}
			}
			if didAppend && evicted && len(a.free) != 0 {
				t.Fatalf("eviction occurred with %d free chunks remaining (freeBefore=%d)", len(a.free), freeBefore)
			}
		}

		verifyReplay := func(k int) {
			wantBuf.Reset()
			gotBuf.Reset()
			if len(model[k]) > 0 {
				if s.fallback != nil && refs[k].id != 0 {
					if chain, ok := s.fallback.chains[refs[k].id]; ok {
						startPos := s.fallback.chunk(chain.first).position
						if startPos > 0 {
							fmt.Fprintf(&wantBuf, "--- DIAGNOSTIC OUTPUT OMITTED: %d bytes\n", startPos)
							wantBuf.Write(model[k][startPos:])
						} else {
							wantBuf.Write(model[k])
						}
					} else {
						fmt.Fprintf(&wantBuf, "--- DIAGNOSTIC OUTPUT OMITTED: %d bytes\n", len(model[k]))
					}
				} else {
					fmt.Fprintf(&wantBuf, "--- DIAGNOSTIC OUTPUT OMITTED: %d bytes\n", len(model[k]))
				}
			}
			s.replay(&diagnosticWriter{Writer: &gotBuf}, &refs[k], &diagnosticCursor{})
			if !bytes.Equal(gotBuf.Bytes(), wantBuf.Bytes()) {
				t.Fatalf("chain %d fresh replay mismatch: got %d bytes, want %d bytes", k, gotBuf.Len(), wantBuf.Len())
			}

			// Verify resumed replay from cursors[k].
			prev := cursors[k].bytes
			wantBuf.Reset()
			gotBuf.Reset()
			if prev < refs[k].bytes {
				if s.fallback != nil && refs[k].id != 0 {
					if chain, ok := s.fallback.chains[refs[k].id]; ok {
						startPos := s.fallback.chunk(chain.first).position
						if startPos > prev {
							fmt.Fprintf(&wantBuf, "--- DIAGNOSTIC OUTPUT OMITTED: %d bytes\n", startPos-prev)
							wantBuf.Write(model[k][startPos:])
						} else {
							wantBuf.Write(model[k][prev:])
						}
					} else {
						fmt.Fprintf(&wantBuf, "--- DIAGNOSTIC OUTPUT OMITTED: %d bytes\n", refs[k].bytes-prev)
					}
				} else {
					fmt.Fprintf(&wantBuf, "--- DIAGNOSTIC OUTPUT OMITTED: %d bytes\n", refs[k].bytes-prev)
				}
			}
			s.replay(&diagnosticWriter{Writer: &gotBuf}, &refs[k], &cursors[k])
			if !bytes.Equal(gotBuf.Bytes(), wantBuf.Bytes()) {
				t.Fatalf("chain %d resumed replay mismatch: got %d bytes, want %d bytes", k, gotBuf.Len(), wantBuf.Len())
			}
		}

		pos := 0
		for opCount := 0; opCount < maxOps && pos < len(ops); opCount++ {
			b := ops[pos]
			pos++
			chain := int((b >> 2) & 0x07)
			kind := b & 0x03

			var freeBefore int
			var hasBefore [numChains]bool
			var firstPosBefore [numChains]uint64
			if s.fallback != nil {
				freeBefore = len(s.fallback.free)
				for k := range numChains {
					if ch, ok := s.fallback.chains[refs[k].id]; ok {
						hasBefore[k] = true
						firstPosBefore[k] = s.fallback.chunk(ch.first).position
					}
				}
			}

			switch kind {
			case 0: // literal append from input
				if pos >= len(ops) {
					break
				}
				n := min(int(ops[pos]), len(ops)-pos-1)
				pos++
				payload := string(ops[pos : pos+n])
				pos += n
				if totalAppended+len(payload) > maxTotalData {
					continue
				}
				totalAppended += len(payload)
				validUTF8[chain] = validUTF8[chain] && utf8.ValidString(payload)
				s.append(&refs[chain], payload)
				model[chain] = append(model[chain], payload...)
				verifyState(true, freeBefore, hasBefore, firstPosBefore)
			case 1: // repeated pattern append
				if pos+2 > len(ops) {
					break
				}
				count := int(ops[pos]) + 1
				flags := ops[pos+1]
				patLen := int(flags&0x07) + 1
				pos += 2
				patLen = min(patLen, len(ops)-pos)
				if patLen == 0 {
					break
				}
				pat := string(ops[pos : pos+patLen])
				pos += patLen
				if flags&0x08 != 0 {
					count *= 16
				}
				if totalAppended+count*len(pat) > maxTotalData {
					continue
				}
				payload := strings.Repeat(pat, count)
				totalAppended += len(payload)
				validUTF8[chain] = validUTF8[chain] && utf8.ValidString(payload)
				s.append(&refs[chain], payload)
				model[chain] = append(model[chain], payload...)
				verifyState(true, freeBefore, hasBefore, firstPosBefore)
			case 2: // discard
				if refs[chain].id != 0 {
					discarded[refs[chain].id] = true
				}
				s.discard(&refs[chain])
				model[chain] = model[chain][:0]
				validUTF8[chain] = true
				cursors[chain] = diagnosticCursor{}
				verifyState(false, freeBefore, hasBefore, firstPosBefore)
			case 3: // replay
				verifyReplay(chain)
				verifyState(false, freeBefore, hasBefore, firstPosBefore)
			}
		}
		for k := range numChains {
			verifyReplay(k)
		}
	})
}
