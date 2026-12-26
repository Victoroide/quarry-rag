package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

const dimensions = 4

// textEmbedder gives every text a vector of its own.
var textEmbedder = embedderFunc(func(_ context.Context, text string) ([]float32, error) {
	sum := sha256.Sum256([]byte(text))
	vector := make([]float32, dimensions)
	for i := range vector {
		vector[i] = 0.1 + float32(binary.BigEndian.Uint32(sum[i*4:]))/float32(1<<32)
	}
	return vector, nil
})

func connectText(context.Context, *config.Config) (domain.EmbeddingProvider, error) {
	return textEmbedder, nil
}

func serverConfig(size, overlap int) *config.Config {
	return &config.Config{
		VectorStore: "postgres", AuthzMode: config.AuthzModeService, EmbedConcurrency: 4,
		EmbeddingProvider: domain.EmbeddingProviderOpenAI, OpenAIEmbeddingModel: "model", EmbeddingModelRevision: "1", EmbeddingDimensions: dimensions,
		ExtractionChunkVersion: "1", ChunkTokenSize: size, ChunkOverlap: overlap,
	}
}

func recutOptions(cfg *config.Config) options {
	return options{Apply: true, Size: cfg.ChunkTokenSize, Overlap: cfg.ChunkOverlap, MaxDocuments: 1000, MaxEmbedCalls: 10000}
}

// openStore prepares the database as a server start does.
func openStore(t *testing.T) *pgstore.Client {
	t.Helper()
	pg, err := pgstore.NewClient(t.Context(), pgtest.StartVector(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close(context.Background())) })
	require.NoError(t, pg.RunMigrations(t.Context()))
	vectors, err := pgstore.NewVectorStore(t.Context(), pg, dimensions)
	require.NoError(t, err)
	vectors.RouteCompletion()
	cfg := serverConfig(512, 0)
	store, target := cfg.VectorTarget()
	require.NoError(t, pg.PinVectorGeneration(t.Context(), cfg.ActiveVectorGeneration(), store, target, "", cfg.EmbeddingSettings()))
	return pg
}

type upload struct {
	id       string
	text     string
	fileName string
	fileType string
	pages    []domain.PDFPageResult
	owner    *domain.OwnerBinding
}

// ingest stores a document through the stages of the worker.
func ingest(ctx context.Context, t *testing.T, pg *pgstore.Client, cfg *config.Config, u upload) {
	t.Helper()
	req := domain.AcceptRequest{
		Document:    domain.Document{ID: domain.DocumentID(u.id), Content: u.text, Metadata: map[string]any{"team": "a"}},
		Fingerprint: chunker.ScopedFingerprint("manuals", u.text), DocType: "manual", Collection: "manuals", CallerSupplied: true, MaxPending: 100, Owner: u.owner,
	}
	if u.owner != nil {
		req.ContentDedup, req.CallerSupplied = domain.ContentDedupOff, false
	}
	accepted, err := pg.AcceptDocument(ctx, req)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
	job, err := pg.ClaimJob(ctx, "recut-test", time.Minute, 3)
	require.NoError(t, err)
	require.NotNil(t, job)
	ic := pipeline.NewIngestContext(job.Document.ID, job.Document.Content, job.Document.Metadata)
	ic.LayoutSections = domain.LayoutSections(u.pages)
	if u.fileType != "" {
		ic.FileType = &u.fileType
	}
	if u.fileName != "" {
		ic.FileName = &u.fileName
	}
	_, err = pipeline.RunIngestionPipeline(ctx, ic, []pipeline.Stage{pipeline.NewConfiguredChunkStage(cfg), pipeline.NewEmbedStage(textEmbedder, 4)})
	require.NoError(t, err)
	job.Document.EmbeddedName = ic.EmbeddedName
	done, err := pg.CompleteJob(ctx, *job, ic.Chunks, domain.IndexObservation{})
	require.NoError(t, err)
	require.True(t, done)
	_, err = pg.Pool.Exec(ctx, `UPDATE documents SET file_type=NULLIF($2,''),file_name=NULLIF($3,'') WHERE id=$1`, u.id, u.fileType, u.fileName)
	require.NoError(t, err)
	if u.pages != nil {
		pages, marshalErr := json.Marshal(u.pages)
		require.NoError(t, marshalErr)
		_, err = pg.Pool.Exec(ctx, `INSERT INTO document_pdf_extractions(document_id,profile,manifest,coverage,page_results) VALUES($1,$2,'{}','complete',$3)`,
			u.id, domain.LayoutPDFProfile, pages)
		require.NoError(t, err)
	}
}

// storedRows returns all that an upload stores for the chunks of a document.
func storedRows(ctx context.Context, t *testing.T, pg *pgstore.Client, id string) (count int, rows string) {
	t.Helper()
	require.NoError(t, pg.Pool.QueryRow(ctx, `SELECT count(*),string_agg((to_jsonb(c)-'created_at')::text||(to_jsonb(v))::text,E'\n' ORDER BY c.chunk_index)
		FROM chunks c JOIN chunk_vectors v ON v.chunk_id=replace(c.id::text,'-','') WHERE c.document_id=$1`, id).Scan(&count, &rows))
	var vectors int
	require.NoError(t, pg.Pool.QueryRow(ctx, `SELECT count(*) FROM chunk_vectors WHERE document_id=$1`, id).Scan(&vectors))
	require.Equal(t, count, vectors)
	return count, rows
}

func runCommand(ctx context.Context, t *testing.T, cfg *config.Config, pg *pgstore.Client, opts options) (report, error) {
	t.Helper()
	var out bytes.Buffer
	err := execute(ctx, cfg, pg, opts, providers{embedder: connectText}, &out)
	var rep report
	if out.Len() > 0 {
		require.NoError(t, json.Unmarshal(out.Bytes(), &rep), out.String())
	}
	return rep, err
}

func layoutPages() []domain.PDFPageResult {
	pages := []domain.PDFPageResult{{Number: 1, State: "complete"}, {Number: 2, State: "complete"}}
	for i := range 12 {
		pages[0].Sections = append(pages[0].Sections, domain.LayoutSection{Page: 1, Text: fmt.Sprintf("Paragraph %d of the first page explains the table on the next page.", i)})
		pages[1].Sections = append(pages[1].Sections, domain.LayoutSection{Page: 2, TableID: "p2-t1", RowID: fmt.Sprintf("p2-t1-r%d", i+1), Text: fmt.Sprintf("Product: valve %d; Net price: %d; Delivery days: %d", i, i*3, i%5)})
	}
	return pages
}

func TestCommandGivesTheChunksOfANewUpload(t *testing.T) {
	pg, ctx := openStore(t), t.Context()
	table := "| Product | Net price | Days |\n|---|---|---|\n" + strings.Repeat("| Valve | 14 | 21 |\n", 60)
	uploads := []upload{
		{text: article("a text sent as JSON", 40)},
		{fileType: "text", text: "# Prices\n\nThe list of this year.\n\n" + table + "\n\nPrices without tax.\n"},
		{fileType: "docx", text: "Article\tAmount\tPrice\nScrew\t\t15\nNut\t1\t2\n\n" + article("a Word file", 40)},
		{fileType: "pdf", text: "de-\ntected text\n" + article("a scan", 40)},
		{fileType: "pdf", text: article("a layout PDF", 10), pages: layoutPages()},
		{fileType: "pptx", text: strings.Join([]string{"", "Opening hours", "", article("a slide", 40), "Next\nsteps", "Thanks"}, domain.SlideBreak)},
		{fileType: "csv", text: "Article\tNet price\tNote\n" + strings.Repeat("A17\t16,50\t\"two\nlines\"\n", 90) + "A18\t1\t" + strings.Repeat("word ", 400) + "end"},
	}
	before := serverConfig(120, 10)
	for i := range uploads {
		uploads[i].id = uuid.NewString()
		ingest(ctx, t, pg, before, uploads[i])
	}
	profile := testutil.OpenAIProfile(t, "../../internal/embeddinginput/testdata/cl100k_base.tiktoken.gz", 25)
	for name, cfg := range map[string]*config.Config{"smaller chunks": serverConfig(40, 5), "larger chunks": serverConfig(300, 0)} {
		if name == "larger chunks" {
			cfg.EmbeddingInputProfile = profile
		}
		rep, err := runCommand(ctx, t, cfg, pg, recutOptions(cfg))
		require.NoError(t, err, name)
		require.True(t, rep.Complete, "%s: %+v", name, rep)
		require.Equal(t, len(uploads), rep.Cut)
		again, err := runCommand(ctx, t, cfg, pg, recutOptions(cfg))
		require.NoError(t, err)
		require.Equal(t, len(uploads), again.Equal)
		require.Zero(t, again.EmbeddingCalls)

		total := 0
		for _, u := range uploads {
			count, rows := storedRows(ctx, t, pg, u.id)
			total += count
			require.NoError(t, pg.DeleteDocument(ctx, domain.DocumentID(u.id)))
			ingest(ctx, t, pg, cfg, u)
			_, fresh := storedRows(ctx, t, pg, u.id)
			require.Equal(t, fresh, rows, "%s, %q", name, u.fileType)
		}
		require.Equal(t, total, rep.ChunksAfter)
	}
}

// TestCommandStoresTheWordsWithTheKeywordSearch cuts a document that has no words yet.
func TestCommandStoresTheWordsWithTheKeywordSearch(t *testing.T) {
	pg, ctx := openStore(t), t.Context()
	words, err := pg.ChunkWords(domain.LegacyGeneration)
	require.NoError(t, err)
	require.NoError(t, words.Create(ctx))
	ingest(ctx, t, pg, serverConfig(120, 0), upload{id: uuid.NewString(), text: article("valves", 40)})
	for _, on := range []bool{false, true} {
		cfg := serverConfig(60, 0)
		if on {
			cfg = serverConfig(40, 0)
		}
		cfg.KeywordSearch = on
		rep, runErr := runCommand(ctx, t, cfg, pg, recutOptions(cfg))
		require.NoError(t, runErr)
		require.Equal(t, 1, rep.Cut)
		state, stateErr := words.State(ctx)
		require.NoError(t, stateErr)
		require.Positive(t, state.Chunks)
		if on {
			require.Zero(t, state.Missing)
		} else {
			require.Equal(t, state.Chunks, state.Missing)
		}
	}
}

// TestCommandBringsOutdatedDocumentsUpToDate stores documents of earlier rules. One that only the splitting made
// outdated leaves the list, without a request when its chunks stay the same. One with an older text stays in it.
func TestCommandBringsOutdatedDocumentsUpToDate(t *testing.T) {
	pg, ctx := openStore(t), t.Context()
	text, word := extractor.CurrentRules(extractor.FileTypeText), extractor.CurrentRules(extractor.FileTypeDOCX)
	size, other := serverConfig(40, 0), serverConfig(120, 0)
	var ids []string
	store := func(cfg *config.Config, fileType string, textVersion, version *int) {
		id := fmt.Sprintf("10000000-0000-4000-8000-%012d", len(ids))
		ids = append(ids, id)
		ingest(ctx, t, pg, cfg, upload{id: id, fileType: fileType, text: article(id, 20)})
		_, err := pg.Pool.Exec(ctx, `UPDATE documents SET text_extraction_version=$2,extraction_version=$3 WHERE id=$1`, id, textVersion, version)
		require.NoError(t, err)
	}
	store(size, "text", &text.Text, new(text.Version-1))
	store(other, "text", &text.Text, new(text.Version-1))
	store(size, "docx", new(word.Text-1), new(word.Text-1))
	store(other, "docx", nil, nil)
	store(size, "text", &text.Version, &text.Version)
	outdated := func() (listed []string) {
		require.NoError(t, pg.WithDocumentExtraction().StreamDocuments(ctx, func(doc domain.DocumentSummary) error {
			if doc.Extraction.Outdated {
				listed = append(listed, doc.ID)
			}
			return nil
		}))
		return listed
	}
	require.Equal(t, ids[:4], outdated())

	preview, err := runCommand(ctx, t, size, pg, options{MaxDocuments: 10, Outdated: true})
	require.NoError(t, err)
	require.Equal(t, []int{4, 2, 2, 1, 2}, []int{preview.Scanned, preview.Equal, preview.Cut, preview.Renumbered, preview.TextOutdated})
	require.Equal(t, ids[:4], outdated())

	opts := recutOptions(size)
	opts.Outdated = true
	rep, err := runCommand(ctx, t, size, pg, opts)
	require.NoError(t, err)
	require.Equal(t, []int{4, 2, 2, 1, 2}, []int{rep.Scanned, rep.Equal, rep.Cut, rep.Renumbered, rep.TextOutdated})
	require.Equal(t, preview.EmbeddingCalls, rep.EmbeddingCalls)
	require.True(t, rep.Complete)
	require.Equal(t, ids[2:4], outdated())

	opts.MaxEmbedCalls = 0
	again, err := runCommand(ctx, t, size, pg, opts)
	require.NoError(t, err)
	require.Equal(t, []int{2, 2, 0, 0, 2}, []int{again.Scanned, again.Equal, again.Cut, again.Renumbered, again.TextOutdated})
	require.True(t, again.Complete)
}

// TestCommandPutsTheNamesIn gives stored documents the vectors, IDs and names of new uploads.
func TestCommandPutsTheNamesIn(t *testing.T) {
	pg, ctx := openStore(t), t.Context()
	uploads := []upload{
		{text: article("a text sent as JSON", 20)},
		{fileType: "docx", fileName: "Pump KX-200.docx", text: "Operating manual\n\n" + article("a Word file", 20)},
		{fileType: "pdf", fileName: "layout.pdf", text: article("a layout PDF", 10), pages: layoutPages()},
		{fileType: "csv", fileName: "prices.csv", text: "Article\tNet price\n" + strings.Repeat("A17\t16,50\n", 40)},
		{fileType: "text", fileName: "old prices.csv", text: "Article;Net price\n" + strings.Repeat("A17;16,50\n", 40)},
	}
	before, named := serverConfig(40, 5), serverConfig(40, 5)
	named.EmbeddingContext = config.EmbeddingContextName
	for i := range uploads {
		uploads[i].id = uuid.NewString()
		ingest(ctx, t, pg, before, uploads[i])
	}
	opts := recutOptions(named)
	opts.Context = config.EmbeddingContextName
	rep, err := runCommand(ctx, t, named, pg, opts)
	require.NoError(t, err)
	require.True(t, rep.Complete, "%+v", rep)
	require.Equal(t, []int{len(uploads), len(uploads), 0}, []int{rep.Cut, rep.NamesChanged, rep.Reused})
	require.EqualValues(t, rep.ChunksAfter, rep.EmbeddingCalls)
	again, err := runCommand(ctx, t, named, pg, recutOptions(named))
	require.NoError(t, err)
	require.Equal(t, len(uploads), again.Equal)
	require.Zero(t, again.EmbeddingCalls)

	for _, u := range uploads {
		_, rows := storedRows(ctx, t, pg, u.id)
		stored, loadErr := pg.LoadStoredDocument(ctx, u.id)
		require.NoError(t, loadErr)
		require.NoError(t, pg.DeleteDocument(ctx, domain.DocumentID(u.id)))
		ingest(ctx, t, pg, named, u)
		_, fresh := storedRows(ctx, t, pg, u.id)
		require.Equal(t, fresh, rows, u.fileName)
		uploaded, loadErr := pg.LoadStoredDocument(ctx, u.id)
		require.NoError(t, loadErr)
		require.NotEmpty(t, stored.EmbeddedName)
		require.Equal(t, uploaded.EmbeddedName, stored.EmbeddedName)
	}
}

// TestCommandTakesTheNamesOut leaves what an upload without names stores.
func TestCommandTakesTheNamesOut(t *testing.T) {
	pg, ctx := openStore(t), t.Context()
	cfg := serverConfig(40, 0)
	id := uuid.NewString()
	ingest(ctx, t, pg, cfg, upload{id: id, text: article("a", 20)})
	count, plain := storedRows(ctx, t, pg, id)
	doc, err := pg.LoadStoredDocument(ctx, id)
	require.NoError(t, err)
	chunker.NameChunks(doc.Chunks, "pump-7")
	for i := range doc.Chunks {
		doc.Chunks[i].Embedding, err = textEmbedder.Embed(ctx, domain.EmbeddingInput("pump-7", doc.Chunks[i].Text))
		require.NoError(t, err)
	}
	exchanged, err := pg.ExchangeChunks(ctx, doc, "pump-7", doc.Chunks)
	require.NoError(t, err)
	require.True(t, exchanged)
	_, named := storedRows(ctx, t, pg, id)
	require.NotEqual(t, plain, named)

	stopped, err := runCommand(ctx, t, cfg, pg, recutOptions(cfg))
	require.ErrorIs(t, err, errNameChange)
	require.Equal(t, stoppedName, stopped.Stopped)
	require.Equal(t, config.EmbeddingContextNone, stopped.Settings.Context)
	_, unchanged := storedRows(ctx, t, pg, id)
	require.Equal(t, named, unchanged)

	opts := recutOptions(cfg)
	opts.Context = config.EmbeddingContextNone
	rep, err := runCommand(ctx, t, cfg, pg, opts)
	require.NoError(t, err)
	require.Equal(t, []int{1, 1, 0}, []int{rep.Cut, rep.NamesChanged, rep.Reused})
	require.EqualValues(t, count, rep.EmbeddingCalls)
	require.True(t, rep.Complete)
	doc, err = pg.LoadStoredDocument(ctx, id)
	require.NoError(t, err)
	require.Empty(t, doc.EmbeddedName)
	_, rows := storedRows(ctx, t, pg, id)
	require.Equal(t, plain, rows)
	again, err := runCommand(ctx, t, cfg, pg, recutOptions(cfg))
	require.NoError(t, err)
	require.Equal(t, 1, again.Equal)
}

func TestCommandRefusesAnUnfitStore(t *testing.T) {
	pg, ctx := openStore(t), t.Context()
	cfg := serverConfig(40, 0)
	u := upload{id: uuid.NewString(), text: article("a", 40)}
	ingest(ctx, t, pg, serverConfig(120, 0), u)
	_, stored := storedRows(ctx, t, pg, u.id)
	profile := cfg.EmbeddingSettings()
	register := func(name string) {
		_, err := pg.RegisterGeneration(ctx, pgstore.Generation{Name: name, Store: "postgres", Target: domain.VectorTable(name), Profile: profile, Origin: pgstore.OriginRecorded})
		require.NoError(t, err)
	}
	register("next")
	_, err := runCommand(ctx, t, cfg, pg, recutOptions(cfg))
	require.ErrorContains(t, err, "the vector index next is staged")
	preview, err := runCommand(ctx, t, cfg, pg, options{MaxDocuments: 10})
	require.NoError(t, err)
	require.Equal(t, []string{"next"}, preview.Staged)
	require.Equal(t, 1, preview.Cut)
	_, unchanged := storedRows(ctx, t, pg, u.id)
	require.Equal(t, stored, unchanged)

	opts := recutOptions(cfg)
	opts.AllowStaged = true
	rep, err := runCommand(ctx, t, cfg, pg, opts)
	require.NoError(t, err)
	require.True(t, rep.Complete)
	_, err = pg.Pool.Exec(ctx, `UPDATE vector_generations SET state='retired',ever_active=TRUE WHERE name='next'`)
	require.NoError(t, err)
	rep, err = runCommand(ctx, t, cfg, pg, recutOptions(cfg))
	require.NoError(t, err)
	require.Equal(t, []string{"next"}, rep.Retired)

	_, err = pg.Pool.Exec(ctx, `UPDATE grant_catalog_corpus_mode SET authz_mode='grants'`)
	require.NoError(t, err)
	smaller := serverConfig(20, 0)
	rep, err = runCommand(ctx, t, smaller, pg, recutOptions(smaller))
	require.ErrorIs(t, err, domain.ErrAuthzModeMismatch)
	require.Zero(t, rep.EmbeddingCalls)

	other := serverConfig(40, 0)
	other.EmbeddingDimensions = dimensions + 1
	_, err = runCommand(ctx, t, other, pg, recutOptions(other))
	require.ErrorContains(t, err, "dimension")
}

// TestCommandWithAnotherEmbeddingModel names a model of the same length that did not write the stored vectors.
func TestCommandWithAnotherEmbeddingModel(t *testing.T) {
	pg, ctx := openStore(t), t.Context()
	u := upload{id: uuid.NewString(), text: article("a", 40)}
	ingest(ctx, t, pg, serverConfig(120, 0), u)
	_, before := storedRows(ctx, t, pg, u.id)
	cfg := serverConfig(40, 0)
	cfg.OpenAIEmbeddingModel, cfg.EmbeddingModelCheck = "another-model", true
	connect := func(context.Context, *config.Config) (domain.EmbeddingProvider, error) {
		return embedderFunc(func(ctx context.Context, text string) ([]float32, error) {
			vector, err := textEmbedder(ctx, text)
			for i := range vector {
				vector[i] = -vector[i]
			}
			return vector, err
		}), nil
	}
	err := execute(ctx, cfg, pg, recutOptions(cfg), providers{embedder: connect}, &bytes.Buffer{})
	require.ErrorContains(t, err, "another embedding model wrote the stored vectors")
	_, after := storedRows(ctx, t, pg, u.id)
	require.Equal(t, before, after)
	require.NoError(t, execute(ctx, cfg, pg, recutOptions(cfg), providers{embedder: connectText}, &bytes.Buffer{}))
}

// TestCommandWithTheServingLogin uses only the documented rights of a restricted
// login, first in service mode and then on a corpus in grants mode.
func TestCommandWithTheServingLogin(t *testing.T) {
	owner, ctx := openStore(t), t.Context()
	tenant, principal := uuid.NewString(), uuid.NewString()
	var revision int64
	require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT revision FROM grant_catalog_policy_revision`).Scan(&revision))
	batch, err := json.Marshal(map[string]any{
		"batch_id": uuid.NewString(), "expected_revision": revision,
		"tenants":            []map[string]any{{"tenant_id": tenant}},
		"collections":        []map[string]any{{"tenant_id": tenant, "collection": "manuals"}},
		"principals":         []map[string]any{{"tenant_id": tenant, "principal_id": principal, "issuer": "synthetic", "subject": "owner", "enabled": true}},
		"create_permissions": []map[string]any{{"tenant_id": tenant, "principal_id": principal, "collection": "manuals", "can_create": true}},
	})
	require.NoError(t, err)
	_, err = owner.ImportGrantBatch(ctx, bytes.NewReader(batch), false)
	require.NoError(t, err)
	u := upload{id: uuid.NewString(), text: article("an owned text", 40), owner: &domain.OwnerBinding{
		Principal: domain.Principal{ID: principal, TenantID: tenant}, Incarnation: uuid.NewString(), ValidUntil: time.Now().Add(time.Minute),
	}}
	ingest(ctx, t, owner, serverConfig(120, 0), u)

	dsn := owner.Pool.Config().ConnString()
	roles := map[string]string{}
	for _, role := range []string{"quarry_service", "quarry_operator", "quarry_auditor"} {
		roles[role] = pgtest.Role(t, dsn, role)
		_, err = owner.Pool.Exec(ctx, `CREATE ROLE `+pgx.Identifier{roles[role]}.Sanitize()+` LOGIN PASSWORD 'fixture-password'`)
		require.NoError(t, err)
	}
	grant := func(marker string) {
		_, grantErr := owner.Pool.Exec(ctx, pgtest.ReplaceRoles(pgtest.PublishedSQL(t, "../../docs", "grant-catalog.md", marker), roles))
		require.NoError(t, grantErr)
	}
	grant("GRANT USAGE ON SCHEMA public")
	grant("ON public.chunk_vectors TO quarry_service")
	service, err := pgstore.NewCorpusClient(ctx, dsn, "", func(cfg *pgxpool.Config) {
		cfg.ConnConfig.User, cfg.ConnConfig.Password = roles["quarry_service"], "fixture-password"
		cfg.MaxConns = 2
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close(context.Background())) })

	cfg := serverConfig(40, 0)
	_, err = runCommand(ctx, t, cfg, service, recutOptions(cfg))
	require.ErrorContains(t, err, "needs SELECT on the columns name and state of vector_generations")
	grant("GRANT SELECT (state) ON public.vector_generations TO quarry_service")
	serving := pgx.Identifier{roles["quarry_service"]}.Sanitize()
	_, err = owner.Pool.Exec(ctx, `REVOKE DELETE ON chunks FROM `+serving)
	require.NoError(t, err)
	refused, err := runCommand(ctx, t, cfg, service, recutOptions(cfg))
	require.ErrorContains(t, err, "the login needs DELETE on chunks;")
	require.Zero(t, refused.EmbeddingCalls)
	single, err := pgstore.NewCorpusClient(ctx, dsn, "", func(pool *pgxpool.Config) { pool.MaxConns = 1 })
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, single.Close(context.Background())) })
	limited, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	refused, err = runCommand(limited, t, cfg, single, recutOptions(cfg))
	require.ErrorContains(t, err, "set pool_max_conns in DATABASE_URL to 2 or more")
	require.Zero(t, refused.EmbeddingCalls)
	_, err = owner.Pool.Exec(ctx, `GRANT DELETE ON chunks TO `+serving)
	require.NoError(t, err)
	rep, err := runCommand(ctx, t, cfg, service, recutOptions(cfg))
	require.NoError(t, err)
	require.True(t, rep.Complete)
	require.Equal(t, 1, rep.Cut)

	_, err = owner.Pool.Exec(ctx, `UPDATE grant_catalog_corpus_mode SET authz_mode='grants'`)
	require.NoError(t, err)
	readable := func() (documents int) {
		require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT count(*) FROM grant_catalog_readable_documents WHERE document_id=$1`, u.id).Scan(&documents))
		return documents
	}
	visible := readable()
	require.Positive(t, visible)
	smaller := serverConfig(20, 0)
	smaller.AuthzMode = config.AuthzModeGrants
	rep, err = runCommand(ctx, t, smaller, service, recutOptions(smaller))
	require.NoError(t, err)
	require.True(t, rep.Complete)
	require.Equal(t, 1, rep.Cut)
	require.Equal(t, visible, readable())
	count, _ := storedRows(ctx, t, owner, u.id)
	require.Equal(t, rep.ChunksAfter, count)
}
