package handler

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	s3store "github.com/Victoroide/quarry-rag/internal/store/s3"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"golang.org/x/sync/singleflight"
)

// Probes shares cached dependency checks and shutdown readiness across handlers.
type Probes struct {
	vs         domain.VectorStore
	cs         domain.ChunkStore
	objects    *s3store.Client
	ttl        time.Duration
	mu         sync.RWMutex
	status     HealthStatus
	updated    time.Time
	refresh    singleflight.Group
	draining   atomic.Bool
	authzMode  string
	trustCheck func() error
	database   sharedCheck
	authz      sharedCheck
}

// failedReadinessTTL limits how long a failed readiness check is reused, so a
// database that is back is noticed soon.
const failedReadinessTTL = time.Second

// probeTimeout limits one dependency check.
const probeTimeout = 5 * time.Second

// sharedCheck caches one database check of the readiness endpoint and shares it
// among concurrent callers.
type sharedCheck struct {
	mu      sync.RWMutex
	ready   bool
	updated time.Time
	flight  singleflight.Group
}

// store records a result unless a newer one is already known.
func (c *sharedCheck) store(ready bool, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if at.After(c.updated) {
		c.ready, c.updated = ready, at
	}
}

func (c *sharedCheck) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ready, c.updated = false, time.Time{}
}

func (c *sharedCheck) cached(ttl time.Duration) (ready, fresh bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.ready {
		ttl = min(ttl, failedReadinessTTL)
	}
	return c.ready, !c.updated.IsZero() && time.Since(c.updated) < ttl
}

// run returns the cached result or that of check, which must limit its own time.
func (c *sharedCheck) run(ctx context.Context, ttl time.Duration, check func(context.Context) bool) bool {
	if ready, fresh := c.cached(ttl); fresh {
		return ready
	}
	result := c.flight.DoChan("", func() (any, error) {
		if ready, fresh := c.cached(ttl); fresh {
			return ready, nil
		}
		// A disconnected caller must not cancel the shared check or cache a failure.
		ready := check(context.WithoutCancel(ctx))
		c.store(ready, time.Now())
		return ready, nil
	})
	select {
	case outcome := <-result:
		return outcome.Val.(bool)
	case <-ctx.Done():
		return false
	}
}

// NewProbes creates dependency probes with a shared cache lifetime.
func NewProbes(vs domain.VectorStore, cs domain.ChunkStore, objects *s3store.Client, ttl time.Duration) *Probes {
	if ttl <= 0 {
		ttl = 10 * time.Second
	}
	return &Probes{vs: vs, cs: cs, objects: objects, ttl: ttl}
}

// Snapshot returns cached health, sharing one refresh among concurrent callers.
func (p *Probes) Snapshot(ctx context.Context) HealthStatus {
	if status, fresh := p.cached(); fresh {
		return status
	}
	result := p.refresh.DoChan("health", func() (any, error) {
		if status, fresh := p.cached(); fresh {
			return status, nil
		}
		// A disconnected caller must not cancel the shared refresh or cache a failure.
		status := p.check(context.WithoutCancel(ctx))
		p.mu.Lock()
		p.status, p.updated = status, time.Now()
		p.mu.Unlock()
		return status, nil
	})
	select {
	case snapshot := <-result:
		return snapshot.Val.(HealthStatus)
	case <-ctx.Done():
		return HealthStatus{Status: "degraded", Pinecone: "unreachable", Postgres: "unreachable", Neon: "unreachable", S3: "unreachable"}
	}
}

func (p *Probes) cached() (HealthStatus, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.status, !p.updated.IsZero() && time.Since(p.updated) < p.ttl
}

func (p *Probes) check(ctx context.Context) HealthStatus {
	status := HealthStatus{Status: "ok", Pinecone: "ok", Postgres: "ok", Neon: "ok", S3: "ok"}
	var wg sync.WaitGroup
	probe := func(name string, ping func(context.Context) error, value *string) {
		wg.Go(func() {
			if !reachable(ctx, name, ping) {
				*value = "unreachable"
			}
		})
	}
	probe("pinecone", p.vs.Ping, &status.Pinecone)
	probe("postgres", p.cs.Ping, &status.Postgres)
	if p.objects != nil {
		probe("s3", p.objects.Ping, &status.S3)
	}
	wg.Wait()
	status.Neon = status.Postgres
	if status.Pinecone != "ok" || status.Postgres != "ok" || status.S3 != "ok" {
		status.Status = "degraded"
	}
	return status
}

func reachable(ctx context.Context, name string, ping func(context.Context) error) bool {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	err := ping(probeCtx)
	if err != nil {
		slog.WarnContext(probeCtx, "health probe failed", "dependency", name, "error", tracing.ErrorForTelemetry(probeCtx, err))
	}
	return err == nil
}

// databaseReady reports whether PostgreSQL answers. It uses the shared snapshot
// while that is fresh and good. After a failure it asks PostgreSQL alone, so the
// other dependencies are not asked more often than the snapshot allows.
func (p *Probes) databaseReady(ctx context.Context) bool {
	p.mu.RLock()
	postgres, updated := p.status.Postgres, p.updated
	p.mu.RUnlock()
	if !updated.IsZero() && time.Since(updated) < p.ttl {
		if postgres == "ok" {
			return true
		}
		p.database.store(false, updated)
	}
	return p.database.run(ctx, p.ttl, func(ctx context.Context) bool {
		if _, fresh := p.cached(); !fresh {
			return p.Snapshot(ctx).Postgres == "ok"
		}
		return reachable(ctx, "postgres", p.cs.Ping)
	})
}

// SetDraining controls whether the server is accepting new traffic.
func (p *Probes) SetDraining(draining bool) { p.draining.Store(draining) }

// Draining reports whether the server is waiting for traffic to drain.
func (p *Probes) Draining() bool { return p.draining.Load() }

// SetAuthzChecks configures runtime authorization mode and key-trust checks
// for readiness probes.
func (p *Probes) SetAuthzChecks(mode string, trustCheck func() error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.authzMode = mode
	p.trustCheck = trustCheck
	p.authz.reset()
}

func (p *Probes) authzReady(ctx context.Context) bool {
	p.mu.RLock()
	mode := p.authzMode
	trustCheck := p.trustCheck
	p.mu.RUnlock()
	if mode == "" {
		return true
	}
	if mode == "grants" && (trustCheck == nil || trustCheck() != nil) {
		return false
	}
	if mode != "service" && mode != "grants" {
		return false
	}
	reader, ok := p.cs.(domain.CorpusModeReader)
	if !ok {
		return mode == "service"
	}
	return p.corpusModeReady(ctx, reader, mode)
}

// corpusModeReady compares the stored corpus mode with mode. The comparison is
// shared among concurrent callers and cached, so the public readiness endpoint
// costs at most one query per interval.
func (p *Probes) corpusModeReady(ctx context.Context, reader domain.CorpusModeReader, mode string) bool {
	return p.authz.run(ctx, p.ttl, func(ctx context.Context) bool {
		checkCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		corpusMode, err := reader.CorpusAuthzMode(checkCtx)
		return err == nil && corpusMode == mode
	})
}
