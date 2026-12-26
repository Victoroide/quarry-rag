package main

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/google/uuid"
)

// maxDownloads is the number of addresses that one original file may need. An
// address can expire before its download begins.
const maxDownloads = 3

// These mark a document that is not any more what the listing said.
var (
	errReplaced = errors.New("the document changed during the run; the next run copies it")
	errDeleted  = errors.New("the document was deleted")
)

// eachDocument lists a collection with metadata, 100 documents at a time and in
// the order of their IDs. An empty name stands for the documents without a collection.
func (c *caller) eachDocument(ctx context.Context, collection string, visit func(*client.DocumentIncarnationSummary) error) error {
	opts := client.ListOptions{Limit: 100, Collection: collection, IncludeMetadata: true, IncludeExtraction: true}
	last := ""
	for {
		var page *client.DocumentIncarnationPage
		err := c.repeat(ctx, func() (listErr error) {
			page, listErr = c.api.ListDocumentsWithIncarnation(ctx, opts)
			return listErr
		})
		if err != nil {
			return explainListing(ctx, c.api, err)
		}
		for i := range page.Documents {
			d := &page.Documents[i]
			// The ID becomes a file name, and the order rules out an endless listing.
			if !isDocumentID(d.ID) || d.ID <= last {
				return errors.New("the document listing is not in the order of the IDs")
			}
			last = d.ID
			// Without a name, the service lists the documents of every collection.
			if d.Collection != collection {
				continue
			}
			// The service writes this field again, and its size does not count.
			delete(d.Metadata, "doc_type")
			if err := visit(d); err != nil {
				return err
			}
		}
		if page.NextAfter == nil {
			return nil
		}
		if *page.NextAfter <= opts.After {
			return errors.New("the document listing does not advance")
		}
		opts.After = *page.NextAfter
	}
}

// exporter copies a collection into a folder.
type exporter struct {
	caller
	root       *os.Root
	collection string
	// bucket downloads original files. It knows nothing of the service token.
	bucket *http.Client
	// known holds the files that earlier runs finished, without names and metadata.
	known map[string]listEntry
	// continues is true with the journal of a run that ended early.
	continues bool
	journal   io.Writer
	list      io.Writer
	out       io.Writer
	// paths holds the files of the new list by the ID of their document.
	paths map[string]string
	// last holds the documents of the last list, with true for one that had a file.
	last map[string]bool
	// lifetimes holds every document of earlier runs with its incarnation.
	lifetimes map[lifetime]bool
	// noText is the refusal of the service to return text. It is the same for every document.
	noText error

	listed, copied, unchanged, waiting, failed, deleted int
}

// lifetime is one stored state of a document. Another installation gives a document a new
// incarnation, also when an import stores it there under the same ID.
type lifetime struct{ id, incarnation string }

func runExport(ctx context.Context, args []string, env environment) (int, error) {
	flags := flag.NewFlagSet("export", flag.ContinueOnError)
	pinned := pinCollection(flags)
	newSource := flags.Bool("new-source", false, "")
	folder, err := parseArguments(flags, args)
	if err != nil {
		return exitFailed, err
	}
	if pinned.collection == nil {
		return exitFailed, errors.New("--collection is required")
	}
	collection, err := textutil.NormalizeLabel(*pinned.collection)
	if err != nil {
		return exitFailed, fmt.Errorf("--collection %w", err)
	}
	api, timeout, err := connect(env.getenv)
	if err != nil {
		return exitFailed, err
	}
	root, err := openNewFolder(folder)
	if err != nil {
		return exitFailed, err
	}
	defer func() { _ = root.Close() }()
	e := exporter{
		caller: caller{api: api, pause: env.pause, notice: env.stderr}, root: root, collection: collection, out: env.stdout,
		bucket: newBucketClient(timeout), known: map[string]listEntry{}, paths: map[string]string{},
		last: map[string]bool{}, lifetimes: map[lifetime]bool{},
	}
	err = e.readKnown()
	if err == nil && !*newSource {
		err = e.checkSource(ctx)
	}
	if err != nil {
		return exitFailed, err
	}
	err = e.run(ctx)
	if err != nil {
		if e.listed == 0 {
			if len(e.known) == 0 {
				// Without a document, the folder stays free for another collection.
				for _, name := range []string{journalName, nextListName, filesName} {
					_ = e.root.Remove(name)
				}
			}
			return exitFailed, err
		}
		return exitDifferent, fmt.Errorf("the run ended early, and the next one continues: %w", err)
	}
	if e.waiting+e.failed > 0 {
		return exitDifferent, nil
	}
	return exitInStep, nil
}

// openNewFolder opens a folder and makes it first if it is not there. The copy
// can be confidential, so only its owner can read a new folder.
func openNewFolder(name string) (*os.Root, error) {
	root, err := os.OpenRoot(name)
	if !errors.Is(err, fs.ErrNotExist) {
		return root, err
	}
	name = filepath.Clean(name)
	parent, err := os.OpenRoot(filepath.Dir(name))
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	err = parent.Mkdir(filepath.Base(name), 0o700)
	if err != nil {
		return nil, err
	}
	return parent.OpenRoot(filepath.Base(name))
}

// newBucketClient follows no redirect, so a file comes from the address that the
// service signed or not at all.
func newBucketClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     &http.Transport{Proxy: http.ProxyFromEnvironment, DisableCompression: true, IdleConnTimeout: time.Minute},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// readKnown reads the list and the journal of earlier runs. It refuses a folder
// that belongs to another collection or to something else.
func (e *exporter) readKnown() error {
	found := false
	for _, name := range []string{listName, journalName} {
		header, err := readList(e.root, name, func(entry *listEntry) error {
			e.remember(entry)
			if name == listName {
				e.last[entry.DocumentID] = entry.Path != ""
			}
			if entry.Path != "" {
				entry.FileName, entry.Metadata = nil, nil
				e.known[entry.DocumentID] = *entry
			}
			return nil
		})
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		found = true
		// A journal without its first line has nothing in it yet.
		if err != nil && (name == listName || header.Version != 0) {
			return err
		}
		if err == nil && header.Collection != e.collection {
			return fmt.Errorf("the folder has a copy of the collection %q", header.Collection)
		}
		e.continues = err == nil && name == journalName
	}
	if found {
		// After --new-source, the earlier source is known from the kept list.
		_, _ = readList(e.root, oldListName, func(entry *listEntry) error {
			e.remember(entry)
			return nil
		})
		return nil
	}
	entries, err := fs.ReadDir(e.root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// A file manager can leave hidden files in a new folder.
		if !strings.HasPrefix(entry.Name(), ".") {
			return fmt.Errorf("the folder has no %s and is not empty; name a new folder", listName)
		}
	}
	return nil
}

func (e *exporter) remember(entry *listEntry) {
	if entry.Incarnation != "" {
		e.lifetimes[lifetime{entry.DocumentID, entry.Incarnation}] = true
	}
}

// checkSource stops before anything is changed when the service has documents, but none as
// an earlier run saw it. Then the address is most likely that of another installation, for
// example of the one that has just imported the copy.
func (e *exporter) checkSource(ctx context.Context) error {
	if len(e.lifetimes) == 0 {
		return nil
	}
	errSame := errors.New("the service has a document of the copy")
	there := 0
	err := e.eachDocument(ctx, e.collection, func(d *client.DocumentIncarnationSummary) error {
		there++
		// Without an incarnation, nothing tells two installations apart.
		if d.Incarnation == "" || e.lifetimes[lifetime{d.ID, d.Incarnation}] {
			return errSame
		}
		return nil
	})
	if errors.Is(err, errSame) {
		return nil
	}
	if err != nil || there == 0 {
		return err // A run that finds no document has its own message.
	}
	return fmt.Errorf("nothing was changed: none of the documents in the collection %q is stored as this copy has it (%d looked at). "+
		"QUARRY_URL probably names another installation than the one that was copied. Set the address of that one, name a new folder, "+
		"or add --new-source if all documents were stored again", e.collection, there)
}

func (e *exporter) run(ctx context.Context) error {
	header := listHeader{Version: listVersion, Collection: e.collection}
	var journal *os.File
	var err error
	if e.continues {
		if journal, err = e.root.OpenFile(journalName, os.O_APPEND|os.O_WRONLY, 0); err == nil {
			// Its last line can be cut.
			_, err = journal.WriteString("\n")
		}
	} else if journal, err = createFile(e.root, journalName); err == nil {
		err = writeLine(journal, header)
	}
	if err != nil {
		return err
	}
	defer func() { _ = journal.Close() }()
	e.journal = journal
	if err = e.root.Mkdir(filesName, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	next, err := createFile(e.root, nextListName)
	if err != nil {
		return err
	}
	defer func() { _ = next.Close() }()
	// The first line says at the end whether the list is complete. A space keeps its length.
	list := bufio.NewWriter(next)
	e.list = list
	err = writeLine(list, header)
	if err == nil {
		err = e.eachDocument(ctx, e.collection, func(d *client.DocumentIncarnationSummary) error { return e.copyDocument(ctx, d) })
	}
	if err == nil && e.listed == 0 {
		// The name or the address can be a wrong one, and only an earlier list has the names and the metadata.
		err = fmt.Errorf("the service has no document of the collection %q, so nothing was copied or replaced", e.collection)
	}
	if err == nil {
		err = list.Flush()
	}
	if err == nil && e.waiting+e.failed == 0 {
		var line strings.Builder
		err = writeLine(&line, header)
		_, writeErr := next.WriteAt([]byte(strings.TrimSuffix(line.String(), "false}\n")+"true }\n"), 0)
		err = errors.Join(err, writeErr)
	}
	if err == nil {
		err = next.Sync()
	}
	// A second export replaces the file with its own, which is not complete.
	if mine, statErr := next.Stat(); err == nil {
		there, thereErr := e.root.Lstat(nextListName)
		if statErr != nil || thereErr != nil || !os.SameFile(mine, there) {
			err = errors.New("another export writes into the same folder; run one at a time")
		}
	}
	err = errors.Join(err, next.Close(), journal.Close())
	if err != nil {
		return err
	}
	err = e.keepLastList()
	if err == nil {
		err = e.root.Rename(nextListName, listName)
	}
	if err == nil {
		err = e.root.Remove(journalName)
	}
	if err != nil {
		return err
	}
	return e.report()
}

// keepLastList copies the last list when the new one lacks a document of it, or the file of
// one. Only a list has the true names, the types and the metadata. The last list stays in its
// place until the new one replaces it, so a run that ends here loses nothing.
func (e *exporter) keepLastList() error {
	lacking := 0
	for id, hadFile := range e.last {
		if path, listed := e.paths[id]; !listed || hadFile && path == "" {
			lacking++
		}
	}
	if lacking == 0 {
		return nil
	}
	last, err := e.root.Open(listName)
	if err != nil {
		return err
	}
	defer func() { _ = last.Close() }()
	const temporary = oldListName + ".part"
	kept, err := createFile(e.root, temporary)
	if err != nil {
		return err
	}
	_, err = io.Copy(kept, last)
	if err == nil {
		err = kept.Sync()
	}
	err = errors.Join(err, kept.Close())
	if err == nil {
		err = e.root.Rename(temporary, oldListName)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("keep the last list: %w", err), e.root.Remove(temporary))
	}
	_, err = fmt.Fprintf(e.out, "%-8s %s (the last list; %d of its documents are not in the new one or have no file there)\n", "kept", oldListName, lacking)
	return err
}

// copyDocument writes the file and the line of one document. It returns an error
// only when the run has to end.
func (e *exporter) copyDocument(ctx context.Context, d *client.DocumentIncarnationSummary) error {
	entry := listEntry{DocumentID: d.ID, Incarnation: d.Incarnation, FileName: d.FileName, DocType: d.DocType, Metadata: d.Metadata, Status: d.Status}
	e.listed++
	switch {
	case d.Status == statusFailed:
		entry.Error = "the service could not process the document"
		if d.LastError != nil {
			entry.Error += ": " + *d.LastError
		}
	case d.Status != statusCompleted:
		e.waiting++
		writeOutcome(e.out, "waiting", entry.name(), d.ID, "the service is processing the document; the next run copies it")
	case e.has(d):
		known := e.known[d.ID]
		entry.Kind, entry.Path, entry.SHA256, entry.Encoding = known.Kind, known.Path, known.SHA256, known.Encoding
		e.unchanged++
	default:
		data, kind, err := e.fetch(ctx, d)
		switch {
		case errors.Is(err, errDeleted):
			e.deleted++
			return nil
		case errors.Is(err, errEndsRun), ctx.Err() != nil:
			return errors.Join(err, ctx.Err())
		case err != nil:
			entry.Error = err.Error()
		default:
			entry.Kind, entry.Path, entry.SHA256 = kind, pathOf(d.ID, kind, d.FileName), digestOf(data)
			entry.Encoding = encodingOf(d, kind, data)
			err = saveFile(e.root, entry.Path, filesName+"/"+d.ID+".part", data)
			if err == nil {
				err = writeLine(e.journal, entry)
			}
			if err != nil {
				return err
			}
			e.copied++
		}
	}
	if entry.Error != "" {
		e.failed++
		writeOutcome(e.out, "error", entry.name(), d.ID, entry.Error)
	}
	e.paths[d.ID] = entry.Path
	return writeLine(e.list, entry)
}

// has reports whether an earlier run copied the document and its file is undamaged.
func (e *exporter) has(d *client.DocumentIncarnationSummary) bool {
	known, ok := e.known[d.ID]
	if !ok || d.Incarnation == "" || known.Incarnation != d.Incarnation {
		return false
	}
	if known.Kind == kindText && d.FileType != nil && *d.FileType == typeOfWorkbooks && d.FileName != nil && *d.FileName != "" {
		return false // A program before 0.17.0 copied it as text.
	}
	_, err := loadFile(e.root, &known)
	return err == nil
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// fetch returns the original file of a document, or its text if it has none. The text of a table
// or a workbook becomes a file again, because an import could not tell it from plain text.
func (e *exporter) fetch(ctx context.Context, d *client.DocumentIncarnationSummary) (data []byte, kind string, err error) {
	if d.S3Key == nil || d.FileName == nil || *d.FileName == "" {
		data, err = e.text(ctx, d)
		if err != nil || d.FileType == nil || d.FileName == nil || *d.FileName == "" {
			return data, kindText, err
		}
		switch *d.FileType {
		case typeOfTables:
			return domain.TableFile(string(data)), kindFile, nil
		case typeOfWorkbooks:
			book, reason := extractor.WorkbookFile(ctx, string(data))
			if reason == nil {
				return book, kindFile, nil
			}
			writeOutcome(e.out, "text", *d.FileName, d.ID, "copied as text and not as a workbook: "+reason.Error())
		}
		return data, kindText, ctx.Err()
	}
	data, err = e.original(ctx, d.ID)
	if err != nil && !isGone(err) {
		return nil, "", err
	}
	// The address says nothing about the incarnation of its file.
	if stateErr := e.stillThere(ctx, d); stateErr != nil {
		return nil, "", stateErr
	}
	return data, kindFile, err
}

// encodingOf returns the encoding that the upload of a file named, or nothing for UTF-8. The
// service took a text file that is not UTF-8 only with the name of the one encoding that it knows.
func encodingOf(d *client.DocumentIncarnationSummary, kind string, data []byte) string {
	if kind != kindFile || d.Extraction == nil || d.Extraction.Version == nil || *d.Extraction.Version < checkedVersion {
		return ""
	}
	if d.FileType != nil && *d.FileType != typeOfText && *d.FileType != typeOfTables || !canNameEncoding(*d.FileName) {
		return ""
	}
	var check utf8Check
	_, _ = check.Write(data)
	if !check.foreign() {
		return ""
	}
	return windows1252
}

// stillThere returns nil while the listed document is stored.
func (e *exporter) stillThere(ctx context.Context, d *client.DocumentIncarnationSummary) error {
	var now *client.DocumentIncarnationSummary
	err := e.repeat(ctx, func() (readErr error) {
		now, readErr = e.api.GetDocumentWithIncarnation(ctx, d.ID)
		return readErr
	})
	switch {
	case isGone(err):
		return errDeleted
	case err != nil:
		return err
	case now.Incarnation != d.Incarnation:
		return errReplaced
	}
	return nil
}

func (e *exporter) text(ctx context.Context, d *client.DocumentIncarnationSummary) ([]byte, error) {
	if e.noText != nil {
		return nil, e.noText
	}
	var text *client.DocumentText
	err := e.repeat(ctx, func() (readErr error) {
		text, readErr = e.api.DocumentText(ctx, d.ID)
		switch status := statusOf(readErr); {
		case status == http.StatusForbidden:
			e.noText = fmt.Errorf("%w: %w", errNoWaiting, readErr)
		case status == http.StatusNotFound && !isGone(readErr):
			e.noText = fmt.Errorf("%w: the service is too old to return stored text", errNoWaiting)
		}
		return cmp.Or(e.noText, readErr)
	})
	switch {
	case isGone(err):
		return nil, cmp.Or(e.stillThere(ctx, d), errReplaced)
	case err != nil:
		return nil, err
	case text.Incarnation != d.Incarnation:
		return nil, errReplaced
	}
	return []byte(text.Text), nil
}

func (e *exporter) original(ctx context.Context, id string) ([]byte, error) {
	for try := 1; ; try++ {
		var address *client.FileURL
		err := e.repeat(ctx, func() (signErr error) {
			address, signErr = e.api.DocumentFileURL(ctx, id)
			return signErr
		})
		if err != nil {
			return nil, err
		}
		data, err := e.download(ctx, address.URL)
		if err == nil {
			return data, nil
		}
		if try == maxDownloads || errors.Is(err, errNoWaiting) || e.pause(ctx, time.Second<<try) != nil {
			return nil, fmt.Errorf("download the original file: %w", err)
		}
	}
}

// download reads a file from the bucket. No error names the address, because
// whoever has it can read the file.
func (e *exporter) download(ctx context.Context, address string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("%w: the service gave an address that is not valid", errNoWaiting)
	}
	resp, err := e.bucket.Do(req)
	if err != nil {
		var failed *url.Error
		if errors.As(err, &failed) {
			err = failed.Err
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: the bucket has no such file", errNoWaiting)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the bucket answered %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxOriginalBytes+1))
	if err == nil && len(data) > maxOriginalBytes {
		err = fmt.Errorf("%w: the file is larger than %d bytes", errNoWaiting, maxOriginalBytes)
	}
	return data, err
}

// writeOutcome writes the line about a document that needs attention.
func writeOutcome(w io.Writer, what, name, id, why string) {
	_, _ = fmt.Fprintf(w, "%-8s %s (%s; %s)\n", what, printable(name), printable(why), id)
}

// hasListed reports whether a list with these paths has a file, or its document without a
// new file. The name alone does not tell: a system can ignore case or store another
// Unicode form.
func (e *exporter) hasListed(paths map[string]string, name string) bool {
	listed, ok := paths[name[:min(len(name), len(uuid.Nil.String()))]]
	if listed == "" || listed == filesName+"/"+name {
		return ok
	}
	want, err := e.root.Lstat(listed)
	found, foundErr := e.root.Lstat(filesName + "/" + name)
	return err == nil && foundErr == nil && os.SameFile(want, found)
}

// report names the files that no line of the list has, and counts the documents.
func (e *exporter) report() error {
	files, err := fs.ReadDir(e.root.FS(), filesName)
	if err != nil {
		return err
	}
	kept := map[string]string{}
	_, keptErr := readList(e.root, oldListName, func(entry *listEntry) error {
		if entry.Path != "" {
			kept[entry.DocumentID] = entry.Path
		}
		return nil
	})
	left := 0
	for _, file := range files {
		if e.hasListed(e.paths, file.Name()) {
			continue
		}
		left++
		advice := "; delete it if you do not need it"
		switch {
		case e.hasListed(kept, file.Name()):
			advice = "; " + oldListName + " still names it"
		case keptErr != nil && !errors.Is(keptErr, fs.ErrNotExist):
			advice = "; " + oldListName + " cannot be read, so it may still name it"
		}
		_, _ = fmt.Fprintf(e.out, "%-8s %s (not in the collection any more%s)\n", "left", printable(filesName+"/"+file.Name()), advice)
	}
	_, err = fmt.Fprintf(e.out, "Collection %s: %d copied, %d unchanged, %d waiting, %d errors, %d deleted meanwhile, %d files left over.\n",
		printable(e.collection), e.copied, e.unchanged, e.waiting, e.failed, e.deleted, left)
	return err
}
