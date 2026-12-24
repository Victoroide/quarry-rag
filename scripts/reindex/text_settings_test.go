package main

import (
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

// changeText gives the command other text settings and returns a profile of model
// that names them.
func (h *harness) changeText(version, model string) domain.EmbeddingProfile {
	h.deps.cfg.ExtractionChunkVersion = version
	profile := testProfile(model)
	profile.ExtractionChunkVersion = h.deps.cfg.TextProfile()
	return profile
}

func (h *harness) recordedProfile(generation string) domain.EmbeddingProfile {
	h.t.Helper()
	row, err := h.f.pg.Generation(h.t.Context(), generation)
	require.NoError(h.t, err)
	require.NotNil(h.t, row)
	return row.Profile
}

func TestNewIndexWithOtherTextSettings(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	h.attestSource()
	for _, tc := range []struct {
		generation, model string
		copied            bool
	}{{"g2", sourceModel, true}, {"g3", newModel, false}} {
		profile := h.changeText("text-of-"+tc.generation, tc.model)
		opts := options{Generation: tc.generation, Profile: h.profileFile(tc.generation+".json", profile), TargetStore: "pinecone", TargetIndex: "quarry-" + tc.generation}
		report, err := h.run(opts)
		require.NoError(t, err)
		require.Empty(t, report["blockers"], tc.generation)
		require.Equal(t, tc.copied, report["copy"].(map[string]any)["eligible"], tc.generation)

		opts.Apply = true
		calls := 0
		if !tc.copied {
			calls = f.completedChunks()
			opts.MaxEmbedCalls = calls
		}
		report, err = h.run(opts)
		require.NoError(t, err)
		require.Equal(t, true, report["complete"], tc.generation)
		require.EqualValues(t, f.completedChunks()-calls, report["copied_chunks"], tc.generation)
		require.Equal(t, calls, h.embedCalls(), tc.generation)
		requireTargetMatches(t, f.pg, pineconeStore{pcstore.NewClientForIndex(h.stores.index("quarry-"+tc.generation), testConfig(), "")}, tc.model)
		require.Equal(t, profile, h.recordedProfile(tc.generation))
	}
}

// The settings change after the first document was staged. Neither the profile file
// nor the environment names the recorded text settings from then on.
func TestTextSettingsChangeWhileAnIndexIsStaged(t *testing.T) {
	for name, version := range map[string]string{"changed": "chunk-2", "unset": ""} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			h := newHarness(t, f, "postgres")
			h.attestSource()
			first := defaultOptions()
			first.Generation, first.Profile, first.Apply, first.MaxDocuments = "g2", h.profileFile("g2.json", testProfile(sourceModel)), true, 1
			first.TargetStore, first.TargetIndex = "pinecone", "quarry-g2"
			report, err := h.run(first)
			require.NoError(t, err)
			require.Equal(t, "document limit", report["stopped"])

			changed := h.changeText(version, sourceModel)
			f.add(t, newDoc("alpha", "note", "Cut with the changed settings."))
			for _, file := range []string{first.Profile, h.profileFile("changed.json", testProfileWithText(changed, "chunk-2"))} {
				inventory := options{Generation: "g2", Profile: file, TargetStore: "pinecone", TargetIndex: "quarry-g2"}
				report, err = h.run(inventory)
				require.NoError(t, err)
				require.Empty(t, report["blockers"])
				require.Equal(t, testProfile(sourceModel).ExtractionChunkVersion, report["profile"].(map[string]any)["extraction_chunk_version"], "inventory shows the recorded profile")
				require.Equal(t, testProfile(sourceModel).Hash(), report["profile_hash"])

				inventory.Apply = true
				report, err = h.run(inventory)
				require.NoError(t, err)
				require.Equal(t, true, report["complete"])
			}
			require.Zero(t, h.embedCalls())
			require.Equal(t, testProfile(sourceModel), h.recordedProfile("g2"))

			_, err = h.run(options{Generation: "g2", Freeze: true, Apply: true})
			require.NoError(t, err)
			verify := verifyOptions("g2")
			verify.Apply, verify.Profile = true, h.profileFile("verify.json", testProfileWithText(changed, "chunk-2"))
			report, err = h.run(verify)
			require.NoError(t, err)
			require.Equal(t, true, report["passed"])
			report, err = h.run(options{Generation: "g2", Activate: true, Apply: true})
			require.NoError(t, err)
			require.Equal(t, "g2", report["active_generation"])
		})
	}
}

func testProfileWithText(profile domain.EmbeddingProfile, text string) domain.EmbeddingProfile {
	profile.ExtractionChunkVersion = text
	return profile
}

func TestRegisteredIndexKeepsItsVectorProfile(t *testing.T) {
	f := newFixture(t)
	h := newHarness(t, f, "postgres")
	h.attestSource()
	h.stagePinecone("g2", "quarry-g2", sourceModel, 0)
	profile := h.changeText("chunk-2", sourceModel)
	for name, change := range map[string]func(*domain.EmbeddingProfile){
		"model":      func(p *domain.EmbeddingProfile) { p.Model = newModel },
		"revision":   func(p *domain.EmbeddingProfile) { p.ModelRevision = "rev-2" },
		"dimensions": func(p *domain.EmbeddingProfile) { p.Dimensions = 2 * testDims },
	} {
		other := profile
		change(&other)
		_, err := h.run(options{Generation: "g2", Profile: h.profileFile("other.json", other), TargetStore: "pinecone", TargetIndex: "quarry-g2", Apply: true, MaxEmbedCalls: 1000})
		require.ErrorContains(t, err, "different store, target or profile", name)
		verify := verifyOptions("g2")
		verify.Profile = h.profileFile("other.json", other)
		_, err = h.run(verify)
		require.ErrorIs(t, err, pgstore.ErrGenerationDrift, name)
	}
	require.Zero(t, h.embedCalls())
}

func TestSwitchBackReusesVectorsRecordedWithOtherTextSettings(t *testing.T) {
	for _, liveStore := range []string{"postgres", "pinecone"} {
		t.Run(liveStore, func(t *testing.T) {
			f := newFixture(t)
			h := newHarness(t, f, liveStore)
			back := switchToNewModel(t, h, liveStore)
			back.Profile = h.profileFile("back.json", h.changeText("chunk-2", sourceModel))
			require.NoError(t, f.pg.FreezeWriters(t.Context(), "legacy"))
			report, err := h.run(back)
			require.NoError(t, err)
			require.Equal(t, true, report["complete"])
			require.EqualValues(t, f.completedChunks(), report["copied_chunks"])
			require.Zero(t, h.embedCalls())
			requireTargetMatches(t, f.pg, h.oldTarget(liveStore), sourceModel)
			require.Equal(t, testProfile(sourceModel), h.recordedProfile("legacy"))
		})
	}
}

func TestEmbedderIgnoresTheTextSettings(t *testing.T) {
	for _, version := range []string{"chunk-1", "chunk-2", ""} {
		cfg := liveConfig("postgres")
		cfg.ExtractionChunkVersion, cfg.OpenAIBaseURL = version, "http://127.0.0.1:1/v1"
		cfg.EmbedConcurrency, cfg.EmbedTimeout = 1, time.Second
		provider, err := newDeps(cfg, nil).newEmbedder(t.Context(), testProfile(sourceModel))
		require.NoError(t, err, "version %q", version)
		require.NotNil(t, provider)
	}
}
