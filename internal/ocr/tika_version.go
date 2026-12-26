package ocr

import (
	"context"
	"net/http"
	"strings"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/outage"
)

// maxVersionRunes bounds the version that Version returns.
const maxVersionRunes = 80

// Version asks the server for its version and returns it as one line. A server that
// answers with anything but a short line of letters, digits and the signs of a version
// has none to show, and the result is empty. The errors are those of Check.
func (t *Tika) Version(ctx context.Context) (string, error) {
	answer, err := t.ask(ctx, tikaCheckTimeout, http.MethodGet, "/version", nil, "", maxTikaVersionBytes)
	if err != nil {
		return "", err
	}
	if err := outage.KeepStatus(statusError(answer.status), answer.status); err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(answer.body))
	if line == "" || len([]rune(line)) > maxVersionRunes || strings.ContainsFunc(line, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" ._-+/()", r)
	}) {
		return "", nil
	}
	return line, nil
}
