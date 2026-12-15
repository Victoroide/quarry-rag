package pipeline

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

const fuzzMaxAnswerBytes = 64 << 10

var dedentedFenceFuzzSeeds = []string{
	"1. Step:\r\n    ```\r\n    a\r\n \t \r\n    b\r\n    ```\r\nThen [1].",
	"1. Step:\n    ```\n\tcode\n    ```\nThen [1].",
	"1. Step:\n    ```\n    code\n```\nThen [1].",
	"1. Step:\n    ```\n    code\n ```\nThen [1].",
	"1. Step:\n    ```\n `x[0]`\nThen [1].",
}

func FuzzCitationCodeRanges(f *testing.F) {
	for _, tc := range append(append([]codeAnswer(nil), containerAnswers...), dedentedFenceAnswers...) {
		f.Add(tc.answer)
	}
	for _, seed := range dedentedFenceFuzzSeeds {
		f.Add(seed)
	}
	for _, seed := range []string{
		"[1,\n\n    2\n\n, 3]", "> - ```\n>   a\n> next [1]", "<div>\n```\n</div>\n\n`a`", "\t\tx\n", "- a\n\n      raw\n- b\n   ```\n```\n[1]",
		"a `b[0]` c", "``a`b``", "`foo\\`bar`", "\\`x`", "```go\nx\n\ny\n```\n[1]", "~~~\na\n~~~~", "```\r\nx\r\n```\r\n",
		"```\ncode\n``` [1]", "   ```\nx", "    ```\nx\n    ```", "```x`y```", "> ```\n> a\n> ```", "档案 `x[0]` 记录", "\xff`\xfe`", "~~~`",
		"1. Install:\n    ```bash\n    npm i x[0]\n   ```\nThen restart [1].",
		"- Install:\n  ```bash\n  npm i x[0]\n    ```\nThen restart [1].",
		"   ```bash\n   x[0]\n      ```\n[1]",
		"```\n    ```\n[1]\n```",
		"<script/>\n\n```\nx\n```", "<meta x>\n```\nx\n```", "</ div>\n```\nx\n```", "> <!doctype x>\n    y",
		"\n" + strings.Repeat("\t", 16) + "*", "\r" + strings.Repeat("\t", 16) + "*", "Intro\r```\nx = a[7]\n```\nThen [1].",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > fuzzMaxAnswerBytes {
			t.Skip()
		}
		ranges := citationCodeRanges(text)
		require.Equal(t, ranges, citationCodeRanges(text))
		if text == "" {
			require.Empty(t, ranges)
		}
		limited := codeStructureLimited(text)
		valid := utf8.ValidString(text)
		previous := 0
		for _, r := range ranges {
			require.LessOrEqual(t, previous, r[0])
			require.Less(t, r[0], r[1])
			require.LessOrEqual(t, r[1], len(text))
			previous = r[1]
			if valid {
				require.True(t, utf8.RuneStart(text[r[0]]), "range starts inside a UTF-8 sequence")
				require.True(t, r[1] == len(text) || utf8.RuneStart(text[r[1]]), "range ends inside a UTF-8 sequence")
			}
			if !limited {
				// A parsed range starts on content or a delimiter, never on a line terminator.
				require.NotEqual(t, byte('\n'), text[r[0]], "a range starts on a line feed")
				require.NotEqual(t, byte('\r'), text[r[0]], "a range starts on a carriage return")
			}
		}
		if limited {
			require.Equal(t, [][2]int{{0, len(text)}}, ranges)
		}
		if !strings.Contains(text, "\r") {
			require.Equal(t, ranges, citationCodeRanges(strings.ReplaceAll(text, "\n", "\r")), "CR form of %q", text)
		}
		// The membership scan is quadratic, so only short inputs get it.
		for pos := range min(len(text), 2048) {
			inside := false
			for _, r := range ranges {
				inside = inside || (r[0] <= pos && pos < r[1])
			}
			require.Equal(t, inside, inCitationCode(pos, ranges), pos)
		}
	})
}

func FuzzVerifyCitationsPreservingCode(f *testing.F) {
	for _, tc := range append(append([]codeAnswer(nil), containerAnswers...), dedentedFenceAnswers...) {
		f.Add(tc.answer, uint8(1))
	}
	for _, seed := range dedentedFenceFuzzSeeds {
		f.Add(seed, uint8(1))
	}
	for _, seed := range []string{
		"The first station is `stations[0]` [1].", "Use `a[01]` here [1].", "Use `items[1]` for the second item [1].",
		"```go\nx := a[0]\n\ny := b[1]\n```\nDone [1].", "Press the ` key [0].\n\nThen run `ls` [1].", "`a[9]` b [9] [1]",
		"Archive [see `x` 1] [1]", "`a`[0]`b`", "~~~\na[0]\n~~~~\n[1]", "```\ncode\n``` [1]", "[1[99]]", "plain [1, 2][999]", "\xff`[1]`",
		"1. Install:\n    ```bash\n    npm i x[0]\n   ```\nThen restart [1].",
		"- Install:\n  ```bash\n  npm i x[0]\n    ```\nThen restart [1].",
		"[1,\n\n    2\n\n, 3]", "[1,\n\n    2]\n", "[[1,\n\n    2\n\n, 3] 1]", "> ```\n> [1]\n> ```\n[1]", "\t[1, 2]\n\n[1]",
	} {
		f.Add(seed, uint8(3))
	}
	f.Fuzz(func(t *testing.T, answer string, count uint8) {
		if len(answer) > fuzzMaxAnswerBytes {
			t.Skip()
		}
		excerpts := int(count) % 9
		// Without a delimiter, an indentation that can start code or a structure
		// beyond the limits, both modes agree.
		hasCode := strings.ContainsAny(answer, "`~\t") || strings.Contains(answer, "    ") || codeStructureLimited(answer)
		for _, streaming := range []bool{false, true} {
			legacyAnswer, legacy := preservingFinalize(t, answer, excerpts, streaming, false)
			gotAnswer, got := preservingFinalize(t, answer, excerpts, streaming, true)
			if !hasCode {
				require.Equal(t, legacyAnswer, gotAnswer)
				require.Equal(t, legacy, got)
			}
			if streaming {
				require.Equal(t, answer, gotAnswer)
			}
			literal := citationCodeRanges(answer)
			if !streaming {
				_, cleanedLiteral := cleanCitationMarkersInto(answer, excerpts, nil, citationCodeRanges(answer))
				require.Len(t, cleanedLiteral, len(literal))
				for i, r := range literal {
					require.Equal(t, answer[r[0]:r[1]], gotAnswer[cleanedLiteral[i][0]:cleanedLiteral[i][1]])
				}
				literal = cleanedLiteral
			}
			runes := []rune(gotAnswer)
			previous := 0
			for _, c := range got {
				require.LessOrEqual(t, previous, c.Offset)
				previous = c.Offset
				require.Less(t, c.Offset, len(runes))
				require.Equal(t, '[', runes[c.Offset])
				markerEnd := c.markerByte + citationMarker.FindStringIndex(gotAnswer[c.markerByte:])[1]
				require.False(t, overlapsCitationCode(c.markerByte, markerEnd, literal))
				require.GreaterOrEqual(t, c.Excerpt, 1)
				require.LessOrEqual(t, c.Excerpt, excerpts)
			}
			if streaming {
				continue
			}
			for _, match := range citationMarker.FindAllStringIndex(gotAnswer, -1) {
				if overlapsCitationCode(match[0], match[1], literal) {
					continue
				}
				for _, number := range citationNumbers(gotAnswer[match[0]:match[1]]) {
					require.GreaterOrEqual(t, number, 1, strconv.Quote(gotAnswer))
					require.LessOrEqual(t, number, excerpts)
				}
			}
		}
	})
}
