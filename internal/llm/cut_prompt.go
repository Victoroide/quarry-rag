package llm

import (
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/textutil"
)

// The fewest tokens that a model counts for one character, in twentieths of a token.
// Ten tokenizers of common models counted at least 0.68 tokens for four letters
// (English), 0.57 for a Chinese, Japanese or Korean character and 0.31 for one of the
// other dense scripts (Thai). The values are 12 to 19 percent lower, so that a whole
// prompt in a text that was not measured is hardly taken for a cut one.
const (
	leastTokenParts     = 3
	leastEastAsianParts = 10
	leastDenseParts     = 5
	partsOfToken        = 20
)

// cutPrompt reports whether a server that counted these input tokens read only a part
// of the prompt. Some servers drop the beginning of a prompt above the context window
// without an error, and Ollama then keeps about half a window.
//
// The count must include the tokens that a server took from its cache, as it does in
// the OpenAI form. Bedrock leaves them out, but it also refuses such a prompt.
func cutPrompt(r Request, usage *Usage) bool {
	if usage == nil || usage.InputTokens <= 0 {
		return false
	}
	parts := leastParts(r.System)
	for _, message := range r.Messages {
		for _, block := range message.Content {
			parts += leastParts(block.Text)
		}
	}
	return int(usage.InputTokens) < parts/partsOfToken
}

// limitSlack is how far below the output limit, in tokens, an answer that met it can end.
const limitSlack = 16

// endedEarly reports whether a server ended the answer for its length before the limit of
// the request. Its context window was full then, or it has a lower limit of its own.
func endedEarly(r Request, out *Response) bool {
	if out.StopReason != StopMaxTokens || out.Usage == nil || out.Usage.InputTokens <= 0 || out.Usage.OutputTokens <= 0 {
		return false
	}
	return int(max(out.Usage.OutputTokens, out.Usage.total-out.Usage.InputTokens)) < r.MaxTokens-limitSlack
}

// leastParts counts a run of one character once, because tokenizers have tokens for
// long runs of spaces, dots and lines.
func leastParts(text string) int {
	parts, last := 0, rune(-1)
	for _, r := range text {
		if r == last {
			continue
		}
		last = r
		switch {
		case !textutil.IsDenseScript(r):
			parts += leastTokenParts
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul):
			parts += leastEastAsianParts
		default:
			parts += leastDenseParts
		}
	}
	return parts
}
