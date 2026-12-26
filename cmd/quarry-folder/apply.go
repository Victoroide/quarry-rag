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
	// maxChanges is the number of requests for the metadata of one document. It
	// is enough to remove as many fields as the metadata of a document can hold.
	maxChanges = 200
	// maxRefusals is the number of uploads in a row that may find no room in the queue before
	// the program waits. It is small, because a full queue refuses every file that is left.
	maxRefusals = 20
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

// errNoWaiting marks a refusal that lasts until somebody changes the service.
var errNoWaiting = errors.New("waiting does not help")

// noRoom is the refusal of an upload because the queue of the service has no room for it. A scan can
// get it while the service takes every other file, so the file goes behind the others; see inTurns.
type noRoom struct{ refusal *client.APIError }

func (e *noRoom) Error() string { return e.refusal.Error() }
func (e *noRoom) Unwrap() error { return e.refusal }

// forUpload marks the answer to an upload that has no room, and passes every other answer on.
func forUpload(err error) error {
	var refused *client.APIError
	if errors.As(err, &refused) && refused.StatusCode == http.StatusServiceUnavailable && refused.Code == "queue" {
		return &noRoom{refused}
	}
	return err
}

// errNoChanges is the answer of a service that cannot change metadata.
var errNoChanges = errors.New("the service cannot change metadata; it needs version 0.9.0")

// sending is the result of one upload.
type sending struct {
	action action
	// mark is the one that was sent.
	mark mark
	err  error
}

// caller sends requests again while the service is busy.
type caller struct {
	api *client.Client
	// pause waits between two requests. It returns early with an error when the context ends.
	pause  func(context.Context, time.Duration) error
	notice io.Writer
}

// applier carries out what a comparison decided.
type applier struct {
	caller
	settings     settings
	root         *os.Root
	maxFileBytes int64
	// deleteUpTo is the permission to delete documents of removed files.
	deleteUpTo int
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

// apply uploads what is new, waits for it, and then changes metadata and deletes
// what was replaced and, as far as it is allowed, the documents of removed files.
// It reports whether it sent anything, also with an error.
func (a *applier) apply(ctx context.Context, stored inventory, limit time.Duration) (r report, sent bool, err error) {
	deadline := time.Now().Add(limit)
	limited, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	first, err := readFolder(ctx, a.root, a.maxFileBytes, contents{}, a.settings.leaveOut...)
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
	err = a.adoptAll(finishing, results, &after)
	if err != nil {
		return early(err)
	}
	second, err := readFolder(finishing, a.root, a.maxFileBytes, first, a.settings.leaveOut...)
	if err != nil {
		return early(err)
	}
	actions := a.compare(second, after, first)
	wrote, err := a.changeAll(finishing, actions)
	if err == nil {
		var deleted bool
		deleted, err = a.deleteAll(finishing, second, actions)
		wrote = wrote || deleted
	}
	if err != nil {
		for i := range actions {
			if act := &actions[i]; !act.done && (act.Kind == actionChange || act.Kind == actionDelete) {
				act.fail(endedEarly)
			}
		}
	}
	r = newReport(a.settings, second, after.foreign, outcome(planned, actions, results, after.documents))
	if err != nil {
		r.Error = err.Error()
	}
	return r, sent || wrote, err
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

// uploadAll sends the files in the order of their paths; a file without room in the
// queue goes behind the others (see inTurns). An error about one file is kept with
// it; only an error that ends the run is returned.
func (a *applier) uploadAll(ctx context.Context, folder contents, actions []action) (map[string]sending, error) {
	results := map[string]sending{}
	var due []action
	for _, act := range actions {
		if sends(act.Kind) {
			due = append(due, act)
		}
	}
	err := inTurns(ctx, &a.caller, due, func(act action) error {
		m, answer, err := a.upload(ctx, folder, act)
		if errors.Is(err, errNotSent) {
			return errNotSent
		}
		ended := false
		if earlier := results[act.Path].err; err != nil && ctx.Err() != nil && errors.As(earlier, new(*noRoom)) {
			// The run ended during a request. The reason that matters is the refusal before it.
			err, ended = fmt.Errorf("no answer before the end of the run: %w", earlier), true
		}
		act.DocumentID, act.Error, act.Hidden, act.Attachments = "", "", answer.Hidden, answer.Attachments
		if m.Path != "" {
			act.DocumentID = a.idOf(m)
		}
		results[act.Path] = sending{act, m, err}
		if errors.Is(err, errEndsRun) || !ended && errors.As(err, new(*noRoom)) {
			return err
		}
		return nil
	}, func(act action, err error) {
		result := results[act.Path]
		result.err = err
		results[act.Path] = result
	})
	if errors.Is(err, errEndsRun) {
		return results, err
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

func (a *applier) idOf(m mark) string {
	return m.documentID(a.settings.Collection, a.settings.DocType).String()
}

// metadataWith returns the metadata of the settings file with a mark.
func (a *applier) metadataWith(m mark) map[string]any {
	metadata := map[string]any{markField: m}
	maps.Copy(metadata, a.settings.Metadata)
	return metadata
}

// upload sends one file and returns the mark of the document that has it, and what the service
// answered about parts of the file that it left out or that the file hides.
func (a *applier) upload(ctx context.Context, folder contents, act action) (mark, client.IngestResponse, error) {
	data, err := folder.bytesOf(a.root, act.Path)
	if err != nil {
		return mark{}, client.IngestResponse{}, err
	}
	// A retry starts with the number that failed. That ID can hold a document of
	// somebody else, so the lower numbers are tried as well.
	for i := range maxCopies {
		number := (act.copy + i) % maxCopies
		m := mark{Folder: a.settings.Folder, Path: act.Path, SHA256: folder.digests[act.Path], Copy: number, Fields: fieldNames(a.settings.Metadata)}
		file := client.FileUpload{
			Filename: path.Base(act.Path), DocType: a.settings.DocType, Collection: a.settings.Collection,
			DocumentID: a.idOf(m), Metadata: a.metadataWith(m),
		}
		if folder.encoded[act.Path] {
			file.Encoding = a.settings.TextEncoding
		}
		var answer client.IngestResponse
		err := a.repeat(ctx, func() error {
			// A canceled request may still read, so every try has its own reader.
			attempt := file
			attempt.Reader = bytes.NewReader(data)
			response, uploadErr := a.api.IngestFile(ctx, attempt)
			if uploadErr == nil {
				answer = *response
				if answer.Hidden != nil && *answer.Hidden == (client.HiddenParts{}) {
					answer.Hidden = nil // Nothing to report.
				}
			}
			return forUpload(uploadErr)
		})
		// The ID can stay reserved by a deletion, or hold the text of older extraction rules.
		if statusOf(err) != http.StatusConflict {
			return m, answer, err
		}
	}
	return mark{}, client.IngestResponse{}, fmt.Errorf("the service refused %d document IDs for this content", maxCopies)
}

// adoptAll writes the mark again for documents that took an upload and are not
// listed as documents of the folder, because somebody removed or changed it.
func (a *applier) adoptAll(ctx context.Context, results map[string]sending, stored *inventory) error {
	listed := map[string]bool{}
	for i := range stored.documents {
		d := &stored.documents[i]
		listed[d.ID] = true
		if result := results[d.Path]; result.err == nil && result.action.DocumentID == d.ID {
			// The service took the file for this text, so it does not read files of this type.
			d.asText = false
		}
	}
	for path, result := range results {
		if result.err != nil || listed[result.action.DocumentID] {
			continue
		}
		d, wrote, err := a.adopt(ctx, result)
		if errors.Is(err, errEndsRun) {
			return err
		}
		if err == nil {
			stored.add(d, a.settings)
		}
		if wrote {
			stored.foreign--
			result.action.Reason = "wrote " + markField + " again"
		}
		result.err = err
		results[path] = result
	}
	return nil
}

// adopt needs no other proof than the answer to the upload: the ID follows from
// the folder, the path and the content, and the service compared the content.
func (a *applier) adopt(ctx context.Context, result sending) (found *client.DocumentIncarnationSummary, wrote bool, err error) {
	id := result.action.DocumentID
	err = a.repeat(ctx, func() (readErr error) {
		found, readErr = a.api.GetDocumentWithOptions(ctx, id, client.DocumentOptions{IncludeIncarnation: true, IncludeMetadata: true})
		return readErr
	})
	if isGone(err) {
		return nil, false, errors.New("the document disappeared during the run; the next run sends the file again")
	}
	if err != nil {
		return nil, false, err
	}
	if m, ok := readMark(found.ID, found.Collection, found.DocType, found.Metadata); ok && m.Folder == a.settings.Folder {
		// Only the listing missed it.
		return found, false, nil
	}
	if found.DocType != a.settings.DocType {
		return nil, false, fmt.Errorf("its document %s has the type %q; delete it by hand", id, found.DocType)
	}
	found.Metadata, err = a.change(ctx, id, client.DocumentChangeRequest{SetMetadata: a.metadataWith(result.mark), Incarnation: found.Incarnation})
	return found, err == nil, err
}

// change sends one metadata change and returns the metadata after it.
func (a *applier) change(ctx context.Context, id string, request client.DocumentChangeRequest) (map[string]any, error) {
	var answer *client.DocumentChangeResponse
	err := a.repeat(ctx, func() (changeErr error) {
		answer, changeErr = a.api.UpdateDocument(ctx, id, request)
		return changeErr
	})
	if statusOf(err) == http.StatusMethodNotAllowed {
		return nil, errNoChanges
	}
	if err != nil {
		return nil, err
	}
	return answer.Metadata, nil
}

// changeAll carries out the metadata changes among the actions and keeps their errors in them.
func (a *applier) changeAll(ctx context.Context, actions []action) (changed bool, err error) {
	unsupported := false
	for i := range actions {
		act := &actions[i]
		if act.Kind != actionChange {
			continue
		}
		if ctx.Err() != nil {
			return changed, ctx.Err()
		}
		err := errNoChanges
		if !unsupported {
			err = a.changeOne(ctx, *act)
			changed = true
		}
		unsupported = errors.Is(err, errNoChanges)
		if err != nil {
			act.fail(err.Error())
		}
		act.done = err == nil
		if errors.Is(err, errEndsRun) {
			return changed, err
		}
	}
	return changed, nil
}

// changeOne repeats while the answer shows that fields are left to remove,
// because one request removes a limited number of them.
func (a *applier) changeOne(ctx context.Context, act action) error {
	next := act.change
	for range maxChanges {
		metadata, err := a.change(ctx, act.DocumentID, client.DocumentChangeRequest{SetMetadata: next.set, RemoveMetadata: next.remove, Incarnation: act.incarnation})
		if err != nil {
			return err
		}
		m, ok := readMark(act.DocumentID, a.settings.Collection, a.settings.DocType, metadata)
		if !ok {
			break
		}
		left := changeOf(a.settings.Metadata, m, metadata)
		if left == nil {
			return nil
		}
		if len(next.remove) < maxRemovals {
			break
		}
		next = left
	}
	return errors.New("somebody else changed the metadata at the same time; the next run repeats it")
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
func (c *caller) waitFor(ctx context.Context, id string) error {
	for processing := true; processing && ctx.Err() == nil; {
		err := c.repeat(ctx, func() error {
			d, err := c.api.GetDocument(ctx, id)
			processing = err == nil && d.Status == statusProcessing
			return err
		})
		if errors.Is(err, errEndsRun) {
			return err
		}
		if processing {
			// The loop ends too when the context does.
			_ = c.pause(ctx, time.Second)
		}
	}
	return nil
}

// deleteAll carries out the deletions among the actions and keeps their errors in them.
func (a *applier) deleteAll(ctx context.Context, folder contents, actions []action) (deleted bool, err error) {
	if !slices.ContainsFunc(actions, func(act action) bool { return act.Kind == actionDelete }) {
		return false, nil
	}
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
		switch {
		case changed != "":
			act.Kind, act.Reason = actionKeep, changed+"; the next run decides"
			continue
		case err != nil && !isGone(err):
			act.fail(err.Error())
		}
		act.done = act.Kind == actionDelete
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
		var refused *client.APIError
		if errors.As(requestErr, &refused) && refused.StatusCode == http.StatusServiceUnavailable && refused.Code == "storage" {
			// For an upload the store is not available for a moment. For a
			// deletion the service has no settings for the store of the document.
			requestErr = fmt.Errorf("%w: %w", errNoWaiting, requestErr)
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

// fail turns a change or a deletion that was not carried out into an error.
func (act *action) fail(message string) {
	what := "delete the document"
	if act.Kind == actionChange {
		what = "change the metadata"
	}
	act.Kind, act.Error, act.Reason = actionError, what+" ("+act.Reason+"): "+message, ""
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
		case act.Kind == actionDelete, act.Kind == actionChange:
			act.fail(endedEarly)
		}
		done = append(done, act)
	}
	sortActions(done)
	return done
}

// outcome joins the uploads with the last comparison: what was done, and every
// difference that is left, as an error or as a document that stays.
func outcome(planned, actions []action, results map[string]sending, stored []document) []action {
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
	byID := map[string]document{}
	for _, d := range stored {
		byID[d.ID] = d
	}
	for _, result := range results {
		d, listed := byID[result.action.DocumentID]
		// A failed document, or a table that is stored as plain text, still needs its file. So it does
		// not show that the service took this upload.
		needsFile := d.Status == statusFailed || d.asText
		switch {
		case left[result.action.Path]:
		case result.err != nil && (!listed || needsFile):
			// The file is gone or no longer differs from what is stored, but this upload failed.
			act := result.action
			act.Kind, act.From, act.Error = actionError, "", result.err.Error()
			done = append(done, act)
		case listed && d.Status == statusFailed:
			// The service took the file but could not process it, and the file is gone or no longer differs.
			act := result.action
			act.Kind, act.From, act.Error = actionError, "", "the service could not process it: "+d.LastError
			done = append(done, act)
		default:
			// After a lost answer the last comparison shows that the document was stored.
			done = append(done, result.action)
		}
	}
	sortActions(done)
	return done
}

// repeat calls again while the service is busy, until the context ends. Without
// any answer it gives up earlier. The error ends the run if the service does not
// answer another request either. After the end of the context it calls nothing.
func (c *caller) repeat(ctx context.Context, call func() error) error {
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
		case errors.Is(err, errNoWaiting), errors.As(err, new(*noRoom)):
			return err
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
				if _, probeErr := c.api.GetDeletionMode(ctx); probeErr == nil {
					return err
				}
				return fmt.Errorf("%w: %w", errEndsRun, err)
			}
		}
		if text := err.Error(); text != said {
			said = text
			c.say("trying again: %s", text)
		}
		if c.pause(ctx, wait) != nil {
			return fmt.Errorf("no answer before the end of the run: %w", err)
		}
	}
}

// turns decides when to wait for room in the queue. The answer does not say whether only scans
// have no room or the whole queue is full, and the service reads each file before it refuses it.
type turns struct {
	*caller
	// refused counts the refusals in a row, and delay is the longest wait that they asked for.
	refused int
	delay   time.Duration
	said    string
}

func (t *turns) taken() { t.refused, t.delay = 0, 0 }

// refuse counts a refusal. It waits, as long as the service asks, when all items that are
// left were refused in a row, or maxRefusals of them.
func (t *turns) refuse(ctx context.Context, full *noRoom, left int) error {
	t.refused++
	t.delay = max(t.delay, full.refusal.RetryAfter)
	if t.refused < min(left, maxRefusals) {
		return nil
	}
	if text := full.Error(); text != t.said {
		t.said = text
		t.say("trying again: %s", text)
	}
	delay := max(t.delay, time.Second)
	t.taken()
	return t.pause(ctx, delay)
}

// inTurns calls send for each item in order. An item that the service has no room for is not
// repeated at once: the others come first, and the refused ones follow in the same order; see
// turns for the waiting. send keeps the result of an item. It returns noRoom to put the item
// behind the others, and nil when the item is done, also with an error that only concerns the
// item. Any other error ends the run, and inTurns returns it. At that end, and at the end of the
// context, keep is called with the last refusal for each item that was refused and is not done.
func inTurns[T any](ctx context.Context, c *caller, items []T, send func(T) error, keep func(T, error)) error {
	type entry struct {
		item    T
		refusal error
	}
	left := make([]entry, len(items))
	for i, item := range items {
		left[i].item = item
	}
	end := func(rest []entry, err error) error {
		for _, e := range rest {
			if e.refusal != nil {
				keep(e.item, fmt.Errorf("no answer before the end of the run: %w", e.refusal))
			}
		}
		return err
	}
	waiting := turns{caller: c}
	for len(left) > 0 && ctx.Err() == nil {
		var next []entry
		for i, e := range left {
			err := send(e.item)
			var full *noRoom
			switch {
			case err == nil:
				waiting.taken()
			case errors.As(err, &full):
				next = append(next, entry{e.item, err})
				if waiting.refuse(ctx, full, len(next)+len(left)-i-1) != nil {
					return end(append(next, left[i+1:]...), nil)
				}
			default:
				if !errors.Is(err, errEndsRun) {
					// The run ended before or during this request, so the refusal before it counts.
					next = append(next, e)
				}
				return end(append(next, left[i+1:]...), err)
			}
		}
		left = next
	}
	return end(left, nil)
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

func (c *caller) say(format string, args ...any) {
	_, _ = fmt.Fprintf(c.notice, "quarry-folder: %s\n", printable(fmt.Sprintf(format, args...)))
}
