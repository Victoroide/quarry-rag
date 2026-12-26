package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/stretchr/testify/require"
)

// cuttingModel reads only the end of a prompt above its window and reports no error.
func cuttingModel(window int, events *[]string) *windowModel {
	return &windowModel{window: window, cuts: true, events: events}
}

func sentExcerpts(model *windowModel) []int {
	sent := make([]int, 0, len(model.calls))
	for _, call := range model.calls {
		sent = append(sent, excerptsIn(call))
	}
	return sent
}

func warnings(t *testing.T) func() []string {
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	return func() []string {
		defer logs.Reset()
		return strings.FieldsFunc(logs.String(), func(r rune) bool { return r == '\n' })
	}
}

func TestACutPromptIsRepeatedOnceWithFewerExcerpts(t *testing.T) {
	warned := warnings(t)
	model := cuttingModel(4096, nil)
	stage := longPromptStage(longPromptConfig(), model)
	qc := longQuery()
	require.NoError(t, stage.Run(t.Context(), qc))
	require.Equal(t, []int{8, 4}, sentExcerpts(model))
	require.Equal(t, "Answer [1].", qc.FinalAnswer, "the answer to the cut prompt is dropped")
	last := model.calls[1]
	require.Len(t, qc.Excerpts, 4)
	require.Equal(t, promptTokens(last), qc.ContextTokens)
	require.EqualValues(t, 7, qc.TokenUsage.InputTokens, "the tokens of the cut prompt are not added")
	require.Len(t, qc.Citations, 1)

	lines := warned()
	require.Len(t, lines, 1)
	for _, part := range []string{
		"cut a prompt", "input_tokens=2051", fmt.Sprintf("context_tokens=%d", promptTokens(model.calls[0])),
		"excerpt_tokens=4000", "shortened_to=2400", "kept_for=24h0m0s", "SYNTHESIS_CONTEXT_TOKENS=2400", "model_id=chat",
	} {
		require.Contains(t, lines[0], part)
	}

	model.calls = nil
	require.NoError(t, stage.Run(t.Context(), longQuery()))
	require.Equal(t, []int{4}, sentExcerpts(model), "the next query pays for one call")
	require.Empty(t, warned())
}

// The text of a cut prompt went out before its count arrived, so only later answers
// can be better.
func TestAStreamWithACutPromptShortensTheNextOnes(t *testing.T) {
	warned := warnings(t)
	var events []string
	model := cuttingModel(4096, &events)
	stage := longPromptStage(longPromptConfig(), model)
	for _, want := range [][]string{
		{"call", "context of 8", "text"},
		{"context of 4", "call", "text"},
	} {
		events = nil
		qc := longQuery()
		streamEvents(qc, &events)
		require.NoError(t, stage.Run(t.Context(), qc))
		require.Equal(t, want, events)
	}
	require.Equal(t, []int{8, 4}, sentExcerpts(model))
	lines := warned()
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "kept_for=24h0m0s")
}

// Somebody who asks only now and then must not get the answer to a cut prompt each time.
func TestACutPromptIsRememberedForADay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		warnings(t)
		model := cuttingModel(4096, nil)
		stage := longPromptStage(longPromptConfig(), model)
		for _, pause := range []time.Duration{2 * time.Hour, 22*time.Hour - time.Nanosecond, time.Nanosecond, 0} {
			qc := longQuery()
			streamEvents(qc, new([]string))
			require.NoError(t, stage.Run(t.Context(), qc))
			time.Sleep(pause)
		}
		require.Equal(t, []int{8, 4, 4, 8}, sentExcerpts(model))
	})
}

// Without text the client has seen nothing yet, as after a refusal.
func TestAStreamWithoutTextRepeatsACutPrompt(t *testing.T) {
	warnings(t)
	var events []string
	model := cuttingModel(4096, &events)
	model.silentCut = true
	qc := longQuery()
	streamEvents(qc, &events)
	require.NoError(t, longPromptStage(longPromptConfig(), model).Run(t.Context(), qc))
	require.Equal(t, []string{"call", "context of 4", "call", "text"}, events)
}

func TestACutPromptIsNotRepeatedWithAValueThatIsSet(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		limit, window, chunks int
		remedy                string
	}{
		{"above the smaller limit", 4000, 4096, 10, "or set SYNTHESIS_CONTEXT_TOKENS=2400"},
		{"at the smaller limit", 2400, 2048, 10, `remedy="raise the context window of the model"`},
		{"excerpts that fit into the smaller limit", 4000, 2048, 4, `remedy="raise the context window of the model"`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					warned := warnings(t)
					cfg := longPromptConfig()
					cfg.SynthesisContextTokens, cfg.SynthesisContextRepeatTokens = tc.limit, 0
					model := cuttingModel(tc.window, nil)
					stage := longPromptStage(cfg, model)
					run := func() {
						model.calls = nil
						qc := longQuery()
						qc.RetrievedChunks = qc.RetrievedChunks[:tc.chunks]
						if stream {
							streamEvents(qc, new([]string))
						}
						require.NoError(t, stage.Run(t.Context(), qc))
						require.Len(t, model.calls, 1)
						require.Equal(t, "Cut answer.", qc.FinalAnswer)
					}
					run()
					lines := warned()
					require.Len(t, lines, 1)
					for _, part := range []string{
						"input_tokens=2051", fmt.Sprintf("context_tokens=%d", promptTokens(model.calls[0])),
						fmt.Sprintf("excerpt_tokens=%d", tc.limit), tc.remedy,
					} {
						require.Contains(t, lines[0], part)
					}
					require.NotContains(t, lines[0], "shortened_to")
					time.Sleep(refusalMemory - time.Nanosecond)
					run()
					require.Empty(t, warned(), "one line for each hour")
					time.Sleep(time.Nanosecond)
					run()
					require.Len(t, warned(), 1)
				})
			})
		}
	}
}

// With 2,400 a window of 2,048 tokens is still too small.
func TestASecondCutIsLoggedAndNotRepeated(t *testing.T) {
	warned := warnings(t)
	model := cuttingModel(2048, nil)
	stage := longPromptStage(longPromptConfig(), model)
	qc := longQuery()
	require.NoError(t, stage.Run(t.Context(), qc))
	require.Equal(t, []int{8, 4}, sentExcerpts(model))
	require.Equal(t, "Cut answer.", qc.FinalAnswer)
	lines := warned()
	require.Len(t, lines, 2)
	require.Contains(t, lines[0], "shortened_to=2400")
	require.Contains(t, lines[1], "excerpt_tokens=2400", "the limit of the prompt that was cut")
	require.Contains(t, lines[1], `remedy="raise the context window of the model"`)
	require.NoError(t, stage.Run(t.Context(), longQuery()))
	require.Empty(t, warned())
}

func TestACutPromptEndsTheProofOfAWindow(t *testing.T) {
	warned := warnings(t)
	model := cuttingModel(8192, nil)
	stage := longPromptStage(longPromptConfig(), model)
	run := func(window int) int {
		model.window, model.calls = window, nil
		require.NoError(t, stage.Run(t.Context(), longQuery()))
		return len(model.calls)
	}
	for range provenPrompts {
		require.Equal(t, 1, run(8192))
	}
	require.Empty(t, warned())
	require.Equal(t, 2, run(4096))
	require.Contains(t, warned()[0], "kept_for=0s", "one cut prompt is taken as an exception")
	require.Equal(t, 2, run(4096))
	require.Contains(t, warned()[0], "kept_for=24h0m0s")
	require.Equal(t, 1, run(4096))
}

func TestACutPromptLogsNoModelWithRedactedIdentifiers(t *testing.T) {
	for _, repeat := range []int{0, 2400} {
		t.Run(fmt.Sprint(repeat), func(t *testing.T) {
			warned := warnings(t)
			cfg := longPromptConfig()
			cfg.SynthesisContextRepeatTokens = repeat
			require.NoError(t, longPromptStage(cfg, cuttingModel(4096, nil)).Run(tracing.WithRedactIdentifiers(t.Context(), true), longQuery()))
			lines := warned()
			require.Len(t, lines, 1)
			require.Contains(t, lines[0], "input_tokens=2051")
			require.NotContains(t, lines[0], "model_id")
		})
	}
}

func TestQueriesThatAreCutTogetherLogOneLine(t *testing.T) {
	for _, shorter := range []int{0, 2400} {
		t.Run(fmt.Sprint(shorter), func(t *testing.T) {
			warned := warnings(t)
			stage := longPromptStage(longPromptConfig(), &windowModel{})
			for range 3 {
				stage.noteMisfit(t.Context(), longQuery(), "chat", promptCut, &llm.Response{PromptCut: true, Usage: &llm.Usage{InputTokens: 2051}}, 4000, shorter)
			}
			require.Len(t, warned(), 1)
		})
	}
}

// The second prompt is a new disclosure of the evidence.
func TestEvidenceThatChangesAfterACutPromptIsNotSentAgain(t *testing.T) {
	warnings(t)
	model := cuttingModel(4096, nil)
	qc := longQuery()
	for i := range qc.RetrievedChunks {
		hit := refillHit(fmt.Sprint(i), "doc", qc.RetrievedChunks[i].Chunk.Text, .9)
		hit.Chunk.Index = i
		qc.RetrievedChunks[i] = hit
	}
	qc.HostedVisibilityRefill = true
	qc.EvidenceVisibility = currentChunks{check: func(hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
		if len(model.calls) > 0 {
			return nil, nil
		}
		return hits, nil
	}}
	require.ErrorIs(t, longPromptStage(longPromptConfig(), model).Run(t.Context(), qc), ErrEvidenceScopeChanged)
	require.Len(t, model.calls, 1)
}

// A second call that fails is an error: the first answer had lost its instructions.
func TestAFailedRepeatOfACutPromptIsAnError(t *testing.T) {
	warnings(t)
	model := cuttingModel(4096, nil)
	model.reply = func(context.Context, func(string) error) (*llm.Response, error) { return nil, domain.ErrModelRejected }
	require.ErrorIs(t, longPromptStage(longPromptConfig(), model).Run(t.Context(), longQuery()), domain.ErrModelRejected)
	require.Len(t, model.calls, 2)
}
