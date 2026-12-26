package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/Victoroide/quarry-rag/internal/tracing"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestQuestionNumbers(t *testing.T) {
	numbers, unspaced := questionNumbers("The valve, the KX-200 valve")
	assert.False(t, unspaced)
	assert.Equal(t, []int32{indexedNumber("the"), indexedNumber("valve"), indexedNumber("kx"), indexedNumber("200")}, numbers)
	_, unspaced = questionNumbers("KX-200 の価格")
	assert.True(t, unspaced)
	for written, stored := range map[string]string{"ＫＸ２００": "KX200", "ﬁlter": "filter", "می\u200cخواهم": "میخواهم"} {
		got, _ := questionNumbers(written)
		want, _ := questionNumbers(stored)
		assert.Equal(t, want, got, "%+q is stored as %+q", written, stored)
		assert.Equal(t, stored, textutil.NormalizeForIngest(written))
	}
	var long strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&long, "w%d ", i)
	}
	numbers, _ = questionNumbers(long.String())
	assert.Len(t, numbers, maxQuestionWords)
}

func TestOtherForms(t *testing.T) {
	for question, want := range map[string][]string{
		"Which city has 1,234,567?":            {"1234567"},
		"Which city has 1.234.567,50 €?":       {"1234567.5"},
		"Which city has 1 234 567?":            {"1234567"},
		"Which article costs 16.50 or 16,50?":  {"16.5"},
		"Who ends on March 1, 2024?":           {"03", "01"},
		"Who ends on 01.03.2024?":              {"2024", "03", "01"},
		"Who ends on 2024-03-01?":              nil,
		"Who ends on 01/03/2024?":              nil,
		"What is new in version 1.10 of 2024?": {"1.1"},
		"What is new in version 1.2.3?":        nil,
		"1,234 or 1234, and 1.234 again":       nil,
		"KX-200, 1.5 and 007":                  nil,
	} {
		numbers, _ := questionNumbers(question)
		var expected []int32
		for _, word := range want {
			expected = append(expected, indexedNumber(word))
		}
		forms, _ := otherForms(question, numbers)
		assert.Equal(t, expected, forms, question)
		// pgvector refuses a vector that names a number twice.
		all := slices.Sorted(slices.Values(slices.Concat(numbers, forms)))
		assert.Len(t, slices.Compact(all), len(numbers)+len(forms), question)
	}

	// The words of the question keep their places.
	var long strings.Builder
	for i := range maxQuestionWords - 1 {
		fmt.Fprintf(&long, "%d,%03d ", i+1, i)
	}
	numbers, _ := questionNumbers(long.String())
	require.Len(t, numbers, maxQuestionWords-1)
	forms, _ := otherForms(long.String(), numbers)
	assert.Equal(t, []int32{indexedNumber("1000")}, forms)
	numbers, _ = questionNumbers(long.String() + "last")
	forms, days := otherForms(long.String()+"last March 1, 2024", numbers)
	assert.Empty(t, forms)
	assert.Empty(t, days, "a day without all its words selects nothing")
}

// wordCorpus is a store with words whose documents a test describes.
type wordCorpus struct {
	*VectorStore
	t *testing.T
	n int
}

func newWordCorpus(t *testing.T, opts ...Option) *wordCorpus {
	t.Helper()
	_, v, _ := wordsDatabase(t, opts...)
	return &wordCorpus{VectorStore: v, t: t}
}

type wordDoc struct {
	collection, docType, status, metadata string
	texts                                 []string
}

// add stores a document with a chunk for each text and returns its ID. The chunks have IDs of
// 32 digits, as stored ones do. The last six count them, and find and query return these.
func (w *wordCorpus) add(doc wordDoc) string {
	w.t.Helper()
	id := uuid.NewString()
	doc.docType, doc.status, doc.metadata = cmp.Or(doc.docType, "text"), cmp.Or(doc.status, "completed"), cmp.Or(doc.metadata, "{}")
	grantExec(w.t, w.client, `INSERT INTO documents(id,content,status,collection,doc_type,metadata,chunk_count) VALUES($1,'text',$2,$3,$4,$5::jsonb,$6)`,
		id, doc.status, doc.collection, doc.docType, doc.metadata, len(doc.texts))
	chunks := make([]domain.Chunk, len(doc.texts))
	for i, text := range doc.texts {
		w.n++
		chunks[i] = wordChunk(fmt.Sprintf("%032d", w.n), id, text)
		chunks[i].Embedding = []float32{1, float32(w.n % 7), 0}
		chunks[i].Metadata = map[string]any{"collection": doc.collection, "doc_type": doc.docType}
	}
	require.NoError(w.t, w.Upsert(w.t.Context(), "", chunks))
	return id
}

func (w *wordCorpus) refresh() {
	w.t.Helper()
	require.NoError(w.t, w.Words().Refresh(w.t.Context()))
}

func (w *wordCorpus) find(question string, filter domain.VectorFilter) (ids []string) {
	w.t.Helper()
	return w.query(domain.WordQuery{Question: question, Filter: filter})
}

func (w *wordCorpus) query(q domain.WordQuery) (ids []string) {
	w.t.Helper()
	q.Embedding, q.Limit = []float32{1, 0, 0}, cmp.Or(q.Limit, 50)
	hits, status, err := w.QueryWords(w.t.Context(), q)
	require.NoError(w.t, err)
	want := domain.WordSearchOK
	if len(hits) == 0 {
		want = domain.WordSearchNoMatch
	}
	require.Equal(w.t, want, status)
	for _, hit := range hits {
		ids = append(ids, string(hit.Chunk.ID)[26:])
	}
	return ids
}

func TestWordsFindACodeThatItsVectorMisses(t *testing.T) {
	parallelDatabaseTest(t)
	w := newWordCorpus(t)
	for range 20 {
		w.add(wordDoc{texts: []string{"The price of the pump is in the list of the year."}})
	}
	document := w.add(wordDoc{collection: "valves", texts: []string{"The price of valve KX-200 is 14 EUR."}})
	w.refresh()
	hits, status, err := w.QueryWords(t.Context(), domain.WordQuery{Question: "What is the price of the KX-200?", Embedding: []float32{1, 0, 0}, Limit: 5})
	require.NoError(t, err)
	require.Equal(t, domain.WordSearchOK, status)
	require.Len(t, hits, 5)
	require.Equal(t, domain.DocumentID(document), hits[0].Chunk.DocumentID)
	require.Equal(t, "The price of valve KX-200 is 14 EUR.", hits[0].Chunk.Text)
	require.Equal(t, "valves", hits[0].Chunk.Metadata["collection"])
	require.NotEmpty(t, hits[0].ObservedIncarnation)
	near, err := w.QueryFiltered(t.Context(), []float32{1, 0, 0}, 50, domain.VectorFilter{})
	require.NoError(t, err)
	for _, hit := range hits {
		at := slices.IndexFunc(near, func(sc domain.ScoredChunk) bool { return sc.Chunk.ID == hit.Chunk.ID })
		require.InDelta(t, near[at].Score, hit.Score, 1e-6, "the score is that of the vector, not of the words")
	}
	require.Empty(t, w.find("Nothing fits: zebra", domain.VectorFilter{}))
	require.Empty(t, w.find("?!", domain.VectorFilter{}))
}

// A workbook stores its numbers and days without the form in which it shows them.
func TestWordsFindTheStoredFormOfANumberOrDay(t *testing.T) {
	parallelDatabaseTest(t)
	w := newWordCorpus(t)
	w.add(wordDoc{collection: "cities", texts: []string{
		"City: Berlin | Total: 1234567 | End: 2024-03-01", "City: Rome | Total: 7654321 | End: 2024-04-02", "City: Oslo | Total: 16.5 | End: 2025-05-03",
	}})
	w.refresh()
	for _, filter := range []domain.VectorFilter{{}, {Collection: "cities"}} {
		for question, want := range map[string]string{
			"Who has 1,234,567?": "000001", "Who has 1,234,567 or 1234567?": "000001", "Who has 7.654.321?": "000002",
			"Who has 16.50?": "000003", "Who stops on March 1, 2024?": "000001", "Who stops on 02.04.2024?": "000002",
		} {
			found := w.find(question, filter)
			require.NotEmpty(t, found, question)
			require.Equal(t, want, found[0], question)
		}
		// A form that no chunk holds changes nothing.
		require.Empty(t, w.find("Who has 9,999,999?", filter))
		require.Equal(t, w.find("City Berlin total", filter), w.find("City Berlin total 9,999,999.50", filter))
	}
}

// TestWordsRankLikeBM25 compares the order with one computed here from the texts.
func TestWordsRankLikeBM25(t *testing.T) {
	parallelDatabaseTest(t)
	w := newWordCorpus(t)
	random := rand.New(rand.NewPCG(3, 4)) // #nosec G404 -- repeatable test data.
	texts := map[string]string{}
	for range 40 {
		var doc []string
		for range 5 {
			var b strings.Builder
			for range 5 + random.IntN(120) {
				fmt.Fprintf(&b, "w%d ", int(math.Pow(1.06, float64(random.IntN(90)))))
			}
			if len(doc) == 0 {
				b.WriteString("first")
			}
			doc = append(doc, b.String())
		}
		first := w.n
		w.add(wordDoc{collection: "one", texts: doc})
		for i, text := range doc {
			texts[fmt.Sprintf("%06d", first+i+1)] = text
		}
	}
	w.refresh()
	// Fewer chunks than the limit hold a word of the second question.
	for _, question := range []string{"w1 w3 w17 w40 w88 w150 unknown", "first unknown"} {
		holding := map[string]int{}
		for _, text := range texts {
			for word := range strings.FieldsSeq(question) {
				if slices.Contains(strings.Fields(text), word) {
					holding[word]++
				}
			}
		}
		score := func(text string) (sum float64) {
			fields := strings.Fields(text)
			for word := range strings.FieldsSeq(question) {
				count := 0.0
				for _, field := range fields {
					if field == word {
						count++
					}
				}
				share := max(0.003, (float64(holding[word])+0.5)/float64(len(texts)+1))
				sum += -math.Log(share) * count * 2.2 / (count + 1.2*(0.25+0.75*float64(len(fields))/250))
			}
			return sum
		}
		var want []string
		for id, text := range texts {
			if score(text) > 0 {
				want = append(want, id)
			}
		}
		slices.SortFunc(want, func(a, b string) int { return cmp.Or(cmp.Compare(score(texts[b]), score(texts[a])), cmp.Compare(a, b)) })
		require.Equal(t, question == "first unknown", len(want) < 50, "%d chunks hold a word of the question", len(want))
		for _, filter := range []domain.VectorFilter{{}, {Collection: "one"}} {
			require.Equal(t, want[:min(50, len(want))], w.find(question, filter))
		}
	}
}

func TestWordsObeyTheConditionsOfASearch(t *testing.T) {
	parallelDatabaseTest(t)
	w := newWordCorpus(t)
	text := []string{"valve KX-200"}
	manual := w.add(wordDoc{collection: "a", docType: "manual", metadata: `{"status": "current"}`, texts: text})         // 000001
	guide := w.add(wordDoc{collection: "a", docType: "guide", metadata: `{"status": "old"}`, texts: text})               // 000002
	other := w.add(wordDoc{collection: "b", docType: "manual", metadata: `{"status": "current"}`, texts: text})          // 000003
	w.add(wordDoc{collection: "a", docType: "manual", status: "processing", texts: text})                                // 000004
	w.add(wordDoc{collection: "a", docType: "manual", status: "failed", metadata: `{"status": "current"}`, texts: text}) // 000005
	moved := w.add(wordDoc{collection: "a", docType: "manual", metadata: `{"status": "current"}`, texts: text})          // 000006
	grantExec(t, w.client, `UPDATE chunk_vectors SET collection='c',doc_type='note' WHERE document_id=$1`, moved)
	w.refresh()
	current := []domain.MetadataCondition{{Key: "status", Op: domain.MetadataEqual, Value: "current"}}
	for name, test := range map[string]struct {
		query domain.WordQuery
		want  []string
	}{
		"nothing":                  {domain.WordQuery{}, []string{"000001", "000002", "000003", "000006"}},
		"collection":               {domain.WordQuery{Filter: domain.VectorFilter{Collection: "a"}}, []string{"000001", "000002"}},
		"type":                     {domain.WordQuery{Filter: domain.VectorFilter{DocType: "manual"}}, []string{"000001", "000003"}},
		"documents":                {domain.WordQuery{Filter: domain.VectorFilter{DocumentIDs: []string{guide, other}}}, []string{"000002", "000003"}},
		"no documents":             {domain.WordQuery{Filter: domain.VectorFilter{DocumentIDs: []string{}}}, nil},
		"no valid documents":       {domain.WordQuery{Filter: domain.VectorFilter{DocumentIDs: []string{"x"}}}, nil},
		"metadata":                 {domain.WordQuery{Filter: domain.VectorFilter{Metadata: current}}, []string{"000001", "000003", "000006"}},
		"all together":             {domain.WordQuery{Filter: domain.VectorFilter{Collection: "a", DocType: "manual", DocumentIDs: []string{manual, guide, other}, Metadata: current}}, []string{"000001"}},
		"unknown collection":       {domain.WordQuery{Filter: domain.VectorFilter{Collection: "z"}}, nil},
		"one document":             {domain.WordQuery{Document: guide}, []string{"000002"}},
		"one document of a filter": {domain.WordQuery{Document: guide, Filter: domain.VectorFilter{Collection: "a"}}, []string{"000002"}},
		"one document outside":     {domain.WordQuery{Document: other, Filter: domain.VectorFilter{Collection: "a"}}, nil},
		"one invalid document":     {domain.WordQuery{Document: "x"}, nil},
	} {
		test.query.Question = "KX-200"
		assert.Equal(t, test.want, w.query(test.query), name)
		if test.query.Document == "" {
			near, err := w.QueryFiltered(t.Context(), []float32{1, 0, 0}, 50, test.query.Filter)
			require.NoError(t, err)
			var ids []string
			for _, hit := range near {
				ids = append(ids, string(hit.Chunk.ID)[26:])
			}
			slices.Sort(ids)
			assert.Equal(t, test.want, ids, "%s: every chunk holds the words, so both searches find the same", name)
		}
	}
	require.NoError(t, w.client.DeleteDocument(t.Context(), domain.DocumentID(manual)))
	assert.Equal(t, []string{"000002"}, w.find("KX-200", domain.VectorFilter{Collection: "a"}))
	grantExec(t, w.client, `UPDATE documents SET status='processing' WHERE id=$1`, guide)
	assert.Empty(t, w.find("KX-200", domain.VectorFilter{Collection: "a"}))
}

// TestWordsAreWeighedInTheSearchedChunks adds chunks outside of the conditions and
// expects the same hits in the same order.
func TestWordsAreWeighedInTheSearchedChunks(t *testing.T) {
	parallelDatabaseTest(t)
	recorder := &wordStatements{}
	w := newWordCorpus(t, WithQueryTracer(recorder))
	var listed []string
	add := func(texts ...string) {
		listed = append(listed, w.add(wordDoc{collection: "a", docType: "manual", metadata: `{"team": "a"}`, texts: texts}))
	}
	// Both words stand together in twelve chunks, and each alone in one.
	for range 12 {
		add("red blue filler text")
	}
	add("red other filler text", "blue other filler text", "green filler text")
	for range 30 {
		add("filler text of the same length")
	}
	w.refresh()
	filters := map[string]domain.VectorFilter{
		"collection": {Collection: "a"}, "type": {DocType: "manual"}, "documents": {DocumentIDs: listed},
		"metadata": {Metadata: []domain.MetadataCondition{{Key: "team", Op: domain.MetadataEqual, Value: "a"}}},
	}
	const question = "red blue green"
	before := map[string][]string{}
	for name, filter := range filters {
		before[name] = w.find(question, filter)
		require.Len(t, before[name], 15, name)
	}
	for name := range filters {
		require.Equal(t, before["collection"], before[name], name)
	}
	whole := w.find(question, domain.VectorFilter{})
	same := func(when string) {
		t.Helper()
		w.refresh()
		for name, filter := range filters {
			require.Equal(t, before[name], w.find(question, filter), "%s: %s", when, name)
			require.Equal(t, w.query(domain.WordQuery{Question: question, Filter: filter, Document: listed[12]}),
				w.query(domain.WordQuery{Question: question, Filter: domain.VectorFilter{DocumentIDs: listed}, Document: listed[12]}), "%s: %s", when, name)
		}
	}
	w.add(wordDoc{collection: "b", docType: "note", metadata: `{"team": "b"}`, texts: []string{"blue elsewhere"}})
	same("one chunk with one of the words")
	texts := make([]string, 500)
	for i := range texts {
		texts[i] = "blue green elsewhere"
	}
	w.add(wordDoc{collection: "b", docType: "note", metadata: `{"team": "b"}`, texts: texts})
	same("500 chunks with the words")
	w.add(wordDoc{collection: "a", docType: "manual", metadata: `{"team": "a"}`, status: "processing", texts: texts})
	same("500 chunks of a document that is not completed")

	// The table is so small that PostgreSQL would like to read all of it.
	grantExec(t, w.client, `ANALYZE chunk_words`)
	for name, filter := range filters {
		recorder.reset()
		require.Equal(t, before[name], w.find(question, filter), name)
		sql, args := recorder.last()
		used, read := wordRowsRead(t, w.client, beginWordSearchSQL+"0", sql, args)
		require.Equal(t, []string{"idx_chunk_words_document_id"}, used, name)
		require.InDelta(t, 12+3+30, read, 0.5, "%s: every chunk that matches and no other", name)
	}
	require.NotEqual(t, whole, w.find(question, domain.VectorFilter{})[:15], "a search of the whole store does count them")

	// What is known of the whole store plays no part in a search with conditions.
	known := *w.words.known.Load()
	known.holders, known.read, known.chunks = map[int32][]int32{indexedNumber("red"): positions(0, 400)}, 400, 5_000_000
	w.words.known.Store(&known)
	for name, filter := range filters {
		require.Equal(t, before[name], w.find(question, filter), name)
	}
}

// TestOneDocumentIsWeighedInItsScope has a word that is rare in the document and common in
// the collection.
func TestOneDocumentIsWeighedInItsScope(t *testing.T) {
	parallelDatabaseTest(t)
	recorder := &wordStatements{}
	w := newWordCorpus(t, WithQueryTracer(recorder))
	texts := []string{"blue filler text"} // 000001
	for range 10 {
		texts = append(texts, "red filler text")
	}
	document := w.add(wordDoc{collection: "a", texts: texts})
	for range 20 {
		w.add(wordDoc{collection: "a", texts: []string{"blue filler text"}})
	}
	w.refresh()
	for _, filter := range []domain.VectorFilter{{}, {Collection: "a"}} {
		hits := w.query(domain.WordQuery{Question: "red blue", Document: document, Filter: filter})
		require.Len(t, hits, len(texts))
		require.Equal(t, "000001", hits[len(hits)-1])
	}
	require.Equal(t, "000001", w.find("red blue", domain.VectorFilter{DocumentIDs: []string{document}})[0], "here the document is the scope")

	// The table has a single page, which PostgreSQL would like to read as a whole.
	grantExec(t, w.client, `ANALYZE chunk_words`)
	recorder.reset()
	w.find("red blue", domain.VectorFilter{DocumentIDs: []string{document}})
	sql, args := recorder.last()
	used, read := wordRowsRead(t, w.client, beginWordSearchSQL+"0", sql, args)
	require.Equal(t, []string{"idx_chunk_words_document_id"}, used)
	require.InDelta(t, len(texts), read, 0.5)
}

func TestWordSearchGivesWayToTheVectors(t *testing.T) {
	parallelDatabaseTest(t)
	w := newWordCorpus(t)
	service := metrics.NewService(nil)
	ctx := metrics.WithService(t.Context(), service)
	document := w.add(wordDoc{collection: "a", texts: []string{"valve KX-200"}})
	ask := func(ctx context.Context, change func(q *domain.WordQuery)) (domain.WordSearchStatus, error) {
		q := domain.WordQuery{Question: "KX-200", Embedding: []float32{1, 0, 0}, Limit: 5}
		if change != nil {
			change(&q)
		}
		hits, status, err := w.QueryWords(ctx, q)
		if status != domain.WordSearchOK {
			require.Empty(t, hits)
		}
		return status, err
	}
	expect := func(want domain.WordSearchStatus, message string, change func(q *domain.WordQuery)) {
		t.Helper()
		status, err := ask(ctx, change)
		require.Equal(t, want, status)
		if message == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, message)
		}
	}
	expect(domain.WordSearchIncomplete, "", nil) // Nobody has counted yet.
	w.refresh()
	expect(domain.WordSearchOK, "", nil)
	grantExec(t, w.client, `DELETE FROM chunk_words`)
	w.refresh()
	expect(domain.WordSearchIncomplete, "", nil)
	_, _, err := w.Words().AddMissing(ctx, "", 10)
	require.NoError(t, err)
	w.refresh()
	expect(domain.WordSearchOK, "", nil)

	grantExec(t, w.client, `ALTER TABLE chunk_vectors DISABLE TRIGGER chunk_words_forget`)
	require.ErrorContains(t, w.Words().Refresh(ctx), "not those of this release")
	expect(domain.WordSearchIncomplete, "", nil)
	grantExec(t, w.client, `ALTER TABLE chunk_vectors ENABLE TRIGGER chunk_words_forget`)
	w.refresh()
	expect(domain.WordSearchOK, "", nil)

	expect(domain.WordSearchUnspaced, "", func(q *domain.WordQuery) { q.Question = "KX-200 の価格" })
	expect(domain.WordSearchError, "grants", func(q *domain.WordQuery) { q.Filter.Authorized = &domain.AuthorizedScope{} })
	expect(domain.WordSearchError, "limit", func(q *domain.WordQuery) { q.Limit = 0 })
	expect(domain.WordSearchError, "dimension", func(q *domain.WordQuery) { q.Embedding = []float32{1} })
	expect(domain.WordSearchError, "metadata", func(q *domain.WordQuery) { q.Filter.Metadata = []domain.MetadataCondition{{}} })
	grantExec(t, w.client, `UPDATE documents SET chunk_count=$2 WHERE id=$1`, document, wordScopeMax+1)
	expect(domain.WordSearchTooBroad, "", func(q *domain.WordQuery) { q.Filter.Collection = "a" })
	expect(domain.WordSearchOK, "", func(q *domain.WordQuery) { q.Filter.Collection, q.Document = "a", document })
	// Only the completed documents that match count for this limit.
	w.add(wordDoc{collection: "b", texts: []string{"valve KX-200"}})
	expect(domain.WordSearchOK, "", func(q *domain.WordQuery) { q.Filter.Collection = "b" })
	grantExec(t, w.client, `UPDATE documents SET status='processing' WHERE id=$1`, document)
	expect(domain.WordSearchNoMatch, "", func(q *domain.WordQuery) { q.Filter.Collection = "a" })
	grantExec(t, w.client, `UPDATE documents SET status='completed' WHERE id=$1`, document)
	grantExec(t, w.client, `UPDATE documents SET chunk_count=1 WHERE id=$1`, document)

	// A search that has to wait ends in time, and the connection stays usable.
	lock, err := w.client.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = lock.Rollback(context.WithoutCancel(ctx)) }()
	_, err = lock.Exec(ctx, `LOCK TABLE chunk_words IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	for _, collection := range []string{"", "a"} {
		start := time.Now()
		expect(domain.WordSearchTimeout, "search for words", func(q *domain.WordQuery) { q.Filter.Collection = collection })
		require.Less(t, time.Since(start), 10*wordSearchTime)
	}
	canceled, cancel := context.WithCancel(ctx)
	time.AfterFunc(wordSearchTime/5, cancel)
	status, err := ask(canceled, nil)
	require.Equal(t, domain.WordSearchCanceled, status)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, lock.Rollback(ctx))
	expect(domain.WordSearchOK, "", nil)

	// So does one that finds no free connection.
	var held []*pgxpool.Conn
	for range w.client.Pool.Config().MaxConns {
		conn, acquireErr := w.client.Pool.Acquire(ctx)
		require.NoError(t, acquireErr)
		held = append(held, conn)
	}
	expect(domain.WordSearchTimeout, "search for words", nil)
	for _, conn := range held {
		conn.Release()
	}

	// Reading the metadata of all documents takes one of the places that slow searches share.
	places := cap(w.client.broadSearches)
	for range places {
		require.True(t, w.client.broadSearches.tryTake())
	}
	metadata := []domain.MetadataCondition{{Key: "team", Op: domain.MetadataEqual, Value: "a"}}
	expect(domain.WordSearchTimeout, "search for words", func(q *domain.WordQuery) { q.Filter.Metadata = metadata })
	expect(domain.WordSearchOK, "", func(q *domain.WordQuery) { q.Filter.Collection = "a" })
	for range places {
		w.client.broadSearches.giveBack()
	}
	expect(domain.WordSearchNoMatch, "", func(q *domain.WordQuery) { q.Filter.Metadata = metadata })
	require.Empty(t, w.client.broadSearches, "a finished search gives its place back")

	plain, err := OpenGenerationVectorStore(ctx, w.client, 3, LegacyGeneration)
	require.NoError(t, err)
	require.Nil(t, plain.Words())
	_, status, err = plain.QueryWords(ctx, domain.WordQuery{Question: "KX-200", Embedding: []float32{1, 0, 0}, Limit: 5})
	require.Equal(t, domain.WordSearchError, status)
	require.ErrorContains(t, err, "keeps no words")
	require.NoError(t, w.Words().Drop(ctx))
	w.refresh()
	expect(domain.WordSearchIncomplete, "", nil)

	var out strings.Builder
	require.NoError(t, service.Registry.WriteText(&out))
	for status, count := range map[string]int{"ok": 7, "no_match": 2, "incomplete": 4, "unspaced": 1, "too_broad": 1, "timeout": 4, "canceled": 1, "error": 5} {
		require.Contains(t, out.String(), fmt.Sprintf("quarry_word_search_total{status=%q} %d\n", status, count))
	}
}

// scopeStatus asks for a word of every chunk of the corpus.
func (w *wordCorpus) scopeStatus(filter domain.VectorFilter) domain.WordSearchStatus {
	w.t.Helper()
	_, status, err := w.QueryWords(w.t.Context(), domain.WordQuery{Question: "valve", Embedding: []float32{1, 0, 0}, Limit: 5, Filter: filter})
	require.NoError(w.t, err)
	return status
}

func TestAScopeOfExactlyTheMostChunksIsSearched(t *testing.T) {
	parallelDatabaseTest(t)
	w := newWordCorpus(t)
	document := w.add(wordDoc{collection: "a", texts: []string{"valve KX-200"}})
	w.refresh()
	for chunks, want := range map[int]domain.WordSearchStatus{wordScopeMax: domain.WordSearchOK, wordScopeMax + 1: domain.WordSearchTooBroad} {
		grantExec(t, w.client, `UPDATE documents SET chunk_count=$2 WHERE id=$1`, document, chunks)
		require.Equal(t, want, w.scopeStatus(domain.VectorFilter{Collection: "a"}), "%d matching chunks", chunks)
	}

	// Without conditions the sample stands for the store, and each of its chunks has the word.
	for chunks, want := range map[int64]domain.WordSearchStatus{wordScopeMax: domain.WordSearchOK, wordScopeMax + 1: domain.WordSearchTooBroad} {
		store := *w.words.known.Load()
		store.chunks = chunks
		w.words.known.Store(&store)
		require.Equal(t, want, w.scopeStatus(domain.VectorFilter{}), "%d stored chunks", chunks)
	}
}

func TestAScopeOfExactlyTheMostDocumentsIsSearched(t *testing.T) {
	parallelDatabaseTest(t)
	w := newWordCorpus(t)
	w.add(wordDoc{collection: "a", texts: []string{"valve KX-200"}})
	w.refresh()
	documents := func(status string, count int) {
		grantExec(t, w.client, `INSERT INTO documents(id,content,status,collection,chunk_count) SELECT gen_random_uuid(),'text',$1,'a',0 FROM generate_series(1,$2::int)`, status, count)
	}
	documents("completed", wordDocumentsMax-1)
	require.Equal(t, domain.WordSearchOK, w.scopeStatus(domain.VectorFilter{Collection: "a"}))
	documents("processing", 1)
	require.Equal(t, domain.WordSearchOK, w.scopeStatus(domain.VectorFilter{Collection: "a"}), "an unfinished document is not searched, so it does not count")
	documents("completed", 1)
	require.Equal(t, domain.WordSearchTooBroad, w.scopeStatus(domain.VectorFilter{Collection: "a"}))
}

// TestALargeStoreScoresTheChosenChunksThroughTheIndex has more than allScoredMax chunks. Every
// chunk has two common words, and few have a rare one.
func TestALargeStoreScoresTheChosenChunksThroughTheIndex(t *testing.T) {
	parallelDatabaseTest(t)
	recorder := &wordStatements{}
	c, v, words := wordsDatabase(t, WithQueryTracer(recorder))
	ctx := t.Context()
	entry := func(names ...string) string {
		var numbers []uint64
		for _, name := range names {
			numbers = append(numbers, wordNumber(name))
		}
		slices.Sort(numbers)
		var parts []string
		for _, number := range numbers {
			parts = append(parts, strconv.FormatUint(number, 10)+":1")
		}
		return "'{" + strings.Join(parts, ",") + "}/1000000000'::sparsevec"
	}
	prepare(t, c, `DROP INDEX idx_chunk_vectors_embedding`, fmt.Sprintf(`INSERT INTO documents(id,content,status,collection,chunk_count)
		SELECT ('00000000-0000-4000-8000-'||lpad(d::text,12,'0'))::uuid,'text','completed',CASE WHEN d<=205 THEN 'large' ELSE 'rest' END,100 FROM generate_series(1,%d) d`, 220),
		`INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
		SELECT md5(i::text),('00000000-0000-4000-8000-'||lpad((1+i%220)::text,12,'0'))::uuid,i/220,'text',CASE WHEN 1+i%220<=205 THEN 'large' ELSE 'rest' END,'chunk '||i,1,'[1,0,0]' FROM generate_series(0,21999) i`,
		`INSERT INTO chunk_words(chunk_id,document_id,rules,words) SELECT chunk_id,document_id,1,CASE
			WHEN text='chunk 5000' THEN `+entry("the", "of", "rare", "1234567")+` WHEN text IN ('chunk 5001','chunk 5219') THEN `+entry("the", "of", "seldom", "less")+`
			WHEN text='chunk 5002' THEN `+entry("the", "of", "2024", "03", "01")+` WHEN right(text,1)='8' THEN `+entry("the", "of", "2024", "01")+`
			WHEN right(text,1)='7' THEN `+entry("the", "of", "less", "2024", "03")+` ELSE `+entry("the", "of")+` END FROM chunk_vectors`)
	require.NoError(t, words.Refresh(ctx))
	// PostgreSQL has no statistics yet, as after a restore. The search reads the vectors of the
	// hits all the same, and not those of the whole collection.
	_, fresh, freshErr := v.QueryWords(ctx, domain.WordQuery{Question: "rare", Embedding: []float32{1, 0, 0}, Limit: 50, Filter: domain.VectorFilter{Collection: "large"}})
	require.NoError(t, freshErr)
	require.Equal(t, domain.WordSearchOK, fresh)
	statements := recorder.found()
	require.GreaterOrEqual(t, len(statements), 2)
	require.Contains(t, statements[len(statements)-2], "sum(d.chunk_count)", "one statement makes both counts, because each one has a time limit of its own")
	sql, args := recorder.last()
	_, read := tableRowsRead(t, c, "chunk_vectors", beginWordSearchSQL+"0", sql, args)
	require.LessOrEqual(t, read, 50.0)
	prepare(t, c, `ANALYZE documents; ANALYZE chunk_vectors; ANALYZE chunk_words`)
	require.EqualValues(t, 22_000, words.known.Load().chunks)
	require.Equal(t, storeSample, words.known.Load().read)
	const large = 205 * 100
	for name, test := range map[string]struct {
		query domain.WordQuery
		read  float64 // How many rows of the words the search reads.
		index string
	}{
		"the whole store": {domain.WordQuery{}, 3, "idx_chunk_words_numbers"},
		"a collection":    {domain.WordQuery{Filter: domain.VectorFilter{Collection: "large"}}, large, "idx_chunk_words_document_id"},
		"one document":    {domain.WordQuery{Document: "00000000-0000-4000-8000-000000000161"}, 100, "idx_chunk_words_document_id"},
	} {
		recorder.reset()
		test.query.Question, test.query.Embedding, test.query.Limit = "the of rare seldom less", []float32{1, 0, 0}, 3
		hits, status, err := v.QueryWords(ctx, test.query)
		require.NoError(t, err)
		require.Equal(t, domain.WordSearchOK, status)
		require.Len(t, hits, 3)
		if test.query.Document == "" {
			require.ElementsMatch(t, []string{"chunk 5001", "chunk 5219"}, []string{hits[0].Chunk.Text, hits[1].Chunk.Text}, "two rare words before one")
			require.Equal(t, "chunk 5000", hits[2].Chunk.Text)
		} else {
			require.Equal(t, "chunk 5000", hits[0].Chunk.Text)
		}

		sql, args := recorder.last()
		used, read := wordRowsRead(t, c, beginWordSearchSQL+"0", sql, args)
		require.Equal(t, []string{test.index}, used, name)
		require.InDelta(t, test.read, read, 0.5, name)
	}

	// The two best chunks belong to documents that are not completed, so the third one is the answer.
	grantExec(t, c, `UPDATE documents SET status='processing' WHERE id IN (SELECT document_id FROM chunk_vectors WHERE text IN ('chunk 5001','chunk 5219'))`)
	hits, status, err := v.QueryWords(ctx, domain.WordQuery{Question: "the of rare seldom less", Embedding: []float32{1, 0, 0}, Limit: 1})
	require.NoError(t, err)
	require.Equal(t, domain.WordSearchOK, status)
	require.Len(t, hits, 1)
	require.Equal(t, "chunk 5000", hits[0].Chunk.Text)

	// A misspelled word is in no chunk, and the other one is too common to select any alone.
	for question, want := range map[string]domain.WordSearchStatus{"the misspeled": domain.WordSearchNoMatch, "the": domain.WordSearchOK} {
		_, found, findErr := v.QueryWords(ctx, domain.WordQuery{Question: question, Embedding: []float32{1, 0, 0}, Limit: 5})
		require.NoError(t, findErr)
		require.Equal(t, want, found, question)
	}

	// The stored form of a number selects its chunk alone, and one that no chunk holds changes nothing.
	hits, _, err = v.QueryWords(ctx, domain.WordQuery{Question: "the 1,234,567", Embedding: []float32{1, 0, 0}, Limit: 5})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, "chunk 5000", hits[0].Chunk.Text)
	hits, _, err = v.QueryWords(ctx, domain.WordQuery{Question: "the rare 7,654,321", Embedding: []float32{1, 0, 0}, Limit: 5})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, "chunk 5000", hits[0].Chunk.Text)

	// Each word of the day is in thousands of chunks, and only one chunk has all three.
	for _, question := range []string{"the 01.03.2024", "the March 1, 2024"} {
		hits, _, err = v.QueryWords(ctx, domain.WordQuery{Question: question, Embedding: []float32{1, 0, 0}, Limit: 5})
		require.NoError(t, err)
		require.Len(t, hits, 1, question)
		require.Equal(t, "chunk 5002", hits[0].Chunk.Text, question)
	}

	// In a larger store, the word that every chunk holds would select more than the limit.
	big := *words.known.Load()
	big.chunks = 10 * wordScopeMax
	words.known.Store(&big)
	for question, want := range map[string]domain.WordSearchStatus{"the": domain.WordSearchTooBroad, "the of": domain.WordSearchTooBroad, "the rare": domain.WordSearchOK} {
		_, found, findErr := v.QueryWords(ctx, domain.WordQuery{Question: question, Embedding: []float32{1, 0, 0}, Limit: 5})
		require.NoError(t, findErr)
		require.Equal(t, want, found, question)
	}
}

func TestSampledLimits(t *testing.T) {
	wide, most := sampledLimits(5000, 100_000)
	assert.Equal(t, []float64{200, 2500}, []float64{wide, most})
	// Four percent of a very large store are more chunks than a search scores.
	wide, most = sampledLimits(5000, 100*wordScopeMax)
	assert.Equal(t, []float64{50, 50}, []float64{wide, most})
}

// TestWordSearchTellsNoWeights replaces the logger of the process, so it does not run beside
// other tests.
func TestWordSearchTellsNoWeights(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	w := newWordCorpus(t, WithQueryTracer(tracing.NewQueryTracer()))
	w.add(wordDoc{collection: "a", texts: []string{"valve KX-200", "pump", "pump two"}})
	w.refresh()
	var lines strings.Builder
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&lines, &slog.HandlerOptions{Level: slog.LevelDebug})))
	ctx, span := provider.Tracer("test").Start(t.Context(), "query")
	for _, collection := range []string{"", "a"} {
		_, status, err := w.QueryWords(ctx, domain.WordQuery{Question: "KX-200 pump", Embedding: []float32{1, 0, 0}, Limit: 5, Filter: domain.VectorFilter{Collection: collection}})
		require.NoError(t, err)
		require.Equal(t, domain.WordSearchOK, status)
	}
	span.End()

	logged := lines.String()
	told := logged
	for _, ended := range spans.Ended() {
		for _, attribute := range ended.Attributes() {
			if strings.HasPrefix(string(attribute.Key), "quarry.") {
				require.Equal(t, "quarry.words.status", string(attribute.Key))
				require.Equal(t, "ok", attribute.Value.String())
			}
			told += attribute.Value.String() + "\n"
		}
	}
	require.Contains(t, told, "search for words completed")
	for _, word := range []string{"kx", "200", "pump"} {
		require.NotContains(t, told, strconv.FormatUint(wordNumber(word), 10))
	}
	for line := range strings.Lines(logged) {
		var fields map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &fields))
		for name := range fields {
			require.Contains(t, []string{"time", "level", "msg", "status", "results"}, name, line)
		}
		require.Equal(t, "ok", fields["status"])
		require.EqualValues(t, 3, fields["results"])
	}
}

// TestTheSharesOfAScopeComeFromItsFirstChunks has more chunks in a scope than a search counts. The
// first ones hold the word early, and the later ones the word late.
func TestTheSharesOfAScopeComeFromItsFirstChunks(t *testing.T) {
	parallelDatabaseTest(t)
	c, v, words := wordsDatabase(t)
	number := func(word string) string { return "{" + strconv.FormatUint(wordNumber(word), 10) + ":1}/1000000000" }
	// The documents of the collection many have 100 chunks each, the one of single has 4,000.
	prepare(t, c, `DROP INDEX idx_chunk_vectors_embedding`, `INSERT INTO documents(id,content,status,collection,chunk_count)
		SELECT ('00000000-0000-4000-8000-'||lpad(d::text,12,'0'))::uuid,'text','completed',CASE WHEN d<=40 THEN 'many' ELSE 'single' END,CASE WHEN d<=40 THEN 100 ELSE 4000 END FROM generate_series(1,41) d`,
		`INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,collection,text,token_count,embedding)
		SELECT kind||lpad(i::text,6,'0'),('00000000-0000-4000-8000-'||lpad(CASE WHEN kind='many' THEN 1+i/100 ELSE 41 END::text,12,'0'))::uuid,i,'text',kind,CASE WHEN i<2000 THEN 'early' ELSE 'late' END,1,'[1,0,0]'
		FROM (VALUES ('many'),('single')) kinds(kind),generate_series(3999,0,-1) i`,
		`INSERT INTO chunk_words(chunk_id,document_id,rules,words) SELECT chunk_id,document_id,1,CASE text WHEN 'early' THEN '`+number("early")+`'::sparsevec ELSE '`+number("late")+`'::sparsevec END FROM chunk_vectors`)
	require.NoError(t, words.Refresh(t.Context()))
	for _, collection := range []string{"many", "single"} {
		hits, status, err := v.QueryWords(t.Context(), domain.WordQuery{Question: "early late", Embedding: []float32{1, 0, 0}, Limit: 5, Filter: domain.VectorFilter{Collection: collection}})
		require.NoError(t, err)
		require.Equal(t, domain.WordSearchOK, status)
		require.Len(t, hits, 5)
		require.Equal(t, collection+"002000", string(hits[0].Chunk.ID), "every counted chunk holds the word early, so late is the rare one")
	}
}

func TestTheSampleFollowsTheStore(t *testing.T) {
	parallelDatabaseTest(t)
	w := newWordCorpus(t)
	text := func(n int) []string { return slices.Repeat([]string{"some text"}, n) }
	w.add(wordDoc{texts: text(100)})
	w.refresh()
	first := w.words.known.Load()
	require.Equal(t, 100, first.read)
	require.Len(t, first.holders[indexedNumber("some")], 100)
	w.add(wordDoc{texts: text(19)})
	w.refresh()
	require.Equal(t, 100, w.words.known.Load().read, "a small change needs no new sample")
	require.Equal(t, first.sampledOn, w.words.known.Load().sampledOn, "a count does not make the sample younger")
	require.EqualValues(t, 119, w.words.known.Load().chunks)
	w.add(wordDoc{texts: text(1)})
	w.refresh()
	require.Equal(t, 120, w.words.known.Load().read)

	// Other texts in the same number of chunks are seen when the sample is old.
	grantExec(t, w.client, `UPDATE chunk_vectors SET text='other words'`)
	_, _, err := w.Words().AddMissing(t.Context(), "", 1000)
	require.NoError(t, err)
	w.refresh()
	require.Empty(t, w.words.known.Load().holders[indexedNumber("other")])
	old := *w.words.known.Load()
	old.sampledOn = old.sampledOn.Add(-sampleAge)
	w.words.known.Store(&old)
	w.refresh()
	require.Len(t, w.words.known.Load().holders[indexedNumber("other")], 120)

	// Searches go on while the sample is renewed.
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { w.Words().Maintain(ctx) })
	for range 4 {
		wg.Go(func() {
			for range 10 {
				_, status, err := w.QueryWords(t.Context(), domain.WordQuery{Question: "other", Embedding: []float32{1, 0, 0}, Limit: 5})
				assert.NoError(t, err)
				assert.Equal(t, domain.WordSearchOK, status)
				assert.NoError(t, w.Words().Refresh(t.Context()))
			}
		})
	}
	time.AfterFunc(100*time.Millisecond, cancel)
	wg.Wait()
}

type inletQuestion struct{}

func (inletQuestion) Embed(context.Context, string) ([]float32, error) {
	return []float32{1, 1, 1}, nil
}

// TestAChunkThatBothSearchesFindIsOneHit cuts, stores and queries as the server does. The words choose one of the
// chunks whose vectors are equally near. It has to come first and only once under each route.
func TestAChunkThatBothSearchesFindIsOneHit(t *testing.T) {
	parallelDatabaseTest(t)
	c, v, words := wordsDatabase(t)
	v.RouteCompletion()
	ctx := t.Context()
	for _, text := range []string{
		"The pump stands in the cellar. Its parts hang on the wall. The list of them is in the office.",
		"The first valve is at the outlet. The second one follows it. The valve KX-200 is at the inlet. A lamp shows its state.",
	} {
		storeCut(ctx, t, c, text, 12)
	}
	require.NoError(t, words.Refresh(ctx))
	visibility := Visibility{Pool: c.Pool}
	ret := retriever.NewRetriever(v, inletQuestion{}, 0.99, 5, retriever.WithWordSearch(v))
	for _, policy := range []string{config.RoutingPolicyLegacy, config.RoutingPolicyEvidence} {
		for _, mode := range []string{"auto", "global"} {
			qc := &pipeline.QueryContext{OriginalQuery: "KX-200", RequestedMode: mode, MaxChunks: 5, EvidenceVisibility: visibility}
			_, err := pipeline.RunRetrievalPipeline(ctx, qc, []pipeline.QueryStage{
				pipeline.NewRoutingStageWithConfig(ret, visibility, Previews{Pool: c.Pool}, pipeline.RoutingConfigFromConfig(&config.Config{RoutingPolicy: policy})),
				pipeline.NewRetrievalStageWithVisibility(ret, visibility),
			})
			require.NoError(t, err)
			require.Equal(t, "GLOBAL", qc.RetrievalMode, policy, mode)
			require.Len(t, qc.RetrievedChunks, 5)
			seen := map[string]bool{}
			for _, hit := range qc.RetrievedChunks {
				require.False(t, seen[hit.Chunk.Text], "%s %s: %q is there twice", policy, mode, hit.Chunk.Text)
				seen[hit.Chunk.Text] = true
			}
			require.Contains(t, qc.RetrievedChunks[0].Chunk.Text, "KX-200", "%s %s", policy, mode)
			require.Equal(t, []string{domain.MatchedByVector, domain.MatchedByWords}, qc.RetrievedChunks[0].MatchedBy, "%s %s", policy, mode)
		}
	}
}
