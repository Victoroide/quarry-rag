package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// serviceCall is one deletion request that reached the stand-in service.
type serviceCall struct {
	id          string
	incarnation string
}

// offlineService stands in for the service that owns the in-memory vectors.
// The command sends its deletions there when GO_RAG_FAKE_MODE is on, so the
// loop over the documents runs without a database. answer decides the status
// and category for each document.
func offlineService(t *testing.T, answer func(call serviceCall) (status int, category string)) *[]serviceCall {
	t.Helper()
	var (
		mu    sync.Mutex
		calls []serviceCall
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := serviceCall{
			id:          strings.TrimPrefix(r.URL.Path, "/documents/"),
			incarnation: r.Header.Get("X-Document-Incarnation"),
		}
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		status, category := answer(call)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": true, "doc_id": call.id})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"error": category, "message": "refused by the service"})
	}))
	t.Cleanup(server.Close)
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	t.Setenv("GO_RAG_FAKE_MODE", "true")
	// The configuration requires a database address, and the offline path never opens it.
	t.Setenv("DATABASE_URL", "postgres://unused.invalid/unused")
	t.Setenv("SERVER_HOST", host)
	t.Setenv("SERVER_PORT", port)
	t.Setenv("SERVICE_TOKEN", "cleanup-batch-token-of-at-least-32-bytes")
	return &calls
}

func ids(calls []serviceCall) []string {
	out := make([]string, 0, len(calls))
	for _, call := range calls {
		out = append(out, call.id)
	}
	return out
}

func TestCleanupGoesOnPastADocumentThatIsGone(t *testing.T) {
	gone, first, second := uuid.NewString(), uuid.NewString(), uuid.NewString()
	calls := offlineService(t, func(call serviceCall) (int, string) {
		if call.id == gone {
			return http.StatusNotFound, "not_found"
		}
		return http.StatusOK, ""
	})

	var out bytes.Buffer
	err := runArgs([]string{gone, first, second}, &out)

	require.ErrorIs(t, err, domain.ErrDocumentNotFound)
	require.Equal(t, []string{gone, first, second}, ids(*calls), "a document that is gone must not stop the others")
	require.Equal(t, []string{
		"not_found\t" + gone + "\tdocument not found: " + gone,
		"deleted\t" + first,
		"deleted\t" + second,
	}, strings.Split(strings.TrimSpace(out.String()), "\n"))
}

func lines(out *bytes.Buffer) []string {
	text := strings.TrimSpace(out.String())
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func TestCleanupPrintsOneLineForEachDocumentAndEndsCleanWhenAllAreDeleted(t *testing.T) {
	first, second := uuid.NewString(), uuid.NewString()
	incarnation := uuid.NewString()
	calls := offlineService(t, func(serviceCall) (int, string) { return http.StatusOK, "" })

	var out bytes.Buffer
	require.NoError(t, runArgs([]string{first, second + "@" + incarnation}, &out))

	require.Equal(t, []serviceCall{{id: first}, {id: second, incarnation: incarnation}}, *calls)
	require.Equal(t, []string{"deleted\t" + first, "deleted\t" + second + "@" + incarnation}, lines(&out))
}

func TestCleanupSortsEachDocumentAndKeepsTheOrderGiven(t *testing.T) {
	gone, held, other, last := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	calls := offlineService(t, func(call serviceCall) (int, string) {
		switch call.id {
		case gone:
			return http.StatusNotFound, "not_found"
		case held:
			return http.StatusPreconditionFailed, "precondition"
		case other:
			return http.StatusConflict, "conflict"
		}
		return http.StatusOK, ""
	})

	var out bytes.Buffer
	err := runArgs([]string{gone, held, other, last}, &out)

	require.Equal(t, []string{gone, held, other, last}, ids(*calls))
	require.EqualError(t, err, "3 of 4 documents not deleted (1 not found, 2 refused)")
	require.ErrorIs(t, err, domain.ErrDocumentNotFound)
	got := lines(&out)
	require.Len(t, got, 4)
	require.Equal(t, "not_found\t"+gone+"\tdocument not found: "+gone, got[0])
	require.True(t, strings.HasPrefix(got[1], "refused\t"+held+"\t"), got[1])
	require.True(t, strings.HasPrefix(got[2], "refused\t"+other+"\t"), got[2])
	require.Equal(t, "deleted\t"+last, got[3])
}

func TestCleanupStopsAtAFaultThatEveryDocumentWouldMeetAndNamesTheRest(t *testing.T) {
	first, broken, later, last := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	calls := offlineService(t, func(call serviceCall) (int, string) {
		if call.id == broken {
			return http.StatusInternalServerError, "internal"
		}
		return http.StatusOK, ""
	})

	var out bytes.Buffer
	err := runArgs([]string{first, broken, later, last}, &out)

	require.Equal(t, []string{first, broken}, ids(*calls), "no request after the fault")
	require.EqualError(t, err, "3 of 4 documents not deleted (1 failed, 2 not tried)")
	got := lines(&out)
	require.Len(t, got, 4)
	require.Equal(t, "deleted\t"+first, got[0])
	require.True(t, strings.HasPrefix(got[1], "failed\t"+broken+"\t"), got[1])
	require.Equal(t, "not_tried\t"+later, got[2])
	require.Equal(t, "not_tried\t"+last, got[3])
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr)
}

// scripted answers each deletion from a table and records the contexts it saw.
type scripted struct {
	mu     sync.Mutex
	calls  []string
	answer func(ctx context.Context, id string) error
}

func (s *scripted) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	s.calls = append(s.calls, id)
	s.mu.Unlock()
	return s.answer(ctx, id)
}

func (s *scripted) DeleteIncarnation(ctx context.Context, id, _ string) error {
	return s.Delete(ctx, id)
}

func bareTargets(n int) []target {
	targets := make([]target, n)
	for i := range targets {
		targets[i] = target{id: uuid.NewString()}
	}
	return targets
}

func TestEachDocumentHasItsOwnTimeLimit(t *testing.T) {
	const limit = time.Hour
	targets := bareTargets(3)
	var previous time.Time
	d := &scripted{answer: func(ctx context.Context, _ string) error {
		deadline, limited := ctx.Deadline()
		require.True(t, limited, "every document has a limit")
		require.True(t, deadline.After(previous), "the limit starts again for each document")
		require.LessOrEqual(t, time.Until(deadline), limit)
		previous = deadline
		time.Sleep(time.Millisecond)
		return nil
	}}

	var out bytes.Buffer
	require.NoError(t, deleteAll(context.Background(), d, targets, limit, &out))
	require.Len(t, lines(&out), 3)
}

func TestTheEndOfTheTimeLimitStopsTheRunAndNamesTheRest(t *testing.T) {
	targets := bareTargets(4)
	d := &scripted{answer: func(ctx context.Context, id string) error {
		if id == targets[1].id {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}}

	var out bytes.Buffer
	err := deleteAll(context.Background(), d, targets, 20*time.Millisecond, &out)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualError(t, err, "3 of 4 documents not deleted (1 failed, 2 not tried)")
	require.Equal(t, []string{targets[0].id, targets[1].id}, d.calls)
	got := lines(&out)
	require.Equal(t, "deleted\t"+targets[0].id, got[0])
	require.True(t, strings.HasPrefix(got[1], "failed\t"+targets[1].id+"\t"), got[1])
	require.Equal(t, []string{"not_tried\t" + targets[2].id, "not_tried\t" + targets[3].id}, got[2:])
}

func TestAnInterruptEndsTheRunAfterThePresentDocument(t *testing.T) {
	targets := bareTargets(4)
	interrupt, press := context.WithCancel(context.Background())
	defer press()
	d := &scripted{answer: func(ctx context.Context, id string) error {
		if id == targets[1].id {
			press()
			require.NoError(t, ctx.Err(), "the document under way is not canceled")
			time.Sleep(10 * time.Millisecond)
			require.NoError(t, ctx.Err(), "the document under way is not canceled")
		}
		return nil
	}}

	var out bytes.Buffer
	err := deleteAll(interrupt, d, targets, time.Minute, &out)

	require.Equal(t, []string{targets[0].id, targets[1].id}, d.calls)
	require.EqualError(t, err, "2 of 4 documents not deleted (2 not tried): interrupted")
	require.Equal(t, []string{
		"deleted\t" + targets[0].id,
		"deleted\t" + targets[1].id,
		"not_tried\t" + targets[2].id,
		"not_tried\t" + targets[3].id,
	}, lines(&out))
}

func TestOnlyAnswersAboutOneDocumentLetTheRunGoOn(t *testing.T) {
	wrapped := func(err error) error { return fmt.Errorf("delete: %w", err) }
	for name, tc := range map[string]struct {
		err  error
		want verdict
	}{
		"deleted":                  {nil, verdictDeleted},
		"not found":                {wrapped(domain.ErrDocumentNotFound), verdictNotFound},
		"another incarnation":      {wrapped(domain.ErrDeletionPreconditionFailed), verdictRefused},
		"incarnation missing":      {wrapped(domain.ErrDeletionPreconditionRequired), verdictRefused},
		"deletion inactive":        {wrapped(domain.ErrDeletionInactive), verdictRefused},
		"held by another run":      {wrapped(domain.ErrDeletionBusy), verdictRefused},
		"target of the receipt":    {wrapped(domain.ErrDeletionTargetMismatch), verdictFailed},
		"evaluation fixture":       {wrapped(domain.ErrFixtureDeletionRequired), verdictRefused},
		"document in work":         {wrapped(domain.ErrLiveVectorMutation), verdictRefused},
		"service conflict":         {&client.APIError{StatusCode: http.StatusConflict, Code: "conflict"}, verdictRefused},
		"service precondition":     {&client.APIError{StatusCode: http.StatusPreconditionFailed, Code: "precondition"}, verdictRefused},
		"service needs qualifier":  {&client.APIError{StatusCode: http.StatusPreconditionRequired, Code: "precondition"}, verdictRefused},
		"service busy":             {&client.APIError{StatusCode: http.StatusServiceUnavailable, Code: "busy"}, verdictRefused},
		"service unavailable":      {&client.APIError{StatusCode: http.StatusServiceUnavailable, Code: "unavailable"}, verdictFailed},
		"service storage":          {&client.APIError{StatusCode: http.StatusServiceUnavailable, Code: "storage"}, verdictFailed},
		"service internal":         {&client.APIError{StatusCode: http.StatusInternalServerError, Code: "internal"}, verdictFailed},
		"service credentials":      {&client.APIError{StatusCode: http.StatusUnauthorized, Code: "unauthorized"}, verdictFailed},
		"no vector store":          {wrapped(domain.ErrVectorStorageUnavailable), verdictFailed},
		"no file store":            {wrapped(domain.ErrFileStorageUnavailable), verdictFailed},
		"writers frozen":           {wrapped(domain.ErrWritersFrozen), verdictFailed},
		"lost database":            {errors.New("connection refused"), verdictFailed},
		"time limit":               {wrapped(context.DeadlineExceeded), verdictFailed},
		"canceled":                 {wrapped(context.Canceled), verdictFailed},
		"absent, then no database": {errors.Join(domain.ErrDocumentNotFound, &pgstore.WriterOperationFinishError{}), verdictFailed},
		"busy, then no database":   {errors.Join(domain.ErrDeletionBusy, &pgstore.WriterOperationFinishError{}), verdictFailed},
		"time limit and absent":    {errors.Join(domain.ErrDocumentNotFound, context.DeadlineExceeded), verdictFailed},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, judge(tc.err))
		})
	}
}

type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAnOutputThatCannotBeWrittenIsReported(t *testing.T) {
	d := &scripted{answer: func(context.Context, string) error { return nil }}
	err := deleteAll(context.Background(), d, bareTargets(2), time.Minute, brokenPipe{})
	require.ErrorContains(t, err, "broken pipe")
	require.Len(t, d.calls, 2, "the deletions do not depend on the report")
}

func TestCleanupCLIGoesOnPastDocumentsTheDatabaseRefuses(t *testing.T) {
	c := cleanupDatabase(t)
	absent := uuid.NewString()
	first, _ := liveDocument(t, c, "first of the list")
	second, _ := liveDocument(t, c, "second of the list")

	var out bytes.Buffer
	err := runArgs([]string{absent, first, second}, &out)
	require.ErrorIs(t, err, domain.ErrDocumentNotFound)
	require.EqualError(t, err, "1 of 3 documents not deleted (1 not found)")
	require.False(t, documentExists(t, c, first))
	require.False(t, documentExists(t, c, second))
	require.Equal(t, []string{
		"not_found\t" + absent + "\tdocument not found",
		"deleted\t" + first,
		"deleted\t" + second,
	}, lines(&out))

	// After activation a live document needs its incarnation. The refusal of the
	// bare ID leaves the document alone and the qualified request that follows
	// deletes it.
	require.NoError(t, runArgs([]string{"--activate-deletion"}, &bytes.Buffer{}))
	live, incarnation := liveDocument(t, c, "needs its incarnation")
	out.Reset()
	err = runArgs([]string{live, live + "@" + uuid.NewString(), live + "@" + incarnation}, &out)
	require.ErrorIs(t, err, domain.ErrDeletionPreconditionRequired)
	require.ErrorIs(t, err, domain.ErrDeletionPreconditionFailed)
	require.EqualError(t, err, "2 of 3 documents not deleted (2 refused)")
	require.False(t, documentExists(t, c, live))
	got := lines(&out)
	require.Len(t, got, 3)
	require.True(t, strings.HasPrefix(got[0], "refused\t"+live+"\t"), got[0])
	require.True(t, strings.HasPrefix(got[1], "refused\t"+live+"@"), got[1])
	require.Equal(t, "deleted\t"+live+"@"+incarnation, got[2])

	// The receipt proves a finished deletion, so the same request repeated ends clean.
	out.Reset()
	require.NoError(t, runArgs([]string{live + "@" + incarnation}, &out))
	require.Equal(t, []string{"deleted\t" + live + "@" + incarnation}, lines(&out))
}

func TestCleanupCLIGoesOnPastADocumentInWork(t *testing.T) {
	c := cleanupDatabase(t)
	working, _ := liveDocument(t, c, "a worker still writes its vectors")
	last, _ := liveDocument(t, c, "last of the list")
	_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET scoped_vectors=FALSE,vector_mutation_pending=TRUE WHERE id=$1`, working)
	require.NoError(t, err)

	var out bytes.Buffer
	err = runArgs([]string{working, last}, &out)
	require.ErrorIs(t, err, domain.ErrLiveVectorMutation)
	require.True(t, documentExists(t, c, working))
	require.False(t, documentExists(t, c, last))
	require.Equal(t, []string{
		"refused\t" + working + "\t" + domain.ErrLiveVectorMutation.Error(),
		"deleted\t" + last,
	}, lines(&out))
}
