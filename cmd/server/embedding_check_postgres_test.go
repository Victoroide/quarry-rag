package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const embeddingCheckChild = "QUARRY_TEST_EMBEDDING_CHECK_CHILD"

// modelServer is an OpenAI-compatible server whose model can be exchanged.
type modelServer struct {
	model atomic.Value // The name of the model that answers; "" means not available.
	calls atomic.Int64
}

func (s *modelServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Input string `json:"input"`
	}
	if r.URL.Path != "/v1/embeddings" || json.NewDecoder(r.Body).Decode(&request) != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	s.calls.Add(1)
	model, _ := s.model.Load().(string)
	if model == "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": modelVector(model, request.Input, 0.1)}}})
}

// serverProcess is the server program with the environment of the test.
type serverProcess struct {
	cmd    *exec.Cmd
	stderr *syncBuffer
}

func startServerProcess(t *testing.T) *serverProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	t.Cleanup(cancel)
	p := &serverProcess{cmd: testBinaryCommand(ctx, t, "TestServerComparesTheModelWithPostgresVectors"), stderr: &syncBuffer{}}
	p.cmd.Env = append(os.Environ(), embeddingCheckChild+"=1")
	p.cmd.Stderr = p.stderr
	require.NoError(t, p.cmd.Start())
	return p
}

// exit waits for the end and returns the exit status and the last error line.
func (p *serverProcess) exit() (status int, message string) {
	_ = p.cmd.Wait()
	for _, line := range p.lines() {
		if text, ok := strings.CutPrefix(line.Msg, "server error: "); ok {
			message = text
		}
	}
	return p.cmd.ProcessState.ExitCode(), message
}

func (p *serverProcess) lines() []logLine {
	var out []logLine
	for text := range strings.Lines(p.stderr.String()) {
		var line logLine
		if json.Unmarshal([]byte(text), &line) == nil {
			out = append(out, line)
		}
	}
	return out
}

// checkLines returns the levels of the lines about the embedding model.
func (p *serverProcess) checkLines() []string {
	out := []string{}
	for _, line := range p.lines() {
		if strings.Contains(line.Msg, "embedding model") && !strings.HasPrefix(line.Msg, "server error: ") {
			out = append(out, line.Level)
		}
	}
	return out
}

func TestServerComparesTheModelWithPostgresVectors(t *testing.T) {
	if os.Getenv(embeddingCheckChild) == "1" {
		embeddingCheckInterval = 50 * time.Millisecond
		startWithoutArguments()
		os.Exit(0)
	}
	configureFatalStartupTest(t)
	dsn := pgtest.StartVector(t)
	model := &modelServer{}
	provider := httptest.NewServer(model)
	t.Cleanup(provider.Close)
	addr, port := freeAddr(t)
	for key, value := range map[string]string{
		"DATABASE_URL": dsn, "OPENAI_BASE_URL": provider.URL + "/v1", "EMBEDDING_DIMENSIONS": fmt.Sprint(testDimensions),
		"SERVER_HOST": "127.0.0.1", "SERVER_PORT": port, "SHUTDOWN_DRAIN_DELAY": "0s", "INGEST_POLL_INTERVAL": "100ms", "LOG_LEVEL": "info",
	} {
		t.Setenv(key, value)
	}

	pg, err := pgstore.NewClient(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(pg.Pool.Close)
	require.NoError(t, pg.RunMigrations(t.Context()))
	vectors, err := pgstore.NewVectorStore(t.Context(), pg, testDimensions)
	require.NoError(t, err)
	document := domain.DocumentID(uuid.NewString())
	require.NoError(t, pg.InsertDocument(t.Context(), domain.Document{ID: document, Content: "stored", Fingerprint: "stored"}))
	var chunks []domain.Chunk
	for i := range 8 {
		text := fmt.Sprintf("stored text %d", i)
		chunks = append(chunks, domain.Chunk{ID: domain.ChunkID(fmt.Sprintf("%x", i)), DocumentID: document, Index: i, Text: text, Embedding: modelVector("old", text, 0), Metadata: map[string]any{}})
	}
	require.NoError(t, vectors.Upsert(t.Context(), "", chunks))
	waiting := domain.DocumentID(uuid.NewString())
	require.NoError(t, pg.InsertDocument(t.Context(), domain.Document{ID: waiting, Content: "waiting", Fingerprint: "waiting"}))
	_, err = pg.Pool.Exec(t.Context(), `UPDATE documents SET status='processing' WHERE id=$1`, waiting)
	require.NoError(t, err)
	_, err = pg.Pool.Exec(t.Context(), `INSERT INTO ingest_jobs(document_id) VALUES($1) ON CONFLICT DO NOTHING`, waiting)
	require.NoError(t, err)
	tables := func() (state string) {
		t.Helper()
		require.NoError(t, pg.Pool.QueryRow(t.Context(), `SELECT (SELECT jsonb_agg(d ORDER BY d.id) FROM documents d)::text || (SELECT jsonb_agg(j) FROM ingest_jobs j)::text`).Scan(&state))
		return state
	}
	const refusal = `^startup: embedding model: the configured embedding model did not write the stored vectors: 5 of 5 sampled chunks differ \(highest similarity 0\.\d\d, the same model gives about 1\)\. Configure the model that wrote them, or change the model with a reindex$`

	for _, mode := range []string{"grants", "service"} {
		t.Run("another model in "+mode+" mode", func(t *testing.T) {
			t.Setenv("AUTHZ_MODE", mode)
			// A server that got as far as its port would report that it is taken.
			held, listenErr := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
			require.NoError(t, listenErr)
			defer func() { require.NoError(t, held.Close()) }()
			before := tables()
			model.model.Store("new")
			model.calls.Store(0)
			p := startServerProcess(t)
			status, message := p.exit()
			require.Equal(t, 1, status, p.stderr.String())
			require.Regexp(t, refusal, message)
			require.EqualValues(t, 5, model.calls.Load())
			require.Equal(t, before, tables())
		})
	}

	t.Setenv("AUTHZ_MODE", "service")
	ready := func(t *testing.T) {
		t.Helper()
		require.Eventually(t, func() bool { return getStatus(t, addr, "/readyz") == http.StatusOK }, 30*time.Second, 20*time.Millisecond)
	}
	stop := func(t *testing.T, p *serverProcess) {
		t.Helper()
		require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
		status, _ := p.exit()
		require.Zero(t, status, p.stderr.String())
	}

	t.Run("a wrong model after the start", func(t *testing.T) {
		model.model.Store("")
		p := startServerProcess(t)
		ready(t)
		require.Equal(t, []string{"WARN"}, p.checkLines())
		model.model.Store("new")
		status, message := p.exit()
		require.Equal(t, 1, status, p.stderr.String())
		require.Regexp(t, refusal, message)
	})
	_, err = pg.Pool.Exec(t.Context(), `DELETE FROM documents WHERE id=$1`, waiting)
	require.NoError(t, err)

	t.Run("the right model after the start", func(t *testing.T) {
		model.model.Store("")
		p := startServerProcess(t)
		ready(t)
		model.model.Store("old")
		require.Eventually(t, func() bool { return len(p.checkLines()) == 2 }, 10*time.Second, 10*time.Millisecond)
		stop(t, p)
		require.Equal(t, []string{"WARN", "INFO"}, p.checkLines())
	})

	t.Run("the same model under another name", func(t *testing.T) {
		t.Setenv("OPENAI_EMBEDDING_MODEL", "renamed")
		model.model.Store("old")
		model.calls.Store(0)
		p := startServerProcess(t)
		ready(t)
		stop(t, p)
		require.Equal(t, []string{"INFO"}, p.checkLines())
		require.EqualValues(t, 5, model.calls.Load())
	})

	t.Run("the vectors hold a name", func(t *testing.T) {
		store := func(name string) {
			t.Helper()
			for i := range chunks {
				chunks[i].Embedding = modelVector("old", domain.EmbeddingInput(name, chunks[i].Text), 0)
			}
			require.NoError(t, vectors.Upsert(t.Context(), "", chunks))
			_, storeErr := pg.Pool.Exec(t.Context(), `UPDATE documents SET embedded_name=NULLIF($2,'') WHERE id=$1`, document, name)
			require.NoError(t, storeErr)
		}
		store("pump-7\nManual")
		defer store("")
		model.model.Store("old")
		p := startServerProcess(t)
		ready(t)
		stop(t, p)
		require.Equal(t, []string{"INFO"}, p.checkLines())
	})

	t.Run("the check is off", func(t *testing.T) {
		t.Setenv("EMBEDDING_MODEL_CHECK", "false")
		model.model.Store("new")
		model.calls.Store(0)
		p := startServerProcess(t)
		ready(t)
		stop(t, p)
		require.Empty(t, p.checkLines())
		require.Zero(t, model.calls.Load())
	})

	t.Run("a recorded profile", func(t *testing.T) {
		t.Setenv("EMBEDDING_MODEL_REVISION", "1")
		t.Setenv("EXTRACTION_CHUNK_VERSION", "chunk-1")
		cfg, err := config.Load()
		require.NoError(t, err)
		_, err = pg.RegisterGeneration(t.Context(), pgstore.Generation{Name: domain.LegacyGeneration, Store: "postgres", Target: "chunk_vectors", Profile: cfg.EmbeddingSettings(), Origin: pgstore.OriginAttested})
		require.NoError(t, err)
		t.Setenv("OPENAI_EMBEDDING_MODEL", "other")
		// Grants mode names the setting without its values.
		for mode, differs := range map[string]string{
			"grants":  "OPENAI_EMBEDDING_MODEL",
			"service": fmt.Sprintf("OPENAI_EMBEDDING_MODEL (recorded %q, configured %q)", cfg.OpenAIEmbeddingModel, "other"),
		} {
			t.Setenv("AUTHZ_MODE", mode)
			model.calls.Store(0)
			status, message := startServerProcess(t).exit()
			require.Equal(t, 1, status)
			require.Equal(t, `startup: vector generation: the settings differ from the profile recorded for generation "legacy": `+differs+`. Configure the recorded values, or reindex to change them`, message)
			require.Zero(t, model.calls.Load())
		}
	})
}
