package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestParseOptions(t *testing.T) {
	opts, err := parseOptions(nil, io.Discard)
	require.NoError(t, err)
	require.Equal(t, options{Timeout: 30 * time.Minute}, opts)
	opts, err = parseOptions([]string{"-apply", "-drop", "-generation", "g2", "-timeout", "5m"}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, options{Apply: true, Drop: true, Generation: "g2", Timeout: 5 * time.Minute}, opts)
	for name, args := range map[string][]string{
		"positional argument": {"apply"}, "no time": {"-timeout", "0s"}, "generation name": {"-generation", "G 2"}, "unknown option": {"-all"},
	} {
		_, err = parseOptions(args, io.Discard)
		require.Error(t, err, name)
	}
}

func TestValidateSettings(t *testing.T) {
	require.NoError(t, validateSettings(&config.Config{VectorStore: "postgres"}, options{}))
	require.ErrorContains(t, validateSettings(&config.Config{VectorStore: "pinecone"}, options{}), "VECTOR_STORE=postgres")
	require.ErrorContains(t, validateSettings(&config.Config{VectorStore: "postgres", FakeMode: true}, options{}), "fake mode")
	on := &config.Config{VectorStore: "postgres", KeywordSearch: true}
	require.ErrorContains(t, validateSettings(on, options{Drop: true, Apply: true}), "KEYWORD_SEARCH is on")
	require.NoError(t, validateSettings(on, options{Drop: true}))
	require.NoError(t, validateSettings(on, options{Apply: true}))
}

func runWords(ctx context.Context, t *testing.T, pg *pgstore.Client, opts options) (report, error) {
	t.Helper()
	opts.Generation = pgstore.LegacyGeneration
	var out bytes.Buffer
	err := execute(ctx, pg, opts, &out)
	var rep report
	if out.Len() > 0 {
		require.NoError(t, json.Unmarshal(out.Bytes(), &rep), out.String())
	}
	return rep, err
}

func TestCommandBuildsChecksAndRemovesTheWords(t *testing.T) {
	ctx := t.Context()
	pg, err := pgstore.NewClient(ctx, pgtest.StartVector(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close(context.Background())) })
	require.NoError(t, pg.RunMigrations(ctx))
	store, err := pgstore.NewVectorStore(ctx, pg, 3)
	require.NoError(t, err)
	document := uuid.NewString()
	_, err = pg.Pool.Exec(ctx, `INSERT INTO documents(id,content,status) VALUES($1,'text','completed')`, document)
	require.NoError(t, err)
	upload := func(count int) {
		var chunks []domain.Chunk
		for range count {
			chunks = append(chunks, domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(document), Text: "valve KX-200", TokenCount: 3, Embedding: []float32{1, 0, 0}})
		}
		require.NoError(t, store.Upsert(ctx, "", chunks))
	}
	generation, err := servedGeneration(ctx, pg, "legacy")
	require.NoError(t, err)
	require.Equal(t, "legacy", generation)
	_, err = servedGeneration(ctx, pg, "g2")
	require.ErrorContains(t, err, `serves the vector generation "legacy", but VECTOR_GENERATION stands for "g2"`)

	const all = batchSize + 7
	upload(all)

	rep, err := runWords(ctx, t, pg, options{})
	require.NoError(t, err)
	require.Equal(t, report{Generation: "legacy", Table: "chunk_words", Chunks: all, WithoutWords: all, NextStep: "add -apply to store the missing words"}, rep)

	rep, err = runWords(ctx, t, pg, options{Apply: true})
	require.NoError(t, err)
	require.Positive(t, rep.Bytes)
	require.Equal(t, report{Applied: true, Generation: "legacy", Table: "chunk_words", Exists: true, Chunks: all, Added: all, Bytes: rep.Bytes, Complete: true}, rep)

	upload(2) // The store of this client keeps no words.
	rep, err = runWords(ctx, t, pg, options{})
	require.NoError(t, err)
	require.EqualValues(t, 2, rep.WithoutWords)
	require.False(t, rep.Complete)
	rep, err = runWords(ctx, t, pg, options{Apply: true})
	require.NoError(t, err)
	require.EqualValues(t, 2, rep.Added)
	require.True(t, rep.Complete)

	// Without -apply the command also notices a table that no longer follows the vectors.
	_, err = pg.Pool.Exec(ctx, `ALTER TABLE chunk_vectors DISABLE TRIGGER chunk_words_forget`)
	require.NoError(t, err)
	rep, err = runWords(ctx, t, pg, options{})
	require.ErrorContains(t, err, "not those of this release")
	require.False(t, rep.Complete)
	require.Contains(t, rep.NextStep, "-drop -apply")
	_, err = pg.Pool.Exec(ctx, `ALTER TABLE chunk_vectors ENABLE TRIGGER chunk_words_forget`)
	require.NoError(t, err)

	// A run that finds the vector table in use until its time is over says so and changes nothing.
	tx, err := pg.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = tx.Exec(ctx, `SELECT count(*) FROM chunk_vectors`)
	require.NoError(t, err)
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	rep, err = runWords(short, t, pg, options{Apply: true, Drop: true})
	require.NoError(t, err)
	require.Equal(t, "time limit", rep.Stopped)
	require.Equal(t, "run the command again", rep.NextStep)
	require.True(t, rep.Exists)
	require.False(t, rep.Complete)
	require.NoError(t, tx.Rollback(ctx))

	rep, err = runWords(ctx, t, pg, options{Drop: true})
	require.NoError(t, err)
	require.True(t, rep.Exists, "without -apply the command only reads")
	require.Equal(t, "add -apply to remove the table", rep.NextStep)
	rep, err = runWords(ctx, t, pg, options{Apply: true, Drop: true})
	require.NoError(t, err)
	require.False(t, rep.Exists)
	require.True(t, rep.Complete)
	require.Empty(t, rep.NextStep)

	_, err = pg.Pool.Exec(ctx, `DROP TABLE chunk_vectors`)
	require.NoError(t, err)
	rep, err = runWords(ctx, t, pg, options{Apply: true})
	require.ErrorContains(t, err, "does not exist")
	require.Equal(t, "error", rep.Stopped)
}
