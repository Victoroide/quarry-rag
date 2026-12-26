package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/embedder"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/outage"
	"github.com/Victoroide/quarry-rag/internal/retriever"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/smithy-go"
)

// asked names what a question was about, so that its failure can say which setting
// to look at. Every field is a setting name or a value of a model setting, never a
// secret.
type asked struct {
	// address, key and model are the names of the settings.
	address, key, model string
	// others are settings that can make a server refuse the request itself.
	others []string
	// modelName is the configured model.
	modelName string
	// limit is the time limit of the question, and limitSetting the setting that sets it.
	limit        time.Duration
	limitSetting string
	// dimensions is the configured size of an embedding.
	dimensions int
}

var (
	statusText     = regexp.MustCompile(`\bstatus (\d{3})\b`)
	dimensionsText = regexp.MustCompile(`got ([1-9]\d*) dimensions, want (\d+)`)
	addressText    = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S+`)
	awsCodeText    = regexp.MustCompile(`^[A-Za-z0-9]{3,64}$`)
)

// explain says in plain words why a question got no answer. It never repeats the
// text of err. The text of an error of a client library can hold an address, a key
// or a part of an answer, so each failure is known by its kind and the sentence is
// written here. A failure of an unknown kind gets a sentence that shows nothing.
func explain(err error, q asked) string {
	switch {
	case errors.Is(err, domain.ErrCredentialsUnavailable):
		// The search for credentials has limits of its own, so this comes first.
		return "no credentials for AWS were found; give this command the same ones as the service"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, domain.ErrUpstreamTimeout):
		return fmt.Sprintf("no answer within %s%s", seconds(q.limit), inBrackets(q.limitSetting))
	case errors.Is(err, context.Canceled):
		return "stopped before the answer came"
	}
	var profile awsconfig.SharedConfigProfileNotExistError
	if errors.As(err, &profile) {
		return "the AWS profile does not exist here; check AWS_PROFILE and the files of the AWS login"
	}
	// The code of AWS says more than the HTTP status that comes with it.
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && awsCodeText.MatchString(apiErr.ErrorCode()) {
		return "AWS answered " + apiErr.ErrorCode() + checkSetting(q.model, "AWS_REGION", "the rights of the AWS login")
	}
	if status := statusOf(err); status >= 300 {
		return explainStatus(status, q)
	}
	var cfgErr *config.Error
	switch {
	case errors.Is(err, domain.ErrEmbeddingDenied):
		return "the server refused the key or the permission (HTTP status 401 or 403)" + checkSetting(q.key)
	case errors.Is(err, embedder.ErrInvalidEmbedding):
		return explainVector(err, q)
	case errors.Is(err, llm.ErrDamagedResponse):
		return "the answer is not what this kind of server sends: it is no JSON, or it lacks the fields" + checkSetting(q.address)
	case errors.Is(err, llm.ErrConnectionFailed), outage.Away(err), domain.ClassifyNetError(err) != domain.NetCauseNone:
		return "no answer from the server" + causeOf(err) + isRunning(q.address)
	case errors.As(err, &cfgErr):
		if safe, ok := config.SafeError(err); ok {
			return safe
		}
	case errors.Is(err, domain.ErrModelFailed), slices.Contains([]string{retriever.RerankCauseInvalidResponse, retriever.RerankCauseIncomplete}, retriever.RerankCause(err)):
		return "the server answered with an error or without the expected fields" + checkSetting(q.model, q.address)
	}
	return "the request failed for a reason that this command does not show, because it could name a secret" + checkSetting(q.model, q.address)
}

// explainStatus words the HTTP status of an answer.
func explainStatus(status int, q asked) string {
	suffix := fmt.Sprintf(" (HTTP status %d)", status)
	switch {
	case (status == 401 || status == 403) && q.key != "":
		return "the server refused the key" + suffix + checkSetting(q.key)
	case status >= 300 && status < 400:
		return "the server sends the request to another address" + suffix + checkSetting(q.address)
	case status == 404 && q.modelName != "":
		return "the server does not know the model " + printable(q.modelName) + suffix + checkSetting(q.model, q.address)
	case status == 404:
		return "the server has nothing at this address" + suffix + checkSetting(q.address)
	case status == 408 || status == 504:
		return "the server did not answer in time" + suffix
	case status == 429:
		return "the server is busy and asks to wait" + suffix
	case status >= 500:
		return "the server failed" + suffix
	}
	return "the server refused the request" + suffix + checkSetting(append([]string{q.model, q.address}, q.others...)...)
}

// explainVector words an embedding that cannot be used, naming both sizes when the
// error holds them.
func explainVector(err error, q asked) string {
	if m := dimensionsText.FindStringSubmatch(err.Error()); m != nil {
		return fmt.Sprintf("the model returns %s dimensions, but EMBEDDING_DIMENSIONS is %s", m[1], m[2])
	}
	return "the server answered without a usable vector" + checkSetting(q.model)
}

// statusOf returns the HTTP status that err carries, or 0. Only the digits are read.
func statusOf(err error) int {
	var rerank *llm.RerankStatusError
	if errors.As(err, &rerank) && rerank.Status != 0 {
		return rerank.Status
	}
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) && response.HTTPStatusCode() != 0 {
		return response.HTTPStatusCode()
	}
	if m := statusText.FindStringSubmatch(err.Error()); m != nil {
		status, convErr := strconv.Atoi(m[1])
		if convErr == nil && status >= 100 && status <= 599 {
			return status
		}
	}
	return 0
}

// causeOf names the kind of a network failure, for example a refused connection.
func causeOf(err error) string {
	if cause := domain.ClassifyNetError(err).String(); cause != "" {
		return " (" + cause + ")"
	}
	return ""
}

// checkSetting points at the settings to look at, without the empty names.
func checkSetting(names ...string) string {
	var named []string
	for _, name := range names {
		if name != "" {
			named = append(named, name)
		}
	}
	if len(named) == 0 {
		return ""
	}
	return "; check " + enumerate(named)
}

// isRunning asks whether the server runs and whether its address is right.
func isRunning(address string) string {
	if address == "" {
		return "; is the server running?"
	}
	return "; is the server running, and is " + address + " right?"
}

func inBrackets(setting string) string {
	if setting == "" {
		return ""
	}
	return " (" + setting + ")"
}

// seconds writes a time limit, for example "15 s" or "1.5 s".
func seconds(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + " s"
}

// printable cuts a setting value that goes into a sentence: no control characters,
// at most 80 characters.
func printable(value string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value)
	if runes := []rune(clean); len(runes) > 80 {
		return string(runes[:80]) + "…"
	}
	return clean
}

// scrubber removes what must not be printed from a line: the secrets that the
// settings hold, and every address. It is the last step before a line is written, so
// that a sentence that names too much still leaks nothing.
type scrubber struct{ secrets []string }

// minSecret is the shortest value that the last step looks for. A shorter one, such as
// the key "none" of a server without keys, is also a word of the sentences. No
// sentence takes a value from an error, so nothing depends on this step alone.
const minSecret = 8

func newScrubber(cfg *config.Config) scrubber {
	var s scrubber
	add := func(values ...string) {
		for _, value := range values {
			if len(value) >= minSecret {
				s.secrets = append(s.secrets, value)
			}
		}
	}
	add(cfg.OpenAIAPIKey, cfg.OpenAIEmbeddingAPIKey, cfg.RerankAPIKey, cfg.PineconeAPIKey, cfg.CitationSupportToken, cfg.ServiceToken)
	add(cfg.ServiceTokens...)
	add(cfg.OpenAIBaseURL, cfg.OpenAIEmbeddingBaseURL, cfg.RerankBaseURL, cfg.OCRBaseURL, cfg.DatabaseURL)
	for _, address := range []string{cfg.OpenAIBaseURL, cfg.OpenAIEmbeddingBaseURL, cfg.RerankBaseURL, cfg.OCRBaseURL, cfg.DatabaseURL} {
		if parsed, err := url.Parse(address); err == nil && parsed.User != nil {
			password, _ := parsed.User.Password()
			add(password)
		}
	}
	add(cfg.AWSAccessKeyID, cfg.AWSSecretKey, cfg.AWSSessionToken)
	// Longest first, so that an address goes before the password inside it.
	slices.SortStableFunc(s.secrets, func(a, b string) int { return len(b) - len(a) })
	return s
}

// clean returns text without secrets and addresses.
func (s scrubber) clean(text string) string {
	for _, secret := range s.secrets {
		text = strings.ReplaceAll(text, secret, "***")
	}
	return addressText.ReplaceAllString(text, "***")
}
