package client_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuerySendsEarlierTurns(t *testing.T) {
	c, body := recordBody(t, `{"answer":"ok","search_query":"What does the Basic plan cost?","query_rewrite":"completed","token_usage":{"input_tokens":110,"output_tokens":16,"total_tokens":126}}`)
	response, err := c.Query(t.Context(), client.QueryRequest{
		Query: "And what does it cost?",
		History: []client.Turn{
			{Role: client.RoleUser, Text: "What does the Basic plan include?"},
			{Role: client.RoleAssistant, Text: "Five projects."},
		},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"query":"And what does it cost?","history":[{"role":"user","text":"What does the Basic plan include?"},{"role":"assistant","text":"Five projects."}]}`, *body)
	require.Equal(t, "What does the Basic plan cost?", response.SearchQuery)
	require.Equal(t, client.QueryRewriteCompleted, response.QueryRewrite)
	require.EqualValues(t, 126, response.TokenUsage.TotalTokens)
}

func TestQueryWithoutEarlierTurnsSendsNoHistory(t *testing.T) {
	for name, history := range map[string][]client.Turn{"nil": nil, "empty": {}} {
		c, body := recordBody(t, `{"answer":"ok"}`)
		response, err := c.Query(t.Context(), client.QueryRequest{Query: "q", History: history})
		require.NoError(t, err)
		require.JSONEq(t, `{"query":"q"}`, *body, name)
		require.Empty(t, response.SearchQuery)
		require.Empty(t, response.QueryRewrite)
	}
}

func TestQueryStreamReportsTheSearchedQuestion(t *testing.T) {
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		sent, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"query":"And what does it cost?","history":[{"role":"user","text":"The Basic plan"}]}`, string(sent))
		w.Header().Set("Content-Type", "text/event-stream")
		_, err = io.WriteString(w, "event: context\ndata: {\"mode\":\"GLOBAL\",\"chunks_used\":0,\"context_chunks\":0,\"scored_chunks\":[],\"search_query\":\"And what does it cost?\",\"query_rewrite\":\"timeout\"}\n\n"+
			"event: done\ndata: {\"finish_reason\":\"stop\"}\n\n")
		assert.NoError(t, err)
	})
	var selected client.QueryStreamContext
	require.NoError(t, c.QueryStream(t.Context(), client.QueryRequest{Query: "And what does it cost?", History: []client.Turn{{Role: client.RoleUser, Text: "The Basic plan"}}}, func(event client.Event) error {
		if event.Type == "context" {
			return json.Unmarshal(event.Data, &selected)
		}
		return nil
	}))
	require.Equal(t, "And what does it cost?", selected.SearchQuery)
	require.Equal(t, client.QueryRewriteTimeout, selected.QueryRewrite)
}
