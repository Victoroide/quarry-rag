package handler

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/Victoroide/quarry-rag/internal/pipeline"
)

const (
	maxHistoryTurns = 10
	maxHistoryBytes = 8000
	// maxRawHistoryBytes has room for texts with each byte escaped, and for the
	// names, roles and white space around them.
	maxRawHistoryBytes = 6*maxHistoryBytes + 8<<10
	historyTooLarge    = "history must have at most 10 turns and 8000 bytes of text"
)

// conversationHistory is the optional list of earlier turns of a request. It
// decodes itself, because a body is checked for unknown and repeated fields at
// its top level only. No list, null and an empty list all mean no earlier turns.
type conversationHistory []pipeline.Turn

// UnmarshalJSON implements json.Unmarshaler. A refusal names the position of a
// turn and never repeats its text.
func (h *conversationHistory) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		return nil
	}
	if !bytes.HasPrefix(data, []byte("[")) {
		return fieldError{"history must be an array"}
	}
	elements := jsonElements(data, maxHistoryTurns)
	if len(elements) > maxHistoryTurns {
		return fieldError{historyTooLarge}
	}
	turns := make(conversationHistory, len(elements))
	size := 0
	for i, raw := range elements {
		turn, refusal := decodeTurn(raw)
		if refusal != "" {
			return fieldError{fmt.Sprintf("history[%d]%s", i, refusal)}
		}
		if size += len(turn.Text); size > maxHistoryBytes {
			return fieldError{historyTooLarge}
		}
		turns[i] = turn
	}
	*h = turns
	return nil
}

// decodeTurn returns the refusal as the text that follows the position of the turn.
func decodeTurn(raw jsontext.Value) (turn pipeline.Turn, refusal string) {
	fields := make(map[string]jsontext.Value, 2)
	err := walkJSONObject(bytes.NewReader(raw), func(bool) {}, func(decoder *jsontext.Decoder, name, _ string) error {
		if name != "role" && name != "text" {
			return fmt.Errorf("json: unknown field %q", name)
		}
		value, readErr := decoder.ReadValue()
		fields[name] = value.Clone()
		return readErr
	})
	role, text := fields["role"], fields["text"]
	if err != nil || role == nil || text == nil {
		return turn, " must have exactly role and text"
	}
	if json.Unmarshal(role, &turn.Role) != nil || turn.Role != "user" && turn.Role != "assistant" {
		return turn, ".role must be user or assistant"
	}
	if json.Unmarshal(text, &turn.Text) != nil || strings.TrimSpace(turn.Text) == "" {
		return turn, ".text must be a string that is not blank"
	}
	return turn, ""
}

// validateHistory refuses earlier turns where no answer model can use them.
func validateHistory(req *QueryRequest, amb *llm.Ambassador, policy string) *APIError {
	if len(req.History) != 0 && (amb == nil || policy == config.QueryAnswerPolicyEvidenceOnly) {
		return &APIError{Error: "validation", Message: "history needs an answer model, which this service does not use"}
	}
	return nil
}

// searchedQuestion returns what a response says about the search question: nothing
// for a request without earlier turns.
func searchedQuestion(qc *pipeline.QueryContext) (string, pipeline.RewriteOutcome) {
	if qc.Rewrite == "" {
		return "", ""
	}
	return qc.SearchQuestion(), qc.Rewrite
}
