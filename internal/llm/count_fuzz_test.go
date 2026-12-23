package llm

import (
	"encoding/hex"
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzCountOpenAIChatTokens(f *testing.F) {
	f.Add("gpt-4o-2024-08-06", "Answer using only excerpts.", "<question>Hello?</question>\n<excerpt-0123456789abcdef id=\"1\">\nTest\n</excerpt-0123456789abcdef>")
	f.Add("gpt-4-0613", "", "")
	f.Add("gpt-4o-2024-08-06", "日本語システム", "Café\t\n<|endoftext|> 日本語テスト 🚀")
	f.Add("gpt-4-0613", "Cite [1].", string([]byte{0xff, 0xfe, 'a', 'b'}))
	for i, tc := range loadChatReference(f).Cases {
		model := "gpt-4o-2024-08-06"
		if i%2 == 1 {
			model = "gpt-4-0613"
		}
		f.Add(model, "", tc.Text)
		if tc.RawHex != "" {
			raw, err := hex.DecodeString(tc.RawHex)
			if err != nil {
				f.Fatalf("decode raw_hex for %q: %v", tc.Name, err)
			}
			f.Add(model, "", string(raw))
		}
	}

	f.Fuzz(func(t *testing.T, model, system, user string) {
		if len(system)+len(user) > 16<<10 {
			t.Skip()
		}
		if _, ok := LookupModelProfile("openai", model); !ok {
			model = "gpt-4o-2024-08-06"
		}
		for _, encoding := range []string{"cl100k_base", "o200k_base"} {
			assertChatPretokenizationInvariants(t, encoding, system)
			assertChatPretokenizationInvariants(t, encoding, user)
			codec, err := cachedTiktoken(encoding)
			if err != nil {
				t.Fatalf("load %s: %v", encoding, err)
			}
			requireSettledBoundaries(t, codec, user, user[:len(user)/2]+system)
		}
		req := Request{
			Model:    model,
			System:   system,
			Messages: []Message{{Role: "user", Content: []Content{{Text: user}}}},
		}
		first, method, err := CountOpenAIChatTokens(model, req)
		if err != nil {
			t.Fatalf("unexpected count error: %v", err)
		}
		if first <= 0 {
			t.Fatalf("non-positive chat token count: %d", first)
		}
		second, secondMethod, err := CountOpenAIChatTokens(model, req)
		if err != nil {
			t.Fatalf("unexpected repeat count error: %v", err)
		}
		if first != second || method != secondMethod {
			t.Fatalf("non-deterministic count: (%d,%s) vs (%d,%s)", first, method, second, secondMethod)
		}
	})
}

func assertChatPretokenizationInvariants(t *testing.T, encoding, input string) {
	t.Helper()
	codec, err := cachedTiktoken(encoding)
	if err != nil {
		t.Fatalf("load %s: %v", encoding, err)
	}
	replaced := input
	if !utf8.ValidString(replaced) {
		replaced = string([]rune(replaced))
	}
	var joined strings.Builder
	joined.Grow(len(replaced))
	pieceTotal := 0
	pieceIndex := 0
	err = codec.pieces(t.Context(), input, func(piece string) {
		if piece == "" {
			t.Fatalf("%s: piece %d is empty for input %+q", encoding, pieceIndex, input)
		}
		if !utf8.ValidString(piece) {
			t.Fatalf("%s: piece %d is invalid UTF-8 (%+q) for input %+q", encoding, pieceIndex, piece, input)
		}
		n := codec.countPiece(piece)
		if n <= 0 {
			t.Fatalf("%s: piece %d (%+q) has non-positive token count %d", encoding, pieceIndex, piece, n)
		}
		joined.WriteString(piece)
		pieceTotal += n
		pieceIndex++
	})
	if err != nil {
		t.Fatalf("%s: pieces(%+q) failed: %v", encoding, input, err)
	}
	if joined.String() != replaced {
		t.Fatalf("%s: joined pieces %+q != replaced input %+q", encoding, joined.String(), replaced)
	}
	gotCount, err := codec.count(t.Context(), input, make(map[string]int))
	if err != nil {
		t.Fatalf("%s: count(%+q) failed: %v", encoding, input, err)
	}
	if gotCount != pieceTotal {
		t.Fatalf("%s: count(%+q) = %d, sum of countPiece = %d", encoding, input, gotCount, pieceTotal)
	}
}
