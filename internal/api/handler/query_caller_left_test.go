package handler

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/stretchr/testify/require"
)

var errServiceStopping = errors.New("the service is stopping")

// queryEnding is how a query ends: what happens to the context of the request
// and which error the provider call returns.
type queryEnding struct {
	name string
	// end changes the request context while the provider call runs.
	end func(cancel context.CancelCauseFunc)
	// fail returns the error of the provider call. It receives the context of the call.
	fail  func(ctx context.Context) error
	level string
}

func queryEndings() []queryEnding {
	return []queryEnding{
		{"the caller left", func(cancel context.CancelCauseFunc) { cancel(nil) }, func(ctx context.Context) error { return ctx.Err() }, "INFO"},
		{"the caller left while a wrapped call failed", func(cancel context.CancelCauseFunc) { cancel(nil) }, func(ctx context.Context) error { return errors.Join(errors.New("call"), ctx.Err()) }, "INFO"},
		{"the service stopped", func(cancel context.CancelCauseFunc) { cancel(errServiceStopping) }, func(ctx context.Context) error { return ctx.Err() }, "ERROR"},
		{"a call was canceled by the service", func(context.CancelCauseFunc) {}, func(context.Context) error { return context.Canceled }, "ERROR"},
		{"the time limit of the query passed", func(context.CancelCauseFunc) {}, func(context.Context) error { return context.DeadlineExceeded }, "ERROR"},
		{"the provider failed", func(context.CancelCauseFunc) {}, func(context.Context) error { return domain.ErrModelFailed }, "ERROR"},
		{"the provider failed as the caller left", func(cancel context.CancelCauseFunc) { cancel(nil) }, func(context.Context) error { return domain.ErrModelFailed }, "ERROR"},
		{"the permission was refused", func(context.CancelCauseFunc) {}, func(context.Context) error { return domain.ErrReadDenied }, "INFO"},
	}
}

func TestACallerThatLeftIsNotLoggedAsAnError(t *testing.T) {
	for _, tc := range queryEndings() {
		t.Run("a complete answer: "+tc.name, func(t *testing.T) {
			logs := captureLeveledLogs(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			converse := deadlineConverser(func(callCtx context.Context) (*bedrockruntime.ConverseOutput, error) {
				tc.end(cancel)
				return nil, tc.fail(callCtx)
			})
			rec := httptest.NewRecorder()
			deadlineQueryHandler(deadlineQueryConfig(t), embedder.NewFakeEmbedder(256), converse)(rec, deadlineQueryRequest(ctx))
			require.Equal(t, []string{tc.level}, logLevels(t, logs), logs.String())
		})
		t.Run("a streamed answer: "+tc.name, func(t *testing.T) {
			logs := captureLeveledLogs(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			converse := &queryStreamConverser{call: func(callCtx context.Context, publish func(string) error) (*bedrockruntime.ConverseOutput, error) {
				if err := publish("partial"); err != nil {
					return nil, err
				}
				tc.end(cancel)
				return nil, tc.fail(callCtx)
			}}
			rec := httptest.NewRecorder()
			streamQueryHandler(streamQueryConfig(), true, converse)(rec, streamQueryRequest(ctx, `{"query":"archive","mode":"global"}`))
			require.Equal(t, []string{tc.level}, logLevels(t, logs), logs.String())
		})
	}
}

func TestACallerThatLeftWhileQueuedIsNotLoggedAsAnError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		end   func(cancel context.CancelCauseFunc)
		level string
	}{
		{"the caller left", func(cancel context.CancelCauseFunc) { cancel(nil) }, "INFO"},
		{"the service stopped", func(cancel context.CancelCauseFunc) { cancel(errServiceStopping) }, "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLeveledLogs(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			tc.end(cancel)
			rec := httptest.NewRecorder()
			deadlineQueryHandler(deadlineQueryConfig(t), embedder.NewFakeEmbedder(256), deadlineConverser(func(context.Context) (*bedrockruntime.ConverseOutput, error) {
				t.Error("a request that ended before admission reached the provider")
				return nil, nil
			}))(rec, deadlineQueryRequest(ctx))
			require.Equal(t, []string{tc.level}, logLevels(t, logs), logs.String())
		})
	}
}
