package worker

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

const (
	// hardScanAttempts is the number of counted attempts for a scan that the server could not read in time or that ended
	// its parser.
	hardScanAttempts = 2
	// scanCleanInterval is the time between two removals of stored files that nobody needs.
	scanCleanInterval = time.Minute
)

// place is the right to read one scan. The attempt and its request share it, because the request can outlive the attempt.
type place struct {
	stopped <-chan struct{} // Closed when the service stops.
	users   atomic.Int32
	free    func()
}

// leave gives the place back when its last user has left.
func (p *place) leave() {
	if p != nil && p.users.Add(-1) == 0 {
		p.free()
	}
}

type placeKey struct{}

func withPlace(ctx context.Context, p *place) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, placeKey{}, p)
}

// takePlace returns nil when as many scans are read as OCRConcurrency allows.
func (w *Worker) takePlace(service context.Context) *place {
	select {
	case w.places <- struct{}{}:
		p := &place{stopped: service.Done(), free: func() { <-w.places }}
		p.users.Store(1)
		return p
	default:
		return nil
	}
}

// claimNext claims the next document. The place, if there is one, belongs to the attempt.
func (w *Worker) claimNext(ctx context.Context) (job *domain.Job, claimed time.Time, seat *place, err error) {
	store, ok := w.store.(scopedJobStore)
	if w.places == nil || !ok {
		job, claimed, err = w.claimAdmitted(ctx)
		return job, claimed, nil, err
	}
	// Scans and other documents come first in turn, so that neither kind waits for all of the other.
	kinds := []domain.ClaimKind{domain.ClaimScans, domain.ClaimTexts}
	if w.turns.Add(1)%2 == 0 {
		kinds[0], kinds[1] = kinds[1], kinds[0]
	}
	for _, kind := range kinds {
		scope := domain.ClaimScope{MinAge: w.opts.OutageLimit, Kind: kind}
		seat = nil
		if kind == domain.ClaimScans {
			if seat = w.takePlace(ctx); seat == nil {
				continue
			}
			scope.Detection = w.admits(ctx, &w.detection)
		} else {
			scope.Text = w.admits(ctx, &w.embedding) && w.admits(ctx, &w.storage)
		}
		claimed = time.Now()
		if !w.stopping() {
			text, mixed, layout := w.ocrCapabilities()
			job, err = w.finishClaim(ctx, func(ctx context.Context) (*domain.Job, error) {
				return store.ClaimJobInScope(metrics.WithService(ctx, w.opts.Metrics), w.opts.Owner, w.opts.Lease, w.opts.MaxAttempts, w.opts.FixtureVectorIdentity, text, mixed, layout, scope)
			})
		}
		if job != nil {
			return job, claimed, seat, err
		}
		seat.leave()
		if err != nil {
			break
		}
	}
	return nil, claimed, nil, err
}

// detect reads a scan. With places, the request goes on after the end of the attempt and keeps its place until the answer,
// which is then dropped. Only the stop of the service ends it.
func (w *Worker) detect(ctx context.Context, job domain.Job) (string, error) {
	seat, ok := ctx.Value(placeKey{}).(*place)
	if !ok {
		return w.opts.OCR.Extract(ctx, job)
	}
	type answer struct {
		text string
		err  error
	}
	request, end := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan answer, 1)
	seat.users.Add(1)
	w.requests.Go(func() {
		select {
		case <-seat.stopped:
			end()
		case <-request.Done():
		}
	})
	w.requests.Go(func() {
		var result answer
		defer func() {
			if recovered := recover(); recovered != nil {
				result = answer{err: fmt.Errorf("ingestion panic: %v", recovered)}
			}
			end()
			seat.leave()
			done <- result
		}()
		result.text, result.err = w.opts.OCR.Extract(request, job)
	})
	select {
	case result := <-done:
		return result.text, result.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// busyDelay is the wait after a text recognition server had no free place.
func busyDelay(asked time.Duration) time.Duration {
	return min(max(asked, firstRetryDelay), maxRetryDelay)
}

// scanCleaner removes stored files that no document took, and what is noted about removed ones.
type scanCleaner interface {
	CleanScans(context.Context) error
}

func (w *Worker) cleanScans(ctx context.Context, store scanCleaner) {
	ticker := time.NewTicker(scanCleanInterval)
	defer ticker.Stop()
	for {
		cleanCtx, cancel := context.WithTimeout(ctx, stateTimeout)
		err := store.CleanScans(cleanCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "remove stored scans that nobody needs", "error", tracing.ErrorForTelemetry(ctx, err))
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
