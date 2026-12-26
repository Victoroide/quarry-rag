package chunker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/stretchr/testify/require"
)

func TestDocumentName(t *testing.T) {
	for _, tc := range []struct{ name, file, text, fileType, want string }{
		{"Word file", "Pump KX-200.docx", "\n \n12.03.\nOperating manual\n\nThe pump", "docx", "Pump KX-200\nOperating manual"},
		{"text sent as JSON", "", "Opening hours\nMonday to Friday", "", "Opening hours"},
		{"JSON text without a letter", "", "12\n13", "", ""},
		{"file without a letter in its text", "4.txt", "12\n13", "text", "4"},
		{"CSV file", "prices 2026.csv", "Article\tPrice\nNut\t2", "csv", "prices 2026"},
		{"Excel workbook", "Stock.xlsx", "Sheet1\nArticle\tPrice", "xlsx", "Stock"},
		{"OpenDocument workbook", "Stock.ods", "Sheet1\nArticle\tPrice", "ods", "Stock"},
		{"OpenDocument text", "Rules.odt", "House rules\nNo smoking", "odt", "Rules\nHouse rules"},
		{"message", "mail 7.eml", "Subject: Offer <b>17</b>\nFrom: a", "eml", "mail 7\nSubject: Offer <b>17</b>"},
		{"slides", "talk.pptx", domain.SlideBreak + "Opening\nNext", "pptx", "talk\nOpening"},
		{"page", "help.html", "<!DOCTYPE html><html><head><style>p {}</style></head><body><h1>Help &amp; contact</h1><p>Call</p></body></html>", "text", "help\nHelp & contact"},
		{"Chinese", "操作手册.pdf", "水泵 操作手册\n第一章", "pdf", "操作手册\n水泵 操作手册"},
		{"Japanese in full width", "ＫＸ２００.pdf", "取扱説明書\r\n第1章", "pdf", "KX200\n取扱説明書"},
		{"Korean with separate letters", "\u1112\u1161\u11ab.txt", "안내", "text", "한\n안내"},
		{"accents with separate marks", "U\u0308bersicht.txt", "Cafe\u0301", "text", "Übersicht\nCafé"},
		{"control characters", "a\x00b\nc\u202e\ufeff.txt", "\x07Title\tof\x1bthe\u200b text\x0bNext", "text", "a b c\nTitle of the text"},
		{"line ends of other systems", "", "One\u2028Two", "", "One"},
		{"number at the end", "Manual 1.2", "", "text", "Manual 1.2"},
		{"version at the end", "Report v1.2b", "", "text", "Report v1.2b"},
		{"letter after a dot", "Smith.J", "", "text", "Smith.J"},
		{"picture of a page", "Invoice 17.JPG", "Total 20", "jpeg", "Invoice 17\nTotal 20"},
		{"two endings", "page.html.txt", "", "text", "page.html"},
		{"only an ending", ".env", "", "text", ".env"},
		{"dot at the end", "Report.", "", "text", "Report."},
		{"spaces only", "  .txt", "", "text", ".txt"},
		{"type of a later release", "a.new", "First\nSecond", "new", "a.new\nFirst"},
	} {
		require.Equal(t, tc.want, DocumentName(tc.file, tc.text, tc.fileType), tc.name)
	}
	for _, ending := range slices.Concat(domain.UploadExtensions, domain.PictureExtensions) {
		require.Equal(t, "Report v1.2b", DocumentName("Report v1.2b"+ending, "", "text"), ending)
	}
}

func TestDocumentNameIsLimitedToWholeWords(t *testing.T) {
	long := strings.Repeat("maintenance ", 60)
	for _, tc := range []struct {
		name, file, text string
		want             func(name string) bool
	}{
		{"long file name", long + ".txt", "Title", func(name string) bool {
			return strings.Trim(strings.ReplaceAll(name, "maintenance", ""), " ") == ""
		}},
		{"long line", "pump.txt", long, func(name string) bool {
			line, ok := strings.CutPrefix(name, "pump\n")
			return ok && len(line) > 100 && strings.HasSuffix(line, "maintenance")
		}},
		{"words joined by underscores", strings.Repeat("annual_", 60) + ".txt", "", func(name string) bool {
			return len(name) > 100 && strings.HasSuffix(strings.TrimRight(name, "_"), "annual")
		}},
		{"Chinese without spaces", strings.Repeat("水", 200) + ".pdf", "标题", func(name string) bool {
			return name == strings.Repeat("水", maxNameTokens)
		}},
		{"Thai marks stay with their letter", "", strings.Repeat("ที่", 100), func(name string) bool {
			return name != "" && strings.Trim(strings.ReplaceAll(name, "ที่", ""), " ") == ""
		}},
		{"one word above the limit in the file name", strings.Repeat("x", 1000) + ".txt", "Title", func(name string) bool { return name == "Title" }},
		{"one word above the limit in the text", "pump.txt", strings.Repeat("x", 1000), func(name string) bool { return name == "pump" }},
	} {
		name := DocumentName(tc.file, tc.text, "text")
		require.True(t, tc.want(name), "%s: %q", tc.name, name)
		require.LessOrEqual(t, EstimateTokens(name), maxNameTokens, tc.name)
		require.Equal(t, strings.TrimSpace(name), name, tc.name)
	}
	exact := strings.TrimSpace(strings.Repeat("ab ", 49))
	require.Equal(t, maxNameTokens, EstimateTokens(exact))
	require.Equal(t, exact, DocumentName("", exact, ""))
	require.Equal(t, exact, DocumentName("", exact+" cd", ""))
}

func TestFitNameShortensByWholeWords(t *testing.T) {
	load := func(limits string) *embeddinginput.Profile {
		path := filepath.Join(t.TempDir(), "profile.json")
		require.NoError(t, os.WriteFile(path, []byte(`{"provider":"openai","model":"m","revision":"1",`+limits+`}`), 0o600))
		profile, err := embeddinginput.Load(path, embeddinginput.Target{Provider: "openai", Model: "m"})
		require.NoError(t, err)
		return profile
	}
	long := strings.TrimSpace(strings.Repeat("насос ", 40))
	for _, tc := range []struct {
		name    string
		profile *embeddinginput.Profile
		want    string
	}{
		{long, nil, long},
		{"pump-7\nManual", load(`"max_bytes":1024`), "pump-7\nManual"},
		{"pump-7\nManual", load(`"max_bytes":56`), "pump-7\nManual"}, // The line break after the name counts too.
		{"pump-7\nManual", load(`"max_bytes":55`), "pump-7"},
		{"pump-7\nManual", load(`"max_characters":55`), "pump-7"},
		{"pump-7\nManual", load(`"max_bytes":8`), ""},
		{"", load(`"max_bytes":8`), ""},
	} {
		got, err := FitName(t.Context(), tc.name, tc.profile)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	short, err := FitName(t.Context(), long, load(`"max_bytes":1024`))
	require.NoError(t, err)
	require.Less(t, len(short), 256)
	require.Greater(t, len(short), 200)
	require.True(t, strings.HasSuffix(short, "насос"), short)

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = FitName(ended, "pump-7", load(`"max_bytes":1024`))
	require.ErrorIs(t, err, context.Canceled)
}

func FuzzDocumentName(f *testing.F) {
	f.Add("a.docx", "Title\nText", "docx")
	f.Add("\xff\x00.txt", "\u202e\x00水泵", "text")
	f.Add("", "<p>a</p>", "")
	f.Fuzz(func(t *testing.T, file, text, fileType string) {
		name := DocumentName(file, text, fileType)
		if EstimateTokens(name) > maxNameTokens || name != strings.TrimSpace(name) || strings.ToValidUTF8(name, "") != name {
			t.Fatalf("%q", name)
		}
		if strings.ContainsFunc(strings.Replace(name, "\n", "", 1), unicode.IsControl) {
			t.Fatalf("control character in %q", name)
		}
	})
}

func TestNameChunksChangesOnlyTheIDs(t *testing.T) {
	cut := func(name string) []domain.Chunk {
		chunks := NewChunker(10, 0).Chunk("doc", strings.Repeat("One more sentence of this text. ", 9))
		NameChunks(chunks, name)
		return chunks
	}
	plain, first, second := cut(""), cut("pump-7"), cut("pump-8")
	require.Equal(t, NewChunker(10, 0).Chunk("doc", strings.Repeat("One more sentence of this text. ", 9)), plain)
	require.Equal(t, first, cut("pump-7"))
	seen := map[domain.ChunkID]bool{}
	for i := range plain {
		for _, chunk := range []domain.Chunk{plain[i], first[i], second[i]} {
			require.False(t, seen[chunk.ID])
			seen[chunk.ID] = true
			require.Equal(t, chunk.ID, domain.StoredChunkID(chunk.ID))
			chunk.ID = plain[i].ID
			require.Equal(t, plain[i], chunk)
		}
	}
}
