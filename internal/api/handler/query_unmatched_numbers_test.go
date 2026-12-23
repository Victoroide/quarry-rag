package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/retriever"
)

func TestQueryUnmatchedNumbers(t *testing.T) {
	for _, tc := range []struct{ name, excerpt, answer, want string }{
		{"changed decimal", "The maximum dose is 4.7 mg.", "The maximum dose is 9.7 mg [1].", `["9.7"]`},
		{"changed amount", "The fee is 1,250 euros.", "The fee is 9,250 euros [1].", `["9,250"]`},
		{"same amount", "The fee is 1,250 euros.", "The fee is 1.250 euros [1].", ""},
		{
			"after the cut of the excerpt", "The maximum dose is 4.7 mg." + strings.Repeat(" The record is kept.", 100) + " The fee is 1,250 euros.",
			"The maximum dose is 4.7 mg and the fee is 1,250 euros [1].", `["1,250"]`,
		},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stream=%t", tc.name, stream), func(t *testing.T) {
				cfg := streamQueryConfig()
				cfg.SynthesisContextTokens, cfg.SynthesisRelativeScoreFloor = 256, .55
				chunks := []domain.ScoredChunk{{Chunk: domain.Chunk{ID: "chunk", DocumentID: "document", Text: tc.excerpt}, Score: .9}}
				amb := llm.NewAmbassador(cfg)
				body := `{"query":"What is the value?","mode":"global","include_citations":true}`
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/query", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				if stream {
					req = streamQueryRequest(t.Context(), body)
					amb.SetClient(&queryStreamConverser{call: func(_ context.Context, fn func(string) error) (*bedrockruntime.ConverseOutput, error) {
						return deadlineOutput(tc.answer, brtypes.StopReasonEndTurn), fn(tc.answer)
					}})
				} else {
					amb.SetClient(deadlineConverser(func(context.Context) (*bedrockruntime.ConverseOutput, error) {
						return deadlineOutput(tc.answer, brtypes.StopReasonEndTurn), nil
					}))
				}
				rec := httptest.NewRecorder()
				QueryHandler(retriever.NewRetriever(citationQueryStore{chunks: chunks}, embedder.NewFakeEmbedder(8), .7, 10), amb, cfg, nil)(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var got map[string]json.RawMessage
				if stream {
					events := recordedEvents(t, rec.Body.String())
					got = events[len(events)-1].data
				} else {
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
				}
				var citations []map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(got["citations"], &citations))
				require.Len(t, citations, 1)
				require.Equal(t, "true", string(citations[0]["verified"]))
				require.Equal(t, tc.want, string(citations[0]["unmatched_numbers"]))
			})
		}
	}
}
