package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/ocr"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/stretchr/testify/require"
)

// reader is a text recognition server that needs a minute for each scan.
type reader struct {
	mu            sync.Mutex
	result        func(domain.Job) error // Decides the end of a request.
	away          bool                   // The answer to the check.
	running, most int
	ended         []error // How the context of each request ended.
}

func (r *reader) Extract(ctx context.Context, job domain.Job) (string, error) {
	r.mu.Lock()
	r.running++
	r.most = max(r.most, r.running)
	result := r.result
	r.mu.Unlock()
	select {
	case <-time.After(time.Minute):
	case <-ctx.Done():
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.running--
	r.ended = append(r.ended, ctx.Err())
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if result != nil {
		if err := result(job); err != nil {
			return "", err
		}
	}
	return "text of " + string(job.Document.ID), nil
}

func (r *reader) Check(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.away {
		return refusedConnection(ctx, "")
	}
	return nil
}

func (r *reader) set(away bool, result func(domain.Job) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.away, r.result = away, result
}

func (r *reader) requests() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.ended)
}

func scanWorker(store domain.JobStore, r *reader, workers int, limit time.Duration) *Worker {
	return New(store, []pipeline.Stage{chunkOnce{}, pipeline.NewEmbedStage(&servers{}, 4)}, nil,
		Options{Owner: "w", Workers: workers, MaxAttempts: 5, OutageLimit: limit, OCR: r, OCRConcurrency: 1, Lease: 2 * time.Minute, JobTimeout: 15 * time.Minute})
}

func always(err error) func(domain.Job) error { return func(domain.Job) error { return err } }

func TestScansTakeOnePlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, r := &queueStore{}, &reader{}
		store.accept(numbered("scan", 5)...)
		begin(t, scanWorker(store, r, 4, 0))
		for i := range 4 {
			store.accept(fmt.Sprintf("text-%d", i))
			time.Sleep(10 * time.Second)
		}
		require.Equal(t, 4, store.count("completed"), "other documents go on while a scan is read")
		time.Sleep(5 * time.Minute)
		require.Equal(t, 9, store.count("completed"))
		require.Equal(t, 1, r.most)
	})
}

func TestOneWorkerTakesScansAndTextsInTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, r := &queueStore{}, &reader{}
		store.accept(numbered("scan", 5)...)
		store.accept(documents(3)...)
		begin(t, scanWorker(store, r, 1, 0))
		time.Sleep(4 * time.Minute)
		require.Less(t, store.slowest("doc"), 4*time.Minute)
		require.Equal(t, "completed", store.job("doc-002").state)
	})
}

func TestBusyServerPostponesAScan(t *testing.T) {
	for _, tc := range []struct{ asked, least, most time.Duration }{
		{0, 5 * time.Second, 5 * time.Second}, {42 * time.Second, 42 * time.Second, 42 * time.Second}, {time.Hour, 5 * time.Minute, 5 * time.Minute},
	} {
		t.Run(tc.asked.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, r := &queueStore{}, &reader{}
				r.set(false, always(fmt.Errorf("ocr: busy: %w", domain.UpstreamThrottled(tc.asked))))
				store.accept("scan")
				begin(t, scanWorker(store, r, 2, 24*time.Hour))
				time.Sleep(time.Minute)
				job := store.job("scan")
				require.False(t, job.running)
				require.Zero(t, job.attempts, "the attempt does not count")
				require.GreaterOrEqual(t, job.next.Sub(job.updated), tc.least)
				require.LessOrEqual(t, job.next.Sub(job.updated), tc.most)
				time.Sleep(3 * time.Hour)
				require.Equal(t, "processing", store.job("scan").state)
				require.Zero(t, store.mostAttempts())
				r.set(false, nil)
				time.Sleep(10 * time.Minute)
				require.Equal(t, "completed", store.job("scan").state)
			})
		})
	}
	t.Run("counts after the limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store, r := &queueStore{}, &reader{}
			r.set(false, always(domain.UpstreamThrottled(0)))
			store.accept("scan")
			begin(t, scanWorker(store, r, 2, time.Hour))
			time.Sleep(59 * time.Minute)
			require.Equal(t, "processing", store.job("scan").state)
			time.Sleep(time.Hour)
			require.Equal(t, "failed", store.job("scan").state)
			require.Equal(t, 5, store.job("scan").attempts)
		})
	})
}

func TestHardScanHasTwoAttempts(t *testing.T) {
	late := outage.Unanswered(context.Background(), fmt.Errorf("ocr: no answer within OCR_TIMEOUT: %w", context.DeadlineExceeded))
	for name, err := range map[string]error{
		"file ended a process": errors.Join(ocr.ErrHardScan, errors.New("ocr: stopped (status 503)")),
		"time ran out":         errors.Join(ocr.ErrHardScan, late),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, r := &queueStore{}, &reader{}
				r.set(false, always(err))
				store.accept("scan")
				begin(t, scanWorker(store, r, 2, 24*time.Hour))
				time.Sleep(10 * time.Minute)
				require.Equal(t, "failed", store.job("scan").state)
				require.Equal(t, 2, store.job("scan").attempts)
				require.Equal(t, 2, r.requests())
			})
		})
	}
	t.Run("other errors keep five", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store, r := &queueStore{}, &reader{}
			r.set(false, always(errors.New("ocr: answered with status 500")))
			store.accept("scan")
			begin(t, scanWorker(store, r, 2, 24*time.Hour))
			time.Sleep(30 * time.Minute)
			require.Equal(t, 5, store.job("scan").attempts)
			require.Equal(t, "failed", store.job("scan").state)
		})
	})
}

func TestScansWaitWhileTheServerIsAway(t *testing.T) {
	lines := writtenLines(t)
	synctest.Test(t, func(t *testing.T) {
		store, r := &queueStore{}, &reader{}
		r.set(true, always(refusedConnection(context.Background(), "")))
		store.accept(numbered("scan", 3)...)
		begin(t, scanWorker(store, r, 2, 24*time.Hour))
		time.Sleep(3 * time.Hour)
		require.Equal(t, 1, r.requests(), "the check finds out, and no other scan is tried")
		require.Zero(t, store.mostAttempts())
		require.Contains(t, lines(waitLine)[0], "server=text_detection")
		r.set(false, nil)
		time.Sleep(10 * time.Minute)
		require.Equal(t, 3, store.count("completed"))
	})
}

// lossyStore ends the lease of a document, as its deletion does.
type lossyStore struct {
	queueStore
	mu     sync.Mutex
	gone   string
	stored []string
}

func (s *lossyStore) HeartbeatJob(ctx context.Context, job domain.Job, lease time.Duration) (bool, error) {
	s.mu.Lock()
	gone := s.gone == string(job.Document.ID)
	s.mu.Unlock()
	if gone {
		return false, nil
	}
	return s.queueStore.HeartbeatJob(ctx, job, lease)
}

func (s *lossyStore) StoreOCRText(ctx context.Context, job domain.Job, text string) error {
	s.mu.Lock()
	s.stored = append(s.stored, text)
	s.mu.Unlock()
	return s.queueStore.StoreOCRText(ctx, job, text)
}

func TestDeletedScanKeepsItsPlaceUntilTheAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, r := &lossyStore{}, &reader{}
		store.accept("scan-a", "scan-b")
		w := scanWorker(store, r, 2, 0)
		w.opts.Lease = 15 * time.Second
		begin(t, w)
		time.Sleep(time.Second)
		require.True(t, store.job("scan-a").running)
		store.mu.Lock()
		store.gone = "scan-a"
		store.mu.Unlock()
		store.change(domain.Job{Document: domain.Document{ID: "scan-a"}}, func(j *queuedJob) { j.state = "deleted" })
		time.Sleep(30 * time.Second)
		require.Zero(t, r.requests(), "the request goes on")
		require.Zero(t, store.job("scan-b").tries, "and keeps its place")
		store.accept("text")
		time.Sleep(5 * time.Second)
		require.Equal(t, "completed", store.job("text").state, "the worker itself is free")
		time.Sleep(2 * time.Minute)
		require.Equal(t, "completed", store.job("scan-b").state)
		require.Equal(t, []error{nil, nil}, r.ended)
		require.Equal(t, []string{"text of scan-b"}, store.stored, "the answer for the deleted document is dropped")
		require.Equal(t, 1, r.most)
	})
}

func TestStopOfTheServiceEndsEveryRequest(t *testing.T) {
	for name, gone := range map[string]string{"of an attempt": "", "of a deleted document": "scan"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, r := &lossyStore{}, &reader{}
				store.accept("scan")
				w := scanWorker(store, r, 2, 0)
				w.opts.Lease = 15 * time.Second
				begin(t, w)
				store.mu.Lock()
				store.gone = gone
				store.mu.Unlock()
				time.Sleep(20 * time.Second)
				require.Zero(t, r.requests())
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				_ = w.ShutdownContext(ctx)
				require.Equal(t, []error{context.Canceled}, r.ended, "no request is left after the stop")
			})
		})
	}
}

func TestRequestThatPanicsFailsItsAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, r := &queueStore{}, &reader{}
		r.set(false, func(domain.Job) error { panic("broken reader") })
		store.accept("scan-a")
		begin(t, scanWorker(store, r, 2, 0))
		time.Sleep(90 * time.Second)
		require.Contains(t, store.job("scan-a").reason, "ingestion panic: broken reader")
	})
}

type cleanedStore struct {
	queueStore
	cleaned int
}

func (s *cleanedStore) CleanScans(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleaned++
	return nil
}

func TestWorkerCleansStoredScans(t *testing.T) {
	for name, worker := range map[string]func(domain.JobStore) *Worker{
		"with Tika": func(store domain.JobStore) *Worker { return scanWorker(store, &reader{}, 2, 0) },
		"after Tika was switched off": func(store domain.JobStore) *Worker {
			return New(store, nil, nil, Options{Owner: "w", Workers: 2, MaxAttempts: 5, Lease: time.Minute, JobTimeout: time.Minute})
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &cleanedStore{}
				begin(t, worker(store))
				time.Sleep(10 * time.Minute)
				store.mu.Lock()
				defer store.mu.Unlock()
				require.Equal(t, 11, store.cleaned, "at the start and every minute")
			})
		})
	}
}

func TestScanPagesReachTheChunks(t *testing.T) {
	pages := "First page" + domain.SlideBreak + domain.SlideBreak + "Third page"
	want := []domain.LayoutSection{{Page: 1, Text: "First page"}, {Page: 3, Text: "Third page"}}
	for name, tc := range map[string]struct {
		source, stored, read string
		want                 []domain.LayoutSection
	}{
		"read now":            {source: "ocr_pending", read: pages, want: want},
		"read before":         {source: "ocr", stored: pages, want: want},
		"without borders":     {source: "ocr_pending", read: "Text of Textract"},
		"text of another way": {source: "parser", stored: pages},
	} {
		t.Run(name, func(t *testing.T) {
			var got []domain.LayoutSection
			store := &ocrLeaseStore{leaseTestStore: leaseStore(0)}
			job := ocrJob()
			job.Document.TextSource, job.Document.Content = tc.source, tc.stored
			w := New(store, []pipeline.Stage{ocrStage{func(ic *pipeline.IngestContext) error { got = ic.LayoutSections; return nil }}}, nil,
				Options{OCR: ocrFunc(func(context.Context, string) (string, error) { return tc.read, nil })})
			w.processClaimed(t.Context(), job, time.Now())
			require.Equal(t, tc.want, got)
		})
	}
}
