package pinecone

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
)

// recordVariants are chunks that differ in the fields that the write stores, so
// that the check is compared with the write for each of them.
func recordVariants() map[string]domain.Chunk {
	base := func() domain.Chunk {
		return domain.Chunk{ID: "chunk-0", DocumentID: "doc", Index: 3, TokenCount: 12345, Embedding: make([]float32, 8)}
	}
	plain := base()
	tagged := base()
	tagged.VectorIncarnation = "incarnation-0000-0000-0000-000000000001"
	tagged.Metadata = map[string]any{
		domain.VectorRevisionKey: "revision-0000-0000-0000-000000000001",
		domain.VectorAttemptKey:  "attempt-0000-0000-0000-000000000001",
		domain.VectorTenantKey:   "tenant-a",
	}
	manifested := base()
	manifested.RevisionID = "revision-0000-0000-0000-000000000002"
	manifested.VectorID = domain.FormatRevisionVectorID(manifested.DocumentID, manifested.RevisionID, manifested.Index)
	manifested.VectorIncarnation = "incarnation-0000-0000-0000-000000000002"
	labeled := base()
	labeled.Metadata = map[string]any{
		"doc_type": "report", "kind": "prose", "quality": "high", "collection": "alpha",
		domain.LayoutPagesKey:    []any{"1", "2", "3"},
		domain.LayoutTableIDsKey: []any{"t1"},
		domain.LayoutRowIDsKey:   []any{"r1", "r2"},
		"not stored":             "a key that the write drops",
	}
	return map[string]domain.Chunk{"plain": plain, "tagged": tagged, "manifested": manifested, "labeled": labeled}
}

func withText(c domain.Chunk, text string) domain.Chunk {
	c.Text = text
	return c
}

func upsertOne(c domain.Chunk) error {
	conn := &fakeIndexConn{upsert: func(context.Context, []*pinecone.Vector) (uint32, error) { return 1, nil }}
	return testClient(conn).Upsert(context.Background(), "", []domain.Chunk{c})
}

func TestCheckRecordRefusesExactlyWhatUpsertRefuses(t *testing.T) {
	for name, variant := range recordVariants() {
		for _, filler := range []string{"x", "\x01", "é"} {
			t.Run(fmt.Sprintf("%s/%q", name, filler), func(t *testing.T) {
				fits := func(n int) bool { return upsertOne(withText(variant, strings.Repeat(filler, n))) == nil }
				low, high := 0, 41000
				require.True(t, fits(low))
				require.False(t, fits(high))
				for high-low > 1 {
					if mid := (low + high) / 2; fits(mid) {
						low = mid
					} else {
						high = mid
					}
				}
				for _, n := range []int{low - 1, low, high, high + 1} {
					c := withText(variant, strings.Repeat(filler, n))
					written, checked := upsertOne(c), CheckRecord(c, len(c.Embedding))
					require.Equal(t, written == nil, checked == nil, "%d characters of %q", n, filler)
					if written != nil {
						require.ErrorIs(t, checked, ErrMetadataTooLarge)
						require.Equal(t, written.Error(), checked.Error())
					}
				}
				require.NoError(t, CheckRecord(withText(variant, strings.Repeat(filler, low)), len(variant.Embedding)))
				require.ErrorIs(t, CheckRecord(withText(variant, strings.Repeat(filler, high)), len(variant.Embedding)), ErrMetadataTooLarge)
			})
		}
	}
}

func TestCheckRecordCountsTagsAndLabels(t *testing.T) {
	variants := recordVariants()
	longest := func(c domain.Chunk) int {
		return sort.Search(maxMetadataBytes, func(n int) bool {
			return CheckRecord(withText(c, strings.Repeat("x", n+1)), 8) != nil
		})
	}
	plain := longest(variants["plain"])
	for _, name := range []string{"tagged", "manifested", "labeled"} {
		require.Less(t, longest(variants[name]), plain, "%s: the record holds more than the plain one, so less text fits", name)
	}
}

func TestCheckRecordAppliesTheOtherLimitsOfTheWrite(t *testing.T) {
	t.Run("vector ID", func(t *testing.T) {
		c := recordVariants()["manifested"]
		c.VectorID = strings.Repeat("v", 513)
		written, checked := upsertOne(c), CheckRecord(c, len(c.Embedding))
		require.Error(t, written)
		require.Equal(t, written.Error(), checked.Error())
		c.VectorID = strings.Repeat("v", 512)
		require.NoError(t, upsertOne(c))
		require.NoError(t, CheckRecord(c, len(c.Embedding)))
	})
	t.Run("tagged ID without a revision", func(t *testing.T) {
		c := recordVariants()["plain"]
		c.Metadata = map[string]any{domain.VectorAttemptKey: "attempt"}
		written, checked := upsertOne(c), CheckRecord(c, len(c.Embedding))
		require.Error(t, written)
		require.Equal(t, written.Error(), checked.Error())
	})
	t.Run("request bytes", func(t *testing.T) {
		c := recordVariants()["plain"]
		dimensions := maxUpsertBytes/4 + 1
		c.Embedding = make([]float32, dimensions)
		written, checked := upsertOne(c), CheckRecord(c, dimensions)
		require.Error(t, written)
		require.Equal(t, written.Error(), checked.Error())
		require.False(t, errors.Is(checked, ErrMetadataTooLarge))
		c.Embedding = make([]float32, 20000)
		require.NoError(t, upsertOne(c))
		require.NoError(t, CheckRecord(c, 20000))
	})
}
