package pipeline

import (
	"context"
	"errors"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
)

// QueryStream receives context once, followed by incremental answer text. Text
// that arrives close together shares a call of Delta. Callbacks never run at the
// same time or after synthesis, but Delta can run on another goroutine. The first
// error stops synthesis.
type QueryStream struct {
	Context func(context.Context) error
	Delta   func(context.Context, string) error
	started bool
}

// start sends the context, unless it was sent or the answer is not streamed.
func (q *QueryStream) start(ctx context.Context) error {
	if q == nil || q.started {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if q.Context == nil || q.Delta == nil {
		return errors.New("pipeline: stream callbacks are required")
	}
	q.started = true
	return q.Context(ctx)
}

func (s *SynthesisStage) finishWithoutEvidence(ctx context.Context, qc *QueryContext) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	qc.FinishReason = "no_evidence"
	qc.FinalAnswer, qc.ContentLanguage = s.noEvidenceCatalog.answer(qc.AcceptLanguage)
	qc.ContextTokens, qc.ContextChunks = 0, 0
	qc.CountMethod, qc.ModelInputTokens = "", 0
	qc.TokenUsage = domain.TokenUsage{}
	qc.EarlyExit = true
	if qc.Stream == nil {
		return nil
	}
	if err := qc.Stream.start(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return qc.Stream.Delta(ctx, qc.FinalAnswer)
}

// converse calls the model once and tells whether the prompt and the answer fitted into its
// window, for which it can ask the server with askWindow. With repeatable, the caller can
// call the model again with a shorter prompt if repeat is true, for a stream only before
// any text. The stream then gets its context only when the model has taken the prompt,
// because the context names the excerpts that the model reads. A model with a proven
// window hardly ever refuses, so its streams do not wait.
func (s *SynthesisStage) converse(ctx context.Context, qc *QueryContext, request llm.Request, repeatable, askWindow bool) (result *llm.Response, fit promptFit, repeat bool, err error) {
	if !repeatable || s.longPrompts.proven(request.Model) {
		if startErr := qc.Stream.start(ctx); startErr != nil {
			return nil, promptFits, false, startErr
		}
	}
	ctx = qc.withProviderEvidenceCheck(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, promptFits, false, ctxErr
	}
	if scopeErr := domain.CheckEvidenceBeforeSend(ctx); scopeErr != nil {
		return nil, promptFits, false, scopeErr
	}
	text, sent := false, time.Now()
	if qc.Stream == nil {
		result, err = s.ambassador.Generate(ctx, request)
	} else {
		// The first text is sent on this goroutine, before any timer runs.
		result, err = s.streamAnswer(ctx, func(ctx context.Context, delta string) error {
			text = true
			if startErr := qc.Stream.start(ctx); startErr != nil {
				return startErr
			}
			return qc.Stream.Delta(ctx, delta)
		}, request)
	}
	if guardErr := domain.RecordedEvidenceCheckError(ctx); guardErr != nil {
		return nil, promptFits, false, guardErr
	}
	switch {
	case errors.Is(err, domain.ErrPromptTooLong):
		fit = promptRefused
	case err == nil && result != nil:
		fit = s.fitOf(ctx, request.Model, result, askWindow)
	}
	// An answer without room is better than none, so it stays if a second one, which can be
	// longer, would come too late.
	deadline, limited := ctx.Deadline()
	late := fit == noRoom && limited && time.Until(deadline) < 2*time.Since(sent)
	if repeatable && !text && fit != promptFits && !late {
		return result, fit, true, err
	}
	// Without text the context comes now, also before a failure.
	if startErr := qc.Stream.start(ctx); err == nil {
		err = startErr
	}
	if err != nil {
		return nil, promptFits, false, err
	}
	if result == nil {
		return nil, promptFits, false, ErrSynthesisEmpty
	}
	return result, fit, false, nil
}

// streamAnswer returns after the last call of delta, also when the model panics.
func (s *SynthesisStage) streamAnswer(ctx context.Context, delta func(context.Context, string) error, request llm.Request) (*llm.Response, error) {
	modelCtx, stopModel := context.WithCancel(ctx)
	defer stopModel()
	joiner := newStreamJoiner(stopModel, delta)
	defer joiner.stopTimer()
	result, err := s.ambassador.Stream(modelCtx, request, func(text string) error { return joiner.add(ctx, text) })
	return result, joiner.finish(ctx, err)
}

// withProviderEvidenceCheck attaches the current evidence scope check unless
// the caller already carries a check that includes it, as strict synthesis does.
func (qc *QueryContext) withProviderEvidenceCheck(ctx context.Context) context.Context {
	if qc.checksCurrentEvidence() && !domain.HasEvidenceCheck(ctx) {
		return domain.WithEvidenceCheck(ctx, qc.CheckEvidenceScope)
	}
	return ctx
}
