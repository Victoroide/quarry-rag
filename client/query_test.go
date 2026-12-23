package client_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryDecodesOptionalRerankScore(t *testing.T) {
	for _, field := range []string{"", `,"rerank_score":0`, `,"rerank_score":0.75`} {
		c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, err := w.Write([]byte(`{"scored_chunks":[{"score":0.9` + field + `}]}`))
			require.NoError(t, err)
		})
		got, err := c.Query(t.Context(), client.QueryRequest{Query: "archive"})
		require.NoError(t, err)
		require.Equal(t, .9, got.ScoredChunks[0].Score)
		if field == "" {
			require.Nil(t, got.ScoredChunks[0].RerankScore)
		} else {
			require.NotNil(t, got.ScoredChunks[0].RerankScore)
			if field == `,"rerank_score":0` {
				require.Zero(t, *got.ScoredChunks[0].RerankScore)
			} else {
				require.Equal(t, .75, *got.ScoredChunks[0].RerankScore)
			}
		}
	}
}

func TestQuery(t *testing.T) {
	want := client.QueryRequest{Query: "synthetic question", Mode: "local", FilterDocType: "guide", MaxChunks: 4, AllowedDocumentIDs: []string{"00000000-0000-4000-8000-000000000001"}}
	response := client.QueryResponse{Answer: "synthetic answer", Mode: "LOCAL", ChunksUsed: 1, ContextChunks: 1, FinishReason: "stop", ContextTokens: 20, StageTimings: map[string]int64{"synthesis": 1}, TokenUsage: client.TokenUsage{InputTokens: 10, OutputTokens: 3, TotalTokens: 13}, ScoredChunks: []client.ScoredChunkResponse{{DocID: "00000000-0000-4000-8000-000000000001", DocType: "guide", ChunkIndex: 2, Score: 0.9, Text: "synthetic evidence", Kind: "body", Quality: "high"}}}
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/query", r.URL.Path)
		var got client.QueryRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		assert.Equal(t, want, got)
		writeJSON(t, w, response)
	})
	got, err := c.Query(t.Context(), want)
	require.NoError(t, err)
	assert.Equal(t, &response, got)
}

func TestQueryPreservesEmptyAllowlist(t *testing.T) {
	for _, ids := range [][]string{nil, {}} {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]json.RawMessage
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			if ids == nil {
				assert.NotContains(t, body, "allowed_document_ids")
			} else {
				assert.JSONEq(t, `[]`, string(body["allowed_document_ids"]))
			}
			writeJSON(t, w, client.QueryResponse{})
		})
		_, err := c.Query(t.Context(), client.QueryRequest{Query: "synthetic question", AllowedDocumentIDs: ids})
		require.NoError(t, err)
	}
}

func TestQueryAcceptLanguage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opts   []client.RequestOption
		header string
	}{
		{"default", nil, ""},
		{"regional", []client.RequestOption{client.WithAcceptLanguage("es-MX")}, "es-MX"},
		{"weighted", []client.RequestOption{client.WithAcceptLanguage("en;q=0.2, fr-CA;q=0.9")}, "en;q=0.2, fr-CA;q=0.9"},
		{"last option", []client.RequestOption{client.WithAcceptLanguage("es"), client.WithAcceptLanguage("pt-BR")}, "pt-BR"},
		{"empty", []client.RequestOption{client.WithAcceptLanguage("")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.header, r.Header.Get("Accept-Language"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				writeJSON(t, w, client.QueryResponse{})
			})
			_, err := c.Query(t.Context(), client.QueryRequest{Query: "synthetic question"}, tc.opts...)
			require.NoError(t, err)
		})
	}
}

func TestQueryAcceptLanguageIsPerRequest(t *testing.T) {
	wantHeader := "es"
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, wantHeader, r.Header.Get("Accept-Language"))
		writeJSON(t, w, client.QueryResponse{})
	})
	_, err := c.Query(t.Context(), client.QueryRequest{Query: "synthetic question"}, client.WithAcceptLanguage("es"))
	require.NoError(t, err)
	wantHeader = ""
	_, err = c.Query(t.Context(), client.QueryRequest{Query: "synthetic question"})
	require.NoError(t, err)
}

func TestQueryRejectsNilRequestOption(t *testing.T) {
	c := newClient(t, func(http.ResponseWriter, *http.Request) {
		t.Error("invalid request option reached the server")
	})
	got, err := c.Query(t.Context(), client.QueryRequest{Query: "synthetic question"}, nil)
	require.EqualError(t, err, "request option is required")
	require.Nil(t, got)
}

func TestQueryCitationContract(t *testing.T) {
	for _, citations := range []string{`[]`, `[{"excerpt":1,"doc_id":"source","chunk_index":4,"offset":8,"verified":false,"overlap":0.25}]`, `[{"excerpt":1,"doc_id":"source","chunk_index":4,"offset":8,"verified":true,"overlap":0.8,"unmatched_numbers":["9.7","1,250"]}]`} {
		t.Run(citations, func(t *testing.T) {
			c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, "true", string(body["include_citations"]))
				_, err := w.Write([]byte(`{"answer":"Archive [1]","scored_chunks":[{"doc_id":"source","chunk_index":4,"excerpt":1,"truncated":true}],"citations":` + citations + `}`))
				assert.NoError(t, err)
			})
			var req client.QueryRequest
			require.NoError(t, json.Unmarshal([]byte(`{"query":"archive","include_citations":true}`), &req))
			got, err := c.Query(t.Context(), req)
			require.NoError(t, err)
			encoded, err := json.Marshal(got)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(encoded, &fields))
			require.JSONEq(t, citations, string(fields["citations"]))
			var chunks []map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(fields["scored_chunks"], &chunks))
			require.Equal(t, "1", string(chunks[0]["excerpt"]))
			require.Equal(t, "true", string(chunks[0]["truncated"]))
		})
	}
}

func TestQueryPreserveCodeEncoding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request client.QueryRequest
		want    string // empty when the field must be omitted
	}{
		{"enabled", client.QueryRequest{Query: "archive", IncludeCitations: true, PreserveCode: true}, "true"},
		{"disabled", client.QueryRequest{Query: "archive", IncludeCitations: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				if tc.want == "" {
					assert.NotContains(t, body, "preserve_code")
				} else {
					assert.Equal(t, tc.want, string(body["preserve_code"]))
				}
				writeJSON(t, w, client.QueryResponse{})
			})
			_, err := c.Query(t.Context(), tc.request)
			require.NoError(t, err)
		})
	}
	var decoded client.QueryRequest
	require.NoError(t, json.Unmarshal([]byte(`{"query":"archive","include_citations":true,"preserve_code":true}`), &decoded))
	require.True(t, decoded.PreserveCode)
}

func TestQueryCollectionEncoding(t *testing.T) {
	encoded, err := json.Marshal(client.QueryRequest{Query: "archive", Collection: "café"})
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(encoded, &body))
	require.Equal(t, "café", body["collection"])
}

func TestQueryDecodesStrictBudgetFields(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte(`{"answer":"Ok","mode":"LOCAL","chunks_used":1,"context_chunks":1,"context_tokens":50,"count_method":"openai_o200k_chat","model_input_tokens":72,"token_usage":{"input_tokens":72,"output_tokens":4,"total_tokens":76},"scored_chunks":[]}`))
		require.NoError(t, err)
	})
	got, err := c.Query(t.Context(), client.QueryRequest{Query: "archive"})
	require.NoError(t, err)
	require.Equal(t, "openai_o200k_chat", got.CountMethod)
	require.Equal(t, 72, got.ModelInputTokens)
	require.Equal(t, 50, got.ContextTokens)

	raw, err := json.Marshal(client.QueryResponse{Answer: "Ok", Mode: "LOCAL", ScoredChunks: []client.ScoredChunkResponse{}})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "count_method")
	require.NotContains(t, string(raw), "model_input_tokens")
}

func TestQuerySendsTheDocumentSetReferenceOnlyWhenSet(t *testing.T) {
	const set = "20000000-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		name, set string
		want      bool
	}{{"with a reference", set, true}, {"without a reference", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				if tc.want {
					assert.JSONEq(t, `"`+set+`"`, string(body["document_set_id"]))
				} else {
					assert.NotContains(t, body, "document_set_id")
				}
				for _, owned := range []string{"owner", "tenant", "revision", "batches"} {
					assert.NotContains(t, body, owned, "the caller cannot supply server-owned state")
				}
				writeJSON(t, w, client.QueryResponse{})
			})
			_, err := c.Query(t.Context(), client.QueryRequest{Query: "archive", DocumentSetID: tc.set, AllowedDocumentIDs: []string{}})
			require.NoError(t, err)
		})
	}
}

func TestQueryReportsAnUnusableReferenceAsAnAPIError(t *testing.T) {
	for _, set := range []string{"20000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-0000000000ff"} {
		c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, err := w.Write([]byte(`{"error":"not_found","message":"document set not found"}`))
			assert.NoError(t, err)
		})
		_, err := c.Query(t.Context(), client.QueryRequest{Query: "archive", DocumentSetID: set})
		var apiErr *client.APIError
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, http.StatusNotFound, apiErr.StatusCode)
		require.Equal(t, "not_found", apiErr.Code)
		require.NotContains(t, err.Error(), set)
	}
}
