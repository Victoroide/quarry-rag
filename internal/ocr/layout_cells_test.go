package ocr

import (
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/textract"
	"github.com/aws/aws-sdk-go-v2/service/textract/types"
	"github.com/stretchr/testify/require"
)

// priceListBlocks builds an analysis response with one table of rows x cols
// cells on each of pages pages. Every cell holds one word.
func priceListBlocks(pages, rows, cols int) []types.Block {
	blocks := make([]types.Block, 0, pages*(1+2*rows*cols+1))
	for p := 1; p <= pages; p++ {
		blocks = append(blocks, blk(fmt.Sprintf("page%d", p), types.BlockTypePage, int32(p)))
		cellIDs := make([]string, 0, rows*cols)
		for r := 1; r <= rows; r++ {
			for c := 1; c <= cols; c++ {
				cid := fmt.Sprintf("c%d-%d-%d", p, r, c)
				wid := fmt.Sprintf("w%d-%d-%d", p, r, c)
				cellIDs = append(cellIDs, cid)
				blocks = append(blocks,
					cellBlk(cid, int32(p), int32(r), int32(c), 1, 1, nil, wid),
					blkText(wid, types.BlockTypeWord, int32(p), fmt.Sprintf("r%dc%d", r, c)),
				)
			}
		}
		blocks = append(blocks, withRels(blk(fmt.Sprintf("t%d", p), types.BlockTypeTable, int32(p)), rel(types.RelationshipTypeChild, cellIDs...)))
	}
	return blocks
}

func decodeBlocks(t *testing.T, pages int, blocks []types.Block) (LayoutResults, error) {
	t.Helper()
	g := newAnalysisGraph(pages, defaultLayoutBounds())
	require.NoError(t, g.addResponse(&textract.GetDocumentAnalysisOutput{JobStatus: types.JobStatusSucceeded, Blocks: blocks}))
	return g.decode(t.Context())
}

func TestLayoutTableCellLimitFollowsTheResponse(t *testing.T) {
	t.Run("a long price list with many table cells is accepted", func(t *testing.T) {
		const pages, rows, cols = 120, 40, 5
		blocks := priceListBlocks(pages, rows, cols)
		require.Greater(t, len(blocks), 48_000)
		res, err := decodeBlocks(t, pages, blocks)
		require.NoError(t, err)
		total := 0
		for p := 1; p <= pages; p++ {
			page := res.Pages[p]
			require.Len(t, page.Sections, rows, "page %d", p)
			require.Contains(t, page.Sections[0].Text, "r1c1 | r1c2 | r1c3 | r1c4 | r1c5")
			require.False(t, page.Partial, "page %d", p)
			total += len(page.Text)
		}
		require.Less(t, total, 1_000_000)
	})

	t.Run("a small table keeps the floor of the limit", func(t *testing.T) {
		// One cell at row 100 and column 100 claims 10,000 grid slots. It is
		// far above twice the cells of the response and still below the floor.
		res, err := decodeBlocks(t, 1, []types.Block{
			withRels(blk("t", types.BlockTypeTable, 1), rel(types.RelationshipTypeChild, "c")),
			cellBlk("c", 1, 100, 100, 1, 1, nil, "w"),
			blkText("w", types.BlockTypeWord, 1, "far corner"),
		})
		require.NoError(t, err)
		require.Contains(t, res.Pages[1].Text, "far corner")
	})

	t.Run("sparse tables are still refused", func(t *testing.T) {
		// Three tables, each with one cell at row 100 and column 100, claim
		// 30,000 slots with three cells.
		var blocks []types.Block
		for i := range 3 {
			blocks = append(blocks,
				withRels(blk(fmt.Sprintf("t%d", i), types.BlockTypeTable, 1), rel(types.RelationshipTypeChild, fmt.Sprintf("c%d", i))),
				cellBlk(fmt.Sprintf("c%d", i), 1, 100, 100, 1, 1, nil),
			)
		}
		_, err := decodeBlocks(t, 1, blocks)
		require.ErrorIs(t, err, ErrTextLimit)
	})

	t.Run("a sparse table is refused next to a long dense document", func(t *testing.T) {
		const pages = 120
		blocks := priceListBlocks(pages, 40, 5)
		blocks = append(blocks,
			withRels(blk("sparse", types.BlockTypeTable, 1), rel(types.RelationshipTypeChild, "sc")),
			cellBlk("sc", 1, 1_000, 200, 1, 1, nil),
		)
		_, err := decodeBlocks(t, pages, blocks)
		require.ErrorIs(t, err, ErrTextLimit)
	})

	t.Run("the allowance is twice the cells of the response", func(t *testing.T) {
		build := func(col int32) []types.Block {
			blocks := make([]types.Block, 0, 2*30_000)
			for i := range 30_000 {
				tid, cid := fmt.Sprintf("t%d", i), fmt.Sprintf("c%d", i)
				blocks = append(blocks,
					withRels(blk(tid, types.BlockTypeTable, 1), rel(types.RelationshipTypeChild, cid)),
					cellBlk(cid, 1, 1, col, 1, 1, nil),
				)
			}
			return blocks
		}
		// Two slots per cell is exactly the allowance.
		_, err := decodeBlocks(t, 1, build(2))
		require.NoError(t, err)
		// Three slots per cell is above it.
		_, err = decodeBlocks(t, 1, build(3))
		require.ErrorIs(t, err, ErrTextLimit)
	})

	t.Run("merged cells count as cells", func(t *testing.T) {
		blocks := make([]types.Block, 0, 2*30_000)
		for i := range 30_000 {
			tid, mid := fmt.Sprintf("t%d", i), fmt.Sprintf("m%d", i)
			merged := cellBlk(mid, 1, 1, 2, 1, 1, nil)
			merged.BlockType = types.BlockTypeMergedCell
			blocks = append(blocks,
				withRels(blk(tid, types.BlockTypeTable, 1), rel(types.RelationshipTypeMergedCell, mid)),
				merged,
			)
		}
		_, err := decodeBlocks(t, 1, blocks)
		require.NoError(t, err)
	})

	t.Run("grid writes follow the same allowance", func(t *testing.T) {
		// 24,000 cells, 4,000 in each of six tables, all at row 1 and column 1
		// with a row span of four. The grids are tiny and the span fills are
		// 96,000, which is above four times the floor.
		var blocks []types.Block
		for i := range 6 {
			ids := make([]string, 0, 4_000)
			for j := range 4_000 {
				cid := fmt.Sprintf("c%d-%d", i, j)
				ids = append(ids, cid)
				blocks = append(blocks, cellBlk(cid, 1, 1, 1, 4, 1, nil))
			}
			blocks = append(blocks, withRels(blk(fmt.Sprintf("t%d", i), types.BlockTypeTable, 1), rel(types.RelationshipTypeChild, ids...)))
		}
		_, err := decodeBlocks(t, 1, blocks)
		require.NoError(t, err)
	})
}
