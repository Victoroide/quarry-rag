package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
)

const (
	statusCompleted  = "completed"
	statusFailed     = "failed"
	statusProcessing = "processing"
)

// document is a stored document that belongs to the folder.
type document struct {
	mark
	ID          string
	Incarnation string
	DocType     string
	Status      string
	LastError   string
	// asText marks a table or a message that a service stored as plain text before it could read
	// such files, so its file is sent again.
	asText bool
	// change is what the metadata needs to follow the settings file, or nil.
	change *metadataChange
}

// origin names a folder that documents of a collection come from.
type origin struct {
	folder  uuid.UUID
	docType string
}

// inventory is one listing of the collection.
type inventory struct {
	documents []document
	// foreign counts the documents that do not belong to the folder. Nothing
	// else is kept of them, so no later step can change or delete one.
	foreign int
	// others counts the foreign documents that belong to another prepared folder.
	others map[origin]int
}

var errGrants = errors.New("the service requires a delegated credential (AUTHZ_MODE=grants), and this program does not support that")

func listDocuments(ctx context.Context, api *client.Client, s settings) (inventory, error) {
	found := inventory{others: map[origin]int{}}
	opts := client.ListOptions{Limit: 100, Collection: s.Collection, IncludeMetadata: true, IncludeExtraction: true}
	for {
		page, err := api.ListDocumentsWithIncarnation(ctx, opts)
		if err != nil {
			return inventory{}, explainListing(ctx, api, err)
		}
		for i := range page.Documents {
			found.add(&page.Documents[i], s)
		}
		if page.NextAfter == nil {
			return found, nil
		}
		if *page.NextAfter == opts.After {
			return inventory{}, errors.New("the document listing does not advance")
		}
		opts.After = *page.NextAfter
	}
}

func (i *inventory) add(d *client.DocumentIncarnationSummary, s settings) {
	m, ok := readMark(d.ID, d.Collection, d.DocType, d.Metadata)
	if !ok || m.Folder != s.Folder {
		i.foreign++
		if ok {
			i.others[origin{m.Folder, d.DocType}]++
		}
		return
	}
	doc := document{mark: m, ID: d.ID, Incarnation: d.Incarnation, DocType: d.DocType, Status: d.Status}
	doc.change = changeOf(s.Metadata, m, d.Metadata)
	// A service that does not read such files calls the text outdated only by its rules for text.
	extension := path.Ext(m.Path)
	doc.asText = (domain.IsTableExtension(extension) || strings.EqualFold(extension, ".eml")) && d.FileType != nil && *d.FileType == typeOfText && d.Extraction != nil && d.Extraction.Outdated
	if d.LastError != nil {
		doc.LastError = *d.LastError
	}
	i.documents = append(i.documents, doc)
}

// explainListing tells a refused service token from a service in grants mode.
// Only the listing needs a delegated credential there; the deletion mode does not.
func explainListing(ctx context.Context, api *client.Client, err error) error {
	var refused *client.APIError
	if errors.As(err, &refused) && refused.StatusCode == http.StatusUnauthorized {
		if _, modeErr := api.GetDeletionMode(ctx); modeErr == nil {
			return errGrants
		}
	}
	return fmt.Errorf("list the documents: %w", err)
}

// checkCollection refuses a collection that holds documents of others and none
// of this folder. A wrong collection or service is found before the first upload.
func (i *inventory) checkCollection(collection string) error {
	if len(i.documents) > 0 || i.foreign == 0 {
		return nil
	}
	text := fmt.Sprintf("the collection %q holds %d documents and none of this folder; use a collection of its own", collection, i.foreign)
	lines := make([]string, 0, len(i.others))
	for o, count := range i.others {
		lines = append(lines, fmt.Sprintf("\n  %d documents belong to --folder %s --doc-type %q", count, o.folder, o.docType))
	}
	if len(lines) > 0 {
		slices.Sort(lines)
		text += ". If the settings file of the folder was lost, repeat init with:" + strings.Join(lines, "")
	}
	return errors.New(text)
}
