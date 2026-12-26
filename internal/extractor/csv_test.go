package extractor

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// readCSV reads a file as an upload does.
func readCSV(t testing.TB, name, data string) ([][]string, error) {
	t.Helper()
	ft, ctx, err := ResolveForExtraction(t.Context(), name, []byte(data))
	if err != nil {
		return nil, err
	}
	require.Equal(t, FileTypeCSV, ft)
	text, err := New(ft).Extract(ctx, strings.NewReader(data))
	if err != nil {
		return nil, err
	}
	rows, err := domain.ParseTable(text)
	require.NoError(t, err)
	return rows, nil
}

func TestCSVRows(t *testing.T) {
	for _, tt := range []struct {
		name, file, data string
		want             [][]string
	}{
		{"comma", "a.csv", "Article,Price\nA17,16\n", [][]string{{"Article", "Price"}, {"A17", "16"}}},
		{"semicolon with decimal commas", "a.csv", "Article;Net;Gross\nA17;16,50;19,64\n", [][]string{{"Article", "Net", "Gross"}, {"A17", "16,50", "19,64"}}},
		{"vertical bar", "a.csv", "a|b\n1|2", [][]string{{"a", "b"}, {"1", "2"}}},
		{"tab in a csv", "a.CSV", "a\tb\n1\t2", [][]string{{"a", "b"}, {"1", "2"}}},
		{"tsv with commas", "a.tsv", "a,x\tb,x\n1,x\t2,x\n", [][]string{{"a,x", "b,x"}, {"1,x", "2,x"}}},
		{"tsv with an empty first name", "a.tsv", "\tb\nx\t2\n", [][]string{{"column 1", "b"}, {"x", "2"}}},
		{"named separator", "a.csv", "sep=;\r\na,1;b,1\r\n1,1;2,1\r\n", [][]string{{"a,1", "b,1"}, {"1,1", "2,1"}}},
		{"named separator in capitals", "a.tsv", "SEP=|\na|b\n1|2\n", [][]string{{"a", "b"}, {"1", "2"}}},
		{"named tab for one column", "a.csv", "sep=\t\na,b\n1,2;3\n", [][]string{{"a,b"}, {"1,2;3"}}},
		{"one column", "a.csv", "Name\nEva\n\nJon\n", [][]string{{"Name"}, {"Eva"}, {"Jon"}}},
		{"quotes", "a.csv", "a,b\n\"x, \"\"y\"\"\",\"two\r\nlines\"\n", [][]string{{"a", "b"}, {`x, "y"`, "two\nlines"}}},
		{"carriage returns end the rows", "a.csv", "a,b\r1,2\r3,4\r", [][]string{{"a", "b"}, {"1", "2"}, {"3", "4"}}},
		{"byte order mark", "a.csv", "\xef\xbb\xbf\"a\",b\n1,2\n", [][]string{{"a", "b"}, {"1", "2"}}},
		{"utf-16", "a.csv", string(utf16Bytes("a;ü\n1;ß\n")), [][]string{{"a", "ü"}, {"1", "ß"}}},
		{"empty lines and rows", "a.csv", "\n,\na,b\n\n,\n1,2\n , \n", [][]string{{"a", "b"}, {"", ""}, {"1", "2"}, {" ", " "}}},
		{"names", "a.csv", "a, ,a,column 2\n1,2,3,4\n", [][]string{{"a", "column 2", "a (column 3)", "column 2 (column 4)"}, {"1", "2", "3", "4"}}},
		{"white space in cells stays", "a.csv", " a ,b\n 1 , 2\n", [][]string{{" a ", "b"}, {" 1 ", " 2"}}},
		{"named separator filled up like a row", "a.csv", "sep=,,\na;1,b,c\n1;2,3,4\n", [][]string{{"a;1", "b", "c"}, {"1;2", "3", "4"}}},
		{"one record after an equal sign", "a.csv", "sep=x,b\n1,2\n", [][]string{{"sep=x", "b"}, {"1", "2"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readCSV(t, tt.file, tt.data)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func utf16Bytes(text string) []byte {
	out := []byte{0xff, 0xfe}
	for _, r := range text {
		out = append(out, byte(r), byte(r>>8)) // #nosec G115 -- the texts have only letters below U+FFFF.
	}
	return out
}

// A row with more or fewer cells than names is refused wherever it stands and whatever told the
// separator, because its cells would stand under wrong names. A row without text has none.
func TestCSVRowsOfOtherLengths(t *testing.T) {
	long := "a,b,c\n" + strings.Repeat("1,2,3\n", 60)
	for _, tt := range []struct{ name, file, data, want string }{
		{"a cell with a comma", "a.csv", long + "1,brass, polished,3\n", "line 62 has another number of cells (4) than the names of the columns (3)"},
		{"a broken row", "a.csv", long + "1,brass\npolished,3\n", "line 62 has another number of cells (2)"},
		{"another table", "a.csv", long + "\nname,town\nEva,Bern\n", "line 63 has"},
		{"a file that ends inside a row", "a.csv", long + "1,2", "line 62 has"},
		{"after a quoted line end", "a.csv", "\n,\na,b\n" + strings.Repeat("1,\"x\ny\"\n", 60) + "1,2,3\n", "line 124 has"},
		{"with a named separator", "a.csv", "sep=;\nPrice list\na;b\n1;2\n", "line 3 has another number of cells (2) than the names of the columns (1)"},
		{"tsv", "a.tsv", "a\tb\n1\t2\t3\n", "line 2 has"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readCSV(t, tt.file, tt.data)
			var refused *TableError
			require.ErrorAs(t, err, &refused)
			require.Contains(t, refused.Error(), tt.want)
		})
	}
	rows, err := readCSV(t, "a.csv", long+" \n1,2,3\n , , , \n")
	require.NoError(t, err)
	require.Len(t, rows, 64)
	require.Equal(t, [][]string{{" "}, {"1", "2", "3"}, {" ", " ", " "}}, rows[61:])
}

func TestCSVRefusals(t *testing.T) {
	long := strings.Repeat("1,2\n", 60)
	for _, tt := range []struct{ name, file, data, want string }{
		{"no separator", "a.csv", "Price list, May\nA17\nA18,2,3\n", "no separator"},
		{"other lengths among the first records", "a.csv", "a,b\n1,2\n3\n", "no separator"},
		{"two separators", "a.csv", "a;b,c\n1;2,5\n3;4,5\n", "comma and semicolon"},
		{"tsv without a tab", "a.tsv", "a,b\n1,2\n", "no tab"},
		{"unknown named separator", "a.csv", "sep=:\na:b\n1:2\n", "sep="},
		{"no named separator", "a.csv", "sep=\na,b\n1,2\n", "sep="},
		{"names alone", "a.csv", "a,b\n", "no row"},
		{"names and rows without text", "a.csv", "a,b\n,\n , \n", "no row"},
		{"NUL", "a.csv", "a,b\n" + strings.Repeat("1,2\r\n", 3000) + "12\x0034,5\n", "line 3002 has a NUL"},
		{"NUL near the start", "a.csv", "a,b\n1,2\r\n3,4\r12\x0034,5\n", "line 4 has a NUL"},
		{"NUL in a .tsv", "a.tsv", "a\tb\n1\t\x00\n", "line 2 has a NUL"},
		{"UTF-16 without a mark", "a.csv", "a\x00;\x00b\x00\n\x001\x00;\x00\xe9\x00\n\x00", "line 1 has a NUL"},
		{"open quote", "a.csv", "a,b\n" + long + "3,\"x\n4,5\n", "line 62"},
		{"open quote among the first records", "a.csv", "a,b\n1,2\n3,\"x\n4,5\n", "line 3"},
		{"open quote after a named separator", "a.csv", "sep=,\na,b\n1,2\n3,\"x\n4,5\n", "line 4"},
		{"quote inside a cell without quotes", "a.csv", "a,b\n1,2\n5\" pipe,3\n", "line 3"},
		{"text after a closing quote", "a.csv", "a,b\n1,2\n\"x\"y,3\n4,5\n", "line 3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readCSV(t, tt.file, tt.data)
			var refused *TableError
			require.ErrorAs(t, err, &refused)
			require.Contains(t, refused.Error(), tt.want)
		})
	}
}

// A refusal names a line, never what the file says.
func TestCSVRefusalRepeatsNoContent(t *testing.T) {
	for _, data := range []string{"secret,b\n1,2\nsecret\" x,3\n", "secret\nsecret,1\n1,2,3\n"} {
		_, err := readCSV(t, "a.csv", data)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
}

func TestCSVOfOtherContent(t *testing.T) {
	_, err := readCSV(t, "a.csv", "Gr\xf6\xdfe;b\n1;2\n")
	var invalid *InvalidTextError
	require.ErrorAs(t, err, &invalid)
	require.EqualValues(t, 2, invalid.Offset)
	_, err = readCSV(t, "a.csv", strings.Repeat("a;b\n", 4000)+"\xf6;1\n")
	require.ErrorAs(t, err, &invalid)
	require.EqualValues(t, 16000, invalid.Offset)
	for _, blank := range []string{" \n \n", ",,\n;\n"} {
		_, err = readCSV(t, "a.csv", blank)
		require.ErrorIs(t, err, ErrNoText)
	}
	_, err = readCSV(t, "a.csv", "%PDF-1.7\n")
	require.ErrorIs(t, err, ErrTypeMismatch)
	ft, err := Resolve("a.txt", []byte("a,b\n1,2\n"))
	require.NoError(t, err)
	require.Equal(t, FileTypeText, ft)
}

func TestCSVLimits(t *testing.T) {
	row := "1,2\n"
	data := "a,b\n" + strings.Repeat(row, (domain.MaxContentBytes-4)/len(row))
	rows, err := readCSV(t, "a.csv", data)
	require.NoError(t, err)
	require.Len(t, rows, 1+(domain.MaxContentBytes-4)/len(row))
	_, err = readCSV(t, "a.csv", data+row)
	require.ErrorIs(t, err, ErrContentTooLarge)

	name := strings.Repeat("n", 1000)
	_, err = readCSV(t, "a.csv", name+",b\n"+strings.Repeat(row, maxNamedTableBytes/1000+1))
	var refused *TableError
	require.ErrorAs(t, err, &refused)
	require.Contains(t, refused.Error(), "names")
}

// The stored text of a table, read again as a file that names its separator, stays the same.
func FuzzCSVStoredTextStays(f *testing.F) {
	for _, seed := range []string{"a,b\n1,2\n", "\tb\n\"x\n\ty\"\t2", "a;a;\n1;\"\"\"\";3;4\n;;\n", "sep=|\n x|\r\n1|2\r", "x\n\"\"\n \n1\n", "column 2,\n1,2\n"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data string) {
		for _, name := range []string{"a.csv", "a.tsv"} {
			ft, ctx, err := ResolveForExtraction(t.Context(), name, []byte(data))
			if err != nil {
				continue
			}
			text, err := New(ft).Extract(ctx, strings.NewReader(data))
			if err != nil {
				continue
			}
			for _, again := range []string{"b.csv", "b.tsv"} {
				copied := domain.TableFile(text)
				ft, ctx, err = ResolveForExtraction(t.Context(), again, copied)
				if errors.As(err, new(*InvalidTextError)) || err != nil {
					t.Fatalf("%q: %v", copied, err)
				}
				got, err := New(ft).Extract(ctx, bytes.NewReader(copied))
				if errors.Is(err, ErrContentTooLarge) {
					continue // The line that names the separator did not fit any more.
				}
				if err != nil || got != text {
					t.Fatalf("%q became %q: %v", text, got, err)
				}
			}
		}
	})
}

func TestCSVReadsTheLargestTableQuickly(t *testing.T) {
	var b strings.Builder
	b.WriteString("a,b,c\n")
	for i := 0; b.Len() < domain.MaxContentBytes-40; i++ {
		fmt.Fprintf(&b, "%d,\"x, \"\"y\"\"\",z\n", i)
	}
	rows, err := readCSV(t, "a.csv", b.String())
	require.NoError(t, err)
	require.Greater(t, len(rows), 40_000)
}
