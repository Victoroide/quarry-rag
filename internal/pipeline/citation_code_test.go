package pipeline

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/stretchr/testify/require"
)

// dedentedFenceAnswers holds the answers whose list or indented-code fences end
// at a dedent before a top-level fence.
var dedentedFenceAnswers = []codeAnswer{
	{
		name:   "answer 1 list fence dedent to sibling",
		answer: "1. Install:\n    ```bash\n    npm i x\n2. Run:\n```\nrun\n```\nThen restart [1].",
		code:   []string{"```bash\n    npm i x", "```\nrun\n```"},
		offset: 69,
	},
	{
		name:   "answer 2 list fence dedent after blank",
		answer: "1. Install:\n    ```bash\n    npm i x\n\n```\nrun\n```\nThen restart [1].",
		code:   []string{"```bash\n    npm i x\n", "```\nrun\n```"},
		offset: 62,
	},
	{
		name:   "answer 3 indented code block fence dedent",
		answer: "Example:\n\n    ```\n    raw\n\n```\nx\n```\nThen [1].",
		code:   []string{"```\n    raw", "```\nx\n```"},
		offset: 42,
	},
}

func TestCitationCodeRanges(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		{"empty", "", nil},
		{"inline span", "a `b[0]` c", []string{"`b[0]`"}},
		{"span holding a shorter run", "x ``a`b`` y", []string{"``a`b``"}},
		{"closer must match the opener width", "`a`` b``` c`", []string{"`a`` b``` c`"}},
		{"two spans", "`x[0]` and `y[2]`", []string{"`x[0]`", "`y[2]`"}},
		{"backslash is literal inside a span", "`foo\\`bar`", []string{"`foo\\`"}},
		{"escaped opener", "\\`not code`", nil},
		{"escaped backslash before an opener", "\\\\`code`", []string{"`code`"}},
		{"escape leaves a shorter opener", "\\``a`", []string{"`a`"}},
		{"backslash before a letter does not escape", "\\a `b`", []string{"`b`"}},
		{"unmatched backtick", "a ` b", nil},
		{"span does not cross a line", "a `b\nc` d", nil},
		{"stray backtick does not hide the next line", "Press ` key.\nThen `ls`.", []string{"`ls`"}},
		{"backtick fence with an info string and a blank line", "```go\nx := a[0]\n\ny := b[1]\n```\nDone [1].", []string{"```go\nx := a[0]\n\ny := b[1]\n```"}},
		{"tilde fence", "~~~\nx[0]\n~~~\n[1]", []string{"~~~\nx[0]\n~~~"}},
		{"closing fence longer than the opener", "~~~\na[0]\n~~~~\n[1]", []string{"~~~\na[0]\n~~~~"}},
		{"closing fence shorter than the opener", "````\na\n```\nb\n````\n[1]", []string{"````\na\n```\nb\n````"}},
		{"closing fence followed by text", "```\ncode\n``` [1]", []string{"```\ncode\n``` [1]"}},
		{"closing fence with other character", "~~~\na\n```\nb", []string{"~~~\na\n```\nb"}},
		{"closing fence with trailing blanks", "```\na\n```  \t\nb", []string{"```\na\n```"}},
		{"unclosed fence runs to the end", "text\n```\ncode [1]", []string{"```\ncode [1]"}},
		{"lone fence", "```", []string{"```"}},
		{"three-space indent is a fence", "   ```\nx\n   ```\n[1]", []string{"```\nx\n   ```"}},
		{"four-space indent is an indented code block", "    ```\nx\n    ```", []string{"```"}},
		{"list item fence closed at three spaces", "1. Install:\n    ```bash\n    npm i x[0]\n   ``` \nThen restart [1].", []string{"```bash\n    npm i x[0]\n   ```"}},
		{"list item fence closed at four spaces", "- Install:\n  ```bash\n  npm i x[0]\n    ``` \nThen restart [1].", []string{"```bash\n  npm i x[0]\n    ```"}},
		{"list item fence closed at six spaces", "1. Install:\n   ```bash\n   npm i x[0]\n      ```\nThen restart [1].", []string{"```bash\n   npm i x[0]\n      ```"}},
		{"top-level fence ignores four-space literal fence", "```markdown\n    ```\n```\nThen [1].", []string{"```markdown\n    ```\n```"}},
		{"one-space fence ignores four-space literal fence", " ```markdown\n    ```\n ```\nThen [1].", []string{"```markdown\n    ```\n ```"}},
		{"tilde fences and indented code with a length mismatch", "    ~~~~\n    a[0]\n   ~~~\n   ~~~~\n`b` [1]\n  ~~~\n  x[0]\n     ~~\n     ~~~~\nDone [2].", []string{"~~~~\n    a[0]", "~~~\n   ~~~~", "`b`", "~~~\n  x[0]\n     ~~\n     ~~~~\nDone [2]."}},
		{"indented code before a fence", "    ```a`b\n   ```\nx\n   ```\n`c`", []string{"```a`b", "```\nx\n   ```", "`c`"}},
		{"tab indent is an indented code block", "\t```\nx[0]\n\t```", []string{"```"}},
		{"fence after indented code", "    ```bash\n    `x[0]`\n   ``` \n`y[0]` [1]", []string{"```bash\n    `x[0]`", "``` \n`y[0]` [1]"}},
		{"indented code then an inline span", "    ```bash\n`x[0]`\nThen [1].", []string{"```bash", "`x[0]`"}},
		{"CRLF list item fences", "1. Install:\r\n    ```bash\r\n    npm i x[0]\r\n   ```\r\n- Next:\r\n  ```bash\r\n  npm i y[0]\r\n    ```\r\nThen [1].", []string{"```bash\r\n    npm i x[0]\r\n   ```", "```bash\r\n  npm i y[0]\r\n    ```"}},
		{"fence inside a block quote", "> ```\n> x[0]\n> ```", []string{"```\n> x[0]\n> ```"}},
		{"backtick in the info string is not a fence", "```a`b\nx[0]", nil},
		{"single-line triple backtick span", "```x`y``` [1]", []string{"```x`y```"}},
		{"tilde info string may hold a backtick", "~~~a`b\nx\n~~~", []string{"~~~a`b\nx\n~~~"}},
		{"no inline scan inside a fence", "```\na `b\n```\n`c`", []string{"```\na `b\n```", "`c`"}},
		{"CRLF line endings", "```\r\nx[0]\r\n```\r\nDone [1].", []string{"```\r\nx[0]\r\n```"}},
		{"CRLF closes an inline line", "`a`\r\n`b`", []string{"`a`", "`b`"}},
		{"span does not cross a lone carriage return", "a `b\rc` d", nil},
		{"span before a lone carriage return and a fence", "Intro `x[1]`\r```\ny\n```", []string{"`x[1]`", "```\ny\n```"}},
		{"span before a final carriage return", "`a`\r", []string{"`a`"}},
		{"lone carriage return before a fence", "Intro\r```\nx = a[7]\n```\nThen [1].", []string{"```\nx = a[7]\n```"}},
		{"multibyte text around a span", "档案 `x[0]` 记录", []string{"`x[0]`"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, r := range citationCodeRanges(tc.text) {
				got = append(got, tc.text[r[0]:r[1]])
			}
			require.Equal(t, tc.want, got)
		})
	}
	require.Equal(t, [][2]int{{2, 8}}, citationCodeRanges("a `b[0]` c"))
}

func TestCitationCodeRangesDedentControls(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		offset     int
		wantInside bool
		wantSpans  []string
	}{
		{
			name:       "thematic break before two-space fence",
			text:       "- - -\n  ```\nliteral\n```\nThen [1].",
			offset:     29,
			wantInside: false,
		},
		{
			name:       "non-one ordered continuation before three-space fence",
			text:       "Paragraph text\n2. continuation\n   ```\nliteral\n```\nThen [1].",
			offset:     55,
			wantInside: false,
		},
		{
			name:       "block quote before ordered list",
			text:       "> Quote\n2. Second\n   ```\n   literal [01]\n    ```\nThen [1].",
			offset:     54,
			wantInside: false,
		},
		{
			name:       "quoted ordered heading before outside paragraph",
			text:       "> 1. # Heading\nOutside paragraph\n2. continuation\n   ```\nliteral [01]\n```\nThen [1].",
			offset:     78,
			wantInside: false,
		},
		{
			name:       "nested quoted heading before outside paragraph",
			text:       "> > # Heading\nOutside paragraph\n2. continuation\n   ```\nliteral [01]\n```\nThen [1].",
			offset:     77,
			wantInside: false,
		},
		{
			name:       "quoted empty bullet before outside paragraph",
			text:       "> -\nOutside paragraph\n2. continuation\n   ```\nliteral [01]\n```\nThen [1].",
			offset:     67,
			wantInside: false,
		},
		{
			name:       "unclosed nested quoted fence before outside paragraph",
			text:       "> > ~~~\n> > code\nOutside paragraph\n2. continuation\n   ```\nliteral [01]\n```\nThen [1].",
			offset:     80,
			wantInside: false,
		},
		{
			name:       "compact self-closing raw tag before fence",
			text:       "<script/>\n1. Raw content\n   ```\nliteral [01]\n```\n\nThen [1].",
			offset:     55,
			wantInside: true,
		},
		{
			name:       "unterminated script tag before fence",
			text:       "<script>\n1. Raw content\n   ```\nliteral [01]\n```\n\nThen [1].",
			offset:     54,
			wantInside: false,
		},
		{
			name:       "lazy quote continuation before ordered list",
			text:       "> Quote\nLazy continuation\n2) Item\n   ~~~\n   literal [01]\n    ~~~\nThen [1].",
			offset:     70,
			wantInside: false,
		},
		{
			name:       "terminated comment before ordered list",
			text:       "<!-- comment\n -->\n2. Item\n   ```\n   literal [01]\n    ```\nThen [1].",
			offset:     62,
			wantInside: false,
		},
		{
			name:       "four-space opener closed at four spaces",
			text:       "1. Step:\n    ```\n    code [01]\n    ```\nThen [1].",
			wantInside: false,
		},
		{
			// The item ends at the two-space line, so that line opens a top-level fence.
			name:       "list fence ends at a two-space delimiter that opens a fence",
			text:       "1. Step:\n    ```\n    code [01]\n  ```\nThen [1].",
			wantInside: true,
		},
		{
			name:       "blank CRLF line keeps wait",
			text:       "1. Step:\r\n    ```\r\n    a\r\n\r\n    b\r\n    ```\r\nThen [1].",
			wantInside: false,
		},
		{
			name:       "whitespace-only CRLF line keeps wait",
			text:       "1. Step:\r\n    ```\r\n    a\r\n \t \r\n    b\r\n    ```\r\nThen [1].",
			wantInside: false,
		},
		{
			name:       "tab counts four columns and keeps wait",
			text:       "1. Step:\n    ```\n\tcode\n    ```\nThen [1].",
			wantInside: false,
		},
		{
			name:       "space then tab advances to column four and keeps wait",
			text:       "1. Step:\n    ```\n \tcode\n    ```\nThen [1].",
			wantInside: false,
		},
		{
			name:       "two-space inline span ends the list fence",
			text:       "1. Step:\n    ```\n  `x[0]`\n    ```\nThen [1].",
			wantInside: false,
			wantSpans:  []string{"```", "`x[0]`"},
		},
		{
			name:       "one-space inline span ends the list fence",
			text:       "1. Step:\n    ```\n `x[0]`\nThen [1].",
			wantInside: false,
			wantSpans:  []string{"```", "`x[0]`"},
		},
		{
			// Intended change from prior behavior: a flush-left delimiter ends
			// the four-space wait without being consumed and opens a new fence,
			// matching CommonMark.
			name:       "flush-left delimiter after four-space opener opens new fence",
			text:       "1. Step:\n    ```\n    code\n```\nThen [1].",
			wantInside: true,
		},
		{
			// Intended change from prior behavior: a one-space delimiter ends
			// the four-space wait without being consumed and opens a new fence.
			name:       "one-space delimiter after four-space opener opens new fence",
			text:       "1. Step:\n    ```\n    code\n ```\nThen [1].",
			wantInside: true,
		},
		{
			name:       "flush-left tilde delimiter after four-space opener opens new fence",
			text:       "1. Step:\n    ~~~\n    code\n~~~\nThen [1].",
			wantInside: true,
		},
		{
			name:       "two-space tilde delimiter after a list fence opens a fence",
			text:       "1. Step:\n    ~~~\n    code\n  ~~~\nThen [1].",
			wantInside: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offset := strings.LastIndex(tc.text, "[1]")
			require.GreaterOrEqual(t, offset, 0)
			if tc.offset > 0 {
				require.Equal(t, tc.offset, offset)
			}
			ranges := citationCodeRanges(tc.text)
			require.Equal(t, tc.wantInside, inCitationCode(offset, ranges))
			if tc.wantSpans != nil {
				var got []string
				for _, r := range ranges {
					got = append(got, tc.text[r[0]:r[1]])
				}
				require.Equal(t, tc.wantSpans, got)
			}
		})
	}
}

func TestFinalizeCitationsPreserveCodeAfterDedentedFence(t *testing.T) {
	for _, tc := range dedentedFenceAnswers {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.offset, strings.LastIndex(tc.answer, "[1]"))
			for _, streaming := range []bool{false, true} {
				for _, preserve := range []bool{false, true} {
					got, citations := preservingFinalize(t, tc.answer, 1, streaming, preserve)
					require.Equal(t, tc.answer, got)
					require.Equal(t, []int{tc.offset}, citationOffsets(citations))
				}
			}
		})
	}
	t.Run("marker inside recovered top-level fence stays literal", func(t *testing.T) {
		answer := strings.Replace(dedentedFenceAnswers[0].answer, "\nrun\n", "\nrun [01]\n", 1)
		offset := strings.LastIndex(answer, "[1]")
		for _, streaming := range []bool{false, true} {
			got, citations := preservingFinalize(t, answer, 1, streaming, true)
			require.Equal(t, answer, got)
			require.Equal(t, []int{offset}, citationOffsets(citations))
		}
	})
}

func TestInCitationCode(t *testing.T) {
	ranges := [][2]int{{2, 5}, {8, 9}}
	for pos, want := range []bool{false, false, true, true, true, false, false, false, true, false} {
		require.Equal(t, want, inCitationCode(pos, ranges), pos)
	}
	require.False(t, inCitationCode(0, nil))
}

func BenchmarkCitationCodeRanges(b *testing.B) {
	run := func(b *testing.B, text string) {
		b.SetBytes(int64(len(text)))
		b.ReportAllocs()
		for b.Loop() {
			citationCodeRanges(text)
		}
	}
	for _, size := range []int{16 << 10, 64 << 10} {
		for name, text := range adversarialShapes(size) {
			b.Run(fmt.Sprintf("%s/%dKiB", name, size>>10), func(b *testing.B) { run(b, text) })
		}
	}
	// The parse hides the line scan on most shapes; these two isolate long and
	// ordinary lines.
	for _, shape := range benchmarkLineShapes()[:2] {
		b.Run(shape.name+"/64KiB", func(b *testing.B) { run(b, shape.text) })
	}
	// Above the size bound the answer is not scanned at all.
	b.Run("fallback nested quotes/1MiB", func(b *testing.B) { run(b, strings.Repeat(">", 1<<20)) })
	b.Run("fallback deep nesting/64KiB", func(b *testing.B) {
		run(b, strings.Repeat(strings.Repeat(">", 33)+" quoted text\n", (64<<10)/len(strings.Repeat(">", 33)+" quoted text\n")))
	})
}

// preservingFinalize runs the production finalization for a response mode.
func preservingFinalize(t *testing.T, answer string, excerpts int, streaming, preserve bool) (string, []Citation) {
	t.Helper()
	bodies := make([]string, excerpts)
	for i := range bodies {
		bodies[i] = "first station open"
	}
	qc := &QueryContext{Excerpts: citationEvidence(bodies...), FinalAnswer: answer, IncludeCitations: true, PreserveCode: preserve}
	if streaming {
		qc.Stream = &QueryStream{}
	}
	require.NoError(t, NewSynthesisStage(nil, &config.Config{}).finalizeCitations(t.Context(), qc))
	return qc.FinalAnswer, qc.Citations
}

func citationOffsets(citations []Citation) []int {
	var offsets []int
	for _, c := range citations {
		offsets = append(offsets, c.Offset)
	}
	return offsets
}

func TestVerifyCitationsPreservingCode(t *testing.T) {
	// An empty preserved or legacy answer means the answer is returned unchanged.
	for _, tc := range []struct {
		name, answer, preserved, legacy string
		offsets, legacyOffsets          []int
	}{
		{"zero index", "The first station is `stations[0]` [1].", "", "The first station is `stations` [1].", []int{35}, []int{32}},
		{"leading zero", "Use `a[01]` here [1].", "", "Use `a[1]` here [1].", []int{17}, []int{6, 16}},
		{"valid excerpt number in code", "Use `items[1]` for the second item [1].", "", "", []int{35}, []int{10, 35}},
		{"two spans", "Read `x[0]` and `y[2]`; see [1].", "", "Read `x` and `y`; see [1].", []int{28}, []int{22}},
		{"fenced block with a blank line", "```go\nx := a[0]\n\ny := b[1]\n```\nDone [1].", "", "```go\nx := a\n\ny := b[1]\n```\nDone [1].", []int{36}, []int{20, 33}},
		{"stray backtick", "Press the ` key [0].\n\nThen run `ls` [1].", "Press the ` key.\n\nThen run `ls` [1].", "Press the ` key.\n\nThen run `ls` [1].", []int{32}, []int{32}},
		{"invalid marker next to code", "`a[9]` b [9] [1]", "`a[9]` b [1]", "`a` b [1]", []int{9}, []int{6}},
		{"bracket spanning code", "Archive [see `x` 1] [1]", "", "", []int{20}, []int{20}},
		{"dense script around a span", "档案 `x[0]` 记录 [1]", "", "档案 `x` 记录 [1]", []int{13}, []int{10}},
		{"fence closed by a longer run", "~~~\na[0]\n~~~~\n[1]", "", "~~~\na\n~~~~\n[1]", []int{14}, []int{11}},
		{"unclosed fence hides the marker", "```\ncode\n``` [1]", "", "", nil, []int{13}},
		{"no code at all", "Archive [99] open [1, 1, 99] now.", "Archive open [1] now.", "Archive open [1] now.", []int{13}, []int{13}},
		{"list fence closed at three spaces", "1. Install:\n    ```bash\n    npm i x[0]\n   ```\nThen restart [1].", "", "1. Install:\n    ```bash\n    npm i x\n   ```\nThen restart [1].", []int{59}, []int{56}},
		{"list fence closed at three spaces without numbers in code", "1. Install:\n    ```bash\n    npm i x\n   ```\nThen restart [1].", "", "", []int{56}, []int{56}},
		{"list fence cleans outside markers", "1. Install:\n    ```bash\n    npm i x[0]\n   ```\nThen [99] restart [1].", "1. Install:\n    ```bash\n    npm i x[0]\n   ```\nThen restart [1].", "1. Install:\n    ```bash\n    npm i x\n   ```\nThen restart [1].", []int{59}, []int{56}},
		{"list fence closed at four spaces", "- Install:\n  ```bash\n  npm i x[0]\n    ```\nThen restart [1].", "", "- Install:\n  ```bash\n  npm i x\n    ```\nThen restart [1].", []int{55}, []int{52}},
		{"list fence closed at four spaces without numbers in code", "- Install:\n  ```bash\n  npm i x\n    ```\nThen restart [1].", "", "", []int{52}, []int{52}},
		{"self-closing raw tag is not an HTML block", "<script/>\n\n```python\nx = a[7]\n```\nThen [1].", "", "<script/>\n\n```python\nx = a\n```\nThen [1].", []int{39}, []int{36}},
		{"meta line below a paragraph", "Setup:\n<meta charset=\"utf-8\">\n```html\n<p>[7]</p>\n```\nThen [1].", "", "Setup:\n<meta charset=\"utf-8\">\n```html\n<p></p>\n```\nThen [1].", []int{58}, []int{55}},
		{"space after the slash of a closing tag", "</ div>\n```\nx = a[7]\n```\nThen [1].", "", "</ div>\n```\nx = a\n```\nThen [1].", []int{30}, []int{27}},
		{"indented code after a lowercase declaration", "<!doctype html>\n    x = a[7]\n\nThen [1].", "", "<!doctype html>\n    x = a\n\nThen [1].", []int{35}, []int{32}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orDefault := func(answer string) string {
				if answer == "" {
					return tc.answer
				}
				return answer
			}
			answer, citations := preservingFinalize(t, tc.answer, 1, false, false)
			require.Equal(t, orDefault(tc.legacy), answer)
			require.Equal(t, tc.legacyOffsets, citationOffsets(citations))

			answer, citations = preservingFinalize(t, tc.answer, 1, false, true)
			require.Equal(t, orDefault(tc.preserved), answer)
			require.Equal(t, tc.offsets, citationOffsets(citations))
			runes := []rune(answer)
			for _, c := range citations {
				require.Equal(t, '[', runes[c.Offset])
			}
		})
	}
}

func TestVerifyCitationsPreservingCodeWithoutOptionIsLegacy(t *testing.T) {
	for _, answer := range []string{"The first station is `stations[0]` [1].", "```\na[0]\n```\n[1] [2] [99]", "plain [1][2]"} {
		wantAnswer, want := VerifyCitations(answer, citationEvidence("first station open", "first station open"))
		gotAnswer, got := preservingFinalize(t, answer, 2, false, false)
		require.Equal(t, wantAnswer, gotAnswer)
		require.Len(t, got, len(want))
		for i := range want {
			require.Equal(t, want[i], got[i])
		}
	}
}

func TestVerifyCitationsPreservingCodeKeepsJoinedBytes(t *testing.T) {
	// Removing the invalid marker between two spans joins their backtick runs.
	// The code bytes stay intact; the joined text need not clean to itself.
	answer := "`a`[0]`b`"
	cleaned, literal := cleanCitationMarkersInto(answer, 1, nil, citationCodeRanges(answer))
	require.Equal(t, "`a``b`", cleaned)
	require.Equal(t, [][2]int{{0, 3}, {3, 6}}, literal)
	require.Equal(t, "`a`", cleaned[literal[0][0]:literal[0][1]])
	require.Equal(t, "`b`", cleaned[literal[1][0]:literal[1][1]])
}

func TestCleanCitationMarkersLiteralRangesAreCleanedCoordinates(t *testing.T) {
	answer := "Intro [9] and `a[0]`, then [8]\n```\nx[0]\n```\n[1]"
	cleaned, literal := cleanCitationMarkersInto(answer, 1, nil, citationCodeRanges(answer))
	require.Equal(t, "Intro and `a[0]`, then\n```\nx[0]\n```\n[1]", cleaned)
	var spans []string
	for _, r := range literal {
		spans = append(spans, cleaned[r[0]:r[1]])
	}
	require.Equal(t, []string{"`a[0]`", "```\nx[0]\n```"}, spans)
}

func TestStreamCitationsPreservingCode(t *testing.T) {
	answer := "Use `items[1]` and `a[01]`; 档案 [1].\n```\nb[1]\n```\nDone [1]."
	got, citations := preservingFinalize(t, answer, 1, true, true)
	require.Equal(t, answer, got)
	require.Len(t, citations, 2)
	for _, c := range citations {
		require.Equal(t, "[", string([]rune(answer)[c.Offset:c.Offset+1]))
	}
	require.Equal(t, utf8.RuneCountInString("Use `items[1]` and `a[01]`; 档案 "), citations[0].Offset)
	require.Equal(t, utf8.RuneCountInString(answer)-len("[1]."), citations[1].Offset)

	_, legacy := preservingFinalize(t, answer, 1, true, false)
	require.Len(t, legacy, 5)

	for _, tc := range []struct {
		name, answer  string
		offsets       []int
		legacyOffsets []int
	}{
		{
			name:          "four-to-three straddle",
			answer:        "1. Install:\n    ```bash\n    npm i x[0]\n   ```\nThen restart [1].",
			offsets:       []int{59},
			legacyOffsets: []int{59},
		},
		{
			name:          "two-to-four straddle",
			answer:        "- Install:\n  ```bash\n  npm i x[1]\n    ```\nThen restart [1].",
			offsets:       []int{55},
			legacyOffsets: []int{30, 55},
		},
		{
			name:          "two-to-four straddle without numbers in code",
			answer:        "- Install:\n  ```bash\n  npm i x\n    ```\nThen restart [1].",
			offsets:       []int{52},
			legacyOffsets: []int{52},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, citations := preservingFinalize(t, tc.answer, 1, true, true)
			require.Equal(t, tc.answer, got)
			require.Equal(t, tc.offsets, citationOffsets(citations))

			gotLegacy, legacyCitations := preservingFinalize(t, tc.answer, 1, true, false)
			require.Equal(t, tc.answer, gotLegacy)
			require.Equal(t, tc.legacyOffsets, citationOffsets(legacyCitations))
		})
	}
}
