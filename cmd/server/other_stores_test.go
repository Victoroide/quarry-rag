package main

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckNamesOtherStoresBeforeTheFirstStart(t *testing.T) {
	const empty = "warning  database   no tables yet; the server makes them at its first start"
	for name, tc := range map[string]struct {
		applied int
		others  []string
		err     error
		want    string
	}{
		"one":        {0, []string{"public"}, nil, empty + ". But the schema public holds documents; to use them, set DATABASE_SCHEMA before the start"},
		"two":        {0, []string{"public", "a\x1b[2Jb"}, nil, empty + ". But the schemas public and a[2Jb hold documents; to use them, set DATABASE_SCHEMA before the start"},
		"none":       {0, nil, nil, empty},
		"a fault":    {0, nil, errors.New("permission denied"), empty},
		"has tables": {59, []string{"public"}, nil, "ok       database   schema 059"},
	} {
		t.Run(name, func(t *testing.T) {
			checkSettings(t, newStandIn(t), nil)
			db := healthyDatabase()
			db.applied, db.others, db.othersErr = tc.applied, tc.others, tc.err
			status, lines := report(t, testDeps(db))
			require.Zero(t, status)
			require.Equal(t, tc.want, find(t, lines, "database"))
		})
	}
}
