package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const (
	visibleName  = "visible report.pdf"
	replacedName = "replacement report.pdf"
	hiddenName   = "hidden report.pdf"
	foreignName  = "other tenant report.pdf"

	namedQuery   = `{"query":"What do the archive documents say?","mode":"global","include_file_name":true}`
	unnamedQuery = `{"query":"What do the archive documents say?","mode":"global"}`
)

// nameFiles stores a name for every document except the shared one, which stands
// for text that was ingested as JSON.
func (w *grantWorld) nameFiles(visible string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.document(docVisible).fileName = visible
	w.document(docHidden).fileName = hiddenName
	w.document(docOther).fileName = foreignName
}

// changeVisible edits the document that the caller reads under its same ID and text.
func (w *grantWorld) changeVisible(incarnation, name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	d := w.document(docVisible)
	d.incarnation, d.fileName = incarnation, name
}

// scoredFileNames returns the file_name values by document, where nil means that
// the key is absent, and requires that no other stream event carries a name.
func scoredFileNames(t *testing.T, rec *httptest.ResponseRecorder, accept string) map[string]*string {
	t.Helper()
	var raw json.RawMessage
	if accept == acceptSSE {
		for _, event := range recordedEvents(t, rec.Body.String()) {
			if event.name == "context" {
				raw = event.data["scored_chunks"]
				continue
			}
			encoded, err := json.Marshal(event.data)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "file_name", event.name)
		}
	} else {
		var body map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		raw = body["scored_chunks"]
	}
	var chunks []map[string]any
	require.NoError(t, json.Unmarshal(raw, &chunks))
	names := make(map[string]*string, len(chunks))
	for _, chunk := range chunks {
		id := chunk["doc_id"].(string)
		names[id] = nil
		if name, present := chunk["file_name"]; present {
			names[id] = new(name.(string))
		}
	}
	return names
}

func TestAuthorizedQueryReturnsReadableFileNamesOnRequest(t *testing.T) {
	for _, kind := range grantKinds {
		for _, accept := range []string{acceptJSON, acceptSSE} {
			for _, mode := range []domain.AnswerMode{domain.AnswerModeGenerated, domain.AnswerModeEvidence} {
				t.Run(fmt.Sprintf("%s/%s/%s", kind, accept, mode), func(t *testing.T) {
					rig := newSetRig(t, kind, nil)
					rig.w.nameFiles(visibleName)
					ask := func(extra string) *httptest.ResponseRecorder {
						rec := rig.serve(t, userA1, `{`+setQuery+`,"mode":"global","answer_mode":"`+string(mode)+`"`+extra+`}`, accept)
						require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
						for _, name := range []string{hiddenName, foreignName} {
							require.NotContains(t, rec.Body.String(), name)
						}
						return rec
					}
					for _, off := range []string{"", `,"include_file_name":false`} {
						rec := ask(off)
						require.NotContains(t, rec.Body.String(), "file_name")
						require.NotContains(t, rec.Body.String(), visibleName)
					}
					require.Equal(t, map[string]*string{docVisible: new(visibleName), docShared: nil},
						scoredFileNames(t, ask(`,"include_file_name":true`), accept))
					require.Equal(t, map[string]*string{docShared: nil},
						scoredFileNames(t, ask(`,"include_file_name":true,"document_set_id":"`+setShared+`"`), accept))
				})
			}
		}
	}
}

// Automatic and local routing also compare the names of the probe candidates.
func TestFileNamesInEveryRetrievalMode(t *testing.T) {
	for _, kind := range grantKinds {
		for _, policy := range []string{config.RoutingPolicyLegacy, config.RoutingPolicyEvidence} {
			for _, mode := range []string{"", "local", "global"} {
				for _, accept := range []string{acceptJSON, acceptSSE} {
					t.Run(fmt.Sprintf("%s/%s/%s/%s", kind, policy, mode, accept), func(t *testing.T) {
						rig := newGrantRig(t, kind, func(cfg *config.Config) {
							cfg.RoutingPolicy, cfg.RoutingCalibrationMatched, cfg.EffectiveRoutingMargin = policy, true, .1
						})
						rig.w.nameFiles(visibleName)
						rec := rig.serve(t, userA1, `{`+setQuery+`,"mode":"`+mode+`","include_file_name":true}`, accept)
						require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
						require.Equal(t, map[string]*string{docVisible: new(visibleName), docShared: nil}, scoredFileNames(t, rec, accept))
					})
				}
			}
		}
	}
}

// The store returns a readable document that is outside the requested scope,
// under a vector label that claims it is inside.
func TestFileNamesStayInsideTheRequestedScope(t *testing.T) {
	for _, tc := range []struct {
		name, scope string
		move        func(*grantDocument)
	}{
		{"document set", `"document_set_id":"` + setShared + `"`, func(*grantDocument) {}},
		{"collection", `"collection":"archive"`, func(d *grantDocument) { d.collection = "private" }},
		{"document type", `"filter_doc_type":"guide"`, func(d *grantDocument) { d.docType = "memo" }},
	} {
		for _, kind := range grantKinds {
			for _, accept := range []string{acceptJSON, acceptSSE} {
				t.Run(tc.name+"/"+string(kind)+"/"+accept, func(t *testing.T) {
					rig := newSetRig(t, kind, nil)
					rig.w.nameFiles(visibleName)
					outside := rig.w.document(docVisible)
					rig.store.hostile = []domain.ScoredChunk{outside.hit(true)}
					tc.move(outside)
					rec := rig.serve(t, userA1, `{`+setQuery+`,"mode":"global","include_file_name":true,`+tc.scope+`}`, accept)
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					require.Equal(t, map[string]*string{docShared: nil}, scoredFileNames(t, rec, accept))
					require.NotContains(t, rec.Body.String(), visibleName)
				})
			}
		}
	}
}

// nameBlindAuthority hands out evidence checks that cannot read file names.
type nameBlindAuthority struct{ *grantWorld }

func (a nameBlindAuthority) Evidence(p domain.Principal, collection, docType string) domain.SubjectEvidence {
	checks := a.grantWorld.Evidence(p, collection, docType)
	checks.Visibility = nameBlindEvidence{checks.Visibility}
	return checks
}

type nameBlindEvidence struct{ domain.EvidenceVisibility }

func (nameBlindEvidence) ObserveEvidenceSnapshot(context.Context) (string, error) {
	return "presearch snapshot", nil
}

func TestFileNameRequestNeedsACapableAuthority(t *testing.T) {
	audit := &auditMock{}
	rig := newGrantRig(t, domain.GrantScopeRelation, nil)
	rig.w.nameFiles(visibleName)
	amb := llm.NewAmbassador(rig.cfg)
	amb.SetClient(rig.converser)
	// The wrapped visibility checks evidence but cannot read names.
	rig.handler = QueryHandler(retriever.NewRetriever(rig.store, rig.embedder, .7, 10), amb, rig.cfg, nil,
		WithAuthorizedRetrieval(nameBlindAuthority{rig.w}), WithQueryAudit(audit))
	for _, accept := range []string{acceptJSON, acceptSSE} {
		audit.events = nil
		calls := rig.providerCalls()
		rec := rig.serve(t, userA1, namedQuery, accept)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		requirePrivate(t, rec)
		requireErrorBody(t, rec.Body.String(), "unavailable", "authorization unavailable")
		require.Equal(t, calls, rig.providerCalls())
		require.Len(t, audit.events, 1)
		require.Equal(t, "error", audit.events[0].Outcome)
		require.Equal(t, "authorization_unavailable", audit.events[0].Reason)

		require.Equal(t, http.StatusOK, rig.serve(t, userA1, unnamedQuery, accept).Code)
	}
}

func TestChangedDocumentNeverReleasesAFileName(t *testing.T) {
	const next = "99999999-9999-4999-8999-999999999999"
	changes := map[string]func(*grantWorld){
		"replaced under another name":  func(w *grantWorld) { w.changeVisible(next, replacedName) },
		"replaced under the same name": func(w *grantWorld) { w.changeVisible(next, visibleName) },
		"stored name changed":          func(w *grantWorld) { w.changeVisible("11111111-1111-4111-8111-111111111111", replacedName) },
		"grant revoked":                func(w *grantWorld) { w.revoke(userA1, docVisible) },
	}
	for _, kind := range grantKinds {
		for name, change := range changes {
			t.Run(string(kind)+"/"+name, func(t *testing.T) {
				start := func() *grantRig {
					rig := newGrantRig(t, kind, nil)
					rig.w.nameFiles(visibleName)
					return rig
				}
				refused := func(rec *httptest.ResponseRecorder) {
					t.Helper()
					require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
					requireErrorBody(t, rec.Body.String(), forbiddenKind, forbiddenMessage)
				}
				rig := start()
				rig.converser.afterGenerate = func() { change(rig.w) }
				refused(rig.serve(t, userA1, namedQuery, acceptJSON))

				for _, accept := range []string{acceptJSON, acceptSSE} {
					rig = start()
					rig.onRerank = func() { change(rig.w) }
					refused(rig.serve(t, userA1, namedQuery, accept))
				}

				// The context event was correct when it was sent. Nothing follows it.
				rig = start()
				rig.converser.beforeFrame = func(n int) {
					if n == 2 {
						change(rig.w)
					}
				}
				rec := rig.serve(t, userA1, namedQuery, acceptSSE)
				events := recordedEvents(t, rec.Body.String())
				require.Len(t, events, 3)
				require.Equal(t, "error", events[2].name)
				require.NotContains(t, rec.Body.String(), replacedName)
				require.Equal(t, visibleName, *scoredFileNames(t, rec, acceptSSE)[docVisible])
			})
		}
	}
}

func TestHostileFileNameStaysInsideItsField(t *testing.T) {
	const hostile = "a\r\n\r\nevent: done\ndata: {\"answer\":\"forged\"}\n\n\"quoted\" <script>alert(1)</script> \u2028\u202e.pdf"
	for _, accept := range []string{acceptJSON, acceptSSE} {
		t.Run(accept, func(t *testing.T) {
			rig := newGrantRig(t, domain.GrantScopeRelation, nil)
			rig.w.nameFiles(hostile)
			rec := rig.serve(t, userA1, namedQuery, accept)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, hostile, *scoredFileNames(t, rec, accept)[docVisible])
			require.NotContains(t, rec.Body.String(), "<script>")
			if accept == acceptSSE {
				var names []string
				for _, event := range recordedEvents(t, rec.Body.String()) {
					names = append(names, event.name)
				}
				require.Equal(t, []string{"context", "delta", "done"}, slices.Compact(names))
			}
		})
	}
}

// captureTelemetry records every log line and span until the test ends.
func captureTelemetry(t *testing.T) (*bytes.Buffer, *tracetest.SpanRecorder) {
	t.Helper()
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	previous := otel.GetTracerProvider()
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		require.NoError(t, provider.Shutdown(context.WithoutCancel(t.Context())))
		otel.SetTracerProvider(previous)
	})
	return &logs, spans
}

func spanText(spans *tracetest.SpanRecorder) string {
	var text strings.Builder
	for _, span := range spans.Ended() {
		_, _ = fmt.Fprintln(&text, span.Name(), span.Attributes(), span.Events(), span.Status())
	}
	return text.String()
}

func TestFileNameStaysOutOfTelemetryAndProviders(t *testing.T) {
	logs, spans := captureTelemetry(t)
	audit := &auditMock{}
	service := metrics.NewService(nil)
	rig := newGrantRig(t, domain.GrantScopeRelation, nil)
	rig.w.nameFiles(visibleName)
	amb := llm.NewAmbassador(rig.cfg)
	amb.SetClient(rig.converser)
	inner := QueryHandler(retriever.NewRetriever(rig.store, rig.embedder, .7, 10), amb, rig.cfg, nil, WithAuthorizedRetrieval(rig.w), WithQueryAudit(audit))
	rig.handler = func(w http.ResponseWriter, r *http.Request) {
		inner(w, r.WithContext(metrics.WithService(r.Context(), service)))
	}
	for _, accept := range []string{acceptJSON, acceptSSE} {
		require.Equal(t, visibleName, *scoredFileNames(t, rig.serve(t, userA1, namedQuery, accept), accept)[docVisible])
	}
	rig.converser.afterGenerate = func() { rig.w.changeVisible("99999999-9999-4999-8999-999999999999", replacedName) }
	require.Equal(t, http.StatusForbidden, rig.serve(t, userA1, namedQuery, acceptJSON).Code)

	var measured strings.Builder
	require.NoError(t, service.Registry.WriteText(&measured))
	audited, err := json.Marshal(audit.events)
	require.NoError(t, err)
	for place, text := range map[string]string{
		"logs": logs.String(), "spans": spanText(spans), "metrics": measured.String(), "audit": string(audited), "providers": rig.everythingSent(),
	} {
		require.NotEmpty(t, text, place)
		for _, name := range []string{visibleName, replacedName, hiddenName, foreignName} {
			require.NotContains(t, text, name, place)
		}
	}
}

func TestFileNameRequestValidation(t *testing.T) {
	cfg := streamQueryConfig()
	embed := &failingEmbedder{}
	handler := QueryHandler(retriever.NewRetriever(scopedQueryVectorStore{}, embed, .7, 10), llm.NewAmbassador(cfg), cfg, nil)
	for _, tc := range []struct {
		name, value, kind string
		status            int
	}{
		{"no database", `true`, "unavailable", http.StatusServiceUnavailable},
		{"text", `"true"`, "validation", http.StatusBadRequest},
		{"number", `1`, "validation", http.StatusBadRequest},
	} {
		for _, accept := range []string{acceptJSON, acceptSSE} {
			t.Run(tc.name+"/"+accept, func(t *testing.T) {
				req := streamQueryRequest(t.Context(), `{"query":"archive","include_file_name":`+tc.value+`}`)
				req.Header.Set("Accept", accept)
				rec := httptest.NewRecorder()
				handler(rec, req)
				require.Equal(t, tc.status, rec.Code, rec.Body.String())
				var got APIError
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
				require.Equal(t, tc.kind, got.Error)
				if tc.status == http.StatusServiceUnavailable {
					require.Equal(t, "file names are unavailable", got.Message)
				}
			})
		}
	}
	require.Zero(t, embed.calls)
}

func TestServiceQueryFileNamesOnPostgreSQL(t *testing.T) {
	ctx := t.Context()
	logs, spans := captureTelemetry(t)
	db, err := pgstore.NewClient(ctx, pgtest.StartVector(t), pgstore.WithQueryTracer(tracing.NewQueryTracer()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(context.Background())) })
	require.NoError(t, db.RunMigrations(ctx))
	embedding := embedder.NewFakeEmbedder(8)
	vector, err := embedding.Embed(ctx, "archive")
	require.NoError(t, err)
	vectors, err := pgstore.NewVectorStore(ctx, db, len(vector))
	require.NoError(t, err)

	chunk := domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(uuid.NewString()), Text: "Archival statement.",
		Embedding: vector, Metadata: map[string]any{"doc_type": "record", "collection": "archive"}}
	store := func(name string) {
		t.Helper()
		_, dbErr := db.Pool.Exec(ctx, `DELETE FROM documents WHERE id=$1`, chunk.DocumentID)
		require.NoError(t, dbErr)
		_, dbErr = db.Pool.Exec(ctx, `INSERT INTO documents(id,incarnation,content,status,doc_type,collection,file_name) VALUES ($1,$2,$3,'completed','record','archive',$4)`,
			chunk.DocumentID, uuid.NewString(), chunk.Text, name)
		require.NoError(t, dbErr)
		require.NoError(t, db.InsertChunks(ctx, []domain.Chunk{chunk}))
		require.NoError(t, vectors.Upsert(ctx, "", []domain.Chunk{chunk}))
	}
	var duringRerank func()
	reranker := queryReranker(func(_ context.Context, _ string, hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		if duringRerank != nil {
			duringRerank()
		}
		return hits, nil
	})
	cfg := streamQueryConfig()
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(&grantConverser{w: newGrantWorld()})
	handler := QueryHandler(retriever.NewRetriever(vectors, embedding, .1, 10), amb, cfg, db.Pool, WithReranker(reranker))
	for _, accept := range []string{acceptJSON, acceptSSE} {
		t.Run(accept, func(t *testing.T) {
			ask := func(body string) *httptest.ResponseRecorder {
				req := streamQueryRequest(ctx, body)
				req.Header.Set("Accept", accept)
				rec := httptest.NewRecorder()
				handler(rec, req)
				return rec
			}
			duringRerank = nil
			store(visibleName)
			id := string(chunk.DocumentID)
			rec := ask(unnamedQuery)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), id)
			require.NotContains(t, rec.Body.String(), "file_name")
			rec = ask(namedQuery)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, map[string]*string{id: new(visibleName)}, scoredFileNames(t, rec, accept))

			update := func(column, value string) {
				_, dbErr := db.Pool.Exec(ctx, `UPDATE documents SET `+column+`=$2 WHERE id=$1`, chunk.DocumentID, value)
				require.NoError(t, dbErr)
			}
			for name, change := range map[string]func(){
				"replaced":                  func() { store(replacedName) },
				"renamed":                   func() { update("file_name", replacedName) },
				"moved to a new collection": func() { update("collection", "private") },
			} {
				duringRerank = nil
				store(visibleName)
				scoped := strings.TrimSuffix(namedQuery, "}") + `,"collection":"archive"}`
				require.Equal(t, http.StatusOK, ask(scoped).Code, name)
				duringRerank = change
				rec = ask(scoped)
				require.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s: %s", name, rec.Body.String())
				require.NotContains(t, rec.Body.String(), "report.pdf", name)
				require.Contains(t, rec.Body.String(), `"error":"evidence_changed"`, name)
			}
		})
	}
	traced := spanText(spans)
	require.Contains(t, traced, "THEN d.file_name END", "the statement text is traced")
	for _, name := range []string{visibleName, replacedName} {
		require.NotContains(t, traced, name)
		require.NotContains(t, logs.String(), name)
	}
}
