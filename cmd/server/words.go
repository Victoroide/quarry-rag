package main

import (
	"context"

	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

// maintainWords keeps what the server knows about the words of its chunks current, beside
// the queries. Until its first count they use the vectors alone. The returned function
// ends the work and waits for it, so that it must run before the store closes.
func maintainWords(ctx context.Context, words *pgstore.ChunkWords) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		words.Maintain(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// checkWordWriter ends the start of a server whose login cannot store words. Otherwise each
// of its uploads would fail.
func checkWordWriter(ctx context.Context, store *pgstore.VectorStore) error {
	if words := store.Words(); words != nil {
		return words.CheckWriter(ctx)
	}
	return nil
}
