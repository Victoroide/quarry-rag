package handler

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const tooManyMatches = "filter_metadata matches more documents than one query can search; add a condition or a collection"

// A store without the metadata gets the matching documents as a list, which has
// the limit of an allowlist.
func TestMetadataFilterListsAtMostTheAllowedDocuments(t *testing.T) {
	for _, system := range []string{inPostgreSQL, inPinecone, inMemory} {
		t.Run(system, func(t *testing.T) {
			rig := newMetadataRig(t, system)
			both := []string{rig.matching, rig.archived}
			slices.Sort(both)
			for _, accept := range []string{acceptJSON, acceptSSE} {
				cfg := streamQueryConfig()
				cfg.MaxAllowedDocumentIDs = 2
				documents, _, matched := filteredAnswer(t, rig.ask(t, cfg, accept, metadataFilterBody), accept)
				require.Equal(t, both, documents, "as many matches as the limit")
				require.Equal(t, new(true), matched)

				cfg.MaxAllowedDocumentIDs = 1
				documents, _, _ = filteredAnswer(t, rig.ask(t, cfg, accept, metadataFilterBody+`,"collection":"team"`), accept)
				require.Equal(t, []string{rig.matching}, documents, "a collection makes the list shorter")

				rig.embedder.calls = 0
				if rig.pinecone != nil {
					rig.pinecone.searches = nil
				}
				rec := rig.ask(t, cfg, accept, metadataFilterBody)
				if system == inPostgreSQL {
					documents, _, _ = filteredAnswer(t, rec, accept)
					require.Equal(t, both, documents, "a store with the metadata needs no list")
					continue
				}
				require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
				requireErrorBody(t, rec.Body.String(), "scope_too_large", tooManyMatches)
				require.Zero(t, rig.embedder.calls)
				require.Empty(t, rig.converser.prompts)
				if rig.pinecone != nil {
					require.Empty(t, rig.pinecone.searches)
				}
			}
			if system != inPostgreSQL {
				var counted strings.Builder
				require.NoError(t, rig.metrics.Registry.WriteText(&counted))
				require.Contains(t, counted.String(), `quarry_queries_total{outcome="refused"} 2`)
			}
		})
	}
}

// Each search of a long list takes two requests, exactly as the same list in
// allowed_document_ids does, and none of them names another document.
func TestMetadataFilterSendsNoMoreRequestsThanAList(t *testing.T) {
	rig := newMetadataRig(t, inPinecone)
	const listed = 10_001
	rows, err := rig.db.Pool.Query(t.Context(), `INSERT INTO documents(id,incarnation,content,status,doc_type,collection,metadata)
 SELECT gen_random_uuid(),gen_random_uuid(),'','completed','record','large',jsonb_build_object($1::text,$2::text) FROM generate_series(1,$3::int) RETURNING id::text`,
		privateKey, privateValue, listed-2)
	require.NoError(t, err)
	want := []string{rig.matching, rig.archived}
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		want = append(want, id)
	}
	require.NoError(t, rows.Err())
	slices.Sort(want)
	list := `"allowed_document_ids":["` + strings.Join(want, `","`) + `"]`
	for _, mode := range []string{"auto", "local", "global"} {
		t.Run(mode, func(t *testing.T) {
			run := func(fields string) [][]string {
				rig.pinecone.searches = nil
				documents, _, _ := filteredAnswer(t, rig.ask(t, streamQueryConfig(), acceptJSON, fields+`,"mode":"`+mode+`"`), acceptJSON)
				require.Len(t, documents, 2)
				return rig.pinecone.searches
			}
			byList, byFilter := run(list), run(metadataFilterBody)
			require.Equal(t, byList, byFilter)
			require.Equal(t, [][]string{want[:10_000], want[10_000:]}, byFilter[:2])
			for _, ids := range byFilter {
				require.NotEmpty(t, ids)
				require.NotContains(t, ids, rig.other)
			}
		})
	}
}

// A document that stops matching between the list and the search is withheld,
// and a further search for the lost hit stays inside the list.
func TestMetadataFilterWithholdsAChangedDocument(t *testing.T) {
	for _, system := range []string{inPinecone, inMemory} {
		for _, refill := range []bool{false, true} {
			for _, accept := range []string{acceptJSON, acceptSSE} {
				name := system + "/" + accept
				if refill {
					name += "/refill"
				}
				t.Run(name, func(t *testing.T) {
					rig := newMetadataRig(t, system)
					both := []string{rig.matching, rig.archived}
					slices.Sort(both)
					cfg := streamQueryConfig()
					cfg.HostedVisibilityRefill, cfg.HostedVisibilityExtraRequests = refill, 2
					rig.embedder.before = func() { rig.setValue(t, rig.matching, otherValue) }
					// The changed document is the nearest one, so a search for one hit finds it.
					rec := rig.ask(t, cfg, accept, metadataFilterBody+`,"mode":"global","max_chunks":1`)
					documents, _, matched := filteredAnswer(t, rec, accept)
					require.NotContains(t, rec.Body.String(), rig.matching)
					require.NotContains(t, documents, rig.other)
					require.Equal(t, new(true), matched)
					for _, prompt := range rig.converser.prompts {
						require.NotContains(t, prompt, rig.matching)
					}
					if rig.pinecone == nil {
						return
					}
					for _, ids := range rig.pinecone.searches {
						require.Equal(t, both, ids)
					}
					if refill {
						require.Greater(t, len(rig.pinecone.searches), 1)
						require.Equal(t, []string{rig.archived}, documents, "the lost hit is replaced from the same list")
						return
					}
					require.Empty(t, documents)
				})
			}
		}
	}
}
