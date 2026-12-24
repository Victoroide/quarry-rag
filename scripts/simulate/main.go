// Package main exercises document ingestion, filtering and deletion against a running service.
//
//	go run ./scripts/simulate                        (service at SERVER_HOST and SERVER_PORT, default localhost:8081)
//	go run ./scripts/simulate -base <address> (service at another address)
//
// The run deletes the documents that it created, also when a scenario fails or
// the run is stopped, and names each one that it could not delete. It never
// deletes a document that it did not create.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The texts that the simulation ingests, before a run adds its mark.
const (
	guideText  = "Reference Guide: Cedar Archive. Covers Python, gRPC, PostgreSQL, Docker, AWS S3, Redis, REST APIs and JWT. Describes four years of archival system operation and document preservation."
	reportText = "Incident Report: Cedar Archive. Describes a three-hour network outage. Systems: Python, gRPC, PostgreSQL, Docker, AWS. Follow-up: Redis caching, REST API health checks and recovery procedures."
)

// defaultBaseURL is the address of a service that listens on the default port.
const defaultBaseURL = "http://localhost:8081"

const (
	// databaseOpenTimeout matches service startup and bounds the connection check.
	databaseOpenTimeout = 30 * time.Second
	// databaseRetryWait is how long the database check waits before it reads a
	// document again.
	databaseRetryWait = 10 * time.Second
	// utf8ByteOrderMark is the one prefix Compose removes from an env file.
	utf8ByteOrderMark = "\ufeff"
)

// errUnclosedQuotedValue marks an env file error from another key's unclosed quote.
var errUnclosedQuotedValue = errors.New("a quoted value has no closing quote")

const (
	// reasonDocumentMissing identifies a missing row on a retry or refresh.
	reasonDocumentMissing = "document not found in DB"
	// reasonDocumentQuery identifies a read or scan error.
	reasonDocumentQuery = "document query failed"
	// reasonVerifyCanceled identifies a context that ended during verification.
	reasonVerifyCanceled = "verification canceled"
	// reasonNotCompleted identifies a successful refresh with an incomplete status.
	reasonNotCompleted = "document not completed after waiting"
	// reasonWrongDocType identifies a completed row with an unexpected type.
	reasonWrongDocType = "wrong doc_type"
)

// --- response types ---

type responseStatus struct{ StatusCode int }

type healthResp struct {
	Status   string `json:"status"`
	Pinecone string `json:"pinecone"`
	Neon     string `json:"neon"`
	S3       string `json:"s3"`
}

type ingestResp struct {
	DocumentID string `json:"document_id"`
	Status     string `json:"status"`
}

type scoredChunk struct {
	DocID      string   `json:"doc_id"`
	DocType    string   `json:"doc_type"`
	ChunkIndex int      `json:"chunk_index"`
	Score      float64  `json:"score"`
	MatchedBy  []string `json:"matched_by"`
	Text       string   `json:"text"`
}

type queryResp struct {
	Answer       string        `json:"answer"`
	Mode         string        `json:"mode"`
	ChunksUsed   int           `json:"chunks_used"`
	ScoredChunks []scoredChunk `json:"scored_chunks"`
}

type deleteResp struct {
	Deleted bool   `json:"deleted"`
	DocID   string `json:"doc_id"`
}

type fileResp struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// --- helpers ---

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

type scenarioResult struct {
	name   string
	pass   bool
	reason string
}

var (
	guideID  string
	reportID string
	passed   int
	total    int
	results  []scenarioResult

	// baseURL is the address of the service under test.
	baseURL = defaultBaseURL
	// runCtx ends when the run is stopped. The scenarios send their requests
	// with it, and the cleanup does not.
	runCtx = context.Background()

	// guideContent and reportContent are the texts of this run, and runMark is
	// what makes them its own.
	guideContent, reportContent = guideText, reportText
	runMark                     string
)

// markDocuments gives the texts of the run a mark that no other upload has. The
// service answers an upload of a text that it is still processing exactly as it
// answers a new one, so with a shared text the run could take the document of
// another client or of a second run for its own and delete it.
func markDocuments() {
	runMark = uuid.NewString()
	guideContent = guideText + " Simulation run " + runMark + "."
	reportContent = reportText + " Simulation run " + runMark + "."
}

// httpClient does not follow a redirect: it is the answer of the service, and
// the scenario reports its status.
func httpClient() *http.Client {
	return &http.Client{
		Timeout:       120 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// cleanupTimeout bounds the deletion of the documents that the run created,
// which must still happen after the run was stopped.
const cleanupTimeout = 60 * time.Second

// documentListLimit is the page size of the listing of the documents that exist
// before the run, and maxExistingPages bounds how many pages it reads.
const documentListLimit = 1000

var maxExistingPages = 100

// workerWait is how long the run waits for the worker before it reads the database.
var workerWait = 5 * time.Second

// ownership records which documents the run may delete. A document belongs to
// the run only when the service accepted it as new after the listing of the
// documents that existed before the run.
var ownership struct {
	// recorded is true once the documents that existed before the run are known.
	recorded bool
	existing map[string]bool
	// created lists the documents that the run made and has not deleted, in
	// the order that it made them.
	created []string
}

// foreign reports whether the run did not create id, so it must not delete it.
func foreign(id string) bool {
	return ownership.recorded && !slices.Contains(ownership.created, strings.ToLower(id))
}

// claim records that the run made the document id, when the response shows it.
// An answer that names an existing document or a document of the listing is
// not claimed, so the run never deletes it.
func claim(status int, ir ingestResp) {
	if !ownership.recorded || status != http.StatusAccepted || ir.Status != "processing" || !isValidUUID(ir.DocumentID) {
		return
	}
	id := strings.ToLower(ir.DocumentID)
	if ownership.existing[id] || slices.Contains(ownership.created, id) {
		return
	}
	ownership.created = append(ownership.created, id)
}

// notCreated explains why the run does not go on with a document: its text is
// new, so the service must accept it as a new document.
func notCreated(status int, ir ingestResp) string {
	return fmt.Sprintf("status=%d resp_status=%q: document %s is not a new one, so the run does not use or delete it", status, ir.Status, ir.DocumentID)
}

// release forgets a document that the run deleted or that was already gone.
func release(id string) {
	ownership.created = slices.DeleteFunc(ownership.created, func(owned string) bool { return owned == strings.ToLower(id) })
}

func doRequest(method, path string, body interface{}) (*responseStatus, []byte, error) {
	return doRequestContext(runCtx, method, path, body)
}

// ingest uploads a document. The upload outlives a stop of the run, because the
// service keeps a document that it accepted even when nobody reads its answer.
func ingest(body interface{}) (*responseStatus, []byte, error) {
	if err := runCtx.Err(); err != nil {
		return nil, nil, err
	}
	resp, respBody, err := doRequestContext(context.WithoutCancel(runCtx), http.MethodPost, "/ingest", body)
	if err != nil {
		err = fmt.Errorf("%w (the service may have kept a document whose text names simulation run %s)", err, runMark)
	}
	return resp, respBody, err
}

func doRequestContext(ctx context.Context, method, path string, body interface{}) (*responseStatus, []byte, error) {
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, reqBody)
	if err != nil {
		return nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Service-Token", os.Getenv("SERVICE_TOKEN"))
	resp, err := httpClient().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return &responseStatus{StatusCode: resp.StatusCode}, nil, err
	}
	return &responseStatus{StatusCode: resp.StatusCode}, respBody, nil
}

// exitProcess ends the run. A failed scenario reaches it through printScenario.
// main replaces it with exitAfterCleanup, and tests replace it with their own.
var exitProcess = os.Exit

// exitAfterCleanup deletes what the run created and then ends the run.
func exitAfterCleanup(code int) { os.Exit(codeAfterCleanup(code)) }

// codeAfterCleanup deletes what the run created and returns the exit code. A
// document that cannot be deleted turns a passing run into a failing one.
func codeAfterCleanup(code int) int {
	if failures := cleanupCreated(); failures > 0 && code == 0 {
		return 1
	}
	return code
}

// cleanupCreated deletes the documents that the run created and returns how
// many it could not delete, naming each of them.
func cleanupCreated() int {
	pending := slices.Clone(ownership.created)
	if len(pending) == 0 {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), cleanupTimeout)
	defer cancel()
	fmt.Printf("\n[CLEANUP] deleting %d document(s) that this run created\n", len(pending))
	failures := 0
	for i := len(pending) - 1; i >= 0; i-- {
		id := pending[i]
		if err := deleteDocument(ctx, id); err != nil {
			failures++
			fmt.Printf("  NOT DELETED %s: %v\n", id, err)
			continue
		}
		release(id)
		fmt.Printf("  deleted %s\n", id)
	}
	if failures > 0 {
		fmt.Printf("CLEANUP FAILED: %d document(s) created by this run still exist; delete them with scripts/cleanup\n", failures)
	}
	return failures
}

// deleteDocument deletes id. A document that is already gone counts as deleted.
func deleteDocument(ctx context.Context, id string) error {
	resp, body, err := doRequestContext(ctx, http.MethodDelete, "/documents/"+id, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	var deleted deleteResp
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &deleted) != nil || !deleted.Deleted || deleted.DocID != id {
		return fmt.Errorf("status=%d deleted=%v", resp.StatusCode, deleted.Deleted)
	}
	return nil
}

func printScenario(num int, name, method, path string, reqBody interface{}, status int, respBody []byte, pass bool, reason string) {
	total++
	result := scenarioResult{name: name, pass: pass, reason: reason}
	results = append(results, result)

	fmt.Printf("\n[SCENARIO %d] %s\n", num, name)
	reqStr := ""
	if reqBody != nil {
		b, _ := json.Marshal(reqBody)
		reqStr = " " + truncate(string(b), 120)
	}
	fmt.Printf("REQUEST:  %s %s%s\n", method, path, reqStr)
	fmt.Printf("RESPONSE: %d   %s\n", status, truncate(string(respBody), 300))

	if pass {
		passed++
		fmt.Printf("RESULT:   PASS\n")
	} else {
		fmt.Printf("RESULT:   FAIL   %s\n", reason)
		fmt.Printf("\nFull response body:\n%s\n", string(respBody))
		printSummary()
		exitProcess(1)
	}
}

// decodeResponse decodes body into v and returns a failure reason that names
// the status, or "" when the body decodes.
func decodeResponse(status int, body []byte, v any) string {
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Sprintf("status=%d body does not decode: %v", status, err)
	}
	return ""
}

// postDeleteQueryFailure explains why the query after a delete does not show
// that docID left retrieval, or returns "". A request error wins over any
// status, because the status may come with a body that could not be read.
func postDeleteQueryFailure(resp *responseStatus, body []byte, err error, docID string) string {
	if err != nil {
		return fmt.Sprintf("post-delete query failed: %v", err)
	}
	if resp.StatusCode != 200 {
		return fmt.Sprintf("post-delete query status=%d, expected 200", resp.StatusCode)
	}
	var qr queryResp
	if reason := decodeResponse(resp.StatusCode, body, &qr); reason != "" {
		return "post-delete query " + reason
	}
	for _, sc := range qr.ScoredChunks {
		if sc.DocID == docID {
			return fmt.Sprintf("guide doc_id=%s still in scored_chunks after delete", docID)
		}
	}
	return ""
}

func printSummary() {
	fmt.Printf("\n════════════════════════════════════════\n")
	fmt.Printf("SUMMARY: %d/%d scenarios passed\n", passed, total)
	fmt.Printf("════════════════════════════════════════\n")
}

// envFileValue reads statements from .env data as Compose reads an env_file
// and returns the value of key. One leading UTF-8 byte order mark is ignored,
// and statements may start with "export". Other keys' values are skipped,
// including quoted values that span lines. One pair of matching single or
// double quotes is removed from the key's value, and inside single quotes a
// backslash before "'" is removed; nothing is expanded. A value of the key
// that spans lines, text after its closing quote, a repeated key, a key
// followed by ":" or written without "=", spaces around "=" including any
// whitespace Compose skips after it (tab, vertical tab, form feed, carriage
// return, U+0085 or a no-break space), inline comments, "$" or "\" outside
// single quotes, an unclosed quote anywhere in the file, an "export" followed
// only by whitespace other than a line break at the end of the file, and a key
// name that Compose rejects, such as one with a quote, "#" or a space inside,
// are errors that name the line, never the value.
func envFileValue(data []byte, key string) (value string, found bool, err error) {
	s := strings.TrimPrefix(string(data), utf8ByteOrderMark)
	i, line, firstLine := 0, 1, 0
	for {
		i, line = skipStatementStart(s, i, line)
		if i >= len(s) {
			return value, found, nil
		}
		stmtLine := line
		if next := skipExportPrefix(s, i); next != i {
			i = next
			if i >= len(s) {
				return "", false, fmt.Errorf("line %d: export has no key", stmtLine)
			}
		}
		sepRel := strings.IndexAny(s[i:], "=:\n")
		if sepRel < 0 {
			if strings.TrimSpace(s[i:]) == key {
				return "", false, fmt.Errorf("line %d: %s has no =", stmtLine, key)
			}
			if !composeKeyName(s[i:]) {
				return "", false, fmt.Errorf("line %d: a key has an unsupported character", stmtLine)
			}
			return value, found, nil
		}
		keyText := s[i : i+sepRel]
		sep := s[i+sepRel]
		i += sepRel
		switch sep {
		case '\n':
			if strings.TrimSpace(keyText) == key {
				return "", false, fmt.Errorf("line %d: %s has no =", stmtLine, key)
			}
			if !composeKeyName(keyText) {
				return "", false, fmt.Errorf("line %d: a key has an unsupported character", stmtLine)
			}
		case ':':
			if strings.TrimSpace(keyText) == key {
				return "", false, fmt.Errorf("line %d: replace %s: with %s=", stmtLine, key, key)
			}
			if !composeKeyName(keyText) {
				return "", false, fmt.Errorf("line %d: a key has an unsupported character", stmtLine)
			}
			i, line, err = skipOtherEnvValue(s, i+1, stmtLine, line)
			if err != nil {
				return "", false, err
			}
		case '=':
			if keyText != key {
				if strings.TrimSpace(keyText) == key {
					return "", false, fmt.Errorf("line %d: remove the spaces around %s=", stmtLine, key)
				}
				if !composeKeyName(keyText) {
					return "", false, fmt.Errorf("line %d: a key has an unsupported character", stmtLine)
				}
				i, line, err = skipOtherEnvValue(s, i+1, stmtLine, line)
				if err != nil {
					return "", false, err
				}
				continue
			}
			if found {
				return "", false, fmt.Errorf("line %d: %s is defined again (first on line %d)", stmtLine, key, firstLine)
			}
			valStart := i + 1
			valEnd := len(s)
			if nl := strings.IndexByte(s[valStart:], '\n'); nl >= 0 {
				valEnd = valStart + nl
			}
			parsed, parseErr := parseTargetEnvValue(s[valStart:valEnd], key, stmtLine)
			if parseErr != nil {
				return "", false, parseErr
			}
			value = parsed
			found = true
			firstLine = stmtLine
			i = valEnd
		}
	}
}

func isComposeSpace(r rune) bool {
	switch r {
	case '\t', '\v', '\f', '\r', ' ', '\u0085', '\u00a0':
		return true
	default:
		return false
	}
}

// composeKeyName reports whether Compose accepts text, the start of a
// statement up to its "=", ":" or line end, as a key name: Compose's
// whitespace, letters, numbers, "_", ".", "-", "[" and "]", with no space
// left inside once trailing whitespace is removed.
func composeKeyName(text string) bool {
	for _, r := range text {
		switch {
		case isComposeSpace(r), unicode.IsLetter(r), unicode.IsNumber(r), strings.ContainsRune("_.-[]", r):
		default:
			return false
		}
	}
	return !strings.Contains(strings.TrimRightFunc(text, unicode.IsSpace), " ")
}

func skipComposeSpace(s string, i int) int {
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !isComposeSpace(r) {
			break
		}
		i += size
	}
	return i
}

func skipStatementStart(s string, i, line int) (next, nextLine int) {
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.IsSpace(r) {
			if r == '\n' {
				line++
			}
			i += size
			continue
		}
		if s[i] != '#' {
			return i, line
		}
		nl := strings.IndexByte(s[i:], '\n')
		if nl < 0 {
			return len(s), line
		}
		i += nl
	}
	return i, line
}

func skipExportPrefix(s string, i int) int {
	const prefix = "export"
	if !strings.HasPrefix(s[i:], prefix) || i+len(prefix) >= len(s) {
		return i
	}
	switch s[i+len(prefix)] {
	case '\t', '\n', '\f', '\r', ' ':
		return skipComposeSpace(s, i+len(prefix))
	default:
		return i
	}
}

func skipQuoted(s string, open int) (next, newlines int, ok bool) {
	if open < 0 || open >= len(s) || (s[open] != '"' && s[open] != '\'') {
		return 0, 0, false
	}
	quote := s[open]
	escaped := false
	for i := open + 1; i < len(s); i++ {
		b := s[i]
		if b == '\n' {
			newlines++
		}
		if escaped {
			escaped = false
			continue
		}
		if b == '\\' {
			escaped = true
			continue
		}
		if b == quote {
			return i + 1, newlines, true
		}
	}
	return len(s), newlines, false
}

func skipOtherEnvValue(s string, i, stmtLine, line int) (next, nextLine int, err error) {
	i = skipComposeSpace(s, i)
	if i < len(s) && (s[i] == '"' || s[i] == '\'') {
		after, newlines, ok := skipQuoted(s, i)
		if !ok {
			return 0, 0, fmt.Errorf("line %d: %w", stmtLine, errUnclosedQuotedValue)
		}
		return after, line + newlines, nil
	}
	nl := strings.IndexByte(s[i:], '\n')
	if nl < 0 {
		return len(s), line, nil
	}
	return i + nl, line, nil
}

func singleQuotedValue(content string) (string, bool) {
	var out strings.Builder
	out.Grow(len(content))
	escaped := false
	for i := 0; i < len(content); i++ {
		b := content[i]
		if escaped {
			if b != '\'' {
				out.WriteByte('\\')
			}
			out.WriteByte(b)
			escaped = false
			continue
		}
		if b == '\\' {
			escaped = true
			continue
		}
		if b == '\'' {
			return "", false
		}
		out.WriteByte(b)
	}
	if escaped {
		return "", false
	}
	return out.String(), true
}

func parseTargetEnvValue(right, key string, lineNum int) (string, error) {
	right = strings.TrimRightFunc(right, unicode.IsSpace)
	if first, _ := utf8.DecodeRuneInString(right); right != "" && isComposeSpace(first) {
		return "", fmt.Errorf("line %d: %s has a space after =", lineNum, key)
	}
	if strings.HasPrefix(right, `"`) || strings.HasPrefix(right, "'") {
		quote := right[0]
		if len(right) < 2 || right[len(right)-1] != quote {
			return "", fmt.Errorf("line %d: %s has an unmatched quote", lineNum, key)
		}
		content := right[1 : len(right)-1]
		if quote == '"' {
			if strings.ContainsAny(content, `$\`) {
				return "", fmt.Errorf(`line %d: %s contains $ or \, which env files expand; use single quotes`, lineNum, key)
			}
			if strings.ContainsRune(content, '"') {
				return "", fmt.Errorf("line %d: %s has an unmatched quote", lineNum, key)
			}
			return content, nil
		}
		parsed, ok := singleQuotedValue(content)
		if !ok {
			return "", fmt.Errorf("line %d: %s has an unmatched quote", lineNum, key)
		}
		return parsed, nil
	}
	if strings.ContainsAny(right, `$\`) {
		return "", fmt.Errorf(`line %d: %s contains $ or \, which env files expand; use single quotes`, lineNum, key)
	}
	if strings.Contains(right, " #") || strings.Contains(right, "\t#") {
		return "", fmt.Errorf("line %d: %s has an inline comment", lineNum, key)
	}
	return right, nil
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

type databaseSettings struct {
	url    string // DATABASE_URL
	schema string // DATABASE_SCHEMA, empty when unset
}

// loadDatabaseSettings reads DATABASE_URL and DATABASE_SCHEMA from .env in
// the working directory. A missing or unreadable file skips the check.
func loadDatabaseSettings() (databaseSettings, error) {
	// Read .env file manually (no external deps)
	data, err := os.ReadFile(".env")
	if err != nil {
		fmt.Printf("WARNING: could not read .env: %v\n", err)
		return databaseSettings{}, nil
	}
	dbURL, found, err := envFileValue(data, "DATABASE_URL")
	if err != nil {
		if errors.Is(err, errUnclosedQuotedValue) {
			if _, _, schemaErr := envFileValue(data, "DATABASE_SCHEMA"); schemaErr != nil && !errors.Is(schemaErr, errUnclosedQuotedValue) {
				return databaseSettings{}, fmt.Errorf(".env: %w", schemaErr)
			}
		}
		return databaseSettings{}, fmt.Errorf(".env: %w", err)
	}
	if !found || dbURL == "" {
		return databaseSettings{}, nil
	}
	if !isASCIILetter(dbURL[0]) {
		return databaseSettings{}, errors.New(".env: DATABASE_URL must start with a URL scheme or a connection keyword")
	}
	schema, _, err := envFileValue(data, "DATABASE_SCHEMA")
	if err != nil {
		return databaseSettings{}, fmt.Errorf(".env: %w", err)
	}
	if err := config.ValidateDatabaseSchema(schema); err != nil {
		return databaseSettings{}, fmt.Errorf(".env: %w", err)
	}
	return databaseSettings{url: dbURL, schema: schema}, nil
}

func documentsTable(schema string) string {
	if schema == "" {
		return "documents"
	}
	return pgx.Identifier{schema, "documents"}.Sanitize()
}

func databaseOpenFailureReason(err error) string {
	if errors.Is(err, pgstore.ErrMetadataSchema) {
		return "could not bind DATABASE_SCHEMA"
	}
	return "could not open the PostgreSQL client"
}

// sanitizeDatabaseError returns a read error without server messages or
// connection values. A missing row and a scan error keep their text. Any other
// error, including a server error and a failed new connection, is reduced to
// its failure classes and valid SQLSTATE codes.
func sanitizeDatabaseError(ctx context.Context, err error) error {
	var scanErr pgx.ScanArgError
	switch {
	case err == nil, errors.Is(err, pgx.ErrNoRows):
		return err
	case errors.As(err, &scanErr):
		return err
	default:
		return pgstore.ConnectionFailure(ctx, "read", err)
	}
}

// waitFor waits for d and returns nil, or returns the cause when ctx ends first.
func waitFor(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		return nil
	}
}

func isValidUUID(s string) bool { _, err := uuid.Parse(s); return err == nil }

func expectedIngestPolicy(value string) (domain.ContentDedup, error) {
	policy := domain.ContentDedup(value)
	switch policy {
	case "", domain.ContentDedupCollection:
		return domain.ContentDedupCollection, nil
	case domain.ContentDedupOff:
		return policy, nil
	default:
		return "", fmt.Errorf("INGEST_CONTENT_DEDUP must be collection or off")
	}
}

// serviceBase returns the address of the service: the -base flag when it is
// given, otherwise the address that local clients use for the listener that
// SERVER_HOST and SERVER_PORT configure, and localhost:8081 when neither is set.
func serviceBase(flagValue string, getenv func(string) string) (string, error) {
	base := flagValue
	if base == "" {
		host, port := getenv("SERVER_HOST"), getenv("SERVER_PORT")
		if host == "" && port == "" {
			base = defaultBaseURL
		} else {
			if port == "" {
				port = "8081"
			}
			if number, err := strconv.Atoi(port); err != nil || number < 1 || number > 65535 {
				return "", errors.New("SERVER_PORT must be between 1 and 65535")
			}
			cfg := config.Config{ServerHost: host, ServerPort: port}
			base = "http://" + cfg.LocalConnectAddr()
		}
	}
	if _, err := client.New(base); err != nil {
		return "", errors.New("the service address must be an absolute HTTP or HTTPS address without credentials, query or fragment")
	}
	return strings.TrimRight(base, "/"), nil
}

// emptyBase reports whether -base was given without a value, as an unset
// variable of a script does. It must not select the default address.
func emptyBase(flags *flag.FlagSet) bool {
	empty := false
	flags.Visit(func(f *flag.Flag) { empty = empty || f.Name == "base" && f.Value.String() == "" })
	return empty
}

func main() {
	flags := flag.NewFlagSet("simulate", flag.ContinueOnError)
	baseFlag := flags.String("base", "", "service base URL (default: SERVER_HOST and SERVER_PORT, else "+defaultBaseURL+")")
	if err := flags.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		os.Exit(2)
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "simulate takes no arguments, only flags")
		os.Exit(2)
	}
	if emptyBase(flags) {
		fmt.Fprintln(os.Stderr, "-base needs an address")
		os.Exit(2)
	}
	base, err := serviceBase(*baseFlag, os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	baseURL = base
	policy, err := expectedIngestPolicy(os.Getenv("INGEST_CONTENT_DEDUP"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A second signal ends the run at once, without waiting for the cleanup.
	go func() {
		<-ctx.Done()
		stop()
	}()
	runCtx = ctx
	exitProcess = exitAfterCleanup
	exitProcess(simulate(policy))
}

// simulate runs every scenario and returns the exit code of a run that did not
// stop at a failure.
func simulate(policy domain.ContentDedup) int {
	fmt.Println("═══════════════════════════════════════════════")
	fmt.Println("  Document Service Simulation")
	fmt.Printf("  Service: %s\n", baseURL)
	fmt.Println("═══════════════════════════════════════════════")

	markDocuments()
	// ── SCENARIO 1 ──
	scenario1()
	// Record what exists, so that the run deletes only what it creates
	recordExistingDocuments()
	// ── SCENARIO 2 ──
	scenario2()
	// ── SCENARIO 3 ──
	scenario3()
	// Wait and verify in Postgres
	verifyPostgres()
	// ── SCENARIO 4 ──
	scenario4(policy)
	// ── SCENARIO 5 ──
	scenario5()
	// ── SCENARIO 6 ──
	scenario6()
	// ── SCENARIO 7 ──
	scenario7()
	// ── SCENARIO 8 ──
	scenario8()
	// ── SCENARIO 9 ──
	scenario9()
	// ── SCENARIO 10 ──
	scenario10()
	// ── SCENARIO 11 ──
	scenario11()
	// ── SCENARIO 12 ──
	scenario12()
	// ── SCENARIO 13 ──
	scenario13()
	// ── SCENARIO 14 ──
	scenario14()

	printSummary()
	return 0
}

// recordExistingDocuments lists the documents that exist before the run. The
// run deletes only documents that it creates after this listing, so a document
// of the service is never mistaken for one of the run. A listing that fails or
// is too long to read ends the run before it creates anything.
func recordExistingDocuments() {
	const name = "Record existing documents"
	existing := map[string]bool{}
	after := ""
	for range maxExistingPages {
		path := fmt.Sprintf("/documents?limit=%d", documentListLimit)
		if after != "" {
			path += "&after=" + after
		}
		resp, body, err := doRequest("GET", path, nil)
		if err != nil {
			printScenario(0, name, "GET", path, nil, 0, nil, false, fmt.Sprintf("request error: %v", err))
			return
		}
		var page struct {
			Documents []struct {
				ID string `json:"document_id"`
			} `json:"documents"`
			NextAfter *string `json:"next_after"`
		}
		if resp.StatusCode != http.StatusOK {
			printScenario(0, name, "GET", path, nil, resp.StatusCode, body, false, fmt.Sprintf("status=%d, expected 200", resp.StatusCode))
			return
		}
		if reason := decodeResponse(resp.StatusCode, body, &page); reason != "" {
			printScenario(0, name, "GET", path, nil, resp.StatusCode, body, false, reason)
			return
		}
		for _, document := range page.Documents {
			existing[strings.ToLower(document.ID)] = true
		}
		if page.NextAfter == nil || *page.NextAfter == "" {
			ownership.existing, ownership.recorded = existing, true
			printScenario(0, name, "GET", "/documents", nil, resp.StatusCode, []byte(fmt.Sprintf("%d documents exist", len(existing))), true, "")
			return
		}
		after = *page.NextAfter
	}
	printScenario(0, name, "GET", "/documents", nil, 0, nil, false,
		fmt.Sprintf("more than %d documents exist, so the run cannot tell which ones it creates", documentListLimit*maxExistingPages))
}

// ── SCENARIO 1: Health check ──
func scenario1() {
	resp, body, err := doRequest("GET", "/health", nil)
	if err != nil {
		printScenario(1, "Health check", "GET", "/health", nil, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var h healthResp
	if reason := decodeResponse(resp.StatusCode, body, &h); reason != "" {
		printScenario(1, "Health check", "GET", "/health", nil, resp.StatusCode, body, false, reason)
		return
	}

	ok := resp.StatusCode == 200 && h.Status == "ok" && h.Pinecone == "ok" && h.Neon == "ok" && h.S3 == "ok"
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d health=%+v", resp.StatusCode, h)
	}
	printScenario(1, "Health check", "GET", "/health", nil, resp.StatusCode, body, ok, reason)
}

// ── SCENARIO 2: Ingest reference via JSON with explicit doc_type ──
func scenario2() {
	reqBody := map[string]interface{}{
		"content":  guideContent,
		"doc_type": "reference",
	}
	resp, body, err := ingest(reqBody)
	if err != nil {
		printScenario(2, "Ingest reference with doc_type=reference", "POST", "/ingest", reqBody, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var ir ingestResp
	if reason := decodeResponse(resp.StatusCode, body, &ir); reason != "" {
		printScenario(2, "Ingest reference with doc_type=reference", "POST", "/ingest", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	ok := (resp.StatusCode == 202 || resp.StatusCode == 200) && isValidUUID(ir.DocumentID)
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d doc_id=%q valid_uuid=%v", resp.StatusCode, ir.DocumentID, isValidUUID(ir.DocumentID))
	}
	claim(resp.StatusCode, ir)
	if ok && foreign(ir.DocumentID) {
		ok = false
		reason = notCreated(resp.StatusCode, ir)
	}
	guideID = ir.DocumentID
	printScenario(2, "Ingest reference with doc_type=reference", "POST", "/ingest", reqBody, resp.StatusCode, body, ok, reason)
}

// ── SCENARIO 3: Ingest report via JSON with explicit doc_type ──
func scenario3() {
	reqBody := map[string]interface{}{
		"content":  reportContent,
		"doc_type": "report",
	}
	resp, body, err := ingest(reqBody)
	if err != nil {
		printScenario(3, "Ingest report with doc_type=report", "POST", "/ingest", reqBody, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var ir ingestResp
	if reason := decodeResponse(resp.StatusCode, body, &ir); reason != "" {
		printScenario(3, "Ingest report with doc_type=report", "POST", "/ingest", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	ok := (resp.StatusCode == 202 || resp.StatusCode == 200) && isValidUUID(ir.DocumentID)
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d doc_id=%q valid_uuid=%v", resp.StatusCode, ir.DocumentID, isValidUUID(ir.DocumentID))
	}
	claim(resp.StatusCode, ir)
	if ok && foreign(ir.DocumentID) {
		ok = false
		reason = notCreated(resp.StatusCode, ir)
	}
	reportID = ir.DocumentID
	printScenario(3, "Ingest report with doc_type=report", "POST", "/ingest", reqBody, resp.StatusCode, body, ok, reason)
}

// Verify Postgres after ingest
func verifyPostgres() {
	fmt.Printf("\n... Waiting %v for worker to process ...\n", workerWait)
	if err := waitFor(runCtx, workerWait); err != nil {
		printScenario(0, "Postgres verify", "", "", nil, 0, nil, false, fmt.Sprintf("run stopped: %v", err))
		return
	}
	verifyConfiguredDatabase(runCtx)
}

// verifyConfiguredDatabase reads DATABASE_URL and DATABASE_SCHEMA from .env
// and verifies the ingested documents.
func verifyConfiguredDatabase(ctx context.Context) {
	settings, err := loadDatabaseSettings()
	if err != nil {
		printScenario(0, "Postgres verify", "", "", nil, 0, []byte(err.Error()), false, "could not read the database settings from .env")
		return
	}
	verifyDatabase(ctx, settings)
}

// rowQuerier is the query method of *pgstore.Pool that the document check uses.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// documentRow is one complete read of a document's status and doc_type.
type documentRow struct{ status, docType string }

// checkFailure is a failed document check: reason is the scenario failure
// reason and detail is the value-free text shown as the response body.
type checkFailure struct{ reason, detail string }

// documentCheck reads ingested documents and checks their status and doc_type.
type documentCheck struct {
	db    rowQuerier
	query string
	out   io.Writer
	wait  func(context.Context) error
}

// read returns one row. It scans into fresh variables and returns a zero row
// with any error, so a failed or partial scan never leaks values.
func (c documentCheck) read(ctx context.Context, id string) (documentRow, error) {
	var status, docType string
	if err := c.db.QueryRow(ctx, c.query, id).Scan(&status, &docType); err != nil {
		return documentRow{}, err
	}
	return documentRow{status: status, docType: docType}, nil
}

// readFailure classifies a failed read: an ended context first, then a
// missing row, then any other error.
func (c documentCheck) readFailure(ctx context.Context, err error) *checkFailure {
	if ctx.Err() != nil {
		return &checkFailure{reason: reasonVerifyCanceled, detail: context.Cause(ctx).Error()}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return &checkFailure{reason: reasonDocumentMissing, detail: err.Error()}
	}
	return &checkFailure{reason: reasonDocumentQuery, detail: sanitizeDatabaseError(ctx, err).Error()}
}

// pause waits before a second read and reports an ended context.
func (c documentCheck) pause(ctx context.Context) *checkFailure {
	if err := c.wait(ctx); err != nil {
		return &checkFailure{reason: reasonVerifyCanceled, detail: err.Error()}
	}
	return nil
}

func (c documentCheck) verify(ctx context.Context, id, expType string) *checkFailure {
	row, err := c.read(ctx, id)
	if err != nil {
		failure := c.readFailure(ctx, err)
		_, _ = fmt.Fprintf(c.out, "  DB check for %s: ERROR %s\n", id, failure.detail)
		if failure.reason != reasonDocumentMissing {
			return failure
		}
		_, _ = fmt.Fprintf(c.out, "  Waiting %d more seconds...\n", int(databaseRetryWait/time.Second))
		if stop := c.pause(ctx); stop != nil {
			return stop
		}
		row, err = c.read(ctx, id)
		if err != nil {
			failure = c.readFailure(ctx, err)
			_, _ = fmt.Fprintf(c.out, "  DB check retry for %s: ERROR %s\n", id, failure.detail)
			return failure
		}
	}
	_, _ = fmt.Fprintf(c.out, "  DB: id=%s status=%s doc_type=%s (expected=%s)\n", id, row.status, row.docType, expType)
	if row.status != "completed" {
		_, _ = fmt.Fprintf(c.out, "  WARNING: status is %q, not 'completed'. Waiting %d more seconds...\n",
			row.status, int(databaseRetryWait/time.Second))
		if stop := c.pause(ctx); stop != nil {
			return stop
		}
		refreshed, refreshErr := c.read(ctx, id)
		if refreshErr != nil {
			failure := c.readFailure(ctx, refreshErr)
			_, _ = fmt.Fprintf(c.out, "  DB retry for %s: ERROR %s\n", id, failure.detail)
			return failure
		}
		row = refreshed
		_, _ = fmt.Fprintf(c.out, "  DB retry: id=%s status=%s doc_type=%s\n", id, row.status, row.docType)
		if row.status != "completed" {
			return &checkFailure{reason: reasonNotCompleted, detail: "status=" + row.status}
		}
	}
	if row.docType != expType {
		return &checkFailure{reason: reasonWrongDocType, detail: fmt.Sprintf("doc_type=%s expected=%s", row.docType, expType)}
	}
	return nil
}

// verifyDatabase opens the service's PostgreSQL client, which validates
// DATABASE_URL and DATABASE_SCHEMA before it starts a pool, and checks the
// ingested documents.
func verifyDatabase(ctx context.Context, settings databaseSettings) {
	if settings.url == "" {
		fmt.Println("WARNING: DATABASE_URL not found, skipping Postgres verification")
		return
	}

	openCtx, cancel := context.WithTimeout(ctx, databaseOpenTimeout)
	corpus, err := pgstore.NewCorpusClient(openCtx, settings.url, settings.schema)
	cancel()
	if err != nil {
		printScenario(0, "Postgres verify", "", "", nil, 0, []byte(err.Error()), false, databaseOpenFailureReason(err))
		return
	}
	defer func() { _ = corpus.Close(ctx) }()
	check := documentCheck{
		db:    corpus.Pool,
		query: "SELECT status, doc_type FROM " + documentsTable(settings.schema) + " WHERE id = $1",
		out:   os.Stdout,
		wait:  func(waitCtx context.Context) error { return waitFor(waitCtx, databaseRetryWait) },
	}
	for _, doc := range []struct{ id, expType string }{{guideID, "reference"}, {reportID, "report"}} {
		if failure := check.verify(ctx, doc.id, doc.expType); failure != nil {
			printScenario(0, "Postgres verify", "", "", nil, 0, []byte(failure.detail), false, failure.reason)
			return
		}
	}
	fmt.Println("  Postgres verification: PASSED")
}

// ── SCENARIO 4: Repeat upload identity ──
func scenario4(policy domain.ContentDedup) {
	reqBody := map[string]interface{}{
		"content":  guideContent,
		"doc_type": "reference",
	}
	resp, body, err := ingest(reqBody)
	if err != nil {
		printScenario(4, "Repeat upload identity", "POST", "/ingest", reqBody, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var ir ingestResp
	decodeErr := json.Unmarshal(body, &ir)
	ok := decodeErr == nil && matchesRepeatIngest(policy, resp.StatusCode, ir, guideID)
	reason := ""
	if decodeErr == nil {
		claim(resp.StatusCode, ir)
	}
	switch {
	case !ok:
		reason = fmt.Sprintf("policy=%s status=%d resp_status=%q doc_id=%q guide_id=%q", policy, resp.StatusCode, ir.Status, ir.DocumentID, guideID)
	case policy != domain.ContentDedupOff:
	case foreign(ir.DocumentID):
		ok = false
		reason = notCreated(resp.StatusCode, ir)
	default:
		if err := deleteRepeatDocument(ir.DocumentID); err != nil {
			ok = false
			reason = err.Error()
		} else {
			release(ir.DocumentID)
		}
	}
	printScenario(4, "Repeat upload identity", "POST", "/ingest", reqBody, resp.StatusCode, body, ok, reason)
}

func matchesRepeatIngest(policy domain.ContentDedup, status int, response ingestResp, previousID string) bool {
	id, err := uuid.Parse(response.DocumentID)
	if err != nil {
		return false
	}
	previous, err := uuid.Parse(previousID)
	if err != nil {
		return false
	}
	if policy == domain.ContentDedupOff {
		return id != previous && status == http.StatusAccepted && response.Status == "processing"
	}
	return id == previous && ((status == http.StatusOK && response.Status == "already_ingested") ||
		(status == http.StatusAccepted && response.Status == "processing"))
}

func deleteRepeatDocument(id string) error {
	resp, body, err := doRequest(http.MethodDelete, "/documents/"+id, nil)
	if err != nil {
		return fmt.Errorf("delete repeated upload %s: %w", id, err)
	}
	var deleted deleteResp
	decodeErr := json.Unmarshal(body, &deleted)
	if resp.StatusCode != http.StatusOK || decodeErr != nil || !deleted.Deleted || deleted.DocID != id {
		return fmt.Errorf("delete repeated upload %s: status=%d deleted=%v", id, resp.StatusCode, deleted.Deleted)
	}
	return nil
}

// ── SCENARIO 5: Query with filter_doc_type=reference ──
func scenario5() {
	reqBody := map[string]interface{}{
		"query":           "Which references describe Python and gRPC?",
		"mode":            "auto",
		"filter_doc_type": "reference",
	}
	resp, body, err := doRequest("POST", "/query", reqBody)
	if err != nil {
		printScenario(5, "Query filter_doc_type=reference", "POST", "/query", reqBody, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var qr queryResp
	if reason := decodeResponse(resp.StatusCode, body, &qr); reason != "" {
		printScenario(5, "Query filter_doc_type=reference", "POST", "/query", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	ok := resp.StatusCode == 200
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d", resp.StatusCode)
		printScenario(5, "Query filter_doc_type=reference", "POST", "/query", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	// All scored_chunks must have doc_type=reference
	for _, sc := range qr.ScoredChunks {
		if sc.DocType != "reference" {
			ok = false
			reason = fmt.Sprintf("scored_chunk has doc_type=%q, expected reference", sc.DocType)
			break
		}
	}
	if ok && qr.ChunksUsed < 1 {
		ok = false
		reason = fmt.Sprintf("chunks_used=%d, expected >= 1", qr.ChunksUsed)
	}
	if ok && strings.Contains(qr.Answer, "No relevant information") {
		ok = false
		reason = "answer contains 'No relevant information'"
	}
	printScenario(5, "Query filter_doc_type=reference", "POST", "/query", reqBody, resp.StatusCode, body, ok, reason)
}

// ── SCENARIO 6: Query with filter_doc_type=report ──
func scenario6() {
	reqBody := map[string]interface{}{
		"query":           "What reports describe Python services and network outages?",
		"mode":            "auto",
		"filter_doc_type": "report",
	}
	resp, body, err := doRequest("POST", "/query", reqBody)
	if err != nil {
		printScenario(6, "Query filter_doc_type=report", "POST", "/query", reqBody, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var qr queryResp
	if reason := decodeResponse(resp.StatusCode, body, &qr); reason != "" {
		printScenario(6, "Query filter_doc_type=report", "POST", "/query", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	ok := resp.StatusCode == 200
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d", resp.StatusCode)
		printScenario(6, "Query filter_doc_type=report", "POST", "/query", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	for _, sc := range qr.ScoredChunks {
		if sc.DocType != "report" {
			ok = false
			reason = fmt.Sprintf("scored_chunk has doc_type=%q, expected report", sc.DocType)
			break
		}
	}
	if ok && qr.ChunksUsed < 1 {
		ok = false
		reason = fmt.Sprintf("chunks_used=%d, expected >= 1", qr.ChunksUsed)
	}
	printScenario(6, "Query filter_doc_type=report", "POST", "/query", reqBody, resp.StatusCode, body, ok, reason)
}

// ── SCENARIO 7: Semantic ranking — report req as query ──
func scenario7() {
	reqBody := map[string]interface{}{
		"query":           "Python, gRPC, PostgreSQL, Docker and AWS. Operational procedures for REST services and JWT authentication.",
		"mode":            "global",
		"filter_doc_type": "reference",
		"max_chunks":      10,
	}
	resp, body, err := doRequest("POST", "/query", reqBody)
	if err != nil {
		printScenario(7, "Semantic ranking (reference)", "POST", "/query", reqBody, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var qr queryResp
	if reason := decodeResponse(resp.StatusCode, body, &qr); reason != "" {
		printScenario(7, "Semantic ranking (reference)", "POST", "/query", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	ok := resp.StatusCode == 200
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d", resp.StatusCode)
		printScenario(7, "Semantic ranking (reference)", "POST", "/query", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	if len(qr.ScoredChunks) == 0 {
		ok = false
		reason = "scored_chunks is empty"
	}

	// Check sorted by score descending, unless a search for words took part in the order.
	joined := slices.ContainsFunc(qr.ScoredChunks, func(sc scoredChunk) bool { return len(sc.MatchedBy) > 0 })
	if ok && len(qr.ScoredChunks) > 1 && !joined {
		sorted := sort.SliceIsSorted(qr.ScoredChunks, func(i, j int) bool {
			return qr.ScoredChunks[i].Score > qr.ScoredChunks[j].Score
		})
		if !sorted {
			ok = false
			reason = "scored_chunks not sorted by score descending"
		}
	}

	// Check each chunk
	if ok {
		for _, sc := range qr.ScoredChunks {
			if sc.DocID == "" || sc.DocType != "reference" {
				ok = false
				reason = fmt.Sprintf("chunk missing doc_id or wrong doc_type=%q", sc.DocType)
				break
			}
		}
	}

	if ok && len(qr.ScoredChunks) > 0 {
		fmt.Printf("  Top reference doc_id=%s score=%.4f\n", qr.ScoredChunks[0].DocID, qr.ScoredChunks[0].Score)
	}
	printScenario(7, "Semantic ranking (reference)", "POST", "/query", reqBody, resp.StatusCode, body, ok, reason)
}

// ── SCENARIO 8: Related reports — document as query ──
func scenario8() {
	reqBody := map[string]interface{}{
		"query":           "An archive using Python, gRPC, PostgreSQL, Docker and AWS S3 experienced a network outage.",
		"mode":            "global",
		"filter_doc_type": "report",
		"max_chunks":      5,
	}
	resp, body, err := doRequest("POST", "/query", reqBody)
	if err != nil {
		printScenario(8, "Related reports (report)", "POST", "/query", reqBody, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var qr queryResp
	if reason := decodeResponse(resp.StatusCode, body, &qr); reason != "" {
		printScenario(8, "Related reports (report)", "POST", "/query", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	ok := resp.StatusCode == 200
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d", resp.StatusCode)
		printScenario(8, "Related reports (report)", "POST", "/query", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	// Check doc_type=report
	for _, sc := range qr.ScoredChunks {
		if sc.DocType != "report" {
			ok = false
			reason = fmt.Sprintf("scored_chunk doc_type=%q, expected report", sc.DocType)
			break
		}
	}

	// Check REPORT_ID appears
	if ok {
		found := false
		for _, sc := range qr.ScoredChunks {
			if sc.DocID == reportID {
				found = true
				break
			}
		}
		if !found {
			ok = false
			reason = fmt.Sprintf("reportID=%s not found in scored_chunks", reportID)
		}
	}
	printScenario(8, "Related reports (report)", "POST", "/query", reqBody, resp.StatusCode, body, ok, reason)
}

// ── SCENARIO 9: Document comparison ──
func scenario9() {
	reqBody := map[string]interface{}{
		"query": "Compare the archive reference guide and the incident report. List the differences in system coverage.",
		"mode":  "global",
	}
	resp, body, err := doRequest("POST", "/query", reqBody)
	if err != nil {
		printScenario(9, "Document comparison", "POST", "/query", reqBody, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var qr queryResp
	if reason := decodeResponse(resp.StatusCode, body, &qr); reason != "" {
		printScenario(9, "Document comparison", "POST", "/query", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	ok := resp.StatusCode == 200
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d", resp.StatusCode)
		printScenario(9, "Document comparison", "POST", "/query", reqBody, resp.StatusCode, body, false, reason)
		return
	}

	if qr.ChunksUsed < 2 {
		ok = false
		reason = fmt.Sprintf("chunks_used=%d, expected >= 2", qr.ChunksUsed)
	}
	if ok && qr.Answer == "" {
		ok = false
		reason = "answer is empty"
	}
	printScenario(9, "Document comparison", "POST", "/query", reqBody, resp.StatusCode, body, ok, reason)
}

// ── SCENARIO 10: File retrieval URL ──
func scenario10() {
	path := fmt.Sprintf("/documents/%s/file", guideID)
	resp, body, err := doRequest("GET", path, nil)
	if err != nil {
		printScenario(10, "File retrieval URL", "GET", path, nil, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}

	// Guide was ingested as JSON, so s3_key is null → expect 404
	ok := resp.StatusCode == 404
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d, expected 404 (no file for JSON-ingested doc)", resp.StatusCode)
	}
	if ok {
		var fr fileResp
		if err := json.Unmarshal(body, &fr); err != nil || (!strings.Contains(fr.Message, "no file stored") && !strings.Contains(fr.Error, "not_found")) {
			ok = false
			reason = "expected 'no file stored' message or not_found error"
		}
	}
	// The response can contain a signed download address.
	printScenario(10, "File retrieval URL", "GET", path, nil, resp.StatusCode, nil, ok, reason)
}

// ── SCENARIO 11: Delete document ──
func scenario11() {
	path := fmt.Sprintf("/documents/%s", guideID)
	if foreign(guideID) {
		printScenario(11, "Delete document", "DELETE", path, nil, 0, nil, false, fmt.Sprintf("the run did not create document %s, so it does not delete it", guideID))
		return
	}
	resp, body, err := doRequest("DELETE", path, nil)
	if err != nil {
		printScenario(11, "Delete document", "DELETE", path, nil, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var dr deleteResp
	if reason := decodeResponse(resp.StatusCode, body, &dr); reason != "" {
		printScenario(11, "Delete document", "DELETE", path, nil, resp.StatusCode, body, false, reason)
		return
	}

	ok := resp.StatusCode == 200 && dr.Deleted
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d deleted=%v", resp.StatusCode, dr.Deleted)
		printScenario(11, "Delete document", "DELETE", path, nil, resp.StatusCode, body, false, reason)
		return
	}
	release(guideID)

	// Verify: GET file should return 404
	filePath := fmt.Sprintf("/documents/%s/file", guideID)
	fileResp, _, fileErr := doRequest("GET", filePath, nil)
	if fileErr != nil || fileResp.StatusCode != 404 {
		status := 0
		if fileResp != nil {
			status = fileResp.StatusCode
		}
		reason = fmt.Sprintf("file endpoint returned %d after delete, expected 404", status)
		printScenario(11, "Delete document", "DELETE", path, nil, resp.StatusCode, body, false, reason)
		return
	}

	// Verify: query with filter_doc_type=reference should NOT contain GUIDE_ID
	queryBody := map[string]interface{}{
		"query":           "Python gRPC architecture",
		"filter_doc_type": "reference",
	}
	qResp, qBody, qErr := doRequest("POST", "/query", queryBody)
	if reason = postDeleteQueryFailure(qResp, qBody, qErr, guideID); reason != "" {
		ok = false
	}

	printScenario(11, "Delete document", "DELETE", path, nil, resp.StatusCode, body, ok, reason)
}

// ── SCENARIO 12: Delete non-existent document ──
func scenario12() {
	path := "/documents/" + uuid.NewString()
	resp, body, err := doRequest("DELETE", path, nil)
	if err != nil {
		printScenario(12, "Delete non-existent document", "DELETE", path, nil, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	ok := resp.StatusCode == 404
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d, expected 404", resp.StatusCode)
	}
	printScenario(12, "Delete non-existent document", "DELETE", path, nil, resp.StatusCode, body, ok, reason)
}

// ── SCENARIO 13: Invalid file type rejection ──
func scenario13() {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, _ := writer.CreateFormFile("file", "fake.csv")
	_, _ = part.Write([]byte("col1,col2\nval1," + runMark))
	_ = writer.Close()

	if err := runCtx.Err(); err != nil {
		printScenario(13, "Invalid file type rejection", "POST", "/ingest", nil, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	req, err := http.NewRequestWithContext(context.WithoutCancel(runCtx), "POST", baseURL+"/ingest", &buf)
	if err != nil {
		printScenario(13, "Invalid file type rejection", "POST", "/ingest", nil, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("X-Service-Token", os.Getenv("SERVICE_TOKEN"))
	resp, err := httpClient().Do(req)
	if err != nil {
		printScenario(13, "Invalid file type rejection", "POST", "/ingest", nil, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)

	// A service that accepts the file by mistake keeps a document of the run.
	var ir ingestResp
	if json.Unmarshal(body, &ir) == nil {
		claim(resp.StatusCode, ir)
	}
	ok := resp.StatusCode == 415
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d, expected 415", resp.StatusCode)
	}
	printScenario(13, "Invalid file type rejection", "POST", "/ingest", "multipart(fake.csv)", resp.StatusCode, body, ok, reason)
}

// ── SCENARIO 14: Health reflects real state ──
func scenario14() {
	resp, body, err := doRequest("GET", "/health", nil)
	if err != nil {
		printScenario(14, "Health reflects real state", "GET", "/health", nil, 0, nil, false, fmt.Sprintf("request error: %v", err))
		return
	}
	var h healthResp
	if reason := decodeResponse(resp.StatusCode, body, &h); reason != "" {
		printScenario(14, "Health reflects real state", "GET", "/health", nil, resp.StatusCode, body, false, reason)
		return
	}

	ok := resp.StatusCode == 200 && h.Status == "ok" && h.Pinecone == "ok" && h.Neon == "ok" && h.S3 == "ok"
	reason := ""
	if !ok {
		reason = fmt.Sprintf("status=%d health=%+v", resp.StatusCode, h)
	}
	printScenario(14, "Health reflects real state", "GET", "/health", nil, resp.StatusCode, body, ok, reason)
}
