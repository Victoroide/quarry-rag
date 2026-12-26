package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/stretchr/testify/require"
)

// lineStore answers whether the login may store the lines of sheets, and notes what it gets.
type lineStore struct {
	metricJobStore
	allowed   bool
	err       error
	asked     int
	completed *domain.Job
	chunks    []domain.Chunk
}

func (s *lineStore) MayStoreSheetLines(context.Context) (bool, error) {
	s.asked++
	return s.allowed, s.err
}

func (s *lineStore) CompleteJob(_ context.Context, job domain.Job, chunks []domain.Chunk, _ domain.IndexObservation) (bool, error) {
	s.completed, s.chunks = &job, chunks
	return true, nil
}

type countingEmbedder struct{ calls int }

func (e *countingEmbedder) Embed(context.Context, string) ([]float32, error) {
	e.calls++
	return []float32{1, 2}, nil
}

// The question comes before the embeddings are paid, and the store has to know the answer: it could not write
// the lines, and the workbook has to count as outdated.
func TestAWorkbookIsStoredWithoutTheLinesThatTheLoginMayNotWrite(t *testing.T) {
	rows := [][]string{{"Town", "Staff"}, {"Aach", "7"}}
	book := domain.FormatSheets([]domain.SheetTable{{Name: "2023", Titles: []string{"Shops"}, Rows: rows}})
	for name, tc := range map[string]struct {
		fileType, text string
		store          lineStore
		asked, lines   int
		without        bool
	}{
		"allowed":      {"xlsx", book, lineStore{allowed: true}, 1, 1, false},
		"denied":       {"xlsx", book, lineStore{}, 1, 0, true},
		"denied, ods":  {"ods", book, lineStore{}, 1, 0, true},
		"not a sheet":  {"csv", domain.FormatTable(rows), lineStore{}, 0, 0, false},
		"not answered": {"xlsx", book, lineStore{err: errors.New("no answer")}, 1, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			store, embedder := &tc.store, &countingEmbedder{}
			store.metricJobStore = metricJobStore{leaseTestStore: leaseStore(0), complete: true}
			stages := []pipeline.Stage{pipeline.NewChunkStage(chunker.NewChunker(512, 0)), pipeline.NewEmbedStage(embedder, 1)}
			w := New(store, stages, nil, Options{Metrics: metrics.NewService(nil)})
			w.process(t.Context(), domain.Job{Document: domain.Document{ID: "doc", FileType: &tc.fileType, Content: tc.text}})
			require.Equal(t, tc.asked, store.asked)
			if store.err != nil {
				require.Nil(t, store.completed)
				require.Zero(t, embedder.calls, "nothing is paid")
				return
			}
			require.NotNil(t, store.completed)
			require.Equal(t, tc.without, store.completed.Document.WithoutSheetLines)
			lines := 0
			for _, chunk := range store.chunks {
				if chunk.SheetLine != nil {
					lines++
				}
			}
			require.Equal(t, tc.lines, lines)
			require.Equal(t, len(store.chunks), embedder.calls)
		})
	}
}
