package postgres

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

type journaledAttempt struct {
	seq      int
	target   domain.ExternalWriterTarget
	reply    domain.ExternalWriterReply
	replied  bool
	replyCtx error
}

// fakeAttemptJournal stands in for the attempt and reply functions.
type fakeAttemptJournal struct {
	mu              sync.Mutex
	attempts        []*journaledAttempt
	registerErr     error
	registerApplied bool
	replyErr        error
	afterRegister   func()
	beforeReply     func(seq int)
	lastReplySeq    int
	inFlight        atomic.Int32
	overlapped      atomic.Bool
	replies         atomic.Int32
}

// write models one journal statement on a connection that carries one at a time.
func (f *fakeAttemptJournal) write() func() {
	if f.inFlight.Add(1) > 1 {
		f.overlapped.Store(true)
	}
	return func() { f.inFlight.Add(-1) }
}

func (f *fakeAttemptJournal) state() *externalWriterState {
	return &externalWriterState{
		register: func(_ context.Context, seq int, target domain.ExternalWriterTarget) error {
			defer f.write()()
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.registerErr != nil {
				if f.registerApplied {
					f.attempts = append(f.attempts, &journaledAttempt{seq: seq, target: target})
				}
				return f.registerErr
			}
			f.attempts = append(f.attempts, &journaledAttempt{seq: seq, target: target})
			if f.afterRegister != nil {
				f.afterRegister()
			}
			return nil
		},
		reply: func(ctx context.Context, seq int, _ string, reply domain.ExternalWriterReply) error {
			defer f.write()()
			f.replies.Add(1)
			f.mu.Lock()
			hook := f.beforeReply
			f.mu.Unlock()
			if hook != nil {
				hook(seq)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.lastReplySeq = seq
			if f.replyErr != nil {
				return f.replyErr
			}
			for _, attempt := range f.attempts {
				if attempt.seq == seq {
					attempt.reply, attempt.replied, attempt.replyCtx = reply, true, ctx.Err()
				}
			}
			return nil
		},
	}
}

func (f *fakeAttemptJournal) pending() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, attempt := range f.attempts {
		if !attempt.replied {
			count++
		}
	}
	return count
}

var testS3Target = domain.ExternalWriterTarget{Provider: domain.ExternalWriterProviderS3}

func replyOf(outcome domain.ExternalWriterOutcome) func(context.Context) (domain.ExternalWriterReply, error) {
	return func(context.Context) (domain.ExternalWriterReply, error) {
		return domain.ExternalWriterReply{Outcome: outcome}, nil
	}
}

func TestWriterAttemptClassification(t *testing.T) {
	for _, test := range []struct {
		name    string
		target  domain.ExternalWriterTarget
		outcome domain.ExternalWriterOutcome
		settled bool
		journal domain.ExternalWriterOutcome
	}{
		{"not sent", testWriterTarget, domain.ExternalWriterNotSent, true, domain.ExternalWriterNotSent},
		{"pinecone rejected", testWriterTarget, domain.ExternalWriterRejected, true, domain.ExternalWriterRejected},
		{"pinecone acknowledged", testWriterTarget, domain.ExternalWriterAcknowledged, false, domain.ExternalWriterAcknowledged},
		{"pinecone unconfirmed", testWriterTarget, domain.ExternalWriterUnconfirmed, false, domain.ExternalWriterUnconfirmed},
		{"s3 acknowledged", testS3Target, domain.ExternalWriterAcknowledged, true, domain.ExternalWriterAcknowledged},
		{"s3 rejected", testS3Target, domain.ExternalWriterRejected, true, domain.ExternalWriterRejected},
		{"s3 unconfirmed", testS3Target, domain.ExternalWriterUnconfirmed, false, domain.ExternalWriterUnconfirmed},
		{"no outcome", testS3Target, 0, false, domain.ExternalWriterUnconfirmed},
		{"unknown outcome", testS3Target, 99, false, domain.ExternalWriterUnconfirmed},
	} {
		t.Run(test.name, func(t *testing.T) {
			journal := new(fakeAttemptJournal)
			state := journal.state()
			require.NoError(t, state.dispatch(t.Context(), test.target, replyOf(test.outcome)))
			require.Len(t, journal.attempts, 1)
			require.True(t, journal.attempts[0].replied)
			require.Equal(t, test.journal, journal.attempts[0].reply.Outcome)
			require.Equal(t, test.settled, state.close())
		})
	}
}

func TestWriterAttemptsRecordRetries(t *testing.T) {
	journal := new(fakeAttemptJournal)
	state := journal.state()
	ctx := domain.WithExternalWriterDispatch(t.Context(), state.dispatch)
	lost := errors.New("reply lost")
	// A transport retry and a following fragment are each their own attempt.
	for _, test := range []struct {
		target domain.ExternalWriterTarget
		reply  domain.ExternalWriterReply
		err    error
	}{
		{testWriterTarget, domain.ExternalWriterReply{Outcome: domain.ExternalWriterUnconfirmed}, lost},
		{testWriterTarget, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestLSN: 7, HasLSN: true}, nil},
		{testS3Target, domain.ExternalWriterReply{Outcome: domain.ExternalWriterAcknowledged, RequestID: "ABC"}, nil},
	} {
		err := domain.DispatchExternalWriter(ctx, test.target, func(context.Context) (domain.ExternalWriterReply, error) {
			return test.reply, test.err
		})
		require.ErrorIs(t, err, test.err)
	}
	require.Len(t, journal.attempts, 3)
	for i, attempt := range journal.attempts {
		require.Equal(t, i+1, attempt.seq, "strictly increasing, gapless")
		require.True(t, attempt.replied)
	}
	require.Equal(t, uint64(7), journal.attempts[1].reply.RequestLSN)
	require.Equal(t, testS3Target, journal.attempts[2].target)
	require.False(t, state.close(), "the earlier unconfirmed attempt is never cleared by a later acknowledgement")
}

func TestWriterAttemptsConcurrentDispatch(t *testing.T) {
	const dispatches = 64
	journal := new(fakeAttemptJournal)
	state := journal.state()
	var wg sync.WaitGroup
	for range dispatches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			require.NoError(t, state.dispatch(t.Context(), testS3Target, replyOf(domain.ExternalWriterRejected)))
		}()
	}
	wg.Wait()
	var seqs []int
	for _, attempt := range journal.attempts {
		seqs = append(seqs, attempt.seq)
		require.True(t, attempt.replied)
	}
	slices.Sort(seqs)
	for i, seq := range seqs {
		require.Equal(t, i+1, seq, "every attempt has a distinct sequence number")
	}
	require.Len(t, seqs, dispatches)
	require.False(t, journal.overlapped.Load(), "journal writes never overlap on one connection")
	require.True(t, state.close())
}

func TestWriterAttemptRegistrationFailureFailsClosed(t *testing.T) {
	journal := &fakeAttemptJournal{registerErr: errors.New("registration commit unknown")}
	state := journal.state()
	sent := 0
	send := func(context.Context) (domain.ExternalWriterReply, error) {
		sent++
		return writerTestReply(true), nil
	}
	for range 2 {
		err := state.dispatch(t.Context(), testS3Target, send)
		require.ErrorIs(t, err, journal.registerErr)
	}
	// The failure is sticky: a later registration that would succeed is not tried.
	journal.mu.Lock()
	journal.registerErr = nil
	journal.mu.Unlock()
	require.Error(t, state.dispatch(t.Context(), testS3Target, send))
	require.Zero(t, sent)
	require.Empty(t, journal.attempts)
	require.False(t, state.close(), "the row stays")
}

func TestWriterAttemptReplyWriteFailure(t *testing.T) {
	journal := &fakeAttemptJournal{replyErr: errors.New("reply commit failed")}
	state := journal.state()
	// The provider's answer reaches the caller even though it cannot be recorded.
	require.NoError(t, state.dispatch(t.Context(), testS3Target, replyOf(domain.ExternalWriterRejected)))
	require.Equal(t, 1, journal.pending(), "the attempt stays pending")
	require.False(t, state.close(), "an attempt whose reply is not recorded keeps the row")
}

func TestWriterAttemptReplySurvivesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	journal := new(fakeAttemptJournal)
	state := journal.state()
	err := state.dispatch(ctx, testS3Target, func(ctx context.Context) (domain.ExternalWriterReply, error) {
		cancel()
		return domain.ExternalWriterReply{Outcome: domain.ExternalWriterUnconfirmed}, ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, journal.attempts[0].replied)
	require.NoError(t, journal.attempts[0].replyCtx, "the reply write does not inherit the cancellation")
	require.False(t, state.close())
}

func TestWriterAttemptCanceledAfterRegistrationIsNotSent(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	journal := new(fakeAttemptJournal)
	journal.afterRegister = cancel
	state := journal.state()
	err := state.dispatch(ctx, testS3Target, func(context.Context) (domain.ExternalWriterReply, error) {
		t.Fatal("a canceled attempt was sent")
		return domain.ExternalWriterReply{}, nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, journal.attempts, 1)
	require.Equal(t, domain.ExternalWriterNotSent, journal.attempts[0].reply.Outcome)
	require.True(t, state.close(), "a recorded attempt that never left settles")

	canceled := new(fakeAttemptJournal)
	require.ErrorIs(t, canceled.state().dispatch(ctx, testS3Target, replyOf(domain.ExternalWriterRejected)), context.Canceled)
	require.Empty(t, canceled.attempts, "a canceled context registers nothing")
}

func TestWriterAttemptPanicLeavesAttemptUnconfirmed(t *testing.T) {
	journal := new(fakeAttemptJournal)
	state := journal.state()
	require.Panics(t, func() {
		_ = state.dispatch(t.Context(), testS3Target, func(context.Context) (domain.ExternalWriterReply, error) {
			panic("provider client failed")
		})
	})
	require.Len(t, journal.attempts, 1)
	require.Equal(t, domain.ExternalWriterUnconfirmed, journal.attempts[0].reply.Outcome)
	require.False(t, state.close())
}

func TestWriterAttemptSequenceLimitFailsClosed(t *testing.T) {
	journal := new(fakeAttemptJournal)
	state := journal.state()
	state.seq = math.MaxInt32
	sent := 0
	send := func(context.Context) (domain.ExternalWriterReply, error) {
		sent++
		return writerTestReply(true), nil
	}
	err := state.dispatch(t.Context(), testS3Target, send)
	require.ErrorIs(t, err, ErrWriterOperationAttemptLimit)
	require.ErrorContains(t, err, "2147483647")
	require.Empty(t, journal.attempts, "register is not called once the sequence limit is reached")
	require.Zero(t, sent, "send is not called once the sequence limit is reached")

	// The limit error is sticky even on later dispatch calls.
	state.seq = 0
	err = state.dispatch(t.Context(), testS3Target, send)
	require.ErrorIs(t, err, ErrWriterOperationAttemptLimit)
	require.Empty(t, journal.attempts)
	require.Zero(t, sent)
	require.False(t, state.close(), "the row stays and is released")
	require.NoError(t, state.rejectUnsent(t.Context()))
	require.Zero(t, journal.replies.Load(), "attempt limit sends no registration and needs no rejection")

	// The final valid sequence number (MaxInt32) still registers; the next one refuses.
	edge := new(fakeAttemptJournal)
	edgeState := edge.state()
	edgeState.seq = math.MaxInt32 - 1
	require.NoError(t, edgeState.dispatch(t.Context(), testS3Target, replyOf(domain.ExternalWriterRejected)))
	require.Len(t, edge.attempts, 1)
	require.Equal(t, math.MaxInt32, edge.attempts[0].seq)
	err = edgeState.dispatch(t.Context(), testS3Target, send)
	require.ErrorIs(t, err, ErrWriterOperationAttemptLimit)
	require.Len(t, edge.attempts, 1)
	require.Zero(t, sent)
	require.False(t, edgeState.close())
	require.EqualValues(t, 1, edge.replies.Load())
	require.NoError(t, edgeState.rejectUnsent(t.Context()))
	require.EqualValues(t, 1, edge.replies.Load())
}

func TestWriterAttemptRejectsUnsentRegistration(t *testing.T) {
	regErr := errors.New("registration commit reply lost")
	journal := &fakeAttemptJournal{registerErr: regErr, registerApplied: true}
	state := journal.state()
	sent := 0
	send := func(context.Context) (domain.ExternalWriterReply, error) {
		sent++
		return writerTestReply(true), nil
	}
	err := state.dispatch(t.Context(), testWriterTarget, send)
	require.ErrorIs(t, err, regErr)
	require.ErrorContains(t, err, "confirm writer operation dispatch")
	require.Zero(t, sent)

	// A second dispatch must not issue another registration or overwrite unsent.
	err = state.dispatch(t.Context(), testS3Target, send)
	require.ErrorIs(t, err, regErr)
	require.ErrorContains(t, err, "confirm writer operation dispatch")
	require.Zero(t, sent)
	require.Len(t, journal.attempts, 1)
	require.Equal(t, 1, state.unsent)

	require.False(t, state.close())
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, state.rejectUnsent(canceledCtx))
	require.EqualValues(t, 1, journal.replies.Load())
	require.True(t, journal.attempts[0].replied)
	require.Equal(t, 1, journal.attempts[0].seq)
	require.Equal(t, domain.ExternalWriterNotSent, journal.attempts[0].reply.Outcome)
	require.NoError(t, journal.attempts[0].replyCtx, "unsent rejection does not inherit caller cancellation")
}

func TestWriterAttemptRejectUnsentWithoutRow(t *testing.T) {
	journal := &fakeAttemptJournal{registerErr: errors.New("registration aborted")}
	state := journal.state()
	err := state.dispatch(t.Context(), testS3Target, func(context.Context) (domain.ExternalWriterReply, error) {
		t.Fatal("failed registration must not send")
		return domain.ExternalWriterReply{}, nil
	})
	require.ErrorContains(t, err, "confirm writer operation dispatch")
	require.False(t, state.close())
	require.NoError(t, state.rejectUnsent(t.Context()))
	require.EqualValues(t, 1, journal.replies.Load())
	require.Equal(t, 1, journal.lastReplySeq)
	require.Empty(t, journal.attempts)
}

func TestWriterAttemptRejectUnsentInMarkMode(t *testing.T) {
	marks := 0
	state := &externalWriterState{
		mark: func(context.Context) error {
			marks++
			return errors.New("mark failed")
		},
	}
	err := state.dispatch(t.Context(), testWriterTarget, func(context.Context) (domain.ExternalWriterReply, error) {
		t.Fatal("failed mark must not send")
		return domain.ExternalWriterReply{}, nil
	})
	require.ErrorContains(t, err, "confirm writer operation dispatch")
	require.Equal(t, 1, marks)
	require.False(t, state.close())
	require.NoError(t, state.rejectUnsent(t.Context()))

	// Even if unsent were set without a reply callback, rejectUnsent is a no-op.
	state.unsent = 1
	require.NoError(t, state.rejectUnsent(t.Context()))
}

func TestWriterAttemptRejectUnsentSerializesJournal(t *testing.T) {
	journal := new(fakeAttemptJournal)
	state := journal.state()
	sendEntered := make(chan struct{})
	releaseSend := make(chan struct{})
	dispatchDone := make(chan error, 1)
	go func() {
		dispatchDone <- state.dispatch(t.Context(), testS3Target, func(context.Context) (domain.ExternalWriterReply, error) {
			close(sendEntered)
			<-releaseSend
			return domain.ExternalWriterReply{Outcome: domain.ExternalWriterRejected}, nil
		})
	}()
	<-sendEntered

	journal.mu.Lock()
	journal.registerErr = errors.New("registration commit unknown")
	journal.registerApplied = true
	journal.mu.Unlock()
	require.ErrorContains(t, state.dispatch(t.Context(), testWriterTarget, replyOf(domain.ExternalWriterRejected)), "confirm writer operation dispatch")

	journal.mu.Lock()
	journal.beforeReply = func(seq int) {
		if seq == 2 {
			close(releaseSend)
			time.Sleep(15 * time.Millisecond)
		}
	}
	journal.mu.Unlock()

	require.NoError(t, state.rejectUnsent(t.Context()))
	require.NoError(t, <-dispatchDone)
	require.False(t, journal.overlapped.Load(), "rejectUnsent and finish must serialize journal writes")
	require.EqualValues(t, 2, journal.replies.Load())
	require.Zero(t, journal.pending())
	require.Equal(t, domain.ExternalWriterNotSent, journal.attempts[1].reply.Outcome)
}

func TestWriterReleaseFailureSkipsRejection(t *testing.T) {
	journal := &fakeAttemptJournal{
		registerErr:     errors.New("registration commit unknown"),
		registerApplied: true,
	}
	state := journal.state()
	require.Error(t, state.dispatch(t.Context(), testS3Target, replyOf(domain.ExternalWriterRejected)))
	require.Equal(t, 1, state.unsent)
	require.False(t, state.close())

	wantReleaseErr := errors.New("release failed")
	releaseErr, rejectErr := state.releaseThenReject(t.Context(), func(context.Context) error {
		return wantReleaseErr
	})
	require.ErrorIs(t, releaseErr, wantReleaseErr)
	require.NoError(t, rejectErr)
	require.Zero(t, journal.replies.Load())
	require.Equal(t, 1, journal.pending(), "attempt stays pending when release fails")

	releaseErr, rejectErr = state.releaseThenReject(t.Context(), func(context.Context) error {
		return nil
	})
	require.NoError(t, releaseErr)
	require.NoError(t, rejectErr)
	require.EqualValues(t, 1, journal.replies.Load())
	require.Zero(t, journal.pending())
	require.Equal(t, domain.ExternalWriterNotSent, journal.attempts[0].reply.Outcome)
}

func TestWriterSQLUnknownKeepsReservationAndIsReported(t *testing.T) {
	journal := new(fakeAttemptJournal)
	state := journal.state()
	require.NoError(t, state.dispatch(t.Context(), testS3Target, replyOf(domain.ExternalWriterRejected)))
	require.False(t, state.sqlUnconfirmed())
	require.ErrorIs(t, observeWriterSQL(context.WithValue(t.Context(), writerSQLSettlementKey{}, state), context.DeadlineExceeded), context.DeadlineExceeded)
	require.True(t, state.sqlUnconfirmed())
	require.False(t, state.close(), "an unconfirmed SQL reply keeps the row")
}
