package ocr

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/textract/types"
	"github.com/stretchr/testify/require"
)

func TestLayoutTableTextWithoutDataCells(t *testing.T) {
	words := func(prefix string, page int32, texts ...string) ([]types.Block, []string) {
		var blocks []types.Block
		var ids []string
		for i, text := range texts {
			id := fmt.Sprintf("%s%d", prefix, i)
			blocks = append(blocks, blkText(id, types.BlockTypeWord, page, text))
			ids = append(ids, id)
		}
		return blocks, ids
	}

	t.Run("a table with only header rows is written as rows", func(t *testing.T) {
		callWords, callIDs := words("a", 1, "Call")
		numWords, numIDs := words("b", 1, "555-0100", "at", "once")
		blocks := []types.Block{
			blk("p", types.BlockTypePage, 1),
			withRels(bbox(blk("lt", types.BlockTypeLayoutTable, 1), 0.1, 0.1, 0.8, 0.1), rel(types.RelationshipTypeChild, "l1")),
			bbox(withRels(blkText("l1", types.BlockTypeLine, 1, "Call 555-0100 at once"), rel(types.RelationshipTypeChild, append(callIDs[:1:1], numIDs...)...)), 0.1, 0.1, 0.8, 0.05),
			withRels(bbox(blk("tbl", types.BlockTypeTable, 1), 0.1, 0.1, 0.8, 0.1), rel(types.RelationshipTypeChild, "c1", "c2")),
			cellBlk("c1", 1, 1, 1, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, callIDs...),
			cellBlk("c2", 1, 1, 2, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, numIDs...),
		}
		blocks = append(blocks, callWords...)
		blocks = append(blocks, numWords...)
		res, err := decodeBlocks(t, 1, blocks)
		require.NoError(t, err)
		page := res.Pages[1]
		require.Equal(t, "Call | 555-0100 at once", page.Text)
		require.False(t, page.Partial)
	})

	t.Run("a table with several header rows and no data row writes each cell once", func(t *testing.T) {
		blocks := []types.Block{
			withRels(blk("tbl", types.BlockTypeTable, 1), rel(types.RelationshipTypeChild, "c1", "c2", "c3", "c4")),
			cellBlk("c1", 1, 1, 1, 2, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w1"),
			cellBlk("c2", 1, 1, 2, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w2"),
			cellBlk("c3", 1, 2, 2, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w3"),
			cellBlk("c4", 1, 1, 3, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w2"),
			blkText("w1", types.BlockTypeWord, 1, "Item"),
			blkText("w2", types.BlockTypeWord, 1, "Price"),
			blkText("w3", types.BlockTypeWord, 1, "Net"),
		}
		res, err := decodeBlocks(t, 1, blocks)
		require.NoError(t, err)
		require.Equal(t, "Item | Price | Price\n\nNet", res.Pages[1].Text)
	})

	t.Run("two cells with the same text are two cells", func(t *testing.T) {
		blocks := []types.Block{
			withRels(blk("tbl", types.BlockTypeTable, 1), rel(types.RelationshipTypeChild, "c1", "c2", "c3", "c4")),
			cellBlk("c1", 1, 1, 1, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w1"),
			cellBlk("c2", 1, 1, 2, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w2"),
			cellBlk("c3", 1, 2, 1, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w3"),
			cellBlk("c4", 1, 2, 2, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w2"),
			blkText("w1", types.BlockTypeWord, 1, "Basic"),
			blkText("w2", types.BlockTypeWord, 1, "20"),
			blkText("w3", types.BlockTypeWord, 1, "Plus"),
		}
		res, err := decodeBlocks(t, 1, blocks)
		require.NoError(t, err)
		require.Equal(t, "Basic | 20\n\nPlus | 20", res.Pages[1].Text)
		require.False(t, res.Pages[1].Partial)
	})

	t.Run("a table linked from another page does not write its lines again", func(t *testing.T) {
		planWords, planIDs := words("p", 2, "Plan", "Price")
		basicWords, basicIDs := words("b", 2, "Basic", "20")
		line := func(id, text string, top float32, ids []string) types.Block {
			return bbox(withRels(blkText(id, types.BlockTypeLine, 1, text), rel(types.RelationshipTypeChild, ids...)), top, 0.1, 0.8, 0.05)
		}
		lt := withRels(bbox(blk("lt", types.BlockTypeLayoutTable, 1), 0.1, 0.1, 0.8, 0.3), rel(types.RelationshipTypeChild, "l1", "l2"))
		lt.Relationships = append(lt.Relationships, rel(types.RelationshipTypeTable, "tbl"))
		blocks := []types.Block{
			blk("pg1", types.BlockTypePage, 1),
			blk("pg2", types.BlockTypePage, 2),
			lt,
			line("l1", "Plan Price", 0.1, planIDs),
			line("l2", "Basic 20", 0.2, basicIDs),
			withRels(blk("tbl", types.BlockTypeTable, 2), rel(types.RelationshipTypeChild, "c1", "c2", "c3", "c4")),
			cellBlk("c1", 2, 1, 1, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, planIDs[0]),
			cellBlk("c2", 2, 1, 2, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, planIDs[1]),
			cellBlk("c3", 2, 2, 1, 1, 1, nil, basicIDs[0]),
			cellBlk("c4", 2, 2, 2, 1, 1, nil, basicIDs[1]),
		}
		blocks = append(blocks, planWords...)
		blocks = append(blocks, basicWords...)
		res, err := decodeBlocks(t, 2, blocks)
		require.NoError(t, err)
		page := res.Pages[1]
		require.Equal(t, "Plan: Basic | Price: 20", page.Text)
		require.False(t, page.Partial)
	})

	t.Run("a layout table line that no cell holds is kept and marks the page partial", func(t *testing.T) {
		planWords, planIDs := words("p", 1, "Plan", "Price")
		basicWords, basicIDs := words("b", 1, "Basic", "20")
		noteWords, noteIDs := words("n", 1, "Prices", "exclude", "21", "%", "VAT")
		line := func(id, text string, top float32, ids []string) types.Block {
			return bbox(withRels(blkText(id, types.BlockTypeLine, 1, text), rel(types.RelationshipTypeChild, ids...)), top, 0.1, 0.8, 0.05)
		}
		blocks := []types.Block{
			blk("p", types.BlockTypePage, 1),
			withRels(bbox(blk("lt", types.BlockTypeLayoutTable, 1), 0.1, 0.1, 0.8, 0.3), rel(types.RelationshipTypeChild, "l1", "l2", "l3")),
			line("l1", "Plan Price", 0.1, planIDs),
			line("l2", "Basic 20", 0.2, basicIDs),
			line("l3", "Prices exclude 21 % VAT", 0.3, noteIDs),
			withRels(bbox(blk("tbl", types.BlockTypeTable, 1), 0.1, 0.1, 0.8, 0.2), rel(types.RelationshipTypeChild, "c1", "c2", "c3", "c4")),
			cellBlk("c1", 1, 1, 1, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, planIDs[0]),
			cellBlk("c2", 1, 1, 2, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, planIDs[1]),
			cellBlk("c3", 1, 2, 1, 1, 1, nil, basicIDs[0]),
			cellBlk("c4", 1, 2, 2, 1, 1, nil, basicIDs[1]),
		}
		blocks = append(blocks, planWords...)
		blocks = append(blocks, basicWords...)
		blocks = append(blocks, noteWords...)
		res, err := decodeBlocks(t, 1, blocks)
		require.NoError(t, err)
		page := res.Pages[1]
		require.Equal(t, "Plan: Basic | Price: 20\n\nPrices exclude 21 % VAT", page.Text)
		require.Equal(t, 1, strings.Count(page.Text, "Basic"))
		require.True(t, page.Partial)
		require.Equal(t, "ambiguous_order", page.Reason)
	})

	t.Run("a layout table whose words all sit in cells is written once and stays complete", func(t *testing.T) {
		planWords, planIDs := words("p", 1, "Plan", "Price")
		basicWords, basicIDs := words("b", 1, "Basic", "20")
		line := func(id, text string, top float32, ids []string) types.Block {
			return bbox(withRels(blkText(id, types.BlockTypeLine, 1, text), rel(types.RelationshipTypeChild, ids...)), top, 0.1, 0.8, 0.05)
		}
		blocks := []types.Block{
			blk("p", types.BlockTypePage, 1),
			withRels(bbox(blk("lt", types.BlockTypeLayoutTable, 1), 0.1, 0.1, 0.8, 0.3), rel(types.RelationshipTypeChild, "l1", "l2")),
			line("l1", "Plan Price", 0.1, planIDs),
			line("l2", "Basic 20", 0.2, basicIDs),
			withRels(bbox(blk("tbl", types.BlockTypeTable, 1), 0.1, 0.1, 0.8, 0.2), rel(types.RelationshipTypeChild, "c1", "c2", "c3", "c4")),
			cellBlk("c1", 1, 1, 1, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, planIDs[0]),
			cellBlk("c2", 1, 1, 2, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, planIDs[1]),
			cellBlk("c3", 1, 2, 1, 1, 1, nil, basicIDs[0]),
			cellBlk("c4", 1, 2, 2, 1, 1, nil, basicIDs[1]),
		}
		blocks = append(blocks, planWords...)
		blocks = append(blocks, basicWords...)
		res, err := decodeBlocks(t, 1, blocks)
		require.NoError(t, err)
		page := res.Pages[1]
		require.Equal(t, "Plan: Basic | Price: 20", page.Text)
		require.False(t, page.Partial)
	})

	t.Run("a table with header and data rows reads as before", func(t *testing.T) {
		blocks := []types.Block{
			withRels(blk("tbl", types.BlockTypeTable, 1), rel(types.RelationshipTypeChild, "c1", "c2", "c3", "c4")),
			cellBlk("c1", 1, 1, 1, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w1"),
			cellBlk("c2", 1, 1, 2, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w2"),
			cellBlk("c3", 1, 2, 1, 1, 1, nil, "w3"),
			cellBlk("c4", 1, 2, 2, 1, 1, nil, "w4"),
			blkText("w1", types.BlockTypeWord, 1, "Plan"),
			blkText("w2", types.BlockTypeWord, 1, "Price"),
			blkText("w3", types.BlockTypeWord, 1, "Basic"),
			blkText("w4", types.BlockTypeWord, 1, "20"),
		}
		res, err := decodeBlocks(t, 1, blocks)
		require.NoError(t, err)
		require.Equal(t, "Plan: Basic | Price: 20", res.Pages[1].Text)
	})
}
