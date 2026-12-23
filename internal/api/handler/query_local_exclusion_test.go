package handler

import (
	"net/http"
	"regexp"
	"slices"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

var stageTimings = regexp.MustCompile(`"stage_timings_ms":\{[^}]*\}`)

func TestAuthorizedLocalQuerySkipsAnExcludedDocument(t *testing.T) {
	ask := func(question, extra string) string {
		return `{"query":"` + question + `","mode":"local","include_citations":true` + extra + `}`
	}
	const (
		english = "When does the office open, not in the Alpha Records?"
		spanish = "¿Cuándo abre la oficina, no el de Alpha Records?"
	)
	for _, kind := range grantKinds {
		for _, accept := range []string{acceptJSON, acceptSSE} {
			t.Run(string(kind)+"/"+accept, func(t *testing.T) {
				// run also returns the body without the measured times.
				run := func(body string, hidden bool, readable ...string) (docs []string, prompts int, text string) {
					rig := newGrantRig(t, kind, nil)
					rig.w.documents = slices.DeleteFunc(rig.w.documents, func(d *grantDocument) bool {
						if d.id == docHidden {
							return !hidden
						}
						return readable != nil && !slices.Contains(readable, d.id)
					})
					rec := rig.serve(t, userA1, body, accept)
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					require.Contains(t, rec.Body.String(), `"mode":"LOCAL"`)
					docs, _ = scoredDocs(t, rec)
					return docs, len(rig.converser.prompts), stageTimings.ReplaceAllString(rec.Body.String(), "")
				}
				for _, question := range []string{english, spanish} {
					docs, _, text := run(ask(question, ""), true)
					require.Equal(t, []string{docShared}, docs, question)
					_, _, without := run(ask(question, ""), false)
					require.Equal(t, without, text, "an unreadable document changes nothing")

					docs, prompts, text := run(ask(question, ""), true, docVisible)
					require.Empty(t, docs, "grants that leave one document are no choice of the caller")
					require.Zero(t, prompts)
					require.NotContains(t, text, docVisible)

					docs, _, _ = run(ask(question, `,"allowed_document_ids":["`+docVisible+`"]`), true)
					require.Equal(t, []string{docVisible}, docs, "one allowed document is stronger than the question")

					docs, _, unreadable := run(ask(question, `,"allowed_document_ids":["`+docVisible+`","`+docHidden+`"]`), true)
					require.Empty(t, docs)
					_, _, unknown := run(ask(question, `,"allowed_document_ids":["`+docVisible+`","`+uuid.NewString()+`"]`), true)
					require.Equal(t, unknown, unreadable, "an unreadable document answers like an unknown one")
				}
				// Excluding the name of an unreadable document is like excluding any other name.
				docs, _, text := run(ask("When does the office open, not in the Zephyr Industries?", ""), true)
				require.Equal(t, []string{docVisible, docShared}, docs)
				_, _, without := run(ask("When does the office open, not in the Zephyr Industries?", ""), false)
				require.Equal(t, without, text)
			})
		}
	}
}

func TestLocalQueryPastExcludedDocumentsFitsTheSearchBudget(t *testing.T) {
	const partitions = 3
	rig := newSetRig(t, domain.GrantScopeMembership, func(cfg *config.Config) { cfg.DocumentSetMaxBatches = 2*partitions + 1 })
	rig.store.partitionSize = 4
	set := bigSet(rig, 4*partitions)
	// The five best documents, which are the whole probe, have the excluded name.
	for i, doc := range rig.w.documents {
		doc.preview = "Beta Guides office"
		if i < 5 {
			doc.preview, doc.score = "Alpha Records office", .9
		}
	}
	rec := rig.serve(t, userA1, `{"query":"When does the office open, not in the Alpha Records?","mode":"local","document_set_id":"`+set+`"}`, acceptJSON)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	docs, _ := scoredDocs(t, rec)
	require.Len(t, docs, 7, "the chosen document and the top-up from the second search")
	for _, doc := range rig.w.documents[:5] {
		require.NotContains(t, docs, doc.id)
	}
	require.Len(t, rig.store.filters, 3, "the probe, the second search and the chosen document")
	require.LessOrEqual(t, rig.store.hostedCalls, 2*partitions+1)
}
