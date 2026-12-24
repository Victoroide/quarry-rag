package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pinecone-io/go-pinecone/v5/pinecone"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const hostedToken = "recut-token"

// requestCounts are the requests of one command to the index.
type requestCounts struct{ upserts, queries, fetches, lists, deletes int }

// commandIndex is the connection of one command to the index that the service also uses. before and after run around
// each request, and an error of before is the answer of the index.
type commandIndex struct {
	*pcstore.MemoryIndex
	before, after func(op string, n int) error
	// hidden keeps vectors out of the answers of the command, as a slow index does.
	hidden func(id string) bool

	mu     sync.Mutex
	counts requestCounts
	peak   int
}

func (i *commandIndex) request(op string, count *int, call func() error) error {
	i.mu.Lock()
	*count++
	n := *count
	i.mu.Unlock()
	if i.before != nil {
		if err := i.before(op, n); err != nil {
			return err
		}
	}
	err := call()
	i.mu.Lock()
	i.peak = max(i.peak, i.Len())
	i.mu.Unlock()
	if err == nil && i.after != nil {
		err = i.after(op, n)
	}
	return err
}

func (i *commandIndex) UpsertVectors(ctx context.Context, vectors []*pinecone.Vector) (count uint32, err error) {
	err = i.request("upsert", &i.counts.upserts, func() (callErr error) {
		count, callErr = i.MemoryIndex.UpsertVectors(ctx, vectors)
		return callErr
	})
	return count, err
}

func (i *commandIndex) QueryByVectorValues(ctx context.Context, req *pinecone.QueryByVectorValuesRequest) (res *pinecone.QueryVectorsResponse, err error) {
	err = i.request("query", &i.counts.queries, func() (callErr error) {
		if res, callErr = i.MemoryIndex.QueryByVectorValues(ctx, req); callErr == nil && i.hidden != nil {
			res.Matches = slices.DeleteFunc(res.Matches, func(m *pinecone.ScoredVector) bool { return i.hidden(m.Vector.Id) })
		}
		return callErr
	})
	return res, err
}

func (i *commandIndex) FetchVectors(ctx context.Context, ids []string) (res *pinecone.FetchVectorsResponse, err error) {
	err = i.request("fetch", &i.counts.fetches, func() (callErr error) {
		res, callErr = i.MemoryIndex.FetchVectors(ctx, ids)
		return callErr
	})
	return res, err
}

func (i *commandIndex) ListVectors(ctx context.Context, req *pinecone.ListVectorsRequest) (res *pinecone.ListVectorsResponse, err error) {
	err = i.request("list", &i.counts.lists, func() (callErr error) {
		res, callErr = i.MemoryIndex.ListVectors(ctx, req)
		return callErr
	})
	return res, err
}

func (i *commandIndex) DeleteVectorsByID(ctx context.Context, ids []string) error {
	return i.request("delete", &i.counts.deletes, func() error { return i.MemoryIndex.DeleteVectorsByID(ctx, ids) })
}

// hostedService is the service with its worker over an index in memory.
type hostedService struct {
	pg       *pgstore.Client
	index    *pcstore.MemoryIndex
	driver   *pcstore.Driver
	api      *client.Client
	manifest bool
	stop     func()
}

func hostedConfig(size int, manifest bool) *config.Config {
	cfg := serverConfig(size, 0)
	cfg.VectorStore, cfg.PineconeIndexName, cfg.HostedVectorManifest = "pinecone", "recut", manifest
	cfg.PineconeMaxAttempts, cfg.PineconeTimeout, cfg.PineconeUpsertBatchSize = 3, 5*time.Second, 5
	cfg.IndexVisibilityMode, cfg.IndexVisibilityTimeout = "sample", 5*time.Second
	return cfg
}

func eachForm(t *testing.T, test func(t *testing.T, manifest bool)) {
	for name, manifest := range map[string]bool{"tagged": false, "manifest": true} {
		t.Run(name, func(t *testing.T) { test(t, manifest) })
	}
}

func startHosted(t *testing.T, manifest bool) *hostedService {
	t.Helper()
	s := openHosted(t, manifest)
	_, err := s.pg.ActivateDeletion(t.Context())
	require.NoError(t, err)
	s.serve(t, 120)
	return s
}

func openHosted(t *testing.T, manifest bool) *hostedService {
	t.Helper()
	pg, err := pgstore.NewClient(t.Context(), pgtest.Start(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close(context.Background())) })
	require.NoError(t, pg.RunMigrations(t.Context()))
	pg.EnableHostedVectorManifests(manifest)
	cfg := hostedConfig(120, manifest)
	store, target := cfg.VectorTarget()
	index := pcstore.NewMemoryIndex(dimensions)
	s := &hostedService{pg: pg, index: index, manifest: manifest, driver: pcstore.NewDriver(pcstore.NewClientForIndex(index, cfg, "recut.test"))}
	require.NoError(t, pg.PinVectorGeneration(t.Context(), cfg.ActiveVectorGeneration(), store, target, "recut.test", cfg.EmbeddingSettings()))
	return s
}

// serve starts a server that cuts new uploads in the given size, in place of the one before.
func (s *hostedService) serve(t *testing.T, size int) {
	t.Helper()
	if s.stop != nil {
		s.stop()
	}
	cfg := hostedConfig(size, s.manifest)
	cfg.ServiceTokens, cfg.IngestContentDedup = []string{hostedToken}, domain.ContentDedupOff
	cfg.MaxUploadBytes, cfg.MaxChunksPerQuery, cfg.WorkerQueueSize = 1<<20, 50, 100
	cfg.ExtractConcurrency, cfg.ExtractQueueTimeout, cfg.QueryConcurrency = 1, 5*time.Second, 8
	w := worker.New(s.pg, []pipeline.Stage{
		pipeline.NewConfiguredChunkStage(cfg), pipeline.NewEmbedStage(textEmbedder, 4), pipeline.NewPersistStage(s.driver, pipeline.WithVisibilityWait(time.Second)),
	}, s.driver, worker.Options{Workers: 2, Owner: "recut-test", PollInterval: 10 * time.Millisecond, HostedVectorManifest: s.manifest})
	w.Start(t.Context())
	server := httptest.NewServer(api.NewRouter(&api.RouterDeps{
		Config: cfg, VectorStore: s.driver, ChunkStore: s.pg, PineconeDriver: s.driver, PGPool: s.pg.Pool, Worker: w,
		Retriever: retriever.NewRetriever(s.driver, textEmbedder, 0, 50), Ambassador: llm.NewAmbassador(cfg),
	}))
	var once sync.Once
	s.stop = func() { once.Do(func() { server.Close(); w.Shutdown() }) }
	t.Cleanup(s.stop)
	var err error
	s.api, err = client.New(server.URL, client.WithServiceToken(hostedToken))
	require.NoError(t, err)
}

// unevenArticle has sentences of different lengths. A slightly smaller size then keeps some chunks and changes others.
func unevenArticle(name string, sentences int) string {
	var b strings.Builder
	for i := range sentences {
		fmt.Fprintf(&b, "Sentence %d of the article about %s%s. ", i, name, strings.Repeat(" and more", i*7%11))
	}
	return b.String()
}

func (s *hostedService) upload(ctx context.Context, t *testing.T, id, text string) {
	t.Helper()
	_, err := s.api.Ingest(ctx, client.IngestRequest{DocumentID: id, Content: text, Collection: "manuals", DocType: "manual", Metadata: map[string]any{"team": "a"}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		doc, getErr := s.api.GetDocument(ctx, id)
		require.NoError(t, getErr)
		require.NotEqual(t, "failed", doc.Status)
		return doc.Status == "completed"
	}, 20*time.Second, 10*time.Millisecond)
}

// uploads stores documents of the given number of sentences and returns their IDs in order.
func (s *hostedService) uploads(ctx context.Context, t *testing.T, documents, sentences int) []string {
	t.Helper()
	ids := make([]string, documents)
	for i := range ids {
		ids[i] = documentID(i + 1)
		s.upload(ctx, t, ids[i], article(fmt.Sprintf("topic %d", i), sentences))
	}
	return ids
}

func (s *hostedService) command() *commandIndex { return &commandIndex{MemoryIndex: s.index} }

func (s *hostedService) recut(ctx context.Context, t *testing.T, index *commandIndex, cfg *config.Config, opts options) (report, error) {
	t.Helper()
	return s.recutAs(ctx, t, s.pg, index, cfg, opts)
}

func (s *hostedService) recutAs(ctx context.Context, t *testing.T, pg *pgstore.Client, index *commandIndex, cfg *config.Config, opts options) (report, error) {
	t.Helper()
	var out bytes.Buffer
	err := execute(ctx, cfg, pg, opts, providers{embedder: connectText, index: func(_ context.Context, cfg *config.Config) (*pcstore.Client, error) {
		single := *cfg
		single.PineconeMaxAttempts = 1
		return pcstore.NewClientForIndex(index, &single, "recut.test"), nil
	}}, &out)
	var rep report
	if out.Len() > 0 {
		require.NoError(t, json.Unmarshal(out.Bytes(), &rep), out.String())
	}
	return rep, err
}

// storedChunk is what a deployment keeps of a chunk, without the names of its attempt.
type storedChunk struct{ Row, Record string }

// chunks returns the chunks of a document with their vectors, and fails if the index has another vector of it.
func (s *hostedService) chunks(ctx context.Context, t *testing.T, id string) []storedChunk {
	t.Helper()
	version := `COALESCE(vector_attempt::text,'')`
	if s.manifest {
		version = `(SELECT active_revision_id::text FROM hosted_vector_revisions WHERE document_id=documents.id)`
	}
	var incarnation, current string
	require.NoError(t, s.pg.Pool.QueryRow(ctx, `SELECT COALESCE(incarnation,id)::text,`+version+` FROM documents WHERE id=$1`, id).Scan(&incarnation, &current))
	require.NotEmpty(t, current)
	rows, err := s.pg.Pool.Query(ctx, `SELECT chunk_index,replace(id::text,'-',''),(to_jsonb(c)-'created_at')::text FROM chunks c WHERE document_id=$1 ORDER BY chunk_index`, id)
	require.NoError(t, err)
	type row struct {
		Position  int
		ID, Value string
	}
	stored, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	require.NoError(t, err)
	names := strings.NewReplacer(incarnation, "incarnation", current, "version")
	result := make([]storedChunk, len(stored))
	for i, r := range stored {
		key := domain.FormatRevisionVectorID(domain.DocumentID(id), current, r.Position)
		if !s.manifest {
			key, err = pcstore.TaggedVectorID(id, incarnation, current, r.ID)
			require.NoError(t, err)
		}
		found, fetchErr := s.index.FetchVectors(ctx, []string{key})
		require.NoError(t, fetchErr)
		require.Contains(t, found.Vectors, key)
		record, marshalErr := json.Marshal(found.Vectors[key])
		require.NoError(t, marshalErr)
		result[i] = storedChunk{Row: names.Replace(r.Value), Record: names.Replace(string(record))}
	}
	require.Len(t, s.records(id), len(stored), "vectors of document %s that no chunk uses", id)
	return result
}

// records returns the keys of all vectors of a document.
func (s *hostedService) records(id string) (ids []string) {
	for _, key := range s.index.IDs() {
		if strings.HasPrefix(key, id) {
			ids = append(ids, key)
		}
	}
	return ids
}

// sweep does what the server does in the background with revisions that are no longer used.
func (s *hostedService) sweep(ctx context.Context, t *testing.T) {
	t.Helper()
	if !s.manifest {
		return
	}
	for range 5 {
		_, err := s.pg.Pool.Exec(ctx, `UPDATE hosted_vector_cleanups SET next_attempt_at=now()-interval '1 second',retired_at=retired_at-interval '1 hour'`)
		require.NoError(t, err)
		_, err = worker.NewSweeper(s.pg, s.driver, worker.SweepOptions{Owner: "recut-test", HasWriteFence: true}).SweepOnce(ctx)
		require.NoError(t, err)
	}
}

// remove deletes a document through the service.
func (s *hostedService) remove(ctx context.Context, id string) error {
	doc, err := s.api.GetDocumentWithIncarnation(ctx, id)
	if err != nil {
		return err
	}
	_, err = s.api.DeleteDocumentIncarnation(ctx, id, doc.Incarnation)
	return err
}

// searches asks the service all the time until the returned function is called, which returns the number of answers.
// Each answer has to come from one cut of the document.
func (s *hostedService) searches(ctx context.Context, t *testing.T, id string) (stop func() int) {
	t.Helper()
	cutOf := func(chunks []client.ScoredChunkResponse) string {
		slices.SortFunc(chunks, func(a, b client.ScoredChunkResponse) int { return a.ChunkIndex - b.ChunkIndex })
		texts := make([]string, len(chunks))
		for i := range chunks {
			texts[i] = chunks[i].Text
		}
		return strings.Join(texts, "\n")
	}
	cuts := func() (current string) {
		require.NoError(t, s.pg.Pool.QueryRow(ctx, `SELECT string_agg(text,E'\n' ORDER BY chunk_index) FROM chunks WHERE document_id=$1`, id).Scan(&current))
		return current
	}
	earlier := cuts()
	var answers atomic.Int64
	seen := map[string]int{}
	done, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- func() error {
			for {
				select {
				case <-done:
					return nil
				default:
				}
				res, err := s.api.Query(ctx, client.QueryRequest{Query: "valve", AnswerMode: client.AnswerModeEvidence, MaxChunks: 50, AllowedDocumentIDs: []string{id}, Collection: "manuals"})
				var apiErr *client.APIError
				if errors.As(err, &apiErr) && apiErr.Code == "evidence_changed" {
					continue
				}
				if err != nil {
					return err
				}
				seen[cutOf(res.ScoredChunks)]++
				answers.Add(1)
			}
		}()
	}()
	require.Eventually(t, func() bool { return answers.Load() > 3 }, 10*time.Second, time.Millisecond)
	return func() int {
		before := answers.Load()
		require.Eventually(t, func() bool { return answers.Load() > before+3 || len(finished) > 0 }, 10*time.Second, time.Millisecond)
		close(done)
		require.NoError(t, <-finished)
		later := cuts()
		for cut := range seen {
			require.True(t, cut == earlier || cut == later, "an answer has chunks of two cuts, or not all of one:\n%s", cut)
		}
		require.Positive(t, seen[earlier])
		require.Positive(t, seen[later])
		return int(answers.Load())
	}
}

// TestHostedCommandGivesTheVectorsOfANewUpload compares the rows and records after a new cut with those of an upload.
func TestHostedCommandGivesTheVectorsOfANewUpload(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		ids := s.uploads(ctx, t, 3, 40)
		cfg := hostedConfig(40, manifest)
		before := s.index.IDs()
		preview, err := s.recut(ctx, t, s.command(), cfg, options{MaxDocuments: 10})
		require.NoError(t, err)
		require.Equal(t, 3, preview.Cut)
		require.Equal(t, before, s.index.IDs())
		require.Contains(t, preview.NextStep, fmt.Sprintf("-apply -size 40 -overlap 0 -max-embed-calls with at least %d", preview.EmbeddingCalls))

		index := s.command()
		rep, err := s.recut(ctx, t, index, cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.True(t, rep.Complete, "%+v", rep)
		require.Equal(t, []int{3, 0, 0, 0}, []int{rep.Cut, rep.Changed, rep.Finished, rep.Unfinished})
		require.Equal(t, preview.EmbeddingCalls, rep.EmbeddingCalls)
		s.sweep(ctx, t)
		again, err := s.recut(ctx, t, s.command(), cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.Equal(t, []int{3, 0}, []int{again.Equal, int(again.EmbeddingCalls)})
		require.True(t, again.Complete)

		cut := map[string][]storedChunk{}
		total := 0
		for _, id := range ids {
			cut[id] = s.chunks(ctx, t, id)
			total += len(cut[id])
			require.NoError(t, s.remove(ctx, id))
		}
		require.Equal(t, rep.ChunksAfter, total)
		s.sweep(ctx, t)
		require.Zero(t, s.index.Len(), "a deletion after the exchange leaves nothing")
		s.serve(t, 40)
		for i, id := range ids {
			s.upload(ctx, t, id, article(fmt.Sprintf("topic %d", i), 40))
			require.Equal(t, s.chunks(ctx, t, id), cut[id])
		}
	})
}

// TestHostedCommandWhileOthersSearch asks for a document during its exchange, with a slow index.
func TestHostedCommandWhileOthersSearch(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		id := s.uploads(ctx, t, 1, 12)[0]
		cfg := hostedConfig(20, manifest)
		index := s.command()
		slow := func(string, int) error { time.Sleep(20 * time.Millisecond); return nil }
		index.before, index.after = slow, slow
		stop := s.searches(ctx, t, id)
		rep, err := s.recut(ctx, t, index, cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.Equal(t, 1, rep.Cut)
		t.Logf("%d answers during the exchange", stop())
	})
}

// TestHostedCommandAndADeletion deletes a document through the service at each step of its exchange.
func TestHostedCommandAndADeletion(t *testing.T) {
	steps := map[string]struct {
		op    string
		n     int
		after bool
	}{
		"before the first request":  {op: "upsert", n: 1},
		"between two requests":      {op: "upsert", n: 2},
		"before the exchange":       {op: "query", n: 1, after: true},
		"before the last deletion":  {op: "delete", n: 1},
		"after the last deletion":   {op: "delete", n: 1, after: true},
		"while vectors are fetched": {op: "fetch", n: 1},
	}
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		n := 0
		for name, step := range steps {
			t.Run(name, func(t *testing.T) {
				n++
				id := documentID(n)
				s.upload(ctx, t, id, unevenArticle(name, 40))
				cfg := hostedConfig(114, manifest)
				doc, err := s.api.GetDocumentWithIncarnation(ctx, id)
				require.NoError(t, err)
				incarnation := doc.Incarnation
				index := s.command()
				var once sync.Once
				var removed error
				act := func(op string, n int) error {
					if op == step.op && n == step.n {
						once.Do(func() { _, removed = s.api.DeleteDocumentIncarnation(ctx, id, incarnation) })
					}
					return nil
				}
				if step.after {
					index.after = act
				} else {
					index.before = act
				}
				rep, err := s.recut(ctx, t, index, cfg, recutOptions(cfg))
				require.NoError(t, err)
				require.Zero(t, rep.Unfinished)
				published := step.op == "delete"
				require.Equal(t, []int{1, 0}[btoi(published)], rep.Changed, "%+v", rep)
				require.Equal(t, btoi(published), rep.Cut)
				// The request in work goes on, and no other one follows.
				switch step.op {
				case "fetch":
					require.Zero(t, index.counts.upserts)
				case "upsert":
					require.Equal(t, step.n, index.counts.upserts)
					require.Zero(t, index.counts.queries)
				}
				require.Equal(t, btoi(published), index.counts.deletes)
				_, err = s.api.GetDocument(ctx, id)
				require.Error(t, err, "nobody sees the document any more")
				if removed != nil {
					var apiErr *client.APIError
					require.ErrorAs(t, removed, &apiErr)
					require.Equal(t, "busy", apiErr.Code)
					require.False(t, manifest, "a manifest names all vectors, so the deletion does not wait")
					_, err = s.api.DeleteDocumentIncarnation(ctx, id, incarnation)
					require.NoError(t, err, "nothing is in work any more")
				}
				s.sweep(ctx, t)
				require.Empty(t, s.records(id))
				var rows int
				require.NoError(t, s.pg.Pool.QueryRow(ctx, `SELECT count(*) FROM chunks WHERE document_id=$1`, id).Scan(&rows))
				require.Zero(t, rows)
			})
		}
	})
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// killable is a login whose process can end at any moment: from then on nothing reaches PostgreSQL or the index.
type killable struct {
	*pgstore.Client
	dead atomic.Bool
}

var errKilled = errors.New("the process was killed")

func (s *hostedService) killable(ctx context.Context, t *testing.T) *killable {
	t.Helper()
	k := &killable{}
	pg, err := pgstore.NewCorpusClient(ctx, s.pg.Pool.Config().ConnString(), "", func(cfg *pgxpool.Config) {
		cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
			if k.dead.Load() {
				return false, errKilled
			}
			return true, nil
		}
	})
	require.NoError(t, err)
	k.Client = pg
	t.Cleanup(func() { _ = pg.Close(context.WithoutCancel(ctx)) })
	return k
}

// TestHostedCommandGoesOnAfterAKill ends the command at each step. The document stays whole, and the next run removes
// what is left and pays only for a document that was not exchanged.
func TestHostedCommandGoesOnAfterAKill(t *testing.T) {
	steps := map[string]struct {
		op        string
		n         int
		after     bool
		published bool
	}{
		"before the first request": {op: "upsert", n: 1},
		"between two requests":     {op: "upsert", n: 2, after: true},
		"before the exchange":      {op: "query", n: 1, after: true},
		"before the last deletion": {op: "delete", n: 1, published: true},
		"after the last deletion":  {op: "delete", n: 1, after: true, published: true},
	}
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		n := 0
		for name, step := range steps {
			finished := 1
			if manifest && step.published {
				finished = 0 // The sweeper of the servers has the earlier revision since the exchange.
			}
			for _, outdated := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, outdated %t", name, outdated), func(t *testing.T) {
					n++
					id := documentID(n)
					s.upload(ctx, t, id, article(name, 12))
					earlier := s.chunks(ctx, t, id)
					cfg := hostedConfig(20, manifest)
					process, index := s.killable(ctx, t), s.command()
					act := func(op string, n int) error {
						if op == step.op && n >= step.n {
							process.dead.Store(true)
						}
						if process.dead.Load() {
							return errKilled
						}
						return nil
					}
					if step.after {
						index.after = act
						index.before = func(string, int) error { return act("", 0) }
					} else {
						index.before = act
					}
					first, err := s.recutAs(ctx, t, process.Client, index, cfg, recutOptions(cfg))
					require.Error(t, err)
					require.Positive(t, first.EmbeddingCalls)
					_, err = s.pg.Pool.Exec(ctx, `UPDATE documents SET vector_mutation_until=now()-interval '1 second' WHERE id=$1 AND vector_mutation_pending`, id)
					require.NoError(t, err)
					res, err := s.api.Query(ctx, client.QueryRequest{Query: "valve", AnswerMode: client.AnswerModeEvidence, MaxChunks: 50, AllowedDocumentIDs: []string{id}, Collection: "manuals"})
					require.NoError(t, err)
					require.Equal(t, step.published, len(res.ScoredChunks) != len(earlier))

					opts := recutOptions(cfg)
					opts.Outdated = outdated
					index = s.command()
					index.before = func(op string, n int) error {
						if op == "list" && n == 1 {
							return status.Error(codes.Unavailable, "down")
						}
						return nil
					}
					rep, err := s.recut(ctx, t, index, cfg, opts)
					require.NoError(t, err, "a search for the vectors is repeated like every request")
					require.Equal(t, finished, rep.Finished, "%+v", rep)
					if step.published {
						require.Zero(t, rep.EmbeddingCalls)
						require.Zero(t, rep.Cut)
					} else {
						require.Equal(t, 1, rep.Cut)
					}
					s.sweep(ctx, t)
					require.Greater(t, len(s.chunks(ctx, t, id)), len(earlier))
					last, err := s.recut(ctx, t, s.command(), cfg, recutOptions(cfg))
					require.NoError(t, err)
					require.True(t, last.Complete)
					require.NoError(t, s.remove(ctx, id))
					s.sweep(ctx, t)
				})
			}
		}
	})
}

// TestHostedCommandLeavesUntaggedDocuments stores documents before the activation of checkpointed deletion.
func TestHostedCommandLeavesUntaggedDocuments(t *testing.T) {
	s, ctx := openHosted(t, false), t.Context()
	s.serve(t, 120)
	ids := s.uploads(ctx, t, 2, 40)
	_, err := s.pg.ActivateDeletion(ctx)
	require.NoError(t, err)
	tagged := documentID(3)
	s.upload(ctx, t, tagged, article("a tagged one", 40))
	untagged := func() (left []string) {
		return slices.DeleteFunc(s.index.IDs(), func(id string) bool { return strings.HasPrefix(id, tagged) })
	}
	before := untagged()
	cfg := hostedConfig(40, false)
	rep, err := s.recut(ctx, t, s.command(), cfg, recutOptions(cfg))
	require.NoError(t, err)
	require.Equal(t, 1, rep.Cut)
	require.Equal(t, 2, rep.Untagged)
	require.Equal(t, ids, rep.UntaggedDocuments)
	require.False(t, rep.Complete, "two documents still have the earlier cut")
	require.Contains(t, rep.NextStep, "activate checkpointed deletion")
	require.Equal(t, before, untagged())
	s.chunks(ctx, t, tagged)
	index := s.command()
	again, err := s.recut(ctx, t, index, cfg, recutOptions(cfg))
	require.NoError(t, err)
	require.Equal(t, []int{0, 1, 2}, []int{again.Cut, again.Equal, again.Untagged})
	require.Zero(t, index.counts, "nothing is asked for untagged documents")

	_, err = s.pg.Pool.Exec(ctx, `UPDATE documents SET vector_attempt=NULL WHERE id=$1`, tagged)
	require.NoError(t, err)
	smaller := hostedConfig(20, false)
	unknown, err := s.recut(ctx, t, index, smaller, recutOptions(smaller))
	require.NoError(t, err)
	require.Len(t, unknown.Failed, 1)
	require.Contains(t, unknown.Failed[0].Reason, "attempt that wrote its vectors is not known")
	require.Zero(t, index.counts)
}

// TestHostedCommandNeedsTheManifestSetting runs without the setting of the servers.
func TestHostedCommandNeedsTheManifestSetting(t *testing.T) {
	s, ctx := startHosted(t, true), t.Context()
	id := s.uploads(ctx, t, 1, 12)[0]
	before := s.chunks(ctx, t, id)
	cfg := hostedConfig(20, false)
	process, index := s.killable(ctx, t), s.command()
	rep, err := s.recutAs(ctx, t, process.Client, index, cfg, recutOptions(cfg))
	require.NoError(t, err)
	require.Len(t, rep.Failed, 1)
	require.Contains(t, rep.Failed[0].Reason, "HOSTED_VECTOR_MANIFEST=true")
	require.Zero(t, index.counts)
	require.Equal(t, before, s.chunks(ctx, t, id))
}

// TestHostedCommandRequests counts the requests and the storage that the guide names.
func TestHostedCommandRequests(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		id := documentID(1)
		s.upload(ctx, t, id, unevenArticle("a long one", 1200))
		cfg := hostedConfig(114, manifest)
		cfg.PineconeUpsertBatchSize, cfg.EmbeddingModelCheck = 100, true
		index := s.command()
		rep, err := s.recut(ctx, t, index, cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.True(t, rep.Complete)
		pages := func(vectors, page int) int { return (vectors + page - 1) / page }
		require.Greater(t, rep.ChunksAfter, 200)
		require.Positive(t, rep.Reused)
		want := requestCounts{upserts: pages(rep.ChunksAfter, 100), queries: 1, fetches: 1 + pages(rep.Reused, 100), deletes: pages(rep.ChunksBefore, 1000)}
		require.Equal(t, want, index.counts)
		require.Equal(t, rep.ChunksBefore+rep.ChunksAfter, index.peak, "both cuts are in the index for a while")
	})
}

// TestHostedCommandReusesOnlyVectorsOfTheSameText changes a record and removes another, as damage in the index would.
func TestHostedCommandReusesOnlyVectorsOfTheSameText(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		id := documentID(1)
		s.upload(ctx, t, id, unevenArticle("vectors of two chunks", 40))
		cfg := hostedConfig(114, manifest)
		preview, err := s.recut(ctx, t, s.command(), cfg, options{MaxDocuments: 10})
		require.NoError(t, err)
		require.Equal(t, 2, preview.Reused)
		first := map[string]string{} // The first two chunks are the same in both sizes.
		for _, key := range s.records(id) {
			found, fetchErr := s.index.FetchVectors(ctx, []string{key})
			require.NoError(t, fetchErr)
			fields := found.Vectors[key].Metadata.Fields
			switch fields["chunk_index"].GetNumberValue() {
			case 0:
				first["changed"] = key
				fields["text"] = structpb.NewStringValue("Another text.")
				found.Vectors[key].Values = &[]float32{9, 9, 9, 9}
				_, err = s.index.UpsertVectors(ctx, []*pinecone.Vector{found.Vectors[key]})
				require.NoError(t, err)
			case 1:
				first["removed"] = key
				require.NoError(t, s.index.DeleteVectorsByID(ctx, []string{key}))
			}
		}
		require.Len(t, first, 2)
		rep, err := s.recut(ctx, t, s.command(), cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.Equal(t, 1, rep.Cut)
		require.Zero(t, rep.Reused)
		require.Equal(t, preview.EmbeddingCalls+2, rep.EmbeddingCalls)
		s.sweep(ctx, t)
		for _, chunk := range s.chunks(ctx, t, id) {
			require.NotContains(t, chunk.Record, "[9,9,9,9]")
			require.NotContains(t, chunk.Record, "Another text.")
		}
	})
}

// TestHostedCommandComparesAStoredVector runs with another model after the index has lost the first vector.
func TestHostedCommandComparesAStoredVector(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		id := s.uploads(ctx, t, 1, 40)[0]
		for _, key := range s.records(id) {
			found, err := s.index.FetchVectors(ctx, []string{key})
			require.NoError(t, err)
			if found.Vectors[key].Metadata.Fields["chunk_index"].GetNumberValue() == 0 {
				require.NoError(t, s.index.DeleteVectorsByID(ctx, []string{key}))
			}
		}
		cfg := hostedConfig(40, manifest)
		cfg.EmbeddingModelCheck = true
		index := s.command()
		err := execute(ctx, cfg, s.pg, recutOptions(cfg), providers{
			index: func(context.Context, *config.Config) (*pcstore.Client, error) {
				return pcstore.NewClientForIndex(index, cfg, "recut.test"), nil
			},
			embedder: func(context.Context, *config.Config) (domain.EmbeddingProvider, error) {
				return embedderFunc(func(ctx context.Context, text string) ([]float32, error) {
					vector, embedErr := textEmbedder(ctx, text)
					for i := range vector {
						vector[i] = -vector[i]
					}
					return vector, embedErr
				}), nil
			},
		}, &bytes.Buffer{})
		require.ErrorContains(t, err, "another embedding model wrote the stored vectors")
		require.Zero(t, index.counts.upserts)
	})
}

// recutter is the command without its start, so that a test can see its limit of requests.
func (s *hostedService) recutter(index *commandIndex, cfg *config.Config, opts options) *recutter {
	single := *cfg
	single.PineconeMaxAttempts = 1
	store := newHostedStore(cfg, s.pg, pcstore.NewClientForIndex(index, &single, "recut.test"))
	r := newRecutter(store, cfg.ChunkTokenSize, opts, textEmbedder)
	r.hosted, r.cut = store, pipeline.NewConfiguredChunkStage(cfg)
	return r
}

func (l *requestLimit) isLowered() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lowered
}

// meetingTime is the longest wait for requests that have to be in work at the same time.
const meetingTime = 30 * time.Second

// meeting holds requests to the index, so that a test can count them without a race against the clock.
type meeting struct {
	arrivals chan chan error
	over     chan struct{}
	end      func()
}

func newMeeting(t *testing.T) *meeting {
	t.Helper()
	m := &meeting{arrivals: make(chan chan error), over: make(chan struct{})}
	m.end = sync.OnceFunc(func() { close(m.over) })
	t.Cleanup(m.end)
	return m
}

// join returns the answer that the test gives to a request, and no error once the meeting is over.
func (m *meeting) join() error {
	answer := make(chan error, 1)
	select {
	case m.arrivals <- answer:
	case <-m.over:
		return nil
	}
	select {
	case err := <-answer:
		return err
	case <-m.over:
		return nil
	}
}

// gather returns once count requests are held. It fails when fewer arrive in time, or one more while they are held.
func (m *meeting) gather(t *testing.T, count int) (answers []chan error) {
	t.Helper()
	late := time.After(meetingTime)
	for len(answers) < count {
		select {
		case answer := <-m.arrivals:
			answers = append(answers, answer)
		case <-late:
			require.FailNowf(t, "too few requests at the same time", "%d of %d arrived within %s", len(answers), count, meetingTime)
		}
	}
	select {
	case <-m.arrivals:
		require.FailNowf(t, "too many requests at the same time", "one more came while %d were in work", count)
	case <-time.After(200 * time.Millisecond):
	}
	return answers
}

// TestHostedCommandInGroups follows a group of documents through throttling, an interrupt and a freeze.
func TestHostedCommandInGroups(t *testing.T) {
	const documents = groupDocuments + 4
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		ids := s.uploads(ctx, t, documents, 12)
		whole := func() {
			t.Helper()
			s.sweep(ctx, t)
			for _, id := range ids {
				s.chunks(ctx, t, id)
			}
		}

		// Eight documents are in work at the same time, and four requests after the first refused one.
		cfg := hostedConfig(20, manifest)
		cfg.PineconeTimeout = 2 * meetingTime
		index, held := s.command(), newMeeting(t)
		index.before = func(op string, _ int) error {
			if op == "fetch" {
				return nil // The command reads one document after the other before it exchanges them.
			}
			return held.join()
		}
		r := s.recutter(index, cfg, recutOptions(cfg))
		finished := make(chan error, 1)
		go func() { finished <- r.run(ctx) }()
		first := held.gather(t, 8)
		first[0] <- status.Error(codes.ResourceExhausted, "too many requests")
		require.Eventually(t, r.hosted.requests.limit.isLowered, meetingTime, time.Millisecond, "the refusal lowers the limit")
		for _, answer := range first[1:] {
			answer <- nil
		}
		held.gather(t, 4)
		held.end()
		err := <-finished
		require.NoError(t, err)
		rep := r.report
		require.True(t, rep.Complete, "%+v", rep)
		require.Equal(t, documents, rep.Cut)
		var unclear int
		require.NoError(t, s.pg.Pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE vector_mutation_uncertain`).Scan(&unclear))
		require.Equal(t, btoi(!manifest), unclear, "over gRPC a refused request can still have written something")
		whole()

		// An interrupt finishes the group in work.
		cfg = hostedConfig(40, manifest)
		index = s.command()
		interrupted, interrupt := context.WithCancel(ctx)
		index.before = func(op string, n int) error {
			if op == "upsert" && n == 1 {
				interrupt()
			}
			return nil
		}
		rep, err = s.recut(interrupted, t, index, cfg, recutOptions(cfg))
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, stoppedSignal, rep.Stopped)
		require.Equal(t, groupDocuments, rep.Cut)
		require.Equal(t, ids[groupDocuments-1], rep.NextAfter)
		opts := recutOptions(cfg)
		opts.After = rep.NextAfter
		rep, err = s.recut(ctx, t, s.command(), cfg, opts)
		require.NoError(t, err)
		require.Equal(t, documents-groupDocuments, rep.Cut)
		whole()

		// A freeze waits for the group in work and stops the run before the next one.
		cfg = hostedConfig(60, manifest)
		index = s.command()
		frozen := make(chan error, 1)
		var once sync.Once
		index.before = func(op string, _ int) error {
			if op == "upsert" {
				once.Do(func() {
					go func() { frozen <- s.pg.FreezeWriters(ctx, cfg.ActiveVectorGeneration()) }()
					for waiting := false; !waiting && len(frozen) == 0 && ctx.Err() == nil; time.Sleep(time.Millisecond) {
						_ = s.pg.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock')`).Scan(&waiting)
					}
				})
				if len(frozen) > 0 {
					return errors.New("a request after the freeze")
				}
			}
			return nil
		}
		rep, err = s.recut(ctx, t, index, cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.NoError(t, <-frozen)
		require.Equal(t, stoppedFrozen, rep.Stopped)
		require.Equal(t, groupDocuments, rep.Cut)
		require.Equal(t, ids[groupDocuments-1], rep.NextAfter)
		whole()

		// While writers are frozen, a run pays for nothing.
		cfg = hostedConfig(30, manifest)
		index = s.command()
		rep, err = s.recut(ctx, t, index, cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.Equal(t, stoppedFrozen, rep.Stopped)
		require.Zero(t, rep.Cut)
		require.Zero(t, rep.EmbeddingCalls)
		require.Zero(t, index.counts.upserts)
	})
}

// TestTwoHostedCommandsAtOnce lets two commands cut the same documents.
func TestTwoHostedCommandsAtOnce(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		ids := s.uploads(ctx, t, 6, 12)
		cfg := hostedConfig(20, manifest)
		var reports [2]report
		var errs [2]error
		var commands sync.WaitGroup
		for i := range reports {
			process := s.killable(ctx, t)
			commands.Go(func() { reports[i], errs[i] = s.recutAs(ctx, t, process.Client, s.command(), cfg, recutOptions(cfg)) })
		}
		commands.Wait()
		require.NoError(t, errors.Join(errs[:]...))
		require.Equal(t, len(ids), reports[0].Cut+reports[1].Cut, "%+v", reports)
		s.sweep(ctx, t)
		for _, id := range ids {
			s.chunks(ctx, t, id)
		}
		last, err := s.recut(ctx, t, s.command(), cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.True(t, last.Complete)
		require.Equal(t, len(ids), last.Equal)
	})
}

// TestHostedCommandWithAnIndexThatLags hides the new vectors for longer than the command waits.
func TestHostedCommandWithAnIndexThatLags(t *testing.T) {
	eachForm(t, func(t *testing.T, manifest bool) {
		s, ctx := startHosted(t, manifest), t.Context()
		ids := s.uploads(ctx, t, groupDocuments+1, 12)
		var earlier [][]storedChunk
		for _, id := range ids {
			earlier = append(earlier, s.chunks(ctx, t, id))
		}
		known := s.index.IDs()
		cfg := hostedConfig(20, manifest)
		cfg.IndexVisibilityTimeout = 300 * time.Millisecond
		index := s.command()
		index.hidden = func(id string) bool { return !slices.Contains(known, id) }
		rep, err := s.recut(ctx, t, index, cfg, recutOptions(cfg))
		require.NoError(t, err)
		require.Equal(t, stoppedIndex, rep.Stopped)
		require.Zero(t, rep.Cut)
		require.Len(t, rep.Failed, groupDocuments)
		require.Equal(t, ids[groupDocuments-1], rep.NextAfter)
		require.Contains(t, rep.NextStep, "INDEX_VISIBILITY_TIMEOUT")
		s.sweep(ctx, t)
		for i, id := range ids {
			require.Equal(t, earlier[i], s.chunks(ctx, t, id))
		}
	})
}
