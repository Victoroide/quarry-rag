package worker

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

const (
	// firstRetryDelay and maxRetryDelay bound the wait between two attempts. It doubles in between.
	firstRetryDelay = 5 * time.Second
	maxRetryDelay   = 5 * time.Minute
	// maxTrialDelay bounds the wait between two trials of a service that is away.
	maxTrialDelay = time.Minute
	// outageLogInterval is the time between two lines about services that are away.
	outageLogInterval = 10 * time.Second
)

// service is a server that attempts need. While it is away, the documents whose next step needs it pause in
// this process, and the others continue. Every replica finds out for itself.
type service struct {
	name string
	// check sends one small request. Without it, the next documents show whether the service is back.
	check func(context.Context) error
	// checking holds one value while a worker checks.
	checking chan struct{}

	mu     sync.Mutex
	paused bool
	// since is the start of the pause, next the time of the next trial, and wait the time between the last two.
	since, next time.Time
	wait        time.Duration
	// missed is set when the last result of a service without a check was a miss.
	missed bool
	// answered is when the service was last known to be there.
	answered time.Time
	// announced is set when a line said that the documents wait.
	announced bool
}

// state tells whether the documents of the service pause, and whether they may be tried.
func (s *service) state() (paused, due bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused, !s.paused || !time.Now().Before(s.next)
}

// forget ends a pause whose trial nobody made for twice the longest wait of a document. No document waits here
// any more then: another replica completed it, or it was deleted. The next miss starts a pause at once.
func (s *service) forget() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.paused || s.check != nil || time.Since(s.next) < 2*maxRetryDelay {
		return false
	}
	s.paused = false
	return true
}

func (s *service) answeredSince(moment time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.answered.After(moment)
}

// beginCheck waits until no other worker checks the service, and returns false when ctx ends first.
func (s *service) beginCheck(ctx context.Context) bool {
	select {
	case s.checking <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *service) endCheck() { <-s.checking }

// ask sends small requests until two of three had the same result. One is not enough: a service that is there
// can lose a request, and one that is away can answer now and then.
func (s *service) ask(ctx context.Context) error {
	answers, misses := 0, 0
	for {
		err := s.check(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if outage.Away(err) {
			misses++
		} else {
			answers++
		}
		switch {
		case answers == 2:
			return nil
		case misses == 2:
			return err
		}
	}
}

// pause starts a pause, or doubles the wait after a trial. asked is the wait that the server asked for. Without a
// check, the first miss after an answer starts none, because it can be the only one.
func (s *service) pause(asked time.Duration) (paused, started bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	switch {
	case s.paused && now.Before(s.next):
		// The attempt began before the pause, or beside the trial that was counted.
		return true, false
	case !s.paused && s.check == nil && !s.missed:
		s.missed = true
		return false, false
	case !s.paused:
		s.paused, s.since, s.wait, s.announced = true, now, 0, false
		started = true
	}
	s.wait = min(max(2*s.wait, firstRetryDelay), maxTrialDelay)
	s.next = now.Add(max(s.wait, asked) + randomUpTo(time.Second))
	return true, started
}

// resume notes an answer and ends the pause. It returns how long that was.
func (s *service) resume() (length time.Duration, ended, announced bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	ended = s.paused
	s.paused, s.missed, s.answered = false, false, now
	return now.Sub(s.since), ended, ended && s.announced
}

// times returns the length of the pause and the time to the next trial, for a line that announces it.
func (s *service) times() (length, next time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.announced = true
	return time.Since(s.since), max(0, time.Until(s.next))
}

func randomUpTo(limit time.Duration) time.Duration {
	return time.Duration(rand.Int64N(int64(limit) + 1)) // #nosec G404 -- Retry jitter does not require cryptographic randomness.
}

// serverCheck is a stage or a text detection that can send one small request to its server.
type serverCheck interface {
	Check(context.Context) error
}

// needsDetection reports whether the next step of the job is text detection, as the claim does.
func needsDetection(job domain.Job) bool {
	if job.PDF != nil {
		return job.PDF.Coverage == domain.PDFPending
	}
	return job.Document.TextSource == "ocr_pending"
}

// scopedJobStore claims only the documents of a scope.
type scopedJobStore interface {
	ClaimJobInScope(context.Context, string, time.Duration, int, string, bool, bool, bool, domain.ClaimScope) (*domain.Job, error)
}

// claimAdmitted claims the next document that does not wait for a service. One that was accepted longer ago than the
// limit is claimed in any case: its attempts count, so it must not wait.
// The time returned with it is from before the claim.
func (w *Worker) claimAdmitted(ctx context.Context) (job *domain.Job, claimed time.Time, err error) {
	scope := domain.ClaimScope{MinAge: w.opts.OutageLimit}
	scope.Text = w.admits(ctx, &w.embedding) && w.admits(ctx, &w.storage)
	scope.Detection = w.opts.OCR != nil && w.admits(ctx, &w.detection)
	claimed = time.Now()
	if w.stopping() {
		return nil, claimed, nil
	}
	if scope.Text && (scope.Detection || w.opts.OCR == nil) {
		job, err = w.finishClaim(ctx, w.claim)
		return job, claimed, err
	}
	store, ok := w.store.(scopedJobStore)
	if !ok {
		return nil, claimed, nil
	}
	text, mixed, layout := w.ocrCapabilities()
	job, err = w.finishClaim(ctx, func(ctx context.Context) (*domain.Job, error) {
		return store.ClaimJobInScope(metrics.WithService(ctx, w.opts.Metrics), w.opts.Owner, w.opts.Lease, w.opts.MaxAttempts, w.opts.FixtureVectorIdentity, text, mixed, layout, scope)
	})
	return job, claimed, err
}

// finishClaim runs a claim that the end of ctx does not cut, because a cut claim can have stored its lease already and
// nobody would know its document. After the end of ctx the claim has stateTimeout left, and a document that it still
// returns is given back in the same time.
func (w *Worker) finishClaim(ctx context.Context, claim func(context.Context) (*domain.Job, error)) (*domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	claimCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() {
		limit := time.NewTimer(stateTimeout)
		defer limit.Stop()
		select {
		case <-limit.C:
			cancel()
		case <-claimCtx.Done():
		}
	})()
	job, err := claim(claimCtx)
	if job != nil && ctx.Err() != nil {
		releaseCtx := claimCtx
		if job.Tenant != "" {
			releaseCtx = tracing.WithRedactIdentifiers(claimCtx, true)
		}
		w.recordOutcome(releaseCtx, *job, "released", w.store.ReleaseJob(releaseCtx, *job), nil)
		return nil, err
	}
	return job, err
}

// admits reports whether documents that need s next may be claimed. When a trial is due, the check decides it.
func (w *Worker) admits(ctx context.Context, s *service) bool {
	if s.forget() {
		w.opts.Metrics.IngestPaused.Add(-1)
	}
	if paused, due := s.state(); !paused || !due || s.check == nil {
		return due
	}
	select {
	case s.checking <- struct{}{}:
		defer s.endCheck()
	default:
		return false
	}
	if paused, due := s.state(); !paused || !due {
		return due
	}
	return w.ask(ctx, s) == nil
}

// ask checks s and starts, prolongs or ends its pause. The caller began the check.
func (w *Worker) ask(ctx context.Context, s *service) error {
	// The check counts as a call of the model server, also for the alert that looks at these calls.
	ctx, cancel := w.untilStop(metrics.WithService(ctx, w.opts.Metrics))
	defer cancel()
	err := s.ask(ctx)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		w.pause(ctx, s, err)
		return err
	}
	w.resume(ctx, s)
	return nil
}

// untilStop returns a context that also ends when the worker stops.
func (w *Worker) untilStop(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-w.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// askBefore checks the server that a document needs next before the document is tried again. If the attempt then finds it
// away, the server was there a moment before, so the attempt counts: see missed.
func (w *Worker) askBefore(ctx context.Context, job domain.Job, s *service) error {
	if w.opts.OutageLimit <= 0 || s.check == nil || job.LastWait < firstRetryDelay || !s.beginCheck(ctx) {
		return nil
	}
	defer s.endCheck()
	if paused, _ := s.state(); paused || s.answeredSince(time.Now().Add(-firstRetryDelay)) {
		return nil
	}
	if err := w.ask(ctx, s); outage.Away(err) {
		return err
	}
	return nil
}

// verdict is what an attempt that found a service away says about it.
type verdict struct {
	// there means that the service answers other requests, so the error is one of the attempt.
	there bool
	// paused means that the documents of the service wait.
	paused bool
	// blamed means that the service was there after the attempt before this one of the same document. The document is
	// then the likely cause: it can make the service stop, or be too large for it.
	blamed bool
}

// missed finds out what the error of an attempt that was claimed at claimed says about s.
func (w *Worker) missed(ctx context.Context, s *service, job domain.Job, claimed time.Time, cause error) verdict {
	failed := time.Now()
	result := verdict{blamed: job.LastWait >= firstRetryDelay && s.answeredSince(claimed.Add(-job.LastWait))}
	if s.check == nil {
		result.paused = w.pause(ctx, s, cause)
		return result
	}
	if !s.beginCheck(ctx) {
		return result
	}
	defer s.endCheck()
	if paused, _ := s.state(); !paused {
		result.there = s.answeredSince(failed) || w.ask(ctx, s) == nil
	}
	result.paused, _ = s.state()
	return result
}

func (w *Worker) pause(ctx context.Context, s *service, cause error) bool {
	paused, started := s.pause(askedWait(cause))
	if started {
		w.opts.Metrics.IngestPaused.Add(1)
	}
	if paused {
		w.reportOutage(ctx, s, cause)
	}
	return paused
}

func (w *Worker) resume(ctx context.Context, s *service) {
	length, ended, announced := s.resume()
	if ended {
		w.opts.Metrics.IngestPaused.Add(-1)
	}
	if announced {
		slog.InfoContext(ctx, "ingestion continues, the server answers again", "server", s.name, "away_ms", length.Milliseconds())
	}
}

// outageLog limits the lines about services that are away.
type outageLog struct {
	mu   sync.Mutex
	last time.Time
}

func (l *outageLog) due() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if !l.last.IsZero() && now.Sub(l.last) < outageLogInterval {
		return false
	}
	l.last = now
	return true
}

// jobQueueStore counts the jobs of the queue.
type jobQueueStore interface {
	IngestJobQueue(context.Context) (metrics.JobQueue, error)
}

func (w *Worker) reportOutage(ctx context.Context, s *service, cause error) {
	if !w.outages.due() {
		return
	}
	length, next := s.times()
	attrs := []any{"server", s.name, "away_ms", length.Milliseconds(), "next_trial_ms", next.Milliseconds(), "error", tracing.ErrorForTelemetry(ctx, cause)}
	if store, ok := w.store.(jobQueueStore); ok {
		countCtx, cancel := context.WithTimeout(ctx, stateTimeout)
		defer cancel()
		if queue, err := store.IngestJobQueue(countCtx); err == nil {
			attrs = append([]any{"documents", queue.Pending + queue.Running}, attrs...)
		}
	}
	slog.WarnContext(ctx, "ingestion waits for a server that is away", attrs...)
}

// awayDelay is the wait after an attempt that found a service away. It doubles the last one. Up to half of it
// comes on top, so that documents which failed together are not tried together again and again. The cap holds with it.
func awayDelay(last time.Duration) time.Duration {
	delay := nextRetryDelay(last)
	if delay == maxRetryDelay {
		return delay - randomUpTo(delay/3)
	}
	return min(delay+randomUpTo(delay/2), maxRetryDelay)
}

func nextRetryDelay(last time.Duration) time.Duration {
	return min(max(2*last, firstRetryDelay), maxRetryDelay)
}

// serverAway reports whether err ended an attempt because a server is away. ctx is that of the attempt:
// when its own time ended, the error does not tell.
func (w *Worker) serverAway(ctx context.Context, err error) bool {
	return w.opts.OutageLimit > 0 && ctx.Err() == nil && !permanent(err) && outage.Away(err)
}

// askedWait is the wait that a provider asked for, up to maxThrottledDelay.
func askedWait(err error) time.Duration { return min(domain.ThrottledWait(err), maxThrottledDelay) }
