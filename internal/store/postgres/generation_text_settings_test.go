package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

// attestLegacy binds the legacy target and records generationProfile for it.
func attestLegacy(t *testing.T, owner *Client) {
	t.Helper()
	require.NoError(t, owner.PinVectorGeneration(t.Context(), LegacyGeneration, "postgres", "chunk_vectors", "", generationProfile()))
	_, err := owner.RegisterGeneration(t.Context(), Generation{Name: LegacyGeneration, Store: "postgres", Target: "chunk_vectors", Profile: generationProfile(), Origin: OriginAttested})
	require.NoError(t, err)
}

func otherTextProfile() domain.EmbeddingProfile {
	profile := generationProfile()
	profile.ExtractionChunkVersion = "chunk-2"
	return profile
}

func pinLegacy(ctx context.Context, c *Client, profile domain.EmbeddingProfile) error {
	return c.PinVectorGeneration(ctx, LegacyGeneration, "postgres", "chunk_vectors", "", profile)
}

// twoServers returns a server with the recorded text settings and one with others.
func twoServers(t *testing.T) (recorded, other *Client) {
	t.Helper()
	recorded = jobsDatabase(t)
	attestLegacy(t, recorded)
	other = migrationTestClient(t, recorded.Pool.Config().ConnString())
	require.NoError(t, pinLegacy(t.Context(), other, otherTextProfile()))
	return recorded, other
}

func TestServersWithDifferentTextSettingsWriteTogether(t *testing.T) {
	parallelDatabaseTest(t)
	recorded, other := twoServers(t)
	require.Empty(t, recorded.RecordedTextVersion())
	require.Equal(t, "chunk-1", other.RecordedTextVersion())

	for name, server := range map[string]*Client{"recorded settings": recorded, "other settings": other} {
		id := jobsAccept(t, server, name)
		job, err := server.ClaimJob(t.Context(), name, time.Minute, 5)
		require.NoError(t, err, name)
		require.NotNil(t, job, name)
		require.Equal(t, id, job.Document.ID, name)
		require.NoError(t, server.DeleteDocument(t.Context(), id), name)
	}

	// Both hold the writer barrier at the same time.
	for _, server := range []*Client{recorded, other} {
		release, err := server.AcquireWriter(t.Context())
		require.NoError(t, err)
		t.Cleanup(release)
	}
}

func TestOtherTextSettingsStopWithTheRecordedProfile(t *testing.T) {
	parallelDatabaseTest(t)
	for name, change := range map[string]func(*testing.T, *Client){
		"another generation": func(t *testing.T, c *Client) {
			verifiedGeneration(t, c, "g2", "digest")
			require.NoError(t, c.ActivateGeneration(t.Context(), "g2", "digest", 0))
			require.NoError(t, c.ThawWriters(t.Context()))
		},
		"another profile of the same generation": func(t *testing.T, c *Client) {
			moved := generationProfile()
			moved.Model = "other-model"
			grantExec(t, c, `UPDATE vector_state SET active_profile_hash=$1`, moved.Hash())
		},
	} {
		t.Run(name, func(t *testing.T) {
			recorded, other := twoServers(t)
			change(t, recorded)
			for _, server := range []*Client{recorded, other} {
				require.ErrorIs(t, server.WritersOpen(t.Context()), domain.ErrGenerationMismatch)
				_, err := server.AcceptDocument(t.Context(), jobsRequest("refused"))
				require.ErrorIs(t, err, domain.ErrGenerationMismatch)
			}
		})
	}
}

// Every way to pin accepts other text settings and refuses another vector, also
// when both changed.
func TestPinsCompareTheVectorPartOfTheProfile(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	attestLegacy(t, c)
	for mode, pin := range map[string]func(context.Context, string, string, string, string, domain.EmbeddingProfile) error{
		"serving": c.PinVectorGeneration, "maintenance": c.PinExistingVectorGeneration, "cleanup": c.PinCleanupVectorGeneration,
	} {
		require.NoError(t, pin(t.Context(), LegacyGeneration, "postgres", "chunk_vectors", "", otherTextProfile()), mode)
		for field, change := range map[string]func(*domain.EmbeddingProfile){
			"provider":   func(p *domain.EmbeddingProfile) { p.Provider = domain.EmbeddingProviderOpenAI },
			"model":      func(p *domain.EmbeddingProfile) { p.Model = "other-model" },
			"revision":   func(p *domain.EmbeddingProfile) { p.ModelRevision = "other-revision" },
			"dimensions": func(p *domain.EmbeddingProfile) { p.Dimensions = 4 },
		} {
			for text, profile := range map[string]domain.EmbeddingProfile{"same text": generationProfile(), "other text": otherTextProfile()} {
				change(&profile)
				err := pin(t.Context(), LegacyGeneration, "postgres", "chunk_vectors", "", profile)
				require.ErrorIs(t, err, ErrGenerationDrift, "%s, %s, %s", mode, field, text)
				var differs *GenerationProfileError
				require.ErrorAs(t, err, &differs)
				want := generationProfile()
				require.Equal(t, &want, differs.Profile, "the refusal carries the recorded profile")
			}
		}
	}
}

func TestPinRefusesAnEditedProfile(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	attestLegacy(t, c)
	grantExec(t, c, `UPDATE vector_generations SET profile=jsonb_set(profile, '{model}', '"other-model"')`)
	edited := otherTextProfile()
	edited.Model = "other-model"
	for name, profile := range map[string]domain.EmbeddingProfile{"recorded model": otherTextProfile(), "edited model": edited} {
		err := pinLegacy(t.Context(), c, profile)
		require.ErrorIs(t, err, ErrGenerationDrift, name)
		require.ErrorContains(t, err, `the profile of generation "legacy" does not match its recorded hash`, name)
	}
	require.NoError(t, pinLegacy(t.Context(), c, generationProfile()), "equal hashes need no profile")
}

// The published grants let restricted logins compare the profile, and nothing else
// of the table. Without them only the recorded settings are accepted.
func TestPublishedGrantsAllowOtherTextSettings(t *testing.T) {
	parallelDatabaseTest(t)
	owner, serving, roles := restrictedDatabase(t)
	attestLegacy(t, owner)
	operator := roleClient(t, owner, roles.name("quarry_operator"))
	pinOperator := func(profile domain.EmbeddingProfile) error {
		return operator.PinExistingVectorGeneration(t.Context(), LegacyGeneration, "postgres", "chunk_vectors", "", profile)
	}
	require.NoError(t, pinLegacy(t.Context(), serving, otherTextProfile()))
	require.NoError(t, pinOperator(otherTextProfile()))
	for _, login := range []*Client{serving, operator} {
		_, err := login.Pool.Exec(t.Context(), `SELECT target FROM vector_generations`)
		requireSQLState(t, err, "42501")
	}

	for _, column := range []string{"name", "profile"} {
		grantExec(t, owner, roles.sql(`GRANT SELECT (name, profile) ON vector_generations TO {quarry_service}, {quarry_operator};
			REVOKE SELECT (`+column+`) ON vector_generations FROM {quarry_service}, {quarry_operator}`))
		for name, pin := range map[string]func(domain.EmbeddingProfile) error{
			"serving":  func(p domain.EmbeddingProfile) error { return pinLegacy(t.Context(), serving, p) },
			"operator": pinOperator,
		} {
			require.NoError(t, pin(generationProfile()), name)
			err := pin(otherTextProfile())
			var differs *GenerationProfileError
			require.ErrorAs(t, err, &differs, "%s without %s", name, column)
			require.Nil(t, differs.Profile)
		}
	}
}

// A table of the same name ahead in the search path must not replace the registry
// of the bound schema. Without a bound schema, its hash gives it away.
func TestPinReadsTheProfileOfTheBoundSchema(t *testing.T) {
	parallelDatabaseTest(t)
	f := newMetadataFixture(t, "corpus")
	attestLegacy(t, f.owner)
	foreign := otherTextProfile()
	foreign.Model = "other-model"
	encoded, err := json.Marshal(foreign)
	require.NoError(t, err)
	f.exec(t, `CREATE TABLE {writer}.vector_generations (name text, profile jsonb);
		INSERT INTO {writer}.vector_generations VALUES ('legacy', '`+string(encoded)+`');
		GRANT SELECT ON {writer}.vector_generations TO {writer}`)
	pin := func(c *Client, profile domain.EmbeddingProfile) error {
		return c.PinExistingVectorGeneration(t.Context(), LegacyGeneration, "postgres", "chunk_vectors", "", profile)
	}
	bound := f.login(t, "corpus")
	require.NoError(t, pin(bound, otherTextProfile()))
	require.Equal(t, "chunk-1", bound.RecordedTextVersion())
	require.ErrorIs(t, pin(bound, foreign), ErrGenerationDrift)
	require.ErrorIs(t, pin(f.login(t, ""), foreign), ErrGenerationDrift)

	// The path can still change inside the transaction.
	tx, err := bound.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer rollbackFencedWriterTx(t.Context(), tx)
	_, err = tx.Exec(t.Context(), f.roles.sql(`SET LOCAL search_path = {writer}, corpus`))
	require.NoError(t, err)
	differs := &GenerationProfileError{Generation: LegacyGeneration, Recorded: generationProfile().Hash()}
	recorded, err := acceptTextSettings(t.Context(), tx, bound.prefix, differs, otherTextProfile())
	require.NoError(t, err)
	require.Equal(t, "chunk-1", recorded)
}
