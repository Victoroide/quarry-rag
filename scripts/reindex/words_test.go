package main

import (
	"context"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestANewIndexGetsItsWordsWithTheKeywordSearch(t *testing.T) {
	pg := vectorDB(t)
	doc := newDoc("manuals", "guide", "The valve KX-200", "The pump")
	chunks := sourceChunks(doc, insertDoc(t, pg, doc), "one")
	spec := targetSpec{Store: "postgres", Generation: "g2", Dimensions: len(chunks[0].Embedding), Create: true}
	words, err := pg.ChunkWords("g2")
	require.NoError(t, err)

	target, closeTarget, _, err := newDeps(&config.Config{}, pg).open(t.Context(), spec)
	require.NoError(t, err)
	closeTarget()
	require.Nil(t, target.(*pgstore.VectorStore).Words())
	state, err := words.State(t.Context())
	require.NoError(t, err)
	require.False(t, state.Exists, "without the setting a reindex adds nothing")

	on := newDeps(&config.Config{KeywordSearch: true}, pg)
	target, closeTarget, _, err = on.open(t.Context(), spec)
	require.NoError(t, err)
	defer closeTarget()
	require.NoError(t, target.(*pgstore.VectorStore).Upsert(t.Context(), "", chunks))
	state, err = words.State(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(2), state.Chunks)
	require.Zero(t, state.Missing)
}

// TestReindexWithTheKeywordSearch has a live index without words, as before the first run of
// make words, and a target whose first part was staged without the setting.
func TestReindexWithTheKeywordSearch(t *testing.T) {
	h := newModelChange(t, "postgres", liveDims)
	settings := *modelSettings(h.deps.cfg, liveModel, liveDims)
	h.deps.cfg = &settings
	open := func(on bool) {
		settings.KeywordSearch = on
		h.deps.open = newDeps(&settings, h.f.pg).open
	}
	profile := h.profileFile("source.json", settings.EmbeddingSettings())
	_, err := h.run(options{Attest: true, Apply: true, Profile: profile})
	require.NoError(t, err)

	opts := defaultOptions()
	opts.Generation, opts.Profile, opts.Apply, opts.MaxDocuments = "g2", profile, true, 10
	open(false)
	report, err := h.run(opts)
	require.NoError(t, err)
	open(true)
	_, err = h.command("-check-active")
	require.NoError(t, err, "a check of the vectors needs no words")
	opts.After, opts.MaxDocuments = report["next_after"].(string), 1000
	report, err = h.run(opts)
	require.NoError(t, err)
	require.EqualValues(t, 160, report["copied_chunks"], "a live index without words is still copied")
	require.EqualValues(t, 0, report["embedded_chunks"])

	require.NoError(t, h.f.pg.FreezeWriters(t.Context(), "g2"))
	verify := computedOptions()
	verify.MaxEmbedCalls = 0
	_, err = h.run(verify)
	require.ErrorContains(t, err, "80 of 240 chunks in the target have no words; run make words with -generation g2 -apply")
	words, err := h.f.pg.ChunkWords("g2")
	require.NoError(t, err)
	added, _, err := words.AddMissing(t.Context(), "", 500)
	require.NoError(t, err)
	require.Equal(t, 80, added)
	report, err = h.run(verify)
	require.NoError(t, err, "%v", report["failures"])
	require.Equal(t, true, report["recorded"])
}

// TestReindexNamesTheMissingRightsOnTheWords has a target that the owner of the schema made,
// for a login with the documented rights on the vectors alone.
func TestReindexNamesTheMissingRightsOnTheWords(t *testing.T) {
	owner := vectorDB(t)
	_, err := pgstore.CreateGenerationVectorStore(t.Context(), owner, testDims, "g2", pgstore.WithChunkWords())
	require.NoError(t, err)
	dsn := owner.Pool.Config().ConnString()
	role := pgtest.Role(t, dsn, "quarry_reindex")
	login := pgx.Identifier{role}.Sanitize()
	_, err = owner.Pool.Exec(t.Context(), `CREATE ROLE `+login+` LOGIN PASSWORD 'fixture-password'; GRANT USAGE ON SCHEMA public TO `+login+`;
		GRANT SELECT,INSERT,UPDATE,DELETE ON chunk_vectors_g2 TO `+login)
	require.NoError(t, err)
	client, err := pgstore.NewClient(t.Context(), dsn, func(cfg *pgxpool.Config) {
		cfg.ConnConfig.User, cfg.ConnConfig.Password = role, "fixture-password"
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close(context.Background())) })

	spec := targetSpec{Store: "postgres", Generation: "g2", Dimensions: testDims, Create: true}
	_, _, _, err = newDeps(&config.Config{}, client).open(t.Context(), spec)
	require.NoError(t, err, "without the setting it needs no rights on the words")
	on := newDeps(&config.Config{KeywordSearch: true}, client)
	_, _, _, err = on.open(t.Context(), spec)
	require.ErrorContains(t, err, `GRANT SELECT, INSERT, UPDATE ON "chunk_words_g2" TO `)
	_, err = owner.Pool.Exec(t.Context(), `GRANT SELECT,INSERT,UPDATE ON chunk_words_g2 TO `+login)
	require.NoError(t, err)
	_, _, _, err = on.open(t.Context(), spec)
	require.NoError(t, err)
}
