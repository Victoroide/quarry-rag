package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const (
	byteOrderMark  = "\ufeff"
	colonFormError = "line 1: replace DATABASE_URL: with DATABASE_URL="
	bareKeyError   = "line 1: DATABASE_URL has no ="
)

type envFileValueCase struct {
	name      string
	input     string
	wantValue string
	wantFound bool
	wantErr   string
	// forbid lists text from the input that an error must not repeat.
	forbid []string
}

const (
	keyCharError          = "a key has an unsupported character"
	exportNoKeyError      = "export has no key"
	spaceAfterEqualsError = "line 1: DATABASE_URL has a space after ="
)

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
			name:      "other_key_quote_spans_into_database_url",
			input:     "OTHER=\"unmatched\nBAD=$EXPANDED\nDATABASE_URL=\"" + uri + "\"\n",
			wantValue: "",
			wantFound: false,
		},
		{
			name:      "multi_line_other_colon_line",
			input:     "OTHER=\"first\nDATABASE_URL: x\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_bare_key_line",
			input:     "OTHER=\"first\nDATABASE_URL\n\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_duplicate_key_line",
			input:     "OTHER=\"first\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_single_quoted",
			input:     "OTHER='first\nDATABASE_URL=evil'\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_space_after_equals",
			input:     "OTHER= \"a\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_tab_after_equals",
			input:     "OTHER=\t\"a\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_colon_space",
			input:     "OTHER: \"a\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_space_colon",
			input:     "OTHER :\"a\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_export_space",
			input:     "export OTHER=\"a\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_export_tab",
			input:     "export\tOTHER=\"a\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_leading_spaces",
			input:     "  OTHER=\"a\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_crlf",
			input:     "OTHER=\"a\r\nDATABASE_URL=evil\"\r\nDATABASE_URL=" + uri + "\r\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_after_bom",
			input:     byteOrderMark + "OTHER=\"a\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_escaped_double_quote",
			input:     "OTHER=\"a\\\"\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "multi_line_other_escaped_single_quote",
			input:     "OTHER='a\\'\nDATABASE_URL=evil'\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "other_escaped_backslash_closes_quote",
			input:     "OTHER=\"a\\\\\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "statement_after_other_closing_quote",
			input:     "OTHER=\"a\nb\"DATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "comment_after_other_closing_quote",
			input:     "OTHER=\"a\nb\" # c\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "hash_line_inside_other_multi_line_quote",
			input:     "OTHER=\"a\n#DATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "only_inside_other_multi_line_quote",
			input:     "OTHER=\"a\nDATABASE_URL=" + uri + "\"",
			wantValue: "",
			wantFound: false,
		},
		{
			name:      "multi_line_other_last_line_without_newline",
			input:     "DATABASE_URL=" + uri + "\nOTHER=\"a\nb\"",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:    "unclosed_other_double_quote_after_target",
			input:   "DATABASE_URL=" + uri + "\nOTHER=\"a\n",
			wantErr: "line 2: a quoted value has no closing quote",
		},
		{
			name:    "unclosed_other_single_quote_with_double_quote",
			input:   "OTHER='a\"\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 1: a quoted value has no closing quote",
		},
		{
			name:      "other_mid_value_quote_not_quoted",
			input:     "OTHER=a\"b\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "other_backtick_not_quoted",
			input:     "OTHER=`a\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "other_empty_double_quoted",
			input:     "OTHER=\"\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "other_nel_before_quote",
			input:     "OTHER=\u0085\"a\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "other_nbsp_before_quote",
			input:     "OTHER=\u00a0\"a\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:    "error_line_after_multi_line_other",
			input:   "OTHER=\"a\nb\nc\"\nDATABASE_URL: x\n",
			wantErr: "line 4: replace DATABASE_URL: with DATABASE_URL=",
		},
		{
			name:    "duplicate_line_after_closing_quote_statement",
			input:   "OTHER=\"a\nb\"DATABASE_URL=" + uri + "\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 3: DATABASE_URL is defined again (first on line 2)",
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
			name:    "inner_double_quote_rejected",
			input:   "DATABASE_URL=\"a\"b\"\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:    "inner_single_quote_rejected",
			input:   "DATABASE_URL='a'b'\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:      "single_quoted_escaped_single_quote",
			input:     "DATABASE_URL='a\\'b'\n",
			wantValue: "a'b",
			wantFound: true,
		},
		{
			name:    "single_quoted_odd_trailing_backslash",
			input:   "DATABASE_URL='abc\\'\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
		},
		{
			name:      "single_quoted_even_trailing_backslashes",
			input:     "DATABASE_URL='abc\\\\'\n",
			wantValue: `abc\\`,
			wantFound: true,
		},
		{
			name:    "multi_line_target_double_quoted_rejected",
			input:   "DATABASE_URL=\"a\nb\"\n",
			wantErr: "line 1: DATABASE_URL has an unmatched quote",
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
		{
			name:      "bom_first_line",
			input:     byteOrderMark + "DATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "bom_crlf",
			input:     byteOrderMark + "DATABASE_URL=" + uri + "\r\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "bom_then_comment",
			input:     byteOrderMark + "# settings\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "bom_then_export",
			input:     byteOrderMark + "export DATABASE_URL='" + uri + "'\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:  "bom_only",
			input: byteOrderMark,
		},
		{
			name:    "double_bom_is_a_key_character",
			input:   byteOrderMark + byteOrderMark + "DATABASE_URL=" + uri + "\n",
			wantErr: "line 1: " + keyCharError,
			forbid:  []string{"DATABASE_URL"},
		},
		{
			name:    "mid_file_bom_is_a_key_character",
			input:   "OTHER=1\n" + byteOrderMark + "DATABASE_URL=" + uri + "\n",
			wantErr: "line 2: " + keyCharError,
			forbid:  []string{"DATABASE_URL"},
		},
		{
			name:    "bom_error_names_line_one",
			input:   byteOrderMark + "DATABASE_URL= " + uri + "\n",
			wantErr: "line 1: DATABASE_URL has a space after =",
		},
		{
			name:    "colon_space",
			input:   "DATABASE_URL: " + uri + "\n",
			wantErr: colonFormError,
		},
		{
			name:    "colon_no_space",
			input:   "DATABASE_URL:" + uri + "\n",
			wantErr: colonFormError,
		},
		{
			name:    "space_before_colon",
			input:   "DATABASE_URL : " + uri + "\n",
			wantErr: colonFormError,
		},
		{
			name:    "export_colon",
			input:   "export DATABASE_URL: " + uri + "\n",
			wantErr: colonFormError,
		},
		{
			name:    "bom_colon",
			input:   byteOrderMark + "DATABASE_URL: " + uri + "\n",
			wantErr: colonFormError,
		},
		{
			name:    "colon_then_equals",
			input:   "DATABASE_URL:=" + uri + "\n",
			wantErr: colonFormError,
		},
		{
			name:    "colon_empty",
			input:   "DATABASE_URL:\n",
			wantErr: colonFormError,
		},
		{
			name:    "colon_after_definition",
			input:   "DATABASE_URL=" + uri + "\nDATABASE_URL: " + uri + "\n",
			wantErr: "line 2: replace DATABASE_URL: with DATABASE_URL=",
		},
		{
			name:    "bare_key",
			input:   "DATABASE_URL\n",
			wantErr: bareKeyError,
		},
		{
			name:    "bare_key_trailing_space",
			input:   "DATABASE_URL  \t\n",
			wantErr: bareKeyError,
		},
		{
			name:    "export_bare_key",
			input:   "export DATABASE_URL\n",
			wantErr: bareKeyError,
		},
		{
			name:    "bare_key_crlf",
			input:   "DATABASE_URL\r\n",
			wantErr: bareKeyError,
		},
		{
			name:    "bom_bare_key",
			input:   byteOrderMark + "DATABASE_URL\n",
			wantErr: bareKeyError,
		},
		{
			name:    "bare_key_last_line_without_newline",
			input:   "OTHER=1\nDATABASE_URL",
			wantErr: "line 2: DATABASE_URL has no =",
		},
		{
			name:    "bare_key_after_definition",
			input:   "DATABASE_URL=" + uri + "\nDATABASE_URL\n",
			wantErr: "line 2: DATABASE_URL has no =",
		},
		{
			name:    "bare_key_with_comment",
			input:   "DATABASE_URL # set later\n",
			wantErr: "line 1: " + keyCharError,
			forbid:  []string{"set later"},
		},
		{
			name:      "other_key_colon_ignored",
			input:     "OTHER: x\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "longer_key_colon_ignored",
			input:     "DATABASE_URL_OLD: x\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "longer_bare_key_ignored",
			input:     "DATABASE_URL_OLD\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "commented_colon_ignored",
			input:     "# DATABASE_URL: x\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "colon_in_value_is_kept",
			input:     "DATABASE_URL=" + uri + "?options=a:b\n",
			wantValue: uri + "?options=a:b",
			wantFound: true,
		},
		{
			name:    "quote_after_closing_quote",
			input:   "OTHER=\"a\"\"b\nDATABASE_URL=evil\"\n",
			wantErr: "line 1: " + keyCharError,
			forbid:  []string{"evil", "OTHER"},
		},
		{
			name:    "text_and_quote_after_closing_quote",
			input:   "OTHER=\"a\"b\"\nDATABASE_URL=postgres://host/db\n",
			wantErr: "line 1: " + keyCharError,
			forbid:  []string{"postgres://host/db", "OTHER"},
		},
		{
			name:    "space_in_key",
			input:   "MY KEY=1\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 1: " + keyCharError,
			forbid:  []string{"MY KEY"},
		},
		{
			name:    "space_in_bare_key",
			input:   "abc def\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 1: " + keyCharError,
			forbid:  []string{"abc def"},
		},
		{
			name:    "hash_in_key",
			input:   "a#b=1\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 1: " + keyCharError,
			forbid:  []string{"a#b"},
		},
		{
			name:    "invalid_utf8_in_key",
			input:   "A\xffB=1\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 1: " + keyCharError,
		},
		{
			name:    "ideographic_space_in_key",
			input:   "A　B=1\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 1: " + keyCharError,
		},
		{
			name:    "bad_key_after_the_target",
			input:   "DATABASE_URL=x\nb\"=1\n",
			wantErr: "line 2: " + keyCharError,
			forbid:  []string{"b\""},
		},
		{
			name:    "colon_form_bad_key",
			input:   "a\"b: 1\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 1: " + keyCharError,
			forbid:  []string{"a\"b"},
		},
		{
			name:    "export_form_bad_key",
			input:   "export \"b=1\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 1: " + keyCharError,
		},
		{
			name:    "bad_key_last_line_without_newline",
			input:   "DATABASE_URL=x\nab\"",
			wantErr: "line 2: " + keyCharError,
		},
		{
			name:    "multi_line_value_then_bad_key",
			input:   "OTHER=\"a\nb\"c\"\nDATABASE_URL=" + uri + "\n",
			wantErr: "line 2: " + keyCharError,
		},
		{
			name:    "crlf_multi_line_value_then_bad_key",
			input:   "OTHER=\"a\r\nb\"c\"\r\nDATABASE_URL=" + uri + "\r\n",
			wantErr: "line 2: " + keyCharError,
		},
		{
			name:    "crlf_bad_key_after_the_target",
			input:   "DATABASE_URL=x\r\nOTHER=1\r\nb\"=1\r\n",
			wantErr: "line 3: " + keyCharError,
		},
		{
			// Compose reads a space only when a separator follows; the reader
			// rejects the last line too, so a trailing statement never changes
			// the result.
			name:    "space_in_bare_key_last_line_without_newline",
			input:   "DATABASE_URL=x\nabc def",
			wantErr: "line 2: " + keyCharError,
			forbid:  []string{"abc def"},
		},
		{
			name:      "tab_and_no_break_space_in_key",
			input:     "ab\tc=2\nA B=1\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "non_ascii_letters_and_numbers_in_key",
			input:     "Ключ=1\nA½=1\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "brackets_dots_and_dashes_in_key",
			input:     "a[0]=1\na.b-c=2\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "bare_key_after_closing_quote",
			input:     "OTHER='a'b\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "statement_after_closing_quote",
			input:     "OTHER='a'DATABASE_URL=x\n",
			wantValue: "x",
			wantFound: true,
		},
		{
			name:      "comment_after_closing_quote",
			input:     "OTHER=\"a\" # c\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:    "no_break_space_before_quoted_value",
			input:   "DATABASE_URL=\u00a0\"postgres://host/db\"\n",
			wantErr: spaceAfterEqualsError,
			forbid:  []string{"postgres://host/db"},
		},
		{
			name:    "vertical_tab_before_quoted_value",
			input:   "DATABASE_URL=\v\"postgres://host/db\"\n",
			wantErr: spaceAfterEqualsError,
			forbid:  []string{"postgres://host/db"},
		},
		{
			name:    "vertical_tab_before_two_line_quoted_value",
			input:   "DATABASE_URL=\v\"a\nDATABASE_URL=evil\"\n",
			wantErr: spaceAfterEqualsError,
			forbid:  []string{"evil"},
		},
		{
			name:    "form_feed_before_quoted_value",
			input:   "DATABASE_URL=\f\"postgres://host/db\"\n",
			wantErr: spaceAfterEqualsError,
		},
		{
			name:    "next_line_before_quoted_value",
			input:   "DATABASE_URL=\u0085\"postgres://host/db\"\n",
			wantErr: spaceAfterEqualsError,
		},
		{
			name:    "carriage_return_before_quoted_value",
			input:   "DATABASE_URL=\r\"postgres://host/db\"\n",
			wantErr: spaceAfterEqualsError,
		},
		{
			name:    "no_break_space_before_unquoted_value",
			input:   "DATABASE_URL=\u00a0postgres://host/db\n",
			wantErr: spaceAfterEqualsError,
			forbid:  []string{"postgres://host/db"},
		},
		{
			name:    "no_break_space_on_a_later_line",
			input:   "OTHER=1\nexport DATABASE_URL=\u00a0\"" + uri + "\"\n",
			wantErr: "line 2: DATABASE_URL has a space after =",
		},
		{
			name:      "ideographic_space_is_kept",
			input:     "DATABASE_URL=\u3000postgres://host/db\n",
			wantValue: "\u3000postgres://host/db",
			wantFound: true,
		},
		{
			name:      "line_separator_is_kept",
			input:     "DATABASE_URL=\u2028postgres://host/db\n",
			wantValue: "\u2028postgres://host/db",
			wantFound: true,
		},
		{
			name:      "zero_width_space_is_kept",
			input:     "DATABASE_URL=\u200bpostgres://host/db\n",
			wantValue: "\u200bpostgres://host/db",
			wantFound: true,
		},
		{
			name:      "only_no_break_space_is_empty",
			input:     "DATABASE_URL=\u00a0\n",
			wantFound: true,
		},
		{
			name:      "crlf_empty_value",
			input:     "DATABASE_URL=\r\n",
			wantFound: true,
		},
		{
			name:    "trailing_export_space",
			input:   "DATABASE_URL=" + uri + "\nexport ",
			wantErr: "line 2: " + exportNoKeyError,
			forbid:  []string{uri},
		},
		{
			name:    "trailing_export_tab",
			input:   "DATABASE_URL=" + uri + "\nexport\t",
			wantErr: "line 2: " + exportNoKeyError,
			forbid:  []string{uri},
		},
		{
			name:    "trailing_export_carriage_return",
			input:   "DATABASE_URL=" + uri + "\nexport\r",
			wantErr: "line 2: " + exportNoKeyError,
			forbid:  []string{uri},
		},
		{
			name:    "trailing_export_space_carriage_return",
			input:   "DATABASE_URL=" + uri + "\nexport \r",
			wantErr: "line 2: " + exportNoKeyError,
			forbid:  []string{uri},
		},
		{
			name:    "trailing_export_form_feed",
			input:   "DATABASE_URL=" + uri + "\nexport\f",
			wantErr: "line 2: " + exportNoKeyError,
			forbid:  []string{uri},
		},
		{
			name:    "trailing_export_no_break_space",
			input:   "DATABASE_URL=" + uri + "\nexport \u00a0",
			wantErr: "line 2: " + exportNoKeyError,
			forbid:  []string{uri},
		},
		{
			name:    "trailing_export_mixed",
			input:   "DATABASE_URL=" + uri + "\nexport \t ",
			wantErr: "line 2: " + exportNoKeyError,
			forbid:  []string{uri},
		},
		{
			name:    "only_export_space",
			input:   "export ",
			wantErr: "line 1: " + exportNoKeyError,
		},
		{
			name:    "bom_only_export_space",
			input:   byteOrderMark + "export ",
			wantErr: "line 1: " + exportNoKeyError,
		},
		{
			name:    "trailing_export_after_blank_lines",
			input:   "DATABASE_URL=" + uri + "\n\n# c\nexport ",
			wantErr: "line 4: " + exportNoKeyError,
			forbid:  []string{uri},
		},
		{
			name:    "trailing_export_comment",
			input:   "DATABASE_URL=" + uri + "\nexport # c",
			wantErr: "line 2: " + keyCharError,
			forbid:  []string{uri},
		},
		{
			name:      "trailing_export_newline",
			input:     "DATABASE_URL=" + uri + "\nexport\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "trailing_export_space_newline",
			input:     "DATABASE_URL=" + uri + "\nexport \n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "trailing_export_crlf",
			input:     "DATABASE_URL=" + uri + "\nexport\r\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "trailing_export_word",
			input:     "DATABASE_URL=" + uri + "\nexport",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "trailing_export_vertical_tab",
			input:     "DATABASE_URL=" + uri + "\nexport\v",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "trailing_export_attached_no_break_space",
			input:     "DATABASE_URL=" + uri + "\nexport\u00a0",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "leading_export_space_line",
			input:     "export \nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
		},
		{
			name:      "leading_export_newline",
			input:     "export\nDATABASE_URL=" + uri + "\n",
			wantValue: uri,
			wantFound: true,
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
				for _, text := range tc.forbid {
					require.NotContains(t, err.Error(), text)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantFound, found)
			require.Equal(t, tc.wantValue, got)
		})
	}
}

// TestEnvFileValueKeyErrorForOtherKey checks that a key Compose rejects fails
// the read for DATABASE_SCHEMA the same way, whether the file defines the
// looked-up key or not.
func TestEnvFileValueKeyErrorForOtherKey(t *testing.T) {
	for _, tc := range envFileValueCases() {
		if !strings.HasSuffix(tc.wantErr, keyCharError) {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			got, found, err := envFileValue([]byte(tc.input), "DATABASE_SCHEMA")
			require.EqualError(t, err, tc.wantErr)
			require.False(t, found)
			require.Empty(t, got)

			got, found, err = envFileValue([]byte("DATABASE_SCHEMA=app\n"+tc.input), "DATABASE_SCHEMA")
			require.Error(t, err)
			require.False(t, found)
			require.Empty(t, got)
			requireKnownEnvFileErrorForKey(t, err, "DATABASE_SCHEMA")
		})
	}
}

// TestEnvFileValueTrailingExportForOtherKey checks that a trailing export with
// no key fails the read regardless of which key is looked up.
func TestEnvFileValueTrailingExportForOtherKey(t *testing.T) {
	data := []byte("DATABASE_SCHEMA=a\nexport ")
	for _, key := range []string{"DATABASE_SCHEMA", "DATABASE_URL"} {
		t.Run("schema_file_"+key, func(t *testing.T) {
			got, found, err := envFileValue(data, key)
			require.EqualError(t, err, "line 2: "+exportNoKeyError)
			require.False(t, found)
			require.Empty(t, got)
		})
	}

	for _, tc := range envFileValueCases() {
		if !strings.HasSuffix(tc.wantErr, exportNoKeyError) {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			got, found, err := envFileValue([]byte(tc.input), "DATABASE_SCHEMA")
			require.EqualError(t, err, tc.wantErr)
			require.False(t, found)
			require.Empty(t, got)
		})
	}
}

// composeSpaceRunes are the characters Compose skips after the separator of a
// statement, one for each of tab, vertical tab, form feed, carriage return,
// space, U+0085 and U+00A0.
var composeSpaceRunes = []string{"\t", "\v", "\f", "\r", " ", "\u0085", "\u00a0"}

func TestEnvFileValueSpaceAfterEquals(t *testing.T) {
	uri := fixtureURIDSN(unreachablePort, "")
	for _, space := range composeSpaceRunes {
		for _, form := range []struct{ name, open, close string }{
			{"unquoted", "", ""},
			{"double_quoted", "\"", "\""},
			{"single_quoted", "'", "'"},
		} {
			t.Run(fmt.Sprintf("%U_%s", []rune(space)[0], form.name), func(t *testing.T) {
				input := "DATABASE_URL=" + space + form.open + uri + form.close + "\n"
				got, found, err := envFileValue([]byte(input), "DATABASE_URL")
				require.EqualError(t, err, spaceAfterEqualsError)
				require.False(t, found)
				require.Empty(t, got)
				require.NotContains(t, err.Error(), uri)

				input = "OTHER=1\nDATABASE_SCHEMA=" + space + form.open + "app" + form.close + "\n"
				got, found, err = envFileValue([]byte(input), "DATABASE_SCHEMA")
				require.EqualError(t, err, "line 2: DATABASE_SCHEMA has a space after =")
				require.False(t, found)
				require.Empty(t, got)
				require.NotContains(t, err.Error(), "app")
			})
		}

		t.Run(fmt.Sprintf("%U_before_another_keys_value", []rune(space)[0]), func(t *testing.T) {
			input := "OTHER=" + space + "\"x\"\nDATABASE_URL=" + uri + "\n"
			got, found, err := envFileValue([]byte(input), "DATABASE_URL")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, uri, got)
		})
	}
}

func TestComposeKeyName(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want bool
	}{
		{"letter", "A", true},
		{"punctuation_and_digits", "a_b.c-d[0]", true},
		{"cyrillic_letters", "Ключ", true},
		{"fraction_number", "A½", true},
		{"tab_inside", "ab\tc", true},
		{"no_break_space_inside", "A B", true},
		{"trailing_whitespace", "KEY \t", true},
		{"trailing_carriage_return", "KEY\r", true},
		{"empty", "", true},
		{"quote", "\"b", false},
		{"hash", "a#b", false},
		{"space_inside", "a b", false},
		{"ideographic_space", "A　B", false},
		{"invalid_utf8", "A\xffB", false},
		{"byte_order_mark", byteOrderMark + "KEY", false},
		{"dollar", "a$b", false},
		{"slash", "a/b", false},
		{"equals", "a=b", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, composeKeyName(tc.text))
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
	regexp.MustCompile(`^line [1-9]\d*: replace DATABASE_URL: with DATABASE_URL=$`),
	regexp.MustCompile(`^line [1-9]\d*: DATABASE_URL has no =$`),
	regexp.MustCompile(`^line [1-9]\d*: a quoted value has no closing quote$`),
	regexp.MustCompile(`^line [1-9]\d*: a key has an unsupported character$`),
	regexp.MustCompile(`^line [1-9]\d*: export has no key$`),
}

var envErrorLinePattern = regexp.MustCompile(`line (\d+)`)

func requireKnownEnvFileError(t *testing.T, err error) {
	t.Helper()
	requireKnownEnvFileErrorForKey(t, err, "DATABASE_URL")
}

func requireKnownEnvFileErrorForKey(t *testing.T, err error, key string) {
	t.Helper()
	msg := strings.ReplaceAll(err.Error(), key, "DATABASE_URL")
	for _, pattern := range envFileErrorPatterns {
		if pattern.MatchString(msg) {
			return
		}
	}
	t.Fatalf("error %q did not match any fixed format", err.Error())
}

func hasOddTrailingBackslashes(s string) bool {
	count := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		count++
	}
	return count%2 == 1
}

func escapeQuotedEnvPayload(payload string, quote byte) string {
	var b strings.Builder
	b.Grow(len(payload))
	for i := 0; i < len(payload); i++ {
		c := payload[i]
		if c == '\\' || c == quote {
			b.WriteByte('\\')
		}
		b.WriteByte(c)
	}
	return b.String()
}

func shiftEnvErrorLines(msg string, delta int) string {
	return envErrorLinePattern.ReplaceAllStringFunc(msg, func(match string) string {
		n, err := strconv.Atoi(strings.TrimPrefix(match, "line "))
		if err != nil {
			return match
		}
		return fmt.Sprintf("line %d", n+delta)
	})
}

func TestSkipQuoted(t *testing.T) {
	for _, tc := range []struct {
		name         string
		input        string
		open         int
		wantNext     int
		wantNewlines int
		wantOK       bool
	}{
		{name: "empty_double", input: `""`, open: 0, wantNext: 2, wantOK: true},
		{name: "empty_single", input: `''`, open: 0, wantNext: 2, wantOK: true},
		{name: "double_with_rest", input: `"ab"rest`, open: 0, wantNext: 4, wantOK: true},
		{name: "single_with_double_inside", input: `'a"b'x`, open: 0, wantNext: 5, wantOK: true},
		{name: "double_with_single_inside", input: `"a'b"x`, open: 0, wantNext: 5, wantOK: true},
		{name: "escaped_double_quote", input: "\"a\\\"b\"c", open: 0, wantNext: 6, wantOK: true},
		{name: "escaped_single_quote", input: `'a\'b'c`, open: 0, wantNext: 6, wantOK: true},
		{name: "escaped_backslash_before_double_quote", input: "\"a\\\\\"b", open: 0, wantNext: 5, wantOK: true},
		{name: "escaped_backslash_before_single_quote", input: `'a\\'b`, open: 0, wantNext: 5, wantOK: true},
		{name: "multi_line_newlines_counted", input: "\"a\nb\nc\"d", open: 0, wantNext: 7, wantNewlines: 2, wantOK: true},
		{name: "escaped_newline_counted", input: "\"a\\\nb\"c", open: 0, wantNext: 6, wantNewlines: 1, wantOK: true},
		{name: "unclosed_double", input: "\"a\nb", open: 0, wantNext: 4, wantNewlines: 1, wantOK: false},
		{name: "unclosed_single", input: "'a\nb", open: 0, wantNext: 4, wantNewlines: 1, wantOK: false},
		{name: "unclosed_escaped_end_quote", input: `"a\"`, open: 0, wantNext: 4, wantOK: false},
		{name: "multibyte_utf8", input: "\"héllo\n世界\\é\"tail", open: 0, wantNext: len("\"héllo\n世界\\é\""), wantNewlines: 1, wantOK: true},
		{name: "nonzero_open_after_nel", input: "K=\u0085\"a\nb\"rest", open: len("K=\u0085"), wantNext: len("K=\u0085\"a\nb\""), wantNewlines: 1, wantOK: true},
		{name: "nonzero_open_after_nbsp", input: "K=\u00a0'a\nb'rest", open: len("K=\u00a0"), wantNext: len("K=\u00a0'a\nb'"), wantNewlines: 1, wantOK: true},
		{name: "not_a_quote", input: "abc", open: 0, wantOK: false},
		{name: "negative_open", input: `"a"`, open: -1, wantOK: false},
		{name: "past_end", input: `"a"`, open: 3, wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotNext, gotNewlines, gotOK := skipQuoted(tc.input, tc.open)
			require.Equal(t, tc.wantOK, gotOK)
			require.Equal(t, tc.wantNext, gotNext)
			require.Equal(t, tc.wantNewlines, gotNewlines)
		})
	}
}

func TestSingleQuotedValue(t *testing.T) {
	for _, tc := range []struct {
		name   string
		input  string
		want   string
		wantOK bool
	}{
		{name: "empty", input: "", want: "", wantOK: true},
		{name: "plain", input: "abc", want: "abc", wantOK: true},
		{name: "escaped_single_quote", input: `a\'b`, want: "a'b", wantOK: true},
		{name: "escaped_password_quote", input: `pa\'ss`, want: "pa'ss", wantOK: true},
		{name: "only_escaped_quote", input: `\'`, want: "'", wantOK: true},
		{name: "unescaped_single_quote", input: "a'b", wantOK: false},
		{name: "odd_trailing_backslash", input: `abc\`, wantOK: false},
		{name: "three_trailing_backslashes", input: `abc\\\`, wantOK: false},
		{name: "even_trailing_backslashes", input: `abc\\`, want: `abc\\`, wantOK: true},
		{name: "escaped_backslash_then_unescaped_quote", input: `a\\'b`, wantOK: false},
		{name: "escaped_backslash_then_escaped_quote", input: `a\\\'b`, want: `a\\'b`, wantOK: true},
		{name: "keeps_dollar_and_other_escapes", input: `$VAR\n\t\"`, want: `$VAR\n\t\"`, wantOK: true},
		{name: "multibyte_utf8", input: `héllo\世界\'✓`, want: `héllo\世界'✓`, wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := singleQuotedValue(tc.input)
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.want, got)
		})
	}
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
		byteOrderMark,
		"DATABASE_URL:",
		"DATABASE_URL",
		"OTHER=\"a\"\"b\nDATABASE_URL=evil\"",
		"OTHER=\"a\"b\"\nDATABASE_URL=postgres://host/db",
		"DATABASE_URL=x\nabc def",
		byteOrderMark + byteOrderMark + "DATABASE_URL=x",
		"DATABASE_URL= \"x\"",
		"DATABASE_URL=\v\"a\nDATABASE_URL=evil\"",
		"DATABASE_URL=\u00a0\"x\"",
		"DATABASE_URL=x\nexport ",
		"export\t",
		"export \u00a0",
		"DATABASE_URL=x\nexport\r",
		"DATABASE_URL=x\nexport\n",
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

		if !strings.HasPrefix(input, byteOrderMark) {
			want, wantFound, wantErr := envFileValue([]byte(input), "DATABASE_URL")
			got, gotFound, gotErr := envFileValue([]byte(byteOrderMark+input), "DATABASE_URL")
			require.Equal(t, want, got)
			require.Equal(t, wantFound, gotFound)
			require.Equal(t, fmt.Sprint(wantErr), fmt.Sprint(gotErr))
		}

		for _, suffix := range []string{"DATABASE_URL: v", "DATABASE_URL", "export DATABASE_URL:", "export ", "export\t"} {
			_, found, err := envFileValue([]byte(input+"\n"+suffix), "DATABASE_URL")
			require.Error(t, err, suffix)
			require.False(t, found, suffix)
			requireKnownEnvFileError(t, err)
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
			if hasOddTrailingBackslashes(input) {
				require.EqualError(t, err, "line 1: DATABASE_URL has an unmatched quote")
				require.False(t, found)
				require.Empty(t, val)
			} else {
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, input, val)
			}
		}
	})
}

func FuzzEnvFileValueSkipsQuotedValues(f *testing.F) {
	uri := fixtureURIDSN(unreachablePort, "")
	for _, seed := range [][2]string{
		{"", ""},
		{"DATABASE_URL=" + uri + "\n", "first\nDATABASE_URL: x"},
		{"DATABASE_URL=" + uri + "\n", "first\nDATABASE_URL=evil"},
		{"DATABASE_URL=" + uri + "\n", "first\nDATABASE_URL\n"},
		{"DATABASE_URL=" + uri + "\n", "a\"\nDATABASE_URL=evil"},
		{"DATABASE_URL=" + uri + "\n", "a'\nDATABASE_URL=evil"},
		{"DATABASE_URL=" + uri + "\n", `a\\`},
		{"OTHER=\"first\nDATABASE_URL: x\"\nDATABASE_URL=" + uri + "\n", "line1\nline2"},
		{"OTHER=\"first\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\n", `escaped\"and\\`},
		{"OTHER=\"first\nDATABASE_URL\n\"\nDATABASE_URL=" + uri + "\n", "DATABASE_SCHEMA=bad"},
		{"DATABASE_SCHEMA=\"Corpus A\"\n", "DATABASE_SCHEMA: x\nDATABASE_URL=evil"},
		{"DATABASE_URL=\"a\nb\"\n", "x\ny"},
		{"DATABASE_URL='a\\'b'\n", `\'`},
		{byteOrderMark + "DATABASE_URL=" + uri + "\n", "bom"},
		{"OTHER=\"a\"\"b\nDATABASE_URL=evil\"", "x"},
		{"OTHER=\"a\"b\"\nDATABASE_URL=" + uri + "\n", "x"},
		{"DATABASE_URL=x\nabc def", "x"},
		{byteOrderMark + byteOrderMark + "DATABASE_URL=x", "x"},
		{"DATABASE_URL=x\nexport ", "x"},
	} {
		f.Add(seed[0], seed[1])
	}

	f.Fuzz(func(t *testing.T, input, payload string) {
		for _, key := range []string{"DATABASE_URL", "DATABASE_SCHEMA"} {
			baseVal, baseFound, baseErr := envFileValue([]byte(input), key)
			if baseErr != nil {
				require.False(t, baseFound)
				require.Empty(t, baseVal)
				requireKnownEnvFileErrorForKey(t, baseErr, key)
			} else if baseFound {
				require.NotContains(t, baseVal, "\n")
			}

			for _, quote := range []byte{'"', '\''} {
				quoted := string(quote) + escapeQuotedEnvPayload(payload, quote) + string(quote)

				if baseErr == nil || (!strings.HasSuffix(baseErr.Error(), ": a quoted value has no closing quote") && !strings.HasSuffix(baseErr.Error(), ": "+exportNoKeyError)) {
					sufVal, sufFound, sufErr := envFileValue([]byte(input+"\nOTHER="+quoted+"\n"), key)
					require.Equal(t, baseVal, sufVal)
					require.Equal(t, baseFound, sufFound)
					require.Equal(t, fmt.Sprint(baseErr), fmt.Sprint(sufErr))
					if sufErr != nil {
						requireKnownEnvFileErrorForKey(t, sufErr, key)
					} else if sufFound {
						require.NotContains(t, sufVal, "\n")
					}
				}

				if !strings.HasPrefix(input, byteOrderMark) {
					prefix := "OTHER=" + quoted + "\n"
					preVal, preFound, preErr := envFileValue([]byte(prefix+input), key)
					require.Equal(t, baseVal, preVal)
					require.Equal(t, baseFound, preFound)
					if baseErr == nil {
						require.NoError(t, preErr)
						if preFound {
							require.NotContains(t, preVal, "\n")
						}
					} else {
						require.EqualError(t, preErr, shiftEnvErrorLines(baseErr.Error(), strings.Count(prefix, "\n")))
						requireKnownEnvFileErrorForKey(t, preErr, key)
					}
				}
			}
		}
	})
}

func TestDocumentsTable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema string
		want   string
	}{
		{name: "empty", schema: "", want: "documents"},
		{name: "plain", schema: "plain", want: `"plain"."documents"`},
		{name: "space_and_capitals", schema: "Corpus A", want: `"Corpus A"."documents"`},
		{name: "embedded_quote", schema: `Quote"d`, want: `"Quote""d"."documents"`},
		{name: "uppercase", schema: "UPPER", want: `"UPPER"."documents"`},
		{name: "multibyte", schema: "métadonnées", want: `"métadonnées"."documents"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, documentsTable(tc.schema))
		})
	}
}

func TestSanitizeDatabaseError(t *testing.T) {
	isolatePostgresEnv(t)

	ctx := t.Context()
	forbiddenValues := []string{fixtureUser, fixturePassword, fixtureDatabase, fixtureHost, net.JoinHostPort(fixtureHost, unreachablePort), "db.example.test", "5432", "Corpus A", "does not exist"}
	requireValueFree := func(t *testing.T, err error) {
		t.Helper()
		for _, rendered := range []string{err.Error(), fmt.Sprintf("%v", err), fmt.Sprintf("%+v", err)} {
			for _, forbidden := range forbiddenValues {
				require.NotContains(t, rendered, forbidden)
			}
		}
	}

	require.NoError(t, sanitizeDatabaseError(ctx, nil))
	require.Equal(t, pgx.ErrNoRows, sanitizeDatabaseError(ctx, pgx.ErrNoRows))
	scanErr := nullDocTypeError()
	require.Equal(t, scanErr, sanitizeDatabaseError(ctx, scanErr))

	t.Run("statement_error_keeps_only_sqlstate", func(t *testing.T) {
		pgErr := &pgconn.PgError{Code: "42P01", Message: `relation "Corpus A".documents does not exist`}
		sanitized := sanitizeDatabaseError(ctx, pgErr)
		require.EqualError(t, sanitized, "postgres: read: server error SQLSTATE 42P01")
		require.ErrorIs(t, sanitized, pgstore.ErrConnect)
		var kept *pgconn.PgError
		require.ErrorAs(t, sanitized, &kept)
		require.Equal(t, "42P01", kept.Code)
		require.Empty(t, kept.Message)
		requireValueFree(t, sanitized)
		require.EqualError(t, sanitizeDatabaseError(ctx, fmt.Errorf("wrap: %w", pgErr)), sanitized.Error())
	})

	t.Run("server_message_with_a_host", func(t *testing.T) {
		pgErr := &pgconn.PgError{Severity: "FATAL", Code: "08006", Message: "could not reach db.example.test:5432"}
		sanitized := sanitizeDatabaseError(ctx, pgErr)
		require.EqualError(t, sanitized, "postgres: read: server error SQLSTATE 08006")
		requireValueFree(t, sanitized)
	})

	t.Run("invalid_sqlstate_is_dropped", func(t *testing.T) {
		for _, code := range []string{"8006", "080066", "08oo6", "0800 ", "X'; --", ""} {
			sanitized := sanitizeDatabaseError(ctx, &pgconn.PgError{Code: code, Message: "db.example.test:5432"})
			require.EqualError(t, sanitized, "postgres: read: server error", code)
			require.ErrorIs(t, sanitized, pgstore.ErrConnect, code)
			require.NotErrorAs(t, sanitized, new(*pgconn.PgError), code)
			require.NotContains(t, sanitized.Error(), "SQLSTATE", code)
			requireValueFree(t, sanitized)
		}
	})

	t.Run("joined_server_errors_collapse", func(t *testing.T) {
		sanitized := sanitizeDatabaseError(ctx, errors.Join(
			&pgconn.PgError{Code: "57P01", Message: "host db.example.test"},
			&pgconn.PgError{Code: "57P01"},
		))
		require.EqualError(t, sanitized, "postgres: read: server error SQLSTATE 57P01")
		requireValueFree(t, sanitized)
	})

	refused := refusedConnectError(t)
	config, err := pgconn.ParseConfig(fixtureURIDSN(unreachablePort, ""))
	require.NoError(t, err)
	config.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return nil, &pgconn.PgError{Code: "57P03", Message: fixtureDatabase + " is starting up"}
	}
	_, rejected := pgconn.ConnectConfig(ctx, config)
	require.ErrorAs(t, rejected, new(*pgconn.ConnectError))
	require.ErrorAs(t, rejected, new(*pgconn.PgError))

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"refused", refused, "postgres: read: connection refused"},
		{"rejected", rejected, "postgres: read: server error SQLSTATE 57P03"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			safeErr := sanitizeDatabaseError(ctx, tc.err)
			require.EqualError(t, safeErr, tc.want)
			require.ErrorIs(t, safeErr, pgstore.ErrConnect)
			require.NotErrorAs(t, safeErr, new(*pgconn.ConnectError))
			requireValueFree(t, safeErr)
		})
	}

	require.EqualError(t, sanitizeDatabaseError(ctx, readNetworkError()), "postgres: read: connection closed by the server")
}

func TestDatabaseOpenFailureReason(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			name: "metadata_schema_sentinel",
			err:  pgstore.ErrMetadataSchema,
			want: "could not bind DATABASE_SCHEMA",
		},
		{
			name: "wrapped_metadata_schema",
			err:  fmt.Errorf("postgres: check the metadata corpus: %w", pgstore.ErrMetadataSchema),
			want: "could not bind DATABASE_SCHEMA",
		},
		{
			name: "deadline_joined_metadata_schema",
			err:  errors.Join(pgstore.ErrMetadataSchema, context.DeadlineExceeded),
			want: "could not bind DATABASE_SCHEMA",
		},
		{
			name: "connect_failure",
			err:  errors.New(pingClosedDetail),
			want: "could not open the PostgreSQL client",
		},
		{
			name: "connect_class",
			err:  fmt.Errorf("postgres: ping: %w", pgstore.ErrConnect),
			want: "could not open the PostgreSQL client",
		},
		{
			name: "deadline_exceeded",
			err:  context.DeadlineExceeded,
			want: "could not open the PostgreSQL client",
		},
		{
			name: "corpus_check_connection_failure",
			err:  pgstore.ConnectionFailure(context.Background(), "check the metadata corpus", readNetworkError()),
			want: "could not open the PostgreSQL client",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, databaseOpenFailureReason(tc.err))
		})
	}
}

func TestLoadDatabaseSettings(t *testing.T) {
	uri := fixtureURIDSN(unreachablePort, "")
	address := net.JoinHostPort(fixtureHost, unreachablePort)
	for _, tc := range []struct {
		name      string
		content   string
		envSchema string
		want      databaseSettings
		wantErr   string
		forbid    []string
	}{
		{
			name:    "double_quoted_schema",
			content: "DATABASE_URL=\"" + uri + "\"\nDATABASE_SCHEMA=\"Corpus A\"\n",
			want:    databaseSettings{url: uri, schema: "Corpus A"},
		},
		{
			name:    "single_quoted_schema",
			content: "DATABASE_URL='" + uri + "'\nDATABASE_SCHEMA='Corpus A'\n",
			want:    databaseSettings{url: uri, schema: "Corpus A"},
		},
		{
			name:    "export_schema",
			content: "DATABASE_URL=" + uri + "\nexport DATABASE_SCHEMA=\"Corpus A\"\n",
			want:    databaseSettings{url: uri, schema: "Corpus A"},
		},
		{
			name:    "empty_schema",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\n",
			want:    databaseSettings{url: uri},
		},
		{
			name:    "empty_quoted_schema",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"\"\n",
			want:    databaseSettings{url: uri},
		},
		{
			name:      "ignores_process_env_schema",
			content:   "DATABASE_URL=" + uri + "\n",
			envSchema: "Corpus A",
			want:      databaseSettings{url: uri},
		},
		{
			name:    "schema_without_url_skips",
			content: "DATABASE_SCHEMA=\"Corpus A\"\n",
			want:    databaseSettings{},
		},
		{
			name:    "invalid_schema_with_empty_url_skips",
			content: "DATABASE_URL=\nDATABASE_SCHEMA=pg_bad\n",
			want:    databaseSettings{},
		},
		{
			name:    "duplicate_schema",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"Secret One\"\nDATABASE_SCHEMA=\"Secret Two\"\n",
			wantErr: ".env: line 3: DATABASE_SCHEMA is defined again (first on line 2)",
			forbid:  []string{"Secret One", "Secret Two"},
		},
		{
			name:    "invalid_schema_omits_value",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=pg_secret\n",
			wantErr: ".env: config: DATABASE_SCHEMA must not start with pg_",
			forbid:  []string{"pg_secret", "secret"},
		},
		{
			name:    "unmatched_quote_schema",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"Secret One\n",
			wantErr: ".env: line 2: DATABASE_SCHEMA has an unmatched quote",
			forbid:  []string{"Secret One"},
		},
		{
			name:    "schema_colon",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA: secret_corpus\n",
			wantErr: ".env: line 2: replace DATABASE_SCHEMA: with DATABASE_SCHEMA=",
			forbid:  []string{"secret_corpus"},
		},
		{
			name:    "schema_bare_key",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA\n",
			wantErr: ".env: line 2: DATABASE_SCHEMA has no =",
		},
		{
			name:    "schema_bare_key_before_url",
			content: "DATABASE_SCHEMA\nDATABASE_URL=" + uri + "\n",
			wantErr: ".env: line 1: DATABASE_SCHEMA has no =",
		},
		{
			name:    "schema_after_bom",
			content: byteOrderMark + "DATABASE_SCHEMA=corpus\nDATABASE_URL=" + uri + "\n",
			want:    databaseSettings{url: uri, schema: "corpus"},
		},
		{
			name:    "url_after_bom",
			content: byteOrderMark + "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=corpus\n",
			want:    databaseSettings{url: uri, schema: "corpus"},
		},
		{
			name:    "url_colon_without_schema",
			content: "DATABASE_URL: " + uri + "\n",
			wantErr: ".env: line 1: replace DATABASE_URL: with DATABASE_URL=",
		},
		{
			name:    "url_bare_key",
			content: "OTHER=1\nDATABASE_URL\n",
			wantErr: ".env: line 2: DATABASE_URL has no =",
		},
		{
			name:    "schema_and_url_after_multi_line_other",
			content: "OTHER=\"first\nDATABASE_SCHEMA: x\nDATABASE_URL=evil\"\nDATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"Corpus A\"\n",
			want:    databaseSettings{url: uri, schema: "Corpus A"},
		},
		{
			name:    "unclosed_other_quote",
			content: "DATABASE_URL=" + uri + "\nOTHER=\"unclosed\n",
			wantErr: ".env: line 2: a quoted value has no closing quote",
		},
		{
			name:    "quote_after_closing_quote",
			content: "OTHER=\"a\"\"b\nDATABASE_URL=evil\"\n",
			wantErr: ".env: line 1: a key has an unsupported character",
			forbid:  []string{"evil"},
		},
		{
			name:    "text_and_quote_after_closing_quote",
			content: "OTHER=\"a\"b\"\nDATABASE_URL=postgres://host/db\n",
			wantErr: ".env: line 1: a key has an unsupported character",
			forbid:  []string{"postgres://host/db", "host/db"},
		},
		{
			name:    "bad_key_after_url",
			content: "DATABASE_URL=" + uri + "\nb\"=1\n",
			wantErr: ".env: line 2: a key has an unsupported character",
		},
		{
			name:    "bad_key_after_schema_without_url",
			content: "DATABASE_SCHEMA=\"Corpus A\"\nMY KEY=1\n",
			wantErr: ".env: line 2: a key has an unsupported character",
			forbid:  []string{"Corpus A", "MY KEY"},
		},
		{
			name:    "no_break_space_before_url",
			content: "DATABASE_URL=\u00a0\"" + uri + "\"\n",
			wantErr: ".env: line 1: DATABASE_URL has a space after =",
		},
		{
			name:    "no_break_space_before_schema",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\u00a0app\n",
			wantErr: ".env: line 2: DATABASE_SCHEMA has a space after =",
			forbid:  []string{"app"},
		},
		{
			name:    "vertical_tab_before_two_line_url",
			content: "DATABASE_URL=\v\"a\nDATABASE_URL=evil\"\n",
			wantErr: ".env: line 1: DATABASE_URL has a space after =",
			forbid:  []string{"evil"},
		},
		{
			name:    "multi_line_schema_rejected",
			content: "DATABASE_URL=" + uri + "\nDATABASE_SCHEMA=\"Secret\nOne\"\n",
			wantErr: ".env: line 2: DATABASE_SCHEMA has an unmatched quote",
			forbid:  []string{"Secret", "One"},
		},
		{
			name:    "trailing_export_space",
			content: "DATABASE_URL=" + uri + "\nexport ",
			wantErr: ".env: line 2: export has no key",
		},
		{
			name:    "trailing_export_after_schema_without_url",
			content: "DATABASE_SCHEMA=\"Corpus A\"\nexport ",
			wantErr: ".env: line 2: export has no key",
			forbid:  []string{"Corpus A"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("DATABASE_SCHEMA", tc.envSchema)
			require.NoError(t, os.WriteFile(".env", []byte(tc.content), 0o600))
			got, err := loadDatabaseSettings()
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				require.Equal(t, databaseSettings{}, got)
				for _, secret := range append([]string{
					fixtureUser,
					fixturePassword,
					fixtureHost,
					address,
					fixtureDatabase,
					uri,
				}, tc.forbid...) {
					require.NotContains(t, err.Error(), secret)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestDSNWithSearchPath(t *testing.T) {
	isolatePostgresEnv(t)

	for _, base := range []string{
		"postgres://fixture:fixture-password@127.0.0.1:5432/fixture_database",
		"postgres://fixture:fixture-password@127.0.0.1:5432/fixture_database?sslmode=disable",
	} {
		dsn := dsnWithSearchPath(t, base, "public")
		cfg, err := pgxpool.ParseConfig(dsn)
		require.NoError(t, err)
		require.Equal(t, "-c search_path=public", cfg.ConnConfig.RuntimeParams["options"])
	}
}
