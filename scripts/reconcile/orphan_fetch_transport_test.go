package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// orphanWireRecords encodes one record per ID with dims values and textBytes of
// text. Records alternate between a live document (even positions) and a
// missing one (odd positions).
func orphanWireRecords(t *testing.T, ids []string, dims, textBytes int) map[string][]byte {
	t.Helper()
	values := make([]byte, 4*dims)
	records := make(map[string][]byte, len(ids))
	for i, id := range ids {
		doc := storedID
		if i%2 == 1 {
			doc = missingID
		}
		md, err := structpb.NewStruct(map[string]any{"doc_id": doc, "text": strings.Repeat("m", textBytes)})
		require.NoError(t, err)
		metadata, err := proto.Marshal(md)
		require.NoError(t, err)
		vector := supersededWireBytes(nil, 1, []byte(id))
		vector = supersededWireBytes(vector, 2, values)
		records[id] = supersededWireBytes(vector, 3, metadata)
	}
	return records
}

func orphanWireFetch(ids []string, records map[string][]byte) []byte {
	wire := supersededWireBytes(nil, 2, nil)
	for _, id := range ids {
		vector, ok := records[id]
		if !ok {
			continue
		}
		entry := supersededWireBytes(nil, 1, []byte(id))
		entry = supersededWireBytes(entry, 2, vector)
		wire = supersededWireBytes(wire, 1, entry)
	}
	return wire
}

func orphanTestIDs(prefix string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s-%04d", prefix, i)
	}
	return ids
}

// orphanWire serves listing pages in order and answers fetches from records.
// fail, when set, can refuse a fetch before it is answered.
type orphanWire struct {
	mu      sync.Mutex
	pages   [][]string
	records map[string][]byte
	fail    func(ids []string) error
	calls   []string
	fetches [][]string
	sizes   []int
}

func (w *orphanWire) handle(method string, fields map[protowire.Number][]string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch method {
	case supersededListMethod:
		page := 0
		if tokens := fields[3]; len(tokens) == 1 {
			if _, err := fmt.Sscanf(tokens[0], "page-%d", &page); err != nil {
				return nil, status.Error(codes.InvalidArgument, "unexpected token")
			}
		}
		w.calls = append(w.calls, "List")
		next := ""
		if page+1 < len(w.pages) {
			next = fmt.Sprintf("page-%d", page+1)
		}
		return supersededWireList(w.pages[page], "", next), nil
	case supersededFetchMethod:
		requested := fields[1]
		w.calls = append(w.calls, "Fetch")
		w.fetches = append(w.fetches, requested)
		if w.fail != nil {
			if err := w.fail(requested); err != nil {
				w.sizes = append(w.sizes, 0)
				return nil, err
			}
		}
		wire := orphanWireFetch(requested, w.records)
		w.sizes = append(w.sizes, len(wire))
		return wire, nil
	default:
		return nil, status.Error(codes.Unimplemented, "unexpected vector method")
	}
}

func orphanLookup(_ context.Context, docs []string) (map[string]documentState, error) {
	states := make(map[string]documentState)
	for _, doc := range docs {
		if doc == storedID {
			states[doc] = documentState{Status: "completed"}
		}
	}
	return states, nil
}

func TestOrphanScanFetchSplitsByReceiveSize(t *testing.T) {
	for _, tc := range []struct {
		name      string
		page      int
		limit     int
		listed    int
		dims      int
		textBytes int
		halves    bool
	}{
		{name: "fits", page: 100, limit: 100000, listed: 100, dims: 1024, textBytes: 1500},
		{name: "page 1000 at 1024 dimensions", page: 1000, limit: 100000, listed: 1000, dims: 1024, textBytes: 1500, halves: true},
		{name: "page 600 at 1536 dimensions", page: 600, limit: 100000, listed: 600, dims: 1536, textBytes: 2000, halves: true},
		{name: "default page at 3072 dimensions", page: 100, limit: 100000, listed: 100, dims: 3072, textBytes: 30000, halves: true},
		// A listing longer than requested still selects in listing order and
		// stops at the budget, here inside the second half.
		{name: "budget ends in the second half", page: 1000, limit: 300, listed: 1000, dims: 1024, textBytes: 1500, halves: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := orphanTestIDs("vec", tc.listed)
			wire := &orphanWire{pages: [][]string{ids}, records: orphanWireRecords(t, ids, tc.dims, tc.textBytes)}
			index := supersededWireIndex(t, options{}, wire.handle)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			selected, _, err := scanVectors(ctx, index, orphanLookup, options{Page: tc.page, Limit: tc.limit}, t.Output())
			require.NoError(t, err)
			var missing []string
			for i, id := range ids {
				if i%2 == 1 {
					missing = append(missing, id)
				}
			}
			require.Equal(t, missing[:min(len(missing), tc.limit)], selected)
			wire.mu.Lock()
			defer wire.mu.Unlock()
			if !tc.halves {
				require.Equal(t, [][]string{ids}, wire.fetches)
				require.LessOrEqual(t, wire.sizes[0], supersededFetchReceiveLimit)
				return
			}
			middle := len(ids) / 2
			require.Equal(t, [][]string{ids, ids[:middle], ids[middle:]}, wire.fetches)
			require.Greater(t, wire.sizes[0], supersededFetchReceiveLimit)
			require.LessOrEqual(t, wire.sizes[1], supersededFetchReceiveLimit)
			require.LessOrEqual(t, wire.sizes[2], supersededFetchReceiveLimit)
			require.Equal(t, []string{"List", "Fetch", "Fetch", "Fetch"}, wire.calls)
		})
	}

	t.Run("two pages", func(t *testing.T) {
		first, second := orphanTestIDs("first", 1000), orphanTestIDs("second", 10)
		records := orphanWireRecords(t, first, 1024, 1500)
		for id, record := range orphanWireRecords(t, second, 1024, 1500) {
			records[id] = record
		}
		wire := &orphanWire{pages: [][]string{first, second}, records: records}
		index := supersededWireIndex(t, options{}, wire.handle)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		selected, _, err := scanVectors(ctx, index, orphanLookup, options{Page: 1000, Limit: 100000}, t.Output())
		require.NoError(t, err)
		var want []string
		for _, ids := range [][]string{first, second} {
			for i, id := range ids {
				if i%2 == 1 {
					want = append(want, id)
				}
			}
		}
		require.Equal(t, want, selected)
		wire.mu.Lock()
		defer wire.mu.Unlock()
		require.Equal(t, []string{"List", "Fetch", "Fetch", "Fetch", "List", "Fetch"}, wire.calls)
		require.Equal(t, [][]string{first, first[:500], first[500:], second}, wire.fetches)
	})

	t.Run("oversized record", func(t *testing.T) {
		ids := orphanTestIDs("vec", 2)
		records := orphanWireRecords(t, ids, 1024, 100)
		records[ids[1]] = supersededWirePad(records[ids[1]], supersededFetchReceiveLimit+1)
		wire := &orphanWire{pages: [][]string{ids}, records: records}
		index := supersededWireIndex(t, options{}, wire.handle)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		selected, _, err := scanVectors(ctx, index, orphanLookup, options{Page: 100, Limit: 100000}, t.Output())
		require.Nil(t, selected)
		require.ErrorIs(t, err, pcstore.ErrFetchRecordTooLarge)
		require.ErrorContains(t, err, "reducing -page cannot help this record")
		require.ErrorContains(t, err, "fetch vector metadata")
		wire.mu.Lock()
		defer wire.mu.Unlock()
		require.Equal(t, [][]string{ids, ids[:1], ids[1:]}, wire.fetches)
	})

	t.Run("quota error on the second half", func(t *testing.T) {
		ids := orphanTestIDs("vec", 1000)
		wire := &orphanWire{pages: [][]string{ids}, records: orphanWireRecords(t, ids, 1024, 1500)}
		wire.fail = func(requested []string) error {
			if len(requested) == 500 && requested[0] == ids[500] {
				return status.Error(codes.ResourceExhausted, "read unit quota exhausted")
			}
			return nil
		}
		index := supersededWireIndex(t, options{}, wire.handle)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		var lookups int
		selected, _, err := scanVectors(ctx, index, func(ctx context.Context, docs []string) (map[string]documentState, error) {
			lookups++
			return orphanLookup(ctx, docs)
		}, options{Page: 1000, Limit: 100000}, t.Output())
		require.Nil(t, selected)
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
		require.ErrorContains(t, err, "read unit quota exhausted")
		require.NotErrorIs(t, err, pcstore.ErrFetchRecordTooLarge)
		require.NotContains(t, err.Error(), "-page")
		require.Zero(t, lookups)
		wire.mu.Lock()
		defer wire.mu.Unlock()
		require.Equal(t, [][]string{ids, ids[:500], ids[500:]}, wire.fetches)
	})
}

func TestRevisionPresenceFetchSplitsByReceiveSize(t *testing.T) {
	t.Run("present slice", func(t *testing.T) {
		ids := orphanTestIDs("rev", 1000)
		wire := &orphanWire{records: orphanWireRecords(t, ids, 1024, 512)}
		checker := &indexChecker{conn: supersededWireIndex(t, options{}, wire.handle)}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		present, err := checker.FetchPresentVectorIDs(ctx, "", ids)
		require.NoError(t, err)
		require.Equal(t, ids, present)
		wire.mu.Lock()
		defer wire.mu.Unlock()
		require.Equal(t, [][]string{ids, ids[:500], ids[500:]}, wire.fetches)
		require.Greater(t, wire.sizes[0], supersededFetchReceiveLimit)
	})
	t.Run("oversized record", func(t *testing.T) {
		ids := orphanTestIDs("rev", 3)
		records := orphanWireRecords(t, ids, 1024, 100)
		records[ids[0]] = supersededWirePad(records[ids[0]], supersededFetchReceiveLimit+1)
		wire := &orphanWire{records: records}
		checker := &indexChecker{conn: supersededWireIndex(t, options{}, wire.handle)}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		present, err := checker.FetchPresentVectorIDs(ctx, "", ids)
		require.Nil(t, present)
		require.ErrorIs(t, err, pcstore.ErrFetchRecordTooLarge)
		require.ErrorContains(t, err, "reducing -page cannot help this record")
		wire.mu.Lock()
		defer wire.mu.Unlock()
		require.Equal(t, [][]string{ids, ids[:1]}, wire.fetches)
	})
}
