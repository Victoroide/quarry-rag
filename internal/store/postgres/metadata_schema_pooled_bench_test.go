package postgres

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
)

// BenchmarkPooledSchemaCheck measures one pooled round trip without and with
// the schema binding, whose per-acquisition check adds one statement.
func BenchmarkPooledSchemaCheck(b *testing.B) {
	dsn := pgtest.Start(b)
	admin, err := NewClient(b.Context(), dsn)
	if err != nil {
		b.Fatalf("connect postgres: %v", err)
	}
	b.Cleanup(admin.Pool.Close)
	if _, err = admin.Pool.Exec(b.Context(), `CREATE SCHEMA bench_corpus`); err != nil {
		b.Fatalf("create schema: %v", err)
	}
	for _, mode := range []struct{ name, schema string }{{"unset", ""}, {"set", "bench_corpus"}} {
		b.Run(mode.name, func(b *testing.B) {
			client, clientErr := NewClientWithSchema(b.Context(), dsn, mode.schema, noLivenessPing)
			if clientErr != nil {
				b.Fatalf("connect postgres: %v", clientErr)
			}
			b.Cleanup(client.Pool.Close)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				var one int
				if scanErr := client.Pool.QueryRow(b.Context(), `SELECT 1`).Scan(&one); scanErr != nil {
					b.Fatalf("query: %v", scanErr)
				}
			}
		})
	}
}
