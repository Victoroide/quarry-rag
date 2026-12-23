package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/google/uuid"
	sdk "github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
)

const (
	privateKey   = "private key"
	privateValue = "private value"
	otherValue   = "replaced value"

	filteredQuestion   = "What do the archive documents say?"
	metadataFilterBody = `"filter_metadata":[{"key":"` + privateKey + `","op":"eq","value":"` + privateValue + `"}]`
)

// countedEmbedder counts the calls that a query makes for its text.
type countedEmbedder struct {
	domain.EmbeddingProvider
	calls  int
	before func()
}

func (e *countedEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	e.calls++
	if e.before != nil {
		e.before()
	}
	return e.EmbeddingProvider.Embed(ctx, text)
}

// metadataRig serves queries over three documents: two that hold the private
// value, of which the farther one is in another collection, and one that does
// not. That one is nearest to the question. The store is wrapped for tracing, as
// the server does.
type metadataRig struct {
	db        *pgstore.Client
	embedder  *countedEmbedder
	vectors   domain.VectorStore
	pinecone  *recordedIndex // nil for the other stores
	converser *grantConverser
	onRerank  func()
	metrics   *metrics.Service

	matching, archived, other string
}

// recordedIndex is an in-memory Pinecone index that keeps the document IDs of
// each search, which are nil for a search without a list.
type recordedIndex struct {
	*pinecone.MemoryIndex
	searches [][]string
}

func (i *recordedIndex) QueryByVectorValues(ctx context.Context, req *sdk.QueryByVectorValuesRequest) (*sdk.QueryVectorsResponse, error) {
	var ids []string
	for _, id := range req.MetadataFilter.GetFields()["doc_id"].GetStructValue().GetFields()["$in"].GetListValue().GetValues() {
		ids = append(ids, id.GetStringValue())
	}
	i.searches = append(i.searches, ids)
	return i.MemoryIndex.QueryByVectorValues(ctx, req)
}

const (
	inPostgreSQL = "postgresql"
	inPinecone   = "pinecone"
	inMemory     = "memory"
)

func newMetadataRig(t *testing.T, system string) *metadataRig {
	t.Helper()
	ctx := t.Context()
	db, err := pgstore.NewClient(ctx, pgtest.StartVector(t), pgstore.WithQueryTracer(tracing.NewQueryTracer()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(context.Background())) })
	require.NoError(t, db.RunMigrations(ctx))
	rig := &metadataRig{db: db, embedder: &countedEmbedder{EmbeddingProvider: embedder.NewFakeEmbedder(8)}, metrics: metrics.NewService(nil)}
	vector, err := rig.embedder.EmbeddingProvider.Embed(ctx, filteredQuestion)
	require.NoError(t, err)
	var store domain.VectorStore
	switch system {
	case inPostgreSQL:
		store, err = pgstore.NewVectorStore(ctx, db, len(vector))
		require.NoError(t, err)
	case inPinecone:
		rig.pinecone = &recordedIndex{MemoryIndex: pinecone.NewMemoryIndex(len(vector))}
		store = pinecone.NewDriver(pinecone.NewClientForIndex(rig.pinecone, &config.Config{
			EmbeddingDimensions: len(vector), PineconeMaxAttempts: 1, PineconeTimeout: time.Minute, PineconeUpsertBatchSize: 100,
		}, "index"))
	case inMemory:
		store = memory.NewFakeVectorStore()
	}
	rig.vectors = tracing.WrapVectorStore(store, system)
	require.NotSame(t, store, rig.vectors)
	add := func(collection, value string, distance float32) string {
		embedding := slices.Clone(vector)
		embedding[0] += distance
		id, incarnation := uuid.NewString(), uuid.NewString()
		_, dbErr := db.Pool.Exec(ctx, `INSERT INTO documents(id,incarnation,content,status,doc_type,collection,metadata)
 VALUES ($1,$2,'Archival statement.','completed','record',$3,jsonb_build_object($4::text,$5::text))`, id, incarnation, collection, privateKey, value)
		require.NoError(t, dbErr)
		chunk := domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(id), Text: "Archival statement.",
			Embedding: embedding, VectorIncarnation: incarnation, Metadata: map[string]any{"doc_type": "record", "collection": collection}}
		require.NoError(t, db.InsertChunks(ctx, []domain.Chunk{chunk}))
		require.NoError(t, rig.vectors.Upsert(ctx, "", []domain.Chunk{chunk}))
		return id
	}
	rig.matching, rig.archived, rig.other = add("team", privateValue, .05), add("archive", privateValue, .1), add("team", otherValue, 0)
	return rig
}

func (rig *metadataRig) setValue(t *testing.T, id, value string) {
	t.Helper()
	_, err := rig.db.Pool.Exec(t.Context(), `UPDATE documents SET metadata=jsonb_build_object($2::text,$3::text) WHERE id=$1`, id, privateKey, value)
	require.NoError(t, err)
}

func (rig *metadataRig) ask(t *testing.T, cfg *config.Config, accept, fields string) *httptest.ResponseRecorder {
	t.Helper()
	rig.converser = &grantConverser{w: newGrantWorld()}
	return rig.askAgain(t, cfg, accept, fields)
}

func (rig *metadataRig) askAgain(t *testing.T, cfg *config.Config, accept, fields string) *httptest.ResponseRecorder {
	t.Helper()
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(rig.converser)
	reranker := queryReranker(func(_ context.Context, _ string, hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		if rig.onRerank != nil {
			rig.onRerank()
		}
		return hits, nil
	})
	handler := QueryHandler(retriever.NewRetriever(rig.vectors, rig.embedder, .1, 10), amb, cfg, rig.db.Pool, WithReranker(reranker))
	ctx, query := metrics.StartQuery(metrics.WithService(t.Context(), rig.metrics))
	req := streamQueryRequest(ctx, `{"query":"`+filteredQuestion+`",`+fields+`}`)
	req.Header.Set("Accept", accept)
	rec := httptest.NewRecorder()
	handler(rec, req)
	rig.metrics.CountQuery(query, rec.Code)
	return rec
}

// filteredAnswer returns the documents of an answer, in order, its reason to
// finish and its filter_matched, which only the context event of a stream has.
func filteredAnswer(t *testing.T, rec *httptest.ResponseRecorder, accept string) (documents []string, reason string, matched *bool) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		FinishReason  string                `json:"finish_reason"`
		FilterMatched *bool                 `json:"filter_matched"`
		ScoredChunks  []ScoredChunkResponse `json:"scored_chunks"`
	}
	if accept == acceptSSE {
		for _, event := range recordedEvents(t, rec.Body.String()) {
			_, present := event.data["filter_matched"]
			require.False(t, present && event.name != "context", event.name)
			encoded, err := json.Marshal(event.data)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(encoded, &body))
		}
	} else {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	}
	for _, chunk := range body.ScoredChunks {
		documents = append(documents, chunk.DocID)
	}
	slices.Sort(documents)
	return documents, body.FinishReason, body.FilterMatched
}

func TestQueryFiltersDocumentsByMetadata(t *testing.T) {
	for _, system := range []string{inPostgreSQL, inPinecone, inMemory} {
		t.Run(system, func(t *testing.T) { testMetadataFilter(t, system) })
	}
}

func testMetadataFilter(t *testing.T, system string) {
	logs, spans := captureTelemetry(t)
	rig := newMetadataRig(t, system)
	both := []string{rig.matching, rig.archived}
	slices.Sort(both)
	all := []string{rig.matching, rig.archived, rig.other}
	slices.Sort(all)

	for _, accept := range []string{acceptJSON, acceptSSE} {
		for _, policy := range []string{config.RoutingPolicyLegacy, config.RoutingPolicyEvidence} {
			for _, mode := range []string{"auto", "local", "global"} {
				for _, answer := range []domain.AnswerMode{domain.AnswerModeGenerated, domain.AnswerModeEvidence} {
					t.Run(fmt.Sprintf("%s/%s/%s/%s", accept, policy, mode, answer), func(t *testing.T) {
						cfg := streamQueryConfig()
						cfg.RoutingPolicy, cfg.RoutingCalibrationMatched, cfg.EffectiveRoutingMargin = policy, true, .1
						fields := fmt.Sprintf(`"mode":%q,"answer_mode":%q`, mode, answer)
						for _, tc := range []struct {
							name, fields string
							want         []string
						}{
							{"conditions", metadataFilterBody, both},
							{"collection", metadataFilterBody + `,"collection":"team"`, []string{rig.matching}},
							{"one hit, although another document is nearer", metadataFilterBody + `,"collection":"team","max_chunks":1`, []string{rig.matching}},
							{"list", metadataFilterBody + `,"allowed_document_ids":["` + rig.archived + `","` + rig.other + `"]`, []string{rig.archived}},
						} {
							documents, reason, matched := filteredAnswer(t, rig.ask(t, cfg, accept, fields+","+tc.fields), accept)
							require.Equal(t, tc.want, documents, tc.name)
							require.NotEqual(t, "no_evidence", reason, tc.name)
							require.Equal(t, new(true), matched, tc.name)
						}

						rec := rig.ask(t, cfg, accept, fields)
						documents, reason, matched := filteredAnswer(t, rec, accept)
						require.NotEqual(t, "no_evidence", reason)
						require.Equal(t, all, documents)
						require.Nil(t, matched)
						require.NotContains(t, rec.Body.String(), "filter_matched")

						if rig.pinecone != nil {
							rig.pinecone.searches = nil
						}
						rig.embedder.calls = 0
						for name, nothing := range map[string]string{
							"unknown key":                 `"filter_metadata":[{"key":"another key","op":"eq","value":"` + privateValue + `"}]`,
							"a match outside the list":    metadataFilterBody + `,"allowed_document_ids":["` + rig.other + `"]`,
							"an empty list":               metadataFilterBody + `,"allowed_document_ids":[]`,
							"another collection":          metadataFilterBody + `,"collection":"other"`,
							"another type of document":    metadataFilterBody + `,"filter_doc_type":"memo"`,
							"conditions that never agree": `"filter_metadata":[{"key":"` + privateKey + `","op":"eq","value":"` + privateValue + `"},{"key":"` + privateKey + `","op":"eq","value":1}]`,
						} {
							documents, reason, matched = filteredAnswer(t, rig.ask(t, cfg, accept, fields+","+nothing), accept)
							require.Empty(t, documents, name)
							require.Equal(t, "no_evidence", reason, name)
							require.Equal(t, new(false), matched, name)
							require.Empty(t, rig.converser.prompts, name)
						}
						require.Zero(t, rig.embedder.calls, "nothing is embedded when nothing matches")
						if rig.pinecone != nil {
							require.Empty(t, rig.pinecone.searches)
						}
					})
				}
			}
		}
	}

	t.Run("the filter does not replace a required list", func(t *testing.T) {
		cfg := streamQueryConfig()
		cfg.RequireDocumentAllowlist = true
		rec := rig.ask(t, cfg, acceptJSON, metadataFilterBody)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		requireErrorBody(t, rec.Body.String(), "validation", "allowed_document_ids is required")
	})

	t.Run("changed metadata is never released", func(t *testing.T) {
		const fields = metadataFilterBody + `,"mode":"global","collection":"team"`
		change := func() { rig.setValue(t, rig.matching, otherValue) }
		for _, accept := range []string{acceptJSON, acceptSSE} {
			rig.setValue(t, rig.matching, privateValue)
			rig.onRerank = change
			rec := rig.ask(t, streamQueryConfig(), accept, fields)
			rig.onRerank = nil
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			requireErrorBody(t, rec.Body.String(), "evidence_changed", "documents changed during the query")
		}
		rig.setValue(t, rig.matching, privateValue)
		rig.converser = &grantConverser{w: newGrantWorld(), afterGenerate: change}
		rec := rig.askAgain(t, streamQueryConfig(), acceptJSON, fields)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		requireErrorBody(t, rec.Body.String(), "evidence_changed", "documents changed during the query")

		rig.setValue(t, rig.matching, privateValue)
		rig.converser = &grantConverser{w: newGrantWorld(), beforeFrame: func(n int) {
			if n == 2 {
				change()
			}
		}}
		events := recordedEvents(t, rig.askAgain(t, streamQueryConfig(), acceptSSE, fields).Body.String())
		require.Equal(t, "error", events[len(events)-1].name, "the context event was correct when it was sent, and no answer follows")
		rig.setValue(t, rig.matching, privateValue)
	})

	t.Run("an unavailable database", func(t *testing.T) {
		_, err := rig.db.Pool.Exec(t.Context(), `ALTER TABLE documents RENAME TO unavailable_documents`)
		require.NoError(t, err)
		rig.embedder.calls = 0
		rec := rig.ask(t, streamQueryConfig(), acceptJSON, metadataFilterBody)
		require.Equal(t, http.StatusInternalServerError, rec.Code)
		require.NotContains(t, rec.Body.String(), "private")
		require.Zero(t, rig.embedder.calls)
	})

	var measured strings.Builder
	require.NoError(t, rig.metrics.Registry.WriteText(&measured))
	traced := spanText(spans)
	require.Contains(t, traced, "d.metadata @? $", "the statement text is traced")
	for place, text := range map[string]string{"logs": logs.String(), "spans": traced, "metrics": measured.String()} {
		require.NotEmpty(t, text, place)
		require.NotContains(t, text, privateKey, place)
		require.NotContains(t, text, privateValue, place)
	}
}

func TestMetadataFilterWithGrants(t *testing.T) {
	for _, kind := range grantKinds {
		for _, accept := range []string{acceptJSON, acceptSSE} {
			t.Run(string(kind)+"/"+accept, func(t *testing.T) {
				audit := &auditMock{}
				rig := newGrantRig(t, kind, nil)
				amb := llm.NewAmbassador(rig.cfg)
				amb.SetClient(rig.converser)
				rig.handler = QueryHandler(retriever.NewRetriever(rig.store, rig.embedder, .7, 10), amb, rig.cfg, nil, WithAuthorizedRetrieval(rig.w), WithQueryAudit(audit))
				calls := rig.providerCalls()
				rec := rig.serve(t, userA1, `{`+setQuery+`,`+metadataFilterBody+`}`, accept)
				require.Equal(t, http.StatusBadRequest, rec.Code)
				requirePrivate(t, rec)
				requireErrorBody(t, rec.Body.String(), "validation", "filter_metadata is unavailable with AUTHZ_MODE=grants")
				require.Equal(t, calls, rig.providerCalls())
				require.Len(t, audit.events, 1)
				require.Equal(t, "deny", audit.events[0].Outcome)
				require.Equal(t, "metadata_unsupported", audit.events[0].Reason)
				audited, err := json.Marshal(audit.events)
				require.NoError(t, err)
				require.NotContains(t, string(audited), "private")
			})
		}
	}
}

func TestMetadataFilterNeedsACapableStore(t *testing.T) {
	cfg := streamQueryConfig()
	embed := &failingEmbedder{}
	for name, pool := range map[string]*pgstore.Pool{"no database": nil, "another vector store": new(pgstore.Pool)} {
		t.Run(name, func(t *testing.T) {
			handler := QueryHandler(retriever.NewRetriever(scopedQueryVectorStore{}, embed, .7, 10), llm.NewAmbassador(cfg), cfg, pool)
			for _, accept := range []string{acceptJSON, acceptSSE} {
				req := streamQueryRequest(t.Context(), `{"query":"archive",`+metadataFilterBody+`}`)
				req.Header.Set("Accept", accept)
				rec := httptest.NewRecorder()
				handler(rec, req)
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
				requireErrorBody(t, rec.Body.String(), "unavailable", "metadata filters are unavailable")
			}
		})
	}
	require.Zero(t, embed.calls)
}
