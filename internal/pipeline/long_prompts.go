package pipeline

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

const (
	// refusalMemory is the time for which a model that refused a longer prompt gets
	// shorter ones at once. After it, one more refusal costs little, because a server
	// refuses before it generates, and a window that was raised is used again.
	refusalMemory = time.Hour
	// cutMemory is the same time for a model whose server cut a longer prompt. It is
	// longer, because every new attempt costs a whole answer, and a stream cannot take
	// back the text of a cut prompt.
	cutMemory = 24 * time.Hour
	// provenPrompts is the number of longer prompts in a row that prove the window. A
	// later refusal says that a single prompt was unusually long, not that the window
	// is small.
	provenPrompts = 10
)

// longPrompts remembers which models refused a prompt with the default number of
// excerpt tokens. A prompt that the server cut counts as refused. The zero value is ready to use.
type longPrompts struct {
	mu     sync.Mutex
	models map[string]longPromptState
}

type longPromptState struct {
	accepted     int       // longer prompts since the last refusal, at most provenPrompts
	refusedUntil time.Time // end of the time in which the model gets shorter prompts
	warnedUntil  time.Time // end of the time in which a cut prompt brings no further log line
}

// refused reports whether model gets a shorter prompt at once.
func (l *longPrompts) refused(model string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return time.Now().Before(l.models[model].refusedUntil)
}

// proven reports whether model took provenPrompts longer prompts since its last refusal.
func (l *longPrompts) proven(model string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.models[model].accepted >= provenPrompts
}

// accept notes that model took a longer prompt.
func (l *longPrompts) accept(model string) {
	l.update(model, func(state *longPromptState) { state.accepted = min(state.accepted+1, provenPrompts) })
}

// refuse notes that model refused a longer prompt, and returns for how long it gets
// shorter ones: for memory, or not at all after a proof. news is false for a query that was under way when another one
// noted the same.
func (l *longPrompts) refuse(model string, memory time.Duration) (kept time.Duration, news bool) {
	l.update(model, func(state *longPromptState) {
		now := time.Now()
		if now.Before(state.refusedUntil) {
			return
		}
		news = true
		if state.accepted < provenPrompts {
			kept = memory
			state.refusedUntil = now.Add(kept)
		}
		state.accepted = 0
	})
	return kept, news
}

// warn reports whether a cut prompt that is not repeated brings a log line, once for
// each model in refusalMemory.
func (l *longPrompts) warn(model string) (news bool) {
	l.update(model, func(state *longPromptState) {
		if now := time.Now(); !now.Before(state.warnedUntil) {
			news, state.warnedUntil = true, now.Add(refusalMemory)
		}
	})
	return news
}

func (l *longPrompts) update(model string, change func(*longPromptState)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	state := l.models[model]
	change(&state)
	if l.models == nil {
		l.models = make(map[string]longPromptState)
	}
	l.models[model] = state
}

// answer calls the model with the excerpts of qc. If the model refuses the prompt as
// too long, or its server cuts it, and the limit of the excerpts is the default, it
// selects fewer excerpts and calls the model once more. It returns the output limit of
// the last call.
func (s *SynthesisStage) answer(ctx context.Context, qc *QueryContext, selection excerptSelection) (*llm.Response, int, error) {
	callCtx, request, err := s.composeRequest(ctx, qc)
	if err != nil {
		return nil, 0, err
	}
	shorter := s.shorterBudget(qc)
	if shorter == 0 || !s.longPrompts.refused(request.Model) {
		result, refused, callErr := s.converse(callCtx, qc, request, shorter > 0)
		switch {
		case result != nil && result.PromptCut:
			s.noteCutPrompt(ctx, qc, request.Model, result, selection.budget, shorter)
		case refused:
			s.noteRefusedPrompt(ctx, request.Model, shorter)
		case callErr == nil && shorter > 0:
			s.longPrompts.accept(request.Model)
		}
		if !refused {
			return result, request.MaxTokens, callErr
		}
	}
	candidates := qc.RetrievedChunks
	if qc.Stream != nil && qc.Stream.started {
		// The context has named the excerpts, so the first of them keep their numbers.
		selection, candidates = excerptSelection{}, qc.Excerpts
	}
	if fillErr := selection.fill(ctx, qc, candidates, shorter); fillErr != nil {
		return nil, 0, fillErr
	}
	if callCtx, request, err = s.composeRequest(ctx, qc); err != nil {
		return nil, 0, err
	}
	result, _, err := s.converse(callCtx, qc, request, false)
	if err == nil && result.PromptCut {
		s.noteCutPrompt(ctx, qc, request.Model, result, shorter, 0)
	}
	return result, request.MaxTokens, err
}

// shorterBudget returns the excerpt tokens for a second call, or 0 if there is none:
// a limit that is set stays as it is, and excerpts that already fit into the smaller
// limit would give the same prompt.
func (s *SynthesisStage) shorterBudget(qc *QueryContext) int {
	if s.cfg == nil || excerptTokens(qc.Excerpts) <= s.cfg.SynthesisContextRepeatTokens {
		return 0
	}
	return s.cfg.SynthesisContextRepeatTokens
}

func (s *SynthesisStage) noteRefusedPrompt(ctx context.Context, model string, shorter int) {
	kept, news := s.longPrompts.refuse(model, refusalMemory)
	if !news {
		return
	}
	attrs := []any{
		"excerpt_tokens", s.cfg.SynthesisContextTokens, "repeated_with", shorter, "kept_for", kept.String(),
		"remedy", "raise the context window of the model, or set SYNTHESIS_CONTEXT_TOKENS=" + strconv.Itoa(shorter),
	}
	if !tracing.RedactIdentifiers(ctx) {
		attrs = append(attrs, "model_id", model)
	}
	slog.WarnContext(ctx, "the model refused a prompt as too long; repeating the query with fewer excerpts", attrs...)
}

// noteCutPrompt notes that the server read only a part of the prompt of qc, whose
// excerpts had limit tokens. With a shorter limit it counts as a refusal. Without one,
// the log line is all that can be done.
func (s *SynthesisStage) noteCutPrompt(ctx context.Context, qc *QueryContext, model string, result *llm.Response, limit, shorter int) {
	remedy := "raise the context window of the model"
	if excerptTokens(qc.Excerpts) > config.RepeatSynthesisContextTokens {
		remedy += ", or set SYNTHESIS_CONTEXT_TOKENS=" + strconv.Itoa(config.RepeatSynthesisContextTokens)
	}
	attrs := []any{"input_tokens", result.Usage.InputTokens, "context_tokens", qc.ContextTokens, "excerpt_tokens", limit}
	if shorter > 0 {
		kept, news := s.longPrompts.refuse(model, cutMemory)
		if !news {
			return
		}
		attrs = append(attrs, "shortened_to", shorter, "kept_for", kept.String())
	} else if !s.longPrompts.warn(model) {
		return
	}
	attrs = append(attrs, "remedy", remedy)
	if !tracing.RedactIdentifiers(ctx) {
		attrs = append(attrs, "model_id", model)
	}
	slog.WarnContext(ctx, "the model server cut a prompt that is too long, with the instructions in it", attrs...)
}
