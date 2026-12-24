package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStoredTableKeepsEveryCell(t *testing.T) {
	rows := [][]string{
		{"Article", "Net price", "Note"},
		{"A17", "16,50", `5" pipe`},
		{"", "", ""},
		{""},
		{" edge ", "two\nlines", "a\tb"},
		{"A18"},
		{"\u00a0", "last\n", ""},
	}
	text := FormatTable(rows)
	got, err := ParseTable(text)
	require.NoError(t, err)
	require.Equal(t, rows, got)
	require.Equal(t, text, FormatTable(got))
}

func TestStoredTableIsReadable(t *testing.T) {
	require.Equal(t, "Article\tNet price\nA17\t16,50\n\"5\"\" pipe\"\t\n\"\"",
		FormatTable([][]string{{"Article", "Net price"}, {"A17", "16,50"}, {`5" pipe`, ""}, {""}}))
}

func TestParseTableRefusesAnotherText(t *testing.T) {
	_, err := ParseTable("a\tb\n\"open\t2")
	require.Error(t, err)
}
