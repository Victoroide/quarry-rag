package llm

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// requireSettledBoundaries checks that text and other have the same pieces
// before each settled boundary of text that lies in their common part.
func requireSettledBoundaries(t *testing.T, codec *chatTokenizer, text, other string) (settled int) {
	t.Helper()
	text, other = validText(text), validText(other)
	common := 0
	for common < min(len(text), len(other)) && text[common] == other[common] {
		common++
	}
	ends := func(input string) (out []int) {
		pos := 0
		require.NoError(t, codec.pieces(t.Context(), input, func(piece string) {
			pos += len(piece)
			out = append(out, pos)
		}))
		return out
	}
	got, want := ends(text), ends(other)
	for i, pos := range got {
		if pos+countMarkReach > common {
			break
		}
		if settledBoundary(text, pos) {
			require.Greater(t, len(want), i, "%+q and %+q", text, other)
			require.Equal(t, got[:i+1], want[:i+1], "%+q and %+q", text, other)
			settled++
		}
	}
	return settled
}

func TestCountReuseKeepsPiecesAndCounts(t *testing.T) {
	parts := []string{
		" ", " ", "  ", "\n", "\r\n", "\t", "\u00a0", "\u2028", "'", "'s", "'ll", "'V", "’", ".", "。", "/", "/\n", "$", "<", "</",
		"a", "word", "WORD", "Word", "é", "e\u0301", "\u0301", "ʕ", "ʰ", "ー", "記録", "あ", "ж", "Ж", "ǅ", "1", "22", "4096", "٣", "²", "🚀", "\u200d", "\xff", "\u088f",
	}
	pcg := rand.NewPCG(2026, 1223)
	intN := func(n int) int { return int(pcg.Uint64()&0x7fffffff) % n }
	random := func(n int) string {
		var out strings.Builder
		for range n {
			// Long runs of one kind decide where a pattern stops looking ahead.
			repeats := 1
			if intN(4) == 0 {
				repeats = 1 + intN(12)
			}
			out.WriteString(strings.Repeat(parts[intN(len(parts))], repeats))
		}
		return out.String()
	}
	for _, encoding := range []string{"cl100k_base", "o200k_base"} {
		t.Run(encoding, func(t *testing.T) {
			codec, err := cachedTiktoken(encoding)
			require.NoError(t, err)
			// A character far behind the first word changes where that word ends.
			for _, start := range []string{"あ" + strings.Repeat("ABC", 5), "\n" + strings.Repeat(" ", 15)} {
				for _, end := range []string{"x", "あ", ".", " ", "\n"} {
					for _, other := range []string{"x", "あ", ".", " ", "\n"} {
						requireSettledBoundaries(t, codec, start+end, start+other)
					}
				}
			}
			settled := 0
			for range 1000 {
				start := random(1 + intN(30))
				settled += requireSettledBoundaries(t, codec, start+random(intN(6)), start+random(intN(6)))
			}
			require.Greater(t, settled, 1000)

			for range 15 {
				var counted countedText
				text := random(1500)
				for range 12 {
					input := text[:intN(len(text)+1)] + random(intN(8))
					want, err := codec.count(t.Context(), input, nil)
					require.NoError(t, err)
					var got int
					got, counted, err = codec.countAfter(t.Context(), counted, input, nil)
					require.NoError(t, err)
					require.Equal(t, want, got)
				}
			}
		})
	}
}

func TestCountReuseTokenizesSharedTextOnce(t *testing.T) {
	for _, tc := range []struct{ name, unit string }{
		{"prose", "archive records alpha "},
		{"lines", "archive\nrecords\n"},
		{"numbers", "2026-12-23,1250,"},
		{"Chinese", "档案保存七年。"},
	} {
		for _, encoding := range []string{"cl100k_base", "o200k_base"} {
			t.Run(tc.name+"/"+encoding, func(t *testing.T) {
				codec, err := cachedTiktoken(encoding)
				require.NoError(t, err)
				text := strings.Repeat(tc.unit, 40_000/len(tc.unit))
				_, counted, err := codec.countAfter(t.Context(), countedText{}, text, nil)
				require.NoError(t, err)
				for cut := len(tc.unit); cut < len(text); cut += 97 * len(tc.unit) {
					input := text[:cut] + "\n</excerpt>\n"
					kept := counted.shared(input)
					again := len(input)
					if kept > 0 {
						again -= counted.marks[kept-1].offset
					}
					require.LessOrEqual(t, again, 2*countMarkSpacing, "cut at %d", cut)
				}
			})
		}
	}
}

func TestCountReuseFollowsTheRequest(t *testing.T) {
	request := func(system, user string) Request {
		return Request{System: system, Messages: []Message{{Role: "user", Content: []Content{{Text: user}}}}}
	}
	long := strings.Repeat("The archive keeps 1,250 records. ", 200)
	ctx := WithCountReuse(t.Context())
	for _, r := range []Request{
		request("Answer.", long), request("Answer.", long[:4000]+"\nEnd."), request("Answer.", long),
		request("Answer in full.", long+long), request("Answer.", "Short."), request(long, long[:900]), request("", long[:2000]),
	} {
		for _, model := range []string{"gpt-4-0613", "gpt-4o-2024-08-06"} {
			want, _, err := CountOpenAIChatTokens(model, r)
			require.NoError(t, err)
			got, _, err := countOpenAIChatTokens(ctx, model, r)
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
	}
	// Each encoding keeps the longest system prompt and the longest question.
	kept := ctx.Value(countReuseKey{}).(*countReuse).messages
	require.Len(t, kept, 4)
	for message, counted := range kept {
		require.Equal(t, []string{long, long + long}[message.index], counted.text)
	}
}
