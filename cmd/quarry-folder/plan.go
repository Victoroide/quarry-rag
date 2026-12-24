package main

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

type actionKind string

const (
	actionUpload  actionKind = "upload"
	actionReplace actionKind = "replace"
	actionMove    actionKind = "move"
	actionRetry   actionKind = "retry"
	actionWait    actionKind = "wait"
	actionDelete  actionKind = "delete"
	actionKeep    actionKind = "keep"
	actionError   actionKind = "error"
)

// actionKinds is the order of the counts in the output.
var actionKinds = []actionKind{actionUpload, actionReplace, actionMove, actionRetry, actionWait, actionDelete, actionKeep, actionError}

// action is one difference between the folder and the service.
type action struct {
	Kind actionKind `json:"action"`
	Path string     `json:"path"`
	// From is the earlier path of a moved file.
	From       string `json:"from,omitempty"`
	DocumentID string `json:"document_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Error      string `json:"error,omitempty"`

	// incarnation is the lifetime of the document that a deletion may remove.
	incarnation string
	// copy is the copy number of the document that a retry sends again.
	copy int
}

// comparison holds everything that the decision depends on.
type comparison struct {
	folder contents
	// documents holds only documents of the folder; see inventory.
	documents []document
	docType   string
	// deleteUpTo is the largest number of documents of removed files that may be deleted.
	deleteUpTo int
}

// decide compares the folder with its documents. It reads and changes nothing,
// so every rule about deleting is decided here and can be tested alone.
func (c comparison) decide() []action {
	byPath := map[string][]document{}
	// gone holds one earlier path for each content whose path is no longer in the folder.
	gone := map[string]string{}
	for _, d := range c.documents {
		byPath[d.Path] = append(byPath[d.Path], d)
		if _, there := c.folder.digests[d.Path]; !there && c.folder.stillThere(d.Path) == "" {
			if earlier, known := gone[d.SHA256]; !known || d.Path < earlier {
				gone[d.SHA256] = d.Path
			}
		}
	}

	actions := make([]action, 0, len(c.folder.failures))
	for name, f := range c.folder.failures {
		actions = append(actions, action{Kind: actionError, Path: name, Error: f.message})
	}
	current := map[string]*document{}
	// present holds each content of the folder, with true when a file of the folder has it completed.
	present := map[string]bool{}
	for name, digest := range c.folder.digests {
		now := c.newest(byPath[name], digest)
		current[name] = now
		present[digest] = present[digest] || now != nil && now.Status == statusCompleted
		if a, needed := forFile(name, now, len(byPath[name]) > 0, gone[digest]); needed {
			actions = append(actions, a)
		}
	}

	var removed []document
	for _, d := range c.documents {
		now, there := current[d.Path]
		reason := c.folder.stillThere(d.Path)
		completed, moved := present[d.SHA256]
		switch {
		case there:
			// The old version answers questions until the new one can.
			if now != nil && now.ID != d.ID && now.Status == statusCompleted {
				actions = append(actions, deletion(d, "old version"))
			}
		case reason != "":
			actions = append(actions, action{Kind: actionKeep, Path: d.Path, DocumentID: d.ID, Reason: "still in the folder: " + reason})
		case moved:
			// The old document stays until the content is completed under another path.
			if completed {
				actions = append(actions, deletion(d, "moved"))
			}
		default:
			removed = append(removed, d)
		}
	}
	actions = append(actions, c.forRemoved(removed)...)

	sortActions(actions)
	return actions
}

func sortActions(actions []action) {
	slices.SortFunc(actions, func(a, b action) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.DocumentID, b.DocumentID))
	})
}

func deletion(d document, reason string) action {
	return action{Kind: actionDelete, Path: d.Path, DocumentID: d.ID, Reason: reason, incarnation: d.Incarnation}
}

// newest returns the document with the present content and type of a file. There
// can be several copies, and everybody who may upload can add one.
func (c comparison) newest(documents []document, digest string) *document {
	var found *document
	for i := range documents {
		d := &documents[i]
		if d.SHA256 == digest && d.DocType == c.docType && (found == nil || d.countsBefore(found)) {
			found = d
		}
	}
	return found
}

// countsBefore compares two copies of the same content. The lowest completed one
// counts, so no added copy replaces a document. Without a completed one, a copy
// in processing counts before a failed one, and then the highest, because the
// service refused the lower numbers.
func (d *document) countsBefore(other *document) bool {
	rank, otherRank := statusRank(d.Status), statusRank(other.Status)
	switch {
	case rank != otherRank:
		return rank < otherRank
	case d.Status == statusCompleted:
		return d.Copy < other.Copy
	}
	return d.Copy > other.Copy
}

func statusRank(status string) int {
	switch status {
	case statusCompleted:
		return 0
	case statusFailed:
		return 2
	}
	return 1
}

// forFile returns what a file needs whose content could be read. now is the
// document of this content, and from an earlier path of it.
func forFile(name string, now *document, known bool, from string) (action, bool) {
	switch {
	case now != nil && now.Status == statusCompleted:
		return action{}, false
	case now != nil && now.Status == statusFailed:
		return action{Kind: actionRetry, Path: name, DocumentID: now.ID, Error: now.LastError, copy: now.Copy}, true
	case now != nil:
		return action{Kind: actionWait, Path: name, DocumentID: now.ID}, true
	case known:
		return action{Kind: actionReplace, Path: name}, true
	case from != "":
		return action{Kind: actionMove, Path: name, From: from}, true
	}
	return action{Kind: actionUpload, Path: name}, true
}

// forRemoved decides about documents whose files are gone, with their content.
// Nobody but the user can know whether they were removed or cannot be seen.
func (c comparison) forRemoved(removed []document) []action {
	unread := slices.ContainsFunc(slices.Collect(maps.Values(c.folder.failures)), func(f failure) bool { return f.unread })
	reason := ""
	switch {
	case unread:
		reason = "not found, but a part of the folder could not be read"
	case len(removed) > c.deleteUpTo:
		// Deleting the first ones would remove more with every scheduled run.
		reason = fmt.Sprintf("removed; needs --delete-up-to %d", len(removed))
	}
	actions := make([]action, 0, len(removed))
	for _, d := range removed {
		if reason == "" {
			actions = append(actions, deletion(d, "removed"))
		} else {
			actions = append(actions, action{Kind: actionKeep, Path: d.Path, DocumentID: d.ID, Reason: reason})
		}
	}
	return actions
}

// stillThere returns why a path without a digest is not a removed file: the
// path or a folder above it was skipped or gave an error.
func (c contents) stillThere(name string) string {
	for name != "" && name != "." {
		if reason := c.skipped[name]; reason != "" {
			return reason
		}
		if f, failed := c.failures[name]; failed {
			return f.message
		}
		name = name[:max(strings.LastIndexByte(name, '/'), 0)]
	}
	return ""
}
