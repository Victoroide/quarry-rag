package pipeline

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestChunkStageProducesFeasibleExactProfilePartition(t *testing.T) {
	profile := testutil.OpenAIProfile(t, "../embeddinginput/testdata/cl100k_base.tiktoken.gz", 1)
	stage := NewChunkStageWithEmbeddingProfile(chunker.NewChunker(3, 1), profile)
	ic := NewIngestContext("doc", "测试测试", nil)
	require.NoError(t, stage.Run(t.Context(), ic))
	require.Len(t, ic.Chunks, 2)
	for i, chunk := range ic.Chunks {
		require.Equal(t, "测试", chunk.Text)
		require.Equal(t, i, chunk.Index)
	}
}

func TestConfiguredChunkStageFollowsEachSetting(t *testing.T) {
	const text = "The first line of a text\nends here. A second sentence follows it. A third sentence ends the text of this test."
	cut := func(change func(*config.Config)) []domain.Chunk {
		cfg := config.Config{ChunkTokenSize: 20}
		change(&cfg)
		ic := NewIngestContext("doc", text, nil)
		require.NoError(t, NewConfiguredChunkStage(&cfg).Run(t.Context(), ic))
		return ic.Chunks
	}
	base := cut(func(*config.Config) {})
	profile := testutil.OpenAIProfile(t, "../embeddinginput/testdata/cl100k_base.tiktoken.gz", 5)
	for name, change := range map[string]func(*config.Config){
		"CHUNK_TOKEN_SIZE":                func(c *config.Config) { c.ChunkTokenSize = 10 },
		"CHUNK_OVERLAP":                   func(c *config.Config) { c.ChunkOverlap = 10 },
		"EMBEDDING_INPUT_PROFILE":         func(c *config.Config) { c.EmbeddingInputProfile = profile },
		"PRESERVE_SOURCE_LINE_BOUNDARIES": func(c *config.Config) { c.PreserveSourceLineBoundaries = true },
	} {
		require.NotEqual(t, base, cut(change), name)
	}
}

func TestChunkStageReadsTablesAndPagesOnlyInText(t *testing.T) {
	const text = "Article\tAmount\tPrice\nScrew\t\t15\nNut\t1\t2\n\n<ol>\n<li>Step</li>\n</ol>"
	const shown, extracted = "Article Amount Price Screw | 15 Nut 1 2\n\n1. Step", "Article Amount Price Screw 15 Nut 1 2\n\nStep"
	for fileType, want := range map[string]string{"": shown, "text": shown, "pdf": extracted, "docx": extracted, "doc": extracted, "pptx": extracted} {
		for _, boundaries := range []bool{false, true} {
			ic := NewIngestContext("doc", text, nil)
			if fileType != "" {
				ic.FileType = &fileType
			}
			require.NoError(t, NewChunkStage(chunker.NewChunker(512, 0)).WithSourceLineBoundaries(boundaries).Run(t.Context(), ic))
			require.Len(t, ic.Chunks, 1)
			require.Equal(t, want, ic.Chunks[0].Text, fileType)
		}
	}
	const code = "<!DOCTYPE html><p>This example hides a word</p><div hidden>Hello</div>"
	ic := NewIngestContext("doc", code, nil)
	ic.LayoutSections = []domain.LayoutSection{{Text: code, Page: 1}}
	require.NoError(t, NewChunkStage(chunker.NewChunker(512, 0)).Run(t.Context(), ic))
	require.Contains(t, ic.Chunks[0].Text, "Hello")
}

// concurrentIngestEmbedder keeps every call open until the limit of calls is open at once, so the
// overlap does not depend on how soon the workers start. A stage that runs fewer calls never reaches
// the limit, and each call then ends by the guard.
type concurrentIngestEmbedder struct {
	active, peak atomic.Int32
	limit        int32
	full         chan struct{}
	once         sync.Once
}

func (e *concurrentIngestEmbedder) Embed(ctx context.Context, _ string) ([]float32, error) {
	n := e.active.Add(1)
	defer e.active.Add(-1)
	for old := e.peak.Load(); n > old; old = e.peak.Load() {
		if e.peak.CompareAndSwap(old, n) {
			break
		}
	}
	if n >= e.limit {
		e.once.Do(func() { close(e.full) })
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.full:
		return []float32{1}, nil
	case <-time.After(time.Second):
		return []float32{1}, nil
	}
}
func TestEmbedStageRunsConcurrently(t *testing.T) {
	e := &concurrentIngestEmbedder{limit: 3, full: make(chan struct{})}
	ic := NewIngestContext("doc", "", nil)
	ic.Chunks = make([]domain.Chunk, 8)
	require.NoError(t, NewEmbedStage(e, 3).Run(t.Context(), ic))
	require.Equal(t, int32(3), e.peak.Load())
	for _, ch := range ic.Chunks {
		require.Equal(t, []float32{1}, ch.Embedding)
	}
}

type tenantRecordingStore struct {
	domain.VectorStore
	chunks []domain.Chunk
}

func (s *tenantRecordingStore) Upsert(_ context.Context, _ string, chunks []domain.Chunk) error {
	s.chunks = append(s.chunks, chunks...)
	return nil
}

func TestPersistLabelsOwnedChunksWithTheirTenant(t *testing.T) {
	for _, tenant := range []string{"tenant-a", ""} {
		ic := NewIngestContext("doc", "text", nil)
		ic.Tenant = tenant
		ic.Chunks = []domain.Chunk{{ID: "chunk", Embedding: []float32{1}}}
		store := &tenantRecordingStore{}
		require.NoError(t, NewPersistStage(store).Run(t.Context(), ic))
		require.Len(t, store.chunks, 1)
		label, labeled := store.chunks[0].Metadata[domain.VectorTenantKey]
		require.Equal(t, tenant != "", labeled)
		if labeled {
			require.Equal(t, tenant, label)
		}
	}
}

// A caller that writes the vectors itself gives them the labels of an upload.
func TestLabelVectorsLabelsLikeAnUpload(t *testing.T) {
	for _, docType := range []string{"manual", ""} {
		for name, tag := range map[string]func(*IngestContext){
			"tagged":   func(ic *IngestContext) { ic.VectorRevision, ic.VectorAttempt = "incarnation", "attempt" },
			"manifest": func(ic *IngestContext) { ic.RevisionID, ic.ManifestIncarnation = "revision", uuid.NewString() },
		} {
			chunks := []domain.Chunk{{ID: "a", Index: 0, Embedding: []float32{1}}, {ID: "b", Index: 1, Embedding: []float32{1}, Metadata: map[string]any{"pages": []int{2}}}}
			ic := NewIngestContext("doc", "text", nil)
			ic.DocType, ic.Collection, ic.Tenant = docType, "manuals", "tenant-a"
			tag(ic)
			labeled := *ic
			labeled.Metadata = nil
			for _, chunk := range chunks {
				ic.Chunks = append(ic.Chunks, chunk)
				chunk.Metadata = maps.Clone(chunk.Metadata)
				labeled.Chunks = append(labeled.Chunks, chunk)
			}
			store := &tenantRecordingStore{}
			ic.MutateVectors = func(ctx context.Context, upsert func(context.Context) error) error { return upsert(ctx) }
			require.NoError(t, NewPersistStage(store).Run(t.Context(), ic))
			require.NoError(t, LabelVectors(&labeled))
			require.Equal(t, store.chunks, labeled.Chunks, name)
			require.Equal(t, "tenant-a", labeled.Chunks[1].Metadata[domain.VectorTenantKey])
		}
	}
	require.ErrorContains(t, LabelVectors(&IngestContext{RevisionID: "revision", ManifestIncarnation: "none"}), "manifest incarnation")
}

// The second slide is hidden, so its place in the text is empty.
func TestChunkStageNamesTheSlides(t *testing.T) {
	kind, text := "pptx", strings.Join([]string{"First slide", "", "Third\nslide", strings.Repeat("Fourth slide. ", 120)}, domain.SlideBreak)
	for _, boundaries := range []bool{false, true} {
		ic := NewIngestContext("deck", text, nil)
		ic.FileType = &kind
		require.NoError(t, NewChunkStage(chunker.NewChunker(512, 64)).WithSourceLineBoundaries(boundaries).Run(t.Context(), ic))
		require.Len(t, ic.Chunks, 2)
		require.Equal(t, "First slide\n\nThird slide", ic.Chunks[0].Text)
		require.Equal(t, []int{1, 3}, ic.Chunks[0].Metadata["pages"])
		require.Equal(t, []int{4}, ic.Chunks[1].Metadata["pages"])
		require.Equal(t, boundaries, ic.Chunks[0].SourceLineBoundaries != nil)
	}
}

func TestChunkStageUsesLayoutSectionsWhenPresent(t *testing.T) {
	stage := NewChunkStage(chunker.NewChunker(64, 8))
	ic := NewIngestContext("doc-layout", "fallback", nil)
	ic.LayoutSections = []domain.LayoutSection{
		{Page: 1, TableID: "p1-t1", RowID: "p1-t1-r1", Text: "Key: Status | Value: Ready"},
	}
	require.NoError(t, stage.Run(t.Context(), ic))
	require.Len(t, ic.Chunks, 1)
	require.Equal(t, []int{1}, ic.Chunks[0].Metadata["pages"])
	require.Equal(t, []string{"p1-t1"}, ic.Chunks[0].Metadata["table_ids"])
	require.Equal(t, []string{"p1-t1-r1"}, ic.Chunks[0].Metadata["row_ids"])
}

// A table is cut between its rows, with the names of its columns in every chunk. The same text
// of another type is cut as before.
func TestChunkStageCutsTablesBetweenRows(t *testing.T) {
	rows := [][]string{{"Article", "Net price"}}
	for i := range 60 {
		rows = append(rows, []string{fmt.Sprintf("Valve %d", i), fmt.Sprintf("%d,50", i)})
	}
	ic := NewIngestContext("table", domain.FormatTable(rows), nil)
	ic.FileType = new("csv")
	require.NoError(t, NewChunkStage(chunker.NewChunker(64, 8)).WithSourceLineBoundaries(true).Run(t.Context(), ic))
	require.Greater(t, len(ic.Chunks), 2)
	found := 0
	for _, chunk := range ic.Chunks {
		require.Contains(t, chunk.Text, "Net price")
		for _, line := range strings.Split(chunk.Text, "\n") {
			if strings.Contains(line, "Valve") {
				require.Contains(t, line, ",50")
				found++
			}
		}
	}
	require.Equal(t, 60, found)
	tables := ic.Chunks
	ic.FileType = new("text")
	require.NoError(t, NewChunkStage(chunker.NewChunker(64, 8)).Run(t.Context(), ic))
	require.NotEqual(t, tables[0].Text, ic.Chunks[0].Text)
}

func TestChunkStageKeepsTheMarkupInAMessage(t *testing.T) {
	const text = "Subject: Use of <b> and <div>\n\n<script>\nvar price = 5;\n</script>"
	for _, boundaries := range []bool{false, true} {
		stage := NewChunkStage(chunker.NewChunker(512, 0)).WithSourceLineBoundaries(boundaries)
		ic := &IngestContext{DocumentID: "message", RawText: text, FileType: new("eml")}
		require.NoError(t, stage.Run(t.Context(), ic))
		require.Len(t, ic.Chunks, 1)
		require.Equal(t, strings.Fields(text), strings.Fields(ic.Chunks[0].Text))
	}
}
