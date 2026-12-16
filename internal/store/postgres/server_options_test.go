package postgres

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const statementTimeoutSetting = "statement_timeout"

// serverOptionsCases records how PostgreSQL 14 and 16 read the options startup
// parameter. Each comment says whether the server applies the timeout, ignores
// it or refuses the connection. Rows with a word that is only "-" give the
// outcome on servers built with BSD getopt or PostgreSQL's own getopt (macOS,
// FreeBSD, Windows); servers built with glibc or musl refuse those rows.
var serverOptionsCases = []struct {
	options string
	want    bool
}{
	{"", false},                                               // nothing to apply
	{"-c statement_timeout=1s", true},                         // applied
	{"-cstatement_timeout=2s", true},                          // applied: argument attached to -c
	{"--statement_timeout=3s", true},                          // applied: long form
	{"--statement-timeout=4s", true},                          // applied: "-" read as "_"
	{"-c Statement_Timeout=5s", true},                         // applied: ASCII case folded
	{"-c STATEMENT-TIMEOUT=6s", true},                         // applied: case folded, "-" read as "_"
	{"-ec statement_timeout=7s", true},                        // applied: grouped switches
	{"-ecstatement_timeout=8s", true},                         // applied: grouped, argument attached
	{"-C statement_timeout=9s", false},                        // ignored: -C takes an argument and does nothing
	{`-c statement\_timeout=10s`, true},                       // applied: backslash escapes the next byte
	{`-c\ statement_timeout=11s`, false},                      // refused: the name starts with a space
	{"-d 1 -c statement_timeout=15s", true},                   // applied: -d consumes "1"
	{"-S 1024 -c statement_timeout=17s", true},                // applied: -S consumes "1024"
	{"-d -c statement_timeout=16s", false},                    // refused: -d consumes "-c"
	{"-d - -c statement_timeout=1", true},                     // applied: -d consumes "-" on every platform
	{"-c myext.statement_timeout=18s", false},                 // applied to another setting
	{"\t-c\vstatement_timeout=19s", true},                     // applied: C whitespace separates words
	{"-c statement_timeout", true},                            // refused: requires a value
	{"-- -c statement_timeout=13s", false},                    // refused: argument after "--"
	{"x -c statement_timeout=14s", true},                      // refused: invalid command-line argument
	{"-c statement_timeout=12s -- x", true},                   // refused: argument after "--"
	{"-c statement_timeout=5s -c statement_timeout=7s", true}, // applied: the later switch wins
	{"-c statement_timeout=0", true},                          // applied
	{"-c work_mem=4MB", false},                                // applied to another setting
	{"-c lock_timeout=1 -c statement_timeout=2", true},        // applied
	{"-C statement_timeout=0", false},                         // ignored: argument of -C
	{"-d statement_timeout=0", false},                         // not set: -d consumes the word as its level
	{"-S statement_timeout=0", false},                         // refused: argument of -S is not a size
	{"-c", false},                                             // refused: -c without an argument
	{"-c work_mem=4MB --", false},                             // applied to another setting; nothing follows "--"
	{"--", false},                                             // nothing to apply
	{`-c statement_timeout=0 \`, true},                        // refused: the trailing backslash makes an empty word
	{`\`, false},                                              // refused: an empty word is not a switch
	{"-c search_path=statement_timeout", false},               // applied to another setting
	{"-c xstatement_timeout=1", false},                        // refused: unrecognized setting
	{"-c -- -c statement_timeout=1", true},                    // refused: -c consumes "--" as its argument
	{"-ce statement_timeout=1", false},                        // refused: -c consumes "e", which has no value
	{"- -c statement_timeout=1", false},                       // refused: BSD reads "-c" as the setting of "-", without a value; glibc and musl read "-" as an argument
	{"- statement_timeout=0", true},                           // applied; glibc and musl: refused
	{"- -x.cstatement_timeout=7", false},                      // applied to the placeholder _x.cstatement_timeout; glibc and musl: refused
	{"-e - statement_timeout=3s", true},                       // applied after a grouped switch; glibc and musl: refused
	{"- --statement-timeout=1", false},                        // refused: __statement_timeout is unrecognized; glibc and musl: refused
	{"- -- -c statement_timeout=1", true},                     // refused: "-" consumes "--", which has no value; glibc and musl: refused
	{"-", false},                                              // refused: "-" requires an argument; glibc and musl: refused
	{"-c statement_timeout=", true},                           // refused: an empty value is invalid
}

func TestServerOptionsSet(t *testing.T) {
	for _, tc := range serverOptionsCases {
		t.Run(tc.options, func(t *testing.T) {
			require.Equal(t, tc.want, serverOptionsSet(tc.options, statementTimeoutSetting))
		})
	}
	require.True(t, serverOptionsSet("-c work_mem=4MB", "work_mem"))
	require.True(t, serverOptionsSet("--work-mem=4MB", "work_mem"))
	require.False(t, serverOptionsSet("-c statement_timeout=0", "lock_timeout"))
}

func TestSplitServerOptions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options string
		want    []string
	}{
		{"empty", "", nil},
		{"only separators", " \t\n\v\f\r", nil},
		{"every separator", "a b\tc\nd\ve\ff\rg", []string{"a", "b", "c", "d", "e", "f", "g"}},
		{"runs of separators", "  a \t\n b  ", []string{"a", "b"}},
		{"escaped space inside a word", `a\ b c`, []string{"a b", "c"}},
		{"escaped tab inside a word", "a\\\tb", []string{"a\tb"}},
		{"escaped backslash", `a\\b`, []string{`a\b`}},
		{"escaped letter", `\a\b`, []string{"ab"}},
		{"escape at end of a word", `ab\`, []string{"ab"}},
		{"escape alone at end", `a \`, []string{"a", ""}},
		{"escaped backslash at end", `a\\`, []string{`a\`}},
		{"non-ASCII bytes are not separators", "a b　c", []string{"a b　c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, splitServerOptions(tc.options))
		})
	}
}

func FuzzServerOptionsSet(f *testing.F) {
	for _, tc := range serverOptionsCases {
		f.Add(tc.options)
	}
	f.Fuzz(func(t *testing.T, options string) {
		set := serverOptionsSet(options, statementTimeoutSetting)
		if again := serverOptionsSet(options, statementTimeoutSetting); again != set {
			t.Fatalf("serverOptionsSet(%q) is not deterministic: %t then %t", options, set, again)
		}
		if prefixed := serverOptionsSet("-c work_mem=1MB "+options, statementTimeoutSetting); prefixed != set {
			t.Fatalf("a preceding switch changed serverOptionsSet(%q) from %t to %t", options, set, prefixed)
		}
		if options != "" && !isCSpace(options[0]) && !strings.Contains(options, `\`) {
			// A word that is only "-" reads as "--" joined to the next word.
			lone := serverOptionsSet("- "+options, statementTimeoutSetting)
			if joined := serverOptionsSet("--"+options, statementTimeoutSetting); lone != joined {
				t.Fatalf("serverOptionsSet(%q) = %t, but serverOptionsSet(%q) = %t", "- "+options, lone, "--"+options, joined)
			}
		}
		if !strings.Contains(options, `\`) {
			words := splitServerOptions(options)
			fields := strings.FieldsFunc(options, func(r rune) bool { return strings.ContainsRune(" \t\n\v\f\r", r) })
			if !slices.Equal(words, fields) {
				t.Fatalf("splitServerOptions(%q) = %q, want %q", options, words, fields)
			}
		}
	})
}
