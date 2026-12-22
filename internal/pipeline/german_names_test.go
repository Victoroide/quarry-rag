package pipeline

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/stretchr/testify/require"
)

// German capitalizes every noun, so the noun that a question shares with the
// title of another document must not select that document.
func TestDefaultRoutingWithGermanNouns(t *testing.T) {
	for _, tt := range []struct{ title, query string }{
		{"Hausordnung Gebäude Nord", "Ist ein Brand im Gebäude gedeckt?"},
		{"Reiserichtlinie Vertrieb", "Wer genehmigt eine Reise für den Vertrieb?"},
		{"Kalender Urlaub 2026", "Wie viele Tage Urlaub bekommt ein Lehrling?"},
		{"Handbuch Fahrzeug Flotte", "Welches Fahrzeug darf ich am Wochenende nutzen?"},
		{"Reinigung Küche Schichten", "Dürfen Gäste abends die Küche benutzen?"},
		{"Leitfaden Gehalt Zahlung", "Hallo zusammen. Wann wird das Gehalt für Überstunden gezahlt?"},
		{"Parken Regeln Hof", "Was kostet das Parken?"},
		{"Kündigung Fristen Probezeit", "Was gilt in der Probezeit?"},
		{"Schlüssel Ausgabe Pforte", "Was passiert an der Pforte?"},
		{"Umzug Checkliste Berlin", "Warum dauert jeder Umzug lange?"},
		{"Umzug Checkliste Berlin", "Wohin geht jeder Umzug?"},
		{"Umzug Checkliste Berlin", "Was sagt 'Rules of the House' über einen Umzug?"},
	} {
		docs := []namedDocument{{"answer", "Versicherung Anlagen\n\nEin Brand ist gedeckt.", .6}, {"other", tt.title + "\n\nRegeln.", .5}}
		qc := routeNamedDocuments(t, docs, tt.query, "")
		require.Equal(t, retriever.RouteReasonLowScore, qc.RouteReason, tt.query)
		require.Equal(t, "GLOBAL", qc.RetrievalMode, tt.query)

		docs[0].score = .9
		qc = routeNamedDocuments(t, docs, tt.query, "")
		require.Equal(t, retriever.RouteReasonScoreThreshold, qc.RouteReason, tt.query)
		require.Equal(t, "answer", qc.LocalDocumentID, tt.query)

		qc = routeNamedDocuments(t, docs, tt.query, "local")
		require.Equal(t, "answer", qc.LocalDocumentID, tt.query)
	}
}

func TestDefaultRoutingKeepsNamesNextToGermanWords(t *testing.T) {
	for _, tt := range []struct{ title, query string }{
		// Two or more words name a document in a German question.
		{"Hausordnung Gebäude Nord", "Was steht in der Hausordnung Gebäude Nord?"},
		{"Umzug Checkliste Berlin", "Wo finde ich die Umzug Checkliste?"},
		{"Versicherung Anlagen", "was deckt die versicherung anlagen?"},
		// A question in another language can quote a German name.
		{"Hausordnung Gebäude Nord", "What does the Hausordnung say about noise?"},
		{"Hausordnung Gebäude Nord", "¿Qué dice la Hausordnung sobre el ruido?"},
		{"Vertrag für Mieter Adlershof", "Who signs the Vertrag für Adlershof?"},
		{"Vertrag für Mieter Adlershof", "¿Quién firma el Vertrag für Adlershof?"},
		{"Vertrag für Mieter Adlershof", "Read Vertrag für Adlershof"},
		{"Leben im Quartier Süd", "Resume Leben im Quartier"},
		{"Merlin Release Notes", "Please translate 'Wo ist der Ausgang' for Merlin"},
		{"Merlin Release Notes", "Translate “Wo ist der Ausgang”, says Merlin"},
		// Words that German shares with other languages.
		{"Falcon Budget 2026", "Was Falcon approved?"},
		{"Falcon Budget 2026", "Did der Spiegel write about Falcon?"},
		{"Falcon Budget 2026", "Will Falcon die out?"},
		{"Falcon Budget 2026", "Do batteries die faster at Falcon?"},
		{"Falcon Budget 2026", "IST staff visit Falcon"},
		{"Van der Berg Agreement", "¿Cuándo firmó van der Berg el contrato?"},
		{"Plano Obras Coimbra", "Quando terminam obras das escolas em Coimbra?"},
		{"Charte Atelier Rennes", "Qui ferme les portes des ateliers de Rennes?"},
		{"Turni Magazzino Trieste", "Quando aprono i turni di Trieste?"},
		{"Atlas Vedligehold 2026", "Hvornår er den næste kontrol af Atlas?"},
		{"Nordwerk Håndbog Pumper", "Hvem har den nøgle der passer til Nordwerk?"},
		{"Atlas Vedlikehold 2026", "Hvem reparerer den gamle pumpen Atlas?"},
		{"Lindenhof Regler Hus", "Hvor er den røde døra på Lindenhof?"},
		{"Atlas Underhåll 2026", "Vem lagar den gamla pumpen Atlas?"},
		{"Falcon Budget 2026", "Får den som arbetar i Falcon ledigt?"},
		{"Falcon Budget 2026", "Hoeveel kost die nieuwe auto voor Falcon?"},
		{"Nordwerk Handboek Pompen", "Wie tekent het contract met Nordwerk?"},
	} {
		docs := []namedDocument{{"answer", "Opening hours\n\nNine to five.", .9}, {"named", tt.title + "\n\nRules.", .5}}
		qc := routeNamedDocuments(t, docs, tt.query, "")
		require.Equal(t, retriever.RouteReasonNamedEntity, qc.RouteReason, tt.query)
		require.Equal(t, "named", qc.LocalDocumentID, tt.query)
	}
}
