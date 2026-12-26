package main

import "context"

// otherStores is the end of the line about a database without tables, or empty.
func otherStores(ctx context.Context, db setupDatabase) string {
	schemas, err := db.OtherStores(ctx)
	if err != nil || len(schemas) == 0 {
		return ""
	}
	names := make([]string, len(schemas))
	for i, schema := range schemas {
		names[i] = printable(schema)
	}
	which := "the schema " + names[0] + " holds"
	if len(names) > 1 {
		which = "the schemas " + enumerate(names) + " hold"
	}
	return ". But " + which + " documents; to use them, set DATABASE_SCHEMA before the start"
}
