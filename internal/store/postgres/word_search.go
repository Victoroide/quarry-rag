package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	// allScoredMax is the number of chunks up to which a search of the whole store
	// scores every one of them. Above it chooseWords leaves out most of them.
	allScoredMax = 20_000
	// wordScopeMax is the most chunks that a search scores, because more of them take too
	// long. With conditions these are all that match. In the whole store they are those that
	// the chosen words select, estimated from the sample. A common word such as "the"
	// reaches the limit alone, and in a very large store many rare words do together.
	wordScopeMax = 50_000
	// wordDocumentsMax is the most matching documents of a search with conditions, because
	// finding the words of each one takes time as well.
	wordDocumentsMax = 20_000
	// maxQuestionWords bounds the work for one question. Real ones have fewer words.
	maxQuestionWords = 64
	// joinedMargin is how many chosen chunks for each wanted one are joined with their
	// documents, because few documents are not completed.
	joinedMargin = 4
)

// wordSearchTime is the longest that a search for words takes, with the wait for a
// connection. The vectors answer alone after it.
const wordSearchTime = 250 * time.Millisecond

// beginWordSearchSQL opens the transaction of a search for words. Every read of the words
// goes through an index: the one on their numbers, or the one on the documents, so
// that a search with conditions reads the chunks that match and no others. The
// bitmap of an index has to stay exact, because PostgreSQL would otherwise read the
// words of whole pages again as text. The time left follows.
const beginWordSearchSQL = beginListedSearchSQL + `;
SET LOCAL jit = off;
SET LOCAL enable_seqscan = off;
SET LOCAL work_mem = '16MB';
SET LOCAL statement_timeout = `

// QueryWords returns the chunks whose words fit the question best, the best first.
// Their score is the similarity of their vectors, as in QueryFiltered, so it does not
// follow the order. The hits obey the filter in the same way.
//
// A word counts more the fewer of the searched chunks hold it. With a condition in the
// filter these are the chunks that match it, and nothing else is read. Without
// one they are those of the whole store, whose sample Refresh reads.
//
// No status but WordSearchOK is an error of the caller: the vectors then answer alone.
// The error says more for WordSearchTimeout, WordSearchCanceled and WordSearchError.
func (s *VectorStore) QueryWords(ctx context.Context, q domain.WordQuery) ([]domain.ScoredChunk, domain.WordSearchStatus, error) {
	hits, status, err := s.queryWords(ctx, q)
	if err == nil && status == domain.WordSearchOK && len(hits) == 0 {
		status = domain.WordSearchNoMatch
	}
	if err != nil {
		var searchStatus SearchStatus
		searchStatus, err = classifySearchError(ctx, err)
		status, err = domain.WordSearchStatus(searchStatus), fmt.Errorf("postgres: search for words: %w", err)
	}
	metrics.FromContext(ctx).WordSearch.WithLabelValues(string(status)).Inc()
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("quarry.words.status", string(status)))
	if err != nil {
		slog.DebugContext(ctx, "search for words failed", "status", status, "error", tracing.ErrorForTelemetry(ctx, err))
		return nil, status, err
	}
	slog.DebugContext(ctx, "search for words completed", "status", status, "results", len(hits))
	return hits, status, nil
}

func (s *VectorStore) queryWords(ctx context.Context, q domain.WordQuery) ([]domain.ScoredChunk, domain.WordSearchStatus, error) {
	switch {
	case s.words == nil:
		return nil, domain.WordSearchError, errors.New("this store keeps no words")
	case q.Filter.Authorized != nil:
		return nil, domain.WordSearchError, errors.New("a search with grants has no words")
	case q.Limit < 1 || q.Limit > indexCandidates:
		return nil, domain.WordSearchError, fmt.Errorf("the limit must be between 1 and %d", indexCandidates)
	}
	numbers, unspaced := questionNumbers(q.Question)
	if unspaced {
		return nil, domain.WordSearchUnspaced, nil
	}
	known := s.words.known.Load()
	if known == nil || known.missing != 0 {
		return nil, domain.WordSearchIncomplete, nil
	}
	if len(numbers) == 0 || q.Filter.MatchesNothing() {
		return nil, domain.WordSearchOK, nil
	}
	forms, days := otherForms(q.Question, numbers)
	scored := slices.Concat(numbers, forms)
	literal, err := vectorLiteral(q.Embedding, s.dimensions)
	if err != nil {
		return nil, domain.WordSearchError, err
	}
	scope, ok, err := s.words.scope(q)
	if err != nil || !ok {
		return nil, domain.WordSearchOK, err
	}

	deadline := time.Now().Add(wordSearchTime)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	// Reading the metadata of all documents is slow work, as in searchListed.
	if len(q.Filter.Metadata) != 0 {
		if takeErr := s.client.broadSearches.take(waitCtx); takeErr != nil {
			return nil, domain.WordSearchError, takeErr
		}
		defer s.client.broadSearches.giveBack()
	}
	conn, err := s.client.Pool.Acquire(waitCtx)
	if err != nil {
		return nil, domain.WordSearchError, err
	}
	defer conn.Release()
	left, err := remaining(deadline)
	if err != nil {
		return nil, domain.WordSearchError, err
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{BeginQuery: beginWordSearchSQL + left})
	if err != nil {
		return nil, domain.WordSearchError, err
	}
	defer rollbackFencedWriterTx(ctx, tx)

	if hasConditions(q.Filter) {
		sample, matching, countErr := scope.count(ctx, tx, scored)
		if countErr != nil {
			return nil, domain.WordSearchError, countErr
		}
		if q.Document == "" && (matching.chunks > wordScopeMax || matching.documents > wordDocumentsMax) {
			return nil, domain.WordSearchTooBroad, nil
		}
		hits, rankErr := scope.rank(ctx, tx, deadline, literal, weighWords(scored, sample), nil)
		return hits, domain.WordSearchOK, rankErr
	}
	var chosen *wordChoice
	if q.Document == "" && known.chunks > allScoredMax {
		wide, most := sampledLimits(known.read, known.chunks)
		choice, selected := chooseWords(weighWords(numbers, known.sample(numbers)), known.read, wide)
		if float64(selected) > most {
			return nil, domain.WordSearchTooBroad, nil
		}
		selected = choice.addRare(weighWords(forms, known.sample(forms)), selected, wide)
		choice.addDays(days, known, selected, wide)
		chosen = &choice
	}
	hits, err := scope.rank(ctx, tx, deadline, literal, weighWords(scored, known.sample(scored)), chosen)
	return hits, domain.WordSearchOK, err
}

// sampledLimits returns the number of sampled chunks up to which a choice widens, and the
// one that stands for wordScopeMax chunks of the store.
func sampledLimits(read int, chunks int64) (wide, most float64) {
	most = wordScopeMax * float64(read) / float64(chunks)
	return min(chosenShare*float64(read), most), most
}

// questionNumbers returns the numbers of the words of a question, each once. The question
// gets the normalization of the stored texts, which changes some letters.
func questionNumbers(question string) (numbers []int32, unspaced bool) {
	words, unspaced := textutil.Words(textutil.NormalizeForIngest(question))
	for _, word := range words {
		if number := indexedNumber(word); !slices.Contains(numbers, number) {
			numbers = append(numbers, number)
		}
		if len(numbers) == maxQuestionWords {
			break
		}
	}
	return numbers, unspaced
}

// otherForms returns the numbers of the words that the question does not have, but would have
// if it wrote its numbers and days as a workbook stores them: 1234567 for 1,234,567, 16.5 for
// 16.50, and 2024-03-01 for March 1, 2024. The words of the question come first in its limit.
// days has the numbers of the three words of each day.
func otherForms(question string, numbers []int32) (forms []int32, days [][]int32) {
	for _, value := range textutil.WrittenValues(textutil.NormalizeForIngest(question)) {
		words, _ := textutil.Words(value.Plain)
		var all []int32
		for _, word := range words {
			number := indexedNumber(word)
			if !slices.Contains(numbers, number) && !slices.Contains(forms, number) {
				if len(numbers)+len(forms) == maxQuestionWords {
					return forms, days
				}
				forms = append(forms, number)
			}
			all = append(all, number)
		}
		if value.Day {
			days = append(days, all)
		}
	}
	return forms, days
}

// addRare lets each rare form of a number select chunks alone, as long as they select at
// most limit of the sampled chunks together with the choice so far. The forms come after the
// choice, because one that no chunk holds would narrow it.
func (c *wordChoice) addRare(forms []questionWord, selected int, limit float64) int {
	for _, form := range forms {
		if form.share <= rarestShare && float64(selected+len(form.holders)) <= limit {
			selected += len(form.holders)
			c.one = append(c.one, form.number)
		}
	}
	return selected
}

// addDays lets each day select the chunks that hold all its words, within the same limit.
// Alone, the words of a day are too common to select a chunk.
func (c *wordChoice) addDays(days [][]int32, known *wordKnowledge, selected int, limit float64) {
	for _, day := range days {
		holders := known.sample(day).holders
		held := 0
		for _, position := range holders[0] {
			if !slices.ContainsFunc(holders[1:], func(other []int32) bool {
				_, found := slices.BinarySearch(other, position)
				return !found
			}) {
				held++
			}
		}
		if float64(selected+held) <= limit {
			selected += held
			c.all = append(c.all, day)
		}
	}
}

// indexedNumber is wordNumber in the type of the index.
func indexedNumber(word string) int32 {
	return int32(wordNumber(word)) // #nosec G115 -- at most wordNumbers, which is below 2^31.
}

func hasConditions(filter domain.VectorFilter) bool {
	return filter.DocType != "" || filter.Collection != "" || filter.DocumentIDs != nil || len(filter.Metadata) != 0
}

// wordScope holds the conditions of a search on the documents, as SQL with its arguments.
type wordScope struct {
	words *ChunkWords
	query domain.WordQuery
}

// scope checks the conditions once. ok is false if they can match nothing.
func (w *ChunkWords) scope(q domain.WordQuery) (scope wordScope, ok bool, err error) {
	if _, _, err = appendMetadataPredicates(nil, q.Filter.Metadata); err != nil {
		return scope, false, err
	}
	ok = q.Document == "" || len(canonicalListedIDs([]string{q.Document})) > 0
	ok = ok && (q.Filter.DocumentIDs == nil || len(canonicalListedIDs(q.Filter.DocumentIDs)) > 0)
	return wordScope{words: w, query: q}, ok, nil
}

// documents appends the conditions of the filter on the relation documents as d. With
// one, only the chosen document matches.
func (s wordScope) documents(args []any, one bool) (predicates string, next []any) {
	var b strings.Builder
	add := func(sql string, value any) {
		args = append(args, value)
		fmt.Fprintf(&b, sql, len(args))
	}
	filter := s.query.Filter
	if filter.DocType != "" {
		add(" AND d.doc_type=$%d", filter.DocType)
	}
	if filter.Collection != "" {
		add(" AND d.collection=$%d", filter.Collection)
	}
	if filter.DocumentIDs != nil {
		add(" AND d.id=ANY($%d::uuid[])", canonicalListedIDs(filter.DocumentIDs))
	}
	if one && s.query.Document != "" {
		add(" AND d.id=$%d::uuid", s.query.Document)
	}
	metadata, args, _ := appendMetadataPredicates(args, filter.Metadata) // scope has checked them.
	return b.String() + metadata, args
}

// matchingCounts are the completed documents that match the conditions, and their chunks.
type matchingCounts struct{ documents, chunks int64 }

// count reads up to scopeSample chunks of the matching documents, in the order of the
// document IDs, and returns how many of them hold each word. It also returns how many
// documents match and how many chunks they have, as far as the documents say.
func (s wordScope) count(ctx context.Context, tx pgx.Tx, numbers []int32) (sample wordSample, matching matchingCounts, err error) {
	var args []any
	var holding strings.Builder
	for _, number := range numbers {
		args = append(args, fmt.Sprintf("{%d:1}/%d", number, wordNumbers))
		fmt.Fprintf(&holding, ",count(*) FILTER (WHERE words <#> $%d::text::sparsevec < 0)", len(args))
	}
	predicates, args := s.documents(args, false)
	sample.counts = make([]int, len(numbers))
	targets := []any{&matching.documents, &matching.chunks, &sample.read}
	for i := range sample.counts {
		targets = append(targets, &sample.counts[i])
	}
	// All counts are one statement, because the time limit starts again with each one.
	// The order of the subqueries makes PostgreSQL go from document to document until
	// it has enough, instead of reading and sorting the words of all of them.
	err = tx.QueryRow(ctx, s.words.statement(fmt.Sprintf(`SELECT * FROM (SELECT count(*),COALESCE(sum(d.chunk_count),0) FROM documents d WHERE d.status='completed'%[1]s) matching
		CROSS JOIN (SELECT count(*)%[2]s FROM (
		SELECT w.words FROM (SELECT d.id FROM documents d WHERE d.status='completed'%[1]s ORDER BY d.id) d
		CROSS JOIN LATERAL (SELECT w.words FROM {words} w WHERE w.document_id=d.id ORDER BY w.chunk_id OFFSET 0) w LIMIT %[3]d) read) sample`,
		predicates, holding.String(), scopeSample)), withUUIDs(args)...).Scan(targets...)
	return sample, matching, err
}

// rank scores the chunks of the matching documents, or only the chosen ones of the whole
// store, and reads the best from the vector table under the conditions of a search
// for vectors. It calculates each score once, which takes most of the time, and
// drops the chunks without a word of the question afterwards. The subqueries at the end
// make PostgreSQL look up each of the best chunks. As a join it would read all vectors of
// the scope while it has no statistics, as after a restore.
func (s wordScope) rank(ctx context.Context, tx pgx.Tx, deadline time.Time, embedding string, words []questionWord, chosen *wordChoice) ([]domain.ScoredChunk, error) {
	args := []any{embedding, weightVector(words), s.query.Limit}
	var scored, condition string
	if chosen == nil {
		condition, args = s.documents(args, true)
		scored = `SELECT w.chunk_id,w.words <#> $2::text::sparsevec AS distance FROM {words} w
			WHERE w.document_id=ANY(ARRAY(SELECT d.id FROM documents d WHERE d.status='completed'` + condition + `))`
	} else {
		condition, args = chosen.condition(args)
		scored = fmt.Sprintf(`SELECT w.chunk_id,w.distance FROM (SELECT w.chunk_id,w.document_id,w.words <#> $2::text::sparsevec AS distance FROM {words} w
			WHERE %s ORDER BY distance,w.chunk_id LIMIT %d*$3) w JOIN documents d ON d.id=w.document_id AND d.status='completed'`, condition, joinedMargin)
	}
	visible, args, _, ok := appendFilterPredicates(args, s.query.Filter, true)
	if !ok {
		return nil, nil
	}
	// A login may have rights on the columns of a search for vectors only.
	columns := `d.id,d.status,d.doc_type,d.collection,d.incarnation,d.scoped_vectors,d.vector_attempt,d.vector_mutation_pending,d.vector_incarnation_required`
	if len(s.query.Filter.Metadata) != 0 {
		columns += `,d.metadata`
	}
	left, err := remaining(deadline)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `SET LOCAL statement_timeout = `+left); err != nil {
		return nil, err
	}
	return scanScoredChunks(ctx, tx, s.words.statement(`WITH ranked AS MATERIALIZED (`+scored+` ORDER BY distance,w.chunk_id LIMIT $3)
SELECT v.chunk_id,v.document_id::text,v.chunk_index,v.doc_type,v.collection,v.text,v.kind,v.quality,v.token_count,v.pages,v.table_ids,v.row_ids,1-(v.embedding <=> $1::text::vector),
       `+rankedIdentitySQL+`,`+searchSnapshotSQL+`
FROM ranked r CROSS JOIN LATERAL (SELECT * FROM {vectors} v WHERE v.chunk_id=r.chunk_id OFFSET 0) v
 CROSS JOIN LATERAL (SELECT `+columns+` FROM documents d WHERE d.id=v.document_id OFFSET 0) d
WHERE r.distance<0 AND d.status='completed'`+visible+` ORDER BY r.distance,v.chunk_id`), withUUIDs(args)...)
}

// remaining returns the time until the deadline as a statement_timeout.
func remaining(deadline time.Time) (string, error) {
	left := time.Until(deadline).Milliseconds()
	if left < 1 {
		return "", context.DeadlineExceeded
	}
	return strconv.FormatInt(left, 10), nil
}
