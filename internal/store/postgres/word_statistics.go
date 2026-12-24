package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/jackc/pgx/v5"
)

const (
	// storeSample is how many chunks tell how common a word is in the whole store. They
	// are the first by ID. An ID is a hash, so they are a random sample, and the same
	// one for every process that reads it at the same time.
	storeSample = 5000
	// scopeSample is the same for the chunks that match the conditions of a search.
	scopeSample = 2000
	// sampleChange is the part by which a store has to grow or shrink for a new sample.
	sampleChange = 0.2
	// sampleAge is the longest that a sample is used. The texts of a store can all change
	// while the number of its chunks stays the same.
	sampleAge = time.Hour
	// wordRefresh is the time between two counts of the chunks without words. A count
	// that takes long is made less often, so that it needs at most a hundredth of the time.
	wordRefresh     = time.Minute
	refreshPerCount = 100
)

// wordKnowledge is what a process knows about the words of the whole store.
type wordKnowledge struct {
	chunks, missing int64
	sampledAt       int64     // Number of chunks when the sample was read.
	sampledOn       time.Time // When that was.
	read            int
	holders         map[int32][]int32 // For each word the positions of its chunks in the sample.
}

// sample returns the holders of the words of a question.
func (k *wordKnowledge) sample(numbers []int32) wordSample {
	sample := wordSample{read: k.read, counts: make([]int, len(numbers)), holders: make([][]int32, len(numbers))}
	for i, number := range numbers {
		sample.holders[i] = k.holders[number]
		sample.counts[i] = len(sample.holders[i])
	}
	return sample
}

// Words returns the table of words that the store keeps, or nil without WithChunkWords.
func (s *VectorStore) Words() *ChunkWords { return s.words }

// Refresh counts the chunks without words, and reads a new sample of the store when it has
// changed much. Until the first call, while a chunk has no words, and while the table
// is not as Create made it, QueryWords gives no hits, because chunks would be missing
// silently or have the words of an old text.
func (w *ChunkWords) Refresh(ctx context.Context) error {
	state, err := w.State(ctx)
	if err != nil {
		return err
	}
	next := &wordKnowledge{chunks: state.Chunks, missing: state.Missing}
	if !state.Exists {
		next.missing = max(1, state.Missing)
	}
	if state.Exists {
		if err := w.Check(ctx); err != nil {
			next.missing = max(1, state.Missing)
			w.known.Store(next)
			return err
		}
	}
	if next.missing == 0 {
		before := w.known.Load()
		if before != nil && before.holders != nil && time.Since(before.sampledOn) < sampleAge &&
			math.Abs(float64(state.Chunks-before.sampledAt)) < sampleChange*float64(before.sampledAt) {
			next.sampledAt, next.sampledOn, next.read, next.holders = before.sampledAt, before.sampledOn, before.read, before.holders
		} else if err := w.readSample(ctx, next); err != nil {
			return err
		}
	}
	w.known.Store(next)
	return nil
}

func (w *ChunkWords) readSample(ctx context.Context, into *wordKnowledge) error {
	rows, err := w.client.Pool.Query(ctx, w.statement(`SELECT `+wordNumbersSQL+` FROM (SELECT words FROM {words} ORDER BY chunk_id LIMIT $1) sample`), storeSample)
	if err != nil {
		return fmt.Errorf("postgres: read a sample of the words: %w", err)
	}
	into.sampledAt, into.sampledOn, into.holders = into.chunks, time.Now(), make(map[int32][]int32)
	var numbers []int32
	position := int32(0)
	_, err = pgx.ForEachRow(rows, []any{&numbers}, func() error {
		for _, number := range numbers {
			into.holders[number] = append(into.holders[number], position)
		}
		position++
		return nil
	})
	into.read = int(position)
	if err != nil {
		return fmt.Errorf("postgres: read a sample of the words: %w", err)
	}
	return nil
}

// Maintain calls Refresh until ctx ends. It logs when chunks have no words, once for
// each change of their number to or from zero.
func (w *ChunkWords) Maintain(ctx context.Context) {
	complete := true
	for {
		start := time.Now()
		err := w.Refresh(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			slog.WarnContext(ctx, "words of chunks not counted", "error", tracing.ErrorForTelemetry(ctx, err))
		default:
			known := w.known.Load()
			if complete && known.missing != 0 {
				slog.WarnContext(ctx, "chunks without words, searches use the vectors alone; make words adds them", "chunks", known.missing)
			} else if !complete && known.missing == 0 {
				slog.InfoContext(ctx, "all chunks have their words, searches use them again")
			}
			complete = known.missing == 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(max(wordRefresh, refreshPerCount*time.Since(start))):
		}
	}
}
