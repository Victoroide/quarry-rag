package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
)

// collectionSet describes the documents that the queries of one collection can be
// limited to. sizes holds their chunk counts in ascending order.
type collectionSet struct {
	sizes []int
	// weight is the share of the collection in the sample: its queries, or its
	// chunks as long as the sample is not drawn.
	weight int
}

func collectionSets(docs []scopeDoc) map[string]*collectionSet {
	sets := map[string]*collectionSet{}
	for _, d := range docs {
		set := sets[d.collection]
		if set == nil {
			set = &collectionSet{}
			sets[d.collection] = set
		}
		set.sizes = append(set.sizes, d.chunks)
	}
	for _, set := range sets {
		slices.Sort(set.sizes)
	}
	return sets
}

// addLargest adds size to the ascending sizes and keeps only the largest of them.
func addLargest(sizes []int, size, keep int) []int {
	at, _ := slices.BinarySearch(sizes, size)
	sizes = slices.Insert(sizes, at, size)
	return sizes[max(0, len(sizes)-keep):]
}

func sum(sizes []int) int {
	total := 0
	for _, size := range sizes {
		total += size
	}
	return total
}

// documentsFor returns how many documents always hold at least that many chunks,
// whichever they are, or 0 when the whole collection has fewer.
func (s *collectionSet) documentsFor(chunks int) int {
	total := 0
	for i, size := range s.sizes {
		if total += size; total >= chunks {
			return i + 1
		}
	}
	return 0
}

// lowestRecall returns the recall that a query reaches at least, whatever the
// target ranks first: of inScope chunks only inScope-topK can stay out of the topK
// results of the target, so all others of the baseline are among them.
func lowestRecall(baseline, inScope, topK int) float64 {
	outside := max(0, inScope-topK)
	return float64(max(0, baseline-outside)) / float64(baseline)
}

// recallAdvice names the values with which the recall can fail, or returns "" when
// no other value helps. An index that ranks at random reaches a recall of about
// -top-k divided by the chunks in the documents of a query, so the advice asks for
// four times as many chunks, or for two chunks with a -top-k of 1. Only the queries
// of smaller collections then keep the mean up. The largest -top-k that can bring it
// below -min-recall wins, or else the largest one that serves the most queries.
func recallAdvice(sets map[string]*collectionSet, opts options) string {
	total := 0
	for _, set := range sets {
		total += set.weight
	}
	advice, served := "", 0
	for topK := opts.TopK; topK > 0; topK-- {
		chunks := 4 * topK
		if topK == 1 {
			chunks = 2
		}
		able, documents := 0, opts.ScopeDocuments
		for _, set := range sets {
			if n := set.documentsFor(chunks); n > 0 && set.weight > 0 {
				able += set.weight
				documents = max(documents, n)
			}
		}
		if able <= served {
			continue
		}
		served = able
		var flags []string
		if documents > opts.ScopeDocuments {
			flags = append(flags, fmt.Sprintf("-scope-documents %d", documents))
		}
		if topK < opts.TopK {
			flags = append(flags, fmt.Sprintf("-top-k %d", topK))
		}
		if len(flags) > 0 {
			advice = "pass " + strings.Join(flags, " and ")
		}
		if float64(total-able)/float64(total) < opts.MinRecall {
			break
		}
	}
	return advice
}

// unprovenRecall says that every index passes the matched queries, and what helps.
func unprovenRecall(topK int, advice string) string {
	if advice == "" {
		advice = "no other value of -scope-documents or -top-k helps, because no sampled collection holds two chunks"
	}
	return fmt.Sprintf("no matched query can show a wrong index, because the documents of each query hold at most -top-k %d chunks and every index returns all of them: %s, or accept this with -accept-unproven-recall", topK, advice)
}

// requireProvingQueries refuses a verification whose queries can prove nothing
// whatever sample is drawn. It reads only PostgreSQL, so that an applied run finds
// this out before it withdraws an approval. Reading a document hashes its text, so
// the check ends with the first collection that can prove something.
func (d deps) requireProvingQueries(ctx context.Context, opts options) error {
	var docs []scopeDoc
	largest := map[string][]int{}
	for after := ""; len(docs) < opts.MaxDocuments; {
		limit := min(opts.Page, opts.MaxDocuments-len(docs))
		page, err := d.pg.DocumentRevisions(ctx, after, limit)
		if err != nil {
			return err
		}
		for _, rev := range page {
			after = rev.ID
			docs = append(docs, scopeDoc{id: rev.ID, collection: rev.Collection, chunks: rev.Chunks})
			sizes := addLargest(largest[rev.Collection], rev.Chunks, opts.ScopeDocuments)
			if sum(sizes) > opts.TopK {
				return nil
			}
			largest[rev.Collection] = sizes
		}
		if len(page) < limit {
			break
		}
	}
	sets := collectionSets(docs)
	chunks := 0
	for _, set := range sets {
		set.weight = sum(set.sizes)
		chunks += set.weight
	}
	if chunks == 0 {
		return nil
	}
	return errors.New(unprovenRecall(opts.TopK, recallAdvice(sets, opts)))
}

// logProof prints how many of the matched queries could show a wrong index, and a
// warning when -min-recall cannot fail with them.
func (r *sampleReport) logProof(ctx context.Context) {
	if r.Queries == 0 {
		return
	}
	attrs := []any{"queries", r.Queries, "conclusive_queries", r.Conclusive, "lowest_possible_recall", r.LowestRecall, "min_recall", r.MinRecall}
	if r.LowestRecall < r.MinRecall {
		slog.InfoContext(ctx, "matched queries that can show a wrong index", attrs...)
		return
	}
	if r.advice != "" {
		attrs = append(attrs, "advice", r.advice)
	}
	slog.WarnContext(ctx, "the matched queries reach -min-recall with every index, so the recall proves nothing", attrs...)
}
