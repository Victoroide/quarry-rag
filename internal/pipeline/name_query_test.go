package pipeline

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A name check is prepared once for a query and reused, so the result for one
// document must not depend on the other documents.
func TestNameChecksAreReusedAcrossDocuments(t *testing.T) {
	names := strings.Fields("Cedar Archive North Station Manual 11 13 B C de")
	others := strings.Fields("not never the excluding without except excluded included include including " +
		"from of in is been isn't only already other than open badge , . ? " +
		"but and one do use counting why no el sin contar menos todos")
	// A fixed sequence keeps the generated queries the same in every run.
	state := 865
	pick := func(n int) int {
		state = (state*1103515245 + 12345) & 0x7fffffff
		return (state >> 8) % n
	}
	text := func(words, otherPercent int) string {
		var out []string
		for range words {
			from := names
			if pick(100) < otherPercent {
				from = others
			}
			out = append(out, from[pick(len(from))])
		}
		return strings.Join(out, " ")
	}
	order := []string{"a", "b", "c"}
	excluded := 0
	for range 20000 {
		query := text(2+pick(14), 50)
		previews := make(map[string]string, len(order))
		var single []string
		negated := false
		for _, id := range order {
			previews[id] = text(2+pick(5), 0)
			match := MatchNamedEntityEvidence(query, previews, []string{id})
			negated = negated || match.Negated
			if match.DocumentID != "" {
				single = append(single, id)
			}
		}
		match := MatchNamedEntityEvidence(query, previews, order)
		message := fmt.Sprintf("query %q, names %q", query, previews)
		require.Equal(t, negated, match.Negated, message)
		if negated {
			excluded++
			continue
		}
		require.Equal(t, len(single) != 0, match.DocumentID != "" || match.Ambiguous, message)
		if len(single) == 1 {
			require.Equal(t, single[0], match.DocumentID, message)
		}
	}
	require.Greater(t, excluded, 200, "too few exclusions to compare")
}

func TestNameExclusionDistance(t *testing.T) {
	previews := map[string]string{"cedar": "Cedar Archive North"}
	for _, tt := range []struct {
		query   string
		negated bool
	}{
		{"not Cedar Archive North", true},
		{"not the Cedar Archive North", true},
		{"not a Cedar Archive North", false},
		{"not from Cedar Archive North", false},
		{"excluding all large files from Cedar Archive", true},
		{"excluding files to Cedar Archive", false},
		{"without a badge Cedar Archive", true},
		{"without a badge from Cedar Archive", false},
		{"excluded the Cedar Archive", true},
		{"excluded files Cedar Archive", false},
		{"do not really omit Cedar Archive", false},
		{"is Cedar Archive not only really already excluded", true},
		{"is Cedar Archive not really already excluded", false},
		{"is not Cedar Archive really excluded", false},
		{"is not Cedar Archive really included", true},
		{"skip lunch, Cedar Archive", false},
		{"Cedar Archive, excluded from lunch", false},
	} {
		match := MatchNamedEntityEvidence(tt.query, previews, []string{"cedar"})
		require.Equal(t, tt.negated, match.Negated, tt.query)
		require.Equal(t, !tt.negated, match.DocumentID == "cedar", tt.query)
	}
}

func TestOverlappingNamePartsShareOneMatch(t *testing.T) {
	query := newNameQuery("Who opens Cedar Archive North today?")
	hits, excluded := matchPhraseInQuery("cedar", "cedar archive north station", query)
	require.False(t, excluded)
	require.Len(t, hits, 1)
	require.Equal(t, "cedar archive north", hits[0].entity)
}

func TestNamePartsInAQuery(t *testing.T) {
	const (
		planta = "Archivo Central Planta Excluida de Zona Norte"
		apollo = "Apollo 11 Station Manual"
	)
	for _, tt := range []struct {
		name, query string
		titles      []string
		document    string
		negated     bool
	}{
		{"part that starts with a number", "When did 11 Station open?", []string{apollo}, "", false},
		{"part after a number", "Who wrote the 11 Station Manual?", []string{apollo}, "0", false},
		{"parts in two clauses", "Who opens Cedar Archive, North Station?", []string{"Cedar Archive North Station"}, "0", false},
		{"part before an exclusion", "archivo central planta excluida de zona norte", []string{planta}, "", true},
		{"part before an exclusion after a shorter name", "archivo central planta excluida de zona norte", []string{"Archivo Central Sur", planta}, "", true},
	} {
		previews := make(map[string]string, len(tt.titles))
		var order []string
		for i, title := range tt.titles {
			order = append(order, fmt.Sprint(i))
			previews[order[i]] = title
		}
		match := MatchNamedEntityEvidence(tt.query, previews, order)
		require.Equal(t, tt.document, match.DocumentID, tt.name)
		require.Equal(t, tt.negated, match.Negated, tt.name)
	}
}
