package main

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// stored returns a completed document. In these tests a digest is any text.
func stored(path, digest string, change ...func(*document)) document {
	d := document{mark: mark{Folder: testFolder, Path: path, SHA256: digest}, DocType: "document", Status: statusCompleted}
	for _, f := range change {
		f(&d)
	}
	d.ID = fmt.Sprintf("%s %s %s %d", d.Path, d.SHA256, d.DocType, d.Copy)
	return d
}

func withStatus(status string) func(*document) { return func(d *document) { d.Status = status } }
func withCopy(n int) func(*document)           { return func(d *document) { d.Copy = n } }
func withType(name string) func(*document)     { return func(d *document) { d.DocType = name } }

func TestDecide(t *testing.T) {
	unread := map[string]failure{"other": {message: "permission denied", unread: true}}
	for name, tc := range map[string]struct {
		digests   map[string]string
		skipped   map[string]string
		failures  map[string]failure
		documents []document
		limit     int
		earlier   contents
		want      []action
	}{
		"nothing to do": {
			digests:   map[string]string{"a.md": "one"},
			documents: []document{stored("a.md", "one")},
		},
		"new file": {
			digests: map[string]string{"b.md": "two", "a.md": "one"},
			want:    []action{{Kind: actionUpload, Path: "a.md"}, {Kind: actionUpload, Path: "b.md"}},
		},
		"two files with one content are two documents": {
			digests:   map[string]string{"a.md": "one", "b.md": "one"},
			documents: []document{stored("a.md", "one")},
			want:      []action{{Kind: actionUpload, Path: "b.md"}},
		},
		"failed document": {
			digests:   map[string]string{"a.md": "one"},
			documents: []document{stored("a.md", "one", withStatus(statusFailed), func(d *document) { d.LastError = "no answer" })},
			want:      []action{{Kind: actionRetry, Path: "a.md", DocumentID: "a.md one document 0", Error: "no answer"}},
		},
		"document in processing": {
			digests:   map[string]string{"a.md": "one"},
			documents: []document{stored("a.md", "one", withStatus("processing"))},
			want:      []action{{Kind: actionWait, Path: "a.md", DocumentID: "a.md one document 0"}},
		},

		// Changed files.
		"changed file keeps the old version until the new one exists": {
			digests:   map[string]string{"a.md": "two"},
			documents: []document{stored("a.md", "one")},
			limit:     9,
			want:      []action{{Kind: actionReplace, Path: "a.md"}},
		},
		"changed file keeps the old version while the new one is in processing": {
			digests:   map[string]string{"a.md": "two"},
			documents: []document{stored("a.md", "one"), stored("a.md", "two", withStatus("processing"))},
			limit:     9,
			want:      []action{{Kind: actionWait, Path: "a.md", DocumentID: "a.md two document 0"}},
		},
		"changed file keeps the old version when the new one failed": {
			digests:   map[string]string{"a.md": "two"},
			documents: []document{stored("a.md", "one"), stored("a.md", "two", withStatus(statusFailed))},
			limit:     9,
			want:      []action{{Kind: actionRetry, Path: "a.md", DocumentID: "a.md two document 0"}},
		},
		"old version goes when the new one is completed": {
			digests:   map[string]string{"a.md": "two"},
			documents: []document{stored("a.md", "one"), stored("a.md", "two")},
			want:      []action{{Kind: actionDelete, Path: "a.md", DocumentID: "a.md one document 0", Reason: "old version"}},
		},
		"changed document type replaces the document": {
			digests:   map[string]string{"a.md": "one"},
			documents: []document{stored("a.md", "one", withType("contract"))},
			limit:     9,
			want:      []action{{Kind: actionReplace, Path: "a.md"}},
		},
		"moved file goes when any file has the content": {
			digests:   map[string]string{"a.md": "one", "b.md": "one", "c.md": "one"},
			documents: []document{stored("a.md", "one", withStatus("processing")), stored("b.md", "one"), stored("c.md", "one", withStatus("processing")), stored("old.md", "one")},
			want: []action{
				{Kind: actionWait, Path: "a.md", DocumentID: "a.md one document 0"},
				{Kind: actionWait, Path: "c.md", DocumentID: "c.md one document 0"},
				{Kind: actionDelete, Path: "old.md", DocumentID: "old.md one document 0", Reason: "moved"},
			},
		},
		"higher copy never replaces a completed one": {
			digests:   map[string]string{"a.md": "one"},
			documents: []document{stored("a.md", "one", withCopy(1)), stored("a.md", "one"), stored("a.md", "one", withCopy(2), withStatus(statusFailed))},
			want: []action{
				{Kind: actionDelete, Path: "a.md", DocumentID: "a.md one document 1", Reason: "old version"},
				{Kind: actionDelete, Path: "a.md", DocumentID: "a.md one document 2", Reason: "old version"},
			},
		},
		"completed copy replaces a failed lower one": {
			digests:   map[string]string{"a.md": "one"},
			documents: []document{stored("a.md", "one", withStatus(statusFailed)), stored("a.md", "one", withCopy(1))},
			want:      []action{{Kind: actionDelete, Path: "a.md", DocumentID: "a.md one document 0", Reason: "old version"}},
		},
		"copy in processing counts before a failed higher one": {
			digests:   map[string]string{"a.md": "one"},
			documents: []document{stored("a.md", "one", withStatus("processing")), stored("a.md", "one", withCopy(4), withStatus(statusFailed))},
			want:      []action{{Kind: actionWait, Path: "a.md", DocumentID: "a.md one document 0"}},
		},
		"highest copy is sent again when none is completed": {
			digests:   map[string]string{"a.md": "one"},
			documents: []document{stored("a.md", "one", withCopy(1), withStatus(statusFailed)), stored("a.md", "one", withStatus(statusFailed))},
			want:      []action{{Kind: actionRetry, Path: "a.md", DocumentID: "a.md one document 1", copy: 1}},
		},
		"higher copy goes also while it is in processing": {
			digests:   map[string]string{"a.md": "one"},
			documents: []document{stored("a.md", "one"), stored("a.md", "one", withCopy(1), withStatus("processing"))},
			limit:     9,
			want:      []action{{Kind: actionDelete, Path: "a.md", DocumentID: "a.md one document 1", Reason: "old version"}},
		},

		// Moved files.
		"moved file keeps its document until the content is stored again": {
			digests:   map[string]string{"new.md": "one"},
			documents: []document{stored("old.md", "one")},
			limit:     9,
			want:      []action{{Kind: actionMove, Path: "new.md", From: "old.md"}},
		},
		"moved file keeps its document while the new one is in processing": {
			digests:   map[string]string{"new.md": "one"},
			documents: []document{stored("new.md", "one", withStatus("processing")), stored("old.md", "one")},
			limit:     9,
			want:      []action{{Kind: actionWait, Path: "new.md", DocumentID: "new.md one document 0"}},
		},
		"moved file needs no permission": {
			digests:   map[string]string{"new.md": "one"},
			documents: []document{stored("new.md", "one"), stored("old.md", "one")},
			want:      []action{{Kind: actionDelete, Path: "old.md", DocumentID: "old.md one document 0", Reason: "moved"}},
		},
		"moved and changed file is a removed one": {
			digests:   map[string]string{"new.md": "two"},
			documents: []document{stored("old.md", "one")},
			want: []action{
				{Kind: actionUpload, Path: "new.md"},
				{Kind: actionKeep, Path: "old.md", DocumentID: "old.md one document 0", Reason: "removed; needs --delete-up-to 1"},
			},
		},
		"a file replaced by a link did not move": {
			digests:   map[string]string{"new.md": "one"},
			skipped:   map[string]string{"old.md": "a link"},
			documents: []document{stored("new.md", "one"), stored("old.md", "one")},
			limit:     9,
			want:      []action{{Kind: actionKeep, Path: "old.md", DocumentID: "old.md one document 0", Reason: "still in the folder: a link"}},
		},

		// Removed files.
		"removed file keeps its document without permission": {
			documents: []document{stored("a.md", "one")},
			want:      []action{{Kind: actionKeep, Path: "a.md", DocumentID: "a.md one document 0", Reason: "removed; needs --delete-up-to 1"}},
		},
		"more removed files than allowed: none is deleted": {
			documents: []document{stored("a.md", "one"), stored("b.md", "two"), stored("c.md", "three")},
			limit:     2,
			want: []action{
				{Kind: actionKeep, Path: "a.md", DocumentID: "a.md one document 0", Reason: "removed; needs --delete-up-to 3"},
				{Kind: actionKeep, Path: "b.md", DocumentID: "b.md two document 0", Reason: "removed; needs --delete-up-to 3"},
				{Kind: actionKeep, Path: "c.md", DocumentID: "c.md three document 0", Reason: "removed; needs --delete-up-to 3"},
			},
		},
		"as many removed files as allowed": {
			documents: []document{stored("a.md", "one"), stored("b.md", "two")},
			limit:     2,
			want: []action{
				{Kind: actionDelete, Path: "a.md", DocumentID: "a.md one document 0", Reason: "removed"},
				{Kind: actionDelete, Path: "b.md", DocumentID: "b.md two document 0", Reason: "removed"},
			},
		},
		"old versions do not count": {
			digests:   map[string]string{"a.md": "two"},
			documents: []document{stored("a.md", "one"), stored("a.md", "two"), stored("b.md", "three")},
			limit:     1,
			want: []action{
				{Kind: actionDelete, Path: "a.md", DocumentID: "a.md one document 0", Reason: "old version"},
				{Kind: actionDelete, Path: "b.md", DocumentID: "b.md three document 0", Reason: "removed"},
			},
		},
		"nothing is a removed file when a part could not be read": {
			failures:  unread,
			documents: []document{stored("a.md", "one")},
			limit:     9,
			want: []action{
				{Kind: actionKeep, Path: "a.md", DocumentID: "a.md one document 0", Reason: "not found, but a part of the folder could not be read"},
				{Kind: actionError, Path: "other", Error: "permission denied"},
			},
		},
		"the first look could not read a part": {
			documents: []document{stored("a.md", "one")},
			limit:     9,
			earlier:   contents{failures: unread},
			want:      []action{{Kind: actionKeep, Path: "a.md", DocumentID: "a.md one document 0", Reason: "not found, but a part of the folder could not be read"}},
		},
		"one file that disappears during the run keeps all documents": {
			documents: []document{stored("a.md", "one"), stored("b.md", "two")},
			limit:     9,
			earlier:   contents{digests: map[string]string{"b.md": "changed"}},
			want: []action{
				{Kind: actionKeep, Path: "a.md", DocumentID: "a.md one document 0", Reason: "removed, but files disappeared during this run; the next run decides"},
				{Kind: actionKeep, Path: "b.md", DocumentID: "b.md two document 0", Reason: "removed, but files disappeared during this run; the next run decides"},
			},
		},
		"content that disappears under another path": {
			documents: []document{stored("a.md", "one")},
			limit:     9,
			earlier:   contents{digests: map[string]string{"b.md": "one"}},
			want:      []action{{Kind: actionKeep, Path: "a.md", DocumentID: "a.md one document 0", Reason: "removed, but files disappeared during this run; the next run decides"}},
		},
		"a link that disappears during the run": {
			documents: []document{stored("sub/a.md", "one")},
			limit:     9,
			earlier:   contents{skipped: map[string]string{"sub": "a link"}},
			want:      []action{{Kind: actionKeep, Path: "sub/a.md", DocumentID: "sub/a.md one document 0", Reason: "removed, but files disappeared during this run; the next run decides"}},
		},
		"a file that was gone in both looks": {
			digests:   map[string]string{"b.md": "two"},
			documents: []document{stored("a.md", "one"), stored("b.md", "two")},
			limit:     1,
			earlier:   contents{digests: map[string]string{"b.md": "two", "c.md": "three"}},
			want:      []action{{Kind: actionDelete, Path: "a.md", DocumentID: "a.md one document 0", Reason: "removed"}},
		},
		"a file that is too large does not block the others": {
			failures:  map[string]failure{"big.md": {message: "too large"}},
			documents: []document{stored("a.md", "one")},
			limit:     1,
			want: []action{
				{Kind: actionDelete, Path: "a.md", DocumentID: "a.md one document 0", Reason: "removed"},
				{Kind: actionError, Path: "big.md", Error: "too large"},
			},
		},

		// Files that are there, but give no digest.
		"a file that became too large keeps its document": {
			failures:  map[string]failure{"a.md": {message: "too large"}},
			documents: []document{stored("a.md", "one")},
			limit:     9,
			want: []action{
				{Kind: actionError, Path: "a.md", Error: "too large"},
				{Kind: actionKeep, Path: "a.md", DocumentID: "a.md one document 0", Reason: "still in the folder: too large"},
			},
		},
		"a folder replaced by a link keeps its documents": {
			skipped:   map[string]string{"sub": "a link"},
			documents: []document{stored("sub/deep/a.md", "one")},
			limit:     9,
			want:      []action{{Kind: actionKeep, Path: "sub/deep/a.md", DocumentID: "sub/deep/a.md one document 0", Reason: "still in the folder: a link"}},
		},
		"a similar name is not a folder above": {
			skipped:   map[string]string{"sub": "a link"},
			documents: []document{stored("sub2/a.md", "one")},
			limit:     1,
			want:      []action{{Kind: actionDelete, Path: "sub2/a.md", DocumentID: "sub2/a.md one document 0", Reason: "removed"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := comparison{
				folder:    contents{digests: tc.digests, skipped: tc.skipped, failures: tc.failures},
				documents: tc.documents, docType: "document", deleteUpTo: tc.limit, earlier: tc.earlier,
			}
			if tc.want == nil {
				tc.want = []action{}
			}
			require.Equal(t, tc.want, c.decide())
		})
	}
}
