package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
)

const sheetLineGrant = "GRANT SELECT (sheet_line, sheet_line_chunk), INSERT (sheet_line, sheet_line_chunk) ON chunks"

// ErrSheetLinesDenied means that the login may not read which chunks have the line of their sheet
// in their vectors. Without it, nothing can make such a vector again.
var ErrSheetLinesDenied = errors.New("the login needs SELECT (sheet_line, sheet_line_chunk) on chunks")

// warnSheetLines names a missing right once, not for every upload and query.
var warnSheetLines sync.Once

func warnWithoutSheetLines(ctx context.Context) {
	warnSheetLines.Do(func() {
		slog.WarnContext(ctx, "workbooks are stored or shown without the sheet and the titles of their tables, because the login may not read and write them; the owner of the metadata schema allows it with "+sheetLineGrant)
	})
}

// MayStoreSheetLines tells whether the login can store the lines of sheets. An upload without the
// right goes on without them, because nobody has to ask for the lines.
func (c *Client) MayStoreSheetLines(ctx context.Context) (bool, error) {
	rights, err := c.Pool.tableRowRights(ctx, c.Pool)
	if err != nil {
		return false, err
	}
	if !rights.lineWrites {
		warnWithoutSheetLines(ctx)
	}
	return rights.lineWrites, nil
}

// sheetLineError names the right that a login with rights on single columns lacks after an update, or the
// migration that a command needs which runs before the first server of its release.
func sheetLineError(err error) error {
	switch {
	case deniedOn(err, "chunks"):
		return fmt.Errorf("%w: %w", ErrSheetLinesDenied, err)
	case hasSQLState(err, sqlStateUndefinedColumn):
		return fmt.Errorf("the database lacks migration 060, which a server of this release applies at its start: %w", err)
	}
	return err
}

// sheetLine returns the line in the columns of a chunk, or nil without one.
func sheetLine(text *string, chunk *int) *domain.SheetLine {
	if text == nil || chunk == nil {
		return nil
	}
	return &domain.SheetLine{Text: *text, Chunk: *chunk}
}

// SheetLineChunks returns, for each given chunk with a line of its sheet, the chunk that holds the
// sheet and the titles alone. A login that may not read the lines gets none, as before migration 060.
func (c *Client) SheetLineChunks(ctx context.Context, ids []string) (map[string]string, error) {
	rights, err := c.Pool.tableRowRights(ctx, c.Pool)
	if err != nil || !rights.lines {
		return nil, err
	}
	rows, err := c.Pool.Query(ctx, `SELECT replace(c.id::text,'-',''),replace(h.id::text,'-','')
		FROM unnest($1::text[]) k(id) JOIN chunks c ON c.id=CASE WHEN k.id~'^[0-9a-f]{32}$' THEN k.id::uuid END
		JOIN chunks h ON h.document_id=c.document_id AND h.chunk_index=c.sheet_line_chunk
		WHERE c.sheet_line IS NOT NULL`, ids)
	if err != nil {
		return nil, fmt.Errorf("postgres: find the chunks with the lines of sheets: %w", err)
	}
	heads := make(map[string]string)
	var id, head string
	if _, err = pgx.ForEachRow(rows, []any{&id, &head}, func() error {
		heads[id] = head
		return nil
	}); err != nil {
		return nil, fmt.Errorf("postgres: find the chunks with the lines of sheets: %w", err)
	}
	return heads, nil
}
