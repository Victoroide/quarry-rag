package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

// The secrets of the tests. None of them may appear in a line of the report.
const (
	testKey       = "sk-live-0123456789abcdef"
	testRerankKey = "rk-live-fedcba9876543210"
	testDBSecret  = "dbpassword-7731"
	testAddrToken = "addresspassword-4410"
)

// standIn is a server that answers the questions of the check like a model server,
// and notes each request.
type standIn struct {
	*httptest.Server
	mu          sync.Mutex
	seen        []string
	override    map[string]http.HandlerFunc
	dimensions  int
	tikaVersion string
}

func newStandIn(t *testing.T) *standIn {
	t.Helper()
	s := &standIn{override: map[string]http.HandlerFunc{}, dimensions: 4, tikaVersion: "Apache Tika 4.0.0"}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// on replaces the answer to "METHOD /path".
func (s *standIn) on(route string, answer http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.override[route] = answer
}

func (s *standIn) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

func (s *standIn) serve(w http.ResponseWriter, r *http.Request) {
	route := r.Method + " " + r.URL.Path
	s.mu.Lock()
	s.seen = append(s.seen, route)
	answer := s.override[route]
	s.mu.Unlock()
	if answer != nil {
		answer(w, r)
		return
	}
	switch route {
	case "POST /embeddings":
		vector := make([]float32, s.dimensions)
		for i := range vector {
			vector[i] = float32(i + 1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vector}}})
	case "POST /chat/completions":
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "Ready."}}}})
	case "GET /models":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": "qwen3:4b", "max_model_len": 8192}}})
	case "POST /rerank":
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"index": 1, "relevance_score": 0.9}, map[string]any{"index": 0, "relevance_score": 0.1}}})
	case "GET /version":
		_, _ = fmt.Fprint(w, s.tikaVersion)
	default:
		http.NotFound(w, r)
	}
}

// echoed answers with the status and a body that repeats what the request carried:
// the key, the address and the text, as a careless server does.
func echoed(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := json.Marshal(map[string]any{"error": map[string]any{
			"message": fmt.Sprintf("refused %s for %s on %s", r.Header.Get("Authorization"), r.URL.String(), "The pump needs 3 bar."),
		}})
		w.Header().Set("X-Echo", r.Header.Get("Authorization"))
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}
}

// checkSettings sets the environment of a check against s.
func checkSettings(t *testing.T, s *standIn, extra map[string]string) {
	t.Helper()
	env := map[string]string{
		"GO_RAG_FAKE_MODE": "false", "SERVICE_TOKEN": "token-for-callers-9001", "VECTOR_STORE": "postgres",
		"DATABASE_URL":       "postgres://rag:" + testDBSecret + "@127.0.0.1:1/rag",
		"EMBEDDING_PROVIDER": "openai", "LLM_PROVIDER": "openai",
		"OPENAI_BASE_URL": s.URL, "OPENAI_API_KEY": testKey, "OPENAI_EMBEDDING_MODEL": "bge-m3", "OPENAI_CHAT_MODEL": "qwen3:4b",
		"EMBEDDING_DIMENSIONS": "4",
		"RERANK_BASE_URL":      s.URL, "RERANK_MODEL": "bge-reranker", "RERANK_API_KEY": testRerankKey,
		"OCR_PROVIDER": "tika", "OCR_BASE_URL": s.URL,
	}
	for key, value := range extra {
		env[key] = value
	}
	setOfflineStart(t, env)
}

// fakeDatabase is a database that holds what a test gives it and counts the questions.
type fakeDatabase struct {
	mu             sync.Mutex
	applied, known int
	failed         int64
	queue          metrics.JobQueue
	words          pgstore.WordState
	vectorsExist   bool
	vectors        storedVectors
	vectorsErr     error
	names          nameTable
	login          nameLogin
	servedErr      error
	others         []string
	othersErr      error
	wordsErr       error
	calls          []string
	closed         bool
}

func healthyDatabase() *fakeDatabase {
	return &fakeDatabase{applied: 59, known: 59, vectorsExist: true, vectors: fixedVectors{}}
}

func (d *fakeDatabase) note(call string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, call)
}

func (d *fakeDatabase) SchemaVersions(context.Context) (applied, known int, err error) {
	d.note("SchemaVersions")
	return d.applied, d.known, nil
}

func (d *fakeDatabase) OtherStores(context.Context) ([]string, error) {
	d.note("OtherStores")
	return d.others, d.othersErr
}

func (d *fakeDatabase) CountFailedDocuments(context.Context) (int64, error) {
	d.note("CountFailedDocuments")
	return d.failed, nil
}

func (d *fakeDatabase) IngestJobQueue(context.Context) (metrics.JobQueue, error) {
	d.note("IngestJobQueue")
	return d.queue, nil
}

func (d *fakeDatabase) VectorTableExists(context.Context, string) (bool, error) {
	d.note("VectorTableExists")
	return d.vectorsExist, nil
}

func (d *fakeDatabase) WordState(context.Context, string) (pgstore.WordState, error) {
	d.note("WordState")
	return d.words, d.wordsErr
}

func (d *fakeDatabase) ServedIndex(context.Context, string, string, string, domain.EmbeddingProfile) (string, error) {
	d.note("ServedIndex")
	return "second", d.servedErr
}

func (d *fakeDatabase) Vectors(context.Context, int, string) (storedVectors, error) {
	d.note("Vectors")
	return d.vectors, d.vectorsErr
}

func (d *fakeDatabase) EmbeddedNames(ctx context.Context, ids []domain.DocumentID) (map[domain.DocumentID]string, error) {
	d.note("EmbeddedNames")
	return d.names.EmbeddedNames(ctx, ids)
}

func (d *fakeDatabase) CheckNameWriter(ctx context.Context) error {
	d.note("CheckNameWriter")
	return d.login.CheckNameWriter(ctx)
}

func (d *fakeDatabase) Close(context.Context) error {
	d.note("Close")
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	return nil
}

// testDeps returns dependencies whose database is db.
func testDeps(db setupDatabase) checkDeps {
	deps := defaultCheckDeps()
	deps.openDatabase = func(context.Context, *config.Config) (setupDatabase, error) { return db, nil }
	return deps
}

func report(t *testing.T, deps checkDeps) (status int, lines []string) {
	t.Helper()
	var out bytes.Buffer
	status = runCheck(t.Context(), &out, deps)
	text := strings.TrimRight(out.String(), "\n")
	return status, strings.Split(text, "\n")
}

// find returns the line of a question.
func find(t *testing.T, lines []string, name string) string {
	t.Helper()
	for _, line := range lines {
		if fields := strings.Fields(line); len(fields) > 1 && fields[1] == name {
			return line
		}
	}
	require.FailNow(t, "no line for "+name, strings.Join(lines, "\n"))
	return ""
}

func TestCheckReportsEveryServerThatAnswers(t *testing.T) {
	s := newStandIn(t)
	checkSettings(t, s, nil)
	db := healthyDatabase()
	status, lines := report(t, testDeps(db))
	require.Zero(t, status, strings.Join(lines, "\n"))
	require.Regexp(t, `^ok       settings$`, lines[0])
	require.Regexp(t, `^ok       database   schema 059$`, find(t, lines, "database"))
	require.Regexp(t, `^ok       embedding  4 dimensions \(\d\.\d s\)$`, find(t, lines, "embedding"))
	require.Regexp(t, `^ok       chat       answers, window 8,192 tokens \(\d\.\d s\)$`, find(t, lines, "chat"))
	require.Regexp(t, `^ok       rerank     orders passages \(\d\.\d s\)$`, find(t, lines, "rerank"))
	require.Regexp(t, `^ok       ocr        Apache Tika 4\.0\.0 \(\d\.\d s\)$`, find(t, lines, "ocr"))
	require.Regexp(t, `^off      bucket     S3_BUCKET is not set`, find(t, lines, "bucket"))
	require.Regexp(t, `^off      words      KEYWORD_SEARCH is off$`, find(t, lines, "words"))
	require.Regexp(t, `^ok       documents  none failed, none waiting$`, find(t, lines, "documents"))
	for _, line := range lines {
		require.Equal(t, strings.TrimRight(line, " "), line, "no trailing space")
	}
	require.True(t, db.closed)
}

// The questions are small and change nothing: every request is one that asks, and the
// database is asked only to read.
func TestCheckStoresNothing(t *testing.T) {
	s := newStandIn(t)
	checkSettings(t, s, map[string]string{"KEYWORD_SEARCH": "true"})
	db := healthyDatabase()
	db.words = pgstore.WordState{Exists: true, Chunks: 4000, Missing: 120}
	db.failed, db.queue = 3, metrics.JobQueue{Known: true, Pending: 1}
	status, lines := report(t, testDeps(db))
	require.Zero(t, status, strings.Join(lines, "\n"))

	want := []string{"GET /models", "GET /version", "POST /chat/completions", "POST /embeddings", "POST /rerank"}
	seen := s.requests()
	slices.Sort(seen)
	require.Equal(t, want, slices.Compact(seen), "a request that is not a question")
	require.Len(t, seen, len(want)+0, "each server is asked once")

	slices.Sort(db.calls)
	require.Equal(t, []string{"Close", "CountFailedDocuments", "IngestJobQueue", "SchemaVersions", "ServedIndex", "VectorTableExists", "Vectors", "WordState"}, db.calls)
	require.Contains(t, find(t, lines, "words"), "warning  words      120 of 4,000 chunks without words, run make words ARGS=\"-apply\"")
	require.Contains(t, find(t, lines, "documents"), "warning  documents  3 failed, 1 waits or runs")
}

func TestCheckStatesOfTheSchema(t *testing.T) {
	for _, tc := range []struct {
		name           string
		applied, known int
		want           string
	}{
		{"older", 57, 59, "warning  database   schema 057 of 059; the server applies the rest at its next start"},
		{"newer", 61, 59, "warning  database   schema 061 is newer than the 059 that this server knows"},
		{"empty", 0, 59, "warning  database   no tables yet; the server makes them at its first start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStandIn(t)
			checkSettings(t, s, map[string]string{"KEYWORD_SEARCH": "true"})
			db := healthyDatabase()
			db.applied, db.known = tc.applied, tc.known
			status, lines := report(t, testDeps(db))
			require.Zero(t, status, "an older schema is no failure: the server applies the migrations")
			require.Equal(t, tc.want, find(t, lines, "database"))
			if tc.applied == 0 {
				require.NotContains(t, db.calls, "CountFailedDocuments", "a table that is not there is not read")
				require.NotContains(t, db.calls, "WordState")
			}
		})
	}
}

func TestCheckStatesOfTheModels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		route  string
		answer http.HandlerFunc
		set    func(*standIn)
		line   string
		want   string
	}{
		{"unknown chat model", "POST /chat/completions", echoed(404), nil, "chat",
			"FAILED   chat       the server does not know the model qwen3:4b (HTTP status 404); check OPENAI_CHAT_MODEL and OPENAI_BASE_URL"},
		{"unknown embedding model", "POST /embeddings", echoed(404), nil, "embedding",
			"FAILED   embedding  the server does not know the model bge-m3 (HTTP status 404); check OPENAI_EMBEDDING_MODEL and OPENAI_BASE_URL"},
		{"unknown rerank model", "POST /rerank", echoed(404), nil, "rerank",
			"FAILED   rerank     the server does not know the model bge-reranker (HTTP status 404); check RERANK_MODEL and RERANK_BASE_URL"},
		{"key refused for chat", "POST /chat/completions", echoed(401), nil, "chat",
			"FAILED   chat       the server refused the key (HTTP status 401); check OPENAI_API_KEY"},
		{"key refused for embedding", "POST /embeddings", echoed(401), nil, "embedding",
			"FAILED   embedding  the server refused the key (HTTP status 401); check OPENAI_API_KEY"},
		{"key refused for rerank", "POST /rerank", echoed(403), nil, "rerank",
			"FAILED   rerank     the server refused the key (HTTP status 403); check RERANK_API_KEY"},
		{"server fault", "POST /chat/completions", echoed(500), nil, "chat",
			"FAILED   chat       the server failed (HTTP status 500)"},
		{"wrong number of dimensions", "", nil, func(s *standIn) { s.dimensions = 6 }, "embedding",
			"FAILED   embedding  the model returns 6 dimensions, but EMBEDDING_DIMENSIONS is 4"},
		{"embedding that is no JSON", "POST /embeddings", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "<html>proxy</html>") }, nil, "embedding",
			"FAILED   embedding  the answer is not what this kind of server sends: it is no JSON, or it lacks the fields; check OPENAI_BASE_URL"},
		{"chat that is no JSON", "POST /chat/completions", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "not json") }, nil, "chat",
			"FAILED   chat       the answer is not what this kind of server sends: it is no JSON, or it lacks the fields; check OPENAI_BASE_URL"},
		{"empty chat answer", "POST /chat/completions", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":""}}]}`)
		}, nil, "chat", "FAILED   chat       the model answered with no text; check OPENAI_CHAT_MODEL"},
		{"chat with an error in the answer", "POST /chat/completions", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{"error":{"message":"x"}}`) }, nil, "chat",
			"FAILED   chat       the server answered with an error or without the expected fields; check OPENAI_CHAT_MODEL and OPENAI_BASE_URL"},
		{"chat request refused", "POST /chat/completions", echoed(400), nil, "chat",
			"FAILED   chat       the server refused the request (HTTP status 400); check OPENAI_CHAT_MODEL, OPENAI_BASE_URL, OPENAI_CHAT_TOKEN_LIMIT_FIELD and OPENAI_CHAT_SAMPLING"},
		{"rerank scores under another name", "POST /rerank", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"results":[{"index":1,"score":0.9},{"index":0,"score":0.1}]}`)
		}, nil, "rerank", "FAILED   rerank     the server answered with an error or without the expected fields; check RERANK_MODEL and RERANK_BASE_URL"},
		{"passages in the wrong order", "POST /rerank", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"results":[{"index":0,"relevance_score":0.9},{"index":1,"relevance_score":0.1}]}`)
		}, nil, "rerank", "FAILED   rerank     the model does not put the right passage first; check RERANK_MODEL"},
		{"Tika that fails", "GET /version", echoed(503), nil, "ocr",
			"FAILED   ocr        the server failed (HTTP status 503)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStandIn(t)
			if tc.set != nil {
				tc.set(s)
			}
			if tc.route != "" {
				s.on(tc.route, tc.answer)
			}
			checkSettings(t, s, nil)
			status, lines := report(t, testDeps(healthyDatabase()))
			require.Equal(t, 1, status)
			require.Equal(t, tc.want, find(t, lines, tc.line), strings.Join(lines, "\n"))
			for _, line := range lines {
				if !strings.Contains(line, " "+tc.line+" ") {
					require.NotContains(t, line, "FAILED", "one failure leaves the other lines alone")
				}
			}
		})
	}
}

func TestCheckStatesOfAWrongAddress(t *testing.T) {
	s := newStandIn(t)
	closed := httptest.NewServer(http.NotFoundHandler())
	address := closed.URL
	closed.Close()
	checkSettings(t, s, map[string]string{"OPENAI_BASE_URL": address, "OPENAI_EMBEDDING_BASE_URL": address, "RERANK_BASE_URL": address, "OCR_BASE_URL": address})
	status, lines := report(t, testDeps(healthyDatabase()))
	require.Equal(t, 1, status)
	require.Equal(t, "FAILED   embedding  no answer from the server; is the server running, and is OPENAI_EMBEDDING_BASE_URL right?", find(t, lines, "embedding"))
	require.Regexp(t, `^FAILED   chat       no answer from the server; is the server running, and is OPENAI_BASE_URL right\?$`, find(t, lines, "chat"))
	require.Regexp(t, `^FAILED   rerank     no answer from the server.*RERANK_BASE_URL right\?$`, find(t, lines, "rerank"))
	require.Regexp(t, `^FAILED   ocr        no answer from the server.*OCR_BASE_URL right\?$`, find(t, lines, "ocr"))
	require.Empty(t, s.requests(), "the right server was not asked")
}

// A server that hangs ends its own question at the limit of its setting, and the
// others come back at once.
func TestCheckSlowServerStopsOnlyItsOwnQuestion(t *testing.T) {
	s := newStandIn(t)
	hang := func(_ http.ResponseWriter, r *http.Request) {
		// The server notices that the client left only after it has read the request.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}
	s.on("POST /chat/completions", hang)
	checkSettings(t, s, map[string]string{"SYNTHESIS_TIMEOUT": "1s"})
	began := time.Now()
	status, lines := report(t, testDeps(healthyDatabase()))
	require.Equal(t, 1, status)
	require.Equal(t, "FAILED   chat       no answer within 1 s (SYNTHESIS_TIMEOUT)", find(t, lines, "chat"))
	require.Contains(t, find(t, lines, "embedding"), "ok       embedding")
	require.Contains(t, find(t, lines, "rerank"), "ok       rerank")
	require.Contains(t, find(t, lines, "ocr"), "ok       ocr")
	require.Less(t, time.Since(began), 4*time.Second)
}

// A library that ignores its context cannot hold the report back past the bound.
func TestCheckEndsAtItsBoundWhenAQuestionNeverReturns(t *testing.T) {
	s := newStandIn(t)
	checkSettings(t, s, map[string]string{"GO_RAG_FAKE_MODE": "true"})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	deps := defaultCheckDeps()
	deps.limits = checkLimits{database: 100 * time.Millisecond, store: 100 * time.Millisecond, grace: 100 * time.Millisecond}
	deps.openDatabase = func(context.Context, *config.Config) (setupDatabase, error) {
		<-release
		return nil, errors.New("never")
	}
	began := time.Now()
	status, lines := report(t, deps)
	require.Equal(t, 1, status)
	require.Equal(t, "FAILED   database   no answer within the time of the whole check", find(t, lines, "database"))
	require.Less(t, time.Since(began), 2*time.Second)
}

func TestCheckBoundFollowsFromTheLimits(t *testing.T) {
	s := newStandIn(t)
	checkSettings(t, s, nil)
	cfg, err := config.Load()
	require.NoError(t, err)
	// Defaults: the database gets 30 s and then its questions 10 s; the chat model gets 45 s.
	require.Equal(t, 15*time.Second, cfg.EmbedTimeout)
	require.Equal(t, 45*time.Second, cfg.SynthesisTimeout)
	require.Equal(t, 48*time.Second, defaultCheckLimits.bound(cfg))
	cfg.SynthesisTimeout = 10 * time.Second
	require.Equal(t, 43*time.Second, defaultCheckLimits.bound(cfg), "the database chain is the longest")
	cfg.EmbedTimeout = 2 * time.Minute
	require.Equal(t, 133*time.Second, defaultCheckLimits.bound(cfg), "the embedding model and then the comparison")
	cfg.EmbedTimeout, cfg.VectorStore, cfg.PineconeTimeout = 15*time.Second, "pinecone", time.Minute
	require.Equal(t, 103*time.Second, defaultCheckLimits.bound(cfg), "the index opens within PINECONE_TIMEOUT")
	cfg.FakeMode = true
	require.Equal(t, 43*time.Second, defaultCheckLimits.bound(cfg), "offline mode asks only the database")
}

func TestCheckComparesStoredVectors(t *testing.T) {
	stored := func(vector ...float32) storedVectors {
		return fixedVectors{"c1": domain.Chunk{ID: "c1", DocumentID: "d1", Text: "The pump needs 3 bar.", Embedding: vector}}
	}
	for _, tc := range []struct {
		name    string
		vectors storedVectors
		open    error
		status  int
		want    string
	}{
		{"the model wrote them", stored(1, 2, 3, 4), nil, 0, "ok       vectors    1 stored chunks give the vectors that are stored"},
		{"another model wrote them", stored(4, -3, 2, -1), nil, 1,
			"FAILED   vectors    the configured embedding model did not write the stored vectors: 1 of 1 sampled chunks differ (highest similarity 0.00, the same model gives about 1). Configure the model that wrote them, or change the model with a reindex"},
		{"no vectors", fixedVectors{}, nil, 0, "ok       vectors    none stored yet, so there is nothing to compare"},
		{"another size", nil, &pgstore.VectorDimensionError{Stored: 1024, Configured: 4}, 1,
			"FAILED   vectors    EMBEDDING_DIMENSIONS is 4, but the vectors in this database have 1024 dimensions; set EMBEDDING_DIMENSIONS=1024, or reindex to change the size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStandIn(t)
			checkSettings(t, s, nil)
			db := healthyDatabase()
			db.vectors, db.vectorsErr = tc.vectors, tc.open
			status, lines := report(t, testDeps(db))
			require.Equal(t, tc.status, status, strings.Join(lines, "\n"))
			require.Equal(t, tc.want, find(t, lines, "vectors"))
		})
	}
	t.Run("the login may not read the names", func(t *testing.T) {
		s := newStandIn(t)
		checkSettings(t, s, nil)
		db := healthyDatabase()
		db.vectors, db.names.err = stored(4, -3, 2, -1), pgstore.ErrEmbeddedNameDenied
		status, lines := report(t, testDeps(db))
		require.Equal(t, 1, status, "the server does not start either")
		require.Regexp(t, `^FAILED   vectors    the configured embedding model did not write the stored vectors: .*GRANT SELECT \(embedded_name\) ON documents$`, find(t, lines, "vectors"))
		require.Contains(t, db.calls, "EmbeddedNames")
	})
	t.Run("no vector table yet", func(t *testing.T) {
		s := newStandIn(t)
		checkSettings(t, s, nil)
		db := healthyDatabase()
		db.vectorsExist = false
		_, lines := report(t, testDeps(db))
		require.Equal(t, "ok       vectors    none stored yet, so there is nothing to compare", find(t, lines, "vectors"))
		require.NotContains(t, db.calls, "Vectors")
	})
	t.Run("the comparison is off", func(t *testing.T) {
		s := newStandIn(t)
		checkSettings(t, s, map[string]string{"EMBEDDING_MODEL_CHECK": "false"})
		_, lines := report(t, testDeps(healthyDatabase()))
		require.Equal(t, "off      vectors    EMBEDDING_MODEL_CHECK is off", find(t, lines, "vectors"))
	})
	t.Run("no answer from the embedding model", func(t *testing.T) {
		s := newStandIn(t)
		s.on("POST /embeddings", echoed(500))
		checkSettings(t, s, nil)
		_, lines := report(t, testDeps(healthyDatabase()))
		require.Equal(t, "off      vectors    not compared, because the embedding model does not answer", find(t, lines, "vectors"))
	})
}

// A line that says warning belongs to a service that works.
func TestCheckWarnsWhereTheServiceStarts(t *testing.T) {
	s := newStandIn(t)
	asked := 0
	s.on("POST /embeddings", func(w http.ResponseWriter, r *http.Request) {
		asked++
		if asked > 1 {
			echoed(429)(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,2,3,4]}]}`)
	})
	s.on("POST /chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":"<think>The user"}}]}`)
	})
	s.on("GET /version", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{"version":"0.9.1"}`) })
	checkSettings(t, s, map[string]string{"KEYWORD_SEARCH": "true"})
	db := healthyDatabase()
	db.vectors = fixedVectors{"c1": domain.Chunk{ID: "c1", DocumentID: "d1", Text: "x", Embedding: []float32{1, 2, 3, 4}}}
	db.wordsErr = context.DeadlineExceeded
	status, lines := report(t, testDeps(db))
	require.Zero(t, status, strings.Join(lines, "\n"))
	require.Equal(t, "warning  vectors    not compared with the model: the server is busy and asks to wait (HTTP status 429)", find(t, lines, "vectors"))
	require.Equal(t, "warning  words      not counted: no answer within 10 s", find(t, lines, "words"))
	require.Contains(t, find(t, lines, "chat"), "warning  chat       the model used the 1,024 tokens")
	require.Equal(t, "warning  ocr        the server answers, but not as Tika does; check OCR_BASE_URL", find(t, lines, "ocr"))
}

// The service refuses to start with the settings of another vector index.
func TestCheckRefusesAnotherVectorIndex(t *testing.T) {
	for want, err := range map[string]error{
		"VECTOR_GENERATION names the vector index legacy, but the database serves second":                 domain.ErrGenerationMismatch,
		"the stored vectors are in another store or index; check VECTOR_STORE and PINECONE_INDEX_NAME":    pgstore.ErrGenerationDrift,
		"the settings differ from the profile recorded for generation \"legacy\": OPENAI_EMBEDDING_MODEL": &pgstore.GenerationProfileError{Profile: &domain.EmbeddingProfile{Provider: "openai", Model: "other", Dimensions: 4}},
	} {
		s := newStandIn(t)
		checkSettings(t, s, nil)
		db := healthyDatabase()
		db.servedErr = err
		status, lines := report(t, testDeps(db))
		require.Equal(t, 1, status)
		require.Contains(t, find(t, lines, "database"), "FAILED   database   "+want)
	}
	s := newStandIn(t)
	checkSettings(t, s, nil)
	db := healthyDatabase()
	db.servedErr = errors.New("permission denied")
	_, lines := report(t, testDeps(db))
	require.Equal(t, "ok       database   schema 059", find(t, lines, "database"), "a login that may not read the record")
}

func TestCheckEndsSoonAfterASignal(t *testing.T) {
	s := newStandIn(t)
	checkSettings(t, s, nil)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	deps := defaultCheckDeps()
	deps.limits.grace = 100 * time.Millisecond
	deps.openDatabase = func(context.Context, *config.Config) (setupDatabase, error) {
		<-release
		return nil, errors.New("never")
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	began := time.Now()
	var out bytes.Buffer
	require.Equal(t, 1, runCheck(ctx, &out, deps))
	require.Less(t, time.Since(began), 5*time.Second)
	require.Contains(t, out.String(), "FAILED   database   stopped before the answer came")
}

// fixedVectors is a store of vectors that a test gives.
type fixedVectors map[string]domain.Chunk

func (f fixedVectors) ListIDs(_ context.Context, _ string, _ int) (ids []string, next string, err error) {
	for id := range f {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, "", nil
}

func (f fixedVectors) Fetch(_ context.Context, ids []string) (map[string]domain.Chunk, error) {
	found := map[string]domain.Chunk{}
	for _, id := range ids {
		found[id] = f[id]
	}
	return found, nil
}

func TestCheckOfflineModeSaysSoFirst(t *testing.T) {
	s := newStandIn(t)
	checkSettings(t, s, map[string]string{"GO_RAG_FAKE_MODE": "true"})
	status, lines := report(t, testDeps(healthyDatabase()))
	require.Zero(t, status)
	require.Equal(t, "warning  offline    offline mode is on: answers and search results mean nothing", lines[0])
	require.Empty(t, s.requests(), "no model is asked in offline mode")
}

func TestCheckStopsAtAWrongSetting(t *testing.T) {
	s := newStandIn(t)
	checkSettings(t, s, map[string]string{"EMBED_TIMEOUT": "abc"})
	opened := false
	deps := defaultCheckDeps()
	deps.openDatabase = func(context.Context, *config.Config) (setupDatabase, error) {
		opened = true
		return nil, errors.New("no")
	}
	status, lines := report(t, deps)
	require.Equal(t, 1, status)
	require.Len(t, lines, 1)
	require.Regexp(t, `^FAILED   settings   .*EMBED_TIMEOUT`, lines[0])
	require.False(t, opened)
	require.Empty(t, s.requests())
}

// The check reads the settings with the function of the server and with the same
// errors.
func TestCheckReadsTheSettingsLikeTheServer(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"a metrics address": {"METRICS_ADDR": "notanaddress"},
		"MCP without token": {"MCP_HTTP_ENABLED": "true", "SERVICE_TOKEN": ""},
		"no database":       {"DATABASE_URL": ""},
		"a rerank address":  {"RERANK_BASE_URL": "ftp://rerank.invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			checkSettings(t, s, env)
			_, serverErr := func() (fatalStage, error) { _, stage, err := loadSettings(t.Context()); return stage, err }()
			require.Error(t, serverErr)
			status, lines := report(t, testDeps(healthyDatabase()))
			require.Equal(t, 1, status)
			safe, ok := config.SafeError(serverErr)
			if ok {
				require.Equal(t, "FAILED   settings   "+safe, lines[0])
			}
			setting := regexp.MustCompile(`[A-Z][A-Z_]{3,}`).FindString(serverErr.Error())
			require.Contains(t, lines[0], setting)
		})
	}
}

// A setting that no longer has an effect gives one warning line, as it gives one log line at the
// start of the server.
func TestCheckWarnsOfRetiredSettings(t *testing.T) {
	s := newStandIn(t)
	checkSettings(t, s, map[string]string{"SYNTHESIS_CONTEXT_POLICY": "diverse", "PRESERVE_SOURCE_LINE_BOUNDARIES": "true"})
	status, lines := report(t, testDeps(healthyDatabase()))
	require.Zero(t, status)
	require.Equal(t, "ok       settings", lines[0])
	require.Regexp(t, `^warning  settings +SYNTHESIS_CONTEXT_POLICY is set but not used: .*delete the line$`, lines[1])
	require.Regexp(t, `^warning  settings +PRESERVE_SOURCE_LINE_BOUNDARIES is set but not used: .*delete the line$`, lines[2])
	require.NotContains(t, lines[1]+lines[2], "diverse")
}

func TestThousands(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 4000: "4,000", 1234567: "1,234,567", -1500: "-1,500"} {
		require.Equal(t, want, thousands(in))
	}
}

// The check has no way of its own to read a setting: the server and the check both
// call loadSettings, and nothing else in the program calls config.Load.
func TestEverySettingIsReadByOneFunction(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	calls := map[string][]string{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		require.NoError(t, parseErr)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				if call, isCall := n.(*ast.CallExpr); isCall {
					if sel, isSel := call.Fun.(*ast.SelectorExpr); isSel {
						if pkg, isIdent := sel.X.(*ast.Ident); isIdent && pkg.Name == "config" && sel.Sel.Name == "Load" {
							calls[fn.Name.Name] = append(calls[fn.Name.Name], name)
						}
						if sel.Sel.Name == "Getenv" || sel.Sel.Name == "LookupEnv" {
							if pkg, isIdent := sel.X.(*ast.Ident); isIdent && pkg.Name == "os" && name == "check.go" {
								t.Errorf("check.go reads the environment itself in %s", fn.Name.Name)
							}
						}
					}
					if ident, isIdent := call.Fun.(*ast.Ident); isIdent {
						if ident.Name == "loadSettings" {
							calls["loadSettings called from "+fn.Name.Name] = append(calls["loadSettings called from "+fn.Name.Name], name)
						}
					}
				}
				return true
			})
		}
	}
	require.Equal(t, map[string][]string{
		"loadSettings":                       {"main.go"},
		"loadSettings called from runCheck":  {"check.go"},
		"loadSettings called from runServer": {"main.go"},
	}, calls)
}

// The check writes no log, and the log of the program is the same afterwards.
func TestCheckLeavesTheLogOfTheProgramAlone(t *testing.T) {
	before := slog.Default()
	s := newStandIn(t)
	checkSettings(t, s, nil)
	status, lines := report(t, testDeps(healthyDatabase()))
	require.Zero(t, status)
	require.Equal(t, "ok       settings", lines[0])
	require.Same(t, before, slog.Default())
}

// With SYNTHESIS_MODEL=hybrid the service answers with two Bedrock models, so the
// check asks both and the line says which one it means.
func TestCheckAsksBothModelsOfTheHybridChoice(t *testing.T) {
	cfg := &config.Config{LLMProvider: "bedrock", BedrockPrimaryModel: "primary-id", BedrockFallbackModel: "fallback-id"}
	for choice, want := range map[string][]chatTarget{
		"primary":  {{"", "primary-id"}},
		"fallback": {{"", "fallback-id"}},
		"hybrid":   {{"primary model", "primary-id"}, {"fallback model", "fallback-id"}},
	} {
		cfg.SynthesisModel = choice
		require.Equal(t, want, chatTargets(cfg), choice)
	}
	cfg.SynthesisModel, cfg.BedrockFallbackModel = "hybrid", "primary-id"
	require.Len(t, chatTargets(cfg), 1, "one model is asked once")
	cfg.LLMProvider = "openai"
	cfg.OpenAIChatModel = "qwen3:4b"
	require.Equal(t, []chatTarget{{"", "qwen3:4b"}}, chatTargets(cfg))

	targets := []chatTarget{{"primary model", "a"}, {"fallback model", "b"}}
	ok, bad := checkLine{status: lineOK, text: "answers (0.4 s)"}, checkLine{status: lineFailed, text: "AWS answered ValidationException"}
	require.Equal(t, checkLine{status: lineOK, text: "primary model: answers (0.4 s); fallback model: answers (0.4 s)"}, mergeChat(targets, []checkLine{ok, ok}))
	require.Equal(t, checkLine{status: lineFailed, text: "primary model: answers (0.4 s); fallback model: AWS answered ValidationException"}, mergeChat(targets, []checkLine{ok, bad}))
	warn := checkLine{status: lineWarning, text: "slow"}
	require.Equal(t, lineFailed, mergeChat(targets, []checkLine{warn, bad}).status)
	require.Equal(t, lineWarning, mergeChat(targets, []checkLine{ok, warn}).status)
}
