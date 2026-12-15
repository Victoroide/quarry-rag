package postgres

import (
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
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

// maxSettingNameFuzzInput keeps parsing cheap; longer inputs add no new syntax.
const maxSettingNameFuzzInput = 1024

var (
	otherSchemePrefix = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
	// settingNameGrammar restates the accepted names independently of
	// validSettingName: identifier components joined by dots, where a
	// component starts with a letter, underscore or non-ASCII character and
	// continues with those, digits or a dollar sign.
	settingNameGrammar = regexp.MustCompile(`^[A-Za-z_\x{80}-\x{10FFFF}][A-Za-z0-9_$\x{80}-\x{10FFFF}]*(\.[A-Za-z_\x{80}-\x{10FFFF}][A-Za-z0-9_$\x{80}-\x{10FFFF}]*)*$`)
)

// FuzzConnectionStringSettingNames checks that a connection string with a
// scheme other than postgres or postgresql never yields settings that pass
// the name check, and that every name that passes the check is a valid one.
func FuzzConnectionStringSettingNames(f *testing.F) {
	isolatePostgresEnv(f)
	f.Add(schemeURI("Postgres", "sslmode=disable"))
	f.Add(schemeURI("POSTGRESQL", "sslmode=disable"))
	f.Add(schemeURI("postgress", "sslmode=disable"))
	f.Add(schemeURI("pg", "sslmode=disable"))
	f.Add(schemeURI("postgress", ""))
	f.Add(schemeURI("postgres", "sslmode=disable&Foo%20Bar=1"))
	f.Add(keywordConfigDSN("1abc=2"))
	f.Add(keywordConfigDSN("application_name=a TimeZone=UTC options='-c work_mem=4MB' my.custom=1"))
	f.Add(schemeURI("postgres", "sslmode=disable&a$b=1&_pq_.x=1&x.y$=1"))
	f.Add("HOST=h")
	f.Add("postgres://h/d?Password=x")
	f.Add("postgres://h/d?SSL=true")
	f.Add("TimeZone=UTC timezone=X")
	f.Add("Statement_Timeout=1")
	f.Add("SEARCH_PATH=x")
	f.Add("CLIENT_ENCODING=LATIN1")

	f.Fuzz(func(t *testing.T, dsn string) {
		if len(dsn) > maxSettingNameFuzzInput || containsForbiddenConfigKeyword(dsn) {
			t.Skip()
		}
		config, err := poolConfig(dsn)
		if err != nil {
			return
		}
		checked := checkSettingNames(config.ConnConfig.RuntimeParams)
		expected := expectedSettingNameError(config.ConnConfig.RuntimeParams)
		if expected == "" {
			require.NoError(t, checked, "accepted names were rejected: %q", sortedNames(config.ConnConfig.RuntimeParams))
		} else {
			require.Error(t, checked, "names passed the check but should fail with %q: %q", expected, sortedNames(config.ConnConfig.RuntimeParams))
			require.EqualError(t, checked, expected)
			require.ErrorIs(t, checked, ErrInvalidConfig)
		}
		if otherSchemePrefix.MatchString(dsn) && !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
			require.Error(t, checked, "a connection string with another scheme produced valid settings")
		}
	})
}

// foldASCII lowercases A-Z only, restated here so the oracle does not depend
// on the production helper.
func foldASCII(name string) string {
	folded := []byte(name)
	for i, c := range folded {
		if c >= 'A' && c <= 'Z' {
			folded[i] = c + ('a' - 'A')
		}
	}
	return string(folded)
}

func sortedNames(params map[string]string) []string {
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// expectedSettingNameError recomputes which rule must fire for the given
// names, in priority order: an invalid identifier, a wrong-case connection
// keyword, a wrong-case service setting, then two spellings of one setting.
// It returns the empty string when every name must be accepted.
func expectedSettingNameError(params map[string]string) string {
	for name := range params {
		if !settingNameGrammar.MatchString(name) {
			return invalidSettingNameError
		}
	}
	var wrongService, repeated bool
	seen := make(map[string]struct{}, len(params))
	for name := range params {
		lower := foldASCII(name)
		if lower != name {
			if _, ok := connectionKeywords[lower]; ok {
				return wrongCaseKeywordError
			}
			if lower == "statement_timeout" || lower == "client_encoding" || lower == "search_path" {
				wrongService = true
			}
		}
		if _, ok := seen[lower]; ok {
			repeated = true
		}
		seen[lower] = struct{}{}
	}
	switch {
	case wrongService:
		return wrongCaseServiceError
	case repeated:
		return repeatedSettingError
	}
	return ""
}
