package postgres

import (
	"context"
	"fmt"
	"maps"
	"slices"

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
		switch {
		case ch.SheetLine != nil && ch.TableRows != nil:
			batch.Queue(`INSERT INTO chunks(id,document_id,chunk_index,text,token_count,table_row_first,table_row_last,sheet_line,sheet_line_chunk) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
				string(ch.ID), string(id), ch.Index, ch.Text, ch.TokenCount, ch.TableRows.First, ch.TableRows.Last, ch.SheetLine.Text, ch.SheetLine.Chunk)
		case ch.SheetLine != nil:
			return fmt.Errorf("chunk %d has the line of a sheet, but no rows", ch.Index)
		case ch.TableRows != nil:
			batch.Queue(`INSERT INTO chunks(id,document_id,chunk_index,text,token_count,table_row_first,table_row_last) VALUES($1,$2,$3,$4,$5,$6,$7)`,
				string(ch.ID), string(id), ch.Index, ch.Text, ch.TokenCount, ch.TableRows.First, ch.TableRows.Last)
		default:
			batch.Queue(`INSERT INTO chunks(id,document_id,chunk_index,text,token_count) VALUES($1,$2,$3,$4,$5)`, string(ch.ID), string(id), ch.Index, ch.Text, ch.TokenCount)
		}
	}
	return tx.SendBatch(ctx, batch).Close()
}

// setTableRows adds the number of rows of a table to an update of its document: the assignment and
// its argument. The last chunk with rows ends with the last one. Another document never has a number, so its
// update does not name the column, and only tables need the right to write it.
func setTableRows(chunks []domain.Chunk, args ...any) (assignment string, all []any) {
	for _, chunk := range slices.Backward(chunks) {
		if chunk.TableRows != nil { // Lines of a workbook without a table can follow.
			args = append(args, chunk.TableRows.Last)
			return fmt.Sprintf(",table_rows=$%d", len(args)), args
		}
	}
	return "", args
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
