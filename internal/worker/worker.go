// Package worker processes durable ingestion jobs under renewable leases.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/ocr"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Options bounds parallel processing, retries, and lease lifetimes.
type Options struct {
	FixtureVectorIdentity           string
	HostedVectorManifest            bool
	Workers, MaxAttempts            int
	Lease, JobTimeout, PollInterval time.Duration
	// OutageLimit is how long after its acceptance the attempts of a document do not count when they end
	// because a server is away. With zero every attempt counts.
	OutageLimit time.Duration
	Owner       string
	Metrics     *metrics.Service
	OCR         TextExtractor
	// OCRConcurrency is the number of scans that are read at once. With zero every worker can read one.
	OCRConcurrency  int
	RedactTelemetry bool
}

// TextExtractor detects the text of a claimed scan. It finds the file of the scan itself. When it also has the method
// Check of serverCheck, the worker asks its server before it counts an attempt that found it away.
type TextExtractor interface {
	Extract(context.Context, domain.Job) (string, error)
}

// maxThrottledDelay bounds the wait a provider can ask for between two attempts. When
// it asks for more, such as a daily quota, one attempt is made each hour.
const maxThrottledDelay = time.Hour

var errLeaseLost = errors.New("ingestion lease lost")
var errShutdown = errors.New("ingestion shutdown")

// stateTimeout bounds one change of a job or a cleanup task in the store.
const stateTimeout = 5 * time.Second

// firstCheckWait is the wait after the first failed ownership check. It doubles up to stateTimeout.
const firstCheckWait = 250 * time.Millisecond

// waitingJobsInterval is the time between two reports of jobs that wait for a worker with OCR.
const waitingJobsInterval = 10 * time.Minute

// lease is the time in which this process may work on a job or a cleanup task that it claimed.
//
// Its end is counted on the monotonic clock of this process, from before the last call that
// PostgreSQL confirmed. PostgreSQL counts the same duration from a later moment, on its own clock, so
// the work stops first while both clocks run normally, also when they show different times. When a
// clock jumps or stops, two workers can overlap. The lease token and the lease checks in PostgreSQL
// then still refuse the writes of the old one.
type lease struct {
	cancel context.CancelCauseFunc
	length time.Duration
	done   chan struct{}

	mu     sync.Mutex
	end    time.Time
	expiry *time.Timer
	// renewed is when the last confirmed renewal started.
	renewed time.Time
	// failure is why the lease was not renewed since its last confirmation.
	failure error
}

// holdLease renews a lease of the given length, claimed by a call that started at claimed, until drop
// is called. The returned context is for the work under the lease. It ends with errLeaseLost when the
// lease ends or belongs to another owner.
// report receives the first error of each series of failed renewals.
func holdLease(parent context.Context, length time.Duration, claimed time.Time, renew func(context.Context) (bool, error), report func(context.Context, error)) (context.Context, *lease) {
	ctx, cancel := context.WithCancelCause(parent)
	l := &lease{cancel: cancel, length: length, done: make(chan struct{})}
	l.end = l.endOf(claimed)
	l.expiry = time.AfterFunc(time.Until(l.end), l.expire)
	if l.over() {
		l.expire()
	}
	go l.keep(ctx, claimed, renew, report)
	return ctx, l
}

// endOf returns when work must stop under a lease confirmed by a call that started at confirmed. One
// percent is left for a late timer and for clocks that do not run at the same speed.
func (l *lease) endOf(confirmed time.Time) time.Time {
	return confirmed.Add(l.length - l.length/100)
}

// keep renews the lease every third of its length. An error says nothing about the lease, which stays
// valid until its end, so the renewal is repeated every twelfth of the length.
func (l *lease) keep(ctx context.Context, confirmed time.Time, renew func(context.Context) (bool, error), report func(context.Context, error)) {
	defer close(l.done)
	next := time.NewTimer(time.Until(confirmed.Add(l.length / 3)))
	defer next.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-next.C:
		}
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		// A quarter of the time left bounds a stalled call, so that several more can follow. Each of them can use
		// up one connection of the pool whose server no longer answers.
		owned, err := l.call(ctx, max(l.left()/4, l.length/12), renew)
		if err == nil && !owned {
			l.lose(domain.ErrJobNotOwned)
			return
		}
		if err == nil && !l.extend(started) {
			err = errLeaseLost
		}
		wait := l.length / 3
		if err != nil {
			wait = l.length / 12
			l.fail(err)
			// A renewal cut short because the work is done did not fail.
			if !failing && (ctx.Err() == nil || l.over()) {
				report(ctx, err)
			}
		}
		failing = err != nil
		next.Reset(time.Until(started.Add(wait)))
	}
}

// call makes one renewal. It takes no longer than limit and never runs past the end of the lease.
func (l *lease) call(ctx context.Context, limit time.Duration, renew func(context.Context) (bool, error)) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, min(l.left(), limit))
	defer cancel()
	return renew(ctx)
}

// left returns the time until the end of the lease.
func (l *lease) left() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return time.Until(l.end)
}

// extend moves the end after a renewal that started at confirmed. An answer that arrives after the
// lease ended does not bring it back, because the work has already stopped.
func (l *lease) extend(confirmed time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !time.Now().Before(l.end) || !l.expiry.Stop() {
		return false
	}
	l.end = l.endOf(confirmed)
	l.renewed = confirmed
	l.failure = nil
	l.expiry.Reset(time.Until(l.end))
	return true
}

// renewedSince reports whether a renewal that started at moment or later was confirmed.
func (l *lease) renewedSince(moment time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.renewed.Before(moment)
}

// fail keeps the error of a renewal. One that comes after the end did not cause it.
func (l *lease) fail(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Now().Before(l.end) {
		l.failure = err
	}
}

func (l *lease) expire() { l.lose(nil) }

// lose ends the lease now. A nil reason keeps the error of the last renewal as the reason.
func (l *lease) lose(reason error) {
	l.mu.Lock()
	l.end = time.Time{}
	if reason != nil {
		l.failure = reason
	}
	l.mu.Unlock()
	l.cancel(errLeaseLost)
}

// ending returns the level to log the end of the lease at, and why it ended. A job that is no longer owned is a
// warning, because the deletion of its document has the same effect.
func (l *lease) ending() (slog.Level, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.failure == nil:
		return slog.LevelError, errLeaseLost
	case errors.Is(l.failure, domain.ErrJobNotOwned):
		return slog.LevelWarn, l.failure
	default:
		return slog.LevelError, l.failure
	}
}

// over reports whether the lease has ended or was lost. It reads the clock, so it also holds after a
// shutdown has stopped the renewals.
func (l *lease) over() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !time.Now().Before(l.end)
}

// stateContext returns the context of one state change. It outlives a canceled parent, but not the
// lease.
func (l *lease) stateContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), min(l.left(), stateTimeout))
}

// drop stops the renewals and waits for the last one to return.
func (l *lease) drop() {
	l.expiry.Stop()
	l.cancel(nil)
	<-l.done
}

// Worker claims and processes persisted ingestion jobs.
type Worker struct {
	store            domain.JobStore
	stages           []pipeline.Stage
	vectors          domain.VectorDeleter
	opts             Options
	wake, stop       chan struct{}
	wg               sync.WaitGroup
	mu               sync.Mutex
	cancel           context.CancelCauseFunc
	started, stopped bool
	claims           claimLog
	outages          outageLog
	keptChecked      atomic.Int64 // when tidyEmbeddings last looked, in nanoseconds
	// Text detection is the next step of a scan. Embedding and then storage, which is the vector store with
	// PostgreSQL, are those of every other document.
	detection, embedding, storage service

	// places limits the scans that are read at once, turns alternates between scans and other documents, and requests
	// counts the requests for scans, which can outlive their attempts until the service stops.
	places   chan struct{}
	turns    atomic.Uint64
	requests sync.WaitGroup
}

// New constructs a durable ingestion processor.
func New(store domain.JobStore, stages []pipeline.Stage, vectors domain.VectorDeleter, opts Options) *Worker {
	if _, transactional := vectors.(domain.TransactionalVectorStore); transactional {
		vectors = nil
	}
	if opts.Metrics == nil {
		opts.Metrics = metrics.Default
	}
	if opts.Workers < 1 {
		opts.Workers = 2
	}
	if opts.MaxAttempts < 1 {
		opts.MaxAttempts = 5
	}
	if opts.Lease <= 0 {
		opts.Lease = 2 * time.Minute
	}
	if opts.JobTimeout <= 0 {
		opts.JobTimeout = 15 * time.Minute
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = time.Second
	}
	w := &Worker{store: store, stages: stages, vectors: vectors, opts: opts, wake: make(chan struct{}, 1), stop: make(chan struct{})}
	w.detection.name, w.embedding.name, w.storage.name = "text_detection", "embedding", "storage"
	for _, stage := range stages {
		if embedding, ok := stage.(serverCheck); ok {
			w.embedding.check, w.embedding.checking = embedding.Check, make(chan struct{}, 1)
		}
	}
	if detection, ok := opts.OCR.(serverCheck); ok {
		w.detection.check, w.detection.checking = detection.Check, make(chan struct{}, 1)
	}
	if opts.OCR != nil && opts.OCRConcurrency > 0 {
		w.places = make(chan struct{}, opts.OCRConcurrency)
	}
	return w
}

// Notify wakes a claim loop; polling also discovers work accepted by other replicas.
func (w *Worker) Notify() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Start launches the configured number of claim loops once.
func (w *Worker) Start(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started || w.stopped {
		return
	}
	w.started = true
	if w.opts.RedactTelemetry {
		ctx = tracing.WithRedactIdentifiers(ctx, true)
		ctx = tracing.WithContentCapture(ctx, false)
	}
	jobCtx, cancel := context.WithCancelCause(ctx)
	w.cancel = cancel
	if store, ok := w.store.(scanCleaner); ok {
		w.wg.Go(func() { w.cleanScans(jobCtx, store) })
	}
	for range w.opts.Workers {
		w.wg.Go(func() { w.loop(jobCtx) })
	}
	store, ok := w.store.(waitingJobsStore)
	if text, mixed, layout := w.ocrCapabilities(); ok && (!text || !mixed || !layout) {
		w.wg.Go(func() {
			w.reportWaitingJobs(jobCtx, func(ctx context.Context) (int64, error) {
				return store.CountJobsWaitingForOCR(ctx, text, mixed, layout)
			})
		})
	}
}

// waitingJobsStore counts the queued jobs that a worker with the given capabilities skips.
type waitingJobsStore interface {
	CountJobsWaitingForOCR(ctx context.Context, text, mixed, layout bool) (int64, error)
}

// reportWaitingJobs warns about the jobs that this worker skips, at the start and then at each
// interval while there are any. Without it, nothing tells why their documents stay in processing.
func (w *Worker) reportWaitingJobs(ctx context.Context, count func(context.Context) (int64, error)) {
	ticker := time.NewTicker(waitingJobsInterval)
	defer ticker.Stop()
	for {
		countCtx, cancel := context.WithTimeout(ctx, stateTimeout)
		jobs, err := count(countCtx)
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			slog.WarnContext(ctx, "count ingestion jobs that wait for OCR", "error", tracing.ErrorForTelemetry(ctx, err))
		case jobs > 0:
			slog.WarnContext(ctx, "ingestion jobs wait for a worker with OCR", "jobs", jobs)
		}
		select {
		case <-w.stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) loop(ctx context.Context) {
	ticker := time.NewTicker(w.opts.PollInterval)
	defer ticker.Stop()
	for {
		for {
			select {
			case <-w.stop:
				return
			case <-ctx.Done():
				return
			default:
			}
			w.tidyEmbeddings(ctx)
			job, claimed, seat, err := w.claimNext(ctx)
			if err != nil {
				w.claims.failed(ctx, err)
				break
			}
			w.claims.worked(ctx)
			if job == nil {
				break
			}
			w.processClaimed(withPlace(ctx, seat), *job, claimed)
			seat.leave()
		}
		select {
		case <-w.stop:
			return
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-ticker.C:
		}
	}
}

// ocrCapabilities tells which jobs the configured OCR can run: whole scans, mixed PDFs and layout PDFs.
func (w *Worker) ocrCapabilities() (text, mixed, layout bool) {
	_, mixed = w.opts.OCR.(pdfDetector)
	_, layout = w.opts.OCR.(pdfAnalyzer)
	return w.opts.OCR != nil, mixed, layout
}

func (w *Worker) claim(ctx context.Context) (*domain.Job, error) {
	ctx = metrics.WithService(ctx, w.opts.Metrics) // The store counts the leases that ended without a result.
	hasOCR, hasDetector, hasAnalyzer := w.ocrCapabilities()
	if store, ok := w.store.(interface {
		ClaimPDFProfilesForFixtureStore(context.Context, string, time.Duration, int, string, bool, bool, bool) (*domain.Job, error)
	}); ok {
		return store.ClaimPDFProfilesForFixtureStore(ctx, w.opts.Owner, w.opts.Lease, w.opts.MaxAttempts, w.opts.FixtureVectorIdentity, hasOCR, hasDetector, hasAnalyzer)
	}
	if hasDetector {
		if store, ok := w.store.(interface {
			ClaimPDFJobForFixtureStore(context.Context, string, time.Duration, int, string) (*domain.Job, error)
		}); ok {
			return store.ClaimPDFJobForFixtureStore(ctx, w.opts.Owner, w.opts.Lease, w.opts.MaxAttempts, w.opts.FixtureVectorIdentity)
		}
		if store, ok := w.store.(interface {
			ClaimPDFJob(context.Context, string, time.Duration, int) (*domain.Job, error)
		}); ok {
			return store.ClaimPDFJob(ctx, w.opts.Owner, w.opts.Lease, w.opts.MaxAttempts)
		}
	}
	if store, ok := w.store.(domain.FixtureJobStore); ok {
		return store.ClaimJobForFixtureStore(ctx, w.opts.Owner, w.opts.Lease, w.opts.MaxAttempts, w.opts.FixtureVectorIdentity)
	}
	return w.store.ClaimJob(ctx, w.opts.Owner, w.opts.Lease, w.opts.MaxAttempts)
}

// Shutdown waits for current jobs to finish.
func (w *Worker) Shutdown() { _ = w.ShutdownContext(context.Background()) }

// ShutdownContext stops claiming and releases unfinished leases at the deadline.
func (w *Worker) ShutdownContext(ctx context.Context) error {
	w.mu.Lock()
	if !w.stopped {
		w.stopped = true
		close(w.stop)
	}
	cancel := w.cancel
	w.mu.Unlock()
	done := make(chan struct{})
	go func() { w.wg.Wait(); close(done) }()
	select {
	case <-done:
		if cancel != nil {
			cancel(errShutdown)
		}
		w.requests.Wait()
		return nil
	case <-ctx.Done():
		if cancel != nil {
			cancel(errShutdown)
		}
		<-done
		w.requests.Wait()
		return ctx.Err()
	}
}

var manifestRevisionNamespace = uuid.MustParse("c3d59c98-994f-46b0-9f5c-0c4a12437a10")

func (w *Worker) hostedManifestEnabled() bool {
	if !w.opts.HostedVectorManifest {
		return false
	}
	_, transactional := w.vectors.(domain.TransactionalVectorStore)
	return !transactional
}

func revisionIDForAttempt(job domain.Job, owner string) string {
	if job.RevisionID != "" {
		return job.RevisionID
	}
	token := owner
	if job.LeaseToken != "" {
		token = job.LeaseToken
	}
	seed := fmt.Sprintf("%s\x00%s\x00%d\x00%s", job.Document.ID, job.Incarnation, job.Attempts, token)
	return uuid.NewSHA1(manifestRevisionNamespace, []byte(seed)).String()
}

func persistAttemptManifest(ctx context.Context, ms domain.VectorManifestStore, job domain.Job, chunks []domain.Chunk) error {
	vectorIDs := make([]string, len(chunks))
	chunkIDs := make([]string, len(chunks))
	for i, ch := range chunks {
		vectorIDs[i] = ch.VectorID
		if vectorIDs[i] == "" {
			vectorIDs[i] = domain.FormatRevisionVectorID(job.Document.ID, job.RevisionID, ch.Index)
		}
		chunkIDs[i] = string(ch.ID)
	}
	return ms.PersistVectorManifest(ctx, job, domain.VectorManifest{
		RevisionID:  job.RevisionID,
		DocumentID:  job.Document.ID,
		Incarnation: job.Incarnation,
		Attempt:     job.Attempts,
		LeaseToken:  job.LeaseToken,
		Collection:  job.Collection,
		IDPrefix:    domain.RevisionVectorPrefix(job.Document.ID, job.RevisionID),
		VectorIDs:   vectorIDs,
		ChunkIDs:    chunkIDs,
	})
}

// processClaimed runs one attempt. The lease is counted from claimed, the time before the claim was sent.
func (w *Worker) processClaimed(parent context.Context, job domain.Job, claimed time.Time) {
	if w.hostedManifestEnabled() {
		job.RevisionID = revisionIDForAttempt(job, w.opts.Owner)
	}
	redact := tracing.RedactIdentifiers(parent) || w.opts.RedactTelemetry || job.Tenant != ""
	attrs := []attribute.KeyValue{attribute.String(tracing.LangSmithKind, "chain"), attribute.Int("quarry.job.attempt", job.Attempts)}
	if !redact {
		attrs = append(tracing.DocumentAttributes(string(job.Document.ID)), attrs...)
	} else {
		parent = tracing.WithRedactIdentifiers(parent, true)
		parent = tracing.WithContentCapture(parent, false)
	}
	parent, span := otel.Tracer("github.com/Victoroide/quarry-rag/internal/worker").Start(parent, "ingest.job", trace.WithNewRoot(), trace.WithAttributes(attrs...))
	defer span.End()
	parent = metrics.WithService(parent, w.opts.Metrics)
	leaseCtx, held := holdLease(parent, w.opts.Lease, claimed, func(ctx context.Context) (bool, error) {
		return w.store.HeartbeatJob(ctx, job, w.opts.Lease)
	}, func(ctx context.Context, err error) {
		attrs := []any{"error", tracing.ErrorForTelemetry(ctx, err)}
		if !redact {
			attrs = append(attrs, "document_id", job.Document.ID)
		}
		slog.WarnContext(ctx, "renew ingestion lease", attrs...)
	})
	defer held.drop()
	ctx, stop := context.WithTimeout(leaseCtx, w.opts.JobTimeout)
	defer stop()
	ic := pipeline.NewIngestContext(job.Document.ID, job.Document.Content, job.Document.Metadata)
	ic.Incarnation = job.Incarnation
	ic.FileName = job.Document.FileName
	ic.FileType = job.Document.FileType
	ic.S3Key = job.Document.S3Key
	ic.DocType = job.DocType
	ic.Collection = job.Collection
	ic.Tenant = job.Tenant
	ic.Stopping = w.stop
	if w.hostedManifestEnabled() {
		ic.RevisionID = job.RevisionID
		ic.ManifestIncarnation = job.Incarnation
		if ms, ok := w.store.(domain.VectorManifestStore); ok {
			ic.PersistManifest = func(mCtx context.Context, chunks []domain.Chunk) error {
				return persistAttemptManifest(mCtx, ms, job, chunks)
			}
		}
	} else {
		if job.ScopedVectors {
			ic.VectorRevision = job.Incarnation
			ic.VectorAttempt = job.LeaseToken
		}
		if guard, ok := w.store.(domain.JobVectorGuard); ok {
			ic.MutateVectors = func(ctx context.Context, mutate func(context.Context) error) error {
				return guard.MutateJobVectors(ctx, job, mutate)
			}
		}
	}
	var steady map[*service]bool
	needed, err := w.run(ctx, held, job, ic, func() { steady = w.steadyFor(job, claimed) })
	tracing.RecordError(ctx, span, err)
	if err == nil {
		w.resume(parent, &w.storage, firstTry(job))
	}
	// The search for the cause can outlast the lease, and the next attempt then needs the embeddings already.
	embeddings, further := w.settleEmbeddings(ic, err)
	// What follows can outlast the time of the job, so the cause is taken before it.
	away, cause := w.serverAway(ctx, err), error(nil)
	if err != nil {
		cause = w.attemptCause(ctx, err)
	}
	var found verdict
	if away {
		found = w.missed(parent, needed, steady[needed], err)
		if further && needed == &w.embedding {
			// The server took a part of this document, so it does not fail for one of its texts.
			found.there, found.blamed = false, false
		}
		away = !found.there
	}
	// A busy recognition server is there, but it did not try the scan.
	busy := w.places != nil && needed == &w.detection && errors.Is(err, domain.ErrUpstreamThrottled) && ctx.Err() == nil
	waits := (away || busy) && job.Age+time.Since(claimed) < w.opts.OutageLimit
	if held.over() {
		// Without an error the attempt was completed before its lease ended.
		if err != nil {
			w.logLeaseEnd(parent, held, job, err)
		}
		if w.hostedManifestEnabled() {
			w.compensateDeleted(parent, job, ic.Chunks)
		}
		return
	}
	if parent.Err() != nil || errors.Is(err, errShutdown) {
		w.release(parent, held, job, nil)
		return
	}
	if err == nil || errors.Is(err, domain.ErrJobNotOwned) {
		return
	}
	if w.hostedManifestEnabled() {
		w.compensateDeleted(parent, job, ic.Chunks)
	}
	// The compensation can also outlast the lease.
	if held.over() {
		w.logLeaseEnd(parent, held, job, cause)
		return
	}
	if errors.Is(err, domain.ErrAuthzModeMismatch) {
		w.release(parent, held, job, nil)
		return
	}
	postpone := waits && !found.blamed
	attempts := w.opts.MaxAttempts
	if errors.Is(err, ocr.ErrHardScan) {
		attempts = min(attempts, hardScanAttempts)
	}
	if !postpone && (permanent(err) || job.Attempts >= attempts) {
		if confirmErr := w.confirmOwnership(leaseCtx, held, job); confirmErr != nil {
			switch {
			case errors.Is(confirmErr, domain.ErrJobNotOwned):
				w.logLeaseEnd(parent, held, job, cause)
			case held.over():
				w.logStateError(parent, job, confirmErr, cause)
			default:
				w.release(parent, held, job, cause)
				return
			}
			if w.hostedManifestEnabled() {
				w.compensateDeleted(parent, job, ic.Chunks)
			}
			return
		}
		w.deleteVectors(leaseCtx, job, ic.Chunks)
		if held.over() {
			w.logLeaseEnd(parent, held, job, cause)
			if w.hostedManifestEnabled() {
				w.compensateDeleted(parent, job, ic.Chunks)
			}
			return
		}
		if parent.Err() != nil {
			w.release(parent, held, job, nil)
			return
		}
		stateCtx, stateCancel := held.stateContext(parent)
		defer stateCancel()
		cause = w.reasonAfterCleanup(stateCtx, job, cause)
		message := cause.Error()
		switch {
		case errors.Is(err, ocr.ErrNoText):
			message = ocr.ErrNoText.Error()
		case errors.Is(err, domain.ErrPDFOCRExpired):
			message = domain.ErrPDFOCRExpired.Error()
		}
		failErr := w.store.FailJob(stateCtx, job, message)
		w.forgetEmbeddings(job.Incarnation)
		w.recordOutcome(stateCtx, job, "failed", failErr, cause)
		if failErr == nil {
			w.logAttemptEnd(stateCtx, job, slog.LevelError, "ingestion failed", cause)
		}
		if w.hostedManifestEnabled() && errors.Is(failErr, domain.ErrJobNotOwned) {
			w.compensateDeleted(parent, job, ic.Chunks)
		}
		return
	}
	stateCtx, stateCancel := held.stateContext(parent)
	defer stateCancel()
	delay := firstRetryDelay
	for i := 1; i < job.Attempts && delay < maxRetryDelay; i++ {
		delay = nextRetryDelay(delay)
	}
	outcome, message, save := "retried", "ingestion attempt failed, retry scheduled", w.store.RetryJob
	jitter := randomUpTo(time.Second)
	if waits && !busy {
		// The number of attempts does not tell how often a server was away, so the wait follows from the last one.
		delay, jitter = awayDelay(job.LastWait), 0
	}
	if postpone {
		outcome, message, save = "postponed", "ingestion attempt postponed, a server is away", w.store.PostponeJob
		if busy {
			message = "ingestion attempt postponed, the text recognition server is busy"
		}
	}
	// The jitter comes last, so the next attempt never starts before the wait ends.
	wait := domain.ThrottledWait(err)
	if asked := askedWait(err); busy {
		delay, jitter = busyDelay(asked), 0
	} else if asked > delay {
		delay, jitter = asked, randomUpTo(time.Second)
	}
	delay += jitter
	saveErr := save(stateCtx, job, delay, cause.Error())
	w.recordOutcome(stateCtx, job, outcome, saveErr, cause)
	if saveErr == nil {
		attrs := append([]any{"delay_ms", delay.Milliseconds()}, embeddings...)
		if wait > 0 {
			attrs = append(attrs, "provider_wait_ms", wait.Milliseconds())
		}
		level := slog.LevelWarn
		if found.paused && !found.blamed {
			// One line for the whole queue reports the outage.
			level = slog.LevelDebug
		}
		w.logAttemptEnd(stateCtx, job, level, message, cause, attrs...)
	}
}

// jobTimeoutReasonPrefix starts the reason of an attempt that the time limit of the job ended.
const jobTimeoutReasonPrefix = "ingestion did not finish within INGEST_JOB_TIMEOUT ("

// jobTimeoutError is the reason of an attempt that the job's own time limit ended. It keeps the
// deadline in its chain, so redacted telemetry still classifies it as a timeout.
type jobTimeoutError struct {
	limit time.Duration
	cause error
}

func (e *jobTimeoutError) Error() string {
	return fmt.Sprintf("%s%s): %s", jobTimeoutReasonPrefix, e.limit, e.cause)
}

func (e *jobTimeoutError) Unwrap() []error { return []error{context.DeadlineExceeded, e.cause} }

// JobTimeoutReason returns the reason stored for an attempt that cause ended after limit.
func JobTimeoutReason(limit time.Duration, cause error) error {
	return &jobTimeoutError{limit: limit, cause: cause}
}

// WithoutJobTimeoutReason returns the stored reason without the text that names the time limit of
// the job, so a reader can classify the error that the attempt ended with.
func WithoutJobTimeoutReason(reason string) string {
	rest, found := strings.CutPrefix(reason, jobTimeoutReasonPrefix)
	if !found {
		return reason
	}
	if _, cause, ok := strings.Cut(rest, "): "); ok {
		return cause
	}
	return reason
}

// attemptCause returns the error to record for a failed attempt. When the time limit of the job
// ended the attempt, the reason names that setting instead of a bare "context deadline exceeded".
// A provider that asked for a wait longer than the time left ends the attempt before the limit,
// so its own error is kept.
func (w *Worker) attemptCause(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) && !permanent(err) {
		return JobTimeoutReason(w.opts.JobTimeout, err)
	}
	return err
}

// logAttemptEnd writes the one line that says why an attempt ended without completion. Under
// redaction it names neither the document nor the error text, which can quote a provider or a document.
func (w *Worker) logAttemptEnd(ctx context.Context, job domain.Job, level slog.Level, message string, cause error, extra ...any) {
	attrs := append([]any{"attempt", job.Attempts, "max_attempts", w.opts.MaxAttempts}, extra...)
	if tracing.RedactIdentifiers(ctx) {
		attrs = append(attrs, "error", tracing.ErrorForTelemetry(ctx, cause))
	} else {
		attrs = append(attrs, "document_id", job.Document.ID, "error", cause)
	}
	slog.Log(ctx, level, message, attrs...)
}

// logLeaseEnd writes the one line for an attempt that its lease ended. No state changed, so nothing is
// counted. The cause is the error of the attempt itself, unless that is only the end of its context.
func (w *Worker) logLeaseEnd(ctx context.Context, held *lease, job domain.Job, cause error) {
	level, reason := held.ending()
	var attrs []any
	if !errors.Is(cause, context.Canceled) {
		attrs = append(attrs, "cause", tracing.ErrorForTelemetry(ctx, cause))
	}
	w.logAttemptEnd(ctx, job, level, "ingestion attempt ended with its lease", reason, attrs...)
}

// confirmOwnership asks the store whether the job still belongs to this attempt, before work that only its owner may
// start. An error is no answer, so the question is repeated until the lease ends or the worker stops. The
// answer that the job is lost ends the lease. No answer moves the end of the lease.
//
// A renewal asks the same question and may take longer than a check. One that started since the first check and was
// confirmed therefore answers it as well. The repeats end one lease after the first check at the latest: until then
// either such a renewal was confirmed, or the lease has ended.
//
// ctx must end with the lease. Repeated checks write one line when they begin and one when they end.
func (w *Worker) confirmOwnership(ctx context.Context, held *lease, job domain.Job) error {
	began, wait, repeated := time.Now(), firstCheckWait, false
	checkCtx, stop := context.WithDeadline(ctx, held.endOf(began))
	defer stop()
	for checks := 1; ; checks++ {
		owned, err := held.call(checkCtx, stateTimeout, func(ctx context.Context) (bool, error) {
			return w.store.HeartbeatJob(ctx, job, w.opts.Lease)
		})
		if err != nil && ctx.Err() == nil && held.renewedSince(began) {
			owned, err = true, nil
		}
		// A check cut short by the end of ctx did not fail.
		if err != nil && ctx.Err() == nil {
			held.fail(err)
			if !repeated {
				repeated = true
				w.logOwnershipCheck(ctx, job, slog.LevelWarn, "ownership check failed, repeating it", "error", tracing.ErrorForTelemetry(ctx, err))
			}
			select {
			case <-checkCtx.Done():
			case <-w.stop:
			case <-time.After(wait):
			}
			wait = min(2*wait, stateTimeout)
			if ctx.Err() == nil && !held.over() && !w.stopping() {
				continue
			}
		}
		result := "owned"
		if err == nil && !owned {
			held.lose(domain.ErrJobNotOwned)
		}
		if held.over() {
			result = "lease ended"
			if _, reason := held.ending(); errors.Is(reason, domain.ErrJobNotOwned) {
				err, result = reason, "lost"
			} else if err == nil {
				err = errLeaseLost
			}
		} else if err != nil {
			result = "attempt timed out"
			if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				err, result = fmt.Errorf("%w: %w", errShutdown, err), "worker stopped"
			}
		}
		if repeated {
			w.logOwnershipCheck(ctx, job, slog.LevelInfo, "repeated ownership check ended", "result", result, "checks", checks)
		}
		return err
	}
}

func (w *Worker) stopping() bool {
	select {
	case <-w.stop:
		return true
	default:
		return false
	}
}

func (w *Worker) logOwnershipCheck(ctx context.Context, job domain.Job, level slog.Level, message string, attrs ...any) {
	attrs = append([]any{"attempt", job.Attempts}, attrs...)
	if !tracing.RedactIdentifiers(ctx) {
		attrs = append(attrs, "document_id", job.Document.ID)
	}
	slog.Log(ctx, level, message, attrs...)
}

// release gives the job back. A cause is the failure of the attempt, for the line that reports a release that was not saved.
func (w *Worker) release(ctx context.Context, held *lease, job domain.Job, cause error) {
	releaseCtx, cancel := held.stateContext(ctx)
	defer cancel()
	w.recordOutcome(releaseCtx, job, "released", w.store.ReleaseJob(releaseCtx, job), cause)
}

// publicationChecker refuses a job whose document no attempt with the settings of this one can publish.
type publicationChecker interface {
	CheckPublication(context.Context, domain.Job) error
}

// reasonAfterCleanup asks again why the document cannot be published. A cleanup without a known result leaves fewer
// ways to publish it than the write before.
func (w *Worker) reasonAfterCleanup(ctx context.Context, job domain.Job, cause error) error {
	store, ok := w.store.(publicationChecker)
	if !ok || !errors.Is(cause, domain.ErrVectorTargetUnresolved) {
		return cause
	}
	if again := store.CheckPublication(ctx, job); errors.Is(again, domain.ErrVectorTargetUnresolved) {
		return again
	}
	return cause
}

// run makes one attempt. It calls begin before the first step that sends the document to a service. After an error,
// needed is the service that the failed step needs.
func (w *Worker) run(ctx context.Context, held *lease, job domain.Job, ic *pipeline.IngestContext, begin func()) (needed *service, err error) {
	needed = &w.storage
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("ingestion panic: %v", recovered)
		}
	}()
	// Extraction and embedding can cost money, so a document that cannot be published ends here.
	if store, ok := w.store.(publicationChecker); ok {
		if checkErr := store.CheckPublication(ctx, job); checkErr != nil {
			return needed, checkErr
		}
	}
	detects := needsDetection(job)
	if detects {
		if checkErr := w.askBefore(ctx, job, &w.detection); checkErr != nil {
			return &w.detection, checkErr
		}
	} else if checkErr := w.askBefore(ctx, job, &w.embedding); checkErr != nil {
		return &w.embedding, fmt.Errorf("embedding: %w", checkErr)
	}
	begin()
	switch {
	case job.PDF != nil && detects:
		if extractErr := w.extractPDFText(ctx, job, ic); extractErr != nil {
			return w.detectionOr(needed, extractErr), extractErr
		}
	case job.PDF != nil && job.PDF.Coverage == domain.PDFPartial && len(ic.RawText) < domain.MinPDFTextBytes:
		return needed, domain.Permanent(ocr.ErrNoText)
	case job.PDF != nil && job.PDF.Profile == domain.LayoutPDFProfile && len(job.PDF.PageResults) > 0:
		ic.LayoutSections = domain.LayoutSections(job.PDF.PageResults)
	case job.Document.TextSource == "ocr_pending":
		if extractErr := w.extractText(ctx, held, job, ic); extractErr != nil {
			return w.detectionOr(needed, extractErr), extractErr
		}
		ic.LayoutSections = domain.ScanSections(ic.RawText)
	case job.Document.TextSource == "ocr":
		ic.LayoutSections = domain.ScanSections(ic.RawText)
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return needed, contextErr
	}
	if detects {
		w.resume(ctx, &w.detection, firstTry(job))
	}
	if w.vectors != nil {
		var delErr error
		if w.hostedManifestEnabled() {
			delErr = w.deleteAttemptVectors(ctx, job, nil)
		} else {
			delErr = w.removeEarlierVectors(ctx, job)
		}
		if delErr != nil {
			return needed, fmt.Errorf("remove previous vectors: %w", delErr)
		}
	}
	if ic.WithoutSheetLines, err = w.withoutSheetLines(ctx, ic); err != nil {
		return needed, err
	}
	results, err := pipeline.RunIngestionPipeline(ctx, ic, w.stages)
	if err != nil {
		if last := len(results) - 1; last >= 0 && results[last].StageID == pipeline.StageEmbed && w.embedding.check != nil {
			needed = &w.embedding
		}
		return needed, err
	}
	job.Document.EmbeddedName, job.Document.WithoutSheetLines = ic.EmbeddedName, ic.WithoutSheetLines
	ok, err := w.store.CompleteJob(ctx, job, ic.Chunks, ic.IndexObservation)
	if err != nil {
		return needed, err
	}
	if !ok {
		if w.hostedManifestEnabled() {
			w.compensateDeleted(ctx, job, ic.Chunks)
		}
	} else {
		w.opts.Metrics.IngestJobs.WithLabelValues("completed").Inc()
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("quarry.job.result", "completed"))
	}
	return needed, nil
}

// withoutSheetLines asks before the embeddings of a workbook are paid whether the store can keep the
// lines of its sheets. A login with rights on single columns has no right on those of a new release.
func (w *Worker) withoutSheetLines(ctx context.Context, ic *pipeline.IngestContext) (bool, error) {
	store, ok := w.store.(interface {
		MayStoreSheetLines(context.Context) (bool, error)
	})
	if !ok || !ic.IsWorkbook() {
		return false, nil
	}
	allowed, err := store.MayStoreSheetLines(ctx)
	return !allowed, err
}

// detectionOr returns the service that a failed text detection needs. It also reads and writes PostgreSQL, which is
// other.
func (w *Worker) detectionOr(other *service, err error) *service {
	if errors.Is(err, domain.ErrStoreUnreachable) {
		return other
	}
	return &w.detection
}

func (w *Worker) extractText(ctx context.Context, held *lease, job domain.Job, ic *pipeline.IngestContext) error {
	if w.opts.OCR == nil {
		return errors.New("ocr: text detection is unavailable")
	}
	store, ok := w.store.(interface {
		StoreOCRText(context.Context, domain.Job, string) error
	})
	if !ok {
		return errors.New("ocr: detected text storage is unavailable")
	}
	if err := w.confirmOwnership(ctx, held, job); err != nil {
		return err
	}
	text, err := w.detect(ctx, job)
	if err != nil {
		return err
	}
	if err := store.StoreOCRText(ctx, job, text); err != nil {
		return err
	}
	ic.RawText = text
	return nil
}
func permanent(err error) bool {
	if errors.Is(err, domain.ErrPermanent) || errors.Is(err, domain.ErrEmbeddingModelLimit) || errors.Is(err, domain.ErrEmbeddingInputRefused) || errors.Is(err, pipeline.ErrNoChunks) || status.Code(err) == codes.InvalidArgument {
		return true
	}
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "ValidationException"
}

// compensateDeleted removes the vectors of this attempt when its document no longer exists. No other
// worker can own that work, so it is the one cleanup that may run after the lease has ended.
func (w *Worker) compensateDeleted(ctx context.Context, job domain.Job, chunks []domain.Chunk) {
	ds, ok := w.store.(interface {
		DocumentExists(context.Context, domain.DocumentID) (bool, error)
	})
	if !ok {
		return
	}
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	exists, err := ds.DocumentExists(checkCtx, job.Document.ID)
	if err != nil {
		w.logStateError(checkCtx, job, err, nil)
		return
	}
	if !exists {
		w.deleteVectors(context.WithoutCancel(ctx), job, chunks)
	}
}
func (w *Worker) deleteVectors(ctx context.Context, job domain.Job, chunks []domain.Chunk) {
	if w.vectors == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if w.hostedManifestEnabled() {
		w.logStateError(cleanupCtx, job, w.deleteAttemptVectors(cleanupCtx, job, chunks), nil)
		return
	}
	w.logStateError(cleanupCtx, job, w.removeJobVectors(cleanupCtx, job), nil)
}

// removeEarlierVectors removes what earlier attempts left, before this attempt writes.
func (w *Worker) removeEarlierVectors(ctx context.Context, job domain.Job) error {
	return w.removeVectors(ctx, job, func(ctx context.Context) error {
		vectors, ok := w.vectors.(domain.EarlierAttemptsVectorDeleter)
		if !ok {
			return errors.New("cleanup of earlier attempts is unavailable")
		}
		return vectors.DeleteEarlierAttempts(ctx, string(job.Document.ID), job.Incarnation)
	})
}

// removeJobVectors removes the vectors of this attempt after its final failure. They can be so new that
// a listing does not show them yet, so they are matched by the token of the attempt instead.
func (w *Worker) removeJobVectors(ctx context.Context, job domain.Job) error {
	return w.removeVectors(ctx, job, func(ctx context.Context) error {
		vectors, ok := w.vectors.(domain.AttemptVectorDeleter)
		if !ok {
			return errors.New("attempt vector cleanup is unavailable")
		}
		return vectors.DeleteByAttempt(ctx, string(job.Document.ID), job.Incarnation, job.LeaseToken)
	})
}

// removeVectors runs one cleanup under the claim of the job. Untagged vectors have the same IDs in
// every attempt, so they are always removed by document.
func (w *Worker) removeVectors(ctx context.Context, job domain.Job, removeTagged func(context.Context) error) error {
	remove := removeTagged
	if !job.ScopedVectors {
		remove = func(ctx context.Context) error { return w.vectors.DeleteByDocID(ctx, string(job.Document.ID)) }
	}
	if guard, ok := w.store.(domain.JobVectorGuard); ok {
		return guard.MutateJobVectors(ctx, job, func(ctx context.Context) error {
			if store, managed := w.vectors.(domain.VectorDispatchStore); managed && store.ManagesVectorDispatch() {
				return remove(ctx)
			}
			return domain.DispatchVectorMutation(ctx, true, remove)
		})
	}
	if job.ScopedVectors {
		return errors.New("job vector guard is unavailable")
	}
	return remove(ctx)
}

func (w *Worker) deleteAttemptVectors(ctx context.Context, job domain.Job, chunks []domain.Chunk) error {
	if w.vectors == nil || !domain.ValidManifestIncarnation(job.Incarnation) {
		return nil
	}
	revDeleter, ok := w.vectors.(domain.ManifestRevisionVectorDeleter)
	if !ok {
		return errors.New("worker: revision-targeted vector deletion is unavailable")
	}
	var knownIDs []string
	if len(chunks) > 0 {
		knownIDs = make([]string, len(chunks))
		for i, ch := range chunks {
			knownIDs[i] = ch.VectorID
			if knownIDs[i] == "" {
				knownIDs[i] = domain.FormatRevisionVectorID(job.Document.ID, job.RevisionID, ch.Index)
			}
		}
	} else if ms, hasMS := w.store.(domain.VectorManifestStore); hasMS && job.RevisionID != "" {
		if m, err := ms.GetVectorManifest(ctx, job.RevisionID); err == nil && m != nil {
			knownIDs = m.VectorIDs
		}
	}
	return revDeleter.DeleteByManifestRevision(ctx, string(job.Document.ID), job.RevisionID, knownIDs)
}

// logStateError reports a state change that failed. A cause names why the attempt ended, because
// no other line reports an attempt whose state change was not saved. Under redaction the line has
// no document ID and both errors are reduced to their category.
func (w *Worker) logStateError(ctx context.Context, job domain.Job, err, cause error) {
	if err == nil {
		return
	}
	attrs := []any{"error", tracing.ErrorForTelemetry(ctx, err)}
	if cause != nil {
		attrs = append(attrs, "attempt", job.Attempts, "cause", tracing.ErrorForTelemetry(ctx, cause))
	}
	if !tracing.RedactIdentifiers(ctx) {
		attrs = append(attrs, "document_id", job.Document.ID)
	}
	slog.ErrorContext(ctx, "update ingestion state", attrs...)
}

func (w *Worker) recordOutcome(ctx context.Context, job domain.Job, result string, err, cause error) {
	w.logStateError(ctx, job, err, cause)
	tracing.RecordError(ctx, trace.SpanFromContext(ctx), err)
	if err == nil {
		w.opts.Metrics.IngestJobs.WithLabelValues(result).Inc()
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("quarry.job.result", result))
	}
}
