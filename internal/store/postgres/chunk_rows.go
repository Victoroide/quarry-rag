package postgres

import (
	"context"
	"maps"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
)

// replaceChunkRows writes the chunks of a document in place of its earlier ones.
// The caller holds the row lock of the document.
func replaceChunkRows(ctx context.Context, tx pgx.Tx, id domain.DocumentID, chunks []domain.Chunk) error {
	if _, err := tx.Exec(ctx, `DELETE FROM chunks WHERE document_id=$1`, string(id)); err != nil {
		return err
	}
	batch := &pgx.Batch{}
	for _, ch := range chunks {
		marks := encodeSourceLineBoundaries(ch.Text, ch.SourceLineBoundaries)
		if marks == nil {
			batch.Queue(`INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,$3,$4,$5)`, string(ch.ID), string(id), ch.Index, ch.Text, ch.TokenCount)
		} else {
			batch.Queue(`INSERT INTO chunks(id,document_id,chunk_index,text,token_count,source_line_boundaries) VALUES($1,$2,$3,$4,$5,$6)`, string(ch.ID), string(id), ch.Index, ch.Text, ch.TokenCount, marks)
		}
	}
	return tx.SendBatch(ctx, batch).Close()
}

// replaceVectorRows writes the vectors of a document in place of its earlier ones
// in the active vector table, and their words if this process stores them.
func (c *Client) replaceVectorRows(ctx context.Context, tx pgx.Tx, id domain.DocumentID, docType, collection string, chunks []domain.Chunk) error {
	table := c.vectorTargetTable()
	if _, err := tx.Exec(ctx, `DELETE FROM `+pgx.Identifier{table}.Sanitize()+` WHERE document_id=$1`, string(id)); err != nil {
		return err
	}
	vectors := make([]domain.Chunk, len(chunks))
	for i, ch := range chunks {
		ch.DocumentID = id
		ch.Metadata = maps.Clone(ch.Metadata)
		if ch.Metadata == nil {
			ch.Metadata = make(map[string]any)
		}
		ch.Metadata["doc_type"] = docType
		ch.Metadata["collection"] = collection
		vectors[i] = ch
	}
	if err := insertVectors(ctx, tx, table, vectors, int(c.vectorDimensions.Load())); err != nil {
		return err
	}
	if words := c.chunkWords.Load(); words != nil {
		return words.insert(ctx, tx, vectors)
	}
	return nil
}
