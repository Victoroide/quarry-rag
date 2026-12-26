package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// inlineReasoningCases are answers as a server sends them when the reasoning of
// the model stays inside the content, and the text that the client must keep.
var inlineReasoningCases = []struct{ name, text, want string }{
	{"no tag", "The pressure is 3 bar [1].", "The pressure is 3 bar [1]."},
	{"block, then answer", "<think>Excerpt [2] says 5 bar for KX-100. Excerpt [1] says 3 bar.</think>\n\nThe pressure is 3 bar [1].", "The pressure is 3 bar [1]."},
	{"white space before the tag", " \n\t<think>a</think>Answer", "Answer"},
	{"white space before an answer without the tag", "  \nAnswer", "  \nAnswer"},
	{"only white space", " \n ", " \n "},
	{"no white space behind the end tag", "<think>a</think>Answer", "Answer"},
	{"white space of several kinds behind the end tag", "<think>a</think> \r\n\t Answer  ends  ", "Answer  ends  "},
	{"empty reasoning", "<think></think>Answer", "Answer"},
	{"second block", "<think>a</think>\n<think>b</think>\n\nAnswer", "Answer"},
	{"three blocks", "<think>a</think><think>b</think> <think>c</think>\nAnswer", "Answer"},
	{"tag in the middle", "Use <think>a</think> here.", "Use <think>a</think> here."},
	{"tag behind a block and some answer", "<think>a</think>Answer <think>b</think> end", "Answer <think>b</think> end"},
	{"tag in code", "```html\n<think>a</think>\n```", "```html\n<think>a</think>\n```"},
	{"no end tag", "<think>never ends", ""},
	{"no end tag, white space before", "\n<think>never ends", ""},
	{"nothing behind the end tag", "<think>a</think>", ""},
	{"only white space behind the end tag", "<think>a</think>\n\n  ", ""},
	{"end tag without a start", "</think>Answer", "</think>Answer"},
	{"first end tag ends the block", "<think>a <think>b</think> c</think>Answer", "c</think>Answer"},
	{"end tag that is not complete in the reasoning", "<think>a</think</think>Answer", "Answer"},
	{"tag in another case", "<THINK>a</THINK>Answer", "<THINK>a</THINK>Answer"},
	{"longer name", "<thinking>a</thinking>Answer", "<thinking>a</thinking>Answer"},
	{"beginning of the tag as the whole answer", "<think", "<think"},
	{"beginning of the tag, then other text", "<thi is not a tag", "<thi is not a tag"},
	{"multi-byte text", "<think>zé</think>\n\nCafé é", "Café é"},
}

// answerParts cuts text into events at every position that starts a character,
// and into one event for each character.
func answerParts(text string) [][]string {
	var all [][]string
	var single []string
	for i, r := range text {
		single = append(single, string(r))
		if i > 0 {
			all = append(all, []string{text[:i], text[i:]})
		}
	}
	return append(all, []string{text}, single)
}

// scriptedAnswer serves the content of an answer, complete or as one event for
// each part, with a finish reason and usage. The parts can change between calls.
type scriptedAnswer struct {
	parts  atomic.Pointer[[]string]
	finish string
}

func (s *scriptedAnswer) set(parts ...string) { s.parts.Store(&parts) }

func (s *scriptedAnswer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct{ Stream bool }
	_ = json.NewDecoder(r.Body).Decode(&body)
	parts := *s.parts.Load()
	if !body.Stream {
		content, _ := json.Marshal(strings.Join(parts, ""))
		_, _ = fmt.Fprintf(w, `{"choices":[{"index":0,"message":{"content":%s},"finish_reason":%q}],"usage":{"prompt_tokens":9,"completion_tokens":200}}`, content, s.finish)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, part := range parts {
		content, _ := json.Marshal(part)
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", content)
	}
	_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\n", s.finish)
	_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":200}}\n\ndata: [DONE]\n\n")
}

func TestOpenAIAnswerLeavesOutInlineReasoning(t *testing.T) {
	for _, tc := range inlineReasoningCases {
		t.Run(tc.name, func(t *testing.T) {
			script := &scriptedAnswer{finish: "stop"}
			client := openAITestClient(t, script.ServeHTTP, "")
			script.set(tc.text)
			out, err := client.Generate(t.Context(), chatRequest())
			if err != nil {
				t.Fatal(err)
			}
			if out.Text != tc.want || out.StopReason != StopEndTurn || out.Usage == nil || out.Usage.OutputTokens != 200 {
				t.Fatalf("complete answer %+v, want text %q", out, tc.want)
			}
			for _, parts := range answerParts(tc.text) {
				script.set(parts...)
				var deltas []string
				out, err := client.Stream(t.Context(), chatRequest(), func(s string) error { deltas = append(deltas, s); return nil })
				if err != nil {
					t.Fatalf("%q: %v", parts, err)
				}
				if joined := strings.Join(deltas, ""); out.Text != tc.want || joined != tc.want || out.StopReason != StopEndTurn || out.Usage == nil || out.Usage.OutputTokens != 200 {
					t.Fatalf("events %q: answer %+v, delivered %q, want text %q", parts, out, joined, tc.want)
				}
				for _, delta := range deltas {
					if delta == "" || !utf8.ValidString(delta) {
						t.Fatalf("events %q: delivered %q", parts, deltas)
					}
				}
			}
		})
	}
}

// The first text of an answer goes out as soon as it is certain that it is not
// the tag, so the caller does not wait for the end of the stream.
func TestOpenAIStreamReleasesAnswerAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []string
		first  string
	}{
		{"behind a block", []string{"<think>why", "</think>\n\nFirst"}, "First"},
		{"behind a second block", []string{"<think>why</think>\n", "<think>more</think>\n\nFirst"}, "First"},
		{"answer begins at once", []string{"First"}, "First"},
		{"white space, then answer", []string{" \n", "First"}, " \nFirst"},
		{"beginning of the tag, then another character", []string{"<thi", "x"}, "<thix"},
		{"tag in the first event", []string{"<think>why</think>First"}, "First"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delivered := make(chan struct{})
			client := openAITestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range tc.events {
					content, _ := json.Marshal(event)
					_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", content)
					w.(http.Flusher).Flush()
				}
				select {
				case <-delivered:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}, "")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var first string
			out, err := client.Stream(ctx, chatRequest(), func(s string) error {
				if first == "" {
					first = s
					close(delivered)
				}
				return nil
			})
			if err != nil || first != tc.first || out.Text != tc.first {
				t.Fatalf("first text %q, answer %+v, error %v; want %q before the stream ends", first, out, err, tc.first)
			}
		})
	}
}

// An answer without text fails in the query like any empty answer, and the log
// names the limit when the finish reason is the limit. The usage still counts
// the reasoning, because the provider bills it.
func TestOpenAIReasoningWithoutAnswerKeepsStopReasonAndUsage(t *testing.T) {
	for _, tc := range []struct {
		name, text, finish string
		stop               StopReason
	}{
		{"limit before the end tag", "<think>still thinking", "length", StopMaxTokens},
		{"limit behind the end tag", "<think>done</think>\n\n", "length", StopMaxTokens},
		{"end of turn behind the end tag", "<think>done</think>", "stop", StopEndTurn},
		{"filtered", "<think>done", "content_filter", StopFiltered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := &scriptedAnswer{finish: tc.finish}
			client := openAITestClient(t, script.ServeHTTP, "")
			for _, parts := range [][]string{{tc.text}, strings.SplitAfter(tc.text, "<think>")} {
				script.set(parts...)
				for _, stream := range []bool{false, true} {
					var out *Response
					var err error
					if stream {
						out, err = client.Stream(t.Context(), chatRequest(), func(s string) error { t.Errorf("delivered %q", s); return nil })
					} else {
						out, err = client.Generate(t.Context(), chatRequest())
					}
					if err != nil {
						t.Fatal(err)
					}
					if out.Text != "" || out.StopReason != tc.stop || out.Usage == nil || out.Usage.InputTokens != 9 || out.Usage.OutputTokens != 200 {
						t.Fatalf("stream %v: %+v", stream, out)
					}
				}
			}
		})
	}
}

func TestOpenAIInlineReasoningCountsForTheLimits(t *testing.T) {
	const megabyte = 1 << 20
	reasoning := func(size int) []string { return splitText(strings.Repeat("r", size), 256<<10) }
	for _, tc := range []struct {
		name  string
		parts []string
		want  string // the answer, or empty when the call must fail
		early int    // most bytes that a failed stream may have delivered before the bound
	}{
		{"reasoning without an end", append([]string{"<think>"}, reasoning(4*megabyte)...), "", 0},
		{"reasoning and answer above the bound", append(append(append([]string{"<think>"}, reasoning(3*megabyte+megabyte/2)...), "</think>"), splitText(strings.Repeat("a", megabyte), 256<<10)...), "", megabyte / 2},
		{"reasoning and answer below the bound", append(append(append([]string{"<think>"}, reasoning(3*megabyte)...), "</think>"), splitText(strings.Repeat("a", megabyte/2), 256<<10)...), strings.Repeat("a", megabyte/2), 0},
	} {
		t.Run(tc.name+"/stream", func(t *testing.T) {
			script := &scriptedAnswer{finish: "stop"}
			client := openAITestClient(t, script.ServeHTTP, "")
			script.set(tc.parts...)
			request := chatRequest()
			request.MaxTokens = 25_000
			var delivered int
			out, err := client.Stream(t.Context(), request, func(s string) error { delivered += len(s); return nil })
			if tc.want == "" {
				if err == nil || err.Error() != "openai: answer exceeds size limit" || out != nil || delivered > tc.early {
					t.Fatalf("answer %+v, error %v, %d bytes delivered", out, err, delivered)
				}
				return
			}
			if err != nil || out.Text != tc.want || delivered != len(tc.want) {
				t.Fatalf("error %v, %d bytes delivered, want an answer of %d bytes", err, delivered, len(tc.want))
			}
		})
		t.Run(tc.name+"/complete", func(t *testing.T) {
			script := &scriptedAnswer{finish: "stop"}
			client := openAITestClient(t, script.ServeHTTP, "")
			script.set(tc.parts...)
			out, err := client.Generate(t.Context(), chatRequest())
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "response exceeds size limit") || out != nil {
					t.Fatalf("answer %+v, error %v", out, err)
				}
				return
			}
			if err != nil || out.Text != tc.want {
				t.Fatalf("error %v, want an answer of %d bytes", err, len(tc.want))
			}
		})
	}
}

func TestOpenAIAnswerRefusalStaysARefusal(t *testing.T) {
	client := openAITestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"content":"<think>no</think>\n","refusal":"I cannot help."},"finish_reason":"stop"}]}`)
	}, "")
	out, err := client.Generate(t.Context(), chatRequest())
	if err != nil || out.Text != "" || out.StopReason != StopRefused {
		t.Fatalf("answer %+v, error %v", out, err)
	}
}
