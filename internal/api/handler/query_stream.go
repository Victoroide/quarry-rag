package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

// QueryStreamContext describes the evidence selected for the query.
type QueryStreamContext struct {
	Mode          string                `json:"mode"`
	ChunksUsed    int                   `json:"chunks_used"`
	ContextChunks int                   `json:"context_chunks"`
	FilterMatched *bool                 `json:"filter_matched,omitempty"`
	ScoredChunks  []ScoredChunkResponse `json:"scored_chunks"`
}

// QueryStreamDelta carries the next part of the streamed answer.
type QueryStreamDelta struct {
	Text string `json:"text"`
}

// QueryStreamDone contains final synthesis diagnostics and optional citations.
type QueryStreamDone struct {
	FinishReason     string             `json:"finish_reason"`
	TokenUsage       domain.TokenUsage  `json:"token_usage"`
	ContextTokens    int                `json:"context_tokens"`
	CountMethod      string             `json:"count_method,omitempty"`
	ModelInputTokens int                `json:"model_input_tokens,omitempty"`
	StageTimings     map[string]int64   `json:"stage_timings_ms"`
	EarlyExit        bool               `json:"early_exit,omitempty"`
	Citations        []CitationResponse `json:"citations,omitzero"`
	CitationCoverage *CitationCoverage  `json:"citation_coverage,omitempty"`
}

type queryStream struct {
	w        http.ResponseWriter
	r        *http.Request
	ctx      context.Context
	qc       *pipeline.QueryContext
	started  bool
	writeErr error
	// refused records a failure of the check before the done frame. The caller
	// has already recorded every earlier failure.
	refused func(context.Context, error)
	// filterMatched is nil without a metadata filter.
	filterMatched *bool
}

func acceptsQueryStream(r *http.Request) bool {
	for _, header := range r.Header.Values("Accept") {
		for item := range strings.SplitSeq(header, ",") {
			if acceptsEventStream(item) {
				return true
			}
		}
	}
	return false
}

func acceptsEventStream(item string) bool {
	mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(item))
	if err != nil || mediaType != "text/event-stream" {
		return false
	}
	q, ok := params["q"]
	if !ok {
		return true
	}
	quality, err := strconv.ParseFloat(q, 64)
	return err == nil && quality > 0 && quality <= 1
}

func newQueryStream(ctx context.Context, w http.ResponseWriter, r *http.Request, qc *pipeline.QueryContext) *queryStream {
	s := &queryStream{w: w, r: r, ctx: ctx, qc: qc}
	qc.Stream = &pipeline.QueryStream{
		Context: func(stageCtx context.Context) error {
			return s.event(stageCtx, "context", QueryStreamContext{Mode: qc.RetrievalMode, ChunksUsed: len(qc.RetrievedChunks), ContextChunks: qc.ContextChunks, FilterMatched: s.filterMatched, ScoredChunks: queryScoredChunks(qc)})
		},
		Delta: func(stageCtx context.Context, text string) error {
			return s.event(stageCtx, "delta", QueryStreamDelta{Text: text})
		},
	}
	return s
}

// requestEnded reports whether the client is gone. Under a verified principal
// the request context also carries the credential deadline. Its expiry is not a
// disconnect, so the stream can still end with its bounded terminal error.
func (s *queryStream) requestEnded() error {
	err := s.r.Context().Err()
	if err != nil && s.qc.Authorization != nil && errors.Is(err, context.DeadlineExceeded) && s.qc.Authorization.Expired() {
		return nil
	}
	return err
}

func (s *queryStream) event(ctx context.Context, name string, value any) error {
	if err := s.requestEnded(); err != nil {
		return err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if name != "error" {
		if scopeErr := s.qc.CheckEvidenceScope(ctx); scopeErr != nil {
			return scopeErr
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// ctx can outlive the request, and the client can leave during the check.
	if endErr := s.requestEnded(); endErr != nil {
		return endErr
	}
	if !s.started {
		s.w.Header().Set("Content-Type", "text/event-stream")
		if s.qc.Authorization != nil {
			s.w.Header().Set("Cache-Control", "private, no-store")
		} else {
			s.w.Header().Set("Cache-Control", "no-cache")
		}
		s.w.Header().Set("X-Accel-Buffering", "no")
		setQueryLanguageHeaders(s.w.Header(), s.qc)
		s.w.WriteHeader(http.StatusOK)
		s.started = true
	}
	if _, err = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, data); err == nil {
		err = http.NewResponseController(s.w).Flush()
	}
	s.writeErr = err
	return err
}

// callerLeft reports whether the stream ended because its caller went away. It asks
// the context of the request, which ends a moment before the one of the query.
func (s *queryStream) callerLeft(code int, err error) bool {
	request := s.r.Context()
	return code == 0 && callerLeft(request, err) || errors.Is(err, s.writeErr) && answerLost(request, s.writeErr)
}

func (s *queryStream) finish(ctx context.Context, err error) {
	if err == nil {
		err = boundedFailure(s.done(), s.qc.Authorization)
		if err != nil && s.refused != nil {
			s.refused(ctx, err)
		}
	}
	if err != nil {
		if !s.started {
			writeQueryError(s.w, s.r, err)
			return
		}
		code, _, body := queryErrorResponse(err)
		noteQueryFailure(s.r, code, body.Error, s.writeErr)
		if s.callerLeft(code, err) { //nolint:contextcheck // It has to ask the request, not ctx.
			logQueryLeft(ctx, err)
			return
		}
		logQueryFailure(ctx, code, body, err)
		if s.writeErr != nil || s.requestEnded() != nil {
			return
		}
		if code == 0 {
			return
		}
		if writeErr := s.event(context.WithoutCancel(ctx), "error", body); writeErr != nil {
			slog.DebugContext(ctx, "write query stream error", "error", tracing.ErrorForTelemetry(ctx, writeErr))
		}
	}
}

func (s *queryStream) done() error {
	done := QueryStreamDone{
		FinishReason:     s.qc.FinishReason,
		TokenUsage:       s.qc.TokenUsage,
		ContextTokens:    s.qc.ContextTokens,
		CountMethod:      s.qc.CountMethod,
		ModelInputTokens: s.qc.ModelInputTokens,
		StageTimings:     s.qc.StageTimingsMS,
		EarlyExit:        s.qc.EarlyExit,
	}
	if s.qc.IncludeCitations {
		done.Citations = citationResponses(s.qc.Citations)
		done.CitationCoverage = (*CitationCoverage)(s.qc.CitationCoverage)
	}
	return s.event(s.ctx, "done", done)
}
