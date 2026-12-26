package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/stretchr/testify/require"
)

// generatorFunc is a model that streams from a function.
type generatorFunc func(context.Context, func(string) error) error

func (generatorFunc) Generate(context.Context, llm.Request) (*llm.Response, error) {
	return nil, errors.New("not used")
}

func (g generatorFunc) Stream(ctx context.Context, _ llm.Request, delta func(string) error) (*llm.Response, error) {
	if err := g(ctx, delta); err != nil {
		return nil, err
	}
	return &llm.Response{}, nil
}

type sentText struct {
	at   time.Duration
	text string
}

// streamRecorder notes when each text is sent. It writes sent without a lock, so
// the race detector finds two sends at the same time or a send after the answer.
type streamRecorder struct {
	start  time.Time
	sent   []sentText
	before func(ctx context.Context, n int) error
}

func (r *streamRecorder) delta(ctx context.Context, text string) error {
	if r.before != nil {
		if err := r.before(ctx, len(r.sent)+1); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.sent = append(r.sent, sentText{time.Since(r.start), text})
	return nil
}

func (r *streamRecorder) stream(ctx context.Context, model generatorFunc) error {
	r.start = time.Now()
	ambassador := &llm.Ambassador{}
	ambassador.SetGenerator(model)
	qc := &QueryContext{Stream: &QueryStream{Context: func(context.Context) error { return nil }, Delta: r.delta}}
	_, _, _, err := (&SynthesisStage{ambassador: ambassador}).converse(ctx, qc, llm.Request{}, false, false)
	return err
}

func say(delta func(string) error, texts ...string) error {
	for _, text := range texts {
		if err := delta(text); err != nil {
			return err
		}
	}
	return nil
}

func hang(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

const ms = time.Millisecond

func TestStreamedTextIsJoinedUntilTheIntervalIsOver(t *testing.T) {
	for name, tc := range map[string]struct {
		model generatorFunc
		want  []sentText
	}{
		"no text": {func(context.Context, func(string) error) error { return nil }, nil},
		"burst": {func(_ context.Context, delta func(string) error) error {
			return say(delta, "one ", "two ", "three")
		}, []sentText{{0, "one "}, {0, "two three"}}},
		"pause after a burst": {func(_ context.Context, delta func(string) error) error {
			err := say(delta, "one ", "two ", "three ")
			time.Sleep(time.Hour)
			return errors.Join(err, say(delta, "four ", "five"))
		}, []sentText{{0, "one "}, {50 * ms, "two three "}, {time.Hour, "four "}, {time.Hour, "five"}}},
		"steady text": {func(_ context.Context, delta func(string) error) error {
			for i := range 8 {
				if err := delta(fmt.Sprint(i)); err != nil {
					return err
				}
				time.Sleep(19 * ms)
			}
			return nil
		}, []sentText{{0, "0"}, {50 * ms, "12"}, {100 * ms, "345"}, {150 * ms, "67"}}},
		"slow text": {func(_ context.Context, delta func(string) error) error {
			for i := range 3 {
				if err := delta(fmt.Sprint(i)); err != nil {
					return err
				}
				time.Sleep(51 * ms)
			}
			return nil
		}, []sentText{{0, "0"}, {51 * ms, "1"}, {102 * ms, "2"}}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var r streamRecorder
				require.NoError(t, r.stream(t.Context(), tc.model))
				require.Equal(t, tc.want, r.sent)
			})
		})
	}
}

func TestStreamedTextKeepsItsOrderAndContent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r streamRecorder
		var want strings.Builder
		require.NoError(t, r.stream(t.Context(), func(_ context.Context, delta func(string) error) error {
			for i := range 2000 {
				text := fmt.Sprintf("%d ", i)
				want.WriteString(text)
				if err := delta(text); err != nil {
					return err
				}
				// The pauses hit every phase of the interval, also its exact end.
				time.Sleep(time.Duration(i*7%61) * ms)
			}
			return nil
		}))
		var got strings.Builder
		for i, sent := range r.sent {
			got.WriteString(sent.text)
			if i > 0 && i < len(r.sent)-1 {
				require.GreaterOrEqual(t, sent.at-r.sent[i-1].at, streamInterval)
			}
		}
		require.Equal(t, want.String(), got.String())
	})
}

func TestStreamedTextWaitsForNoFailure(t *testing.T) {
	failed := errors.New("model failed")
	refused := errors.New("refused")
	for name, tc := range map[string]struct {
		model  generatorFunc
		refuse int
		want   []sentText
		err    error
		after  time.Duration
	}{
		"the model fails with text that waits": {
			model: func(_ context.Context, delta func(string) error) error {
				return errors.Join(say(delta, "one ", "two"), failed)
			},
			want: []sentText{{0, "one "}, {0, "two"}}, err: failed,
		},
		"the first text is refused": {
			model:  func(_ context.Context, delta func(string) error) error { return say(delta, "one ", "two") },
			refuse: 1, err: refused,
		},
		"the text that waits is refused at the end": {
			model:  func(_ context.Context, delta func(string) error) error { return say(delta, "one ", "two") },
			refuse: 2, want: []sentText{{0, "one "}}, err: refused,
		},
		"the refusal comes before a failure of the model": {
			model: func(_ context.Context, delta func(string) error) error {
				return errors.Join(say(delta, "one ", "two"), failed)
			},
			refuse: 2, want: []sentText{{0, "one "}}, err: refused,
		},
		"a refusal ends the call of a silent model": {
			model: func(ctx context.Context, delta func(string) error) error {
				return errors.Join(say(delta, "one ", "two"), hang(ctx))
			},
			refuse: 2, want: []sentText{{0, "one "}}, err: refused, after: 50 * ms,
		},
		"a model that ignores the refusal sends nothing more": {
			model: func(_ context.Context, delta func(string) error) error {
				for range 5 {
					_ = delta("text")
					time.Sleep(30 * ms)
				}
				return nil
			},
			refuse: 2, want: []sentText{{0, "text"}}, err: refused, after: 150 * ms,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := streamRecorder{}
				refusals := 0
				r.before = func(_ context.Context, n int) error {
					if n == tc.refuse {
						refusals++
						return refused
					}
					return nil
				}
				require.ErrorIs(t, r.stream(t.Context(), tc.model), tc.err)
				require.Equal(t, tc.want, r.sent)
				require.Equal(t, tc.after, time.Since(r.start))
				require.LessOrEqual(t, refusals, 1, "nothing follows a refusal")
			})
		})
	}
}

func TestStreamedTextThatWaitsIsSentWhenTheTimeIsOver(t *testing.T) {
	for name, tc := range map[string]struct {
		timeout, check time.Duration
		want           []sentText
	}{
		"before the timer":          {30 * ms, 0, []sentText{{0, "one "}, {30 * ms, "two"}}},
		"with the timer":            {50 * ms, 0, []sentText{{0, "one "}, {50 * ms, "two"}}},
		"check within the interval": {60 * ms, 40 * ms, []sentText{{40 * ms, "one "}, {100 * ms, "two"}}},
		"check that hangs":          {30 * ms, time.Hour, []sentText{{0, "one "}}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
				defer cancel()
				r := streamRecorder{before: func(ctx context.Context, n int) error {
					if n == 1 && tc.check == time.Hour {
						return nil
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(tc.check):
						return nil
					}
				}}
				err := r.stream(ctx, func(ctx context.Context, delta func(string) error) error {
					return errors.Join(say(delta, "one ", "two"), hang(ctx))
				})
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, tc.want, r.sent)
				require.LessOrEqual(t, time.Since(r.start), tc.timeout+streamInterval)
			})
		})
	}
}

func TestStreamedTextThatDidNotWaitGetsNoMoreTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*ms)
		defer cancel()
		r := streamRecorder{before: func(ctx context.Context, _ int) error {
			<-ctx.Done()
			return ctx.Err()
		}}
		err := r.stream(ctx, func(_ context.Context, delta func(string) error) error { return delta("one") })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Empty(t, r.sent)
		require.Equal(t, 30*ms, time.Since(r.start))
	})
}

func TestStreamedTextDoesNotWaitAboveItsSizeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r streamRecorder
		half := strings.Repeat("a", maxWaitingText/2)
		require.NoError(t, r.stream(t.Context(), func(_ context.Context, delta func(string) error) error {
			err := say(delta, "one ", half, half, "two ")
			time.Sleep(time.Second)
			return errors.Join(err, delta("three"))
		}))
		require.Equal(t, []sentText{{0, "one "}, {0, half + half}, {50 * ms, "two "}, {time.Second, "three"}}, r.sent)
	})
}

func TestStreamedTextIsNotAcceptedAfterTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var r streamRecorder
		err := r.stream(ctx, func(_ context.Context, delta func(string) error) error {
			err := say(delta, "one ", "two ")
			cancel()
			return errors.Join(err, delta("three"))
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, []sentText{{0, "one "}, {0, "two "}}, r.sent)
	})
}

func TestSlowReaderHoldsTheModelBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := streamRecorder{before: func(context.Context, int) error {
			time.Sleep(time.Second)
			return nil
		}}
		var accepted []time.Duration
		require.NoError(t, r.stream(t.Context(), func(_ context.Context, delta func(string) error) error {
			for _, text := range []string{"one ", "two ", "three ", "four"} {
				if err := delta(text); err != nil {
					return err
				}
				accepted = append(accepted, time.Since(r.start))
				time.Sleep(60 * ms)
			}
			return nil
		}))
		require.Equal(t, []sentText{{time.Second, "one "}, {2060 * ms, "two "}, {3120 * ms, "three "}, {4180 * ms, "four"}}, r.sent)
		require.Equal(t, []time.Duration{time.Second, 2060 * ms, 3120 * ms, 4180 * ms}, accepted)
	})
	synctest.Test(t, func(t *testing.T) {
		r := streamRecorder{before: func(_ context.Context, n int) error {
			if n == 2 {
				time.Sleep(time.Second)
			}
			return nil
		}}
		require.NoError(t, r.stream(t.Context(), func(_ context.Context, delta func(string) error) error {
			err := say(delta, "one ", "two ")
			time.Sleep(60 * ms) // The timer sends the second text meanwhile.
			err = errors.Join(err, delta("three "))
			require.Equal(t, 1050*ms, time.Since(r.start), "the model waits for the event that is being written")
			return errors.Join(err, delta("four"))
		}))
		require.Equal(t, []sentText{{0, "one "}, {1050 * ms, "two "}, {1050 * ms, "three four"}}, r.sent)
	})
}

func TestStreamedAnswerWaitsForTheTimerThatSends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := streamRecorder{before: func(_ context.Context, n int) error {
			if n == 2 {
				time.Sleep(time.Second)
			}
			return nil
		}}
		require.NoError(t, r.stream(t.Context(), func(_ context.Context, delta func(string) error) error {
			err := say(delta, "one ", "two")
			time.Sleep(60 * ms)
			return err
		}))
		require.Equal(t, 1050*ms, time.Since(r.start))
		require.Equal(t, []sentText{{0, "one "}, {1050 * ms, "two"}}, r.sent)
	})
}

// The timer fires at the instant at which the model ends, so in some of the
// rounds it runs but has not sent yet.
func TestNoTimerSendsAfterTheAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for range 500 {
			var r streamRecorder
			require.Panics(t, func() {
				_ = r.stream(t.Context(), func(_ context.Context, delta func(string) error) error {
					_ = say(delta, "one ", "two")
					time.Sleep(streamInterval)
					panic("broken model")
				})
			})
			sent := len(r.sent)
			synctest.Wait()
			require.Len(t, r.sent, sent)
		}
	})
}

var errBrokenCheck = errors.New("broken check")

func breakCheck() { panic(errBrokenCheck) }

func TestPanicWhileStreamingReachesTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := streamRecorder{before: func(_ context.Context, n int) error {
			if n == 2 {
				breakCheck()
			}
			return nil
		}}
		defer func() {
			err, ok := recover().(error)
			require.True(t, ok)
			require.ErrorIs(t, err, errBrokenCheck)
			require.ErrorContains(t, err, "breakCheck", "the stack names the place of the panic")
			require.Equal(t, 50*ms, time.Since(r.start))
		}()
		_ = r.stream(t.Context(), func(ctx context.Context, delta func(string) error) error {
			return errors.Join(say(delta, "one ", "two"), hang(ctx))
		})
	})
	synctest.Test(t, func(t *testing.T) {
		var r streamRecorder
		require.PanicsWithValue(t, "broken model", func() {
			_ = r.stream(t.Context(), func(_ context.Context, delta func(string) error) error {
				_ = say(delta, "one ", "two")
				panic("broken model")
			})
		})
		time.Sleep(time.Second)
		require.Equal(t, []sentText{{0, "one "}}, r.sent, "no timer is left")
	})
}
