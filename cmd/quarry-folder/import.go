package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/client"
)

// likeness is a digest of the name, the type and the metadata of a document.
type likeness [sha256.Size]byte

func likenessOf(fileName *string, docType string, metadata map[string]any) (likeness, error) {
	if metadata == nil {
		metadata = map[string]any{}
	}
	// The keys of an object are sorted, and its numbers keep their digits.
	data, err := json.Marshal([]any{fileName, docType, metadata})
	return sha256.Sum256(data), err
}

// target is a document as the other installation stores it.
type target struct {
	likeness
	status, lastError string
}

// expected is a document of the copy that the other installation should have.
type expected struct {
	likeness
	id, name string
}

// pending is a document of the list that waits for room in the queue of the other installation.
type pending struct {
	entry *listEntry
	like  likeness
	// refusal is the answer that put it behind the others.
	refusal error
}

// importer stores the documents of a copy in another installation.
type importer struct {
	caller
	root       *os.Root
	collection string
	out        io.Writer
	documents  []expected

	// later holds the documents that the service had no room for, in the order of the list.
	later []pending
	// first decides when to wait while the list is read.
	first turns
	// tried is true after the first upload, also without an answer.
	tried                                   bool
	sent, imported, stored, missing, failed int
}

func runImport(ctx context.Context, args []string, env environment) (int, error) {
	flags := flag.NewFlagSet("import", flag.ContinueOnError)
	pinned := pinCollection(flags)
	limit := flags.Duration("time-limit", time.Hour, "")
	root, err := parseFolder(flags, args)
	if err != nil {
		return exitFailed, err
	}
	defer func() { _ = root.Close() }()
	if *limit <= 0 {
		return exitFailed, errors.New("--time-limit must be positive")
	}
	// The whole list is read before the first upload.
	seen := map[string]bool{}
	header, err := readList(root, listName, func(entry *listEntry) error {
		if seen[entry.DocumentID] {
			return errors.New("the document is listed twice")
		}
		seen[entry.DocumentID] = true
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return exitFailed, fmt.Errorf("the folder has no %s: no export has ended in it", listName)
	}
	if err == nil {
		err = pinned.check(listName, header.Collection)
	}
	if err != nil {
		return exitFailed, err
	}
	api, _, err := connect(env.getenv)
	if err != nil {
		return exitFailed, err
	}
	i := importer{caller: caller{api: api, pause: env.pause, notice: env.stderr}, root: root, collection: header.Collection, out: env.stdout}
	i.first.caller = &i.caller
	err = i.run(ctx, *limit)
	if err != nil {
		if !i.tried {
			return exitFailed, err
		}
		return exitDifferent, fmt.Errorf("the run ended early, and the next one continues: %w", err)
	}
	if i.missing+i.failed > 0 {
		return exitDifferent, nil
	}
	return exitInStep, nil
}

func (i *importer) run(ctx context.Context, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	limited, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	before, err := i.targets(limited)
	if err != nil {
		return err
	}
	_, err = readList(i.root, listName, func(entry *listEntry) error { return i.send(limited, entry, before) })
	if err == nil {
		err = i.sendLater(limited)
	}
	if err == nil {
		err = i.wait(limited, before)
	}
	if err != nil {
		return err
	}
	// After the time limit too, a last comparison says what is left.
	finishing, stop := context.WithDeadline(ctx, latest(deadline, time.Now().Add(finishTime)))
	defer stop()
	after, err := i.targets(finishing)
	if err != nil {
		return err
	}
	for _, d := range i.documents {
		i.compare(d, before, after)
	}
	_, err = fmt.Fprintf(i.out, "Collection %s: %d imported, %d already there (content not compared), %d not in the copy, %d errors.\n",
		printable(i.collection), i.imported, i.stored, i.missing, i.failed)
	return err
}

// targets lists the collection of the other installation.
func (i *importer) targets(ctx context.Context) (map[string]target, error) {
	found := map[string]target{}
	err := i.eachDocument(ctx, i.collection, func(d *client.DocumentIncarnationSummary) error {
		like, err := likenessOf(d.FileName, d.DocType, d.Metadata)
		t := target{likeness: like, status: d.Status}
		if d.LastError != nil {
			t.lastError = *d.LastError
		}
		found[d.ID] = t
		return err
	})
	return found, err
}

// send uploads one document that the other installation does not have. It returns
// an error only when the run has to end.
func (i *importer) send(ctx context.Context, entry *listEntry, before map[string]target) error {
	if entry.Path == "" {
		i.missing++
		why := entry.Error
		if why == "" {
			why = "it was " + entry.Status + " at the time of the export"
		}
		writeOutcome(i.out, "missing", entry.name(), entry.DocumentID, "the copy has no file: "+why)
		return nil
	}
	name := entry.FileName
	if entry.Kind == kindText {
		name = nil
	}
	like, err := likenessOf(name, entry.DocType, entry.Metadata)
	if err != nil {
		return err
	}
	t, ok := before[entry.DocumentID]
	if own, ownErr := likenessOf(entry.FileName, entry.DocType, entry.Metadata); ownErr == nil && t.likeness == own {
		// The installation that the text came from still has the name of the file.
		like = own
	}
	if !ok || t.status == statusFailed {
		i.tried = true
		err = i.try(ctx, pending{entry: entry, like: like})
		var full *noRoom
		if errors.As(err, &full) {
			// The documents behind it come first. How many are left is not known here.
			i.later = append(i.later, pending{entry, like, err})
			// The end of the context, also during the wait, is decided below.
			_ = i.first.refuse(ctx, full, maxRefusals)
			return interruption(ctx)
		}
		if err == nil {
			i.first.taken()
		}
		return err
	}
	i.documents = append(i.documents, expected{likeness: like, id: entry.DocumentID, name: entry.name()})
	return nil
}

// try uploads one document. It returns an error only when the run has to end or when the
// service has no room for the document now.
func (i *importer) try(ctx context.Context, p pending) error {
	err := i.upload(ctx, p.entry)
	if err != nil && ctx.Err() != nil && p.refusal != nil && interruption(ctx) == nil {
		// The time limit came during a request. The reason that matters is the refusal before it.
		i.fail(p.entry.name(), p.entry.DocumentID, fmt.Sprintf("no answer before the end of the run: %v", p.refusal))
		return nil
	}
	if errors.Is(err, errEndsRun) || interruption(ctx) != nil || errors.As(err, new(*noRoom)) {
		return err
	}
	if err != nil {
		i.fail(p.entry.name(), p.entry.DocumentID, err.Error())
		return nil
	}
	i.sent++
	i.documents = append(i.documents, expected{likeness: p.like, id: p.entry.DocumentID, name: p.entry.name()})
	return nil
}

// sendLater sends the documents that the service had no room for.
func (i *importer) sendLater(ctx context.Context) error {
	if ctx.Err() != nil {
		// The time limit came during the first round. Each document keeps its reason.
		for _, p := range i.later {
			i.fail(p.entry.name(), p.entry.DocumentID, fmt.Sprintf("no answer before the end of the run: %v", p.refusal))
		}
		return interruption(ctx)
	}
	return inTurns(ctx, &i.caller, i.later, func(p pending) error { return i.try(ctx, p) }, func(p pending, err error) {
		i.fail(p.entry.name(), p.entry.DocumentID, err.Error())
	})
}

func (i *importer) upload(ctx context.Context, entry *listEntry) error {
	data, err := loadFile(i.root, entry)
	if err != nil {
		return err
	}
	if entry.Kind == kindText {
		if !utf8.Valid(data) {
			return errors.New("the text is not valid UTF-8")
		}
		return i.repeat(ctx, func() error {
			_, sendErr := i.api.Ingest(ctx, client.IngestRequest{
				DocumentID: entry.DocumentID, Content: string(data), DocType: entry.DocType, Collection: i.collection, Metadata: entry.Metadata,
			})
			return forUpload(sendErr)
		})
	}
	return i.repeat(ctx, func() error {
		// A canceled request may still read, so every try has its own reader.
		_, sendErr := i.api.IngestFile(ctx, client.FileUpload{
			Reader: bytes.NewReader(data), Filename: *entry.FileName, DocumentID: entry.DocumentID, Encoding: entry.Encoding,
			DocType: entry.DocType, Collection: i.collection, Metadata: entry.Metadata,
		})
		return forUpload(sendErr)
	})
}

// wait waits until the service has processed the documents that were not completed.
func (i *importer) wait(ctx context.Context, before map[string]target) error {
	if i.sent > 0 {
		i.say("waiting until the service has processed %d documents", i.sent)
	}
	for _, d := range i.documents {
		if before[d.id].status == statusCompleted {
			continue
		}
		if err := i.waitFor(ctx, d.id); err != nil {
			return err
		}
	}
	return interruption(ctx)
}

// compare decides about one document by what the other installation has at the end.
func (i *importer) compare(d expected, before, after map[string]target) {
	t, ok := after[d.id]
	switch {
	case !ok:
		i.fail(d.name, d.id, "the document disappeared during the run")
	case t.status == statusFailed:
		i.fail(d.name, d.id, "the service could not process it: "+t.lastError)
	case t.status != statusCompleted:
		i.fail(d.name, d.id, "still being processed at the time limit")
	case t.likeness != d.likeness:
		i.fail(d.name, d.id, "the service has it with another name, type or metadata, and keeps those")
	case before[d.id].status == statusCompleted:
		i.stored++
	default:
		i.imported++
	}
}

func (i *importer) fail(name, id, why string) {
	i.failed++
	writeOutcome(i.out, "error", name, id, why)
}
