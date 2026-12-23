package ocr

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/textract"
	"github.com/aws/aws-sdk-go-v2/service/textract/types"
	"github.com/stretchr/testify/require"
)

func TestDecodeChargesEveryUnitOfWork(t *testing.T) {
	merged := cellBlk("m", 1, 2, 1, 1, 2, nil, "c3", "c4")
	merged.BlockType = types.BlockTypeMergedCell
	g := newAnalysisGraph(1, defaultLayoutBounds())
	require.NoError(t, g.addResponse(&textract.GetDocumentAnalysisOutput{JobStatus: types.JobStatusSucceeded, Blocks: []types.Block{
		withRels(blk("text", types.BlockTypeLayoutText, 1), rel(types.RelationshipTypeChild, "line", "loose")),
		withRels(blk("line", types.BlockTypeLine, 1), rel(types.RelationshipTypeChild, "w1"), rel(types.RelationshipTypeValue)),
		blkText("w1", types.BlockTypeWord, 1, "one"), blkText("loose", types.BlockTypeWord, 1, "two"),
		withRels(blk("list", types.BlockTypeLayoutList, 1), rel(types.RelationshipTypeChild, "item")),
		blkText("item", types.BlockTypeLine, 1, "item"),
		bbox(blk("lt", types.BlockTypeLayoutTable, 1), 0.5, 0.1, 0.8, 0.2),
		withRels(blk("lt2", types.BlockTypeLayoutTable, 1), rel(types.RelationshipTypeTable, "t2")),
		withRels(blk("t2", types.BlockTypeTable, 1), rel(types.RelationshipTypeChild, "d1")),
		cellBlk("d1", 1, 1, 1, 1, 1, nil, "w6"), blkText("w6", types.BlockTypeWord, 1, "six"),
		withRels(bbox(blk("t", types.BlockTypeTable, 1), 0.5, 0.1, 0.8, 0.2), rel(types.RelationshipTypeTableTitle, "title"), rel(types.RelationshipTypeMergedCell, "m"), rel(types.RelationshipTypeChild, "c1", "c2", "c3", "c4")),
		blkText("title", types.BlockTypeLine, 1, "title"), merged,
		cellBlk("c1", 1, 1, 1, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w2"), cellBlk("c2", 1, 1, 2, 1, 1, []types.EntityType{types.EntityTypeColumnHeader}, "w3"),
		cellBlk("c3", 1, 2, 1, 1, 1, nil, "w4"), cellBlk("c4", 1, 2, 2, 1, 1, nil, "w5"),
		blkText("w2", types.BlockTypeWord, 1, "h1"), blkText("w3", types.BlockTypeWord, 1, "h2"), blkText("w4", types.BlockTypeWord, 1, "v1"), blkText("w5", types.BlockTypeWord, 1, "v2"),
		withRels(blk("free", types.BlockTypeLine, 1), rel(types.RelationshipTypeChild, "w7")), blkText("w7", types.BlockTypeWord, 1, strings.Repeat("z", 5)),
	}}))
	_, b, err := decodeCounted(t, g)
	require.NoError(t, err)
	require.Equal(t, []int{109, 105, 5, 5, 61}, []int{b.visits, b.textWork, b.gridWrites, b.tableCells, b.outputBytes})
}
