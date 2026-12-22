package pipeline

import (
	"math"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/stretchr/testify/require"
)

type namedDocument struct {
	id, preview string
	score       float64
}

func routeNamedDocuments(t *testing.T, docs []namedDocument, query, requested string) *QueryContext {
	t.Helper()
	names := make(map[string]string, len(docs))
	var chunks []domain.Chunk
	count := make(map[string]int, len(docs))
	for _, doc := range docs {
		count[doc.id] += 3
		names[doc.id] = doc.preview
		vector := []float32{float32(doc.score), float32(math.Sqrt(1 - doc.score*doc.score))}
		chunks = append(chunks, routingFixtureChunks(doc.id, count[doc.id], vector)[count[doc.id]-3:]...)
	}
	qc, embeds, searches := runRoutingFixture(t, RoutingConfig{}, names, chunks, query, requested, 6)
	require.Equal(t, 1, embeds, query)
	require.Equal(t, 2, searches, query)
	return qc
}

func TestDefaultRoutingMatchesDocumentNames(t *testing.T) {
	const (
		heron    = "Heron Station Manual\n\nCheck the oil every week."
		osprey   = "Osprey Station Manual\n\nCheck the oil every day."
		travel   = "Travel Policy\n\nEmployees book the train first."
		holidays = "Holiday Schedule 2026\n\nThe office closes on public holidays."
	)
	const (
		parking = "Parking Rules\n\nValid from 1 March 2026. Approved by Laura Gomez for the Acme Corp site in New York."
		minutes = "Notes of the last meeting\nPresent: Nadia Petrova, Laura Gomez"
		smith   = "Smith's Travel Policy\n\nBook the train first."
	)
	acme := []namedDocument{{"other", "Opening hours", .6}, {"parking", parking, .5}}
	board := []namedDocument{{"fair", "Program of the fair", .85}, {"minutes", minutes, .5}}
	acmeTravel := []namedDocument{{"other", "Opening hours", .6}, {"smith", smith, .5}}
	archive := []namedDocument{{"other", "Opening hours", .6}, {"norte", "Manual de la Estación Norte\n\nAceite.", .5}}
	fiveHits := []namedDocument{{"heron", heron, .6}, {"heron", heron, .6}}
	stations := []namedDocument{{"heron", heron, .6}, {"osprey", osprey, .5}}
	offices := []namedDocument{{"holidays", holidays, .6}, {"travel", travel, .5}}
	for _, tt := range []struct {
		name, query string
		docs        []namedDocument
		reason      retriever.RouteReason
		document    string
	}{
		{"general word, low score", "What is the policy for public holidays?", offices, retriever.RouteReasonLowScore, ""},
		{"general word, high score", "What is the policy for public holidays?", []namedDocument{{"holidays", holidays, .9}, {"travel", travel, .5}}, retriever.RouteReasonScoreThreshold, "holidays"},
		{"title before a body", "Who books the train under the Travel Policy?", offices, retriever.RouteReasonNamedEntity, "travel"},
		{"title in lower case", "who books the train under the travel policy?", offices, retriever.RouteReasonNamedEntity, "travel"},
		{"one of two parallel titles", "How often is the oil filter changed in the Osprey Station Manual?", stations, retriever.RouteReasonNamedEntity, "osprey"},
		{"words shared by parallel titles", "How often does the Station Manual change?", stations, retriever.RouteReasonAmbiguousEntities, ""},
		{"shared words in lower case", "how often does the station manual change?", stations, retriever.RouteReasonAmbiguousEntities, ""},
		{"shared words and a capitalized word", "What does the station manual say about Osprey?", stations, retriever.RouteReasonAmbiguousEntities, ""},
		{"capitalized word of one title", "How often is the oil changed at Osprey?", stations, retriever.RouteReasonNamedEntity, "osprey"},
		{"possessive word of one title", "How often is Osprey's oil changed?", stations, retriever.RouteReasonNamedEntity, "osprey"},
		{"capitalized word of two titles", "What does the Manual say about oil?", stations, retriever.RouteReasonAmbiguousEntities, ""},
		{"one word of each title", "Does Heron share its oil with Osprey?", stations, retriever.RouteReasonAmbiguousEntities, ""},
		{"lower-case word", "How often is the oil changed at osprey?", stations, retriever.RouteReasonLowScore, ""},
		{"first word of the question", "Osprey oil interval?", stations, retriever.RouteReasonLowScore, ""},
		{"first word of a later sentence", "The oil is low. Osprey interval?", stations, retriever.RouteReasonLowScore, ""},
		{"first word of a later line", "The oil is low\nOsprey interval", stations, retriever.RouteReasonLowScore, ""},
		{"question in capitals", "HOW OFTEN IS THE OIL CHANGED AT OSPREY?", stations, retriever.RouteReasonLowScore, ""},
		{"excluded title", "Who checks the oil, excluding the Osprey Station Manual?", stations, retriever.RouteReasonNegatedEntity, ""},
		{"excluded title in lower case", "who checks the oil, excluding the osprey station manual?", stations, retriever.RouteReasonNegatedEntity, ""},
		{"excluded title and a capitalized word", "Excluding the heron station manual, who checks the oil at Osprey?", stations, retriever.RouteReasonNegatedEntity, ""},
		{"excluded word", "Who checks the oil, excluding Osprey?", stations, retriever.RouteReasonNegatedEntity, ""},
		{"exclusion before two names", "Does Heron change the oil without Osprey?", stations, retriever.RouteReasonNegatedEntity, ""},
		{"word with another number", "When did the Apollo 11 archive open?", []namedDocument{{"other", "Opening hours", .6}, {"apollo", "Apollo 13\n\nThe archive opens at nine.", .5}}, retriever.RouteReasonLowScore, ""},
		{"two-letter word", "When did the QA team start?", []namedDocument{{"other", "Opening hours", .6}, {"handbook", "QA Handbook\n\nThe team starts at nine.", .5}}, retriever.RouteReasonLowScore, ""},
		{"connector", "When did the Von series start?", []namedDocument{{"other", "Opening hours", .6}, {"archive", "Archiv von Berg\n\nThe series starts here.", .5}}, retriever.RouteReasonLowScore, ""},
		{"Spanish title", "¿Quién reserva el tren según la Política de Viajes?", []namedDocument{{"holidays", "Calendario Laboral\n\nDías festivos.", .6}, {"travel", "Política de Viajes\n\nEl personal reserva el tren.", .5}}, retriever.RouteReasonNamedEntity, "travel"},
		{"Spanish general word", "¿Cuál es la política de días festivos?", []namedDocument{{"holidays", "Calendario Laboral\n\nDías festivos.", .6}, {"travel", "Política de Viajes\n\nEl personal reserva el tren.", .5}}, retriever.RouteReasonLowScore, ""},
		{"Spanish capitalized word", "¿Quién cambia el aceite en Águila?", []namedDocument{{"garza", "Manual Garza\n\nAceite.", .6}, {"aguila", "Manual Aguila\n\nAceite.", .5}}, retriever.RouteReasonNamedEntity, "aguila"},
		{"Spanish first word of the question", "Hola, ¿Garza cambia el aceite?", []namedDocument{{"garza", "Manual Garza\n\nAceite.", .6}, {"aguila", "Manual Aguila\n\nAceite.", .5}}, retriever.RouteReasonLowScore, ""},
		{"date under a title", "On what days is the office closed in March 2026?", acme, retriever.RouteReasonLowScore, ""},
		{"month under a title", "Is the office closed on a Monday in March?", acme, retriever.RouteReasonLowScore, ""},
		{"person under a title", "What did Laura Gomez order for the party?", acme, retriever.RouteReasonLowScore, ""},
		{"first name under a title", "What did Laura order for the party?", acme, retriever.RouteReasonLowScore, ""},
		{"company under a title", "When does the Acme office close?", acme, retriever.RouteReasonLowScore, ""},
		{"city under a title", "when does the new york office close?", acme, retriever.RouteReasonLowScore, ""},
		{"excluded person under a title", "Who parks here, excluding Laura Gomez?", acme, retriever.RouteReasonLowScore, ""},
		{"title above names", "Where do visitors park under the Parking Rules?", acme, retriever.RouteReasonNamedEntity, "parking"},
		{"person in another document", "What does Nadia talk about at the fair?", board, retriever.RouteReasonScoreThreshold, "fair"},
		{"title after empty lines", "Who parks under the Parking Rules?", []namedDocument{{"other", "Opening hours", .6}, {"parking", " \r\n\r\nParking Rules\r\nApproved by Laura Gomez", .5}}, retriever.RouteReasonNamedEntity, "parking"},
		{"name after empty lines", "What did Laura Gomez order?", []namedDocument{{"other", "Opening hours", .6}, {"parking", " \r\n\r\nParking Rules\r\nApproved by Laura Gomez", .5}}, retriever.RouteReasonLowScore, ""},
		{"name after a carriage return", "What did Laura Gomez order?", []namedDocument{{"other", "Opening hours", .6}, {"parking", "Parking Rules\rApproved by Laura Gomez", .5}}, retriever.RouteReasonLowScore, ""},
		{"part of a title after a quantifier", "Who reads every Station Manual?", fiveHits, retriever.RouteReasonNamedEntity, "heron"},
		{"other manual with all probe hits from one", "How often is the oil filter changed in the Osprey Station Manual?", fiveHits, retriever.RouteReasonAmbiguousEntities, ""},
		{"same manual with all probe hits", "How often is the oil filter changed in the Heron Station Manual?", fiveHits, retriever.RouteReasonNamedEntity, "heron"},
		{"two manuals with all probe hits from one", "Is the Osprey Station Manual newer than the Heron Station Manual?", fiveHits, retriever.RouteReasonAmbiguousEntities, ""},
		{"part of a title after an article", "How often does the Station Manual change?", fiveHits, retriever.RouteReasonNamedEntity, "heron"},
		{"part of a title after a possessive", "How often does our Station Manual change?", fiveHits, retriever.RouteReasonNamedEntity, "heron"},
		{"part of a title after a clause", "For Osprey, how often does it change? Station Manual, please", fiveHits, retriever.RouteReasonNamedEntity, "heron"},
		{"possessive inside a title", "Who books the train under Smith's Travel Policy?", acmeTravel, retriever.RouteReasonNamedEntity, "smith"},
		{"other possessive before a part of a title", "Who books the train under Baker's Travel Policy?", acmeTravel, retriever.RouteReasonAmbiguousEntities, ""},
		{"spelling variant before a part of a title", "Who reads the Ceder Station Manual?", []namedDocument{{"other", "Opening hours", .6}, {"cedar", "Cedar Station Manual North\n\nOil.", .5}}, retriever.RouteReasonNamedEntity, "cedar"},
		{"connector left out of a title", "¿Quién revisa el manual Estación Norte?", archive, retriever.RouteReasonNamedEntity, "norte"},
		{"other word before a part of a Spanish title", "¿Quién revisa el taller Estación Norte?", archive, retriever.RouteReasonAmbiguousEntities, ""},
		{"several requests", "Who checks the oil and the filter, excluding Osprey?", stations, retriever.RouteReasonMultiNeed, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			qc := routeNamedDocuments(t, tt.docs, tt.query, "")
			require.Equal(t, tt.reason, qc.RouteReason)
			require.Equal(t, tt.document, qc.LocalDocumentID)
			if tt.document == "" {
				require.Equal(t, "GLOBAL", qc.RetrievalMode)
				require.Empty(t, qc.EntityDocumentID)
				return
			}
			require.Equal(t, "LOCAL", qc.RetrievalMode)
			require.Equal(t, tt.document, string(qc.RetrievedChunks[0].Chunk.DocumentID))
		})
	}
}

func TestExplicitLocalMatchesDocumentNames(t *testing.T) {
	docs := []namedDocument{
		{"heron", "Heron Station Manual\n\nCheck the oil every week.", .9},
		{"osprey", "Osprey Station Manual\n\nCheck the oil every day.", .5},
	}
	for _, tt := range []struct{ query, document, entity string }{
		{"How often is the oil changed in the Osprey Station Manual?", "osprey", "osprey station manual"},
		{"How often is the oil changed at Osprey?", "osprey", "osprey station manual"},
		{"How often is the oil changed at osprey?", "heron", ""},
		{"How often does the Station Manual change?", "heron", ""},
	} {
		qc := routeNamedDocuments(t, docs, tt.query, "local")
		require.Equal(t, "LOCAL", qc.RetrievalMode, tt.query)
		require.Equal(t, retriever.RouteReasonExplicitLocal, qc.RouteReason, tt.query)
		require.Equal(t, tt.document, qc.LocalDocumentID, tt.query)
		require.Equal(t, tt.entity, qc.NamedEntity, tt.query)
		require.Equal(t, tt.document, string(qc.RetrievedChunks[0].Chunk.DocumentID), tt.query)
	}
}

func TestDefaultRoutingIgnoresUnreadableDocumentNames(t *testing.T) {
	store := memory.NewFakeVectorStore()
	chunks := append(routingFixtureChunks("hidden", 2, []float32{1, 0}), routingFixtureChunks("heron", 3, []float32{.5, .866})...)
	require.NoError(t, store.Upsert(t.Context(), "", chunks))
	visibility := scopeVisibility{visible: map[string]struct{}{"heron": {}}}
	for _, hidden := range []string{"", "Osprey Station Manual", "Heron Station Manual", "Heron Handbook North"} {
		previews := &scopePreviews{values: map[string]string{"heron": "Heron Station Manual", "hidden": hidden}}
		for query, reason := range map[string]retriever.RouteReason{
			"How often is the oil changed in the Heron Station Manual?": retriever.RouteReasonNamedEntity,
			"How often is the oil changed at Heron?":                    retriever.RouteReasonNamedEntity,
			"How often is the oil changed at Osprey?":                   retriever.RouteReasonLowScore,
		} {
			ret := retriever.NewRetriever(store, &scopeCountingEmbedder{}, .70, 6)
			qc := &QueryContext{OriginalQuery: query, SubQueries: []string{query}, MaxChunks: 6}
			require.NoError(t, NewRoutingStageWithScope(ret, visibility, previews).Run(t.Context(), qc))
			require.Equal(t, reason, qc.RouteReason, "%s, hidden name %q", query, hidden)
			require.Equal(t, []string{"heron"}, previews.requested)
		}
	}
}

func TestNamedDocumentIsFilledUpFromTheScope(t *testing.T) {
	for _, size := range []int{1, 2} {
		chunks := append(routingFixtureChunks("osprey", size, []float32{.5, .866}), routingFixtureChunks("heron", 3, []float32{.6, .8})...)
		names := map[string]string{"heron": "Heron Station Manual", "osprey": "Osprey Station Manual"}
		qc, embeds, searches := runRoutingFixture(t, RoutingConfig{}, names, chunks, "How often is the oil changed at Osprey?", "", 6)
		require.Equal(t, "osprey", qc.LocalDocumentID)
		require.Equal(t, 1, embeds)
		require.Equal(t, 3, searches)
		require.Len(t, qc.RetrievedChunks, size+3)
		for i, chunk := range qc.RetrievedChunks {
			require.Equal(t, i < size, chunk.Chunk.DocumentID == "osprey")
		}
	}
}
