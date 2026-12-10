package llm

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/unicode/rangetable"
)

const (
	chatSplitCorpusPath     = "testdata/chat_pretokenization.json"
	chatSplitReference      = "tiktoken 0.14.0 encode_ordinary"
	maxChatSplitCorpusBytes = 256 << 10
	minChatSplitCorpusCases = 600
)

type chatPretokenizationCorpus struct {
	Reference string                    `json:"reference"`
	Seed      int                       `json:"seed"`
	Cases     []chatPretokenizationCase `json:"cases"`
}

type chatPretokenizationCase struct {
	Name       string                       `json:"name"`
	RawHex     string                       `json:"raw_hex,omitempty"`
	Text       string                       `json:"text"`
	Cl100kBase *chatPretokenizationEncoding `json:"cl100k_base"`
	O200kBase  *chatPretokenizationEncoding `json:"o200k_base"`
}

type chatPretokenizationEncoding struct {
	Ends   []int `json:"ends"`
	Tokens []int `json:"tokens"`
}

func (c chatPretokenizationCase) encoding(name string) *chatPretokenizationEncoding {
	switch name {
	case "cl100k_base":
		return c.Cl100kBase
	case "o200k_base":
		return c.O200kBase
	default:
		return nil
	}
}

func loadChatReference(tb testing.TB) chatPretokenizationCorpus {
	tb.Helper()
	data, err := os.ReadFile(chatSplitCorpusPath)
	require.NoError(tb, err)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var corpus chatPretokenizationCorpus
	require.NoError(tb, dec.Decode(&corpus))
	require.NotEmpty(tb, corpus.Cases)
	return corpus
}

func TestChatPretokenizationMatchesReference(t *testing.T) {
	corpus := loadChatReference(t)
	for _, encoding := range []string{"cl100k_base", "o200k_base"} {
		codec, err := cachedTiktoken(encoding)
		require.NoError(t, err)
		for _, tc := range corpus.Cases {
			want := tc.encoding(encoding)
			require.NotNil(t, want, "%s/%s: missing encoding record", encoding, tc.Name)
			t.Run(encoding+"/"+tc.Name, func(t *testing.T) {
				assertMatchesChatPretokenization(t, codec, encoding, tc.Name, tc.Text, tc.Text, want)
			})
		}
	}
}

func TestChatPretokenizationInvalidUTF8MatchesReplacement(t *testing.T) {
	corpus := loadChatReference(t)
	rawCases := 0
	for _, tc := range corpus.Cases {
		if tc.RawHex == "" {
			continue
		}
		rawCases++
		raw, err := hex.DecodeString(tc.RawHex)
		require.NoError(t, err, "case %q raw_hex", tc.Name)
		require.False(t, utf8.Valid(raw), "case %q raw_hex should be invalid UTF-8", tc.Name)
		require.Equal(t, tc.Text, string([]rune(string(raw))), "case %q replacement mismatch", tc.Name)
		for _, encoding := range []string{"cl100k_base", "o200k_base"} {
			codec, err := cachedTiktoken(encoding)
			require.NoError(t, err)
			want := tc.encoding(encoding)
			require.NotNil(t, want, "%s/%s: missing encoding record", encoding, tc.Name)
			t.Run(encoding+"/"+tc.Name, func(t *testing.T) {
				assertMatchesChatPretokenization(t, codec, encoding, tc.Name, string(raw), tc.Text, want)
			})
		}
	}
	require.Positive(t, rawCases)
}

func TestChatPretokenizationReferenceCoverage(t *testing.T) {
	info, err := os.Stat(chatSplitCorpusPath)
	require.NoError(t, err)
	require.LessOrEqual(t, info.Size(), int64(maxChatSplitCorpusBytes))

	corpus := loadChatReference(t)
	require.Equal(t, chatSplitReference, corpus.Reference)
	require.Equal(t, 460, corpus.Seed)
	require.GreaterOrEqual(t, len(corpus.Cases), minChatSplitCorpusCases)

	assigned16 := rangetable.Assigned("16.0.0")
	require.NotNil(t, assigned16)

	requiredCategories := map[string]*unicode.RangeTable{
		"Lu": unicode.Lu, "Ll": unicode.Ll, "Lt": unicode.Lt, "Lm": unicode.Lm, "Lo": unicode.Lo,
		"Mn": unicode.Mn, "Mc": unicode.Mc, "Me": unicode.Me,
		"Nd": unicode.Nd, "Nl": unicode.Nl, "No": unicode.No,
	}
	seenCategories := make(map[string]bool, len(requiredCategories))

	expectedWhiteSpace := make(map[rune]bool)
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if unicode.Is(unicode.White_Space, r) {
			expectedWhiteSpace[r] = true
		}
	}
	require.Len(t, expectedWhiteSpace, 25)
	seenWhiteSpace := make(map[rune]bool, len(expectedWhiteSpace))
	seenWSBetweenPunct := make(map[rune]bool, len(expectedWhiteSpace))
	seenWSPairBetweenLetters := make(map[rune]bool, len(expectedWhiteSpace))

	requiredContractions := []string{
		"s", "S", "\u017f",
		"d", "D",
		"m", "M",
		"t", "T",
		"ll", "lL", "Ll", "LL",
		"ve", "vE", "Ve", "VE",
		"re", "rE", "Re", "RE",
	}
	seenContractionAtEnd := make(map[string]bool, len(requiredContractions))
	seenContractionBeforeLetter := make(map[string]bool, len(requiredContractions))

	var (
		hasLongSContraction bool
		hasFourPlusDigits   bool
		hasTrailingSpace    bool
		hasDoubleCRLF       bool
		hasPunctSlash       bool
		hasU0295            bool
		hasUnicode17Only    bool
		hasRawHex           bool
		hasEmpty            bool
	)

	seenNames := make(map[string]bool, len(corpus.Cases))
	for _, tc := range corpus.Cases {
		require.NotEmpty(t, tc.Name)
		require.False(t, seenNames[tc.Name], "duplicate case name %q", tc.Name)
		seenNames[tc.Name] = true
		require.True(t, utf8.ValidString(tc.Text), "case %q text is not valid UTF-8", tc.Name)

		if tc.RawHex != "" {
			hasRawHex = true
		}
		if tc.Text == "" {
			hasEmpty = true
		}
		if strings.Contains(tc.Text, "'\u017f") {
			hasLongSContraction = true
		}
		if strings.Contains(tc.Text, "\r\n\r\n") {
			hasDoubleCRLF = true
		}
		for w := range expectedWhiteSpace {
			ws := string(w)
			if strings.Contains(tc.Text, "!"+ws+"!") {
				seenWSBetweenPunct[w] = true
			}
			if strings.Contains(tc.Text, "a"+ws+ws+"b") {
				seenWSPairBetweenLetters[w] = true
			}
		}
		for _, form := range requiredContractions {
			needle := "I'" + form
			if strings.HasSuffix(tc.Text, needle) {
				seenContractionAtEnd[form] = true
			}
			if hasSubstringBeforeLetter(tc.Text, needle) {
				seenContractionBeforeLetter[form] = true
			}
		}

		for _, encoding := range []string{"cl100k_base", "o200k_base"} {
			rec := tc.encoding(encoding)
			require.NotNil(t, rec, "case %q missing %s", tc.Name, encoding)
			require.NotNil(t, rec.Ends, "case %q %s ends is nil", tc.Name, encoding)
			require.NotNil(t, rec.Tokens, "case %q %s tokens is nil", tc.Name, encoding)
			require.Len(t, rec.Tokens, len(rec.Ends), "case %q %s ends/tokens length mismatch", tc.Name, encoding)
			if tc.Text == "" {
				require.Empty(t, rec.Ends, "empty case %q %s must have no pieces", tc.Name, encoding)
				continue
			}
			require.NotEmpty(t, rec.Ends, "non-empty case %q %s must have pieces", tc.Name, encoding)
			prev := 0
			for i, end := range rec.Ends {
				require.Greater(t, end, prev, "case %q %s ends not strictly increasing at %d", tc.Name, encoding, i)
				require.LessOrEqual(t, end, len(tc.Text), "case %q %s end out of bounds at %d", tc.Name, encoding, i)
				if end < len(tc.Text) {
					require.True(t, utf8.RuneStart(tc.Text[end]), "case %q %s end %d is not on a rune boundary", tc.Name, encoding, end)
				}
				require.Positive(t, rec.Tokens[i], "case %q %s token count must be positive at %d", tc.Name, encoding, i)
				prev = end
			}
			require.Equal(t, len(tc.Text), prev, "case %q %s final end must equal len(text)", tc.Name, encoding)
		}

		digitRun := 0
		var prevRune rune
		hasPrev := false
		for _, r := range tc.Text {
			for catName, table := range requiredCategories {
				if unicode.Is(table, r) {
					seenCategories[catName] = true
				}
			}
			if expectedWhiteSpace[r] {
				seenWhiteSpace[r] = true
			}
			if unicode.Is(unicode.Nd, r) {
				digitRun++
				if digitRun >= 4 {
					hasFourPlusDigits = true
				}
			} else {
				digitRun = 0
			}
			if hasPrev && unicode.IsPunct(prevRune) && r == '/' {
				hasPunctSlash = true
			}
			if r == '\u0295' {
				hasU0295 = true
			}
			if !unicode.Is(assigned16, r) && unicode.In(r, unicode.L, unicode.N, unicode.M) {
				hasUnicode17Only = true
			}
			prevRune = r
			hasPrev = true
		}
		if hasPrev && expectedWhiteSpace[prevRune] {
			hasTrailingSpace = true
		}
	}

	for catName := range requiredCategories {
		require.True(t, seenCategories[catName], "corpus missing Unicode category %s", catName)
	}
	for r := range expectedWhiteSpace {
		require.True(t, seenWhiteSpace[r], "corpus missing White_Space rune %U", r)
		require.True(t, seenWSBetweenPunct[r], "corpus missing White_Space rune %U between punctuation", r)
		require.True(t, seenWSPairBetweenLetters[r], "corpus missing White_Space rune %U pair between letters", r)
	}
	for _, form := range requiredContractions {
		require.True(t, seenContractionAtEnd[form], "corpus missing contraction form %q at end of text", form)
		require.True(t, seenContractionBeforeLetter[form], "corpus missing contraction form %q before a letter", form)
	}
	require.True(t, hasLongSContraction, "corpus missing 'ſ contraction")
	require.True(t, hasFourPlusDigits, "corpus missing 4+ digit run")
	require.True(t, hasTrailingSpace, "corpus missing trailing whitespace")
	require.True(t, hasDoubleCRLF, "corpus missing \\r\\n\\r\\n")
	require.True(t, hasPunctSlash, "corpus missing punctuation followed by '/'")
	require.True(t, hasU0295, "corpus missing U+0295")
	require.True(t, hasUnicode17Only, "corpus missing Unicode 17-only rune")
	require.True(t, hasRawHex, "corpus missing raw_hex case")
	require.True(t, hasEmpty, "corpus missing empty case")
}

func TestChatTokenizerPiecesContextCanceled(t *testing.T) {
	codec, err := cachedTiktoken("cl100k_base")
	require.NoError(t, err)

	preCanceled, cancel := context.WithCancel(t.Context())
	cancel()
	called := 0
	err = codec.pieces(preCanceled, "hello world", func(string) { called++ })
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, called)

	midCtx, midCancel := context.WithCancel(t.Context())
	seen := 0
	err = codec.pieces(midCtx, "one two three", func(string) {
		seen++
		midCancel()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, seen)
}

func hasSubstringBeforeLetter(s, needle string) bool {
	for offset := 0; offset < len(s); {
		idx := strings.Index(s[offset:], needle)
		if idx < 0 {
			return false
		}
		after := offset + idx + len(needle)
		if after < len(s) {
			r, _ := utf8.DecodeRuneInString(s[after:])
			if unicode.IsLetter(r) {
				return true
			}
		}
		offset += idx + 1
	}
	return false
}

func assertMatchesChatPretokenization(
	t *testing.T,
	codec *chatTokenizer,
	encoding, name, input, expectedText string,
	want *chatPretokenizationEncoding,
) {
	t.Helper()
	require.Len(t, want.Tokens, len(want.Ends), "%s/%s: ends/tokens length mismatch", encoding, name)
	gotEnds := make([]int, 0, len(want.Ends))
	gotPieces := make([]string, 0, len(want.Ends))
	gotTokens := make([]int, 0, len(want.Tokens))
	offset := 0
	err := codec.pieces(t.Context(), input, func(piece string) {
		offset += len(piece)
		gotEnds = append(gotEnds, offset)
		gotPieces = append(gotPieces, piece)
		gotTokens = append(gotTokens, codec.countPiece(piece))
	})
	require.NoError(t, err)

	for i := 0; i < len(gotEnds) || i < len(want.Ends); i++ {
		if i < len(gotEnds) && i < len(want.Ends) && gotEnds[i] == want.Ends[i] {
			continue
		}
		var gotPiece, wantPiece string
		var gotEnd, wantEnd int
		if i < len(gotPieces) {
			gotPiece = gotPieces[i]
			gotEnd = gotEnds[i]
		}
		if i < len(want.Ends) {
			wantStart := 0
			if i > 0 {
				wantStart = want.Ends[i-1]
			}
			wantEnd = want.Ends[i]
			if wantStart <= wantEnd && wantEnd <= len(expectedText) {
				wantPiece = expectedText[wantStart:wantEnd]
			}
		}
		t.Fatalf(
			"%s/%s: first differing piece at index %d (text=%+q): got piece %+q (end=%d), want piece %+q (end=%d); got ends=%v want ends=%v",
			encoding, name, i, expectedText, gotPiece, gotEnd, wantPiece, wantEnd, gotEnds, want.Ends,
		)
	}

	wantSum := 0
	for i := range want.Tokens {
		wantSum += want.Tokens[i]
		if gotTokens[i] != want.Tokens[i] {
			t.Fatalf(
				"%s/%s: piece %d (%+q) token count = %d, want %d",
				encoding, name, i, gotPieces[i], gotTokens[i], want.Tokens[i],
			)
		}
	}

	gotTotal, err := codec.count(t.Context(), input, make(map[string]int))
	require.NoError(t, err)
	require.Equal(t, wantSum, gotTotal, "%s/%s: total count mismatch for %+q", encoding, name, expectedText)
}
