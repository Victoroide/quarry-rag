package postgres

import (
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestStoredScanKeepsItsPages(t *testing.T) {
	for name, tc := range map[string]struct {
		text  string
		pages [][]int
	}{
		"pages":           {text: "The first page names the supplier." + domain.SlideBreak + domain.SlideBreak + "The third page names the price.", pages: [][]int{{1}, {3}}},
		"without borders": {text: "The first page names the supplier.\nThe next line names the price.", pages: [][]int{nil, nil}},
	} {
		t.Run(name, func(t *testing.T) {
			c := scanDatabase(t)
			scan := newScan(1, 1000)
			kind := "pdf"
			scan.req.Document.FileType = &kind
			require.Equal(t, domain.AcceptAccepted, scan.store(t, c).Outcome)
			job := claimScan(t, c)
			require.NoError(t, c.StoreOCRText(t.Context(), job, tc.text))

			cut := chunker.NewChunker(8, 0).ForExtractedText()
			var chunks []domain.Chunk
			var err error
			if sections := domain.ScanSections(tc.text); sections != nil {
				chunks, err = cut.ChunkLayout(t.Context(), job.Document.ID, sections, nil)
			} else {
				chunks, err = cut.ChunkForEmbedding(t.Context(), job.Document.ID, tc.text, nil)
			}
			require.NoError(t, err)
			require.Len(t, chunks, len(tc.pages))
			done, err := c.CompleteJob(t.Context(), job, chunks, domain.IndexObservation{})
			require.NoError(t, err)
			require.True(t, done)

			snapshot, err := c.LoadDocumentSnapshot(t.Context(), string(job.Document.ID))
			require.NoError(t, err)
			require.Len(t, snapshot.Chunks, len(tc.pages))
			for i, pages := range tc.pages {
				got, _ := snapshot.Chunks[i].Metadata[domain.LayoutPagesKey].([]int)
				require.Equal(t, pages, got, "chunk %d for a reindex", i)
			}
			stored, err := c.LoadStoredDocument(t.Context(), string(job.Document.ID))
			require.NoError(t, err)
			require.Equal(t, domain.ScanSections(tc.text), stored.Sections, "for a new cut")
			require.WithinDuration(t, time.Now(), *stored.completedAt, time.Minute)
			var numbered bool
			require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT d.table_rows IS NOT NULL OR EXISTS(SELECT 1 FROM chunks WHERE document_id=d.id AND table_row_first IS NOT NULL)
				FROM documents d WHERE d.id=$1`, string(job.Document.ID)).Scan(&numbered))
			require.False(t, numbered, "a scan has no row numbers")
		})
	}
}
