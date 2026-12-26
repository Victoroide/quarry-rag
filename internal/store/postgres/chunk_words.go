package postgres

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/textutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// wordRules numbers the rules that turn a text into its stored words: how
// textutil.Words splits it, the number of a word and its weight. Raise it with every
// change of them. Words that were stored under another number count as missing.
const wordRules = 1

// joinLinesSQL finds the chunk of a vector by the primary key. The cast leaves out a key that no
// chunk has.
const joinLinesSQL = ` LEFT JOIN chunks c ON c.id=CASE WHEN v.chunk_id~'^[0-9a-f]{32}$' THEN v.chunk_id::uuid END`

// wordsOf returns the text whose words are stored for a chunk. With a line of its sheet, they are those of the line
// too. The number of the rules stays, because an earlier release can search such words, and counts a chunk with
// another number as one without words, which turns off its word search for the whole store.
func wordsOf(ch domain.Chunk) string {
	if ch.SheetLine == nil {
		return ch.Text
	}
	return ch.SheetLine.Text + "\n" + ch.Text
}

// wordNumbers is how many numbers there are for words, the most that pgvector
// allows. Two words can share a number, and then count as one.
const wordNumbers = 1_000_000_000

// maxWordNumbers is the most different numbers that pgvector allows in one row. A
// chunk of the largest size has about half as many words.
const maxWordNumbers = 16_000

// The weight of a word in a chunk grows with its count, but less and less, and
// falls with the length of the chunk. These are the usual constants of BM25. The
// length is compared with a fixed one instead of a mean, so that the words of a chunk
// depend on its text alone and every writer stores the same.
const (
	wordSaturation = 1.2
	lengthShare    = 0.75
	usualWords     = 250
)

// wordNumber returns the number of a word, from 1 to wordNumbers.
func wordNumber(word string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(word)) // A hash never fails.
	return h.Sum64()%wordNumbers + 1
}

// wordVector returns the weights of the words of a text as a sparsevec literal.
func wordVector(text string) string {
	words, _ := textutil.Words(text)
	counts := make(map[uint64]int, len(words))
	for _, word := range words {
		counts[wordNumber(word)]++
	}
	numbers := slices.Sorted(maps.Keys(counts))
	numbers = numbers[:min(len(numbers), maxWordNumbers)]
	length := wordSaturation * (1 - lengthShare + lengthShare*float64(len(words))/usualWords)
	b := []byte{'{'}
	for i, number := range numbers {
		if i > 0 {
			b = append(b, ',')
		}
		count := float64(counts[number])
		b = strconv.AppendUint(b, number, 10)
		b = append(b, ':')
		b = strconv.AppendFloat(b, count*(wordSaturation+1)/(count+length), 'g', -1, 32)
	}
	return string(b) + "}/" + strconv.Itoa(wordNumbers)
}

// wordNumbersSQL is the array of the word numbers in the column words. The index
// holds this expression, so a search has to use the same one.
const wordNumbersSQL = `(string_to_array(regexp_replace(ltrim(words::text,'{'),':[^,}]*|}.*','','g'),',')::int4[])`

// ChunkWords is the table with the words of all chunks of one vector table. Its
// rows follow the vectors without help of a writer: the words of a deleted chunk go
// with it, and a changed text removes its words. A writer that stores none thus
// leaves chunks without words, but never wrong ones.
type ChunkWords struct {
	client  *Client
	vectors string
	table   string
	known   atomic.Pointer[wordKnowledge]
}

// WordState tells how many chunks have their words.
type WordState struct {
	Exists bool  // The table exists.
	Chunks int64 // All chunks of the vector table.
	// Missing counts the chunks without words of the present rules.
	Missing int64
	Bytes   int64 // Size on disk with indexes.
}

// WithChunkWords stores the words of every chunk in the transaction that stores its
// vector. Without it a store writes no words and never reads or changes their table.
func WithChunkWords() VectorOption {
	return func(s *VectorStore) { s.words = chunkWords(s.client, s.table) }
}

// ChunkWords returns the words of a vector generation, whether their table exists or not.
func (c *Client) ChunkWords(generation string) (*ChunkWords, error) {
	if !ValidGenerationName(generation) {
		return nil, fmt.Errorf("postgres: invalid vector generation %q", generation)
	}
	return chunkWords(c, VectorTable(generation)), nil
}

func chunkWords(c *Client, vectors string) *ChunkWords {
	// The name must not look like that of a vector generation.
	return &ChunkWords{client: c, vectors: vectors, table: "chunk_words" + strings.TrimPrefix(vectors, VectorTable(LegacyGeneration))}
}

// Table returns the name of the table.
func (w *ChunkWords) Table() string { return w.table }

func (w *ChunkWords) forget() string { return w.table + "_forget" }

// statement fills in the quoted names of the tables, the indexes and the trigger.
func (w *ChunkWords) statement(sql string) string {
	quote := func(name string) string { return pgx.Identifier{name}.Sanitize() }
	return strings.NewReplacer("{words}", quote(w.table), "{words_name}", w.table, "{vectors}", quote(w.vectors), "{forget}", quote(w.forget()),
		"{numbers}", strconv.Itoa(wordNumbers), "{numbers_index}", quote("idx_"+w.table+"_numbers"), "{document_index}", quote("idx_"+w.table+"_document_id")).Replace(sql)
}

// forgetWordsSQL is the body of the trigger. The trigger acts for every writer, also for
// one that has no rights on the words, so its function runs with the rights of its
// owner. It therefore acts on one table only: the one that belongs to this owner and
// refers to the table that has the trigger. Names would not do, because a login can
// use the same ones in a schema of its own.
const forgetWordsSQL = `
 DECLARE
  words regclass;
 BEGIN
  SELECT w.oid INTO words FROM pg_constraint c JOIN pg_class w ON w.oid=c.conrelid
   WHERE c.contype='f' AND c.confrelid=TG_RELID AND w.relname='{words_name}' AND pg_get_userbyid(w.relowner)=current_user;
  IF words IS NULL THEN
   RAISE EXCEPTION 'the table {words_name} of % is gone or does not belong to the owner of the function {forget}', TG_RELID::regclass
    USING HINT = 'make words with -drop -apply removes what is left of it';
  END IF;
  EXECUTE format('DELETE FROM %s WHERE chunk_id=$1', words) USING OLD.chunk_id;
  IF current_setting('transaction_isolation') <> 'read committed' THEN
   -- Words that were stored after this transaction began are out of its sight. An empty
   -- row in their place makes PostgreSQL refuse the change, and the writer can try again.
   EXECUTE format('INSERT INTO %s VALUES($1,$2,0,''{}/{numbers}'') ON CONFLICT DO NOTHING', words) USING OLD.chunk_id,OLD.document_id;
   EXECUTE format('DELETE FROM %s WHERE chunk_id=$1', words) USING OLD.chunk_id;
  END IF;
  RETURN NULL;
 END `

// createWordsSQL keeps the words in the page of their row, as far as they fit, because
// a search reads them for thousands of chunks. Nobody but its owner may use the function
// of the trigger, whatever the default privileges are.
const createWordsSQL = `CREATE TABLE {words} (
  chunk_id TEXT NOT NULL REFERENCES {vectors}(chunk_id) ON DELETE CASCADE,
  document_id UUID NOT NULL,
  rules SMALLINT NOT NULL,
  words sparsevec(%d) NOT NULL,
  PRIMARY KEY (chunk_id) INCLUDE (rules)
 ) WITH (toast_tuple_target = 8160);
 ALTER TABLE {words} ALTER COLUMN words SET STORAGE MAIN;
 CREATE INDEX {numbers_index} ON {words} USING gin (%s) WITH (fastupdate = off);
 CREATE INDEX {document_index} ON {words}(document_id);
 CREATE FUNCTION {forget}() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $forget$%s$forget$;
 DO $revoke$
 DECLARE
  permission RECORD;
 BEGIN
  FOR permission IN SELECT acl.grantee FROM pg_proc p CROSS JOIN LATERAL aclexplode(coalesce(p.proacl,acldefault('f',p.proowner))) acl
   WHERE p.oid='{forget}()'::regprocedure AND acl.grantee<>p.proowner
  LOOP
   EXECUTE format('REVOKE ALL ON FUNCTION {forget}() FROM %%s CASCADE',
    CASE WHEN permission.grantee=0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(permission.grantee)) END);
  END LOOP;
 END $revoke$;
 CREATE TRIGGER {forget} AFTER UPDATE OF text,document_id ON {vectors} FOR EACH ROW
  WHEN (OLD.text IS DISTINCT FROM NEW.text OR OLD.document_id IS DISTINCT FROM NEW.document_id) EXECUTE FUNCTION {forget}()`

// Create makes the empty table, unless it exists. It waits for the uploads that are
// writing vectors and holds up later ones for that time. Searches do not wait.
func (w *ChunkWords) Create(ctx context.Context) error {
	return w.change(ctx, "15s", func(tx pgx.Tx) error {
		vectors, words, err := w.tables(ctx, tx)
		if err != nil {
			return err
		}
		if !vectors {
			return fmt.Errorf("vector table %q does not exist", w.vectors)
		}
		if words {
			return w.check(ctx, tx)
		}
		var left bool
		if leftErr := tx.QueryRow(ctx, `SELECT to_regprocedure(format('%I.%I()',current_schema(),$1::text)) IS NOT NULL`, w.forget()).Scan(&left); leftErr != nil {
			return leftErr
		}
		if left {
			return errors.New("the table was removed without its trigger; make words with -drop -apply removes the trigger too")
		}
		_, err = tx.Exec(ctx, w.statement(fmt.Sprintf(createWordsSQL, wordNumbers, wordNumbersSQL, forgetWordsSQL)))
		return err
	})
}

// Drop removes the table with all that Create made. It locks the vector table for a
// moment, so it gives up after a short wait instead of holding up the searches. Another
// schema on the search path can hold a store of its own, so only the first one counts.
func (w *ChunkWords) Drop(ctx context.Context) error {
	return w.change(ctx, "3s", func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('search_path',format('%I, pg_temp',current_schema()),true)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, w.statement(`DROP TRIGGER IF EXISTS {forget} ON {vectors}; DROP TABLE IF EXISTS {words}; DROP FUNCTION IF EXISTS {forget}()`))
		return err
	})
}

// change runs a change of the schema under the lock that all of them share.
func (w *ChunkWords) change(ctx context.Context, wait string, apply func(tx pgx.Tx) error) error {
	tx, err := w.client.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	if _, err = tx.Exec(ctx, `SET LOCAL statement_timeout = 0; SET LOCAL lock_timeout = 0`); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('lock_timeout',$1,true)`, wait); err != nil {
		return err
	}
	if err = apply(tx); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == sqlStateLockNotAvailable {
			return fmt.Errorf("postgres: the vector table %q was in use for longer than %s, nothing was changed; try again: %w", w.vectors, wait, err)
		}
		if pgErr != nil && pgErr.Code == sqlStateInsufficientPrivilege {
			return fmt.Errorf("postgres: this login may not change the table of words %q; make words does it with the login that owns the vector table: %w", w.table, err)
		}
		return fmt.Errorf("postgres: change the table of words %q: %w", w.table, err)
	}
	return tx.Commit(ctx)
}

// tables reports which of the two tables exist.
func (w *ChunkWords) tables(ctx context.Context, db queryRower) (vectors, words bool, err error) {
	const relation = `to_regclass(format('%I.%I',current_schema(),`
	err = db.QueryRow(ctx, `SELECT `+relation+`$1::text)) IS NOT NULL,`+relation+`$2::text)) IS NOT NULL`, w.vectors, w.table).Scan(&vectors, &words)
	return vectors, words, err
}

// Check refuses a store without a usable table of words.
func (w *ChunkWords) Check(ctx context.Context) error {
	_, words, err := w.tables(ctx, w.client.Pool)
	if err == nil && !words {
		err = errors.New("it does not exist; make words builds it")
	}
	if err == nil {
		err = w.check(ctx, w.client.Pool)
	}
	if err != nil {
		return fmt.Errorf("postgres: table of words %q: %w", w.table, err)
	}
	return nil
}

// CheckWriter refuses a login that cannot store words beside its vectors.
func (w *ChunkWords) CheckWriter(ctx context.Context) error {
	var login string
	var allowed bool
	err := w.client.Pool.QueryRow(ctx, `SELECT current_user,has_table_privilege(t,'SELECT') AND has_table_privilege(t,'INSERT') AND has_table_privilege(t,'UPDATE')
		FROM (SELECT to_regclass(format('%I.%I',current_schema(),$1::text))::oid AS t) words`, w.table).Scan(&login, &allowed)
	if err != nil {
		return fmt.Errorf("postgres: rights on the table of words %q: %w", w.table, err)
	}
	if !allowed {
		return fmt.Errorf("postgres: the login may not store words, so each upload would fail; the owner of the vector table allows it with GRANT SELECT, INSERT, UPDATE ON %s TO %s",
			pgx.Identifier{w.table}.Sanitize(), pgx.Identifier{login}.Sanitize())
	}
	return nil
}

// check refuses a table that does not follow its vectors or lacks an index.
func (w *ChunkWords) check(ctx context.Context, db queryRower) error {
	var complete bool
	err := db.QueryRow(ctx, `WITH t AS (SELECT to_regclass(format('%I.%I',current_schema(),$1::text)) AS vectors,to_regclass(format('%I.%I',current_schema(),$2::text)) AS words)
SELECT EXISTS (SELECT FROM pg_constraint c WHERE c.conrelid=t.words AND c.confrelid=t.vectors AND c.contype='f' AND c.confdeltype='c' AND c.convalidated)
 AND EXISTS (SELECT FROM pg_trigger g JOIN pg_proc p ON p.oid=g.tgfoid JOIN pg_class x ON x.oid=t.words
  WHERE g.tgrelid=t.vectors AND g.tgname=$3 AND g.tgenabled IN ('O','A') AND p.prosecdef AND p.proowner=x.relowner
   AND p.prosrc=$4 AND p.proconfig=ARRAY['search_path=pg_catalog, pg_temp'])
 AND 2=(SELECT count(*) FROM pg_index i JOIN pg_class x ON x.oid=i.indexrelid WHERE i.indrelid=t.words AND i.indisvalid AND x.relname IN ('idx_'||$2::text||'_numbers','idx_'||$2::text||'_document_id'))
 AND 4=(SELECT count(*) FROM pg_attribute a WHERE a.attrelid=t.words AND NOT a.attisdropped AND a.attname IN ('chunk_id','document_id','rules','words'))
FROM t`, w.vectors, w.table, w.forget(), w.statement(forgetWordsSQL)).Scan(&complete)
	if err != nil {
		return fmt.Errorf("inspect the table: %w", err)
	}
	if !complete {
		return errors.New("its columns, indexes, trigger or owner are not those of this release; make words can drop it and build it again")
	}
	return nil
}

// State counts the chunks and those without words.
func (w *ChunkWords) State(ctx context.Context) (state WordState, err error) {
	vectors, words, err := w.tables(ctx, w.client.Pool)
	if err != nil {
		return state, fmt.Errorf("postgres: look for the table of words: %w", err)
	}
	state.Exists = words
	switch {
	case !vectors:
		return state, nil
	case !words:
		err = w.client.Pool.QueryRow(ctx, w.statement(`SELECT count(*) FROM {vectors}`)).Scan(&state.Chunks)
		state.Missing = state.Chunks
	default:
		err = w.client.Pool.QueryRow(ctx, w.statement(`SELECT count(*),count(*) FILTER (WHERE w.chunk_id IS NULL),pg_total_relation_size($2::text::regclass)
			FROM {vectors} v LEFT JOIN {words} w ON w.chunk_id=v.chunk_id AND w.rules=$1`), wordRules, pgx.Identifier{w.table}.Sanitize()).Scan(&state.Chunks, &state.Missing, &state.Bytes)
	}
	if err != nil {
		return state, fmt.Errorf("postgres: count the chunks without words: %w", err)
	}
	return state, nil
}

// beginAddMissingSQL keeps a batch on the indexes, also while PostgreSQL takes the table of
// words for small.
const beginAddMissingSQL = `begin; SET LOCAL enable_seqscan = off`

// AddMissing stores the words of up to limit chunks that have none, in the order of the
// chunk IDs after the given one, and returns the last ID. Without any it adds nothing.
//
// Until it commits, the locks keep the text of these chunks as it was read. A chunk
// that another transaction is changing is left out instead of waited for, so
// that no two transactions can wait for each other.
func (w *ChunkWords) AddMissing(ctx context.Context, after string, limit int) (added int, last string, err error) {
	tx, err := w.client.Pool.BeginTx(ctx, pgx.TxOptions{BeginQuery: beginAddMissingSQL})
	if err != nil {
		return 0, after, err
	}
	defer rollbackFencedWriterTx(ctx, tx)
	rights, err := w.client.Pool.tableRowRights(ctx, tx)
	if err != nil {
		return 0, after, err
	}
	line, join := `NULL::text,NULL::integer`, ""
	if rights.lines {
		line, join = `c.sheet_line,c.sheet_line_chunk`, joinLinesSQL
	}
	// OFFSET 0 makes PostgreSQL look up each chunk in the index. As a join it would read
	// all words stored so far for every batch.
	rows, err := tx.Query(ctx, w.statement(`SELECT v.chunk_id,v.document_id::text,v.text,`+line+` FROM {vectors} v`+join+`
		WHERE v.chunk_id>$1 AND NOT EXISTS (SELECT FROM {words} w WHERE w.chunk_id=v.chunk_id AND w.rules=$2 OFFSET 0)
		ORDER BY v.chunk_id LIMIT $3 FOR SHARE OF v SKIP LOCKED`), after, wordRules, limit)
	if err != nil {
		return 0, after, fmt.Errorf("postgres: read chunks without words: %w", err)
	}
	chunks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ch domain.Chunk, scanErr error) {
		var text *string
		var head *int
		scanErr = row.Scan(&ch.ID, &ch.DocumentID, &ch.Text, &text, &head)
		ch.SheetLine = sheetLine(text, head)
		return ch, scanErr
	})
	if err != nil {
		return 0, after, fmt.Errorf("postgres: read chunks without words: %w", err)
	}
	if len(chunks) == 0 {
		return 0, after, nil
	}
	if err = w.insert(ctx, tx, chunks); err != nil {
		return 0, after, fmt.Errorf("postgres: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, after, fmt.Errorf("postgres: commit words: %w", err)
	}
	return len(chunks), string(chunks[len(chunks)-1].ID), nil
}

// Analyze renews the statistics by which PostgreSQL plans a search, after many new rows.
func (w *ChunkWords) Analyze(ctx context.Context) error {
	if _, err := w.client.Pool.Exec(ctx, w.statement(`ANALYZE {words}`)); err != nil {
		return fmt.Errorf("postgres: analyze words: %w", err)
	}
	return nil
}

// insert stores the words of chunks whose vectors tx has stored or locked.
func (w *ChunkWords) insert(ctx context.Context, tx pgx.Tx, chunks []domain.Chunk) error {
	insert := w.statement(`INSERT INTO {words}(chunk_id,document_id,rules,words) VALUES($1,$2,$3,$4::text::sparsevec)
		ON CONFLICT(chunk_id) DO UPDATE SET document_id=EXCLUDED.document_id,rules=EXCLUDED.rules,words=EXCLUDED.words`)
	batch := &pgx.Batch{}
	for _, ch := range chunks {
		batch.Queue(insert, string(ch.ID), string(ch.DocumentID), wordRules, wordVector(wordsOf(ch)))
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("insert words: %w", err)
	}
	return nil
}
