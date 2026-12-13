package pipeline

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

func FuzzContainerDepthBound(f *testing.F) {
	for _, seed := range []string{
		"> > > a", "- - - a", "1. - > 2) a", "- a\n  - b\n    - c\n      d", "> - a\n>   - b\n>     - c",
		"-\t-\t-\ta", "* * *", "1.\n   2.\n      3. a", "  > - 1) x\r\n", "- ```\n  - >\n    ```", "10. a\n    11. b", "\t\t- a", ">\t>\t- a",
		"> a\r>>> b", "-\r  -\r    - a",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, answer string) {
		if len(answer) > fuzzMaxAnswerBytes {
			t.Skip()
		}
		bound := containerDepthBound(answer)
		doc := blockParser().Parse(text.NewReader([]byte(lineFeedForm(answer))))
		deepest, depth := 0, 0
		_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
			switch node.Kind() {
			case ast.KindBlockquote, ast.KindListItem:
				if entering {
					depth++
					deepest = max(deepest, depth)
				} else {
					depth--
				}
			}
			return ast.WalkContinue, nil
		})
		require.LessOrEqual(t, deepest, bound, "block quotes and list items open at once in %q", answer)
	})
}

func FuzzCodeBlocksMatchRenderedHTML(f *testing.F) {
	for _, tc := range containerAnswers {
		f.Add(tc.answer)
	}
	for _, seed := range []string{
		"```\na\n```", "    indented\n", "> ```\n> x\n> ```", "- a\n\n      code\n", "<div>\n    x\n</div>\n", "[a]: /u\n    b\n",
		"\tfoo\tbaz", "```a`b\nx", "1.\n    ~~~\n    x\n      ~~~\n", "Setext\n===\n    code", "* * *\n    x", "\xff\n    \x00",
		"<script/>\n\n```\nx\n```", "<meta x>\n```\nx\n```", "</ div>\n```\nx\n```", "> <!doctype x>\n    y",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, answer string) {
		if codeStructureLimited(answer) {
			t.Skip()
		}
		ranges := markdownCodeBlocks(answer)
		requireWellFormedCodeRanges(t, answer, ranges)
		require.Len(t, ranges, renderedCodeBlockCount([]byte(lineFeedForm(answer))), "rendered code blocks in %q", answer)
		requireRangesCoverReference(t, answer, ranges)
		requireLineEndingEquivalence(t, answer)
	})
}

func FuzzLineScannerMatchesReference(f *testing.F) {
	for _, seed := range []string{
		"", "a", "\n", "\r", "\r\n", "a\r\nb\rc\nd", "\r\r\n", "\n\r", "a\x00\r\xff\n\xc3",
		"```\r\nx\r```\n", "> a\r>>> b",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > fuzzMaxAnswerBytes {
			t.Skip()
		}
		requireLinesMatchReference(t, s)
	})
}
