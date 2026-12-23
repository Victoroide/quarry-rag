package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

// claimFailureLogInterval is the time between two lines about claims that failed
// because the database is unreachable.
const claimFailureLogInterval = 10 * time.Second

// claimLog writes the lines about failed claims for all workers of a server. While
// the database is unreachable, each worker fails once per poll, so only the first
// failure and then one line per interval are written, with the number of failures
// left out. One line follows when a claim works again. The interval also holds after
// that line, because a database that refuses only some connections makes claims fail
// and work in turn. A failure of another kind is always written.
type claimLog struct {
	mu         sync.Mutex
	now        func() time.Time // time.Now when nil
	down       bool
	next       time.Time
	suppressed int
}

func (l *claimLog) failed(ctx context.Context, err error) {
	if !storeUnreachable(err) {
		slog.ErrorContext(ctx, "claim ingestion job", "error", tracing.ErrorForTelemetry(ctx, err))
		return
	}
	l.mu.Lock()
	now := time.Now
	if l.now != nil {
		now = l.now
	}
	if now().Before(l.next) {
		l.suppressed++
		l.mu.Unlock()
		return
	}
	suppressed := l.suppressed
	l.down, l.next, l.suppressed = true, now().Add(claimFailureLogInterval), 0
	l.mu.Unlock()
	slog.ErrorContext(ctx, "claim ingestion job", "error", tracing.ErrorForTelemetry(ctx, err), "suppressed", suppressed)
}

// worked ends an outage that failed claims started.
func (l *claimLog) worked(ctx context.Context) {
	l.mu.Lock()
	if !l.down {
		l.mu.Unlock()
		return
	}
	suppressed := l.suppressed
	l.down, l.suppressed = false, 0
	l.mu.Unlock()
	slog.InfoContext(ctx, "claim ingestion job works again", "suppressed", suppressed)
}

// storeUnreachable reports whether a claim failed because no connection to the
// database could be made or kept.
func storeUnreachable(err error) bool {
	return errors.Is(err, domain.ErrStoreUnreachable) || domain.ClassifyNetError(err) != domain.NetCauseNone
}
