package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/stretchr/testify/require"
)

// startService runs the real router and worker with a database of its own.
func startService(t *testing.T, activeDeletion bool, change ...func(*api.RouterDeps)) string {
	t.Helper()
	db, err := pgstore.NewClient(t.Context(), pgtest.Start(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(context.Background())) })
	require.NoError(t, db.RunMigrations(t.Context()))
	if activeDeletion {
		_, err = db.ActivateDeletion(t.Context())
		require.NoError(t, err)
	}
	vectors, emb := memory.NewFakeVectorStore(), embedder.NewFakeEmbedder(8)
	w := worker.New(db, []pipeline.Stage{
		pipeline.NewChunkStage(chunker.NewChunker(128, 16)), pipeline.NewEmbedStage(emb, 1), pipeline.NewPersistStage(vectors),
	}, vectors, worker.Options{Workers: 2, Owner: "folder", PollInterval: 10 * time.Millisecond})
	w.Start(t.Context())
	t.Cleanup(w.Shutdown)
	cfg := &config.Config{
		ServiceTokens: []string{testToken}, IngestContentDedup: domain.ContentDedupCollection, FakeMode: true,
		MaxUploadBytes: 1 << 20, MaxChunksPerQuery: 10, WorkerQueueSize: 100, ExtractConcurrency: 1, ExtractQueueTimeout: 5 * time.Second,
	}
	deps := &api.RouterDeps{
		Config: cfg, VectorStore: vectors, ChunkStore: db, PineconeDriver: vectors, PGPool: db.Pool, Worker: w,
		Retriever: retriever.NewRetriever(vectors, emb, 0, 10), Ambassador: llm.NewAmbassador(cfg),
	}
	for _, apply := range change {
		apply(deps)
	}
	server := httptest.NewServer(api.NewRouter(deps))
	t.Cleanup(server.Close)
	return server.URL
}

func TestFolderThroughPostgres(t *testing.T) {
	for name, active := range map[string]bool{"inactive deletion mode": false, "active deletion mode": true} {
		t.Run(name, func(t *testing.T) {
			address := startService(t, active)
			command := func(args ...string) result {
				t.Helper()
				env := map[string]string{"QUARRY_URL": address, "QUARRY_SERVICE_TOKEN": testToken}
				var stdout, stderr bytes.Buffer
				code := run(t.Context(), args, environment{
					getenv: func(name string) string { return env[name] }, stdout: &stdout, stderr: &stderr,
					pause: func(ctx context.Context, _ time.Duration) error { return pause(ctx, 10*time.Millisecond) },
				})
				return result{code, stdout.String(), stderr.String()}
			}
			service, err := client.New(address, client.WithServiceToken(testToken))
			require.NoError(t, err)
			list := func() map[string]string {
				t.Helper()
				page, listErr := service.ListDocuments(t.Context(), client.ListOptions{IncludeMetadata: true})
				require.NoError(t, listErr)
				found := map[string]string{}
				for i := range page.Documents {
					d := &page.Documents[i]
					require.Equal(t, statusCompleted, d.Status)
					path := "by hand"
					if m, ok := d.Metadata[markField].(map[string]any); ok {
						path, _ = m["path"].(string)
					}
					require.NotContains(t, found, path, "each file has one document")
					found[path] = d.ID
				}
				return found
			}

			dir := t.TempDir()
			got := command("init", "--collection", " Cafe\u0301 ", "--doc-type", "guide", dir)
			require.Equal(t, exitInStep, got.code, got.stderr)
			writeFile(t, dir, "a.md", "The first text of file a.")
			writeFile(t, dir, "b.md", "The text of file b.")
			writeFile(t, dir, "sub/same & <b>.md", "The first text of file a.")
			require.Equal(t, exitDifferent, command("plan", dir).code)
			got = command("apply", dir)
			require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
			first := list()
			require.Len(t, first, 3)
			require.Equal(t, exitInStep, command("plan", dir).code)

			_, err = service.Ingest(t.Context(), client.IngestRequest{Content: "A text by hand.", Collection: "Caf\u00e9"})
			require.NoError(t, err)
			writeFile(t, dir, "a.md", "The second text of file a.")
			require.NoError(t, os.Rename(filepath.Join(dir, "b.md"), filepath.Join(dir, "c.md")))
			got = command("apply", dir)
			require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
			require.Eventually(t, func() bool {
				page, listErr := service.ListDocuments(t.Context(), client.ListOptions{})
				return listErr == nil && len(page.Documents) == 4 && page.Documents[0].Status == statusCompleted
			}, 10*time.Second, 20*time.Millisecond)
			second := list()
			require.Len(t, second, 4)
			require.NotEqual(t, first["a.md"], second["a.md"])
			require.Contains(t, second, "c.md")
			require.Contains(t, second, "by hand")
			require.Equal(t, first["sub/same & <b>.md"], second["sub/same & <b>.md"])

			// The first content comes back under the ID that its deletion freed.
			writeFile(t, dir, "a.md", "The first text of file a.")
			got = command("apply", dir)
			require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
			require.Equal(t, first["a.md"], list()["a.md"])

			// Numbers come back from the database in another form.
			metadata := func(path string) map[string]any {
				t.Helper()
				d, getErr := service.GetDocumentWithOptions(t.Context(), list()[path], client.DocumentOptions{IncludeMetadata: true})
				require.NoError(t, getErr)
				delete(d.Metadata, markField)
				return d.Metadata
			}
			setMetadata(t, dir, map[string]any{"draft": true, "size": json.Number("1.50E3"), "list": []any{json.Number("-0"), nil}})
			got = command("apply", dir)
			require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
			require.Contains(t, got.stdout, "metadata a.md (set draft, list, size; ")
			require.Equal(t, exitInStep, command("plan", dir).code, "equal numbers are no difference")
			_, err = service.UpdateDocument(t.Context(), list()["a.md"], client.DocumentChangeRequest{SetMetadata: map[string]any{"by_hand": "stays"}, RemoveMetadata: []string{markField}})
			require.NoError(t, err)
			setMetadata(t, dir, map[string]any{"size": json.Number("1.50E3")})
			got = command("apply", dir)
			require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
			require.Contains(t, got.stdout, "upload   a.md (wrote folder_sync again; "+first["a.md"]+")")
			require.Equal(t, map[string]any{"doc_type": "guide", "source_file": "c.md", "size": 1500.0}, metadata("c.md"))
			require.Equal(t, "stays", metadata("a.md")["by_hand"])
			require.Equal(t, exitInStep, command("plan", dir).code)

			require.NoError(t, os.Remove(filepath.Join(dir, "c.md")))
			got = command("apply", dir)
			require.Equal(t, exitDifferent, got.code)
			require.Contains(t, got.stdout, "keep     c.md (removed; needs --delete-up-to 1; ")
			require.Contains(t, list(), "c.md")
			got = command("apply", "--delete-up-to", "1", dir)
			require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
			require.NotContains(t, list(), "c.md")
			require.Contains(t, list(), "by hand")
		})
	}
}

// A table that an older service stored as plain text becomes a table with the next apply.
func TestTableStoredAsTextIsReplacedThroughPostgres(t *testing.T) {
	var deps *api.RouterDeps
	env := map[string]string{"QUARRY_URL": startService(t, true, func(d *api.RouterDeps) { deps = d }), "QUARRY_SERVICE_TOKEN": testToken}
	command := func(args ...string) result {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), args, environment{
			getenv: func(name string) string { return env[name] }, stdout: &stdout, stderr: &stderr,
			pause: func(ctx context.Context, _ time.Duration) error { return pause(ctx, 10*time.Millisecond) },
		})
		return result{code, stdout.String(), stderr.String()}
	}
	const table = "Article;Price\nA17;16,50\n"
	dir := preparedFolder(t)
	writeFile(t, dir, "prices.csv", table)
	m := mark{Folder: testFolder, Path: "prices.csv", SHA256: digestOf([]byte(table))}
	service, err := client.New(env["QUARRY_URL"], client.WithServiceToken(testToken))
	require.NoError(t, err)
	old := m.documentID("handbook", "document").String()
	_, err = service.IngestFile(t.Context(), client.FileUpload{
		Reader: strings.NewReader(table), Filename: "prices.txt", Collection: "handbook", DocumentID: old, Metadata: map[string]any{markField: m},
	})
	require.NoError(t, err)
	_, err = deps.PGPool.Exec(t.Context(), `UPDATE documents SET file_name='prices.csv' WHERE id=$1`, old)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		d, getErr := service.GetDocument(t.Context(), old)
		return getErr == nil && d.Status == statusCompleted
	}, 10*time.Second, 20*time.Millisecond)

	got := command("apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Contains(t, got.stdout, "1 replace, 1 delete")
	page, err := service.ListDocuments(t.Context(), client.ListOptions{})
	require.NoError(t, err)
	require.Len(t, page.Documents, 1)
	require.Equal(t, new(typeOfTables), page.Documents[0].FileType)
	require.Contains(t, command("apply", dir).stdout, "1 unchanged, ")
}
