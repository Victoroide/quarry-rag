package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/require"
)

// windowModel refuses prompts above its window, in estimated tokens. With cuts it
// answers what is left of them, with silentCut without any text.
type windowModel struct {
	window          int
	cuts, silentCut bool
	reply           func(ctx context.Context, delta func(string) error) (*llm.Response, error)
	events          *[]string
	calls           []llm.Request
}

func promptTokens(r llm.Request) int {
	return llm.EstimateTokens(r.System) + llm.EstimateTokens(r.Messages[0].Content[0].Text)
}

func (m *windowModel) Generate(ctx context.Context, r llm.Request) (*llm.Response, error) {
	return m.Stream(ctx, r, func(string) error { return nil })
}

func (m *windowModel) Stream(ctx context.Context, r llm.Request, delta func(string) error) (*llm.Response, error) {
	m.calls = append(m.calls, r)
	if m.events != nil {
		*m.events = append(*m.events, "call")
	}
	switch {
	case promptTokens(r) > m.window && m.cuts:
		out := &llm.Response{StopReason: llm.StopEndTurn, PromptCut: true, Usage: &llm.Usage{InputTokens: 2051, OutputTokens: 3}}
		if m.silentCut {
			return out, nil
		}
		out.Text = "Cut answer."
		return out, delta(out.Text)
	case promptTokens(r) > m.window:
		return nil, domain.PromptTooLong(fmt.Errorf("%w: status 400", domain.ErrModelRejected))
	}
	if m.reply != nil {
		return m.reply(ctx, delta)
	}
	if err := delta("Answer [1]."); err != nil {
		return nil, err
	}
	return &llm.Response{Text: "Answer [1].", StopReason: llm.StopEndTurn, Usage: &llm.Usage{InputTokens: 7, OutputTokens: 3}}, nil
}

// longPromptConfig is the configuration that Load gives without the setting.
func longPromptConfig() *config.Config {
	return &config.Config{
		LLMProvider: "openai", OpenAIChatModel: "chat", SynthesisTimeout: 45 * time.Second,
		SynthesisContextTokens: config.DefaultSynthesisContextTokens, SynthesisContextRepeatTokens: 2400,
		SynthesisRelativeScoreFloor: .55,
	}
}

func longPromptStage(cfg *config.Config, model llm.Generator) *SynthesisStage {
	ambassador := llm.NewAmbassador(cfg)
	ambassador.SetGenerator(model)
	return NewSynthesisStage(ambassador, cfg)
}

// longQuery retrieves ten chunks of 500 estimated tokens.
func longQuery() *QueryContext {
	qc := &QueryContext{OriginalQuery: "archive", IncludeCitations: true}
	for i := range 10 {
		text := fmt.Sprintf("Passage %d ", i) + strings.Repeat("a", 1990)
		qc.RetrievedChunks = append(qc.RetrievedChunks, domain.ScoredChunk{Chunk: domain.Chunk{DocumentID: "document", Index: i, Text: text}, Score: .9})
	}
	return qc
}

func streamEvents(qc *QueryContext, events *[]string) {
	qc.Stream = &QueryStream{
		Context: func(context.Context) error {
			*events = append(*events, fmt.Sprintf("context of %d", qc.ContextChunks))
			return nil
		},
		Delta: func(context.Context, string) error { *events = append(*events, "text"); return nil },
	}
}

func excerptsIn(r llm.Request) int {
	return strings.Count(r.Messages[0].Content[0].Text, "\nPassage ")
}

func TestARefusedLongPromptIsRepeatedOnceWithFewerExcerpts(t *testing.T) {
	const small = 4096
	for _, tc := range []struct {
		name   string
		change func(*config.Config, *QueryContext, *windowModel)
		calls  []int // excerpts in each call
		events []string
		failed bool
	}{
		{"default limit", func(*config.Config, *QueryContext, *windowModel) {}, []int{8, 4}, []string{"call", "context of 4", "call", "text"}, false},
		{"large window", func(_ *config.Config, _ *QueryContext, m *windowModel) { m.window = 8192 }, []int{8}, []string{"call", "context of 8", "text"}, false},
		{"limit is set", func(cfg *config.Config, _ *QueryContext, _ *windowModel) { cfg.SynthesisContextRepeatTokens = 0 }, []int{8}, []string{"context of 8", "call"}, true},
		{"excerpts fit into the smaller limit", func(_ *config.Config, qc *QueryContext, m *windowModel) {
			qc.RetrievedChunks, m.window = qc.RetrievedChunks[:4], 1000
		}, []int{4}, []string{"context of 4", "call"}, true},
		{"second refusal", func(_ *config.Config, _ *QueryContext, m *windowModel) { m.window = 1000 }, []int{8, 4}, []string{"call", "context of 4", "call"}, true},
		{"another refusal", func(_ *config.Config, _ *QueryContext, m *windowModel) {
			m.window, m.reply = 8192, func(context.Context, func(string) error) (*llm.Response, error) { return nil, domain.ErrModelRejected }
		}, []int{8}, []string{"call", "context of 8"}, true},
		{"refusal after text", func(_ *config.Config, _ *QueryContext, m *windowModel) {
			m.window, m.reply = 8192, func(_ context.Context, delta func(string) error) (*llm.Response, error) {
				if err := delta("Partial"); err != nil {
					return nil, err
				}
				return nil, domain.PromptTooLong(domain.ErrModelRejected)
			}
		}, []int{8}, []string{"call", "context of 8", "text"}, true},
	} {
		for _, policy := range []string{config.SynthesisContextPolicyRanked, config.SynthesisContextPolicyDiverse} {
			for _, stream := range []bool{false, true} {
				if !stream && tc.name == "refusal after text" {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.name, policy, stream), func(t *testing.T) {
					cfg, qc, events := longPromptConfig(), longQuery(), []string(nil)
					cfg.SynthesisContextPolicy = policy
					model := &windowModel{window: small, events: &events}
					tc.change(cfg, qc, model)
					if policy == config.SynthesisContextPolicyDiverse {
						for i := range qc.RetrievedChunks { // Equal passages are left out.
							text := qc.RetrievedChunks[i].Chunk.Text
							qc.RetrievedChunks[i].Chunk.Text = text[:10] + strings.Repeat(string(rune('a'+i)), len(text)-10)
						}
					}
					if stream {
						streamEvents(qc, &events)
					}
					err := longPromptStage(cfg, model).Run(t.Context(), qc)
					require.Equal(t, tc.failed, err != nil, "%v", err)
					sent := make([]int, 0, len(model.calls))
					for _, call := range model.calls {
						sent = append(sent, excerptsIn(call))
					}
					require.Equal(t, tc.calls, sent)
					if stream {
						require.Equal(t, tc.events, events)
					}
					if tc.failed {
						require.ErrorIs(t, err, domain.ErrModelRejected)
						return
					}
					last := model.calls[len(model.calls)-1]
					require.Len(t, qc.Excerpts, excerptsIn(last))
					require.Len(t, qc.Truncated, excerptsIn(last))
					require.Equal(t, excerptsIn(last), qc.ContextChunks)
					require.Equal(t, promptTokens(last), qc.ContextTokens, "the counts describe the prompt that was answered")
					require.Equal(t, domain.TokenUsage{InputTokens: 7, OutputTokens: 3, TotalTokens: 10}, qc.TokenUsage)
					require.Len(t, qc.RetrievedChunks, 10)
					require.Len(t, qc.Citations, 1)
				})
			}
		}
	}
}

// The context names the excerpts, so a stream without text gets it as well.
func TestAStreamWithoutTextStillGetsItsContext(t *testing.T) {
	var events []string
	model := &windowModel{window: 8192, events: &events, reply: func(context.Context, func(string) error) (*llm.Response, error) {
		return &llm.Response{StopReason: llm.StopMaxTokens}, nil
	}}
	qc := longQuery()
	streamEvents(qc, &events)
	require.ErrorIs(t, longPromptStage(longPromptConfig(), model).Run(t.Context(), qc), ErrSynthesisEmpty)
	require.Equal(t, []string{"call", "context of 8"}, events)
}

func TestARefusalIsRememberedForAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))
		model := &windowModel{window: 4096}
		stage := longPromptStage(longPromptConfig(), model)
		run := func() []int {
			model.calls = nil
			require.NoError(t, stage.Run(t.Context(), longQuery()))
			sent := make([]int, 0, len(model.calls))
			for _, call := range model.calls {
				sent = append(sent, excerptsIn(call))
			}
			return sent
		}
		require.Equal(t, []int{8, 4}, run())
		require.Equal(t, 1, strings.Count(logs.String(), "level=WARN"))
		for _, part := range []string{"excerpt_tokens=4000", "repeated_with=2400", "kept_for=1h0m0s", "SYNTHESIS_CONTEXT_TOKENS=2400", "model_id=chat"} {
			require.Contains(t, logs.String(), part)
		}

		require.Equal(t, []int{4}, run(), "the next query pays for one call")
		time.Sleep(refusalMemory - time.Nanosecond)
		require.Equal(t, []int{4}, run())
		require.Equal(t, 1, strings.Count(logs.String(), "level=WARN"))

		// Context is sent at once when the prompt is known to fit.
		var events []string
		model.events = &events
		qc := longQuery()
		streamEvents(qc, &events)
		require.NoError(t, stage.Run(t.Context(), qc))
		require.Equal(t, []string{"context of 4", "call", "text"}, events)

		// Evidence mode calls no model, so its excerpts fill the whole limit.
		evidence := longQuery()
		evidence.AnswerMode, evidence.IncludeCitations = domain.AnswerModeEvidence, false
		require.NoError(t, stage.Run(t.Context(), evidence))
		require.Len(t, evidence.Excerpts, 8)

		time.Sleep(time.Nanosecond)
		require.Equal(t, []int{8, 4}, run(), "a window that is still small is noted again")
		require.Equal(t, 2, strings.Count(logs.String(), "level=WARN"))
		time.Sleep(refusalMemory)
		model.window = 8192
		require.Equal(t, []int{8}, run(), "a window that was raised is used")
	})
}

// One unusual prompt must not shorten the prompts of everybody for an hour.
func TestASingleRefusalOfAProvenWindowIsNotRemembered(t *testing.T) {
	model := &windowModel{window: 8192}
	stage := longPromptStage(longPromptConfig(), model)
	run := func(window int) int {
		model.window, model.calls = window, nil
		require.NoError(t, stage.Run(t.Context(), longQuery()))
		return len(model.calls)
	}
	for range provenPrompts {
		require.Equal(t, 1, run(8192))
	}
	require.Equal(t, 2, run(4096))
	require.Equal(t, 2, run(4096), "one refusal was taken as an exception")
	require.Equal(t, 1, run(4096), "the second one was not")
}

// A client shows the sources before the answer. Only a model whose window is not known
// yet holds them back.
func TestTheContextComesFirstForAProvenWindow(t *testing.T) {
	for _, policy := range []string{config.SynthesisContextPolicyRanked, config.SynthesisContextPolicyDiverse} {
		t.Run(policy, func(t *testing.T) {
			cfg := longPromptConfig()
			cfg.SynthesisContextPolicy = policy
			model := &windowModel{window: 8192}
			stage := longPromptStage(cfg, model)
			var named []domain.ScoredChunk
			run := func(window int) (*QueryContext, []string) {
				var events []string
				model.window, model.events, model.calls = window, &events, nil
				qc := longQuery()
				for i := range qc.RetrievedChunks { // With fewer tokens the diverse policy alone would take another order.
					text := fmt.Sprintf("Passage %d ", i)
					for len(text) < 1000+i*1100%2700 {
						text += fmt.Sprintf("w%d ", (i*17+len(text)*13)%20)
					}
					qc.RetrievedChunks[i].Chunk.Text = text
				}
				streamEvents(qc, &events)
				send := qc.Stream.Context
				qc.Stream.Context = func(ctx context.Context) error {
					named = qc.Excerpts
					return send(ctx)
				}
				require.NoError(t, stage.Run(t.Context(), qc))
				return qc, events
			}
			for range provenPrompts {
				_, events := run(8192)
				require.Equal(t, "call", events[0])
			}
			_, events := run(8192)
			require.Equal(t, []string{fmt.Sprintf("context of %d", len(named)), "call", "text"}, events)

			// The numbers of the excerpts are known to the client, so they stay.
			qc, events := run(3500)
			require.Equal(t, []string{fmt.Sprintf("context of %d", len(named)), "call", "call", "text"}, events)
			require.Less(t, len(qc.Excerpts), len(named))
			require.Equal(t, excerptsIn(model.calls[1]), len(qc.Excerpts))
			for i, excerpt := range qc.Excerpts {
				require.Equal(t, named[i].Chunk.Index, excerpt.Chunk.Index)
			}
			require.Equal(t, promptTokens(model.calls[1]), qc.ContextTokens)

			_, events = run(8192)
			require.Equal(t, "call", events[0], "a refusal ends the proof")
		})
	}
}

func TestRefusalsAreKeptForEachModel(t *testing.T) {
	var prompts longPrompts
	kept, news := prompts.refuse("small", refusalMemory)
	require.True(t, news)
	require.Equal(t, refusalMemory, kept)
	_, news = prompts.refuse("small", refusalMemory)
	require.False(t, news, "a query that was under way brings no second log line")
	require.True(t, prompts.refused("small"))
	require.False(t, prompts.refused("large"))
}

func TestQueriesThatAreRefusedTogetherLogOneLine(t *testing.T) {
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))
	stage := longPromptStage(longPromptConfig(), &windowModel{})
	for range 3 {
		stage.noteRefusedPrompt(t.Context(), "chat", 2400)
	}
	require.Equal(t, 1, strings.Count(logs.String(), "level=WARN"))
}

func TestARefusalLogsNoModelWithRedactedIdentifiers(t *testing.T) {
	var logs bytes.Buffer
	testutil.SetDefaultLogger(t, slog.New(slog.NewTextHandler(&logs, nil)))
	stage := longPromptStage(longPromptConfig(), &windowModel{window: 4096})
	require.NoError(t, stage.Run(tracing.WithRedactIdentifiers(t.Context(), true), longQuery()))
	require.Contains(t, logs.String(), "kept_for=1h0m0s")
	require.NotContains(t, logs.String(), "model_id")
}

// The second prompt is a new disclosure of the evidence.
func TestEvidenceThatChangesAfterARefusalIsNotSentAgain(t *testing.T) {
	for _, change := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%t", change), func(t *testing.T) {
			changed := false
			var events []string
			model := &windowModel{window: 4096, events: &events}
			qc := longQuery()
			streamEvents(qc, &events)
			for i := range qc.RetrievedChunks {
				hit := refillHit(fmt.Sprint(i), "doc", qc.RetrievedChunks[i].Chunk.Text, .9)
				hit.Chunk.Index = i
				qc.RetrievedChunks[i] = hit
			}
			qc.HostedVisibilityRefill = true
			qc.EvidenceVisibility = currentChunks{check: func(hits []domain.ScoredChunk) ([]domain.ScoredChunk, error) {
				if changed = change && len(model.calls) > 0; changed {
					return nil, nil
				}
				return hits, nil
			}}
			err := longPromptStage(longPromptConfig(), model).Run(t.Context(), qc)
			if !change {
				require.NoError(t, err)
				require.Equal(t, []string{"call", "context of 4", "call", "text"}, events)
				return
			}
			require.ErrorIs(t, err, ErrEvidenceScopeChanged)
			require.Len(t, model.calls, 1)
			require.NotContains(t, events, "text")
		})
	}
}

// The counts of a strict profile belong to the prompt that was answered.
func TestAStrictPromptIsCountedAgainForTheSecondTry(t *testing.T) {
	cfg := longPromptConfig()
	cfg.LLMProvider, cfg.AWSRegion, cfg.BedrockFallbackModel, cfg.SynthesisInputProfile = "bedrock", "us-east-1", testBedrockFallback, "strict"
	double := &calibratedBedrockDouble{countFn: func(_ context.Context, _, _ string, messages []brtypes.Message, _ int) (llm.CountResult, error) {
		return llm.CountResult{InputTokens: 100 * strings.Count(flattenBedrockMessages(messages), "\nPassage "), Attempts: 1, Method: llm.CountMethodBedrockCountTokens}, nil
	}}
	var sent []int
	double.converseFn = func(ctx context.Context, _, _ string, messages []brtypes.Message, _ float32, _ int) (*bedrockruntime.ConverseOutput, error) {
		sent = append(sent, strings.Count(flattenBedrockMessages(messages), "\nPassage "))
		if len(sent) == 1 {
			return nil, domain.PromptTooLong(domain.ErrModelRejected)
		}
		return (&calibratedBedrockDouble{}).ConverseWithModelAndSystem(ctx, "", "", nil, 0, 0)
	}
	ambassador := llm.NewAmbassador(cfg)
	ambassador.SetClient(double)
	qc := longQuery()
	require.NoError(t, NewSynthesisStage(ambassador, cfg).Run(t.Context(), qc))
	require.Equal(t, []int{8, 4}, sent)
	require.Equal(t, 400, qc.ModelInputTokens)
	require.Equal(t, 2, double.countCalls)
}

func TestBothTriesShareOneTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := longPromptConfig()
		calls := 0
		model := slowRefusal(func(ctx context.Context) error {
			calls++
			if calls == 1 {
				time.Sleep(30 * time.Second)
				return domain.PromptTooLong(domain.ErrModelRejected)
			}
			<-ctx.Done()
			return ctx.Err()
		})
		start := time.Now()
		err := longPromptStage(cfg, model).Run(t.Context(), longQuery())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 2, calls)
		require.Equal(t, cfg.SynthesisTimeout, time.Since(start))
	})
}

type slowRefusal func(context.Context) error

func (f slowRefusal) Generate(ctx context.Context, _ llm.Request) (*llm.Response, error) {
	return nil, f(ctx)
}

func (slowRefusal) Stream(context.Context, llm.Request, func(string) error) (*llm.Response, error) {
	return nil, errors.New("not used")
}
