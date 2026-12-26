package pipeline

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

const (
	// refusalMemory is the time for which a model that refused a longer prompt gets
	// shorter ones at once. After it, one more refusal costs little, because a server
	// refuses before it generates, and a window that was raised is used again.
	refusalMemory = time.Hour
	// provenPrompts is the number of longer prompts in a row that prove the window. A
	// later refusal says that a single prompt was unusually long, not that the window
	// is small.
	provenPrompts = 10
)

// longPrompts remembers which models refused a prompt with the default number of
// excerpt tokens. The zero value is ready to use.
type longPrompts struct {
	mu     sync.Mutex
	models map[string]longPromptState
}

type longPromptState struct {
	accepted     int       // longer prompts since the last refusal, at most provenPrompts
	refusedUntil time.Time // end of the time in which the model gets shorter prompts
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
// shorter ones. news is false for a query that was under way when another one
// noted the same.
func (l *longPrompts) refuse(model string) (kept time.Duration, news bool) {
	l.update(model, func(state *longPromptState) {
		now := time.Now()
		if now.Before(state.refusedUntil) {
			return
		}
		news = true
		if state.accepted < provenPrompts {
			kept = refusalMemory
			state.refusedUntil = now.Add(kept)
		}
		state.accepted = 0
	})
	return kept, news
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
// too long and the limit of the excerpts is the default, it selects fewer excerpts
// and calls the model once more. It returns the output limit of the last call.
func (s *SynthesisStage) answer(ctx context.Context, qc *QueryContext, selection excerptSelection) (*llm.Response, int, error) {
	callCtx, request, err := s.composeRequest(ctx, qc)
	if err != nil {
		return nil, 0, err
	}
	shorter := s.shorterBudget(qc)
	if shorter == 0 || !s.longPrompts.refused(request.Model) {
		result, refused, callErr := s.converse(callCtx, qc, request, shorter > 0)
		if !refused {
			if callErr == nil && shorter > 0 {
				s.longPrompts.accept(request.Model)
			}
			return result, request.MaxTokens, callErr
		}
		s.noteRefusedPrompt(ctx, request.Model, shorter)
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
	kept, news := s.longPrompts.refuse(model)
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
