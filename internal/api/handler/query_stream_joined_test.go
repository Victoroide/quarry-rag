package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/stretchr/testify/require"
)

var excerptTag = regexp.MustCompile(`excerpt-[0-9a-f]{16}`)

// streamedNamesAndText returns the event names and the text of each delta.
func streamedNamesAndText(t *testing.T, body string) (names, texts []string) {
	t.Helper()
	for _, event := range recordedEvents(t, body) {
		names = append(names, event.name)
		if event.name == "delta" {
			var text string
			require.NoError(t, json.Unmarshal(event.data["text"], &text))
			texts = append(texts, text)
		}
	}
	return names, texts
}

// silentAfter streams the texts and then waits for the end of the request.
func silentAfter(texts ...string) *queryStreamConverser {
	return &queryStreamConverser{call: func(ctx context.Context, fn func(string) error) (*bedrockruntime.ConverseOutput, error) {
		for _, text := range texts {
			if err := fn(text); err != nil {
				return nil, err
			}
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
}

func TestStreamedTextEqualsTheJSONAnswer(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "pipeline", "testdata", "context_coverage_eval.json"))
	require.NoError(t, err)
	type question struct {
		ID           string   `json:"id"`
		Query        string   `json:"query"`
		RequiredDocs []string `json:"required_docs"`
	}
	var questions struct {
		Documents []struct {
			ID      string `json:"id"`
			Content string `json:"content"`
		} `json:"documents"`
		Overlap    []question `json:"overlap_queries"`
		SingleFact []question `json:"single_fact_queries"`
	}
	require.NoError(t, json.Unmarshal(data, &questions))
	contents := make(map[string]string)
	for _, document := range questions.Documents {
		contents[document.ID] = document.Content
	}
	all := slices.Concat(questions.Overlap, questions.SingleFact)
	require.Len(t, all, 64)
	for _, q := range all {
		t.Run(q.ID, func(t *testing.T) {
			var chunks []domain.ScoredChunk
			for i, id := range q.RequiredDocs {
				require.NotEmpty(t, contents[id])
				chunks = append(chunks, domain.ScoredChunk{Chunk: domain.Chunk{ID: domain.ChunkID(id), DocumentID: domain.DocumentID(id), Text: contents[id]}, Score: .9 - float64(i)/100})
			}
			cfg := streamQueryConfig()
			amb := llm.NewAmbassador(cfg)
			amb.SetClient(llm.NewFakeConverser())
			h := QueryHandler(retriever.NewRetriever(citationQueryStore{chunks: chunks}, embedder.NewFakeEmbedder(8), .7, 10), amb, cfg, nil)
			body, err := json.Marshal(map[string]any{"query": q.Query, "mode": "global"})
			require.NoError(t, err)

			request := streamQueryRequest(t.Context(), string(body))
			request.Header.Set("Accept", "application/json")
			rec := httptest.NewRecorder()
			h(rec, request)
			require.Equal(t, http.StatusOK, rec.Code)
			var answer QueryResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))

			rec = httptest.NewRecorder()
			h(rec, streamQueryRequest(t.Context(), string(body)))
			names, texts := streamedNamesAndText(t, rec.Body.String())
			require.Equal(t, "done", names[len(names)-1])
			require.NotEmpty(t, answer.Answer)
			// Offline answers repeat the excerpt tags, which are random in each request.
			require.Equal(t, excerptTag.ReplaceAllString(answer.Answer, ""), excerptTag.ReplaceAllString(strings.Join(texts, ""), ""))
		})
	}
}

func TestStreamedTextThatWaitsIsNotSentAfterARevocation(t *testing.T) {
	for _, kind := range grantKinds {
		for name, revoke := range revocations {
			for when, pause := range map[string]time.Duration{"at the end": 0, "by the timer": time.Second} {
				t.Run(string(kind)+"/"+name+"/"+when, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						rig := newGrantRig(t, kind, nil)
						rig.converser.beforeFrame = func(n int) {
							if n == 3 {
								revoke(rig.w)
								time.Sleep(pause)
							}
						}
						rec := rig.serve(t, userA1, `{"query":"What do the archive documents say?","mode":"global"}`, acceptSSE)
						names, texts := streamedNamesAndText(t, rec.Body.String())
						require.Equal(t, []string{"context", "delta", "error"}, names)
						require.Equal(t, []string{"Answer one [1]. "}, texts)
						require.Contains(t, rec.Body.String(), forbiddenMessage)
					})
				})
			}
		}
	}
}

func TestStreamedTextThatWaitsPrecedesTheTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := streamQueryConfig()
		cfg.SynthesisTimeout = 30 * time.Millisecond
		rec := httptest.NewRecorder()
		start := time.Now()
		streamQueryHandler(cfg, true, silentAfter("Archive ", "evidence ", "[1]."))(rec, streamQueryRequest(t.Context(), `{"query":"archive","mode":"global"}`))
		names, texts := streamedNamesAndText(t, rec.Body.String())
		require.Equal(t, []string{"context", "delta", "delta", "error"}, names)
		require.Equal(t, []string{"Archive ", "evidence [1]."}, texts)
		require.Contains(t, rec.Body.String(), `"timeout"`)
		require.Equal(t, cfg.SynthesisTimeout, time.Since(start))
	})
}

func TestStreamedTextThatWaitsIsNotSentToAClientThatLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		rec := httptest.NewRecorder()
		streamQueryHandler(streamQueryConfig(), true, silentAfter("Archive ", "evidence"))(rec, streamQueryRequest(ctx, `{"query":"archive","mode":"global"}`))
		names, texts := streamedNamesAndText(t, rec.Body.String())
		require.Equal(t, []string{"context", "delta"}, names)
		require.Equal(t, []string{"Archive "}, texts)
	})
}

// leavingClient ends the request during the check of the numbered event.
type leavingClient struct {
	domain.EvidenceVisibility
	leave  context.CancelFunc
	checks int
}

func (v *leavingClient) VisibleEvidenceWithPreviews(_ context.Context, hits []domain.ScoredChunk, _ []string) ([]domain.ScoredChunk, map[string]string, error) {
	v.checks--
	if v.checks == 0 {
		v.leave()
	}
	return hits, nil, nil
}

func TestStreamedTextIsNotSentToAClientThatLeavesDuringTheCheck(t *testing.T) {
	request, leave := context.WithCancel(t.Context())
	defer leave()
	qc := &pipeline.QueryContext{
		EvidenceVisibility: &leavingClient{leave: leave, checks: 2},
		RetrievedChunks:    []domain.ScoredChunk{{Chunk: domain.Chunk{ID: "chunk", DocumentID: "document", Text: "Archive"}, Score: 1}},
	}
	rec := httptest.NewRecorder()
	newQueryStream(request, rec, streamQueryRequest(request, `{}`), qc)
	late := context.WithoutCancel(request)
	require.NoError(t, qc.Stream.Delta(late, "Archive "))
	require.ErrorIs(t, qc.Stream.Delta(late, "evidence"), context.Canceled)
	_, texts := streamedNamesAndText(t, rec.Body.String())
	require.Equal(t, []string{"Archive "}, texts)
}

// brokenAfter fails every write after the first ones.
type brokenAfter struct {
	*httptest.ResponseRecorder
	writes, failed int
}

func (w *brokenAfter) Write(data []byte) (int, error) {
	if w.writes == 0 {
		w.failed++
		return 0, errors.New("connection is gone")
	}
	w.writes--
	return w.ResponseRecorder.Write(data)
}

func TestBrokenConnectionEndsTheCallOfASilentModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &brokenAfter{ResponseRecorder: httptest.NewRecorder(), writes: 2}
		start := time.Now()
		streamQueryHandler(streamQueryConfig(), true, silentAfter("Archive ", "evidence"))(rec, streamQueryRequest(t.Context(), `{"query":"archive","mode":"global"}`))
		names, _ := streamedNamesAndText(t, rec.Body.String())
		require.Equal(t, []string{"context", "delta"}, names)
		require.Equal(t, 1, rec.failed, "nothing follows a failed write")
		require.Equal(t, 50*time.Millisecond, time.Since(start))
	})
}
