package llm

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// referenceWithoutReasoning is the rule of the filter for a complete answer, written
// without a state machine: blocks at the beginning go, with the white space before
// the first and behind each of them.
func referenceWithoutReasoning(answer string) string {
	rest, removed := answer, false
	for {
		trimmed := strings.TrimLeftFunc(rest, unicode.IsSpace)
		if !strings.HasPrefix(trimmed, reasoningOpen) {
			if removed {
				return trimmed
			}
			return answer
		}
		end := strings.Index(trimmed, reasoningClose)
		if end < 0 {
			return ""
		}
		rest, removed = trimmed[end+len(reasoningClose):], true
	}
}

// filterEvents runs the events through a filter and returns what each call and
// the end returned.
func filterEvents(events []string) []string {
	var filter reasoningFilter
	var out []string
	for _, event := range events {
		out = append(out, filter.write(event))
	}
	return append(out, filter.flush())
}

func TestReasoningFilterReleasesAsSoonAsItIsCertain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []string
		want   []string // one text for each event, and the last for the end
	}{
		{"ordinary answer", []string{"Hello", " world"}, []string{"Hello", " world", ""}},
		{"answer that begins like the tag", []string{"<th", "x"}, []string{"", "<thx", ""}},
		{"white space is held until the answer begins", []string{" ", "\n", "A", "b"}, []string{"", "", " \nA", "b", ""}},
		{"block in pieces", []string{"<thi", "nk>why", "</thi", "nk>\n\n", "An", "swer"}, []string{"", "", "", "", "An", "swer", ""}},
		{"end tag split at every byte", []string{"<think>a<", "/", "t", "h", "i", "n", "k", ">", "X"}, []string{"", "", "", "", "", "", "", "", "X", ""}},
		{"second block", []string{"<think>a</think>", "\n", "<think>b</think>", "X"}, []string{"", "", "", "X", ""}},
		{"white space and tag between blocks", []string{"<think>a</think>\n<th", "ink>b</think>X"}, []string{"", "X", ""}},
		{"beginning of the tag at the end", []string{"<think"}, []string{"", "<think"}},
		{"white space at the end", []string{" \n"}, []string{"", " \n"}},
		{"beginning of the tag behind a block", []string{"<think>a</think><th"}, []string{"", "<th"}},
		{"white space behind a block at the end", []string{"<think>a</think> \n"}, []string{"", ""}},
		{"block without an end", []string{"<think>a", "b"}, []string{"", "", ""}},
		{"empty events", []string{"", "A", ""}, []string{"", "A", "", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := filterEvents(tc.events); !slices.Equal(got, tc.want) {
				t.Fatalf("filter returned %q, want %q", got, tc.want)
			}
		})
	}
}

// The reasoning is not kept: a block of megabytes leaves the end of an event and
// nothing else.
func TestReasoningFilterKeepsNoReasoning(t *testing.T) {
	var filter reasoningFilter
	if out := filter.write("<think>"); out != "" {
		t.Fatalf("returned %q", out)
	}
	piece := strings.Repeat("r", 64<<10)
	for range 48 {
		if out := filter.write(piece); out != "" {
			t.Fatalf("returned %d bytes of reasoning", len(out))
		}
	}
	if len(filter.tail) >= len(reasoningClose) || filter.tag != "" || filter.lead.Len() != 0 {
		t.Fatalf("filter holds %d bytes of reasoning, %q, %d bytes of white space", len(filter.tail), filter.tag, filter.lead.Len())
	}
	if out := filter.write("</think> done"); out != "done" {
		t.Fatalf("returned %q", out)
	}
}

// pieces that make the cases of the filter: both tags whole and in parts, white
// space, and text.
var reasoningPieces = []string{"<think>", "</think>", "<", "think", ">", "/", "<thi", "nk>", "</", " ", "\n", "a", "é", "answer ", "<think>", "</think>"}

// cutAt cuts text into events of random sizes, at positions that start a character.
func cutAt(text string, rng *rand.Rand) []string {
	var events []string
	for text != "" {
		size := 1 + rng.IntN(len(text))
		for size < len(text) && !utf8.RuneStart(text[size]) {
			size++
		}
		events = append(events, text[:size])
		text = text[size:]
	}
	return events
}

func TestReasoningFilterEqualsTheRuleForEveryCut(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 49)) //nolint:gosec // reproducible test data
	for range 20_000 {
		var text strings.Builder
		for range rng.IntN(10) {
			text.WriteString(reasoningPieces[rng.IntN(len(reasoningPieces))])
		}
		want := referenceWithoutReasoning(text.String())
		if got := withoutInlineReasoning(text.String()); got != want {
			t.Fatalf("complete %q: got %q, want %q", text.String(), got, want)
		}
		events := cutAt(text.String(), rng)
		if got := strings.Join(filterEvents(events), ""); got != want {
			t.Fatalf("events %q: got %q, want %q", events, got, want)
		}
	}
}

func FuzzReasoningFilter(f *testing.F) {
	for _, seed := range []string{"<think>a</think>\n\nb", " <think>", "<think>a</think", "x<think>a</think>", "<think>a</think><think>b</think> c"} {
		f.Add(seed, uint64(1))
	}
	f.Fuzz(func(t *testing.T, text string, seed uint64) {
		if !utf8.ValidString(text) {
			t.Skip()
		}
		want := referenceWithoutReasoning(text)
		events := cutAt(text, rand.New(rand.NewPCG(seed, 3))) //nolint:gosec // reproducible test data
		if got := strings.Join(filterEvents(events), ""); got != want {
			t.Fatalf("events %q: got %q, want %q", events, got, want)
		}
	})
}
