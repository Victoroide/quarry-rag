package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"slices"
	"time"

	"github.com/Victoroide/quarry-rag/client"
)

const (
	// maxSilences is the number of requests in a row that may stay without an answer of the service.
	maxSilences = 5
	// finishTime is what the last comparison and the deletions have at least, also after the time limit.
	finishTime = 2 * time.Minute
	// maxUnfinished is the number of deletions in a row that may stay unfinished.
	// Then a store is probably not available, and each further one would be left over too.
	maxUnfinished = 3
)

// errEndsRun marks an error that every further request would meet too.
var errEndsRun = errors.New("stopped")

// errBegun marks a deletion without a good end that the service may have begun.
// With checkpointed deletion it no longer lists the document then.
var errBegun = errors.New("the deletion may have begun")

// errNotSent marks a request that the end of the run left out.
var errNotSent = errors.New("the run ended before the request")

// endedEarly is the error of everything that was planned and not done.
const endedEarly = "not done, because the run ended early"

// sending is the result of one upload.
type sending struct {
	action action
	err    error
}

// applier carries out what a comparison decided.
type applier struct {
	api          *client.Client
	settings     settings
	root         *os.Root
	maxFileBytes int64
	// deleteUpTo is the permission to delete documents of removed files.
	deleteUpTo int
	// pause waits between two requests. It returns early with an error when the context ends.
	pause  func(context.Context, time.Duration) error
	notice io.Writer
}

func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// apply uploads what is new, waits for it and then deletes what was replaced
// and, as far as it is allowed, the documents of removed files.
// It reports whether it sent anything, also with an error.
func (a *applier) apply(ctx context.Context, stored inventory, limit time.Duration) (r report, sent bool, err error) {
	deadline := time.Now().Add(limit)
	limited, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	first, err := readFolder(ctx, a.root, a.maxFileBytes, contents{})
	if err != nil {
		return report{}, false, err
	}
	planned := a.compare(first, stored, contents{})
	results, err := a.uploadAll(limited, first, planned)
	sent = len(results) > 0
	if err == nil {
		err = a.waitForAll(limited, planned, results)
	}
	early := func(err error) (report, bool, error) {
		unfinished := newReport(a.settings, first, stored.foreign, interrupted(planned, results))
		unfinished.Error = err.Error()
		return unfinished, sent, err
	}
	if err != nil {
		return early(err)
	}

	finishing, stop := context.WithDeadline(ctx, latest(deadline, time.Now().Add(finishTime)))
	defer stop()
	// The listing comes first, so the look at the folder is as close to the deletions as possible.
	var after inventory
	err = a.repeat(finishing, func() (listErr error) {
		after, listErr = listDocuments(finishing, a.api, a.settings)
		return listErr
	})
	if err != nil {
		return early(err)
	}
	second, err := readFolder(finishing, a.root, a.maxFileBytes, first)
	if err != nil {
		return early(err)
	}
	actions := a.compare(second, after, first)
	deleted, err := a.deleteAll(finishing, second, actions)
	r = newReport(a.settings, second, after.foreign, outcome(planned, actions, results))
	if err != nil {
		r.Error = err.Error()
	}
	return r, sent || deleted, err
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (a *applier) compare(folder contents, stored inventory, earlier contents) []action {
	return comparison{
		folder: folder, documents: stored.documents, docType: a.settings.DocType, deleteUpTo: a.deleteUpTo, earlier: earlier,
	}.decide()
}

func sends(kind actionKind) bool {
	return kind == actionUpload || kind == actionReplace || kind == actionMove || kind == actionRetry
}

// uploadAll sends the files one after the other. An error about one file is
// kept with it; only an error that ends the run is returned.
func (a *applier) uploadAll(ctx context.Context, folder contents, actions []action) (map[string]sending, error) {
	results := map[string]sending{}
	for _, act := range actions {
		if !sends(act.Kind) {
			continue
		}
		id, err := a.upload(ctx, folder, act)
		if errors.Is(err, errNotSent) {
			return results, interruption(ctx)
		}
		act.DocumentID, act.Error = id, ""
		results[act.Path] = sending{act, err}
		if errors.Is(err, errEndsRun) {
			return results, err
		}
	}
	return results, interruption(ctx)
}

// interruption returns the reason why a run has to end early. The time limit is
// none: what was done until then is compared and reported as usual.
func interruption(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil
	}
	return ctx.Err()
}

func (a *applier) upload(ctx context.Context, folder contents, act action) (string, error) {
	data, err := folder.bytesOf(a.root, act.Path)
	if err != nil {
		return "", err
	}
	// A retry starts with the number that failed. That ID can hold a document of
	// somebody else, so the lower numbers are tried as well.
	for i := range maxCopies {
		number := (act.copy + i) % maxCopies
		m := mark{Folder: a.settings.Folder, Path: act.Path, SHA256: folder.digests[act.Path], Copy: number}
		metadata := map[string]any{markField: m}
		maps.Copy(metadata, a.settings.Metadata)
		file := client.FileUpload{
			Filename: path.Base(act.Path), DocType: a.settings.DocType, Collection: a.settings.Collection,
			DocumentID: m.documentID(a.settings.Collection, a.settings.DocType).String(), Metadata: metadata,
		}
		err := a.repeat(ctx, func() error {
			// A canceled request may still read, so every try has its own reader.
			attempt := file
			attempt.Reader = bytes.NewReader(data)
			_, uploadErr := a.api.IngestFile(ctx, attempt)
			return uploadErr
		})
		// The ID can stay reserved by a deletion, or hold the text of older extraction rules.
		if statusOf(err) != http.StatusConflict {
			return file.DocumentID, err
		}
	}
	return "", fmt.Errorf("the service refused %d document IDs for this content", maxCopies)
}

// waitForAll waits until the service has processed the documents, or until the time limit.
func (a *applier) waitForAll(ctx context.Context, planned []action, results map[string]sending) error {
	var ids []string
	for _, act := range planned {
		if act.Kind == actionWait {
			ids = append(ids, act.DocumentID)
		} else if result, ok := results[act.Path]; ok && result.err == nil && sends(act.Kind) {
			ids = append(ids, result.action.DocumentID)
		}
	}
	if len(ids) > 0 {
		a.say("waiting until the service has processed %d documents", len(ids))
	}
	for _, id := range ids {
		if err := a.waitFor(ctx, id); err != nil || ctx.Err() != nil {
			return cmp.Or(interruption(ctx), err)
		}
	}
	return nil
}

// waitFor returns an error only when the run has to end. What became of the
// document, also when it is gone, is decided by the last comparison.
func (a *applier) waitFor(ctx context.Context, id string) error {
	for processing := true; processing && ctx.Err() == nil; {
		err := a.repeat(ctx, func() error {
			d, err := a.api.GetDocument(ctx, id)
			processing = err == nil && d.Status == statusProcessing
			return err
		})
		if errors.Is(err, errEndsRun) {
			return err
		}
		if processing {
			// The loop ends too when the context does.
			_ = a.pause(ctx, time.Second)
		}
	}
	return nil
}

// deleteAll carries out the deletions among the actions and keeps their errors
// in them. An action that still is a deletion afterwards was carried out.
func (a *applier) deleteAll(ctx context.Context, folder contents, actions []action) (deleted bool, err error) {
	if !slices.ContainsFunc(actions, func(act action) bool { return act.Kind == actionDelete }) {
		return false, nil
	}
	next := 0
	defer func() {
		if err != nil {
			for i := next; i < len(actions); i++ {
				if actions[i].Kind == actionDelete {
					actions[i].fail(endedEarly)
				}
			}
		}
	}()
	var active bool
	err = a.repeat(ctx, func() error {
		mode, modeErr := a.api.GetDeletionMode(ctx)
		active = modeErr == nil && mode.Active()
		return modeErr
	})
	if err != nil {
		return false, err
	}
	unfinished := 0
	for i := range actions {
		act := &actions[i]
		if act.Kind != actionDelete {
			continue
		}
		changed, err := a.deleteOne(ctx, folder, *act, active)
		if errors.Is(err, errNotSent) && !errors.Is(err, errBegun) {
			return deleted, err
		}
		next = i + 1
		switch {
		case changed != "":
			act.Kind, act.Reason = actionKeep, changed+"; the next run decides"
			continue
		case err != nil && !isGone(err):
			act.fail(err.Error())
		}
		deleted = true
		if errors.Is(err, errEndsRun) {
			return deleted, err
		}
		if !errors.Is(err, errBegun) {
			unfinished = 0
			continue
		}
		unfinished++
		if unfinished == maxUnfinished {
			return deleted, fmt.Errorf("%w: %d deletions in a row could not be finished: %w", errEndsRun, unfinished, err)
		}
	}
	return deleted, nil
}

// mayHaveBegun reports whether the service can have begun a deletion that it answered with err.
func mayHaveBegun(err error) bool {
	var refused *client.APIError
	return err != nil && (!errors.As(err, &refused) || refused.StatusCode == http.StatusInternalServerError || fromGateway(refused))
}

// deleteOne deletes one document. Before every request it looks at the file
// again: many deletions, or a busy service, can take long after the last look.
func (a *applier) deleteOne(ctx context.Context, folder contents, act action, active bool) (changed string, err error) {
	sent, begun := false, false
	request := func() (requestErr error) {
		changed = folder.changedSince(a.root, act.Path)
		if changed != "" && sent {
			// A deletion that has begun cannot be taken back, so it has to be finished.
			if _, requestErr = a.api.GetDocument(ctx, act.DocumentID); requestErr != nil {
				changed = ""
			}
			if requestErr != nil && !isGone(requestErr) {
				return requestErr
			}
		}
		if changed != "" {
			return nil
		}
		if !sent && ctx.Err() != nil {
			// The look at a large file takes time.
			return fmt.Errorf("%w: %w", errNotSent, ctx.Err())
		}
		sent = true
		if active {
			_, requestErr = a.api.DeleteDocumentIncarnation(ctx, act.DocumentID, act.incarnation)
		} else {
			// The ID follows from the content, so no other document can have taken it.
			_, requestErr = a.api.DeleteDocument(ctx, act.DocumentID)
		}
		// A later answer, for example that writes are paused, does not take it back.
		begun = begun || active && mayHaveBegun(requestErr)
		return requestErr
	}
	for try := range maxSilences {
		// With checkpointed deletion, a deletion that has begun is no longer
		// listed, so only this run can finish it. It needs the same incarnation.
		if try > 0 && (!active || statusOf(err) != http.StatusInternalServerError || a.pause(ctx, time.Second<<try) != nil) {
			break
		}
		err = a.repeat(ctx, request)
	}
	if err != nil && begun && !isGone(err) {
		err = fmt.Errorf("%w: %w; repeat the deletion with X-Document-Incarnation %s", errBegun, err, act.incarnation)
	}
	return changed, err
}

// fail turns a deletion that was not carried out into an error.
func (act *action) fail(message string) {
	act.Kind, act.Error, act.Reason = actionError, "delete the document ("+act.Reason+"): "+message, ""
}

// isGone reports that the service has no such document, for example because
// another run deleted it. A proxy can answer 404 too, but without the category.
func isGone(err error) bool {
	var refused *client.APIError
	return errors.As(err, &refused) && refused.StatusCode == http.StatusNotFound && refused.Code == "not_found"
}

// interrupted returns what a run did that ended before its last comparison: the
// uploads, and everything else that it planned as an error.
func interrupted(planned []action, results map[string]sending) []action {
	done := make([]action, 0, len(planned))
	for _, act := range planned {
		result, wasSent := results[act.Path]
		switch {
		case sends(act.Kind) && wasSent:
			act = result.action
			if result.err != nil {
				act.Kind, act.From, act.Error = actionError, "", result.err.Error()
			}
		case sends(act.Kind), act.Kind == actionWait:
			act.Kind, act.From, act.Error = actionError, "", endedEarly
		case act.Kind == actionDelete:
			act.fail(endedEarly)
		}
		done = append(done, act)
	}
	sortActions(done)
	return done
}

// outcome joins the uploads with the last comparison: what was done, and every
// difference that is left, as an error or as a document that stays.
func outcome(planned, actions []action, results map[string]sending) []action {
	due := map[string]bool{}
	for _, act := range planned {
		due[act.Path] = due[act.Path] || sends(act.Kind)
	}
	done := make([]action, 0, len(actions)+len(results))
	left := map[string]bool{}
	for _, act := range actions {
		result, wasSent := results[act.Path]
		if sends(act.Kind) || act.Kind == actionWait {
			left[act.Path] = true
		}
		switch act.Kind {
		case actionUpload, actionReplace, actionMove:
			act.Kind, act.From, act.Error = actionError, "", "changed during the run; the next run sends it"
			if !wasSent && due[act.Path] {
				act.Error = "not sent before the time limit"
			} else if result.err != nil {
				act.Error = result.err.Error()
			}
		case actionRetry:
			act.Kind, act.Error = actionError, "the service could not process it: "+act.Error
			if wasSent && result.err != nil {
				act.Error = result.err.Error()
			}
		case actionWait:
			act.Kind, act.Error = actionError, "still being processed at the time limit"
		}
		done = append(done, act)
	}
	for _, result := range results {
		// After a lost answer the last comparison shows that the document was stored.
		if !left[result.action.Path] {
			done = append(done, result.action)
		}
	}
	sortActions(done)
	return done
}

// repeat calls again while the service is busy, until the context ends. Without
// any answer it gives up earlier. The error ends the run if the service does not
// answer another request either. After the end of the context it calls nothing.
func (a *applier) repeat(ctx context.Context, call func() error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%w: %w", errNotSent, ctx.Err())
	}
	silences, said := 0, ""
	for {
		err := call()
		if err == nil || errors.Is(err, errNotSent) {
			return err
		}
		if ctx.Err() != nil {
			return fmt.Errorf("no answer before the end of the run: %w", ctx.Err())
		}
		var refused *client.APIError
		wait := time.Second << silences
		switch {
		case errors.As(err, &refused) && refused.StatusCode == http.StatusServiceUnavailable && slices.Contains([]string{"busy", "queue", "storage", "unavailable"}, refused.Code):
			silences, wait = 0, max(refused.RetryAfter, time.Second)
		case endsRun(err):
			return fmt.Errorf("%w: %w", errEndsRun, err)
		case errors.As(err, &refused) && !fromGateway(refused):
			return err
		default:
			silences++
			if silences == maxSilences {
				// A file can take longer than one request may last. The others can still be sent.
				if _, probeErr := a.api.GetDeletionMode(ctx); probeErr == nil {
					return err
				}
				return fmt.Errorf("%w: %w", errEndsRun, err)
			}
		}
		if text := err.Error(); text != said {
			said = text
			a.say("trying again: %s", text)
		}
		if a.pause(ctx, wait) != nil {
			return fmt.Errorf("no answer before the end of the run: %w", err)
		}
	}
}

func endsRun(err error) bool {
	var refused *client.APIError
	if errors.Is(err, errGrants) {
		return true
	}
	return errors.As(err, &refused) &&
		(refused.StatusCode == http.StatusUnauthorized || refused.StatusCode == http.StatusForbidden || refused.Code == "frozen")
}

// fromGateway reports an answer that a proxy gave in place of the service.
func fromGateway(refused *client.APIError) bool {
	return refused.Code == "http_error" && refused.StatusCode >= http.StatusBadGateway && refused.StatusCode <= http.StatusGatewayTimeout
}

func statusOf(err error) int {
	var refused *client.APIError
	if errors.As(err, &refused) {
		return refused.StatusCode
	}
	return 0
}

func (a *applier) say(format string, args ...any) {
	_, _ = fmt.Fprintf(a.notice, "quarry-folder: %s\n", printable(fmt.Sprintf(format, args...)))
}
