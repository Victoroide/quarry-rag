package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWordVector(t *testing.T) {
	assert.Equal(t, "{}/1000000000", wordVector(""))
	assert.Equal(t, "{}/1000000000", wordVector("如何重置我的密码"))
	// One word in a text of one word: 2.2 / (1 + 1.2*(0.25 + 0.75/250)) = 2.2 / 1.3036.
	assert.Equal(t, fmt.Sprintf("{%d:1.6876342}/1000000000", wordNumber("valve")), wordVector("Valve"))
	twice := wordVector("valve, VALVE")
	assert.Equal(t, fmt.Sprintf("{%d:1.9070735}/1000000000", wordNumber("valve")), twice, "a second time counts less than the first")
	assert.Equal(t, wordVector("parrot parrot"), wordVector("parrot premiership"), "two words with the same number count as one")

	// The numbers are in ascending order, as pgvector needs them, and a text in a
	// longer chunk weighs less.
	var text strings.Builder
	for i := range 40 {
		fmt.Fprintf(&text, "word%d ", i)
	}
	previous := 0
	for part := range strings.SplitSeq(strings.Trim(strings.TrimSuffix(wordVector(text.String()), "/1000000000"), "{}"), ",") {
		var number int
		var weight float64
		_, err := fmt.Sscanf(part, "%d:%g", &number, &weight)
		require.NoError(t, err)
		require.Greater(t, number, previous)
		require.Less(t, weight, 1.6876342)
		previous = number
	}

	for i := range 2 * maxWordNumbers {
		fmt.Fprintf(&text, "more%d ", i)
	}
	assert.Equal(t, maxWordNumbers, strings.Count(wordVector(text.String()), ":"), "pgvector refuses a row with more")
}

// TestWordRulesNameTheirWords fails when a change gives stored texts other words. Then
// raise wordRules, so that the earlier words count as missing, and replace the sum.
func TestWordRulesNameTheirWords(t *testing.T) {
	sum := sha256.New()
	for _, text := range []string{
		"The valve KX-200/b_7 costs 1,234.5 EUR, v1.27.5 don't", "Año ANO Übergröße m² ½ T\u0308 cafe\u0301",
		"비밀번호를 재설정하는 방법 हिन्दी ٣.٤", "如何 E1234 データベースKX200の ﾃﾞｰﾀ รหัส PIN ๑๒.๓", strings.Repeat("long text ", 400),
	} {
		sum.Write([]byte(wordVector(text) + "\n"))
	}
	// Every character between two letters: another list of scripts or a later version of
	// Unicode changes words too.
	var text strings.Builder
	for r := rune(0); r <= unicode.MaxRune; r++ {
		text.WriteString("a" + string(r) + "b ")
	}
	words, _ := textutil.Words(text.String())
	for _, word := range words {
		sum.Write([]byte(strconv.FormatUint(wordNumber(word), 10) + "\n"))
	}
	require.Equal(t, 1, wordRules)
	require.Equal(t, "a4948b359030d9f6b5f314174caa9d5a5291e9fd140a4195125da7227e0bbb7c", hex.EncodeToString(sum.Sum(nil)))
}

// wordsDatabase returns a store that keeps words and routes completions to it, and the table of its words.
func wordsDatabase(t *testing.T, opts ...Option) (*Client, *VectorStore, *ChunkWords) {
	t.Helper()
	c, _ := vectorDatabase(t, opts...)
	v, err := NewVectorStore(t.Context(), c, 3, WithChunkWords())
	require.NoError(t, err)
	return c, v, v.words
}

// requireOwnWords checks that every stored word row belongs to the present text of its
// chunk, and returns how many chunks there are and how many have no words.
func requireOwnWords(t *testing.T, w *ChunkWords) (chunks, missing int) {
	t.Helper()
	rows, err := w.client.Pool.Query(t.Context(), w.statement(`SELECT v.chunk_id,v.document_id::text,v.text,w.document_id::text,w.rules,w.words::text
		FROM {vectors} v LEFT JOIN {words} w ON w.chunk_id=v.chunk_id`))
	require.NoError(t, err)
	var id, document, text string
	var owner, words *string
	var rules *int
	_, err = pgx.ForEachRow(rows, []any{&id, &document, &text, &owner, &rules, &words}, func() error {
		chunks++
		if words == nil {
			missing++
			return nil
		}
		assert.Equal(t, document, *owner, id)
		assert.Equal(t, wordRules, *rules, id)
		assert.Equal(t, wordVector(text), *words, "chunk %s holds the words of another text than %.60q", id, text)
		return nil
	})
	require.NoError(t, err)
	var kept int
	require.NoError(t, w.client.Pool.QueryRow(t.Context(), w.statement(`SELECT count(*) FROM {words}`)).Scan(&kept))
	require.Equal(t, chunks-missing, kept, "words without a chunk")
	state, err := w.State(t.Context())
	require.NoError(t, err)
	require.Equal(t, WordState{Exists: true, Chunks: int64(chunks), Missing: int64(missing), Bytes: state.Bytes}, state)
	require.Positive(t, state.Bytes)
	return chunks, missing
}

func wordChunk(id, document, text string) domain.Chunk {
	return domain.Chunk{ID: domain.ChunkID(id), DocumentID: domain.DocumentID(document), Text: text, TokenCount: 1, Embedding: []float32{1, 0, 0}}
}

func wordDocument(t *testing.T, c *Client) string {
	t.Helper()
	id := uuid.NewString()
	grantExec(t, c, `INSERT INTO documents(id,content,status) VALUES($1,'text','completed')`, id)
	return id
}

func TestWordsFollowTheChunksOfADocument(t *testing.T) {
	parallelDatabaseTest(t)
	c, _, words := wordsDatabase(t)
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 40)
	other := storeCut(ctx, t, c, "The other document names valve KX-200.", 40)
	first, missing := requireOwnWords(t, words)
	require.Zero(t, missing)
	require.Equal(t, 2, first)

	exchanged, err := c.ExchangeChunks(ctx, loadStored(ctx, t, c, id), "", recutChunks(ctx, id, recutText, 12))
	require.NoError(t, err)
	require.True(t, exchanged)
	smaller, missing := requireOwnWords(t, words)
	require.Zero(t, missing, "a new cut brings its words")
	require.Greater(t, smaller, first)

	// The same ID with another text is a deletion and an upload.
	require.NoError(t, c.DeleteDocument(ctx, id))
	left, missing := requireOwnWords(t, words)
	require.Equal(t, 1, left)
	require.Zero(t, missing)
	req := jobsRequest("Another text under the same ID.")
	req.Document.ID, req.CallerSupplied, req.DocType = id, true, "manual"
	_, err = c.AcceptDocument(ctx, req)
	require.NoError(t, err)
	completeNext(t, c)
	left, missing = requireOwnWords(t, words)
	require.Equal(t, 2, left)
	require.Zero(t, missing)

	grantExec(t, c, `DELETE FROM documents WHERE id=ANY($1::uuid[])`, []string{string(id), string(other)})
	left, _ = requireOwnWords(t, words)
	require.Zero(t, left)
}

func completeNext(t *testing.T, c *Client) {
	t.Helper()
	job, err := c.ClaimJob(t.Context(), "words-test", time.Minute, 5)
	require.NoError(t, err)
	require.NotNil(t, job)
	done, err := c.CompleteJob(t.Context(), *job, recutChunks(t.Context(), job.Document.ID, job.Document.Content, 40), domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
}

func TestEachGenerationKeepsItsOwnWords(t *testing.T) {
	parallelDatabaseTest(t)
	c, served, words := wordsDatabase(t)
	ctx, document := t.Context(), wordDocument(t, c)
	require.NoError(t, served.Upsert(ctx, "", []domain.Chunk{wordChunk("a", document, "served text")}))
	staged, err := CreateGenerationVectorStore(ctx, c, 3, "g2", WithChunkWords())
	require.NoError(t, err)
	require.Equal(t, "chunk_words_g2", staged.words.Table())
	require.NoError(t, staged.Upsert(ctx, "", []domain.Chunk{
		wordChunk("a", document, "served text"), wordChunk("b", document, "如何"), wordChunk("c", document, "stale key"),
	}))
	chunks, missing := requireOwnWords(t, staged.words)
	require.Equal(t, 3, chunks)
	require.Zero(t, missing, "a text without a word has an empty row")

	require.NoError(t, staged.Upsert(ctx, "", []domain.Chunk{wordChunk("a", document, "a new text")}), "a catch-up replaces the words")
	require.NoError(t, staged.DeleteIDs(ctx, []string{"c"}))
	chunks, missing = requireOwnWords(t, staged.words)
	require.Equal(t, 2, chunks)
	require.Zero(t, missing)
	chunks, missing = requireOwnWords(t, words)
	require.Equal(t, 1, chunks)
	require.Zero(t, missing)

	opened, err := OpenGenerationVectorStore(ctx, c, 3, "g2", WithChunkWords())
	require.NoError(t, err)
	require.NoError(t, opened.DeleteAllVectorsInNamespace(ctx, ""))
	chunks, _ = requireOwnWords(t, staged.words)
	require.Zero(t, chunks)
	found, err := served.Query(ctx, "", []float32{1, 0, 0}, 1, "")
	require.NoError(t, err)
	require.Len(t, found, 1)
}

// TestAWriterWithoutWordsLeavesNoWrongOnes writes like an earlier release or a server that
// stores no words, with a login that has no rights on their table.
func TestAWriterWithoutWordsLeavesNoWrongOnes(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := pgtest.StartVector(t)
	c, err := NewClient(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close(context.Background())) })
	require.NoError(t, c.RunMigrations(t.Context()))
	v, err := NewVectorStore(t.Context(), c, 3, WithChunkWords())
	require.NoError(t, err)
	ctx, words := t.Context(), v.words
	document, second := wordDocument(t, c), wordDocument(t, c)
	require.NoError(t, v.Upsert(ctx, "", []domain.Chunk{
		wordChunk("changed", document, "old text"), wordChunk("deleted", document, "old text"), wordChunk("moved", document, "old text"), wordChunk("same", document, "old text"),
	}))

	roles := newGrantRoles(t, dsn, "writer")
	grantExec(t, c, roles.sql(`CREATE ROLE {writer}; GRANT USAGE ON SCHEMA public TO {writer};
		GRANT SELECT,INSERT,UPDATE,DELETE ON chunk_vectors TO {writer}; GRANT SELECT,REFERENCES ON documents TO {writer}`))
	writer, err := OpenGenerationVectorStore(ctx, grantRoleClient(t, dsn, roles.sql(`SET ROLE {writer}`)), 3, LegacyGeneration)
	require.NoError(t, err)
	_, err = writer.client.Pool.Exec(ctx, `DELETE FROM chunk_words`)
	require.ErrorContains(t, err, "permission denied")
	require.NoError(t, writer.Upsert(ctx, "", []domain.Chunk{
		wordChunk("added", document, "new text"), wordChunk("changed", document, "new text"), wordChunk("moved", second, "old text"), wordChunk("same", document, "old text"),
	}))
	require.NoError(t, writer.DeleteIDs(ctx, []string{"deleted"}))

	chunks, missing := requireOwnWords(t, words)
	require.Equal(t, 4, chunks)
	require.Equal(t, 3, missing, "added, changed and moved")
	added, last, err := words.AddMissing(ctx, "", 2)
	require.NoError(t, err)
	require.Equal(t, 2, added)
	require.Equal(t, "changed", last)
	added, last, err = words.AddMissing(ctx, last, 2)
	require.NoError(t, err)
	require.Equal(t, 1, added)
	require.Equal(t, "moved", last)
	added, last, err = words.AddMissing(ctx, last, 2)
	require.NoError(t, err)
	require.Zero(t, added)
	require.Equal(t, "moved", last)
	_, missing = requireOwnWords(t, words)
	require.Zero(t, missing)

	// Words of other rules count as missing and are replaced.
	grantExec(t, c, `UPDATE chunk_words SET rules=$1,words='{1:1}/1000000000' WHERE chunk_id='same'`, wordRules+1)
	state, err := words.State(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, state.Missing)
	added, _, err = words.AddMissing(ctx, "", 10)
	require.NoError(t, err)
	require.Equal(t, 1, added)
	_, missing = requireOwnWords(t, words)
	require.Zero(t, missing)
}

func TestAStoreWithoutWordsNeverNamesThem(t *testing.T) {
	parallelDatabaseTest(t)
	recorder := &wordStatements{}
	c, v := vectorDatabase(t, WithQueryTracer(recorder))
	ctx := t.Context()
	id := storeCut(ctx, t, c, recutText, 40)
	exchanged, err := c.ExchangeChunks(ctx, loadStored(ctx, t, c, id), "", recutChunks(ctx, id, recutText, 12))
	require.NoError(t, err)
	require.True(t, exchanged)
	require.NoError(t, v.Upsert(ctx, "", []domain.Chunk{wordChunk("a", string(id), "text")}))
	_, err = OpenGenerationVectorStore(ctx, c, 3, LegacyGeneration)
	require.NoError(t, err)
	require.NoError(t, c.DeleteDocument(ctx, id))
	require.Empty(t, recorder.found())
	require.NotZero(t, recorder.seen)
	words, err := c.ChunkWords(LegacyGeneration)
	require.NoError(t, err)
	state, err := words.State(ctx)
	require.NoError(t, err)
	require.Equal(t, WordState{}, state)
	require.NotEmpty(t, recorder.found(), "the recorder sees statements about words")
}

// wordStatements keeps the statements that name the table of words, also in an argument.
type wordStatements struct {
	mu    sync.Mutex
	seen  int
	named []string
	args  []any
}

func (r *wordStatements) add(sql string, args []any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen++
	if strings.Contains(fmt.Sprint(sql, args), "chunk_words") {
		r.named, r.args = append(r.named, sql), args
	}
}

// last returns the last statement that names the table, with its arguments.
func (r *wordStatements) last() (sql string, args []any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.named[len(r.named)-1], r.args
}

func (r *wordStatements) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.named, r.args = nil, nil
}

func (r *wordStatements) found() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.named
}

func (r *wordStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.add(data.SQL, data.Args)
	return ctx
}
func (*wordStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (r *wordStatements) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	for _, query := range data.Batch.QueuedQueries {
		r.add(query.SQL, query.Arguments)
	}
	return ctx
}
func (*wordStatements) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*wordStatements) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

func TestMissingWordsAreAddedBesideOtherWriters(t *testing.T) {
	parallelDatabaseTest(t)
	pause := &batchPause{}
	c, v := vectorDatabase(t, WithQueryTracer(pause))
	ctx, document := t.Context(), wordDocument(t, c)
	require.NoError(t, v.Upsert(ctx, "", []domain.Chunk{wordChunk("a", document, "first text"), wordChunk("b", document, "first text")}))
	words := chunkWords(c, v.table)
	require.NoError(t, words.Create(ctx))

	// A chunk that another transaction is changing is left out, without a wait.
	tx, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = tx.Exec(ctx, `UPDATE chunk_vectors SET text='second text' WHERE chunk_id='a'`)
	require.NoError(t, err)
	added, last, err := words.AddMissing(ctx, "", 10)
	require.NoError(t, err)
	require.Equal(t, 1, added)
	require.Equal(t, "b", last)
	require.NoError(t, tx.Commit(ctx))

	// While the words are stored, no other transaction can change the text they come from.
	release := pause.arm(t)
	done := make(chan error, 1)
	go func() {
		_, _, addErr := words.AddMissing(ctx, "", 10)
		done <- addErr
	}()
	<-pause.reached
	other, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = other.Rollback(context.WithoutCancel(ctx)) }()
	_, err = other.Exec(ctx, `SET LOCAL lock_timeout='200ms'`)
	require.NoError(t, err)
	_, err = other.Exec(ctx, `UPDATE chunk_vectors SET text='third text' WHERE chunk_id='a'`)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, sqlStateLockNotAvailable, pgErr.Code)
	require.NoError(t, other.Rollback(ctx))
	release()
	require.NoError(t, <-done)
	_, missing := requireOwnWords(t, words)
	require.Zero(t, missing)

	// Two runs at once store each row once.
	grantExec(t, c, `DELETE FROM chunk_words`)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_, _, addErr := words.AddMissing(ctx, "", 10)
			assert.NoError(t, addErr)
		})
	}
	wg.Wait()
	_, missing = requireOwnWords(t, words)
	require.Zero(t, missing)
}

// TestABatchReadsNoWordsOfOtherChunks starts behind most of the chunks. PostgreSQL would like to
// compare both tables from their start, so that each batch takes longer than the one before.
func TestABatchReadsNoWordsOfOtherChunks(t *testing.T) {
	parallelDatabaseTest(t)
	recorder := &wordStatements{}
	c, _, words := wordsDatabase(t, WithQueryTracer(recorder))
	document := wordDocument(t, c)
	prepare(t, c, `INSERT INTO chunk_vectors(chunk_id,document_id,chunk_index,doc_type,text,token_count,embedding)
		SELECT lpad(i::text,5,'0'),'`+document+`',i,'text','chunk '||i,1,'[1,0,0]' FROM generate_series(1,3000) i`,
		`INSERT INTO chunk_words(chunk_id,document_id,rules,words) SELECT chunk_id,document_id,1,'{1:1}/1000000000' FROM chunk_vectors WHERE chunk_id<'02990'`,
		`ANALYZE chunk_vectors; ANALYZE chunk_words`)
	recorder.reset()
	added, last, err := words.AddMissing(t.Context(), "02900", 5)
	require.NoError(t, err)
	require.Equal(t, 5, added)
	require.Equal(t, "02994", last)
	indexes, rows := wordRowsRead(t, c, beginAddMissingSQL, recorder.found()[0], []any{"02900", wordRules, 5})
	require.Equal(t, []string{"chunk_words_pkey"}, indexes)
	require.LessOrEqual(t, rows, 100.0)
	state, err := words.State(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 6, state.Missing)
}

// wordRowsRead runs a statement again. It returns the indexes through which the statement
// reads the table of words, and how many of its rows it reads.
func wordRowsRead(t *testing.T, c *Client, begin, sql string, args []any) (indexes []string, rows float64) {
	t.Helper()
	return tableRowsRead(t, c, "chunk_words", begin, sql, args)
}

// tableRowsRead is wordRowsRead for any table.
func tableRowsRead(t *testing.T, c *Client, table, begin, sql string, args []any) (indexes []string, rows float64) {
	t.Helper()
	tx, err := c.Pool.BeginTx(t.Context(), pgx.TxOptions{BeginQuery: begin})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	var plan []map[string]any
	require.NoError(t, tx.QueryRow(t.Context(), `EXPLAIN (ANALYZE, FORMAT JSON) `+sql, args...).Scan(&plan))
	number := func(node map[string]any, key string) float64 { value, _ := node[key].(float64); return value }
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		if name, _ := node["Index Name"].(string); strings.Contains(name, table) {
			indexes = append(indexes, name)
		}
		if node["Relation Name"] == table {
			rows += number(node, "Actual Loops") * (number(node, "Actual Rows") + number(node, "Rows Removed by Filter") + number(node, "Rows Removed by Index Recheck"))
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			walk(child.(map[string]any))
		}
	}
	walk(plan[0]["Plan"].(map[string]any))
	return indexes, rows
}

// TestAnEarlierViewLeavesNoWordsOfAnOldText changes a text in a transaction that began before
// the words of that text were stored, as with another default for the isolation level.
func TestAnEarlierViewLeavesNoWordsOfAnOldText(t *testing.T) {
	parallelDatabaseTest(t)
	c, v := vectorDatabase(t)
	ctx, document := t.Context(), wordDocument(t, c)
	require.NoError(t, v.Upsert(ctx, "", []domain.Chunk{wordChunk("a", document, "first text"), wordChunk("b", document, "first text")}))
	words := chunkWords(c, v.table)
	require.NoError(t, words.Create(ctx))
	change := func(id string, between func()) error {
		return pgx.BeginTxFunc(ctx, c.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
			var chunks int
			require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM chunk_vectors`).Scan(&chunks))
			between()
			_, err := tx.Exec(ctx, `UPDATE chunk_vectors SET text='second text' WHERE chunk_id=$1`, id)
			return err
		})
	}
	err := change("a", func() {
		added, _, addErr := words.AddMissing(ctx, "", 10)
		require.NoError(t, addErr)
		require.Equal(t, 2, added)
	})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "40001", pgErr.Code)
	_, missing := requireOwnWords(t, words)
	require.Zero(t, missing)
	for _, id := range []string{"a", "b"} {
		require.NoError(t, change(id, func() {}))
	}
	_, missing = requireOwnWords(t, words)
	require.Equal(t, 2, missing)
}

func TestWordsOfTheLargestChunksAreStoredAndFound(t *testing.T) {
	parallelDatabaseTest(t)
	c, v, words := wordsDatabase(t)
	var text strings.Builder
	for i := 0; text.Len() < 30_000; i++ {
		fmt.Fprintf(&text, "%x ", i)
	}
	document := wordDocument(t, c)
	chunks := []domain.Chunk{wordChunk("large", document, text.String()), wordChunk("small", document, "valve KX-200")}
	for i := range 50 {
		chunks = append(chunks, wordChunk(fmt.Sprintf("other%d", i), document, "pump"))
	}
	require.NoError(t, v.Upsert(t.Context(), "", chunks))
	_, missing := requireOwnWords(t, words)
	require.Zero(t, missing, "more words than fit in a page")

	tx, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), `SET LOCAL enable_seqscan=off`)
	require.NoError(t, err)
	find := `SELECT chunk_id FROM chunk_words WHERE ` + wordNumbersSQL + ` && $1::int4[]`
	for word, want := range map[string]string{"kx": "small", "fff": "large"} {
		var id string
		require.NoError(t, tx.QueryRow(t.Context(), find, []uint64{wordNumber(word)}).Scan(&id), word)
		require.Equal(t, want, id)
	}
	rows, err := tx.Query(t.Context(), `EXPLAIN `+strings.Replace(find, "$1", "'{7}'", 1))
	require.NoError(t, err)
	plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Contains(t, strings.Join(plan, "\n"), "idx_chunk_words_numbers")
}

// vectorCatalog describes what Create adds to the vector table.
func vectorCatalog(t *testing.T, c *Client) (catalog string) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT concat_ws(E'\n',
		(SELECT string_agg(tgname||' '||tgenabled::text,',' ORDER BY tgname) FROM pg_trigger WHERE tgrelid='chunk_vectors'::regclass AND NOT tgisinternal),
		(SELECT count(*) FROM pg_trigger WHERE tgrelid='chunk_vectors'::regclass),
		(SELECT string_agg(conname||' '||pg_get_constraintdef(oid),',' ORDER BY conname) FROM pg_constraint WHERE conrelid='chunk_vectors'::regclass),
		(SELECT string_agg(indexrelid::regclass::text,',' ORDER BY indexrelid) FROM pg_index WHERE indrelid='chunk_vectors'::regclass),
		(SELECT string_agg(proname,',') FROM pg_proc WHERE proname LIKE 'chunk_words%'))`).Scan(&catalog))
	return catalog
}

// TestALoginThatStoresWordsNeedsRights has the rights on the vectors that the guides name.
func TestALoginThatStoresWordsNeedsRights(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := pgtest.StartVector(t)
	c := migrationTestClient(t, dsn)
	require.NoError(t, c.RunMigrations(t.Context()))
	_, err := NewVectorStore(t.Context(), c, 3)
	require.NoError(t, err)
	roles := newGrantRoles(t, dsn, "uploads")
	grantExec(t, c, roles.sql(`CREATE ROLE {uploads}; GRANT USAGE ON SCHEMA public TO {uploads};
		GRANT SELECT,INSERT,UPDATE,DELETE ON chunk_vectors TO {uploads}; GRANT SELECT,REFERENCES ON documents TO {uploads}`))
	uploads := grantRoleClient(t, dsn, roles.sql(`SET ROLE {uploads}`))
	words := chunkWords(uploads, "chunk_vectors")
	require.ErrorContains(t, words.Create(t.Context()), "make words does it with the login that owns the vector table")

	require.NoError(t, chunkWords(c, "chunk_vectors").Create(t.Context()))
	require.NoError(t, words.Create(t.Context()), "the table is there, so nothing has to be made")
	err = words.CheckWriter(t.Context())
	require.ErrorContains(t, err, `GRANT SELECT, INSERT, UPDATE ON "chunk_words" TO `)
	_, grant, found := strings.Cut(err.Error(), "allows it with ")
	require.True(t, found)
	grantExec(t, c, grant)
	require.NoError(t, words.CheckWriter(t.Context()))

	store, err := OpenGenerationVectorStore(t.Context(), uploads, 3, LegacyGeneration, WithChunkWords())
	require.NoError(t, err)
	document := wordDocument(t, c)
	for _, text := range []string{"first text", "second text"} {
		require.NoError(t, store.Upsert(t.Context(), "", []domain.Chunk{wordChunk("a", document, text)}))
		chunks, missing := requireOwnWords(t, words)
		require.Equal(t, 1, chunks)
		require.Zero(t, missing)
	}
	require.NoError(t, store.DeleteIDs(t.Context(), []string{"a"}))
	chunks, _ := requireOwnWords(t, words)
	require.Zero(t, chunks)
}

func TestTheTableOfWordsIsMadeOnceAndRemovedWithoutATrace(t *testing.T) {
	parallelDatabaseTest(t)
	c, v := vectorDatabase(t)
	ctx, before := t.Context(), vectorCatalog(t, c)
	_, err := OpenGenerationVectorStore(ctx, c, 3, LegacyGeneration, WithChunkWords())
	require.ErrorContains(t, err, `table of words "chunk_words": it does not exist`)
	words := chunkWords(c, v.table)
	require.NoError(t, words.Drop(ctx), "there is nothing to remove")

	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() { assert.NoError(t, words.Create(ctx)) })
	}
	wg.Wait()
	require.NotEqual(t, before, vectorCatalog(t, c))
	require.NoError(t, v.Upsert(ctx, "", []domain.Chunk{wordChunk("a", wordDocument(t, c), "text")}))
	require.NoError(t, words.Create(ctx), "it keeps the words that are there")
	var storage string
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT concat_ws(' ',array_to_string(w.reloptions,','),a.attstorage,array_to_string(i.reloptions,','))
		FROM pg_class w,pg_attribute a,pg_class i WHERE w.oid='chunk_words'::regclass AND a.attrelid=w.oid AND a.attname='words' AND i.oid='idx_chunk_words_numbers'::regclass`).Scan(&storage))
	require.Equal(t, "toast_tuple_target=8160 m fastupdate=off", storage, "the words stay in the page of their row, and an upload finishes its own index entries")

	grantExec(t, c, `ALTER TABLE chunk_vectors DISABLE TRIGGER chunk_words_forget`)
	require.ErrorContains(t, words.Create(ctx), "not those of this release")
	_, err = OpenGenerationVectorStore(ctx, c, 3, LegacyGeneration, WithChunkWords())
	require.ErrorContains(t, err, "not those of this release")
	grantExec(t, c, `ALTER TABLE chunk_vectors ENABLE TRIGGER chunk_words_forget`)
	require.NoError(t, words.Create(ctx))
	for _, change := range []string{
		`CREATE OR REPLACE FUNCTION chunk_words_forget() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,pg_temp AS 'BEGIN RETURN NULL; END'`,
		`ALTER FUNCTION chunk_words_forget() SET search_path=public`,
	} {
		grantExec(t, c, change)
		require.ErrorContains(t, words.Create(ctx), "not those of this release", change)
		require.NoError(t, words.Drop(ctx))
		require.NoError(t, words.Create(ctx))
	}

	// Somebody drops the table alone. The trigger is still there and says how to go on.
	grantExec(t, c, `DROP TABLE chunk_words`)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, v.Upsert(ctx, "", []domain.Chunk{wordChunk("a", wordDocument(t, c), "changed")}), &pgErr)
	require.Contains(t, pgErr.Message, "is gone")
	require.Contains(t, pgErr.Hint, "-drop -apply")
	require.ErrorContains(t, words.Create(ctx), "-drop -apply")
	require.NoError(t, words.Drop(ctx))
	require.NoError(t, words.Create(ctx))

	// A search or an upload in progress keeps the table for a moment, and nothing half done stays.
	reader, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = reader.Rollback(context.WithoutCancel(ctx)) }()
	_, err = reader.Exec(ctx, `SELECT count(*) FROM chunk_vectors`)
	require.NoError(t, err)
	require.ErrorContains(t, words.Drop(ctx), "was in use for longer than 3s, nothing was changed")
	require.NoError(t, reader.Rollback(ctx))
	require.NoError(t, words.Create(ctx))

	require.NoError(t, words.Drop(ctx))
	require.Equal(t, before, vectorCatalog(t, c))
	state, err := words.State(ctx)
	require.NoError(t, err)
	require.Equal(t, WordState{Chunks: 1, Missing: 1}, state)

	none, err := c.ChunkWords("g9")
	require.NoError(t, err)
	require.ErrorContains(t, none.Create(ctx), `vector table "chunk_vectors_g9" does not exist`)
	require.NoError(t, none.Drop(ctx))
	_, err = c.ChunkWords("no name")
	require.Error(t, err)
}

func TestRemovingWordsLeavesThoseOfAnotherSchema(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := pgtest.StartVector(t)
	other := migrationTestClient(t, dsn)
	require.NoError(t, other.RunMigrations(t.Context()))
	_, err := NewVectorStore(t.Context(), other, 3, WithChunkWords())
	require.NoError(t, err)
	before := vectorCatalog(t, other)

	grantExec(t, other, `CREATE SCHEMA corpus`)
	c, err := NewClientWithSchema(t.Context(), dsn, "corpus")
	require.NoError(t, err)
	t.Cleanup(c.Pool.Close)
	require.NoError(t, c.RunMigrations(t.Context()))
	v, err := NewVectorStore(t.Context(), c, 3)
	require.NoError(t, err)
	require.NoError(t, chunkWords(c, v.table).Drop(t.Context()), "this store has no words")
	require.Equal(t, before, vectorCatalog(t, other))
	var kept bool
	require.NoError(t, other.Pool.QueryRow(t.Context(), `SELECT to_regclass('public.chunk_words') IS NOT NULL`).Scan(&kept))
	require.True(t, kept)
}

func TestWordsFollowTheirSchemaToAnotherName(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := pgtest.StartVector(t)
	admin := migrationTestClient(t, dsn)
	grantExec(t, admin, `CREATE EXTENSION IF NOT EXISTS vector; CREATE SCHEMA corpus`)
	open := func(schema string) *Client {
		c, err := NewClientWithSchema(t.Context(), dsn, schema)
		require.NoError(t, err)
		t.Cleanup(c.Pool.Close)
		return c
	}
	c := open("corpus")
	require.NoError(t, c.RunMigrations(t.Context()))
	v, err := NewVectorStore(t.Context(), c, 3, WithChunkWords())
	require.NoError(t, err)
	document := wordDocument(t, c)
	require.NoError(t, v.Upsert(t.Context(), "", []domain.Chunk{wordChunk("a", document, "first text"), wordChunk("b", document, "first text")}))
	c.Pool.Close()
	grantExec(t, admin, `ALTER SCHEMA corpus RENAME TO renamed`)

	c = open("renamed")
	plain, err := OpenGenerationVectorStore(t.Context(), c, 3, LegacyGeneration)
	require.NoError(t, err)
	require.NoError(t, plain.Upsert(t.Context(), "", []domain.Chunk{wordChunk("a", document, "second text")}))
	words := chunkWords(c, plain.table)
	_, missing := requireOwnWords(t, words)
	require.Equal(t, 1, missing)
	require.NoError(t, words.Create(t.Context()))
	added, _, err := words.AddMissing(t.Context(), "", 10)
	require.NoError(t, err)
	require.Equal(t, 1, added)
	_, missing = requireOwnWords(t, words)
	require.Zero(t, missing)
}

// TestTheTriggerOfWordsActsForItsOwnTableOnly tries to use the function of the trigger, which runs
// with the rights of its owner, from tables of another login with the same names.
func TestTheTriggerOfWordsActsForItsOwnTableOnly(t *testing.T) {
	parallelDatabaseTest(t)
	dsn := pgtest.StartVector(t)
	c := migrationTestClient(t, dsn)
	require.NoError(t, c.RunMigrations(t.Context()))
	roles := newGrantRoles(t, dsn, "stranger")
	grantExec(t, c, roles.sql(`CREATE ROLE {stranger}; CREATE SCHEMA {stranger} AUTHORIZATION {stranger}; GRANT USAGE ON SCHEMA public TO {stranger};
		ALTER DEFAULT PRIVILEGES GRANT EXECUTE ON FUNCTIONS TO {stranger}`))
	v, err := NewVectorStore(t.Context(), c, 3, WithChunkWords())
	require.NoError(t, err)
	require.NoError(t, v.Upsert(t.Context(), "", []domain.Chunk{wordChunk("a", wordDocument(t, c), "text")}))
	var allowed bool
	require.NoError(t, c.Pool.QueryRow(t.Context(), roles.sql(`SELECT has_function_privilege('{stranger}','chunk_words_forget()','EXECUTE')`)).Scan(&allowed))
	require.False(t, allowed, "default privileges do not reach the function")

	stranger := grantRoleClient(t, dsn, roles.sql(`SET ROLE {stranger}`))
	grantExec(t, stranger, roles.sql(`CREATE TABLE {stranger}.chunk_vectors(chunk_id TEXT PRIMARY KEY,document_id UUID,text TEXT);
		CREATE TABLE {stranger}.chunk_words(chunk_id TEXT REFERENCES {stranger}.chunk_vectors(chunk_id));
		CREATE FUNCTION {stranger}.act() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN DELETE FROM public.chunk_vectors; RETURN OLD; END $$;
		CREATE TRIGGER act BEFORE DELETE ON {stranger}.chunk_words FOR EACH ROW EXECUTE FUNCTION {stranger}.act();
		INSERT INTO {stranger}.chunk_vectors VALUES('a',NULL,'one'); INSERT INTO {stranger}.chunk_words VALUES('a')`))
	trigger := roles.sql(`CREATE TRIGGER chunk_words_forget AFTER UPDATE ON {stranger}.chunk_vectors FOR EACH ROW EXECUTE FUNCTION public.chunk_words_forget()`)
	_, err = stranger.Pool.Exec(t.Context(), trigger)
	require.ErrorContains(t, err, "permission denied for function public.chunk_words_forget")

	// Even with the right to use it, the function touches no table of another owner.
	grantExec(t, c, roles.sql(`GRANT EXECUTE ON FUNCTION chunk_words_forget() TO {stranger}`))
	grantExec(t, stranger, trigger)
	_, err = stranger.Pool.Exec(t.Context(), roles.sql(`UPDATE {stranger}.chunk_vectors SET text='two'`))
	require.ErrorContains(t, err, "does not belong to the owner of the function")
	chunks, missing := requireOwnWords(t, v.words)
	require.Equal(t, 1, chunks)
	require.Zero(t, missing)
}
