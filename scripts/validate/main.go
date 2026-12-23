// Package main validates document retrieval queries against the live server.
//
//	go run ./scripts/validate                        (service at SERVER_HOST and SERVER_PORT, default localhost:8081)
//	go run ./scripts/validate -base <address> (service at another address)
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/config"
)

// defaultBase is the address of a service that listens on the default port.
const defaultBase = "http://localhost:8081"

type queryTest struct {
	name         string
	query        string
	expectedMode string
}

type queryResponse struct {
	Answer     string `json:"answer"`
	Mode       string `json:"mode"`
	ChunksUsed int    `json:"chunks_used"`
}

var queries = []queryTest{
	{"R1", "What systems does the archive guide describe?", "LOCAL"},
	{"R2", "Describe the network incident report", "LOCAL"},
	{"C1", "Which documents describe AWS Bedrock?", "GLOBAL"},
	{"C2", "Find documents describing Python and Spark", "GLOBAL"},
	{"C3", "Compare all reports about system recovery", "GLOBAL"},
	{"E1", "Compare reference guides with incident reports", "GLOBAL"},
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

// serviceBase returns the address of the service: the -base flag when it is
// given, otherwise the address that local clients use for the listener that
// SERVER_HOST and SERVER_PORT configure, and localhost:8081 when neither is set.
func serviceBase(flagValue string, getenv func(string) string) (string, error) {
	base := flagValue
	if base == "" {
		host, port := getenv("SERVER_HOST"), getenv("SERVER_PORT")
		if host == "" && port == "" {
			base = defaultBase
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

// statusFailure names the status of a refused query and the message that the
// service gave, when it gave one.
func statusFailure(status int, body []byte) string {
	var apiErr struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &apiErr) != nil || (apiErr.Error == "" && apiErr.Message == "") {
		return fmt.Sprintf("HTTP %d", status)
	}
	return fmt.Sprintf("HTTP %d %s: %s", status, truncate(apiErr.Error, 40), truncate(apiErr.Message, 200))
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// emptyBase reports whether -base was given without a value, as an unset
// variable of a script does. It must not select the default address.
func emptyBase(flags *flag.FlagSet) bool {
	empty := false
	flags.Visit(func(f *flag.Flag) { empty = empty || f.Name == "base" && f.Value.String() == "" })
	return empty
}

// run validates the queries and returns the exit code: 0 when every query
// passed, 1 when one failed and 2 for a mistake in the arguments.
func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	baseFlag := flags.String("base", "", "service base URL (default: SERVER_HOST and SERVER_PORT, else "+defaultBase+")")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "validate takes no arguments, only flags")
		return 2
	}
	if emptyBase(flags) {
		_, _ = fmt.Fprintln(stderr, "-base needs an address")
		return 2
	}
	baseURL, err := serviceBase(*baseFlag, getenv)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}

	passed := 0
	failed := 0

	_, _ = fmt.Fprintln(stdout, "=== Document Retrieval Query Validation ===")
	_, _ = fmt.Fprintf(stdout, "Testing %d queries against %s\n\n", len(queries), baseURL)

	for _, q := range queries {
		_, _ = fmt.Fprintf(stdout, "[%s] %s\n", q.name, q.query)
		line, ok := validateQuery(baseURL, getenv("SERVICE_TOKEN"), q)
		_, _ = fmt.Fprintf(stdout, "  %s\n", line)
		if ok {
			passed++
		} else {
			failed++
		}
	}

	_, _ = fmt.Fprintln(stdout, "\n=== Results ===")
	_, _ = fmt.Fprintf(stdout, "Passed: %d / %d\n", passed, len(queries))
	_, _ = fmt.Fprintf(stdout, "Failed: %d / %d\n", failed, len(queries))

	if failed > 0 {
		_, _ = fmt.Fprintln(stdout, "\nValidation failed")
		return 1
	}

	_, _ = fmt.Fprintln(stdout, "\nAll validation queries passed!")
	return 0
}

// validateQuery sends one query and returns the line that reports it and
// whether it passed. A query that fails to send, to be refused or to decode is
// reported with its error, status and message, and is not checked further: its
// empty fields say nothing about retrieval.
func validateQuery(baseURL, token string, q queryTest) (string, bool) {
	reqBody := map[string]interface{}{
		"query":      q.query,
		"max_chunks": 10,
	}
	bodyBytes, _ := json.Marshal(reqBody)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/query", bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Sprintf("ERROR: request: %v", err), false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Token", token)
	c := &http.Client{
		Timeout: 120 * time.Second,
		// A redirect is the answer of the service, and the report gives its status.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Sprintf("ERROR: %v", err), false
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return fmt.Sprintf("ERROR: read response: %v", readErr), false
	}
	if resp.StatusCode != http.StatusOK {
		return "ERROR: " + statusFailure(resp.StatusCode, body), false
	}

	var result queryResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Sprintf("ERROR: decode response: %v", err), false
	}

	var issues []string
	if result.ChunksUsed < 1 {
		issues = append(issues, fmt.Sprintf("chunks_used=%d (expected >= 1)", result.ChunksUsed))
	}
	if strings.ToUpper(result.Mode) != q.expectedMode {
		issues = append(issues, fmt.Sprintf("mode=%s (expected %s)", result.Mode, q.expectedMode))
	}
	if strings.Contains(result.Answer, "No relevant information found") {
		issues = append(issues, "answer contains 'No relevant information found'")
	}
	if len(issues) > 0 {
		return "FAIL - " + strings.Join(issues, ", "), false
	}
	return fmt.Sprintf("PASS - chunks=%d, mode=%s", result.ChunksUsed, result.Mode), true
}
