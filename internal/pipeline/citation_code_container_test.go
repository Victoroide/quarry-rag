package pipeline

import (
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/testutil"
	"github.com/stretchr/testify/require"
)

// codeAnswer is an answer with the code ranges and the final marker that
// CommonMark 0.31.2 gives it.
type codeAnswer struct {
	name, answer string
	code         []string // text of each code range, in order
	offset       int      // byte offset of the final [1]
	inCode       bool     // whether the final [1] is code
}

// containerAnswers holds the answers of the issue that tracks code in list
// items, and the dedent shapes found while fixing it.
var containerAnswers = []codeAnswer{
	{
		name:   "two-space fence with a five-space inner line",
		answer: "  ```\n  a\n     ```\n  b\n  ```\nThen [1].",
		code:   []string{"```\n  a\n     ```\n  b\n  ```"},
		offset: 34,
	},
	{
		name:   "open list fence then a top-level fence",
		answer: "1. Install:\n   ```bash\n   npm i x\n2. Run:\n```\nrun\n```\nThen restart [1].",
		code:   []string{"```bash\n   npm i x", "```\nrun\n```"},
		offset: 67,
	},
	{
		name:   "indented code opening with a fence then a two-space fence",
		answer: "Example:\n\n    ```\n    raw\n\n  ```\nx\n  ```\nThen [1].",
		code:   []string{"```\n    raw", "```\nx\n  ```"},
		offset: 46,
	},
	{
		name:   "indented code then a two-space info fence",
		answer: "Example:\n\n    ```\n    raw\n  ```js\nx\n```\nThen [1].",
		code:   []string{"```\n    raw", "```js\nx\n```"},
		offset: 45,
	},
	{
		name:   "list fence across a sibling item",
		answer: "- item\n\n      ```\n- next\n   ```\n```\nThen [1].",
		code:   []string{"```", "```", "```\nThen [1]."},
		offset: 41,
		inCode: true,
	},
	{
		name:   "ordered list fence closed at two spaces",
		answer: "1. Step:\n    ```\n    a\n2. Next:\n    ```\n  ```\nThen [1].",
		code:   []string{"```\n    a", "```", "```\nThen [1]."},
		offset: 51,
		inCode: true,
	},
	{
		name:   "ordered marker-only item with a literal marker in code",
		answer: "12.\n    ~~~\n    literal [01]\n      ~~~\nThen [1].",
		code:   []string{"~~~\n    literal [01]\n      ~~~"},
		offset: 44,
	},
}

func TestCitationCodeRangesContainerAnswers(t *testing.T) {
	for _, tc := range append(append([]codeAnswer(nil), containerAnswers...), dedentedFenceAnswers...) {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.offset, strings.LastIndex(tc.answer, "[1]"))
			ranges := citationCodeRanges(tc.answer)
			require.Equal(t, tc.code, codeRangeTexts(tc.answer, ranges))
			require.Equal(t, tc.inCode, inCitationCode(tc.offset, ranges))

			crlf := strings.ReplaceAll(tc.answer, "\n", "\r\n")
			crlfRanges := citationCodeRanges(crlf)
			var wantCRLF []string
			for _, code := range tc.code {
				wantCRLF = append(wantCRLF, strings.ReplaceAll(code, "\n", "\r\n"))
			}
			require.Equal(t, wantCRLF, codeRangeTexts(crlf, crlfRanges))
			require.Equal(t, tc.inCode, inCitationCode(strings.LastIndex(crlf, "[1]"), crlfRanges))

			tilde := strings.ReplaceAll(tc.answer, "```", "~~~")
			tildeRanges := citationCodeRanges(tilde)
			var wantTilde []string
			for _, code := range tc.code {
				wantTilde = append(wantTilde, strings.ReplaceAll(code, "```", "~~~"))
			}
			require.Equal(t, wantTilde, codeRangeTexts(tilde, tildeRanges))
			require.Equal(t, tc.inCode, inCitationCode(tc.offset, tildeRanges))
		})
	}
}

func TestCitationCodeRangesMarkerOnlyItems(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		code       []string
		inCode     bool
	}{
		{"ordered item", "12.\n    ~~~\n    literal [01]\n      ~~~\nThen [1].", []string{"~~~\n    literal [01]\n      ~~~"}, false},
		{"bullet item", "-\n  ```\n  literal [01]\n    ```\nThen [1].", []string{"```\n  literal [01]\n    ```"}, false},
		{"tab after the marker", "12.\n\t~~~\n\tliteral [01]\n\t~~~\nThen [1].", []string{"~~~\n\tliteral [01]\n\t~~~"}, false},
		{"CRLF", "12.\r\n    ~~~\r\n    literal [01]\r\n      ~~~\r\nThen [1].", []string{"~~~\r\n    literal [01]\r\n      ~~~"}, false},
		{"missing closer ends with the item", "12.\n    ~~~\n    literal [01]\nThen [1].", []string{"~~~\n    literal [01]"}, false},
		{"dedent before the closer", "-\n  ```\n  literal [01]\n```\nThen [1].", []string{"```\n  literal [01]", "```\nThen [1]."}, true},
		{"blank lines between items", "1.\n\n   ```\n   a [01]\n   ```\n\n2.\n   ```\n   b [01]\n   ```\nThen [1].", []string{"```\n   a [01]\n   ```", "```\n   b [01]\n   ```"}, false},
		{"a blank line after the marker leaves the item empty", "-\n\n  ```\n  x\n  ```\nThen [1].", []string{"```\n  x\n  ```"}, false},
		{"thematic break is not an item", "---\n    ```\nThen [1].", []string{"```"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges := citationCodeRanges(tc.text)
			if tc.code != nil {
				require.Equal(t, tc.code, codeRangeTexts(tc.text, ranges))
			}
			require.Equal(t, tc.inCode, inCitationCode(strings.LastIndex(tc.text, "[1]"), ranges))
			if strings.Contains(tc.text, "[01]") {
				require.True(t, inCitationCode(strings.Index(tc.text, "[01]"), ranges), "[01] is code")
			}
		})
	}
}

func TestCitationCodeRangesContainers(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		code       []string
		inCode     bool
	}{
		{"quoted fence", "> ```\n> x[0]\n> ```\nThen [1].", []string{"```\n> x[0]\n> ```"}, false},
		{"nested quotes", "> > ```\n> > x\n> > ```\nThen [1].", []string{"```\n> > x\n> > ```"}, false},
		{"list item in a quote", "> - ```\n>   x[0]\n>   ```\nThen [1].", []string{"```\n>   x[0]\n>   ```"}, false},
		{"quote in a list item", "- > ```\n  > x[0]\n  > ```\nThen [1].", []string{"```\n  > x[0]\n  > ```"}, false},
		{"quote in an ordered item", "1. a\n   > ```\n   > x[0]\n   > ```\nThen [1].", []string{"```\n   > x[0]\n   > ```"}, false},
		{"nested list fence", "- a\n  - b\n    ```\n    x[0]\n    ```\nThen [1].", []string{"```\n    x[0]\n    ```"}, false},
		{"indented code in a quote", ">     raw [0]\n> text [1]", []string{"raw [0]"}, false},
		{"indented code in a list item", "- a\n\n      raw [0]\n\nThen [1].", []string{"raw [0]"}, false},
		{"lazy line closes a quoted fence", "> ```\n> x\nlazy [1]", []string{"```\n> x"}, false},
		{"blank line closes a quoted fence", "> ```\n> a\n\nafter [1]", []string{"```\n> a"}, false},
		{"quote after a fence is not part of it", "```\nx\n```\n> quote [1]", []string{"```\nx\n```"}, false},
		{"fence line indented four in a quote", ">     ```\n> x [1]", []string{"```"}, false},
		{"top-level fence after a quote", "> q\n```\nx [1]\n```", []string{"```\nx [1]\n```"}, true},
		{"indented line after a setext heading", "Title\n=====\n    code [01]\nThen [1].", []string{"code [01]"}, false},
		{"thematic break before an indented line", "***\n    code [01]\nThen [1].", []string{"code [01]"}, false},
		{"paragraph interrupted by a fence", "text\n```\ncode [1]\n```", []string{"```\ncode [1]\n```"}, true},
		{"paragraph continues an indented line", "text\n    still text [1]", nil, false},
		{"link reference definition lines", "[a]: /u\n[b]: /v\n    c [1]\n", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges := citationCodeRanges(tc.text)
			require.Equal(t, tc.code, codeRangeTexts(tc.text, ranges))
			require.Equal(t, tc.inCode, inCitationCode(strings.LastIndex(tc.text, "[1]"), ranges))
			requireWellFormedCodeRanges(t, tc.text, ranges)
		})
	}
}

func TestCitationCodeRangesUnclosedFenceEndsWithContainer(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		code       []string
	}{
		{"list item", "- item\n  ```\n  code [01]\n- next [1]", []string{"```\n  code [01]"}},
		{"block quote", "> ```\n> code [01]\nnot code [1]", []string{"```\n> code [01]"}},
		{"answer", "text\n```\ncode [1]", []string{"```\ncode [1]"}},
		{"blank lines inside the item", "1. a\n   ```\n   x\n\n   y [01]\n2. b [1]", []string{"```\n   x\n\n   y [01]"}},
		{"item inside a quote", "> - ```\n>   a\n> next [1]", []string{"```\n>   a"}},
		{"deeper item inside a list", "- a\n  - b\n    ```\n    code [01]\n  - c [1]", []string{"```\n    code [01]"}},
		{"nothing but an opener in an item", "- ```\ntext [1]", []string{"```"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges := citationCodeRanges(tc.text)
			require.Equal(t, tc.code, codeRangeTexts(tc.text, ranges))
			require.Equal(t, strings.Contains(tc.name, "answer"), inCitationCode(strings.LastIndex(tc.text, "[1]"), ranges))
		})
	}
}

func TestCitationCodeRangesHTMLBlocks(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		code       []string
	}{
		{"block element holds fences", "<div>\n```\nx [01]\n```\n</div>\n\nThen [1].", nil},
		{"pre holds indented lines", "<pre>\n    indented [01]\n</pre>\n\nThen [1].", nil},
		{"comment holds a fence", "<!--\n```\nx\n```\n-->\nThen [1].", nil},
		{"script holds indented lines", "<script>\n    x [01]\n</script>\n", nil},
		{"processing instruction", "<?php\n    x [01]\n?>\n", nil},
		{"CDATA section", "<![CDATA[\n    x [01]\n]]>\n", nil},
		{"declaration with a lowercase name", "<!doctype html>\n    x [01]\n\nThen [1].", []string{"x [01]"}},
		{"complete tag on its own line", "<custom-tag>\n    x [01]\n\nafter [1]", nil},
		{"code element is not code", "<code>\nx [01]\n</code>\n\nThen [1].", nil},
		{"inline span on an HTML block line", "<div>\n`a[01]`\n</div>\n", []string{"`a[01]`"}},
		{"fence after an HTML block", "<div>\n\n```\nx [01]\n```\nThen [1].", []string{"```\nx [01]\n```"}},
		{"HTML block inside a list item", "- <div>\n  ```\n  x [01]\n  ```\n\nThen [1].", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges := citationCodeRanges(tc.text)
			require.Equal(t, tc.code, codeRangeTexts(tc.text, ranges))
			require.False(t, inCitationCode(strings.LastIndex(tc.text, "[1]"), ranges))
		})
	}
}

// TestCitationCodeRangesHTMLBlockStarts checks every start condition of
// CommonMark 0.31.2 section 4.6 by whether the marker [7] is code after a line
// L that may or may not start an HTML block, because a block that starts
// keeps a following fence and indented line out of code and a paragraph keeps
// an indented line out of code. The four answers per line are:
//
//	A  L, then a fence directly below it
//	B  L, a blank line, then a fence
//	C  a paragraph line, then L, then a fence
//	D  L inside a block quote, then an indented line
//
// Each expectation lists A to D, with 1 where [7] is code. The four
// self-closing raw tags follow the specification text, which excludes the
// four names from type 7, and not the reference implementations, which read
// them as complete tags.
func TestCitationCodeRangesHTMLBlockStarts(t *testing.T) {
	for _, tc := range []struct {
		lines []string
		code  string
	}{
		{[]string{"<script>", "<PRE", `<style type="t">`, "<textarea\t>", "<script"}, "0001"},
		{[]string{"<script/>", "<pre/>", "<STYLE/>", "<textarea/>", "</script", "<script\f>"}, "1110"},
		{[]string{"<!-- c", "<?php", "<![CDATA["}, "0001"},
		{[]string{"<!DOCTYPE html>", "<!doctype html>"}, "1111"},
		{[]string{"<!1>", "<!"}, "1110"},
		{[]string{"<div>", "</div>", `<DIV class="a">`, "<div\tclass=\"a\">", "<div/>", "<div"}, "0101"},
		{[]string{"</ div>", "< div>"}, "1110"},
		{[]string{`<meta charset="utf-8">`}, "0111"},
		{[]string{"<meta foo"}, "1110"},
		{[]string{"<custom>", `<custom a="b" />`, "</custom>", "</custom >", "<custom>\t", "</script>", "</pre>"}, "0111"},
		{[]string{"< custom>", "<custom", "<custom>x", "</ custom>"}, "1110"},
	} {
		for _, line := range tc.lines {
			t.Run(line, func(t *testing.T) {
				var got strings.Builder
				for _, answer := range []string{
					line + "\n```\nx [7]\n```",
					line + "\n\n```\nx [7]\n```",
					"Para\n" + line + "\n```\nx [7]\n```",
					"> " + line + "\n    x [7]",
				} {
					if inCitationCode(strings.Index(answer, "[7]"), citationCodeRanges(answer)) {
						got.WriteByte('1')
					} else {
						got.WriteByte('0')
					}
				}
				require.Equal(t, tc.code, got.String(), "A, B, C and D for %q", line)
			})
		}
	}
}

func TestCitationCodeRangesLineEndingsAndBytes(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		code       []string
	}{
		{"NUL and invalid UTF-8 in a fence", "```\n\x00\xff[01]\n```\nThen [1].", []string{"```\n\x00\xff[01]\n```"}},
		{"invalid UTF-8 before a span", "\xff `a[01]` [1]", []string{"`a[01]`"}},
		{"multibyte list fence", "1. 档案:\n   ```\n   记录 [01]\n   ```\n2. 完成 [1].", []string{"```\n   记录 [01]\n   ```"}},
		{"multibyte info string", "```档案\nx\n```", []string{"```档案\nx\n```"}},
		{"lone carriage return inside a fence", "```\na\rb\n```\nThen [1].", []string{"```\na\rb\n```"}},
		{"CRLF indented code", "Example:\r\n\r\n    raw [01]\r\n\r\nThen [1].", []string{"raw [01]"}},
		{"mixed endings", "- a\r\n  ```\n  x\r\n  ```\nThen [1].", []string{"```\n  x\r\n  ```"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranges := citationCodeRanges(tc.text)
			require.Equal(t, tc.code, codeRangeTexts(tc.text, ranges))
			requireWellFormedCodeRanges(t, tc.text, ranges)
			require.False(t, inCitationCode(strings.LastIndex(tc.text, "[1]"), ranges))
			requireLineEndingEquivalence(t, tc.text)
		})
	}
	// A tab at every column before a fence and before indented code.
	for column := range 8 {
		for _, text := range []string{
			strings.Repeat(" ", column) + "\t```\nx\n```\nThen [1].",
			"- a\n" + strings.Repeat(" ", column) + "\tindented\n\nThen [1].",
			"> " + strings.Repeat(" ", column) + "\t```\n> x\n> ```\nThen [1].",
		} {
			ranges := citationCodeRanges(text)
			requireWellFormedCodeRanges(t, text, ranges)
			requireRangesCoverReference(t, text, ranges)
			requireLineEndingEquivalence(t, text)
		}
	}
}

func TestFinalizeCitationsRuneOffsetsAfterListFence(t *testing.T) {
	answer := "1. 档案:\n   ```\n   记录 [01]\n2. 完成 [1]."
	for _, streaming := range []bool{false, true} {
		got, citations := preservingFinalize(t, answer, 1, streaming, true)
		require.Equal(t, answer, got)
		require.Equal(t, []int{utf8.RuneCountInString("1. 档案:\n   ```\n   记录 [01]\n2. 完成 ")}, citationOffsets(citations))
	}
}

func TestPreserveCodeMarkerNeverEnclosesCode(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
	}{
		{"marker around indented digits", "[1,\n\n    2\n\n, 3]"},
		{"marker around a quoted fence", "[1,\n\n> ```\n> 2\n> ```\n, 3]"},
		{"marker starting before code and ending inside it", "[1,\n\n    2]\n"},
		{"two markers sharing one code block", "[1,\n\n    2\n\n, 3] [1,\n\n    2\n\n, 3]"},
		{"nested brackets around code", "[[1,\n\n    2\n\n, 3] 1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cleaned, literal := cleanCitationMarkersInto(tc.answer, 3, nil, citationCodeRanges(tc.answer))
			require.Equal(t, tc.answer, cleaned, "JSON cleanup must not edit code")
			require.NotEmpty(t, literal)
			for _, streaming := range []bool{false, true} {
				got, citations := preservingFinalize(t, tc.answer, 3, streaming, true)
				require.Equal(t, tc.answer, got)
				require.Empty(t, citations)
			}
		})
	}
	// Brackets that close before the code are still markers.
	answer := "[1] and [2,\n\n    2\n\n]"
	cleaned, _ := cleanCitationMarkersInto(answer, 3, nil, citationCodeRanges(answer))
	require.Equal(t, answer, cleaned)
	got, citations := preservingFinalize(t, "Use [1]\n\n    2\n\n[1]", 3, true, true)
	require.Equal(t, "Use [1]\n\n    2\n\n[1]", got)
	require.Equal(t, []int{4, 16}, citationOffsets(citations))
}

func TestCitationCodeRangesStructureLimits(t *testing.T) {
	t.Run("size", func(t *testing.T) {
		prefix := "Then [1] `c`\n"
		for size, wantLimited := range map[int]bool{maxCodeStructureBytes - 1: false, maxCodeStructureBytes: false, maxCodeStructureBytes + 1: true} {
			answer := prefix + strings.Repeat("x", size-len(prefix))
			require.Equal(t, size, len(answer))
			require.Equal(t, wantLimited, codeStructureLimited(answer), size)
			if wantLimited {
				require.Equal(t, [][2]int{{0, len(answer)}}, citationCodeRanges(answer))
			} else {
				require.Equal(t, []string{"`c`"}, codeRangeTexts(answer, citationCodeRanges(answer)))
			}
		}
	})
	t.Run("depth", func(t *testing.T) {
		for depth, wantLimited := range map[int]bool{maxCodeStructureDepth - 1: false, maxCodeStructureDepth: false, maxCodeStructureDepth + 1: true} {
			quotes := strings.Repeat(">", depth)
			answer := quotes + "```\n" + quotes + "x [01]\n"
			require.Equal(t, depth, containerDepthBound(answer))
			require.Equal(t, wantLimited, codeStructureLimited(answer), depth)
			if wantLimited {
				require.Equal(t, [][2]int{{0, len(answer)}}, citationCodeRanges(answer))
			} else {
				require.Equal(t, []string{"```\n" + quotes + "x [01]"}, codeRangeTexts(answer, citationCodeRanges(answer)))
			}

			cr := strings.ReplaceAll(answer, "\n", "\r")
			for _, candidate := range []string{cr, "a\r" + cr} {
				require.Equal(t, depth, containerDepthBound(candidate))
				require.Equal(t, wantLimited, codeStructureLimited(candidate), depth)
				if wantLimited {
					require.Equal(t, [][2]int{{0, len(candidate)}}, citationCodeRanges(candidate))
				} else {
					require.Equal(t, []string{"```\r" + quotes + "x [01]"}, codeRangeTexts(candidate, citationCodeRanges(candidate)))
				}
			}
		}
	})
	t.Run("thematic break counts as markers", func(t *testing.T) {
		parsed := strings.Repeat("* ", 21) + "\nThen [1]."
		require.False(t, codeStructureLimited(parsed))
		limited := strings.Repeat("* ", 22) + "\nThen [1]."
		require.True(t, codeStructureLimited(limited))
		require.Equal(t, [][2]int{{0, len(limited)}}, citationCodeRanges(limited))
	})
	t.Run("indentation without a marker does not count", func(t *testing.T) {
		answer := strings.Repeat(" ", 200) + "```\nx\n```"
		require.False(t, codeStructureLimited(answer))
		ranges := citationCodeRanges(answer)
		require.NotEmpty(t, ranges)
		require.NotEqual(t, [][2]int{{0, len(answer)}}, ranges)
	})
	t.Run("indented markers count half their columns", func(t *testing.T) {
		require.False(t, codeStructureLimited(strings.Repeat(" ", 2*(maxCodeStructureDepth-1))+"- a"))
		require.True(t, codeStructureLimited(strings.Repeat(" ", 2*maxCodeStructureDepth)+"- a"))
	})
	t.Run("pathological input above the size bound is not scanned", func(t *testing.T) {
		answer := strings.Repeat(">", 1<<20)
		require.True(t, codeStructureLimited(answer))
		require.Equal(t, [][2]int{{0, len(answer)}}, citationCodeRanges(answer))
	})
}

func TestMeasureCodeStructure(t *testing.T) {
	prefix := "Then [1] `c`\n"
	sized := func(n int) string { return prefix + strings.Repeat("x", n-len(prefix)) }
	for _, tc := range []struct {
		name        string
		answer      string
		wantDepth   int
		wantLimited bool
	}{
		{
			name:        "empty answer",
			answer:      "",
			wantDepth:   0,
			wantLimited: false,
		},
		{
			name:        "exactly max bytes",
			answer:      sized(maxCodeStructureBytes),
			wantDepth:   0,
			wantLimited: false,
		},
		{
			name:        "one byte over max bytes",
			answer:      sized(maxCodeStructureBytes + 1),
			wantDepth:   -1,
			wantLimited: true,
		},
		{
			name:        "oversized with deep containers skips depth scan",
			answer:      strings.Repeat(">", maxCodeStructureBytes+1),
			wantDepth:   -1,
			wantLimited: true,
		},
		{
			name:        "max depth within size bound",
			answer:      strings.Repeat(" ", 2*(maxCodeStructureDepth-1)) + "- a",
			wantDepth:   maxCodeStructureDepth,
			wantLimited: false,
		},
		{
			name:        "over max depth within size bound",
			answer:      strings.Repeat(" ", 2*maxCodeStructureDepth) + "- a",
			wantDepth:   maxCodeStructureDepth + 1,
			wantLimited: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := measureCodeStructure(tc.answer)
			require.Equal(t, len(tc.answer), got.bytes)
			require.Equal(t, tc.wantDepth, got.depth)
			require.Equal(t, tc.wantLimited, got.limited())
			require.Equal(t, tc.wantLimited, codeStructureLimited(tc.answer))
			if tc.wantDepth >= 0 {
				require.Equal(t, containerDepthBound(tc.answer), got.depth)
			}
			ranges := measuredCodeRanges(tc.answer, got)
			require.Equal(t, citationCodeRanges(tc.answer), ranges)
			if tc.answer == "" {
				require.Nil(t, ranges)
				require.Nil(t, citationCodeRanges(""))
				require.Nil(t, measuredCodeRanges("", codeStructure{depth: -1}))
			}
		})
	}
}

func TestPreserveCodeOffSkipsStructureLimit(t *testing.T) {
	// Without the option an oversized or deeply nested answer is cleaned as
	// before, and the structure limit is never consulted or logged.
	for _, answer := range []string{
		strings.Repeat(">", maxCodeStructureDepth+1) + " text [9] [1] [01]",
		"text [9] [1] [01] " + strings.Repeat("x", maxCodeStructureBytes),
	} {
		wantAnswer, want := VerifyCitations(answer, citationEvidence("first station open"))
		var logs strings.Builder
		testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logs, nil)))
		for _, streaming := range []bool{false, true} {
			got, citations := preservingFinalize(t, answer, 1, streaming, false)
			if !streaming {
				require.Equal(t, wantAnswer, got)
				require.Equal(t, citationOffsets(want), citationOffsets(citations))
				require.Contains(t, got, "[1]")
				require.NotContains(t, got, "[9]")
			}
		}
		require.Empty(t, logs.String())
	}
}

func TestFinalizeCitationsLogsStructureLimit(t *testing.T) {
	answer := strings.Repeat(">", maxCodeStructureDepth+1) + " secret text [1]"
	var logs strings.Builder
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logs, nil)))
	for _, streaming := range []bool{false, true} {
		logs.Reset()
		got, citations := preservingFinalize(t, answer, 1, streaming, true)
		require.Equal(t, answer, got)
		require.Empty(t, citations)
		require.Equal(t, 1, strings.Count(logs.String(), "\n"), "one warning per query")
		require.Contains(t, logs.String(), `"level":"WARN"`)
		require.Contains(t, logs.String(), `"answer_bytes":`)
		require.Contains(t, logs.String(), `"depth_bound":`)
		require.NotContains(t, logs.String(), "secret")
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(logs.String()), &record))
		require.Equal(t, float64(len(answer)), record["answer_bytes"])
		require.Equal(t, float64(containerDepthBound(answer)), record["depth_bound"])
	}
	logs.Reset()
	_, _ = preservingFinalize(t, "within the limits [1]", 1, false, true)
	require.Empty(t, logs.String())
}

func TestFinalizeCitationsLogsOversizedWithoutDepth(t *testing.T) {
	answer := strings.Repeat(">", maxCodeStructureBytes+1) + " secret [1]"
	var logs strings.Builder
	testutil.SetDefaultLogger(t, slog.New(slog.NewJSONHandler(&logs, nil)))
	for _, streaming := range []bool{false, true} {
		logs.Reset()
		got, citations := preservingFinalize(t, answer, 1, streaming, true)
		require.Equal(t, answer, got)
		require.Empty(t, citations)
		require.Equal(t, 1, strings.Count(logs.String(), "\n"), "one warning per query")
		require.Contains(t, logs.String(), `"level":"WARN"`)
		require.Contains(t, logs.String(), `"answer_bytes":`)
		require.NotContains(t, logs.String(), `"depth_bound"`)
		require.NotContains(t, logs.String(), "secret")
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(logs.String()), &record))
		require.Equal(t, float64(len(answer)), record["answer_bytes"])
		require.NotContains(t, record, "depth_bound")
	}
}

// adversarialShapes builds answers of about size bytes within the structure
// limits that are costly for a naive Markdown parser.
func adversarialShapes(size int) map[string]string {
	repeat := func(unit string) string { return strings.Repeat(unit, size/len(unit)+1)[:size] }
	var runs strings.Builder
	for n := 1; runs.Len() < size; n++ {
		runs.WriteString(strings.Repeat("`", n%64+1))
		runs.WriteString(" a ")
	}
	var staircase strings.Builder
	for staircase.Len() < size {
		for depth := range 15 {
			staircase.WriteString(strings.Repeat("  ", depth) + "- item\n")
		}
	}
	return map[string]string{
		"nested quotes":         repeat(strings.Repeat(">", 31) + " quoted text\n"),
		"nested lists":          repeat(strings.Repeat("- ", 16) + "item\n"),
		"mixed quotes+lists":    repeat(strings.Repeat("> - ", 8) + "item\n"),
		"list staircase":        staircase.String()[:size],
		"link references":       repeat("[label]: /url \"title\"\n"),
		"many fences":           repeat("```\nx\n```\n"),
		"unclosed fences":       repeat("- ```\n  x\n"),
		"tab indent":            repeat("\t\t\t\tx\n"),
		"backtick runs":         runs.String()[:size],
		"blank lines":           repeat("\n"),
		"indented code lines":   repeat("    code [01]\n"),
		"html blocks":           repeat("<div>\n```\n</div>\n\n"),
		"empty items":           repeat("-\n\n"),
		"lone carriage returns": repeat("\r"),
		"carriage return lines": repeat("a\r"),
	}
}

func TestCitationCodeRangesLinearWithinLimits(t *testing.T) {
	const small, large = 16 << 10, 64 << 10
	smallShapes, largeShapes := adversarialShapes(small), adversarialShapes(large)
	for name, text := range largeShapes {
		t.Run(name, func(t *testing.T) {
			require.False(t, codeStructureLimited(text), "the shape must stay within the bounds")
			require.False(t, codeStructureLimited(smallShapes[name]))
			allocs := func(text string) float64 {
				return testing.AllocsPerRun(3, func() { citationCodeRanges(text) })
			}
			low, high := allocs(smallShapes[name]), allocs(text)
			// Four times the input may cost about four times the allocations.
			require.LessOrEqual(t, high, 5*low+50, "allocations grew faster than the input: %.0f -> %.0f", low, high)
		})
	}
}

func TestCitationCodeRangesLoneCarriageReturnLinearCost(t *testing.T) {
	const (
		size = maxCodeStructureBytes
		runs = 5
	)
	repeat := func(unit string) string { return strings.Repeat(unit, size/len(unit)+1)[:size] }
	minDuration := func(fn func()) time.Duration {
		fn()
		var best time.Duration
		for i := range runs {
			start := time.Now()
			fn()
			if d := time.Since(start); i == 0 || d < best {
				best = d
			}
		}
		return best
	}
	shapes := []struct {
		name string
		lf   string
		cr   string
	}{
		{"blank lines", repeat("\n"), repeat("\r")},
		{"word lines", repeat("a\n"), repeat("a\r")},
		{"inline spans", repeat("`a`\n"), repeat("`a`\r")},
		{"word lines before final lf", repeat("a\n"), repeat("a\r")[:size-1] + "\n"},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			require.False(t, codeStructureLimited(shape.lf))
			require.False(t, codeStructureLimited(shape.cr))
			for _, target := range []struct {
				name string
				run  func(string)
			}{
				{"containerDepthBound", func(s string) { _ = containerDepthBound(s) }},
				{"citationCodeRanges", func(s string) { _ = citationCodeRanges(s) }},
			} {
				t.Run(target.name, func(t *testing.T) {
					lf := minDuration(func() { target.run(shape.lf) })
					cr := minDuration(func() { target.run(shape.cr) })
					require.LessOrEqual(t, cr, 4*lf, "lone CR (%v) exceeded 4x LF (%v)", cr, lf)
				})
			}
		})
	}
}
