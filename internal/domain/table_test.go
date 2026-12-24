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

func TestStoredSheetsKeepEveryTable(t *testing.T) {
	tables := []SheetTable{
		{Name: "Prices", Titles: []string{"As of | 2024", "two\nlines"}, Rows: [][]string{{"Article", "Price"}, {"A17", "5"}, {"", "6"}}},
		{Name: "Prices (2)", Titles: []string{}, Rows: [][]string{{"Town"}, {"Aach"}}},
		{Name: "", Titles: []string{"Lines alone"}},
	}
	text := FormatSheets(tables)
	got, err := ParseSheets(text)
	require.NoError(t, err)
	require.Equal(t, tables, got)
	require.Equal(t, text, FormatSheets(got))
}

func TestParseSheetsRefusesAnotherText(t *testing.T) {
	for _, text := range []string{"a\tb\n1\t2", "\"\fPrices\"\n\"open"} {
		_, err := ParseSheets(text)
		require.Error(t, err)
	}
}
