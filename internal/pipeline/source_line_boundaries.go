package pipeline

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

const (
	maxSourceLineBoundaryLookupTime = 100 * time.Millisecond
	minSourceLineBoundaryStageTime  = 10 * time.Millisecond
)

type boundaryChunkKey struct {
	chunkDocument
	index int
}

func sourceLineBoundaryKey(ch domain.Chunk) boundaryChunkKey {
	return boundaryChunkKey{chunkDocument{chunkID: ch.ID, documentID: ch.DocumentID}, ch.Index}
}

func hydrateSourceLineBoundaries(ctx context.Context, qc *QueryContext, selected []domain.ScoredChunk) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Only the current scoped lookup may supply provenance on these candidates.
	owned := false
	for i := range qc.RetrievedChunks {
		if qc.RetrievedChunks[i].Chunk.SourceLineBoundaries != nil {
			if !owned {
				qc.RetrievedChunks = slices.Clone(qc.RetrievedChunks)
				owned = true
			}
			qc.RetrievedChunks[i].Chunk.SourceLineBoundaries = nil
		}
	}
	reader, ok := qc.EvidenceVisibility.(domain.SourceLineBoundaryVisibility)
	if !ok || boundaryCredentialExpired(qc) {
		return ctx.Err()
	}

	byKey := make(map[boundaryChunkKey]int, len(qc.RetrievedChunks))
	for i, hit := range qc.RetrievedChunks {
		key := sourceLineBoundaryKey(hit.Chunk)
		if _, exists := byKey[key]; !exists {
			byKey[key] = i
		}
	}
	n := min(maxSynthesisExcerpts, len(selected))
	lookups := make([]domain.ScoredChunk, 0, n)
	pending := make(map[boundaryChunkKey]int, n)
	for _, excerpt := range selected[:n] {
		key := sourceLineBoundaryKey(excerpt.Chunk)
		i, ok := byKey[key]
		if _, duplicate := pending[key]; duplicate || !ok {
			continue
		}
		hit := qc.RetrievedChunks[i]
		if hasSourceLineBoundaryIdentity(qc, hit) || hit.ObservedSnapshot != "" {
			pending[key] = i
			lookups = append(lookups, hit)
		}
	}
	lookups = filterEvidenceScope(qc.vectorFilter(), lookups)
	if len(lookups) == 0 {
		return ctx.Err()
	}
	eligible := make(map[boundaryChunkKey]int, len(lookups))
	for _, hit := range lookups {
		key := sourceLineBoundaryKey(hit.Chunk)
		eligible[key] = pending[key]
	}

	// Scope membership filtering needs the original observation. For a legacy
	// hit the SQL check must instead prove its lifetime against the presearch
	// snapshot, even if an earlier visibility check already annotated the hit.
	for i, lookup := range lookups {
		if !hasSourceLineBoundaryIdentity(qc, lookup) {
			lookups[i].ObservedIncarnation = ""
		}
	}
	// Reserve most of the remaining stage budget for emitting evidence or
	// calling the model. Bound pool acquisition as well as the SQL statement.
	budget := maxSourceLineBoundaryLookupTime
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining < minSourceLineBoundaryStageTime {
			return ctx.Err()
		}
		budget = min(budget, remaining/4)
	}
	lookupCtx, cancel := context.WithTimeout(ctx, budget)
	current, err := reader.VisibleEvidenceWithLineBoundaries(lookupCtx, lookups)
	lookupErr := lookupCtx.Err()
	cancel()
	if err == nil && lookupErr == nil {
		if ctx.Err() == nil && !boundaryCredentialExpired(qc) {
			qc.RetrievedChunks = attachRetrievedSourceLineBoundaries(qc.RetrievedChunks, current, eligible, owned)
		}
	} else if ctx.Err() == nil {
		slog.DebugContext(ctx, "source line boundaries unavailable")
	}
	return ctx.Err()
}

func attachRetrievedSourceLineBoundaries(retrieved, current []domain.ScoredChunk, eligible map[boundaryChunkKey]int, owned bool) []domain.ScoredChunk {
	for _, row := range current {
		key := sourceLineBoundaryKey(row.Chunk)
		i, ok := eligible[key]
		if !ok || row.Chunk.SourceLineBoundaries == nil {
			continue
		}
		original := retrieved[i]
		if row.Chunk.Text != original.Chunk.Text || row.Chunk.RevisionID != original.Chunk.RevisionID ||
			(original.ObservedIncarnation != "" && row.ObservedIncarnation != original.ObservedIncarnation) ||
			!domain.ValidateSourceLineBoundaries(row.Chunk.Text, row.Chunk.SourceLineBoundaries) {
			continue
		}
		if !owned {
			retrieved = slices.Clone(retrieved)
			owned = true
		}
		retrieved[i].Chunk.SourceLineBoundaries = slices.Clone(row.Chunk.SourceLineBoundaries)
	}
	return retrieved
}

func hasSourceLineBoundaryIdentity(qc *QueryContext, hit domain.ScoredChunk) bool {
	attempt, _ := hit.Chunk.Metadata[domain.VectorAttemptKey].(string)
	revision, _ := hit.Chunk.Metadata[domain.VectorRevisionKey].(string)
	return hit.Chunk.VectorIncarnation != "" || hit.Chunk.RevisionID != "" ||
		(revision != "" && attempt != "") || (qc.vectorObservesIncarnation && hit.ObservedIncarnation != "")
}

func boundaryCredentialExpired(qc *QueryContext) bool {
	return qc.Authorization != nil && qc.Authorization.Expired()
}

// buildLineViews returns the line view of each chunk, parallel to in, or nil
// when no chunk has one. An empty entry means the chunk has no view.
func buildLineViews(in []domain.ScoredChunk) []string {
	var views []string
	for i, sc := range in {
		view, ok := buildLineView(sc.Chunk.Text, sc.Chunk.SourceLineBoundaries)
		if !ok {
			continue
		}
		if views == nil {
			views = make([]string, len(in))
		}
		views[i] = view
	}
	return views
}

// buildLineView sanitizes text with each source line break shown as a
// newline, so a paragraph break keeps its two newlines and a line break has
// one. It accepts only a valid stored sidecar, and only when sanitizing the
// marked copy agrees with sanitizing the text everywhere except those bytes.
// The view then has the byte length of the sanitized body, so a cut prefix of
// the body is covered by the same prefix of the view.
func buildLineView(text string, boundaries []domain.SourceLineBoundary) (string, bool) {
	if boundaries == nil || !domain.ValidateSourceLineBoundaries(text, boundaries) {
		return "", false
	}
	marked := []byte(text)
	for _, mark := range boundaries {
		if mark.Kind != domain.SourceLineBreak {
			continue
		}
		marked[mark.Offset] = '\n'
	}
	body, view := sanitizeExcerpt(text), sanitizeExcerpt(string(marked))
	if !lineViewMatches(body, view) || !strings.Contains(view, "\n") || breaksBesideLineBreak(body, view) {
		return "", false
	}
	return view, true
}

// breaksBesideLineBreak reports whether a line break of view has another line
// terminator next to it. Sanitizing can drop the bytes between them, so only
// the view shows the terminators that would turn a line end into a paragraph
// end.
func breaksBesideLineBreak(body, view string) bool {
	for i := 0; i < len(view); i++ {
		if view[i] != '\n' || body[i] != ' ' {
			continue
		}
		before, _ := utf8.DecodeLastRuneInString(view[:i])
		after, _ := utf8.DecodeRuneInString(view[i+1:])
		if isViewTerminator(before) || isViewTerminator(after) {
			return true
		}
	}
	return false
}

func isViewTerminator(r rune) bool { return r == '\n' || r == '\u2028' || r == '\u2029' }

// lineViewMatches reports whether view is body with some spaces shown as
// newlines and nothing else changed.
func lineViewMatches(body, view string) bool {
	if len(body) != len(view) {
		return false
	}
	for i := 0; i < len(body); i++ {
		if body[i] != view[i] && (body[i] != ' ' || view[i] != '\n') {
			return false
		}
	}
	return true
}

// lineViewPrefix returns the part of a line view that covers body, an exact
// byte prefix of the sanitized text the view was built from, or "" when there
// is none.
func lineViewPrefix(lines, body string) string {
	if len(body) > len(lines) {
		return ""
	}
	return lines[:len(body)]
}
