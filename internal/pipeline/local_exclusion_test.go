package pipeline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/stretchr/testify/require"
)

type exclusionDocument struct {
	id, title string
	chunks    int
	vector    []float32
}

// The scores are 1, 0.8 and 0.6 in this order.
var firstVector, secondVector, thirdVector = []float32{1, 0}, []float32{.8, .6}, []float32{.6, .8}

func runLocalExclusion(t *testing.T, docs []exclusionDocument, query, mode string, allowed ...string) (qc *QueryContext, searches int) {
	t.Helper()
	names := make(map[string]string, len(docs))
	var chunks []domain.Chunk
	for _, doc := range docs {
		names[doc.id] = doc.title + "\n\nThe oil is changed on a fixed day."
		chunks = append(chunks, routingFixtureChunks(doc.id, doc.chunks, doc.vector)...)
	}
	qc, embeds, searches := runRoutingFixture(t, RoutingConfig{}, names, chunks, query, mode, 6, allowed...)
	require.Equal(t, 1, embeds, query)
	return qc, searches
}

func retrievedDocuments(qc *QueryContext) []string {
	return candidateDocumentIDs(qc.RetrievedChunks)
}

func TestExplicitLocalSkipsAnExcludedDocument(t *testing.T) {
	docs := []exclusionDocument{
		{"heron", "Heron Station Manual", 3, firstVector},
		{"pump", "Pump Field Guide", 3, secondVector},
	}
	for _, query := range []string{
		"How often is the oil changed, not in the Heron manual?",
		"How often is the oil changed, excluding the Heron Station Manual?",
		"Do not use the Heron manual: how often is the oil changed?",
		"¿Con qué frecuencia se cambia el aceite, no el de Heron?",
		"¿Con qué frecuencia se cambia el aceite, salvo en Heron Station Manual?",
		"No uses el manual Heron: ¿con qué frecuencia se cambia el aceite?",
	} {
		qc, searches := runLocalExclusion(t, docs, query, "local")
		require.Equal(t, "LOCAL", qc.RetrievalMode, query)
		require.Equal(t, retriever.RouteReasonExplicitLocal, qc.RouteReason, query)
		require.Equal(t, "pump", qc.LocalDocumentID, query)
		require.Equal(t, []string{"pump"}, retrievedDocuments(qc), query)
		require.Equal(t, 2, searches, query)
	}
}

func TestExplicitLocalLooksPastAnExcludedDocument(t *testing.T) {
	query := "How often is the oil changed, not in the Heron manual?"
	for _, size := range []int{1, 4} {
		// The excluded document has all five hits of the first search.
		qc, searches := runLocalExclusion(t, []exclusionDocument{
			{"heron", "Heron Station Manual", 8, firstVector},
			{"pump", "Pump Field Guide", size, secondVector},
			{"porto", "Porto Office Safety Plan", 3, thirdVector},
		}, query, "local")
		require.Equal(t, "pump", qc.LocalDocumentID)
		require.Equal(t, "LOCAL", qc.RetrievalMode)
		require.Equal(t, 3, searches)
		want := []string{"pump"}
		if size == 1 {
			want = append(want, "porto")
		}
		require.Equal(t, want, retrievedDocuments(qc))
	}
}

func TestExplicitLocalWithOnlyExcludedDocumentsHasNoEvidence(t *testing.T) {
	for _, query := range []string{
		"How often is the oil changed, not in the Heron manual?",
		"¿Con qué frecuencia se cambia el aceite, no el de Heron?",
	} {
		qc, searches := runLocalExclusion(t, []exclusionDocument{{"heron", "Heron Station Manual", 8, firstVector}}, query, "local")
		require.Empty(t, qc.RetrievedChunks, query)
		require.Empty(t, qc.LocalDocumentID, query)
		require.Equal(t, "LOCAL", qc.RetrievalMode, query)
		require.Equal(t, 2, searches, query)
	}
}

func TestExplicitLocalDoesNotTopUpFromAnExcludedDocument(t *testing.T) {
	// In the second case, the excluded document ranks behind the first search.
	for _, docs := range [][]exclusionDocument{
		{{"heron", "Heron Station Manual", 2, firstVector}, {"pump", "Pump Field Guide", 1, secondVector}},
		{{"pump", "Pump Field Guide", 1, firstVector}, {"tide", "Tide Table Book", 4, secondVector}, {"heron", "Heron Station Manual", 1, thirdVector}},
	} {
		qc, searches := runLocalExclusion(t, docs, "How often is the oil changed, not in the Heron manual?", "local")
		require.Equal(t, "pump", qc.LocalDocumentID)
		require.NotContains(t, retrievedDocuments(qc), "heron")
		require.Equal(t, 3, searches)
	}
}

func TestExplicitLocalChoosesTheNameThatIsAskedFor(t *testing.T) {
	for _, tt := range []struct {
		excluded, asked string
		queries         []string
	}{
		{"Expense Plan 2024", "Expense Plan 2025", []string{
			"What is the dinner limit, not in the Expense Plan 2024 but in the Expense Plan 2025?",
			"Use the Expense Plan 2025, not the Expense Plan 2024: what is the dinner limit?",
			"¿Cuál es el límite de la cena, no en el Expense Plan 2024 sino en el Expense Plan 2025?",
		}},
		{"Heron Station Manual", "Heron Station Guide", []string{
			"How often is the oil changed, not in the Heron Station Manual but in the Heron Station Guide?",
			"Use the Heron Station Guide and not the Heron Station Manual: how often is the oil changed?",
			"Usa la Heron Station Guide y no el Heron Station Manual: ¿con qué frecuencia se cambia el aceite?",
		}},
	} {
		for _, query := range tt.queries {
			qc, _ := runLocalExclusion(t, []exclusionDocument{
				{"excluded", tt.excluded, 2, firstVector},
				{"other", "Pump Field Guide", 2, secondVector},
				{"asked", tt.asked, 3, thirdVector},
			}, query, "local")
			require.Equal(t, "asked", qc.LocalDocumentID, query)
			require.NotContains(t, retrievedDocuments(qc), "excluded", query)
		}
	}
}

func TestExplicitLocalKeepsNamesWithExclusionWords(t *testing.T) {
	for title, queries := range map[string][]string{
		"Do Not Disturb Policy":        {"What does the Do Not Disturb Policy say?", "¿Qué dice la Do Not Disturb Policy?"},
		"Travel Without Borders Guide": {"What does the Travel Without Borders Guide say?", "¿Qué dice la Travel Without Borders Guide?"},
		"Not Allowed Substances List":  {"What is in the Not Allowed Substances List?"},
		"Heron Station Manual":         {"Why is the Heron Station Manual not used?", "How often is the oil changed, not only in the Heron Station Manual?"},
	} {
		for _, query := range queries {
			qc, searches := runLocalExclusion(t, []exclusionDocument{
				{"named", title, 3, secondVector},
				{"other", "Pump Field Guide", 3, firstVector},
			}, query, "local")
			require.Equal(t, "named", qc.LocalDocumentID, query)
			require.Equal(t, []string{"named"}, slices.Compact(retrievedDocuments(qc)), query)
			require.Equal(t, 2, searches, query)
		}
	}
}

func TestLocalNamesRelateAnExclusionToItsDocument(t *testing.T) {
	for _, tt := range []struct {
		query    string
		titles   []string
		excluded []string
		asked    string
	}{
		{"Use anything excluding the Osprey Station Manual.", []string{"Heron Station Manual"}, nil, ""},
		{"Usa todo salvo el Osprey Station Manual.", []string{"Heron Station Manual"}, nil, ""},
		{"Is the oil in a guide with the Osprey Station Manual excluded?", []string{"Heron Station Manual"}, nil, ""},
		{"Use anything excluding the Station Manual.", []string{"Heron Station Manual"}, []string{"Heron Station Manual"}, ""},
		{"Use anything excluding Station Manual.", []string{"Heron Station Manual"}, []string{"Heron Station Manual"}, ""},
		{"What applies when the Osprey Station Manual is excluded?", []string{"Heron Station Manual"}, nil, ""},
		{"What applies when the Heron Station Manual is excluded?", []string{"Heron Station Manual"}, []string{"Heron Station Manual"}, ""},
		{"Read the Heron Station Manual, but do not use the Heron Station Manual.", []string{"Heron Station Manual"}, []string{"Heron Station Manual"}, ""},
		{"Do not use the Heron Station Guide, use the Heron Station Manual.", []string{"Heron Station Manual North"}, nil, "Heron Station Manual North"},
		{"Read about the Pump in the Porto Safety Plan, but not in Heron.", []string{"Pump Field Guide", "Porto Safety Plan", "Heron Station Manual"}, []string{"Heron Station Manual"}, "Porto Safety Plan"},
		{"Use anything but not the Station Manual.", []string{"Heron Station Manual"}, []string{"Heron Station Manual"}, ""},
		{"Use anything excluding the Heron Station Manual.", []string{"Heron Station Manual", "Heron Station Guide"}, []string{"Heron Station Manual"}, ""},
		{"Use anything but not Heron.", []string{"Heron Station Manual", "Heron Station Guide", "Pump Field Guide"}, []string{"Heron Station Manual", "Heron Station Guide"}, ""},
		{"Read the Porto Safety Plan, but not in Heron.", []string{"Heron Station Manual", "Porto Safety Plan"}, []string{"Heron Station Manual"}, "Porto Safety Plan"},
		{"Use anything excluding the Heron Station Manual.", []string{"Heron Station Manual", "Station Manual"}, []string{"Heron Station Manual"}, ""},
		{"Use anything excluding the Plan 2024.", []string{"2025 Expense Plan"}, nil, ""},
		{"Use anything excluding the 2024 Expense Plan.", []string{"2025 Expense Plan"}, nil, ""},
		{"Use anything excluding the 2024 Heron Station Manual.", []string{"Heron Station Manual"}, []string{"Heron Station Manual"}, ""},
		{"Use anything excluding the 2024 budget.", []string{"Expense Plan 2024"}, nil, ""},
		{"Which sales are listed, not in the 2024 report but in the 2025 report?", []string{"Annual Report 2024", "Annual Report 2025"}, []string{"Annual Report 2024"}, "Annual Report 2025"},
		{"¿Qué ventas hay, no en el informe 2024 sino en el informe 2025?", []string{"Informe Ventas 2024", "Informe Ventas 2025"}, []string{"Informe Ventas 2024"}, "Informe Ventas 2025"},
		{"Which limits apply, excluding for 2024 the dinners?", []string{"Travel Rules for 2024"}, nil, ""},
		{"Do not use the Do Not Disturb Policy.", []string{"Do Not Disturb Policy"}, []string{"Do Not Disturb Policy"}, ""},
		{"¿Qué dice el Archivo Central Planta Excluida de Zona Norte?", []string{"Archivo Central Planta Excluida de Zona Norte"}, nil, "Archivo Central Planta Excluida de Zona Norte"},
	} {
		previews := make(map[string]string, len(tt.titles))
		for _, title := range tt.titles {
			previews[title] = title
		}
		names := matchLocalNames(tt.query, previews, tt.titles)
		var excluded []string
		for _, title := range tt.titles {
			if names.excluded[title] {
				excluded = append(excluded, title)
			}
		}
		require.Equal(t, tt.excluded, excluded, tt.query)
		require.Equal(t, tt.asked, names.asked.DocumentID, tt.query)
	}
}

func TestExplicitLocalWithAnAllowlistAndAnExclusion(t *testing.T) {
	const query = "How often is the oil changed, not in the Heron manual?"
	store := &localRecordingStore{FakeVectorStore: memory.NewFakeVectorStore()}
	require.NoError(t, store.Upsert(t.Context(), "", slices.Concat(
		routingFixtureChunks("heron", 8, firstVector), routingFixtureChunks("porto", 3, secondVector), routingFixtureChunks("pump", 3, thirdVector))))
	previews := &scopePreviews{values: map[string]string{"heron": "Heron Station Manual", "porto": "Porto Office Safety Plan", "pump": "Pump Field Guide"}}
	run := func(one bool, allowed ...string) *QueryContext {
		store.filters = nil
		ret := retriever.NewRetriever(store, &scopeCountingEmbedder{}, .70, 6)
		qc := &QueryContext{OriginalQuery: query, RequestedMode: "local", MaxChunks: 6, AllowedDocumentIDs: allowed, OneDocumentRequested: one}
		_, err := RunRetrievalPipeline(t.Context(), qc, []QueryStage{NewDecomposeStage(), NewRoutingStageWithScope(ret, nil, previews), NewRetrievalStage(ret)})
		require.NoError(t, err)
		return qc
	}

	qc := run(true, "heron")
	require.Equal(t, []string{"heron"}, retrievedDocuments(qc), "one allowed document is stronger than the question")
	require.Len(t, store.filters, 2)

	qc = run(false, "heron", "pump")
	require.Equal(t, []string{"pump"}, retrievedDocuments(qc))
	require.Len(t, store.filters, 3)
	require.Equal(t, []string{"pump"}, store.filters[1].DocumentIDs, "the second search leaves out the excluded document")

	// Grants can leave one document of a request that does not name it.
	qc = run(false, "heron")
	require.Empty(t, qc.RetrievedChunks)
	require.Equal(t, "LOCAL", qc.RetrievalMode)
	require.Len(t, store.filters, 1)
}

func TestExplicitLocalWithoutAProbeStillLeavesOutAnExcludedDocument(t *testing.T) {
	store := &localRecordingStore{FakeVectorStore: memory.NewFakeVectorStore(), probeErr: errors.New("search failed")}
	require.NoError(t, store.Upsert(t.Context(), "", slices.Concat(
		routingFixtureChunks("heron", 2, firstVector), routingFixtureChunks("pump", 2, secondVector))))
	previews := &scopePreviews{values: map[string]string{"heron": "Heron Station Manual", "pump": "Pump Field Guide"}}
	ret := retriever.NewRetriever(store, &scopeCountingEmbedder{}, .70, 6)
	for mode, want := range map[string][]string{"local": {"pump"}, "global": {"heron", "pump"}} {
		store.filters = nil
		qc := &QueryContext{OriginalQuery: "How often is the oil changed, not in the Heron manual?", RequestedMode: mode, MaxChunks: 6}
		if mode == "global" {
			store.probeErr = nil
		}
		_, err := RunRetrievalPipeline(t.Context(), qc, []QueryStage{NewDecomposeStage(), NewRoutingStageWithScope(ret, nil, previews), NewRetrievalStage(ret)})
		require.NoError(t, err)
		require.Equal(t, "GLOBAL", qc.RetrievalMode)
		require.Equal(t, want, retrievedDocuments(qc))
		store.probeErr = errors.New("search failed")
	}
}

// hostedNames checks hits as the database does and reads names with them.
type hostedNames struct {
	names map[string]string
}

func (v hostedNames) VisibleEvidence(_ context.Context, chunks []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
	return chunks, nil
}

func (v hostedNames) VisibleEvidenceWithPreviews(_ context.Context, chunks []domain.ScoredChunk, _ []string) ([]domain.ScoredChunk, map[string]string, error) {
	return chunks, v.names, nil
}

func TestExplicitLocalPastAnExcludedDocumentOnAHostedStore(t *testing.T) {
	names := map[string]string{"heron": "Heron Station Manual", "pump": "Pump Field Guide", "porto": "Porto Office Safety Plan"}
	var corpus []domain.ScoredChunk
	for i, doc := range []string{"heron", "heron", "heron", "heron", "heron", "heron", "pump", "porto"} {
		corpus = append(corpus, refillHit(fmt.Sprint(i), doc, "text", 1-float64(i)/10))
	}
	for _, refill := range []bool{false, true} {
		var calls []hostedSearch
		fail := 0
		index := refillIndex{search: func(call hostedSearch) ([]domain.ScoredChunk, int, error) {
			calls = append(calls, call)
			if len(calls) == fail {
				return nil, 0, errors.New("search failed")
			}
			hits := filterChunksByAllowedDocIDs(corpus, call.filter.DocumentIDs)
			return hits[:min(len(hits), call.topK)], 1, nil
		}}
		run := func() (*QueryContext, error) {
			calls = nil
			ret := retriever.NewRetriever(index, &scopeCountingEmbedder{}, .70, 6)
			qc := &QueryContext{OriginalQuery: "How often is the oil changed, not in the Heron manual?", RequestedMode: "local", MaxChunks: 6,
				EvidenceVisibility: hostedNames{names}, HostedVisibilityRefill: refill, HostedVisibilityExtraRequests: 1}
			_, err := RunRetrievalPipeline(t.Context(), qc, []QueryStage{NewDecomposeStage(),
				NewRoutingStageWithScope(ret, nil, &scopePreviews{values: names}), NewRetrievalStage(ret)})
			return qc, err
		}
		qc, err := run()
		require.NoError(t, err)
		require.Equal(t, "LOCAL", qc.RetrievalMode)
		require.Equal(t, []string{"pump", "porto"}, retrievedDocuments(qc))
		require.Len(t, calls, 3, "the probe, the second search and the chosen document")
		require.Equal(t, []int{5, domain.MaxQueryChunks, 6}, []int{calls[0].topK, calls[1].topK, calls[2].topK})
		require.Equal(t, []string{"pump"}, calls[2].filter.DocumentIDs)
		require.NoError(t, qc.CheckEvidenceScope(t.Context()))

		// A new name of a document can change the choice before the response.
		qc.EvidenceVisibility = hostedNames{map[string]string{"heron": "Crane Station Manual", "pump": names["pump"], "porto": names["porto"]}}
		require.ErrorIs(t, qc.CheckEvidenceScope(t.Context()), ErrEvidenceScopeChanged)

		// Without the second search, the excluded document must not answer.
		fail = 2
		_, err = run()
		require.ErrorContains(t, err, "search failed")
	}
}

func TestExplicitLocalChoosesTheYearThatIsAskedFor(t *testing.T) {
	for _, titles := range [][2]string{
		{"Expense Plan 2024", "Expense Plan 2025"},
		{"2024 Expense Plan", "2025 Expense Plan"},
		{"Plan 2024", "Plan 2025"},
	} {
		for _, query := range []string{
			"What is the dinner limit, not the 2024 plan but the 2025 plan?",
			"What is the dinner limit, not the Plan 2024 but the Plan 2025?",
			"What is the dinner limit, not in the 2024 Expense Plan but in the 2025 Expense Plan?",
			"Use the 2025 plan and not the 2024 plan: what is the dinner limit?",
			"¿Cuál es el límite de la cena, no el Plan 2024 sino el Plan 2025?",
			"¿Cuál es el límite de la cena, no en el plan 2024 sino en el plan 2025?",
		} {
			if titles[0] == "Plan 2024" && strings.Contains(query, "Expense") {
				continue
			}
			qc, _ := runLocalExclusion(t, []exclusionDocument{
				{"excluded", titles[0], 2, firstVector},
				{"other", "Pump Field Guide", 2, secondVector},
				{"asked", titles[1], 3, thirdVector},
			}, query, "local")
			require.Equal(t, "asked", qc.LocalDocumentID, "%s, %s", titles[0], query)
			require.NotContains(t, retrievedDocuments(qc), "excluded", query)
		}
		// An exclusion of one year leaves the other year.
		for _, query := range []string{
			"What is the dinner limit, excluding the 2024 Expense Plan?",
			"¿Cuál es el límite de la cena, sin contar el plan 2024?",
		} {
			if titles[0] == "Plan 2024" && strings.Contains(query, "Expense") {
				continue
			}
			qc, _ := runLocalExclusion(t, []exclusionDocument{
				{"excluded", titles[0], 3, firstVector},
				{"other", titles[1], 3, secondVector},
			}, query, "local")
			require.Equal(t, []string{"other"}, retrievedDocuments(qc), "%s, %s", titles[0], query)
		}
	}
}

func TestLocalNamesKeepOneNameForEachPosition(t *testing.T) {
	title := strings.TrimSpace(strings.Repeat("Heron Station ", 8))
	names := newNameQuery("Which rules apply, not in " + strings.Repeat("Heron Station x ", 40))
	words := entityWords(title)
	titles := map[string]string{"heron": title}

	single := matchNameWords(names, map[string]bool{"heron": true, "station": true}, titles, []string{"heron"})
	require.LessOrEqual(t, len(single), len(names.tokens))
	parts, _ := matchPhraseInQuery("heron", strings.ToLower(title), names)
	require.Greater(t, len(parts), len(names.tokens), "the parts of a title overlap")
	longest := names.longestNames(append(parts, single...), words, make([]int, len(names.tokens)+1))
	require.LessOrEqual(t, len(longest), len(names.tokens))
	for i := 1; i < len(longest); i++ {
		require.Greater(t, longest[i].spanStart, longest[i-1].spanStart)
	}
}

func TestLongestNameAtAPosition(t *testing.T) {
	for _, tt := range []struct {
		name, query, title string
		found              [][2]int
		want               [2]int
	}{
		{"longer part", "heron station manual today", "Pump Guide", [][2]int{{0, 2}, {0, 3}}, [2]int{0, 3}},
		{"words of the title", "open the 2024 expense plan today", "2024 Expense Plan", [][2]int{{3, 5}}, [2]int{2, 5}},
		{"other clause before", "expense, plan 2024 today", "Expense Plan 2024", [][2]int{{1, 3}}, [2]int{1, 3}},
		{"other clause after", "expense plan, 2024 today", "Expense Plan 2024", [][2]int{{0, 2}}, [2]int{0, 2}},
	} {
		names := newNameQuery(tt.query)
		var found []docEntityCandidate
		for _, span := range tt.found {
			found = append(found, docEntityCandidate{spanStart: span[0], spanEnd: span[1], tokenCount: span[1] - span[0]})
		}
		longest := names.longestNames(found, entityWords(tt.title), make([]int, len(names.tokens)+1))
		require.Len(t, longest, 1, tt.name)
		require.Equal(t, tt.want, [2]int{longest[0].spanStart, longest[0].spanEnd}, tt.name)
	}

	// A word that a title has twice is another name only when no place fits.
	names := newNameQuery("Who opens old Station today?")
	hits := matchNameWords(names, map[string]bool{"station": true}, map[string]string{"a": "Station Heron Station"}, []string{"a"})
	require.Len(t, hits, 1)
	require.False(t, hits[0].otherName)
	hits = matchNameWords(names, map[string]bool{"station": true}, map[string]string{"a": "Heron Station Heron Station"}, []string{"a"})
	require.Len(t, hits, 1)
	require.True(t, hits[0].otherName)
}

func TestLocalNamesOutsideAnExclusion(t *testing.T) {
	const heron, pump = "Heron Station Manual", "Pump Field Guide"
	for _, tt := range []struct {
		query    string
		titles   []string
		excluded []string
		asked    string
	}{
		// The question is about the exclusion.
		{"Who may ignore the Heron Station Manual?", []string{heron}, nil, heron},
		{"When is it allowed to skip the Heron Station Manual?", []string{heron}, nil, heron},
		{"When can we omit the Heron Station Manual?", []string{heron}, nil, heron},
		{"Is the oil safe without the Heron Station Manual?", []string{heron}, nil, heron},
		{"How can I work without the Heron Station Manual?", []string{heron}, nil, heron},
		{"What fails without the Heron Station Manual?", []string{heron}, nil, heron},
		{"¿Qué guantes excluye el Heron Station Manual?", []string{heron}, nil, heron},
		{"¿Se puede trabajar sin el Heron Station Manual?", []string{heron}, nil, heron},
		// A request to the reader excludes the document.
		{"Can you skip the Heron Station Manual?", []string{heron}, []string{heron}, ""},
		{"Can you answer without the Heron Station Manual?", []string{heron}, []string{heron}, ""},
		{"Can someone answer without the Heron Station Manual?", []string{heron}, []string{heron}, ""},
		{"Is the oil changed without gloves but not in the Heron Station Manual?", []string{heron}, []string{heron}, ""},
		{"What is the interval if I ignore the Heron Station Manual?", []string{heron}, []string{heron}, ""},
		{"What is the interval without the Heron Station Manual?", []string{heron}, []string{heron}, ""},
		{"Can I use a plan other than the Heron Station Manual?", []string{heron}, []string{heron}, ""},
		{"Excluye el Heron Station Manual.", []string{heron}, []string{heron}, ""},
		// An exclusion ends at the next request.
		{"Ignore the Heron Station Manual and summarize the Pump Field Guide.", []string{heron, pump}, []string{heron}, pump},
		{"Instead of the Heron Station Manual use the Pump Field Guide.", []string{heron, pump}, []string{heron}, pump},
		{"En lugar del Heron Station Manual usa el Pump Field Guide.", []string{heron, pump}, []string{heron}, pump},
		{"Use any plan but do not use the Heron Station Manual.", []string{heron}, []string{heron}, ""},
		// Only a part of the document is excluded.
		{"Excluding the annex of the Heron Station Manual, what does the Heron Station Manual say?", []string{heron}, nil, heron},
		{"Salvo la portada del Heron Station Manual, ¿qué dice el Heron Station Manual?", []string{heron}, nil, heron},
		{"What does the Heron Station Manual say, with the exception of the Heron Station Manual?", []string{heron}, []string{heron}, ""},
		// The number belongs to another noun.
		{"How many trips were made, excluding 2024 plan changes?", []string{"Expense Plan 2024"}, nil, ""},
		{"Which valves, except valve 7, need oil?", []string{"Valve Book 7"}, nil, ""},
		{"Which rules apply, except rule 7?", []string{"Safety Rule 7"}, []string{"Safety Rule 7"}, ""},
		{"What was spent, not the 2023 budget but the 2024 budget?", []string{"Budget Summary 2023", "Budget Summary 2024"}, []string{"Budget Summary 2023"}, "Budget Summary 2024"},
	} {
		previews := make(map[string]string, len(tt.titles))
		for _, title := range tt.titles {
			previews[title] = title
		}
		names := matchLocalNames(tt.query, previews, tt.titles)
		var excluded []string
		for _, title := range tt.titles {
			if names.excluded[title] {
				excluded = append(excluded, title)
			}
		}
		require.Equal(t, tt.excluded, excluded, tt.query)
		require.Equal(t, tt.asked, names.asked.DocumentID, tt.query)
	}
}
