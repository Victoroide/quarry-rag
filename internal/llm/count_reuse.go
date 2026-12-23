package llm

import (
	"context"
	"sort"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	// countMarkSpacing is the least number of bytes between two marks, so that
	// a long text keeps few of them.
	countMarkSpacing = 256
	// countMarkReach is the number of bytes after a mark that must be shared too.
	// It covers the two characters that settledBoundary reads and a contraction
	// such as 'll with the character after it.
	countMarkReach = 2 * utf8.UTFMax
)

type countReuseKey struct{}

// countReuse keeps the longest text counted for each message of a request.
type countReuse struct {
	mu       sync.Mutex
	messages map[countedMessage]countedText
}

type countedMessage struct {
	codec *chatTokenizer
	index int
}

// WithCountReuse returns a context for the local counts of requests that differ
// only near their end. Each count tokenizes the text after the part it shares
// with the longest one before it, and returns the same number as without reuse.
func WithCountReuse(ctx context.Context) context.Context {
	return context.WithValue(ctx, countReuseKey{}, &countReuse{messages: make(map[countedMessage]countedText)})
}

func (r *countReuse) count(ctx context.Context, codec *chatTokenizer, index int, text string, memo map[string]int) (int, error) {
	if r == nil {
		return codec.count(ctx, text, memo)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	message := countedMessage{codec, index}
	tokens, counted, err := codec.countAfter(ctx, r.messages[message], text, memo)
	r.messages[message] = counted
	return tokens, err
}

// countedText is a counted text with the tokens before some of its boundaries.
type countedText struct {
	text  string
	marks []countMark
}

type countMark struct{ offset, tokens int }

// shared returns how many marks also hold for input.
func (t countedText) shared(input string) int {
	common := 0
	for limit := min(len(t.text), len(input)); common < limit && t.text[common] == input[common]; {
		common++
	}
	return sort.Search(len(t.marks), func(i int) bool { return t.marks[i].offset+countMarkReach > common })
}

// settledBoundary reports whether the boundary between two pieces at pos, and
// every boundary before it, stays the same whatever text follows the next
// countMarkReach bytes. The patterns never look behind a piece. They look ahead
// to the end of a run of letters or white space, and otherwise a few characters,
// so the boundary is settled when no such run can cross it.
func settledBoundary(text string, pos int) bool {
	first, size := utf8.DecodeRuneInString(text[pos:])
	if !unicode.IsSpace(first) {
		return !unicode.IsLetter(first)
	}
	next, width := utf8.DecodeRuneInString(text[pos+size:])
	return width > 0 && !unicode.IsSpace(next)
}
