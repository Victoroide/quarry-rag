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
	// windowSlack is how far from the end of its window, in tokens, a server can end an answer.
	windowSlack = 16
	// windowQuestion is the longest that asking the server for the window takes: a second,
	// and another one while a query that asks at the same time is answered.
	windowQuestion = 2 * time.Second
)

// promptFit tells whether a prompt and its answer fit into the context window of the model.
type promptFit int

const (
	promptFits    promptFit = iota
	promptRefused           // The server refused the prompt as too long.
	promptCut               // It read only a part of the prompt.
	noRoom                  // It read the prompt and had too little room for the answer.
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
	warnedUntil  time.Time // end of the time in which a cut prompt or an answer without room brings no further log line
	smallUntil   time.Time // the same for a window that is too small for the default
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

// warn reports whether a prompt that did not fit and is not repeated brings a log line,
// once for each model in refusalMemory.
func (l *longPrompts) warn(model string) (news bool) {
	l.update(model, func(state *longPromptState) { news = due(&state.warnedUntil) })
	return news
}

// warnSmall is warn for a window that is too small for the default. It has a time of its
// own, because the shorter prompt that follows can fail to fit as well.
func (l *longPrompts) warnSmall(model string) (news bool) {
	l.update(model, func(state *longPromptState) { news = due(&state.smallUntil) })
	return news
}

// due reports whether the time until has passed, and then starts refusalMemory again.
func due(until *time.Time) bool {
	now := time.Now()
	if now.Before(*until) {
		return false
	}
	*until = now.Add(refusalMemory)
	return true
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

// answer calls the model with the excerpts of qc. If the limit of the excerpts is the
// default, it selects fewer excerpts for a model with a small window, and calls the model
// once more if the prompt or the answer did not fit. It returns the output limit of the
// last call.
func (s *SynthesisStage) answer(ctx context.Context, qc *QueryContext, selection excerptSelection) (*llm.Response, int, error) {
	callCtx, request, err := s.composeRequest(ctx, qc)
	if err != nil {
		return nil, 0, err
	}
	shorter := s.shorterBudget(qc)
	if shorter == 0 || !s.tooLong(ctx, qc, request, shorter) {
		// A prompt that is short anyway can lose its beginning as well.
		askWindow := s.cfg != nil && s.cfg.SynthesisContextRepeatTokens > 0
		result, fit, repeat, callErr := s.converse(callCtx, qc, request, shorter > 0, askWindow)
		switch {
		case fit == promptRefused && repeat:
			s.noteRefusedPrompt(ctx, request.Model, shorter)
		case fit == promptCut, fit == noRoom:
			s.noteMisfit(ctx, qc, request.Model, fit, result, selection.budget, shorter)
		case callErr == nil && shorter > 0:
			s.longPrompts.accept(request.Model)
		}
		if !repeat {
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
	result, fit, _, err := s.converse(callCtx, qc, request, false, true)
	if fit == promptCut || fit == noRoom {
		s.noteMisfit(ctx, qc, request.Model, fit, result, shorter, 0)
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

// tooLong reports whether the prompt of qc is too long for the model, because it refused
// one or because the server names a small window. A model can count half as many tokens
// again as the estimate, and the window has to hold the longest answer as well.
func (s *SynthesisStage) tooLong(ctx context.Context, qc *QueryContext, request llm.Request, shorter int) bool {
	if s.longPrompts.refused(request.Model) {
		return true
	}
	window := s.ambassador.ContextWindow(ctx, request.Model, false)
	if window == llm.WindowNotLoaded {
		return true // Its window is known after this answer.
	}
	needed := qc.ContextTokens*3/2 + request.MaxTokens
	if window == 0 || needed <= window {
		return false
	}
	if s.longPrompts.warnSmall(request.Model) {
		s.warnWindow(ctx, request.Model, "the context window of the model is too small for the default number of excerpt tokens",
			"context_window", window, "needed", needed, "shortened_to", shorter, "answer_tokens", request.MaxTokens,
			"remedy", "raise the context window of the model and restart the service; the shorter prompt needs room for answer_tokens beside it too, or its beginning can get lost; SYNTHESIS_CONTEXT_TOKENS="+strconv.Itoa(shorter)+" only ends this warning, and the service then does not ask for the window and cannot notice such a loss")
	}
	return true
}

// fitOf tells whether the prompt of an answer and the answer fitted into the window. With
// ask, the server can be asked for the window.
func (s *SynthesisStage) fitOf(ctx context.Context, model string, result *llm.Response, ask bool) promptFit {
	switch {
	case result.PromptCut:
		return promptCut
	case result.StopReason == llm.StopContextExceeded:
		return noRoom // The provider says so itself.
	case result.Usage == nil:
		return promptFits
	}
	window, tokens := 0, int(result.Usage.InputTokens)+int(result.Usage.OutputTokens)
	// The answer is there, so asking must not use up the time that is left for it.
	if deadline, limited := ctx.Deadline(); ask && (!limited || time.Until(deadline) > windowQuestion) {
		window = s.ambassador.ContextWindow(ctx, model, true)
	}
	// Ollama drops the beginning of the prompt while it answers, and goes on.
	if window > 0 && tokens > window || result.EndedEarly && tokens >= window-windowSlack {
		return noRoom
	}
	return promptFits
}

func (s *SynthesisStage) noteRefusedPrompt(ctx context.Context, model string, shorter int) {
	kept, news := s.longPrompts.refuse(model, refusalMemory)
	if !news {
		return
	}
	s.warnWindow(ctx, model, "the model refused a prompt as too long; repeating the query with fewer excerpts",
		"excerpt_tokens", s.cfg.SynthesisContextTokens, "repeated_with", shorter, "kept_for", kept.String(),
		"remedy", "raise the context window of the model, or set SYNTHESIS_CONTEXT_TOKENS="+strconv.Itoa(shorter))
}

func (s *SynthesisStage) warnWindow(ctx context.Context, model, message string, attrs ...any) {
	if !tracing.RedactIdentifiers(ctx) {
		attrs = append(attrs, "model_id", model)
	}
	slog.WarnContext(ctx, message, attrs...)
}

// noteMisfit notes that the server read only a part of the prompt of qc, whose excerpts
// had limit tokens, or had no room for the answer. With a shorter limit it counts as a
// refusal. Without one, the log line is all that can be done.
func (s *SynthesisStage) noteMisfit(ctx context.Context, qc *QueryContext, model string, fit promptFit, result *llm.Response, limit, shorter int) {
	remedy := "raise the context window of the model"
	if excerptTokens(qc.Excerpts) > config.RepeatSynthesisContextTokens {
		remedy += ", or set SYNTHESIS_CONTEXT_TOKENS=" + strconv.Itoa(config.RepeatSynthesisContextTokens)
	}
	message, memory := "the model server cut a prompt that is too long, with the instructions in it", cutMemory
	var usage llm.Usage // stays empty if the provider reports none
	if result.Usage != nil {
		usage = *result.Usage
	}
	attrs := []any{"input_tokens", usage.InputTokens, "context_tokens", qc.ContextTokens, "excerpt_tokens", limit}
	if fit == noRoom {
		message, memory = "the context window of the model had no room for the whole answer", refusalMemory
		attrs = append(attrs, "output_tokens", usage.OutputTokens)
	}
	if shorter > 0 {
		kept, news := s.longPrompts.refuse(model, memory)
		if !news {
			return
		}
		attrs = append(attrs, "shortened_to", shorter, "kept_for", kept.String())
	} else if !s.longPrompts.warn(model) {
		return
	}
	s.warnWindow(ctx, model, message, append(attrs, "remedy", remedy)...)
}
