package llm

import (
	"github.com/Victoroide/quarry-rag/internal/domain"
)

// transportFailureText is the text of a request that got no answer. It keeps the
// beginning that the troubleshooting guide matches and adds the cause, in fixed
// words: the error of the transport names the host, port and address.
func transportFailureText(err error) string {
	const text = "openai: HTTP request failed"
	if cause := domain.ClassifyNetError(err); cause != domain.NetCauseNone {
		return text + ": " + cause.String()
	}
	return text
}
