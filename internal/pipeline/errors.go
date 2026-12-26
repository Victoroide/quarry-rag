package pipeline

import (
	"errors"
	"fmt"

	"github.com/Victoroide/quarry-rag/internal/llm"
)

// ErrSynthesisEmpty indicates that answer synthesis returned no text.
var ErrSynthesisEmpty = errors.New("synthesis returned no text")

// emptySynthesis is ErrSynthesisEmpty with the reason that the model or provider
// gave for stopping without text, when it gave one. The category and the status
// stay those of ErrSynthesisEmpty.
func emptySynthesis(result *llm.Response, limit int) error {
	switch result.StopReason {
	case llm.StopMaxTokens:
		if result.EndedEarly {
			return fmt.Errorf("%w: the model server stopped after %d output tokens, before the limit of %d, as with a full context window", ErrSynthesisEmpty, result.Usage.OutputTokens, limit)
		}
		return fmt.Errorf("%w: the model stopped at the limit of %d output tokens", ErrSynthesisEmpty, limit)
	case llm.StopContextExceeded:
		return fmt.Errorf("%w: the context window of the model was full", ErrSynthesisEmpty)
	case llm.StopRefused:
		return fmt.Errorf("%w: the model refused to answer", ErrSynthesisEmpty)
	case llm.StopFiltered:
		return fmt.Errorf("%w: the provider filtered the answer", ErrSynthesisEmpty)
	case llm.StopGuardrail:
		return fmt.Errorf("%w: a guardrail stopped the answer", ErrSynthesisEmpty)
	}
	return ErrSynthesisEmpty
}

// ErrEvidenceScopeChanged indicates evidence became unavailable before release.
var ErrEvidenceScopeChanged = errors.New("evidence scope changed during query")

// errExcerptNotRetrieved indicates a synthesis excerpt that is not among the
// retrieved evidence. No change of a document causes it, so it is not a reason
// to retry.
var errExcerptNotRetrieved = errors.New("synthesis excerpt is not among the retrieved evidence")

// errEvidenceOutsideScope indicates evidence that does not match the filters of
// its own query. Retrieval applies the same filters, so no change of a document
// causes it.
var errEvidenceOutsideScope = errors.New("evidence is outside the scope of the query")

// ErrSynthesisInputTooLarge indicates the serialized synthesis input and output reserve exceed the model context window.
var ErrSynthesisInputTooLarge = errors.New("synthesis input exceeds model context budget")

// ErrSynthesisProfileUnsupported indicates the synthesis input profile or capability does not match the routed model or provider.
var ErrSynthesisProfileUnsupported = errors.New("synthesis input profile is unsupported")

// ErrSynthesisCountFailed indicates pre-synthesis input token counting failed or exceeded its attempt ceiling.
var ErrSynthesisCountFailed = errors.New("synthesis input counting failed")
