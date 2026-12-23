package pipeline

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

const (
	// streamInterval is the shortest pause between two events with answer text. The
	// evidence check precedes every event, so fewer events need fewer checks.
	streamInterval = 50 * time.Millisecond
	// maxWaitingText is the size in bytes at which text stops waiting. Clients
	// bound the size of an event.
	maxWaitingText = 64 << 10
)

var errStreamPanicked = errors.New("pipeline: stream callback panicked")

// streamJoiner joins text that arrives less than streamInterval after the last
// event. The first text goes out at once. A timer sends text that waits, so a
// silent model does not hold it back.
//
// Whoever holds turn owns the fields below it and is the only one that sends.
type streamJoiner struct {
	delta     func(context.Context, string) error
	stopModel context.CancelFunc
	timers    sync.WaitGroup

	turn     chan struct{}
	text     strings.Builder
	waited   bool        // Whether some of text waited.
	timer    *time.Timer // Set while text waits for it.
	last     time.Time
	failed   error
	panicked *timerPanic
}

// timerPanic keeps the stack of a panic in the timer. The stack of the request,
// where the panic is repeated, does not show its place.
type timerPanic struct {
	value any
	stack []byte
}

func (p *timerPanic) Error() string { return fmt.Sprintf("%v\n\n%s", p.value, p.stack) }

func (p *timerPanic) Unwrap() error {
	err, _ := p.value.(error)
	return err
}

func newStreamJoiner(stopModel context.CancelFunc, delta func(context.Context, string) error) *streamJoiner {
	return &streamJoiner{stopModel: stopModel, delta: delta, turn: make(chan struct{}, 1)}
}

func (j *streamJoiner) lock()   { j.turn <- struct{}{} }
func (j *streamJoiner) unlock() { <-j.turn }

// add takes the next text of the model. It blocks while an event is being
// written, so a slow reader slows the model down.
func (j *streamJoiner) add(ctx context.Context, text string) error {
	j.lock()
	defer j.unlock()
	if j.failed != nil {
		return j.failed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	j.text.WriteString(text)
	if j.text.Len() < maxWaitingText {
		if j.timer != nil {
			return nil
		}
		if wait := streamInterval - time.Since(j.last); !j.last.IsZero() && wait > 0 {
			j.waited = true
			j.timers.Add(1)
			j.timer = time.AfterFunc(wait, func() { j.expire(ctx) })
			return nil
		}
	}
	j.cancelTimer()
	j.send(ctx)
	return j.failed
}

// expire sends the text that waited. The model may be silent, so a failure ends
// its call. finish repeats a panic where the request can recover from it.
func (j *streamJoiner) expire(ctx context.Context) {
	defer j.timers.Done()
	j.lock()
	defer j.unlock()
	j.timer = nil
	defer func() {
		if value := recover(); value != nil {
			j.panicked = &timerPanic{value: value, stack: debug.Stack()}
			j.failed = errStreamPanicked
		}
		if j.failed != nil {
			j.stopModel()
		}
	}()
	j.send(ctx)
}

// finish sends the text that still waits and returns the outcome of the answer.
// A failed send comes first, because its text arrived before the model ended.
func (j *streamJoiner) finish(ctx context.Context, err error) error {
	j.stopTimer()
	if j.panicked != nil {
		panic(j.panicked)
	}
	j.send(ctx)
	if j.failed != nil {
		return j.failed
	}
	return err
}

// stopTimer returns when no timer can send any more. It does not send the text
// that waits.
func (j *streamJoiner) stopTimer() {
	j.lock()
	j.cancelTimer()
	j.unlock()
	j.timers.Wait()
}

// cancelTimer leaves a timer that already runs, which then clears itself.
func (j *streamJoiner) cancelTimer() {
	if j.timer != nil && j.timer.Stop() {
		j.timer = nil
		j.timers.Done()
	}
}

// send sends the text, if any. add accepts no text after a failed send, so
// nothing follows it.
func (j *streamJoiner) send(ctx context.Context) {
	if j.text.Len() == 0 {
		return
	}
	text, waited := j.text.String(), j.waited
	j.text.Reset()
	j.waited = false
	if waited {
		j.failed = j.sendLate(ctx, text)
	} else {
		j.failed = j.delta(ctx, text)
	}
	j.last = time.Now()
}

// sendLate sends text that waited. If the request ends before the text is sent,
// the text gets back the time that it can have waited.
func (j *streamJoiner) sendLate(ctx context.Context, text string) error {
	late, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var limit sync.WaitGroup
	limit.Go(func() {
		select {
		case <-late.Done():
			return
		case <-ctx.Done():
		}
		select {
		case <-late.Done():
		case <-time.After(streamInterval):
			cancel()
		}
	})
	defer limit.Wait()
	defer cancel()
	err := j.delta(late, text)
	if late.Err() != nil && errors.Is(err, context.Canceled) {
		return ctx.Err()
	}
	return err
}
