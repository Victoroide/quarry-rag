package integration

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/api/handler"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	"github.com/stretchr/testify/require"
)

func TestExplicitLocalSkipsAnExcludedDocumentOverHTTP(t *testing.T) {
	c := durableDatabase(t)
	vectors := memory.NewFakeVectorStore()
	emb := embedder.NewFakeEmbedder(256)
	w := durableWorker(c, vectors, emb)
	t.Cleanup(w.Shutdown)
	cfg := &config.Config{FakeMode: true, BedrockFallbackModel: "offline", MaxUploadBytes: 1 << 20, MaxChunksPerQuery: 10, WorkerQueueSize: 10, ExtractConcurrency: 1}
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(llm.NewFakeConverser())
	server := httptest.NewServer(api.NewRouter(&api.RouterDeps{VectorStore: vectors, ChunkStore: c, Retriever: retriever.NewRetriever(vectors, emb, .7, 10), Ambassador: amb, Config: cfg, Worker: w, PineconeDriver: vectors, PGPool: c.Pool}))
	t.Cleanup(server.Close)
	post := func(path, accept string, body any) (status int, response string) {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, strings.NewReader(string(encoded)))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", accept)
		resp, err := server.Client().Do(req)
		require.NoError(t, err)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode, string(data)
	}
	w.Start(t.Context())
	ids := map[string]string{}
	for _, doc := range []struct{ title, collection string }{
		{"Heron Station Manual", "stations"}, {"Pump Field Guide", "stations"}, {"Heron Island Notes", "notes"},
	} {
		status, body := post("/ingest", "application/json", map[string]string{"content": doc.title + "\n\nThe oil is changed every week.", "collection": doc.collection})
		require.Equal(t, http.StatusAccepted, status, body)
		var result handler.IngestResponse
		require.NoError(t, json.Unmarshal([]byte(body), &result))
		durableStatus(t, c, result.DocumentID, "completed")
		ids[doc.title] = result.DocumentID
	}
	heron, pump, notes := ids["Heron Station Manual"], ids["Pump Field Guide"], ids["Heron Island Notes"]
	for _, question := range []string{"How often is the oil changed, not in Heron?", "¿Con qué frecuencia se cambia el aceite, no el de Heron?"} {
		for _, tt := range []struct {
			mode, collection string
			allowed          []string
			present, absent  []string
		}{
			{"global", "stations", nil, []string{heron, pump}, nil},
			{"local", "stations", nil, []string{pump}, []string{heron}},
			{"local", "", nil, []string{pump}, []string{heron, notes}},
			{"local", "notes", nil, nil, []string{notes}},
			{"local", "", []string{heron, notes}, nil, []string{heron, notes}},
			{"local", "", []string{heron}, []string{heron}, []string{pump}},
		} {
			for _, accept := range []string{"application/json", "text/event-stream"} {
				request := map[string]any{"query": question, "mode": tt.mode, "collection": tt.collection}
				if tt.allowed != nil {
					request["allowed_document_ids"] = tt.allowed
				}
				status, body := post("/query", accept, request)
				require.Equal(t, http.StatusOK, status, body)
				require.Contains(t, body, `"mode":"`+strings.ToUpper(tt.mode)+`"`)
				require.NotContains(t, body, "event: error")
				for _, id := range tt.present {
					require.Contains(t, body, id, "%s %+v", question, tt)
				}
				for _, id := range tt.absent {
					require.NotContains(t, body, id, "%s %+v", question, tt)
				}
				if tt.present == nil {
					require.Contains(t, body, `"chunks_used":0`)
				}
			}
		}
	}
}
