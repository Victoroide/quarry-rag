package pipeline

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embeddinginput"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

// cutKinds returns a document for each way to cut a text.
func cutKinds() map[string]*IngestContext {
	prose := strings.Repeat("The pump needs oil after some hours. ", 20)
	kinds := map[string]*IngestContext{}
	for fileType, text := range map[extractor.FileType]string{
		"": prose, extractor.FileTypeText: "# Manual\n\n" + prose, extractor.FileTypePDF: prose, extractor.FileTypeDOCX: prose,
		extractor.FileTypeDOC: prose, extractor.FileTypeODT: prose, extractor.FileTypeEML: "Subject: Oil\n\n" + prose,
		extractor.FileTypePPTX: "Oil" + domain.SlideBreak + prose, extractor.FileTypeCSV: "Article\tPrice\n" + strings.Repeat("Nut\t2\n", 30),
		extractor.FileTypeXLSX: domain.SheetMark + "Stock\n\nArticle\tPrice\n" + strings.Repeat("Nut\t2\n", 30),
		extractor.FileTypeODS:  domain.SheetMark + "Stock\n\nArticle\tPrice\n" + strings.Repeat("Nut\t2\n", 30),
	} {
		ic := NewIngestContext("10000000-0000-4000-8000-000000000001", text, nil)
		ic.FileName = new("Pump KX-200.pdf")
		if fileType != "" {
			ic.FileType = new(string(fileType))
		}
		kinds[string(fileType)] = ic
	}
	layout := NewIngestContext("10000000-0000-4000-8000-000000000001", prose, nil)
	layout.FileType, layout.LayoutSections = new("pdf"), []domain.LayoutSection{{Page: 1, Text: prose}, {Page: 2, Text: prose}}
	kinds["layout"] = layout
	return kinds
}

// requestRecorder keeps the texts that are sent to the embedding model.
type requestRecorder struct{ texts []string }

func (e *requestRecorder) Embed(_ context.Context, text string) ([]float32, error) {
	e.texts = append(e.texts, text)
	return []float32{1}, nil
}

// The IDs of stored chunks may not change with a release, because a reindex knows a vector by its ID. The requests
// may not either, because stored vectors would no longer fit new ones. The values are those of release 0.23.0.
func TestIDsAndRequestsWithoutNamesStayTheSame(t *testing.T) {
	profile := testutil.OpenAIProfile(t, "../embeddinginput/testdata/cl100k_base.tiktoken.gz", 25)
	type digests struct{ ids, requests string }
	const plain, limited = "2064dfa9fe6d383d", "5f2a76c7e6d8984d" // An ID holds the way to cut and the position, not the text.
	prose := [2]digests{{plain, "9584acd866b651d9"}, {limited, "0a35210b36ab8564"}}
	workbook := [2]digests{{"98e742a9d2f71e70", "62794e6ee9895c1a"}, {"dfd94f9e262a43be", "34d785519798ea4c"}}
	lined := [2]string{"43ef961d17f90429", "853d493d1b8170ff"}
	want := map[string][2]digests{
		"": prose, "pdf": prose, "docx": prose, "doc": prose, "odt": prose, "xlsx": workbook, "ods": workbook,
		"text":   {{plain, "7753d21a0819cfc0"}, {limited, "e732dd388ee152e6"}},
		"eml":    {{plain, "c926b08c587e96e6"}, {limited, "a30b180088895aca"}},
		"csv":    {{"55a69b57aed6d666", "4c9781cbb76db163"}, {"3ed2a046d0e75010", "fc906a4aa3388e36"}},
		"pptx":   {{"8294c2705ee7fac0", "21a497d7d4d3ed57"}, {"30fe8277f0bc1927", "e124182594c0bf0c"}},
		"layout": {{"5320f3508202f1c2", "e55e79a10791cb24"}, {"3186d952dad69ab5", "944ae21f61219233"}},
	}
	require.Len(t, cutKinds(), len(want))
	for name := range want {
		for i, cfg := range []config.Config{
			{ChunkTokenSize: 40, ChunkOverlap: 5, EmbeddingContext: config.EmbeddingContextNone}, {ChunkTokenSize: 40, EmbeddingInputProfile: profile},
		} {
			ic, sent := cutKinds()[name], &requestRecorder{}
			require.NoError(t, NewConfiguredChunkStage(&cfg).Run(t.Context(), ic))
			require.NoError(t, NewEmbedStage(sent, 1).Run(t.Context(), ic))
			require.Greater(t, len(ic.Chunks), 1, name)
			require.Empty(t, ic.EmbeddedName)
			ids, requests := sha256.New(), sha256.New()
			for _, chunk := range ic.Chunks {
				_, _ = fmt.Fprintln(ids, chunk.ID)
			}
			for _, text := range sent.texts {
				_, _ = fmt.Fprintf(requests, `%q\n`, text)
			}
			got := digests{fmt.Sprintf("%x", ids.Sum(nil)[:8]), fmt.Sprintf("%x", requests.Sum(nil)[:8])}
			if name == "xlsx" || name == "ods" { // The lines of the sheets are in the IDs of their rows and in no request.
				require.Equal(t, digests{lined[i], want[name][i].requests}, got, "%s, %d", name, i)
				ic.WithoutSheetLines = true
				require.NoError(t, NewConfiguredChunkStage(&cfg).Run(t.Context(), ic))
				ids.Reset()
				for _, chunk := range ic.Chunks {
					_, _ = fmt.Fprintln(ids, chunk.ID)
				}
				got.ids = fmt.Sprintf("%x", ids.Sum(nil)[:8])
			}
			require.Equal(t, want[name][i], got, "%s, %d", name, i)
		}
	}
}

func TestChunkStageNamesEveryKindOfDocument(t *testing.T) {
	const line = "The pump needs oil after some hours. The pump"
	names := map[string]string{
		"": "Pump KX-200\n" + line, "text": "Pump KX-200\n# Manual", "eml": "Pump KX-200\nSubject: Oil", "pptx": "Pump KX-200\nOil",
		"csv": "Pump KX-200", "xlsx": "Pump KX-200", "ods": "Pump KX-200", "layout": line,
	}
	for name, ic := range cutKinds() {
		want, ok := names[name]
		if !ok {
			want = names[""]
		}
		cfg := config.Config{ChunkTokenSize: 40, EmbeddingContext: config.EmbeddingContextName}
		require.NoError(t, NewConfiguredChunkStage(&cfg).Run(t.Context(), ic))
		require.True(t, strings.HasPrefix(ic.EmbeddedName, want), "%s: %q", name, ic.EmbeddedName)
		named := ic.Chunks

		cfg.EmbeddingContext = config.EmbeddingContextNone
		require.NoError(t, NewConfiguredChunkStage(&cfg).Run(t.Context(), ic))
		require.Empty(t, ic.EmbeddedName, "a name of an earlier attempt does not stay")
		require.Len(t, named, len(ic.Chunks))
		for i, chunk := range ic.Chunks {
			require.NotEqual(t, chunk.ID, named[i].ID)
			chunk.ID = named[i].ID
			require.Equal(t, chunk, named[i], "the name is only in the ID")
		}
	}
}

// Earlier releases stored tables and messages as plain text, whose first line names columns or a mail server.
func TestFilesOfAnotherTypeTodayHaveOnlyTheirFileName(t *testing.T) {
	for file, want := range map[string]string{
		"prices 2026.csv": "prices 2026", "Prices.TSV": "Prices", "offer.eml": "offer", "prices.txt": "prices\nArticle Price",
	} {
		ic := NewIngestContext("doc", "Article\tPrice\nNut\t2", nil)
		ic.FileName, ic.FileType = new(file), new("text")
		require.NoError(t, NewChunkStage(chunker.NewChunker(40, 0)).WithDocumentNames(true).Run(t.Context(), ic))
		require.Equal(t, want, ic.EmbeddedName)
	}
}

func TestEmbedStageSendsTheNameWithEachChunk(t *testing.T) {
	sent := &requestRecorder{}
	ic := NewIngestContext("doc", "", nil)
	ic.Chunks, ic.EmbeddedName = []domain.Chunk{{Text: "one"}, {Text: "two"}}, "pump-7\nManual"
	require.NoError(t, NewEmbedStage(sent, 1).Run(t.Context(), ic))
	require.Equal(t, []string{"pump-7\nManual\none", "pump-7\nManual\ntwo"}, sent.texts)
	require.Equal(t, []string{"one", "two"}, []string{ic.Chunks[0].Text, ic.Chunks[1].Text})
}

// inputProfile returns a profile with the given limits.
func inputProfile(t *testing.T, limits string) *embeddinginput.Profile {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profile.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"provider":"openai","model":"m","revision":"1",`+limits+`}`), 0o600))
	profile, err := embeddinginput.Load(path, embeddinginput.Target{Provider: "openai", Model: "m"})
	require.NoError(t, err)
	return profile
}

// The embedding client refuses an input above the limits, so the name must count.
func TestNamedChunksStayWithinTheInputProfile(t *testing.T) {
	logs := captureLogs(t)
	for limit, profile := range map[string]*embeddinginput.Profile{
		"bytes": inputProfile(t, `"max_bytes":1024`), "characters": inputProfile(t, `"max_characters":1024`),
		"tokens": testutil.OpenAIProfile(t, "../embeddinginput/testdata/cl100k_base.tiktoken.gz", 256),
	} {
		for kind, ic := range cutKinds() {
			for _, file := range []string{"Pump KX-200.pdf", strings.Repeat("😀", 400), strings.Repeat("Обслуживание насоса ", 20), strings.Repeat("操作", 90)} {
				ic.RawText = strings.Replace(ic.RawText, "Nut", strings.Repeat("Nut and washer ", 40), 1)
				ic.FileName = &file
				cfg := config.Config{ChunkTokenSize: 8192, EmbeddingContext: config.EmbeddingContextName, EmbeddingInputProfile: profile}
				require.NoError(t, NewConfiguredChunkStage(&cfg).Run(t.Context(), ic), "%s, %s", limit, kind)
				require.NotEmpty(t, ic.EmbeddedName)
				require.NoError(t, profile.AllowsPrefix(t.Context(), ic.EmbeddedName+"\n"), "%s, %s: %q", limit, kind, ic.EmbeddedName)
				for _, chunk := range ic.Chunks {
					_, err := profile.Check(t.Context(), domain.EmbeddingInput(ic.EmbeddedName, chunk.Text))
					require.NoError(t, err, "%s, %s: %q", limit, kind, chunk.Text)
				}
			}
		}
	}
	require.NotContains(t, logs.text(), "KX-200", "a name can hold personal data")
}

// One letter with many marks cannot be divided. It fills the profile, so there is no room for a name.
func TestANameNeverRefusesADocument(t *testing.T) {
	const line = "the vectors of a document hold no name"
	profile := inputProfile(t, `"max_bytes":1024`)
	run := func(context string, marks int) (*IngestContext, []string, error) {
		ic, sent := NewIngestContext("doc", "Short text.\n\nx"+strings.Repeat("\u0301", marks), nil), &requestRecorder{}
		ic.FileName, ic.FileType = new("Pump KX-200.txt"), new("text")
		cfg := config.Config{ChunkTokenSize: 512, EmbeddingContext: context, EmbeddingInputProfile: profile}
		err := NewConfiguredChunkStage(&cfg).Run(t.Context(), ic)
		if err == nil {
			err = NewEmbedStage(sent, 1).Run(t.Context(), ic)
		}
		return ic, sent.texts, err
	}
	logs := captureLogs(t)
	plain, requests, err := run(config.EmbeddingContextNone, 490)
	require.NoError(t, err)
	require.NotContains(t, logs.text(), line)
	named, sent, err := run(config.EmbeddingContextName, 490)
	require.NoError(t, err)
	require.Empty(t, named.EmbeddedName)
	require.Equal(t, plain.Chunks, named.Chunks)
	require.Equal(t, requests, sent)
	require.Contains(t, logs.text(), line)
	require.NotContains(t, logs.text(), "KX-200")

	small, _, err := run(config.EmbeddingContextName, 50)
	require.NoError(t, err)
	require.Equal(t, "Pump KX-200\nShort text.", small.EmbeddedName)

	_, _, without := run(config.EmbeddingContextNone, 600)
	_, _, with := run(config.EmbeddingContextName, 600)
	require.ErrorIs(t, without, domain.ErrPermanent)
	require.EqualError(t, with, without.Error())
}
