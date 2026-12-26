package pipeline

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/stretchr/testify/require"
)

// roomModel reads every prompt and needs a number of tokens for its answer. In a full
// window it ends the answer, or with shifts it goes on without the beginning of the
// prompt. With limit it ends every longer answer, whatever the window is.
type roomModel struct {
	window, needs, limit int
	shifts, silent       bool
	takes                time.Duration
	calls                []llm.Request
}

func (m *roomModel) Generate(ctx context.Context, r llm.Request) (*llm.Response, error) {
	return m.Stream(ctx, r, func(string) error { return nil })
}

func (m *roomModel) Stream(_ context.Context, r llm.Request, delta func(string) error) (*llm.Response, error) {
	m.calls = append(m.calls, r)
	time.Sleep(m.takes)
	in, out, room := promptTokens(r), m.needs, r.MaxTokens
	if !m.shifts {
		room = min(room, m.window-in)
	}
	if m.limit > 0 {
		room = min(room, m.limit)
	}
	result := &llm.Response{Text: "Answer [1].", StopReason: llm.StopEndTurn}
	if out > room {
		out = room
		result.Text, result.StopReason, result.EndedEarly = "Half", llm.StopMaxTokens, room < r.MaxTokens
		if m.silent {
			result.Text = ""
		}
	}
	result.Usage = &llm.Usage{InputTokens: int32(in), OutputTokens: int32(out)} //nolint:gosec // small counts of a test
	if result.Text == "" {
		return result, nil
	}
	return result, delta(result.Text)
}

// sent returns the number of excerpts in each call since the last time.
func (m *roomModel) sent() []int {
	sent := make([]int, 0, len(m.calls))
	for _, call := range m.calls {
		sent = append(sent, excerptsIn(call))
	}
	m.calls = nil
	return sent
}

// toldWindow is the window that a server names before and after an answer.
type toldWindow struct{ before, after int }

func (w toldWindow) ContextWindow(_ context.Context, _ string, answered bool) int {
	if answered {
		return w.after
	}
	return w.before
}

func roomStage(model *roomModel, windows llm.ContextWindower) *SynthesisStage {
	stage := longPromptStage(longPromptConfig(), model)
	if windows != nil {
		stage.ambassador.SetContextWindows(windows)
	}
	return stage
}

// The prompt of 4,000 excerpt tokens has about 4,370 tokens here, the one of 2,400 about 2,330.
const tightWindow = 4600

func TestAnAnswerWithoutRoomIsMadeAgainWithFewerExcerpts(t *testing.T) {
	for _, silent := range []bool{false, true} {
		warned := warnings(t)
		model := &roomModel{window: tightWindow, needs: 500, silent: silent}
		stage := roomStage(model, nil)
		qc := longQuery()
		require.NoError(t, stage.Run(t.Context(), qc))
		require.Equal(t, []int{8, 4}, model.sent())
		require.Equal(t, "Answer [1].", qc.FinalAnswer)
		require.Equal(t, "stop", qc.FinishReason)
		require.EqualValues(t, 500, qc.TokenUsage.OutputTokens)
		lines := warned()
		require.Len(t, lines, 1)
		for _, part := range []string{"had no room for the whole answer", "output_tokens=", "shortened_to=2400", "kept_for=1h0m0s", "remedy="} {
			require.Contains(t, lines[0], part)
		}
		require.NotContains(t, lines[0], "cut")
		require.NoError(t, stage.Run(t.Context(), longQuery()))
		require.Equal(t, []int{4}, model.sent(), "the next query is right at once")
		require.Empty(t, warned())
	}
}

func TestAStreamWithoutRoomChangesTheNextQueries(t *testing.T) {
	var events []string
	model := &roomModel{window: tightWindow, needs: 500}
	stage := roomStage(model, nil)
	for _, want := range []int{8, 4} {
		qc := longQuery()
		streamEvents(qc, &events)
		require.NoError(t, stage.Run(t.Context(), qc))
		require.Equal(t, []int{want}, model.sent(), "text that was sent cannot be taken back")
	}
	require.Equal(t, []string{"context of 8", "text", "context of 4", "text"}, events)

	// Without any text the stream can still get the shorter prompt.
	events = nil
	model.silent = true
	qc := longQuery()
	streamEvents(qc, &events)
	require.NoError(t, roomStage(model, nil).Run(t.Context(), qc))
	require.Equal(t, []string{"context of 4", "text"}, events)
}

func TestAnswersWithoutRoomDoNotProveAWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		model := &roomModel{window: tightWindow, needs: 500}
		stage := roomStage(model, nil)
		for range provenPrompts {
			require.NoError(t, stage.Run(t.Context(), longQuery()))
			require.Equal(t, []int{8, 4}, model.sent())
			time.Sleep(refusalMemory)
		}
		require.False(t, stage.longPrompts.proven("chat"))
	})
}

// A server with an output limit of its own looks like a small window, unless the window is
// known. It keeps the shorter prompts for the hour, so a refusal is not forgotten either.
func TestAnOutputLimitOfTheServerIsNoSmallWindowIfTheWindowIsKnown(t *testing.T) {
	model := &roomModel{window: 100_000, needs: 900, limit: 512}
	for _, tc := range []struct {
		windows     llm.ContextWindower
		first, next []int
	}{{nil, []int{8, 4}, []int{4}}, {toldWindow{100_000, 100_000}, []int{8}, []int{8}}} {
		stage := roomStage(model, tc.windows)
		require.NoError(t, stage.Run(t.Context(), longQuery()))
		require.Equal(t, tc.first, model.sent())
		for range 3 {
			require.NoError(t, stage.Run(t.Context(), longQuery()))
			require.Equal(t, tc.next, model.sent())
		}
	}
}

func TestAKnownSmallWindowGetsFewerExcerptsAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		window    int
		maxOutput int
		want      int
	}{
		{"4,096", 4096, 1024, 4},
		{"8,192", 8192, 1024, 8},
		{"8,192 with a long answer", 8192, 4096, 4},
		{"not known", 0, 1024, 8},
	} {
		for _, stream := range []bool{false, true} {
			warned := warnings(t)
			var events []string
			model := &roomModel{window: 100_000, needs: 100}
			stage := roomStage(model, toldWindow{tc.window, tc.window})
			stage.cfg.SynthesisMaxOutputTokens = tc.maxOutput
			for range 2 {
				qc := longQuery()
				if stream {
					streamEvents(qc, &events)
				}
				require.NoError(t, stage.Run(t.Context(), qc), tc.name)
				require.Equal(t, []int{tc.want}, model.sent(), tc.name)
			}
			lines := warned()
			if tc.want == 8 {
				require.Empty(t, lines, tc.name)
				continue
			}
			require.Len(t, lines, 1, tc.name)
			for _, part := range []string{"too small for the default", "context_window=", "needed=", "shortened_to=2400", fmt.Sprintf("answer_tokens=%d", tc.maxOutput), "remedy=", "model_id=chat"} {
				require.Contains(t, lines[0], part)
			}
		}
	}

	// A value that is set stays as it is.
	model := &roomModel{window: 100_000, needs: 100}
	stage := roomStage(model, toldWindow{4096, 4096})
	stage.cfg.SynthesisContextRepeatTokens = 0
	require.NoError(t, stage.Run(t.Context(), longQuery()))
	require.Equal(t, []int{8}, model.sent())
}

// Ollama drops the beginning of the prompt when the window is full, and goes on. Its counts
// look like those of a good answer, unless the window is known.
func TestAWindowThatMovedDuringTheAnswerIsNoticed(t *testing.T) {
	model := &roomModel{window: tightWindow, needs: 500, shifts: true}
	stage := roomStage(model, nil)
	require.NoError(t, stage.Run(t.Context(), longQuery()))
	require.Equal(t, []int{8}, model.sent(), "nothing shows it")

	stage = roomStage(model, toldWindow{0, tightWindow}) // The server did not answer in time before.
	require.NoError(t, stage.Run(t.Context(), longQuery()))
	require.Equal(t, []int{8, 4}, model.sent())
	require.NoError(t, stage.Run(t.Context(), longQuery()))
	require.Equal(t, []int{4}, model.sent())
}

// Both answers share SYNTHESIS_TIMEOUT. An answer that took most of it is not given up.
func TestAnAnswerWithoutRoomStaysWhenTimeIsShort(t *testing.T) {
	for takes, want := range map[time.Duration][]int{14 * time.Second: {8, 4}, 16 * time.Second: {8}} {
		synctest.Test(t, func(t *testing.T) {
			model := &roomModel{window: tightWindow, needs: 500, takes: takes}
			stage := roomStage(model, nil)
			qc := longQuery()
			require.NoError(t, stage.Run(t.Context(), qc))
			require.Equal(t, want, model.sent())
			require.Len(t, qc.Excerpts, want[len(want)-1])
			require.NoError(t, stage.Run(t.Context(), longQuery()))
			require.Equal(t, []int{4}, model.sent(), "the next query is right in any case")
		})
	}
}

// The first question after a start must not lose the beginning of its prompt, above all in
// a stream, which cannot take its text back.
func TestTheFirstQuestionToAModelThatIsNotLoadedGetsFewerExcerpts(t *testing.T) {
	for window, next := range map[int]int{4096: 4, 8192: 8} {
		warned := warnings(t)
		windows := &toldWindow{llm.WindowNotLoaded, window}
		model := &roomModel{window: window, needs: 500, shifts: true}
		stage := roomStage(model, windows)
		var events []string
		qc := longQuery()
		streamEvents(qc, &events)
		require.NoError(t, stage.Run(t.Context(), qc))
		require.Equal(t, []int{4}, model.sent())
		require.Equal(t, []string{"context of 4", "text"}, events)
		require.Empty(t, warned(), "the window can be large enough")

		windows.before = window
		require.NoError(t, stage.Run(t.Context(), longQuery()))
		require.Equal(t, []int{next}, model.sent())
	}
}

func TestTheReasonOfAnEmptyAnswerNamesTheWindow(t *testing.T) {
	model := &roomModel{window: 2500, needs: 500, silent: true}
	err := roomStage(model, nil).Run(t.Context(), longQuery())
	require.ErrorIs(t, err, ErrSynthesisEmpty)
	require.ErrorContains(t, err, "before the limit of 1024, as with a full context window")
}

// The shorter prompt can lose its beginning as well. The line about the small window must not
// hide that for ever, and each of the two comes once an hour.
func TestASmallWindowDoesNotHideAnAnswerWithoutRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		warned := warnings(t)
		model := &roomModel{window: 4096, needs: 2000, shifts: true}
		stage := roomStage(model, toldWindow{4096, 4096})
		stage.cfg.SynthesisMaxOutputTokens = 4096
		for range 2 {
			for range 3 {
				require.NoError(t, stage.Run(t.Context(), longQuery()))
			}
			require.Equal(t, []int{4, 4, 4}, model.sent())
			lines := warned()
			require.Len(t, lines, 2)
			require.Contains(t, lines[0], "too small for the default")
			require.Contains(t, lines[1], "had no room for the whole answer")
			require.Contains(t, lines[1], "excerpt_tokens=2400")
			time.Sleep(refusalMemory)
		}
	})
}

// Few excerpts give a short prompt from the start, which can lose its beginning as well.
func TestAShortPromptWithoutRoomIsNoticed(t *testing.T) {
	for repeatTokens, want := range map[int]int{2400: 1, 0: 0} { // 0: the limit is set, and nothing asks for the window
		warned := warnings(t)
		model := &roomModel{window: 4096, needs: 2500, shifts: true}
		stage := roomStage(model, toldWindow{4096, 4096})
		stage.cfg.SynthesisMaxOutputTokens, stage.cfg.SynthesisContextRepeatTokens = 4096, repeatTokens
		for range 2 {
			qc := longQuery()
			qc.RetrievedChunks = qc.RetrievedChunks[:4]
			require.NoError(t, stage.Run(t.Context(), qc))
		}
		require.Equal(t, []int{4, 4}, model.sent())
		lines := warned()
		require.Len(t, lines, want)
		if want > 0 {
			require.Contains(t, lines[0], "had no room for the whole answer")
		}
	}
}

func TestAnEmptyAnswerNamesAFullContextWindow(t *testing.T) {
	err := emptySynthesis(&llm.Response{StopReason: llm.StopContextExceeded}, 1024)
	require.ErrorIs(t, err, ErrSynthesisEmpty)
	require.ErrorContains(t, err, "the context window of the model was full")
}

// Bedrock names a full context window as the reason of a stop, with or without its counts.
func TestAFullContextWindowIsNoProofAndIsTriedAgain(t *testing.T) {
	for _, usage := range []*llm.Usage{nil, {InputTokens: 7000, OutputTokens: 1192}} {
		for _, stream := range []bool{false, true} {
			warned := warnings(t)
			model := &windowModel{window: 100_000}
			model.reply = func(_ context.Context, delta func(string) error) (*llm.Response, error) {
				if excerptsIn(model.calls[len(model.calls)-1]) == 4 {
					return &llm.Response{Text: "Answer [1].", StopReason: llm.StopEndTurn}, delta("Answer [1].")
				}
				return &llm.Response{Text: "Half", StopReason: llm.StopContextExceeded, Usage: usage}, delta("Half")
			}
			stage := longPromptStage(longPromptConfig(), model)
			var events []string
			qc := longQuery()
			want, reason := []int{8, 4}, "stop"
			if stream {
				streamEvents(qc, &events)
				want, reason = []int{8}, "context_exceeded" // The text was sent already.
			}
			require.NoError(t, stage.Run(t.Context(), qc))
			require.Equal(t, want, sentExcerpts(model))
			require.Equal(t, reason, qc.FinishReason)
			require.True(t, stage.longPrompts.refused("chat"))
			lines := warned()
			require.Len(t, lines, 1)
			require.Contains(t, lines[0], "had no room for the whole answer")
			require.Contains(t, lines[0], "kept_for=1h0m0s")

			model.calls = nil
			require.NoError(t, stage.Run(t.Context(), longQuery()))
			require.Equal(t, []int{4}, sentExcerpts(model))
		}
	}
}

// slowWindow takes its time to name the window after an answer.
type slowWindow struct {
	takes time.Duration
	asked int
}

func (w *slowWindow) ContextWindow(ctx context.Context, _ string, answered bool) int {
	if !answered {
		return llm.WindowNotLoaded
	}
	w.asked++
	select {
	case <-time.After(w.takes):
	case <-ctx.Done():
	}
	return 8192
}

// Asking for the window must not turn an answer that came in time into a timeout.
func TestTheWindowIsNotAskedForInTheLastSeconds(t *testing.T) {
	for takes, asked := range map[time.Duration]int{42 * time.Second: 1, 43 * time.Second: 0, 44500 * time.Millisecond: 0} {
		synctest.Test(t, func(t *testing.T) {
			windows := &slowWindow{takes: windowQuestion}
			stage := roomStage(&roomModel{window: 8192, needs: 500, takes: takes}, windows)
			var events []string
			qc := longQuery()
			streamEvents(qc, &events)
			require.NoError(t, stage.Run(t.Context(), qc), "an answer after %s", takes)
			require.Equal(t, []string{"context of 4", "text"}, events)
			require.Equal(t, asked, windows.asked, "an answer after %s", takes)
		})
	}
}
