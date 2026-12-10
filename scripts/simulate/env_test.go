package main

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type envFileValueCase struct {
	name      string
	input     string
	wantValue string
	wantFound bool
	wantErr   string
}

func envFileValueCases() []envFileValueCase {
	uri := fixtureURIDSN(unreachablePort, "")
	keywordWithQuotes := "host=" + fixtureHost + " port=" + unreachablePort + " user=fixture password='a " + fixturePassword + "' dbname=" + fixtureDatabase
	return []envFileValueCase{
		{
			name:      "plain",
			input:     "DATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "double_quoted",
			input:     "DATABASE_URL=\"" + uri + "\"\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "single_quoted",
			input:     "DATABASE_URL='" + uri + "'\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "export_space",
			input:     "export DATABASE_URL=\"" + uri + "\"\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "export_tab",
			input:     "export\tDATABASE_URL='" + uri + "'\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "export_mixed_whitespace",
			input:     "export \t DATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "crlf",
			input:     "OTHER=1\r\nDATABASE_URL=\"" + uri + "\"\r\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "comments_and_blank_lines",
			input:     "\n# DATABASE_URL=ignored\n  # another comment\n\n  DATABASE_URL=\"" + uri + "\"  \n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "prefix_and_suffix_collisions_ignored",
			input:     "DATABASE_URL_OLD=old\nXDATABASE_URL=other\nexport_DATABASE_URL=extra\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "only_other_keys",
			input:     "DATABASE_URL_OLD=" + uri + "\nXDATABASE_URL=" + uri + "\nNO_EQUALS_LINE\n",
			wantValue: "",
			wantFound: false,
		},
		{
			name:      "unrelated_key_invalid_syntax_ignored",
			input:     "OTHER=\"unmatched\nBAD=$EXPANDED\nDATABASE_URL=\"" + uri + "\"\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "empty_file",
			input:     "",
			wantValue: "",
			wantFound: false,
		},
		{
			name:      "empty_unquoted",
			input:     "DATABASE_URL=\n",
			wantValue: "",
			wantFound: true,
		},
		{
			name:      "empty_double_quoted",
			input:     "DATABASE_URL=\"\"\n",
			wantValue: "",
			wantFound: true,
		},
		{
			name:      "empty_single_quoted",
			input:     "DATABASE_URL=''\n",
			wantValue: "",
			wantFound: true,
		},
		{
			name:      "unquoted_keyword_with_inner_quotes",
			input:     "DATABASE_URL=" + keywordWithQuotes + "\n",
			wantValue: keywordWithQuotes,
			wantFound: true,
		},
		{
			name:      "trailing_quote_only_passed_unchanged",
			input:     "DATABASE_URL=" + uri + "\"\n",
			wantValue: uri + "\"",
			wantFound: true,
		},
		{
			name:      "inner_double_quote_after_outer_pair_removed",
			input:     "DATABASE_URL=\"a\"b\"\n",
			wantValue: "a\"b",
			wantFound: true,
		},
		{
			name:      "inner_single_quote_after_outer_pair_removed",
			input:     "DATABASE_URL='a'b'\n",
			wantValue: "a'b",
			wantFound: true,
		},
		{
			name:      "single_quoted_keeps_dollar_and_backslash",
			input:     "DATABASE_URL='" + uri + "$VAR\\n'\n",
			wantValue: uri + "$VAR\\n",
			wantFound: true,
		},
		{
			name:      "double_quoted_keeps_hash_after_space",
			input:     "DATABASE_URL=\"" + uri + " # kept\"\n",
			wantValue: uri + " # kept",
			wantFound: true,
		},
		{
			name:      "single_quoted_keeps_hash_after_tab",
			input:     "DATABASE_URL='" + uri + "\t# kept'\n",
			wantValue: uri + "\t# kept",
			wantFound: true,
		},
		{
			name:      "unquoted_hash_without_preceding_space_kept",
			input:     "DATABASE_URL=" + uri + "#kept\n",
			wantValue: uri + "#kept",
			wantFound: true,
		},
		{
			name:    "duplicate_key",
			input:   "OTHER=1\nDATABASE_URL=\"" + uri + "\"\nOTHER_TWO=2\nexport DATABASE_URL='" + uri + "'\n",
			wantErr: "line 4: DATABASE_URL is defined again (first on line 2)",
		},
		{
			name:    "duplicate_after_empty_definition",
			input:   "DATABASE_URL=\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 2: DATABASE_URL is defined again (first on line 1)",
		},
		{
			name:    "unmatched_leading_double_quote",
			input:   "DATABASE_URL=\"" + uri + "\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "unmatched_leading_single_quote",
			input:   "DATABASE_URL='" + uri + "\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "mismatched_double_then_single_quote",
			input:   "DATABASE_URL=\"" + uri + "'\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "mismatched_single_then_double_quote",
			input:   "DATABASE_URL='" + uri + "\"\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "lone_double_quote",
			input:   "OTHER=" + fixturePassword + "\nDATABASE_URL=\"\n",
			wantErr: "line 2: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "lone_single_quote",
			input:   "OTHER=" + fixturePassword + "\nDATABASE_URL='\n",
			wantErr: "line 2: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "quoted_value_followed_by_comment",
			input:   "DATABASE_URL=\"" + uri + "\" # comment\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "unquoted_dollar",
			input:   "DATABASE_URL=" + uri + "$ENV\n",
			wantErr: `line 1: DATABASE_URL contains $ or \, which env files expand; use single quotes`,
		},
		{
			name:    "unquoted_backslash",
			input:   "DATABASE_URL=" + uri + "\\x\n",
			wantErr: `line 1: DATABASE_URL contains $ or \, which env files expand; use single quotes`,
		},
		{
			name:    "double_quoted_dollar",
			input:   "DATABASE_URL=\"" + uri + "${ENV}\"\n",
			wantErr: `line 1: DATABASE_URL contains $ or \, which env files expand; use single quotes`,
		},
		{
			name:    "double_quoted_backslash",
			input:   "DATABASE_URL=\"" + uri + "\\\"\n",
			wantErr: `line 1: DATABASE_URL contains $ or \, which env files expand; use single quotes`,
		},
		{
			name:    "unquoted_inline_space_comment",
			input:   "DATABASE_URL=" + uri + " # comment\n",
			wantErr: "line 1: DATABASE_URL has an inline comment",
		},
		{
			name:    "unquoted_inline_tab_comment",
			input:   "DATABASE_URL=" + uri + "\t# comment\n",
			wantErr: "line 1: DATABASE_URL has an inline comment",
		},
		{
			name:    "space_before_equals",
			input:   "DATABASE_URL =" + uri + "\n",
			wantErr: "line 1: remove the spaces around DATABASE_URL=",
		},
		{
			name:    "spaces_around_equals",
			input:   "DATABASE_URL = " + uri + "\n",
			wantErr: "line 1: remove the spaces around DATABASE_URL=",
		},
		{
			name:    "tab_before_equals",
			input:   "DATABASE_URL\t=" + uri + "\n",
			wantErr: "line 1: remove the spaces around DATABASE_URL=",
		},
		{
			name:    "export_space_before_equals",
			input:   "export DATABASE_URL =" + uri + "\n",
			wantErr: "line 1: remove the spaces around DATABASE_URL=",
		},
		{
			name:    "space_after_equals",
			input:   "DATABASE_URL= " + uri + "\n",
			wantErr: "line 1: DATABASE_URL has a space after =",
		},
		{
			name:    "tab_after_equals",
			input:   "DATABASE_URL=\t\"" + uri + "\"\n",
			wantErr: "line 1: DATABASE_URL has a space after =",
		},
	}
}

func TestEnvFileValue(t *testing.T) {
	for _, tc := range envFileValueCases() {
		t.Run(tc.name, func(t *testing.T) {
			got, found, err := envFileValue([]byte(tc.input), "DATABASE_URL")
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.False(t, found)
				require.Empty(t, got)
				require.NotContains(t, err.Error(), fixturePassword)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantFound, found)
			require.Equal(t, tc.wantValue, got)
		})
	}
}

var envFileErrorPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^line [1-9]\d*: remove the spaces around DATABASE_URL=$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL is defined again \(first on line [1-9]\d*\)$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL has a space after =$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL has an unmatched quote$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL contains \$ or \\, which env files expand; use single quotes$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL has an inline comment$`),
}

func requireKnownEnvFileError(t *testing.T, err error) {
	t.Helper()
	msg := err.Error()
	for _, pattern := range envFileErrorPatterns {
		if pattern.MatchString(msg) {
			return
		}
	}
	t.Fatalf("error %q did not match any fixed format", msg)
}

func FuzzEnvFileValue(f *testing.F) {
	for _, tc := range envFileValueCases() {
		f.Add(tc.input)
		if tc.wantValue != "" {
			f.Add(tc.wantValue)
		}
	}
	for _, extra := range []string{
		"",
		"value",
		"\"value\"",
		"'value'",
		"value # comment",
		"value\t# comment",
		"$VAR",
		`a\b`,
		"  padded  ",
		"line1\r\nline2",
	} {
		f.Add(extra)
	}

	f.Fuzz(func(t *testing.T, input string) {
		for _, candidate := range []string{input, "DATABASE_URL=" + input} {
			val1, found1, err1 := envFileValue([]byte(candidate), "DATABASE_URL")
			val2, found2, err2 := envFileValue([]byte(candidate), "DATABASE_URL")
			require.Equal(t, val1, val2)
			require.Equal(t, found1, found2)
			if err1 != nil {
				require.Error(t, err2)
				require.Equal(t, err1.Error(), err2.Error())
				require.False(t, found1)
				require.Empty(t, val1)
				requireKnownEnvFileError(t, err1)
			} else {
				require.NoError(t, err2)
			}
		}

		if !strings.ContainsAny(input, "'\"$\\#\r\n") && strings.TrimSpace(input) == input {
			for _, line := range []string{
				"DATABASE_URL=" + input,
				"DATABASE_URL=\"" + input + "\"",
				"DATABASE_URL='" + input + "'",
			} {
				val, found, err := envFileValue([]byte(line), "DATABASE_URL")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, input, val)
			}
		}

		if !strings.ContainsAny(input, "'\r\n") {
			val, found, err := envFileValue([]byte("DATABASE_URL='"+input+"'"), "DATABASE_URL")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, input, val)
		}
	})
}
