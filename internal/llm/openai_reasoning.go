package llm

import (
	"strings"
	"unicode"
)

// Some servers send the reasoning of a model inside the answer, between these
// tags, and some chat templates put the start tag into the prompt instead.
const (
	reasoningOpen  = "<think>"
	reasoningClose = "</think>"
)

// reasoningFilter leaves out the reasoning that begins an answer. The answer of a
// complete response and the events of a stream pass through the same filter.
//
// A block is text from the start tag up to the first end tag, and it counts only
// at the beginning of the answer, after white space, or behind another block.
// White space behind a block is dropped. A tag anywhere else is part of the answer,
// for example in code. An end tag without a start tag stays, because the filter
// cannot tell it from an ordinary answer without holding back every stream.
//
// The filter holds text only while it is not certain whether the answer begins
// with the start tag: the white space before it and at most the beginning of the
// tag. Reasoning is not kept, except for the end of an event that can begin the
// end tag.
type reasoningFilter struct {
	mode  reasoningMode
	after bool            // a block was left out, so white space is dropped
	lead  strings.Builder // white space before the first text, in the head mode
	tag   string          // text of the head that can still become the start tag
	tail  string          // end of the reasoning that can still become the end tag
}

type reasoningMode uint8

const (
	// reasoningHead is the beginning of the answer, or of the text behind a block.
	reasoningHead reasoningMode = iota
	reasoningInside
	reasoningAnswer
)

// write takes the next text of the answer and returns the text that is certain
// to belong to it.
func (f *reasoningFilter) write(chunk string) string {
	for {
		switch f.mode {
		case reasoningAnswer:
			return chunk
		case reasoningInside:
			text := f.tail + chunk
			end := strings.Index(text, reasoningClose)
			if end < 0 {
				keep := min(len(reasoningClose)-1, len(text))
				f.tail = strings.Clone(text[len(text)-keep:])
				return ""
			}
			f.mode, f.after, f.tail = reasoningHead, true, ""
			chunk = text[end+len(reasoningClose):]
		default:
			if f.tag == "" {
				rest := strings.TrimLeftFunc(chunk, unicode.IsSpace)
				if !f.after {
					f.lead.WriteString(chunk[:len(chunk)-len(rest)])
				}
				chunk = rest
			}
			if chunk == "" {
				return ""
			}
			text := f.tag + chunk
			switch {
			case strings.HasPrefix(text, reasoningOpen):
				f.mode, f.tag = reasoningInside, ""
				f.lead.Reset()
				chunk = text[len(reasoningOpen):]
			case strings.HasPrefix(reasoningOpen, text):
				f.tag = text
				return ""
			default:
				f.mode, f.tag = reasoningAnswer, ""
				out := f.lead.String() + text
				f.lead.Reset()
				return out
			}
		}
	}
}

// flush ends the answer and returns the text that was held back, which is then
// certain to be part of the answer.
func (f *reasoningFilter) flush() string {
	held := f.lead.String() + f.tag
	f.lead.Reset()
	f.tag, f.tail = "", ""
	f.mode = reasoningAnswer
	return held
}

// withoutInlineReasoning returns the answer of a complete response without the
// reasoning that begins it. Text that is left out is not kept alive by the result.
func withoutInlineReasoning(answer string) string {
	var filter reasoningFilter
	text := filter.write(answer) + filter.flush()
	if len(text) < len(answer) {
		return strings.Clone(text)
	}
	return answer
}
