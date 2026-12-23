package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
)

// relabel sends the change that gives a document of the rig another value.
func (rig *metadataRig) relabel(t *testing.T, id, value string) {
	t.Helper()
	ctx, span := otel.Tracer("test").Start(t.Context(), "PATCH /documents/{doc_id}")
	defer span.End()
	rec := changeDocument(rig.db, changeRequest(ctx, id, `{"set_metadata":{"`+privateKey+`":"`+value+`"}}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestFilteredQueriesAfterADocumentChange(t *testing.T) {
	for _, system := range []string{inPostgreSQL, inPinecone, inMemory} {
		t.Run(system, func(t *testing.T) { checkFilteredQueriesAfterADocumentChange(t, system) })
	}
}

func checkFilteredQueriesAfterADocumentChange(t *testing.T, system string) {
	t.Helper()
	logs, spans := captureTelemetry(t)
	rig := newMetadataRig(t, system)
	const fields = metadataFilterBody + `,"mode":"global","collection":"team"`
	for _, accept := range []string{acceptJSON, acceptSSE} {
		t.Run(accept, func(t *testing.T) {
			ask := func(fields string) (documents []string, matched *bool) {
				documents, _, matched = filteredAnswer(t, rig.ask(t, streamQueryConfig(), accept, fields), accept)
				return documents, matched
			}
			rig.relabel(t, rig.matching, privateValue)
			rig.relabel(t, rig.other, otherValue)
			documents, _ := ask(fields)
			require.Equal(t, []string{rig.matching}, documents)

			rig.relabel(t, rig.matching, otherValue)
			documents, matched := ask(fields)
			require.Empty(t, documents, "the next query uses the new value")
			require.Equal(t, new(false), matched)
			rig.relabel(t, rig.other, privateValue)
			documents, matched = ask(fields)
			require.Equal(t, []string{rig.other}, documents)
			require.Equal(t, new(true), matched)
			documents, matched = ask(fields + `,"allowed_document_ids":["` + rig.matching + `"]`)
			require.Empty(t, documents, "metadata brings no document into a list that leaves it out")
			require.Equal(t, new(false), matched)

			// A change after the count and before the model.
			rig.onRerank = func() { rig.relabel(t, rig.other, otherValue) }
			rec := rig.ask(t, streamQueryConfig(), accept, fields)
			rig.onRerank = nil
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			require.Equal(t, "1", rec.Header().Get("Retry-After"))
			requireErrorBody(t, rec.Body.String(), "evidence_changed", "documents changed during the query")
			require.Empty(t, rig.converser.prompts)
		})
	}

	t.Run("a change while the model runs", func(t *testing.T) {
		rig.relabel(t, rig.matching, privateValue)
		change := func() { rig.relabel(t, rig.matching, otherValue) }
		rig.converser = &grantConverser{w: newGrantWorld(), afterGenerate: change}
		rec := rig.askAgain(t, streamQueryConfig(), acceptJSON, fields)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Equal(t, "1", rec.Header().Get("Retry-After"))
		requireErrorBody(t, rec.Body.String(), "evidence_changed", "documents changed during the query")

		rig.relabel(t, rig.matching, privateValue)
		rig.converser = &grantConverser{w: newGrantWorld(), beforeFrame: func(n int) {
			if n == 2 {
				change()
			}
		}}
		events := recordedEvents(t, rig.askAgain(t, streamQueryConfig(), acceptSSE, fields).Body.String())
		last := events[len(events)-1]
		require.Equal(t, "error", last.name)
		require.JSONEq(t, `"evidence_changed"`, string(last.data["error"]))
	})

	var measured strings.Builder
	require.NoError(t, rig.metrics.Registry.WriteText(&measured))
	traced := spanText(spans)
	require.Contains(t, traced, "UPDATE documents SET metadata=", "the statement text is traced")
	require.Contains(t, logs.String(), "document metadata changed")
	for place, text := range map[string]string{"logs": logs.String(), "spans": traced, "metrics": measured.String()} {
		require.NotContains(t, text, privateKey, place)
		require.NotContains(t, text, privateValue, place)
		require.NotContains(t, text, otherValue, place)
	}
}

// TestDocumentChangeSizeLimit measures the result as the metadata of an upload, before the service adds the
// document type.
func TestDocumentChangeSizeLimit(t *testing.T) {
	rig := newMetadataRig(t, inPostgreSQL)
	stored := func(id string) (text string) {
		t.Helper()
		require.NoError(t, rig.db.Pool.QueryRow(t.Context(), `SELECT metadata::text FROM documents WHERE id=$1`, id).Scan(&text))
		return text
	}
	send := func(id, body string) *httptest.ResponseRecorder {
		t.Helper()
		return changeDocument(rig.db, changeRequest(t.Context(), id, body))
	}
	// Two fields fill the limit exactly: {"a":"…","b":"…"} has 15 bytes around the texts.
	half := strings.Repeat("x", 30000)
	rest := strings.Repeat("y", maxMetadataBytes-15-len(half))
	upload := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", strings.NewReader(`{"content":"statement","metadata":{"a":"`+half+`","b":"`+rest+`"}}`))
	upload.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	IngestHandler(nil, rig.db, nil, 1<<20)(rec, upload)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var accepted IngestResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &accepted))

	for name, id := range map[string]string{"an upload at the limit": accepted.DocumentID, "metadata without a document type": rig.other} {
		t.Run(name, func(t *testing.T) {
			if id == rig.other {
				_, err := rig.db.Pool.Exec(t.Context(), `UPDATE documents SET metadata='{}' WHERE id=$1`, id)
				require.NoError(t, err)
			}
			require.Equal(t, http.StatusOK, send(id, `{"set_metadata":{"a":"`+half+`"}}`).Code)
			require.Equal(t, http.StatusOK, send(id, `{"set_metadata":{"b":"`+strings.ToUpper(rest)+`"}}`).Code, "65,536 bytes")
			before := stored(id)
			answer := send(id, `{"set_metadata":{"b":"`+rest+`z"}}`)
			require.Equal(t, http.StatusBadRequest, answer.Code, "65,537 bytes")
			requireErrorBody(t, answer.Body.String(), "validation", errChangedMetadataTooLarge.Error())
			require.Equal(t, before, stored(id))
			require.Equal(t, http.StatusOK, send(id, `{"set_metadata":{"c":1},"remove_metadata":["a"]}`).Code)
		})
	}
	rec = send(accepted.DocumentID, `{"remove_metadata":["b"]}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var answer DocumentChangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
	require.JSONEq(t, `{"c":1,"doc_type":"`+domain.DefaultDocType+`"}`, string(answer.Metadata))
}
