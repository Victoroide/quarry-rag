package postgres

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

var fuzzForbiddenKeywords = []string{
	"file",
	"sslrootcert",
	"sslcert",
	"sslkey",
	"service",
	"sslpassword",
}

func containsForbiddenConfigKeyword(dsn string) bool {
	if hasForbiddenKeyword(dsn) {
		return true
	}
	if unescaped, err := url.QueryUnescape(dsn); err == nil && unescaped != dsn && hasForbiddenKeyword(unescaped) {
		return true
	}
	return false
}

func hasForbiddenKeyword(s string) bool {
	lower := strings.ToLower(s)
	for _, kw := range fuzzForbiddenKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func FuzzConfigurationErrorOmitsConnectionValues(f *testing.F) {
	isolatePostgresEnv(f)

	allowed := make(map[string]struct{}, len(parseFailures)+1)
	allowed[configErrorPrefix+invalidConfigDetail] = struct{}{}
	for _, failure := range parseFailures {
		allowed[configErrorPrefix+"invalid "+failure.setting] = struct{}{}
	}

	tmpDir := f.TempDir()
	for _, tc := range configErrorCases(tmpDir, filepath.Join(tmpDir, "pg_service.conf")) {
		f.Add(tc.dsn)
	}

	f.Fuzz(func(t *testing.T, dsn string) {
		if containsForbiddenConfigKeyword(dsn) {
			t.Skip()
		}
		_, err := poolConfig(dsn)
		if err == nil {
			return
		}
		sanitized := configurationError(err)
		_, ok := allowed[sanitized.Error()]
		require.True(t, ok, "unexpected configuration error text: %q", sanitized.Error())
		require.ErrorIs(t, sanitized, ErrInvalidConfig)
		var parseErr *pgconn.ParseConfigError
		require.NotErrorAs(t, sanitized, &parseErr)
	})
}
