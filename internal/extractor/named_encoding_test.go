package extractor

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func extractNamed(t *testing.T, name, data, encoding string) (string, FileType, error) {
	t.Helper()
	ft, ctx, err := ResolveEncoded(t.Context(), name, []byte(data), encoding)
	if err != nil {
		return "", ft, err
	}
	text, err := New(ft).Extract(ctx, bytes.NewReader([]byte(data)))
	return text, ft, err
}

func TestNamedEncoding(t *testing.T) {
	for _, tt := range []struct{ file, data, encoding, want string }{
		{"a.txt", "Gr\xf6\xdfe 5\x80", "windows-1252", "Größe 5€"},
		{"a.md", "caf\xe9", "Windows-1252", "café"},
		{"notes", "caf\xe9", "windows-1252", "café"},
		{"a.csv", "Gr\xf6\xdfe;Preis\n1;2\x80\n", "windows-1252", "Größe\tPreis\n1\t2€"},
		{"a.tsv", "Gr\xf6\xdfe\tb\n1\t2\n", "windows-1252", "Größe\tb\n1\t2"},
		{"a.txt", "plain", "windows-1252", "plain"},
		// The caller decides: these bytes are also valid UTF-8.
		{"a.txt", "\xc3\xa9", "windows-1252", "Ã©"},
		{"a.txt", "\xc3\xa9", "utf-8", "é"},
		{"a.txt", "\xff\xfea\x00", "utf-8", "a"},
		{"a.csv", "é;b\n1;2\n", "UTF-8", "é\tb\n1\t2"},
		{"a.txt", "é", "", "é"},
		// The first wrong byte can lie behind the sample that decides about the type.
		{"a.txt", string(bytes.Repeat([]byte("x"), 9000)) + "\xe9", "windows-1252", string(bytes.Repeat([]byte("x"), 9000)) + "é"},
	} {
		got, _, err := extractNamed(t, tt.file, tt.data, tt.encoding)
		require.NoError(t, err, "%s %q", tt.file, tt.encoding)
		require.Equal(t, tt.want, got)
	}
}

func TestNamedEncodingRefusals(t *testing.T) {
	_, _, err := extractNamed(t, "a.txt", "x", "latin1")
	require.ErrorIs(t, err, ErrUnknownEncoding)
	for name, data := range map[string]string{
		"a.pdf": "%PDF-1.4\n", "a.html": "<p>caf\xe9</p>", "a.HTM": "<p>x</p>", "b.docx": string(docxPartsBytes(t, map[string]string{"word/document.xml": "document"})),
	} {
		for _, encoding := range []string{"windows-1252", "utf-8"} {
			_, _, err = extractNamed(t, name, data, encoding)
			require.ErrorIs(t, err, ErrEncodingNotRead, name)
		}
	}
	for _, name := range []string{"a.txt", "a.csv"} {
		for _, mark := range []string{"\xef\xbb\xbf", "\xff\xfe", "\xfe\xff"} {
			_, _, err = extractNamed(t, name, mark+"a;b\n1;2", "windows-1252")
			require.ErrorIs(t, err, ErrEncodingContradicted, "%s %q", name, mark)
		}
		// Windows-1252 has no letter for 0x81.
		_, _, err = extractNamed(t, name, "a;b\n1;\x81\n", "windows-1252")
		var invalid *InvalidTextError
		require.ErrorAs(t, err, &invalid)
		require.EqualValues(t, 6, invalid.Offset)
		require.Equal(t, "windows-1252", invalid.Named)
		_, _, err = extractNamed(t, name, "a;b\n1;\x00\xe9\n", "windows-1252")
		if name == "a.csv" {
			require.EqualError(t, err, "line 2 has a NUL character, so the file is damaged or in another encoding")
			continue
		}
		require.ErrorIs(t, err, ErrUnsupportedType)
	}
	_, _, err = extractNamed(t, "a.txt", "caf\xe9", "utf-8")
	var invalid *InvalidTextError
	require.ErrorAs(t, err, &invalid)
	require.Empty(t, invalid.Named)
	_, _, err = extractNamed(t, "a.txt", "%PDF-1.4\n", "windows-1252")
	require.ErrorIs(t, err, ErrTypeMismatch)
}
