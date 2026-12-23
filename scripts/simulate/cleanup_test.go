package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// runOutcome is what a whole run of the simulation did.
type runOutcome struct {
	code   int
	exited bool
	output string
}

// simulateRun runs every scenario against the in-memory service, as main does,
// and returns the exit code and the text that the run printed.
func simulateRun(t *testing.T, policyName string) runOutcome {
	t.Helper()
	return simulateRunStoppedBy(t, policyName, nil)
}

// simulateRunStoppedBy runs the simulation with a context that stop can end.
func simulateRunStoppedBy(t *testing.T, policyName string, stop func(cancel context.CancelFunc)) runOutcome {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if stop != nil {
		stop(cancel)
	}
	guide, report := guideID, reportID
	guideWithMark, reportWithMark, mark := guideContent, reportContent, runMark
	exit, wait, previous, owned := exitProcess, workerWait, runCtx, ownership
	pass, count, scenarios, pages := passed, total, results, maxExistingPages
	t.Cleanup(func() {
		guideID, reportID = guide, report
		guideContent, reportContent, runMark = guideWithMark, reportWithMark, mark
		exitProcess, workerWait, runCtx, ownership = exit, wait, previous, owned
		passed, total, results, maxExistingPages = pass, count, scenarios, pages
	})
	guideID, reportID, passed, total, results = "", "", 0, 0, nil
	ownership.recorded, ownership.existing, ownership.created = false, nil, nil
	workerWait, runCtx = 0, ctx
	policy, err := expectedIngestPolicy(policyName)
	require.NoError(t, err)

	var outcome runOutcome
	exitProcess = func(code int) { panic(exitSignal{codeAfterCleanup(code)}) }
	outcome.output = captureOutput(t, func() {
		defer func() {
			if r := recover(); r != nil {
				signal, ok := r.(exitSignal)
				if !ok {
					panic(r)
				}
				outcome.code, outcome.exited = signal.code, true
			}
		}()
		exitProcess(simulate(policy))
	})
	return outcome
}

// captureOutput returns what fn writes to the standard output.
func captureOutput(t *testing.T, fn func()) string {
	t.Helper()
	original := os.Stdout
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = writer
	done := make(chan string)
	go func() {
		text, _ := io.ReadAll(reader)
		done <- string(text)
	}()
	defer func() { os.Stdout = original }()
	fn()
	require.NoError(t, writer.Close())
	return <-done
}

func TestARunDeletesWhatItCreated(t *testing.T) {
	for _, policy := range []string{"collection", "off"} {
		t.Run(policy, func(t *testing.T) {
			service := newMemoryService(t, policy)
			neighbor := service.seed("A document of someone else", "reference")
			outcome := simulateRun(t, policy)
			require.True(t, outcome.exited)
			require.Zero(t, outcome.code, outcome.output)
			require.Equal(t, []string{neighbor}, service.remaining(), "only the document that existed before the run is left")
			require.Contains(t, outcome.output, "[CLEANUP] deleting 1 document(s) that this run created")
			require.NotContains(t, outcome.output, "NOT DELETED")
			require.NotContains(t, service.deletes, neighbor)
		})
	}
}

func TestAFailedScenarioStillDeletesWhatTheRunCreated(t *testing.T) {
	service := newMemoryService(t, "collection")
	neighbor := service.seed("A document of someone else", "report")
	service.failQuery = true
	outcome := simulateRun(t, "")
	require.True(t, outcome.exited)
	require.Equal(t, 1, outcome.code)
	require.Contains(t, outcome.output, "[SCENARIO 5]")
	require.Contains(t, outcome.output, "RESULT:   FAIL")
	require.Contains(t, outcome.output, "[CLEANUP] deleting 2 document(s)")
	require.Equal(t, []string{neighbor}, service.remaining())
}

func TestAStoppedRunStillDeletesWhatItCreated(t *testing.T) {
	service := newMemoryService(t, "collection")
	outcome := simulateRunStoppedBy(t, "", func(cancel context.CancelFunc) { service.onQuery = cancel })
	require.True(t, outcome.exited)
	require.Equal(t, 1, outcome.code)
	require.Contains(t, outcome.output, "request error: Post")
	require.Contains(t, outcome.output, "context canceled")
	require.Contains(t, outcome.output, "[SCENARIO 5]", "the request that the stop interrupts fails")
	require.NotContains(t, outcome.output, "[SCENARIO 6]", "a stopped run sends no further scenario request")
	require.Empty(t, service.remaining(), "the cleanup does not depend on the context of the run")
}

func TestADocumentThatExistedBeforeTheRunIsNeverDeleted(t *testing.T) {
	for _, policy := range []string{"collection", "off"} {
		t.Run("documents with the same text stay under "+policy, func(t *testing.T) {
			service := newMemoryService(t, policy)
			kept := []string{service.seed(guideText, "reference"), service.seed(reportText, "report")}
			outcome := simulateRun(t, policy)
			require.Zero(t, outcome.code, outcome.output)
			require.ElementsMatch(t, kept, service.remaining())
		})
	}
	t.Run("the guide is not deleted by scenario 11 either", func(t *testing.T) {
		original := ownership
		t.Cleanup(func() { ownership = original })
		guide := uuid.NewString()
		ownership.recorded, ownership.existing = true, map[string]bool{guide: true}
		transport, counts := fakeService(t, map[string]canned{})
		result, exited := runScenario(t, transport, func() {
			guideID = guide
			scenario11()
		})
		require.True(t, exited)
		require.False(t, result.pass)
		require.Contains(t, result.reason, "the run did not create document "+guide)
		require.Empty(t, counts, "no request was sent")
	})
}

func TestADocumentThatAnotherClientUploadsDuringTheRunIsNeverDeleted(t *testing.T) {
	for _, inFlight := range []bool{true, false} {
		for _, text := range []string{guideText, reportText} {
			t.Run(fmt.Sprintf("in flight %v, %.8s", inFlight, text), func(t *testing.T) {
				service := newMemoryService(t, "collection")
				service.inFlight = inFlight
				service.afterList = &memoryDocument{ID: uuid.NewString(), DocType: "reference", Content: text}
				outcome := simulateRun(t, "")
				require.Zero(t, outcome.code, outcome.output)
				require.Equal(t, []string{service.afterList.ID}, service.remaining())
			})
		}
	}
}

func TestADocumentThatTheServiceDoesNotAcceptAsNewIsNeitherUsedNorDeleted(t *testing.T) {
	original := ownership
	t.Cleanup(func() { ownership = original })
	ownership.recorded, ownership.existing, ownership.created = true, nil, nil
	id := uuid.NewString()
	for name, scenario := range map[string]func(){"guide": scenario2, "report": scenario3} {
		t.Run(name, func(t *testing.T) {
			transport, _ := fakeService(t, map[string]canned{"POST /ingest": {status: 200, body: `{"document_id":"` + id + `","status":"already_ingested"}`}})
			result, exited := runScenario(t, transport, scenario)
			require.True(t, exited)
			require.Contains(t, result.reason, "document "+id+" is not a new one")
			require.Empty(t, ownership.created)
		})
	}
}

func TestEachRunMarksItsTexts(t *testing.T) {
	guide, report, mark := guideContent, reportContent, runMark
	t.Cleanup(func() { guideContent, reportContent, runMark = guide, report, mark })
	markDocuments()
	firstGuide, firstReport := guideContent, reportContent
	markDocuments()
	require.NotEqual(t, firstGuide, guideContent)
	require.NotEqual(t, firstReport, reportContent)
	require.Contains(t, guideContent, guideText)
	require.Contains(t, reportContent, reportText)
}

func TestARunStoppedDuringAnUploadDeletesTheDocument(t *testing.T) {
	service := newMemoryService(t, "collection")
	outcome := simulateRunStoppedBy(t, "", func(cancel context.CancelFunc) { service.onIngest = cancel })
	require.Equal(t, 1, outcome.code)
	require.Equal(t, 1, service.ingests, "a stopped run uploads nothing more")
	require.Contains(t, outcome.output, "[CLEANUP] deleting 1 document(s)")
	require.Empty(t, service.remaining())
}

func TestAnUploadWithoutAnAnswerIsNamed(t *testing.T) {
	transport, _ := fakeService(t, map[string]canned{"POST /ingest": {err: errors.New("connection reset")}})
	result, exited := runScenario(t, transport, scenario2)
	require.True(t, exited)
	require.Contains(t, result.reason, "connection reset (the service may have kept a document whose text names simulation run "+runMark)
}

func TestARedirectIsReportedAsTheAnswer(t *testing.T) {
	transport, address := http.DefaultTransport, baseURL
	t.Cleanup(func() { http.DefaultTransport, baseURL = transport, address })
	other := 0
	http.DefaultTransport, baseURL = ingestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "other.test" {
			other++
			return &http.Response{StatusCode: 200, Body: http.NoBody, Request: r}, nil
		}
		return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"http://other.test/"}}, Body: http.NoBody, Request: r}, nil
	}), "http://named.test"
	resp, _, err := doRequest("GET", "/health", nil)
	require.NoError(t, err)
	require.Equal(t, 307, resp.StatusCode)
	require.Zero(t, other)
}

func TestARepeatedUploadUnderTheOffPolicyIsDeletedOnce(t *testing.T) {
	service := newMemoryService(t, "off")
	outcome := simulateRun(t, "off")
	require.Zero(t, outcome.code, outcome.output)
	require.Empty(t, service.remaining())
	require.Len(t, service.deletes, 3, "the guide, the repeat and the report")
}

func TestADocumentThatCannotBeDeletedIsNamedAndFailsTheRun(t *testing.T) {
	service := newMemoryService(t, "collection")
	var reportDocument string
	service.refuse = func(doc memoryDocument) int {
		if doc.Content == reportContent {
			reportDocument = doc.ID
			return 500
		}
		return 0
	}
	outcome := simulateRun(t, "")
	require.True(t, outcome.exited)
	require.Equal(t, 1, outcome.code, "every scenario passed, but the report is still there")
	require.Contains(t, outcome.output, "SUMMARY: 15/15 scenarios passed")
	require.NotEmpty(t, reportDocument)
	require.Contains(t, outcome.output, "NOT DELETED "+reportDocument+": status=500")
	require.Contains(t, outcome.output, "CLEANUP FAILED: 1 document(s) created by this run still exist")
	require.Equal(t, []string{reportDocument}, service.remaining())
}

func TestEveryDocumentThatCannotBeDeletedIsNamed(t *testing.T) {
	service := newMemoryService(t, "collection")
	service.refuse = func(memoryDocument) int { return 503 }
	outcome := simulateRun(t, "")
	require.Equal(t, 1, outcome.code)
	for _, id := range service.remaining() {
		require.Contains(t, outcome.output, "NOT DELETED "+id+": status=503")
	}
	require.Len(t, service.remaining(), 2)
	require.Contains(t, outcome.output, "CLEANUP FAILED: 2 document(s)")
}

func TestARunThatCannotListTheExistingDocumentsCreatesNothing(t *testing.T) {
	service := newMemoryService(t, "collection")
	service.listCode = 401
	outcome := simulateRun(t, "")
	require.Equal(t, 1, outcome.code)
	require.Contains(t, outcome.output, "[SCENARIO 0] Record existing documents")
	require.Contains(t, outcome.output, "status=401, expected 200")
	require.Zero(t, service.ingests)
	require.Empty(t, service.remaining())
}

func TestTheListingOfExistingDocumentsFollowsEveryPage(t *testing.T) {
	service := newMemoryService(t, "collection")
	for i := range 2*documentListLimit + 50 {
		service.seed(fmt.Sprintf("document %d", i), "reference")
	}
	before := len(service.remaining())
	outcome := simulateRun(t, "")
	require.Zero(t, outcome.code, outcome.output)
	require.Equal(t, 3, service.listPages)
	require.Contains(t, outcome.output, fmt.Sprintf("%d documents exist", before))
	require.Len(t, service.remaining(), before, "all documents of the service are still there")
}

func TestARunThatCannotReadTheWholeListingCreatesNothing(t *testing.T) {
	service := newMemoryService(t, "collection")
	for i := range documentListLimit + 1 {
		service.seed(fmt.Sprintf("document %d", i), "reference")
	}
	pages := maxExistingPages
	t.Cleanup(func() { maxExistingPages = pages })
	maxExistingPages = 1
	outcome := simulateRun(t, "")
	require.Equal(t, 1, outcome.code)
	require.Contains(t, outcome.output, "cannot tell which ones it creates")
	require.Zero(t, service.ingests)
}

func TestClaimOnlyTakesDocumentsTheServiceAcceptedAsNew(t *testing.T) {
	original := ownership
	t.Cleanup(func() { ownership = original })
	known, fresh, again := uuid.NewString(), uuid.NewString(), uuid.NewString()
	ownership.recorded, ownership.existing, ownership.created = true, map[string]bool{known: true}, nil

	claim(202, ingestResp{DocumentID: known, Status: "processing"})
	claim(200, ingestResp{DocumentID: again, Status: "already_ingested"})
	claim(202, ingestResp{DocumentID: "not-a-uuid", Status: "processing"})
	claim(202, ingestResp{DocumentID: again, Status: "already_ingested"})
	require.Empty(t, ownership.created)

	claim(202, ingestResp{DocumentID: strings.ToUpper(fresh), Status: "processing"})
	claim(202, ingestResp{DocumentID: fresh, Status: "processing"})
	require.Equal(t, []string{fresh}, ownership.created, "claimed once, in canonical case")

	release(strings.ToUpper(fresh))
	require.Empty(t, ownership.created)

	ownership.recorded = false
	claim(202, ingestResp{DocumentID: fresh, Status: "processing"})
	require.Empty(t, ownership.created, "nothing is claimed before the listing is known")
}

func TestDeleteDocumentTreatsAMissingDocumentAsDeleted(t *testing.T) {
	service := newMemoryService(t, "collection")
	require.NoError(t, deleteDocument(context.Background(), uuid.NewString()))
	id := service.seed("x", "report")
	require.NoError(t, deleteDocument(context.Background(), id))
	require.Empty(t, service.remaining())
	service.refuse = func(memoryDocument) int { return 500 }
	id = service.seed("y", "report")
	require.ErrorContains(t, deleteDocument(context.Background(), id), "status=500")
}

func TestServiceBase(t *testing.T) {
	environment := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	for _, tc := range []struct {
		name string
		flag string
		env  map[string]string
		want string
		err  string
	}{
		{"default", "", nil, "http://localhost:8081", ""},
		{"port from the environment", "", map[string]string{"SERVER_PORT": "9090"}, "http://127.0.0.1:9090", ""},
		{"host from the environment", "", map[string]string{"SERVER_HOST": "10.0.0.5"}, "http://10.0.0.5:8081", ""},
		{"all interfaces connect through the loopback", "", map[string]string{"SERVER_HOST": "0.0.0.0", "SERVER_PORT": "9090"}, "http://127.0.0.1:9090", ""},
		{"flag wins over the environment", "http://example.test:7000", map[string]string{"SERVER_PORT": "9090"}, "http://example.test:7000", ""},
		{"trailing slash", "http://example.test:7000/", nil, "http://example.test:7000", ""},
		{"port out of range", "", map[string]string{"SERVER_PORT": "70000"}, "", "SERVER_PORT must be between 1 and 65535"},
		{"port not a number", "", map[string]string{"SERVER_PORT": "http"}, "", "SERVER_PORT must be between 1 and 65535"},
		{"flag without a scheme", "localhost:8081", nil, "", "absolute HTTP or HTTPS address"},
		{"flag with credentials", "http://user:pass@localhost:8081", nil, "", "absolute HTTP or HTTPS address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := serviceBase(tc.flag, environment(tc.env))
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestTheRunSendsItsRequestsToTheChosenAddress(t *testing.T) {
	service := newMemoryService(t, "collection")
	original := baseURL
	t.Cleanup(func() { baseURL = original })
	base, err := serviceBase("", func(key string) string { return map[string]string{"SERVER_PORT": "39123"}[key] })
	require.NoError(t, err)
	baseURL = base
	outcome := simulateRun(t, "")
	require.Zero(t, outcome.code, outcome.output)
	require.Equal(t, map[string]bool{"127.0.0.1:39123": true}, service.hosts)
	require.Contains(t, outcome.output, "Service: http://127.0.0.1:39123")
}
