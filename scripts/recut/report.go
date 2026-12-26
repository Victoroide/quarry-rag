package main

import "fmt"

// settings are those that decide the chunks, as the command read them.
type settings struct {
	Size         int  `json:"size"`
	Overlap      int  `json:"overlap"`
	InputProfile bool `json:"embedding_input_profile"`
	// Context is EMBEDDING_CONTEXT. It decides the vectors and the IDs of the chunks.
	Context string `json:"embedding_context"`
}

type failedDocument struct {
	ID     string `json:"document_id"`
	Reason string `json:"reason"`
}

type report struct {
	Applied    bool     `json:"applied"`
	Settings   settings `json:"settings"`
	Generation string   `json:"generation"`
	Staged     []string `json:"staged_generations,omitempty"`
	Retired    []string `json:"retired_generations,omitempty"`

	Scanned int `json:"scanned"`
	Equal   int `json:"equal"`
	// Cut counts the exchanged documents, or without -apply those that a run would exchange.
	Cut     int `json:"cut"`
	Changed int `json:"changed_meanwhile"`
	// NamesChanged counts the documents in Cut whose vectors got another name or lost it, or without -apply would.
	NamesChanged int `json:"names_changed"`
	// Renumbered counts the equal documents that got the current extraction version, or without -apply would get it.
	Renumbered int `json:"renumbered"`
	// TextOutdated counts the equal and cut documents that stay outdated, because an older release extracted their text.
	TextOutdated int `json:"text_outdated"`

	ChunksBefore int `json:"chunks_before"`
	ChunksAfter  int `json:"chunks_after"`
	Reused       int `json:"reused_vectors"`
	// EmbeddingCalls counts the requests that were sent, or without -apply those that a run needs at least.
	EmbeddingCalls  int64 `json:"embedding_calls"`
	EstimatedTokens int64 `json:"estimated_tokens"`

	// Untagged counts the documents that need a new cut and whose vectors in Pinecone carry no attempt or revision.
	Untagged          int      `json:"untagged"`
	UntaggedDocuments []string `json:"untagged_documents,omitempty"`
	// Finished counts the documents of an interrupted run whose vectors without use were removed, or without -apply
	// would be.
	Finished int `json:"finished"`
	// Unfinished counts the documents of this run that still have vectors without use in the index.
	Unfinished int `json:"unfinished"`
	// Busy counts the documents that another command exchanges, or one that was killed a moment ago.
	Busy int `json:"busy"`
	// notShown counts the documents in Failed whose new vectors the index did not show in time.
	notShown int

	NotCompleted int              `json:"not_completed"`
	Failed       []failedDocument `json:"failed,omitempty"`

	LiveVectors     int64 `json:"live_vectors,omitempty"`
	ReplacedVectors int64 `json:"replaced_vectors,omitempty"`

	Stopped   string `json:"stopped,omitempty"`
	NextAfter string `json:"next_after,omitempty"`
	// Complete is set when a run over the whole selection found nothing left to do. Outdated texts do not count,
	// because no run can change them.
	Complete bool   `json:"complete"`
	NextStep string `json:"next_step,omitempty"`
}

const (
	stoppedDocuments = "document limit"
	stoppedCalls     = "embedding call limit"
	stoppedFrozen    = "writers are frozen"
	stoppedTime      = "time limit"
	stoppedSignal    = "interrupted"
	stoppedError     = "error"
	stoppedName      = "the name of a document would change"
	stoppedIndex     = "the index does not show new vectors in time"
)

// replacedShare is the part of replaced vectors in the index above which a new
// build is worth its time: it gives back their room, and searches read fewer pages.
const replacedShare = 0.1

// finish sets the fields that follow from the others.
func (r *report) finish(opts options) {
	r.Complete = r.Stopped == "" && opts.After == "" && r.Changed+r.Untagged+r.Unfinished+r.Busy == 0 && len(r.Failed) == 0 && (r.Applied || r.Cut+r.Renumbered+r.Finished == 0)
	switch {
	case r.Stopped == stoppedFrozen:
		r.NextStep = "finish the change of the vector index or thaw the writers, then " + r.again()
	case r.Stopped == stoppedIndex:
		r.NextStep = "raise INDEX_VISIBILITY_TIMEOUT for the command or wait until the index has less to do, then " + r.again()
	case r.Stopped == stoppedName:
		r.NextStep = fmt.Sprintf("if EMBEDDING_CONTEXT=%s is the setting of the servers too, add -context %s and %s", r.Settings.Context, r.Settings.Context, r.again())
	case r.Stopped != "":
		r.NextStep = r.again()
	case !r.Applied && r.Cut+r.Renumbered+r.Finished > 0:
		r.NextStep = fmt.Sprintf("add -apply -size %d -overlap %d", r.Settings.Size, r.Settings.Overlap)
		if r.NamesChanged > 0 {
			r.NextStep += " -context " + r.Settings.Context
		}
		if r.EmbeddingCalls > 0 {
			r.NextStep += fmt.Sprintf(" -max-embed-calls with at least %d", r.EmbeddingCalls)
		}
	case r.Busy+r.Unfinished > 0:
		r.NextStep = "wait until no other run works and PINECONE_TIMEOUT and 30 seconds have passed, then run the command again without -after"
	case r.notShown > 0:
		r.NextStep = "raise INDEX_VISIBILITY_TIMEOUT for the command or wait until the index has less to do, then run the command again without -after"
	case len(r.Failed) > 0:
		r.NextStep = "the listed documents keep their earlier chunks: correct the reason in failed and run the command again without -after, or upload a changed file where its text is the reason"
	case r.Applied && (opts.After != "" || r.Changed > 0):
		r.NextStep = "run the command without -apply and -after to see whether a document is left"
	case r.TextOutdated > 0:
		r.NextStep = fmt.Sprintf("upload the %d documents in text_outdated again; GET /documents?outdated_extraction=true lists them", r.TextOutdated)
	}
	if r.Untagged > 0 && r.Stopped == "" {
		advice := "activate checkpointed deletion if it is not active, upload the documents in untagged_documents again under new IDs, and then delete the listed ones"
		if r.NextStep != "" {
			advice = r.NextStep + "; " + advice
		}
		r.NextStep = advice
	}
}

func (r *report) again() string {
	if r.NextAfter == "" {
		return "run the command again"
	}
	return "run the command again with -after " + r.NextAfter
}

// rebuildAdvice asks for a new build of the vector index once enough of it is replaced.
func (r *report) rebuildAdvice(table string) {
	if r.Applied && r.Cut > 0 && float64(r.ReplacedVectors) > replacedShare*float64(r.LiveVectors) {
		advice := "when the last run is done, let the owner of the table run REINDEX INDEX CONCURRENTLY idx_" + table + "_embedding and then VACUUM " + table
		if r.NextStep != "" {
			advice = r.NextStep + "; " + advice
		}
		r.NextStep = advice
	}
}
