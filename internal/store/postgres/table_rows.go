package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// rowRightsAge is how long the answer about the rights on the row numbers holds, so that a new
// grant or a revoked one counts without a restart, and hardly any query needs a statement for it.
const rowRightsAge = time.Minute

// rowRights tells which row numbers of tables a login may read and write. A login with rights on single
// columns does not get those of migration 057 by an update, and has to keep its queries.
type rowRights struct {
	documents bool // the number of rows of a document
	hits      bool // that number and the rows of a chunk
	writes    bool // may store both
	// lines and lineWrites tell the same about the line of its sheet that a chunk of a workbook has.
	lines, lineWrites bool
	until             time.Time
}

// warnUnreadableRows names a missing right once, not in every query.
var warnUnreadableRows sync.Once

// tableRowRights reads the rights of the login from the catalog, or returns what it read less than
// a minute ago. A caller inside a transaction passes it, because a pool can have no other connection.
func (p *Pool) tableRowRights(ctx context.Context, source evidenceQueryer) (rowRights, error) {
	if known := p.rowRights.Load(); known != nil && time.Now().Before(known.until) {
		return *known, nil
	}
	rows, err := source.Query(ctx, `
SELECT count(*) FILTER (WHERE NOT line)=3,count(*) FILTER (WHERE line)=2,
	COALESCE(bool_and(reads) FILTER (WHERE attname='table_rows'),false),
	COALESCE(bool_and(reads) FILTER (WHERE NOT line),false),
	COALESCE(bool_and(writes) FILTER (WHERE NOT line),false),
	COALESCE(bool_and(reads) FILTER (WHERE line),false),
	COALESCE(bool_and(reads AND writes) FILTER (WHERE line),false)
FROM (SELECT attname,attname LIKE 'sheet%' AS line,has_column_privilege(attrelid,attnum,'SELECT') AS reads,
	has_column_privilege(attrelid,attnum,CASE attname WHEN 'table_rows' THEN 'UPDATE' ELSE 'INSERT' END) AS writes
FROM pg_attribute WHERE NOT attisdropped AND (attrelid=to_regclass('documents') AND attname='table_rows'
	OR attrelid=to_regclass('chunks') AND attname IN ('table_row_first','table_row_last','sheet_line','sheet_line_chunk'))) c`)
	if err != nil {
		return rowRights{}, fmt.Errorf("postgres: read the rights on row numbers: %w", err)
	}
	var migrated, withLines bool
	rights := rowRights{until: time.Now().Add(rowRightsAge)}
	if _, err = pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (struct{}, error) {
		return struct{}{}, row.Scan(&migrated, &withLines, &rights.documents, &rights.hits, &rights.writes, &rights.lines, &rights.lineWrites)
	}); err != nil {
		return rowRights{}, fmt.Errorf("postgres: read the rights on row numbers: %w", err)
	}
	if !migrated {
		return rowRights{}, nil // The migration can follow at any moment.
	}
	if !rights.hits {
		warnUnreadableRows.Do(func() {
			slog.WarnContext(ctx, "answers have no row numbers of tables, because the login lacks SELECT (table_rows) on documents or SELECT (table_row_first, table_row_last) on chunks")
		})
	}
	if !withLines {
		rights.lines, rights.lineWrites = false, false
		return rights, nil
	}
	if !rights.lines {
		warnWithoutSheetLines(ctx)
	}
	p.rowRights.Store(&rights)
	return rights, nil
}

// documentRowsColumn selects the number of rows of a table, or nothing without the right to read it.
func (r rowRights) documentRowsColumn(column string) string {
	if r.documents {
		return column
	}
	return "NULL::integer"
}
