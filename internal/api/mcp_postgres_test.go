package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/api"
	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/mcphttp"
	"github.com/Victoroide/quarry-rag/internal/mcptools"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	"github.com/Victoroide/quarry-rag/internal/store/memory"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/Victoroide/quarry-rag/internal/testutil/grantse2e"
	"github.com/Victoroide/quarry-rag/internal/testutil/pgtest"
	"github.com/Victoroide/quarry-rag/internal/worker"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mcpCaller sends the same tool call over MCP and, with the same credentials,
// over a connection to the API.
type mcpCaller struct {
	mcpURL, apiURL, service string
	subject                 client.SubjectCredential
}

type toolAnswer struct {
	Text       string
	Structured any
	Failed     bool
}

var requestIDDetail = regexp.MustCompile(`request [A-Za-z0-9._:-]+\)`)

func newToolAnswer(t *testing.T, result *mcp.CallToolResult) toolAnswer {
	t.Helper()
	require.NotNil(t, result)
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	answer := toolAnswer{Structured: result.StructuredContent, Failed: result.IsError}
	if result.IsError {
		answer.Text = requestIDDetail.ReplaceAllString(text.Text, "request ID)")
	}
	return answer
}

func (c mcpCaller) post(ctx context.Context, t *testing.T, requestID, body string) (grantse2e.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.mcpURL+"/mcp", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	req.Header.Set("X-Request-ID", requestID)
	if c.service != "" {
		req.Header.Set("X-Service-Token", c.service)
	}
	if c.subject.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.subject.Token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return grantse2e.Response{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	return grantse2e.Response{Status: resp.StatusCode, Header: resp.Header, Body: data}, err
}

func toolCall(t *testing.T, tool string, arguments any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": arguments}})
	require.NoError(t, err)
	return string(body)
}

func (c mcpCaller) overMCP(t *testing.T, requestID, tool string, arguments any) toolAnswer {
	t.Helper()
	resp, err := c.post(t.Context(), t, requestID, toolCall(t, tool, arguments))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.Status, "%s", resp.Body)
	var message struct{ Result *mcp.CallToolResult }
	require.NoError(t, json.Unmarshal(resp.Body, &message))
	return newToolAnswer(t, message.Result)
}

type fixedRequestID string

func (id fixedRequestID) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Request-ID", string(id))
	return http.DefaultTransport.RoundTrip(r)
}

func (c mcpCaller) overAPI(t *testing.T, requestID, tool string, arguments any) toolAnswer {
	t.Helper()
	options := []client.Option{client.WithServiceToken(c.service), client.WithExactMetadataNumbers(),
		client.WithHTTPClient(&http.Client{Transport: fixedRequestID(requestID), Timeout: 30 * time.Second})}
	if c.subject.Token != "" {
		options = append(options, client.WithSubjectCredentialProvider(func(context.Context) (client.SubjectCredential, error) { return c.subject, nil }))
	}
	service, err := client.New(c.apiURL, options...)
	require.NoError(t, err)
	server, err := mcptools.New(service, mcptools.Options{Token: c.service})
	require.NoError(t, err)
	clientSide, serverSide := mcp.NewInMemoryTransports()
	serving, err := server.Connect(t.Context(), serverSide, nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, serving.Close()) }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), clientSide, nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, session.Close()) }()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: arguments})
	require.NoError(t, err)
	return newToolAnswer(t, result)
}

// same requires that both ways give the same answer and returns it.
func (c mcpCaller) same(t *testing.T, tool string, arguments any) toolAnswer {
	t.Helper()
	overMCP := c.overMCP(t, "mcp-"+uuid.NewString(), tool, arguments)
	require.Equal(t, c.overAPI(t, "api-"+uuid.NewString(), tool, arguments), overMCP)
	return overMCP
}

func documentIDs(t *testing.T, answer toolAnswer, list, key string) []string {
	t.Helper()
	require.False(t, answer.Failed, answer.Text)
	output, ok := answer.Structured.(map[string]any)
	require.True(t, ok)
	items, _ := output[list].([]any)
	ids := []string{}
	for _, item := range items {
		id, ok := item.(map[string]any)[key].(string)
		require.True(t, ok)
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func grantsCaller(f *grantse2e.Fixture, subject client.SubjectCredential) mcpCaller {
	return mcpCaller{f.MCPServers[1].URL, f.Servers[1].URL, f.ServiceToken, subject}
}

func auditTrail(t *testing.T, f *grantse2e.Fixture, requestID string) []string {
	t.Helper()
	var events []string
	require.NoError(t, f.Auditor.Pool.QueryRow(t.Context(), `SELECT COALESCE(array_agg(concat_ws('/', action, outcome, reason,
		tenant_id, principal_id, policy_revision) ORDER BY audit_id), '{}') FROM grant_catalog_security_audit WHERE request_id=$1`,
		requestID).Scan(&events))
	return events
}

func waitForListings(t *testing.T, f *grantse2e.Fixture, waiting int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var count int
		err := f.Admin.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%grant_catalog_list_documents%'`).Scan(&count)
		return err == nil && count == waiting
	}, 10*time.Second, 5*time.Millisecond, "%d listings wait for the table", waiting)
}

// lockDocuments makes every read of documents wait until release is called.
func lockDocuments(t *testing.T, f *grantse2e.Fixture) (release func()) {
	t.Helper()
	tx, err := f.Admin.Pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "LOCK TABLE documents IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	release = sync.OnceFunc(func() { assert.NoError(t, tx.Rollback(context.WithoutCancel(t.Context()))) })
	t.Cleanup(release)
	return release
}

func TestMCPGrantsPostgresGivesWhatTheAPIGives(t *testing.T) {
	f := grantse2e.New(t, "postgres", (*pgstore.Client).ActivateDeletion)
	docs := f.Seed(t)
	all := []string{docs.First.ID, docs.Second.ID, docs.Text.ID, docs.Foreign.ID, f.LegacyID, uuid.NewString()}
	actors := map[string]struct {
		actor   grantse2e.Actor
		visible []string
	}{
		"owner":   {f.Owner, []string{docs.First.ID, docs.Second.ID, docs.Text.ID}},
		"reader":  {f.Reader, []string{docs.First.ID}},
		"other":   {f.Other, []string{}},
		"foreign": {f.Foreign, []string{docs.Foreign.ID}},
	}
	for name, tc := range actors {
		slices.Sort(tc.visible)
		caller := grantsCaller(f, tc.actor.Credential)
		t.Run(name+" lists", func(t *testing.T) {
			for _, arguments := range []map[string]any{{}, {"limit": 1}, {"include_incarnation": true}, {"collection": grantse2e.Collection}, {"collection": "wrong"}, {"limit": 0}} {
				caller.same(t, "quarry_list_documents", arguments)
			}
			require.Equal(t, tc.visible, documentIDs(t, caller.same(t, "quarry_list_documents", map[string]any{}), "documents", "document_id"))
		})
		t.Run(name+" reads", func(t *testing.T) {
			for _, id := range all {
				answer := caller.same(t, "quarry_get_document", map[string]any{"document_id": id})
				require.Equal(t, !slices.Contains(tc.visible, id), answer.Failed)
				if answer.Failed {
					require.Equal(t, "404 not_found: document not found (request ID)", answer.Text)
				}
			}
		})
		t.Run(name+" queries", func(t *testing.T) {
			for _, mode := range []string{"local", "global"} {
				query := map[string]any{"query": grantse2e.Prompt, "mode": mode, "answer_mode": client.AnswerModeEvidence}
				for _, id := range documentIDs(t, caller.same(t, "quarry_query", query), "scored_chunks", "doc_id") {
					require.Contains(t, tc.visible, id)
				}
				query["allowed_document_ids"] = all[:5]
				caller.same(t, "quarry_query", query)
				query["answer_mode"], query["include_citations"] = client.AnswerModeGenerated, true
				caller.same(t, "quarry_query", query)
			}
		})
	}

	t.Run("writes", func(t *testing.T) {
		text := map[string]any{"content": "The indigo register is filed by week.", "collection": grantse2e.Collection}
		before := documentAndJobCounts(t, f)
		refused := grantsCaller(f, f.Other.Credential).same(t, "quarry_ingest_text", text)
		require.Equal(t, "403 forbidden: access denied (request ID)", refused.Text)
		remove := map[string]any{"document_id": docs.Second.ID, "incarnation": docs.Second.Incarnation}
		for _, actor := range []grantse2e.Actor{f.Reader, f.Other, f.Foreign} {
			require.Equal(t, "404 not_found: document not found (request ID)", grantsCaller(f, actor.Credential).same(t, "quarry_delete_document", remove).Text)
		}
		require.Equal(t, before, documentAndJobCounts(t, f))
		f.RequireStoredVectors(t, docs.Second, true)

		owner := grantsCaller(f, f.Owner.Credential)
		accepted := owner.overMCP(t, "mcp-ingest", "quarry_ingest_text", text)
		require.False(t, accepted.Failed, accepted.Text)
		id, ok := accepted.Structured.(map[string]any)["document_id"].(string)
		require.True(t, ok)
		require.False(t, owner.overAPI(t, "api-ingest", "quarry_ingest_text", text).Failed)
		require.Equal(t, auditTrail(t, f, "api-ingest"), auditTrail(t, f, "mcp-ingest"))
		require.Len(t, auditTrail(t, f, "mcp-ingest"), 1)
		stored := f.Wait(t, f.Owner, 1, id, text["content"].(string))
		require.True(t, grantsCaller(f, f.Other.Credential).same(t, "quarry_get_document", map[string]any{"document_id": id}).Failed)
		require.False(t, owner.overMCP(t, "mcp-delete", "quarry_delete_document", map[string]any{"document_id": id, "incarnation": stored.Incarnation}).Failed)
		f.RequireFinalized(t, stored)
		requireAudit(t, f, "mcp-delete", "document_delete", "allow", f.Owner, f.Revision)
	})

	t.Run("audit records", func(t *testing.T) {
		for i, tc := range []struct {
			actor     grantse2e.Actor
			tool      string
			arguments map[string]any
		}{
			{f.Reader, "quarry_list_documents", map[string]any{}},
			{f.Reader, "quarry_get_document", map[string]any{"document_id": docs.First.ID}},
			{f.Reader, "quarry_get_document", map[string]any{"document_id": docs.Foreign.ID}},
			{f.Reader, "quarry_query", map[string]any{"query": grantse2e.Prompt, "answer_mode": client.AnswerModeEvidence}},
			{f.Other, "quarry_ingest_text", map[string]any{"content": "a"}},
			{f.Foreign, "quarry_delete_document", map[string]any{"document_id": docs.First.ID, "incarnation": docs.First.Incarnation}},
		} {
			caller := grantsCaller(f, tc.actor.Credential)
			overMCP, overAPI := fmt.Sprintf("audit-mcp-%d", i), fmt.Sprintf("audit-api-%d", i)
			require.Equal(t, caller.overAPI(t, overAPI, tc.tool, tc.arguments), caller.overMCP(t, overMCP, tc.tool, tc.arguments))
			require.NotEmpty(t, auditTrail(t, f, overAPI), tc.tool)
			require.Equal(t, auditTrail(t, f, overAPI), auditTrail(t, f, overMCP), tc.tool)
		}
	})

	t.Run("credentials", func(t *testing.T) {
		for i, tc := range []struct{ name, service, token string }{
			{"anonymous", "", ""},
			{"missing service", "", f.Owner.Credential.Token},
			{"wrong service", "wrong", f.Owner.Credential.Token},
			{"missing subject", f.ServiceToken, ""},
			{"wrong audience", f.ServiceToken, f.Sign(t, f.Owner, "other-audience", grantse2e.TokenLifetime).Token},
			{"expired", f.ServiceToken, f.Sign(t, f.Owner, grantse2e.Audience, -grantse2e.TokenLifetime).Token},
		} {
			t.Run(tc.name, func(t *testing.T) {
				caller := mcpCaller{mcpURL: f.MCPServers[1].URL, service: tc.service, subject: client.SubjectCredential{Token: tc.token}}
				direct := fmt.Sprintf("refused-api-%d", i)
				want := f.Raw(t, 1, http.MethodGet, "/documents", tc.service, tc.token, nil, func(r *http.Request) { r.Header.Set("X-Request-ID", direct) })
				for j, body := range []string{
					`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`,
					`{"jsonrpc":"2.0","id":1,"method":"initialize"}`, toolCall(t, "quarry_list_documents", map[string]any{}),
				} {
					id := fmt.Sprintf("refused-mcp-%d-%d", i, j)
					got, err := caller.post(t.Context(), t, id, body)
					require.NoError(t, err)
					grantse2e.RequireDenied(t, got, http.StatusUnauthorized, "unauthorized", "invalid or missing credentials")
					require.Equal(t, want.Body, got.Body)
					require.Equal(t, auditTrail(t, f, direct), auditTrail(t, f, id))
				}
			})
		}
	})

	t.Run("a repeated credential", func(t *testing.T) {
		for _, name := range []string{"X-Service-Token", "Authorization"} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.MCPServers[1].URL+"/mcp", strings.NewReader(`{}`))
			require.NoError(t, err)
			req.Header = http.Header{"X-Service-Token": {f.ServiceToken}, "Authorization": {"Bearer " + f.Owner.Credential.Token}}
			req.Header.Add(name, req.Header.Get(name))
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		}
	})
}

// A credential can end, or lose its key, while the API reads the database.
func TestMCPGrantsPostgresCredentialThatEndsDuringTheCall(t *testing.T) {
	f := grantse2e.New(t, "postgres", (*pgstore.Client).ActivateDeletion)
	f.Seed(t)
	const refused = "401 unauthorized: invalid or missing credentials (request ID)"
	t.Run("expiry", func(t *testing.T) {
		defer lockDocuments(t, f)()
		caller := grantsCaller(f, f.Sign(t, f.Owner, grantse2e.Audience, 3*time.Second))
		answer := caller.overMCP(t, "expired-in-the-call", "quarry_list_documents", map[string]any{})
		require.Equal(t, toolAnswer{Text: refused, Failed: true}, answer)
		requireExpiryRecord(t, f, grantse2e.Response{Header: http.Header{"X-Request-Id": {"expired-in-the-call"}}}, "document_list")
		next, err := caller.post(t.Context(), t, "expired-before-the-call", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		require.NoError(t, err)
		grantse2e.RequireDenied(t, next, http.StatusUnauthorized, "unauthorized", "invalid or missing credentials")
	})
	t.Run("expiry while the body arrives", func(t *testing.T) {
		caller := grantsCaller(f, f.Sign(t, f.Owner, grantse2e.Audience, 2*time.Second))
		body := toolCall(t, "quarry_list_documents", map[string]any{})
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", strings.TrimPrefix(caller.mcpURL, "http://"))
		require.NoError(t, err)
		defer func() { assert.NoError(t, conn.Close()) }()
		_, err = fmt.Fprintf(conn, "POST /mcp HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\nContent-Type: application/json\r\n"+
			"Accept: application/json, text/event-stream\r\nMCP-Protocol-Version: 2025-11-25\r\nX-Request-ID: expired-in-the-body\r\n"+
			"X-Service-Token: %s\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s", caller.service, caller.subject.Token, len(body), body[:10])
		require.NoError(t, err)
		time.Sleep(time.Until(caller.subject.ExpiresAt) + 100*time.Millisecond)
		_, err = io.WriteString(conn, body[10:])
		require.NoError(t, err)
		answer, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Contains(t, string(answer), "401 unauthorized: invalid or missing credentials")
		require.Len(t, auditTrail(t, f, "expired-in-the-body"), 1, "the refusal is recorded")
	})
	t.Run("disabled principal", func(t *testing.T) {
		caller := grantsCaller(f, f.Revocable.Credential)
		require.False(t, caller.same(t, "quarry_list_documents", map[string]any{}).Failed)
		_, err := f.Operator.ImportGrantBatch(t.Context(), bytes.NewReader(f.DisableBatch(t, f.Revocable)), false)
		require.NoError(t, err)
		next, err := caller.post(t.Context(), t, "disabled", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		require.NoError(t, err)
		grantse2e.RequireDenied(t, next, http.StatusForbidden, "forbidden", "access denied")
	})
	t.Run("removed key", func(t *testing.T) {
		release := lockDocuments(t, f)
		caller := grantsCaller(f, f.Owner.Credential)
		answers := make(chan toolAnswer, 2)
		for _, call := range []func(*testing.T, string, string, any) toolAnswer{caller.overMCP, caller.overAPI} {
			go func() { answers <- call(t, uuid.NewString(), "quarry_list_documents", map[string]any{}) }()
		}
		waitForListings(t, f, 2)
		f.RemoveKey(t)
		release()
		for range 2 {
			require.Equal(t, toolAnswer{Text: refused, Failed: true}, <-answers)
		}
		next, err := caller.post(t.Context(), t, "removed-key", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		require.NoError(t, err)
		grantse2e.RequireDenied(t, next, http.StatusUnauthorized, "unauthorized", "invalid or missing credentials")
	})
}

func TestMCPGrantsPostgresLimitsAndCallerThatLeaves(t *testing.T) {
	f := grantse2e.New(t, "postgres", (*pgstore.Client).ActivateDeletion)
	f.Seed(t)
	owner := grantsCaller(f, f.Owner.Credential)
	t.Run("size", func(t *testing.T) {
		requireSameSizeLimit(t, owner)
	})
	t.Run("concurrent queries", func(t *testing.T) {
		entered, release := f.Model.PauseAnswers()
		defer release()
		query := map[string]any{"query": grantse2e.Prompt, "mode": "global", "answer_mode": client.AnswerModeGenerated}
		var running sync.WaitGroup
		// The fixture answers four queries at the same time.
		for i := range 4 {
			call := []func(*testing.T, string, string, any) toolAnswer{owner.overMCP, owner.overAPI}[i%2]
			running.Go(func() { assert.False(t, call(t, uuid.NewString(), "quarry_query", query).Failed) })
			<-entered
		}
		require.Equal(t, "503 overloaded: too many concurrent queries (request ID); retry after 1s", owner.same(t, "quarry_query", query).Text)
		release()
		running.Wait()
		require.False(t, owner.same(t, "quarry_query", query).Failed)
	})
	t.Run("caller that leaves", func(t *testing.T) {
		release := lockDocuments(t, f)
		requireCallEndsWithItsCaller(t, owner, func(waiting int) { waitForListings(t, f, waiting) })
		release()
	})
}

func requireSameSizeLimit(t *testing.T, caller mcpCaller) {
	t.Helper()
	answer := caller.same(t, "quarry_ingest_text", map[string]any{"content": strings.Repeat("a", 8_100_000)})
	require.Equal(t, "413 validation: request body exceeds maximum size (request ID)", answer.Text)
}

func requireCallEndsWithItsCaller(t *testing.T, caller mcpCaller, waitForStatements func(int)) {
	t.Helper()
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	left := make(chan error, 1)
	go func() {
		_, err := caller.post(ctx, t, uuid.NewString(), toolCall(t, "quarry_list_documents", map[string]any{}))
		left <- err
	}()
	waitForStatements(1)
	leave()
	require.ErrorIs(t, <-left, context.Canceled)
	waitForStatements(0)
}

func TestMCPServicePostgresGivesWhatTheAPIGives(t *testing.T) {
	db, err := pgstore.NewClient(t.Context(), pgtest.Start(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(context.Background())) })
	require.NoError(t, db.RunMigrations(t.Context()))
	vectors, emb := memory.NewFakeVectorStore(), embedder.NewFakeEmbedder(256)
	cfg := &config.Config{
		ServiceTokens: []string{"first-service-token", "second-service-token"}, AuthzMode: config.AuthzModeService,
		BedrockFallbackModel: "fixture", MaxUploadBytes: 1 << 20, MaxChunksPerQuery: 10, WorkerQueueSize: 3, ExtractConcurrency: 1,
		QueryConcurrency: 4, QueryTimeout: 20 * time.Second, SynthesisTimeout: 15 * time.Second, IngestContentDedup: domain.ContentDedupOff,
	}
	amb := llm.NewAmbassador(cfg)
	amb.SetClient(&grantse2e.Model{})
	w := worker.New(db, []pipeline.Stage{
		pipeline.NewChunkStage(chunker.NewChunker(128, 16)), pipeline.NewEmbedStage(emb, 2), pipeline.NewPersistStage(vectors),
	}, vectors, worker.Options{Workers: 1, Owner: "mcp", PollInterval: 10 * time.Millisecond})
	deps := &api.RouterDeps{
		VectorStore: vectors, ChunkStore: db, Retriever: retriever.NewRetriever(vectors, emb, .1, 10),
		Ambassador: amb, Config: cfg, Worker: w, PineconeDriver: vectors, PGPool: db.Pool,
	}
	router := api.NewRouter(deps)
	endpoint, err := api.NewMCPHandler(deps, router, mcphttp.Options{Concurrency: 16, CallTimeout: 30 * time.Second})
	require.NoError(t, err)
	apiServer, mcpServer := httptest.NewServer(router), httptest.NewServer(endpoint)
	t.Cleanup(apiServer.Close)
	t.Cleanup(mcpServer.Close)
	first := mcpCaller{mcpServer.URL, apiServer.URL, cfg.ServiceTokens[0], client.SubjectCredential{}}
	second := first
	second.service = cfg.ServiceTokens[1]

	// The queue holds three documents, and the worker does not run yet.
	const content = "The archive retains reports for seven years."
	ingest := map[string]any{"content": content, "metadata": map[string]any{"number": json.Number("9007199254740993")}}
	accepted := first.overMCP(t, "mcp-ingest", "quarry_ingest_text", ingest)
	require.False(t, accepted.Failed, accepted.Text)
	id, ok := accepted.Structured.(map[string]any)["document_id"].(string)
	require.True(t, ok)
	require.False(t, second.overAPI(t, "api-ingest", "quarry_ingest_text", ingest).Failed)
	require.False(t, second.overMCP(t, "mcp-ingest-2", "quarry_ingest_text", ingest).Failed)
	full := first.same(t, "quarry_ingest_text", ingest)
	require.True(t, full.Failed)
	require.Regexp(t, `^(429|503) `, full.Text)

	w.Start(t.Context())
	t.Cleanup(w.Shutdown)
	require.Eventually(t, func() bool {
		answer := first.overMCP(t, uuid.NewString(), "quarry_list_documents", map[string]any{})
		listed, err := json.Marshal(answer.Structured)
		return err == nil && strings.Count(string(listed), `"status":"completed"`) == 3
	}, 15*time.Second, 20*time.Millisecond)

	for _, caller := range []mcpCaller{first, second} {
		require.Len(t, documentIDs(t, caller.same(t, "quarry_list_documents", map[string]any{"include_incarnation": true}), "documents", "document_id"), 3)
		for _, known := range []string{id, uuid.NewString(), "../readyz", "a/b?c#d"} {
			answer := caller.same(t, "quarry_get_document", map[string]any{"document_id": known, "include_metadata": true})
			require.Equal(t, known != id, answer.Failed)
		}
		for _, mode := range []client.AnswerMode{client.AnswerModeEvidence, client.AnswerModeGenerated} {
			answer := caller.same(t, "quarry_query", map[string]any{"query": content, "answer_mode": mode})
			require.False(t, answer.Failed, answer.Text)
		}
		require.True(t, caller.same(t, "quarry_query", map[string]any{"query": ""}).Failed)
	}
	requireSameSizeLimit(t, first)

	stranger := first
	stranger.service = "wrong"
	for _, body := range []string{`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, toolCall(t, "quarry_list_documents", map[string]any{})} {
		resp, err := stranger.post(t.Context(), t, "stranger", body)
		require.NoError(t, err)
		require.Equal(t, http.StatusUnauthorized, resp.Status)
	}

	t.Run("caller that leaves", func(t *testing.T) {
		tx, err := db.Pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { require.NoError(t, tx.Rollback(t.Context())) }()
		_, err = tx.Exec(t.Context(), "LOCK TABLE documents IN ACCESS EXCLUSIVE MODE")
		require.NoError(t, err)
		requireCallEndsWithItsCaller(t, first, func(waiting int) {
			require.Eventually(t, func() bool {
				var count int
				err := db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
					WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%ORDER BY documents.id LIMIT%'`).Scan(&count)
				return err == nil && count == waiting
			}, 10*time.Second, 5*time.Millisecond)
		})
	})

	require.False(t, first.overMCP(t, "mcp-delete", "quarry_delete_document", map[string]any{"document_id": id}).Failed)
	require.True(t, second.same(t, "quarry_get_document", map[string]any{"document_id": id}).Failed)
	var records int
	require.NoError(t, db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM grant_catalog_security_audit`).Scan(&records))
	require.Zero(t, records, "service mode has no caller to record")
}
