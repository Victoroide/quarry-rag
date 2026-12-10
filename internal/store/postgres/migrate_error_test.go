package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestMigrationStepErrorExplainsContention(t *testing.T) {
	pg := func(code, message string) *pgconn.PgError {
		return &pgconn.PgError{Severity: "ERROR", Code: code, Message: message}
	}
	for _, step := range []string{"prepare", "apply"} {
		t.Run(step, func(t *testing.T) {
			hint := step + " migration 048: pause conflicting metadata activity, then rerun migrations as the metadata schema owner: "
			plain := step + " migration 048: "
			for _, tc := range []struct {
				name   string
				err    error
				prefix string
			}{
				{"deadlock", pg("40P01", "deadlock detected"), hint},
				{"lock timeout", pg("55P03", "canceling statement due to lock timeout"), hint},
				{"wrapped deadlock", fmt.Errorf("exec: %w", pg("40P01", "deadlock detected")), hint},
				{"wrapped lock timeout", fmt.Errorf("exec: %w", pg("55P03", "canceling statement due to lock timeout")), hint},
				{"privilege", pg("42501", "must be owner of function"), plain},
				{"serialization", pg("40001", "could not serialize access"), plain},
				{"statement canceled", pg("57014", "canceling statement due to user request"), plain},
				{"context canceled", context.Canceled, plain},
				{"deadline exceeded", context.DeadlineExceeded, plain},
				{"plain error", errors.New("connection reset"), plain},
			} {
				t.Run(tc.name, func(t *testing.T) {
					got := migrationStepError(step, 48, tc.err)
					require.EqualError(t, got, tc.prefix+tc.err.Error())
					require.ErrorIs(t, got, tc.err)
					var original, wrapped *pgconn.PgError
					if errors.As(tc.err, &original) {
						require.ErrorAs(t, got, &wrapped)
						require.Same(t, original, wrapped)
					}
				})
			}
		})
	}
}
