package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
)

const (
	// documentTimeout limits the deletion of one document. A list has no limit
	// of its own, so many fast deletions never run out of time together.
	documentTimeout = 2 * time.Minute
	// closeTimeout limits the release of the store connections after a list.
	closeTimeout = 30 * time.Second
)

// deleter removes one document or one lifetime of it.
type deleter interface {
	Delete(ctx context.Context, docID string) error
	DeleteIncarnation(ctx context.Context, docID, incarnation string) error
}

// verdict is the result for one argument of a deletion. Each value is the first
// field of the line that the command prints for that argument.
type verdict string

const (
	// verdictDeleted means this run removed the document.
	verdictDeleted verdict = "deleted"
	// verdictNotFound means no such document exists, for example because an
	// earlier run removed it.
	verdictNotFound verdict = "not_found"
	// verdictRefused means the store refused this document for a reason of its
	// own. The other documents are not affected. A document that changed while
	// its deletion ran can already have lost its vectors or its file.
	verdictRefused verdict = "refused"
	// verdictFailed means a fault that the other documents share, or the end of
	// the time limit, stopped the run at this document. Its deletion can be
	// incomplete, or complete without a confirmation.
	verdictFailed verdict = "failed"
	// verdictNotTried means the run stopped before this document.
	verdictNotTried verdict = "not_tried"
)

// outcome is the result for one argument.
type outcome struct {
	target  target
	verdict verdict
	err     error
}

// label is the argument in the form that the command accepts again.
func (t target) label() string {
	if t.qualified {
		return t.id + "@" + t.incarnation
	}
	return t.id
}

// refusalStatuses are the answers of the service that owns in-memory vectors
// that name a document: a reservation or hold on the document, or an
// incarnation that does not fit.
var refusalStatuses = []int{http.StatusConflict, http.StatusPreconditionFailed, http.StatusPreconditionRequired}

// refusals are the answers of the store that concern one document only.
var refusals = []error{
	domain.ErrDeletionPreconditionRequired,
	domain.ErrDeletionPreconditionFailed,
	domain.ErrDeletionInactive,
	domain.ErrDeletionBusy,
	domain.ErrFixtureDeletionRequired,
	domain.ErrLiveVectorMutation,
}

// judge sorts the result of one deletion. Only an answer known to concern one
// document lets the run go on. Anything else, such as a lost database or vector
// store or the end of the time limit, would meet every following document too.
// A recorded index or bucket that differs from the configured one also stops the
// run: the command can be set up for the wrong stores, and the following documents
// would lose their metadata while their vectors or files stay.
// The database can be lost after it answered for the document; the error then
// holds both, and the lost database decides.
func judge(err error) verdict {
	var unconfirmed *pgstore.WriterOperationFinishError
	switch {
	case err == nil:
		return verdictDeleted
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return verdictFailed
	case errors.As(err, &unconfirmed):
		return verdictFailed
	case errors.Is(err, domain.ErrDocumentNotFound):
		return verdictNotFound
	}
	for _, refusal := range refusals {
		if errors.Is(err, refusal) {
			return verdictRefused
		}
	}
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		for _, status := range refusalStatuses {
			if apiErr.StatusCode == status {
				return verdictRefused
			}
		}
		if apiErr.StatusCode == http.StatusServiceUnavailable && apiErr.Code == "busy" {
			return verdictRefused
		}
	}
	return verdictFailed
}

// deleteAll deletes each target in the order given and prints one line for each
// of them: the verdict, the argument and, when the document stays, the reason,
// separated by tabs. A document that is gone or refused does not stop the run.
// A fault that every document would meet does, and so does an interrupt, but
// only after the present document. The documents that were not tried follow,
// each with its own line. The error is nil only when this run deleted every
// document.
func deleteAll(interrupt context.Context, d deleter, targets []target, limit time.Duration, stdout io.Writer) error {
	outcomes := make([]outcome, 0, len(targets))
	var writeErr error
	emit := func(o outcome) {
		line := string(o.verdict) + "\t" + o.target.label()
		if o.err != nil {
			line += "\t" + strings.Join(strings.Fields(o.err.Error()), " ")
		}
		if _, err := fmt.Fprintln(stdout, line); err != nil && writeErr == nil {
			writeErr = err
		}
	}
	stoppedBy := ""
	tried := 0
	for _, t := range targets {
		if interrupt.Err() != nil {
			stoppedBy = "interrupted"
			break
		}
		err := deleteOne(interrupt, d, t, limit)
		o := outcome{target: t, verdict: judge(err), err: err}
		outcomes = append(outcomes, o)
		tried++
		emit(o)
		if o.verdict != verdictDeleted {
			slog.Warn("document not deleted", "document", t.label(), "result", string(o.verdict), "error", err)
		}
		if o.verdict == verdictFailed {
			stoppedBy = "failed"
			break
		}
	}
	for _, t := range targets[tried:] {
		o := outcome{target: t, verdict: verdictNotTried}
		outcomes = append(outcomes, o)
		emit(o)
	}
	return errors.Join(summarize(outcomes, stoppedBy), writeErr)
}

// deleteOne gives one document its own time limit. An interrupt does not cancel
// it: the document that is under way is finished first.
func deleteOne(interrupt context.Context, d deleter, t target, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(interrupt), limit)
	defer cancel()
	if t.qualified {
		return d.DeleteIncarnation(ctx, t.id, t.incarnation)
	}
	return d.Delete(ctx, t.id)
}

// incompleteError reports the documents that are still there after a run. It
// unwraps to the error of each document that was tried.
type incompleteError struct {
	total    int
	counts   map[verdict]int
	stopped  string
	failures []error
}

func summarize(outcomes []outcome, stoppedBy string) error {
	e := &incompleteError{total: len(outcomes), counts: map[verdict]int{}, stopped: stoppedBy}
	for _, o := range outcomes {
		if o.verdict == verdictDeleted {
			continue
		}
		e.counts[o.verdict]++
		if o.err != nil {
			e.failures = append(e.failures, fmt.Errorf("delete %s: %w", o.target.label(), o.err))
		}
	}
	if len(e.counts) == 0 {
		return nil
	}
	return e
}

func (e *incompleteError) Error() string {
	var parts []string
	notDeleted := 0
	for _, v := range []verdict{verdictNotFound, verdictRefused, verdictFailed, verdictNotTried} {
		if n := e.counts[v]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, strings.ReplaceAll(string(v), "_", " ")))
			notDeleted += n
		}
	}
	text := fmt.Sprintf("%d of %d documents not deleted (%s)", notDeleted, e.total, strings.Join(parts, ", "))
	if e.stopped == "interrupted" {
		text += ": interrupted"
	}
	return text
}

func (e *incompleteError) Unwrap() []error { return e.failures }

// watchInterrupt turns Ctrl-C into a canceled context and says what happens
// next. A second Ctrl-C ends the process at once.
func watchInterrupt() (interrupt context.Context, release func()) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			select {
			case <-done:
				return
			default:
			}
			stop()
			slog.Warn("interrupted: the present document is finished, the rest is not tried; interrupt again to stop at once")
		case <-done:
		}
	}()
	return ctx, func() {
		close(done)
		stop()
	}
}
