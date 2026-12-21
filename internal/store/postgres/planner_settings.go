package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// stopEarly makes the next statements of tx stop as soon as they reach their
// LIMIT. The planner underestimates how many documents a principal can read,
// so by default it hashes or scans every readable row before it returns the
// first one. With these settings it follows the indexes row by row instead.
// serial also rules out parallel workers, whose start costs more than a
// statement that ends at its first row.
//
// The settings end with tx, or with the savepoint that contains them. They
// suit only statements that can end at their LIMIT, never ranking.
func stopEarly(ctx context.Context, tx pgx.Tx, serial bool) error {
	statement := `SELECT set_config('enable_hashjoin','off',true), set_config('enable_mergejoin','off',true),
 set_config('enable_seqscan','off',true), set_config('jit','off',true)`
	if serial {
		statement += `, set_config('max_parallel_workers_per_gather','0',true)`
	}
	_, err := tx.Exec(ctx, statement)
	return err
}
