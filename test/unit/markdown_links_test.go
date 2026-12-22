package unit

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	stdhtml "html"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/require"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	markdownhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"go.yaml.in/yaml/v4"
	"golang.org/x/net/html"
)

type markdownLink struct {
	target string
	line   int
}

type markdownDocument struct {
	links   []markdownLink
	anchors map[string]bool
}

var markdownLinkScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

type markdownTree struct {
	paths   map[string]fs.FileMode
	sources []string
}

// openTrackedMarkdown skips the test without a full checkout, lists the
// tracked Markdown files and opens the checkout root. what names the check in
// skip messages.
func openTrackedMarkdown(t *testing.T, what string) (markdownTree, *os.Root) {
	t.Helper()
	if testing.Short() {
		t.Skipf("%s require a full checkout; the Docker test context contains only selected docs", what)
	}

	const checkout = "../.."
	required := os.Getenv("GITHUB_ACTIONS") == "true" || os.Getenv("QUARRY_REQUIRE_MARKDOWN_LINKS") == "1"
	err := checkMarkdownCheckoutGit(checkout)
	if !required && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, exec.ErrNotFound)) {
		t.Skipf("%s require Git and checkout metadata: %v", what, err)
	}
	require.NoError(t, err, "find Git and checkout metadata")

	cmd := exec.CommandContext(t.Context(), "git", "--git-dir=.git", "ls-files", "--cached", "--stage", "-z")
	cmd.Dir = checkout
	tracked, err := cmd.Output()
	require.NoError(t, err, "list tracked repository paths")
	tree, err := parseMarkdownTree(string(tracked))
	require.NoError(t, err)
	require.NotEmpty(t, tree.sources, "tracked Markdown files")
	root, err := os.OpenRoot(checkout)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	return tree, root
}

func TestRelativeMarkdownLinks(t *testing.T) {
	tree, root := openTrackedMarkdown(t, "Markdown links")

	documents := map[string]markdownDocument{}
	load := func(name string) (markdownDocument, error) {
		if doc, ok := documents[name]; ok {
			return doc, nil
		}
		data, err := root.ReadFile(filepath.FromSlash(name))
		if err != nil {
			return markdownDocument{}, err
		}
		doc := parseMarkdownDocument(data)
		documents[name] = doc
		return doc, nil
	}

	for _, source := range tree.sources {
		if _, err := tree.checkPath(root, source); err != nil {
			t.Errorf("%s: read Markdown: %v", source, err)
			continue
		}
		doc, err := load(source)
		if err != nil {
			t.Errorf("%s: read Markdown: %v", source, err)
			continue
		}
		for _, link := range doc.links {
			if err := tree.checkLink(root, source, link.target, load); err != nil {
				t.Errorf("%s:%d: link %q: %v", source, link.line, link.target, err)
			}
		}
	}

	const openAPISource = "docs/openapi.yaml"
	if _, err := tree.checkPath(root, openAPISource); err != nil {
		t.Errorf("%s: read OpenAPI: %v", openAPISource, err)
	} else if data, err := root.ReadFile(filepath.FromSlash(openAPISource)); err != nil {
		t.Errorf("%s: read OpenAPI: %v", openAPISource, err)
	} else if links, err := parseOpenAPIMarkdownLinks(data); err != nil {
		t.Errorf("%s: parse OpenAPI YAML: %v", openAPISource, err)
	} else {
		require.NotEmpty(t, links, "OpenAPI Markdown links")
		for _, link := range links {
			if err := tree.checkLink(root, openAPISource, link.target, load); err != nil {
				t.Errorf("%s:%d: link %q: %v", openAPISource, link.line, link.target, err)
			}
		}
	}
}

func checkMarkdownCheckoutGit(checkout string) error {
	if _, err := os.Lstat(filepath.Join(checkout, ".git")); err != nil {
		return err
	}
	_, err := exec.LookPath("git")
	return err
}

func parseMarkdownTree(index string) (markdownTree, error) {
	tree := markdownTree{paths: map[string]fs.FileMode{".": fs.ModeDir}}
	if index == "" {
		return tree, nil
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(index, "\x00"), "\x00") {
		metadata, name, ok := strings.Cut(entry, "\t")
		if !ok || !strings.HasSuffix(metadata, " 0") {
			return markdownTree{}, fmt.Errorf("invalid or unresolved index entry %q", entry)
		}
		mode, _, _ := strings.Cut(metadata, " ")
		var kind fs.FileMode
		switch mode {
		case "100644", "100755":
		case "120000":
			kind = fs.ModeSymlink
		case "160000":
			kind = fs.ModeDir
		default:
			return markdownTree{}, fmt.Errorf("unknown index mode %q for %q", mode, name)
		}
		tree.paths[name] = kind
		for parent := path.Dir(name); tree.paths[parent] != fs.ModeDir; parent = path.Dir(parent) {
			tree.paths[parent] = fs.ModeDir
		}
		if kind.IsRegular() && strings.EqualFold(path.Ext(name), ".md") && !strings.HasPrefix(name, "docs/internal/") {
			tree.sources = append(tree.sources, name)
		}
	}
	return tree, nil
}

func (tree markdownTree) checkPath(root *os.Root, name string) (fs.FileMode, error) {
	kind, tracked := tree.paths[name]
	if !tracked {
		return 0, fmt.Errorf("target %q is absent from the Git index", name)
	}
	// Check each component without following symlinks before opening a Markdown file.
	component := "."
	for part := range strings.SplitSeq(name, "/") {
		component = path.Join(component, part)
		info, err := root.Lstat(filepath.FromSlash(component))
		if err != nil {
			return 0, fmt.Errorf("target %q: %w", name, err)
		}
		want := tree.paths[component]
		if info.Mode().Type() != want && (want != fs.ModeSymlink || !info.Mode().IsRegular()) {
			return 0, fmt.Errorf("target %q: checkout type for %q differs from the Git index", name, component)
		}
	}
	return kind, nil
}

func (tree markdownTree) checkLink(root *os.Root, source, target string, load func(string) (markdownDocument, error)) error {
	if markdownLinkScheme.MatchString(target) || strings.HasPrefix(target, "//") {
		return nil
	}
	parsed, err := url.Parse(target)
	if err != nil {
		return fmt.Errorf("invalid link destination: %w", err)
	}
	name := source
	if strings.HasPrefix(parsed.Path, "/") {
		name = path.Clean(strings.TrimLeft(parsed.Path, "/"))
	} else if parsed.Path != "" {
		name = path.Join(path.Dir(source), parsed.Path)
	}
	kind, err := tree.checkPath(root, name)
	if err != nil {
		return err
	}
	if parsed.Fragment == "" || !strings.EqualFold(path.Ext(name), ".md") || kind.IsDir() {
		return nil
	}
	if !kind.IsRegular() {
		return fmt.Errorf("target %q has no Markdown content in the Git index", name)
	}
	doc, err := load(name)
	if err != nil {
		return fmt.Errorf("read target %q: %w", name, err)
	}
	if !doc.anchors[parsed.Fragment] {
		return fmt.Errorf("anchor %q missing in %q", parsed.Fragment, name)
	}
	return nil
}

func parseMarkdownDocument(source []byte) markdownDocument {
	doc := markdownDocument{anchors: map[string]bool{}}
	nextSuffix := map[string]int{}
	lineStarts := []int{0}
	for offset, b := range source {
		if b == '\n' {
			lineStarts = append(lineStarts, offset+1)
		}
	}
	root := goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser().Parse(text.NewReader(source))
	// The walker has no stopping condition and never returns an error.
	_ = ast.Walk(root, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := node.(type) {
		case *ast.Link:
			target := unescapeMarkdown(node.Destination)
			// Counting line starts up through the link offset gives its 1-based line.
			line := sort.SearchInts(lineStarts, node.Pos()+1)
			doc.links = append(doc.links, markdownLink{target: target, line: line})
		case *ast.Heading:
			base := markdownHeadingSlug(node, source)
			id := base
			if suffix, used := nextSuffix[base]; used {
				for ; ; suffix++ {
					id = fmt.Sprintf("%s-%d", base, suffix)
					if _, reserved := nextSuffix[id]; !reserved {
						break
					}
				}
				nextSuffix[base] = suffix + 1
			}
			nextSuffix[id] = 1
			doc.anchors[id] = true
		case *ast.RawHTML:
			doc.addHTML(source, lineStarts, node.Segments.Sliced(0, node.Segments.Len()))
		case *ast.HTMLBlock:
			lines := node.Lines()
			// Goldmark keeps the closing line of some HTML blocks outside Lines.
			segments := slices.Clone(lines.Sliced(0, lines.Len()))
			if node.HasClosure() {
				segments = append(segments, node.ClosureLine)
			}
			doc.addHTML(source, lineStarts, segments)
		}
		return ast.WalkContinue, nil
	})
	return doc
}

func unescapeMarkdown(value []byte) string {
	if !bytes.ContainsAny(value, "&\\\x00") {
		return string(value)
	}
	// Goldmark interprets the original Markdown once and escapes its output for HTML.
	// Unescape that serialization to recover the plain text or destination.
	var escaped strings.Builder
	writer := bufio.NewWriterSize(&escaped, 128)
	markdownhtml.DefaultWriter.Write(writer, value)
	_ = writer.Flush()
	return stdhtml.UnescapeString(escaped.String())
}

func markdownHeadingSlug(heading *ast.Heading, source []byte) string {
	var title strings.Builder
	_ = ast.Walk(heading, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := node.(type) {
		case *ast.Text:
			value := node.Value(source)
			if _, code := node.Parent().(*ast.CodeSpan); code && bytes.HasSuffix(value, []byte{'\n'}) {
				title.Write(bytes.TrimSuffix(bytes.TrimSuffix(value, []byte{'\n'}), []byte{'\r'}))
				title.WriteByte(' ')
			} else if code || node.IsRaw() {
				title.Write(value)
			} else {
				title.WriteString(unescapeMarkdown(value))
			}
			if node.SoftLineBreak() || node.HardLineBreak() {
				title.WriteByte(' ')
			}
		case *ast.String:
			title.Write(node.Value)
		case *ast.AutoLink:
			title.Write(node.Label(source))
		}
		return ast.WalkContinue, nil
	})
	return strings.Map(func(r rune) rune {
		switch {
		case r == ' ':
			return '-'
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r):
			return unicode.ToLower(r)
		default:
			return -1
		}
	}, title.String())
}

// addHTML records the anchor names and href destinations of the a elements in
// one raw HTML node. A destination keeps the line where its tag starts.
func (doc *markdownDocument) addHTML(source []byte, lineStarts []int, segments []text.Segment) {
	var raw []byte
	ends := make([]int, len(segments))
	for i, segment := range segments {
		raw = append(raw, segment.Value(source)...)
		ends[i] = len(raw)
	}
	tokens := html.NewTokenizer(bytes.NewReader(raw))
	offset := 0
	for kind := tokens.Next(); kind != html.ErrorToken; kind = tokens.Next() {
		start := offset
		offset += len(tokens.Raw())
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
			continue
		}
		tag := tokens.Token()
		if tag.Data != "a" {
			continue
		}
		for _, attr := range tag.Attr {
			switch attr.Key {
			case "id", "name":
				doc.anchors[attr.Val] = true
			case "href":
				doc.links = append(doc.links, markdownLink{
					target: htmlLinkDestination(attr.Val),
					line:   markdownSegmentLine(segments, ends, lineStarts, start),
				})
			}
		}
	}
}

// markdownSegmentLine maps an offset in the joined segment values to its 1-based
// source line. Segment values begin with padding for expanded tabs.
func markdownSegmentLine(segments []text.Segment, ends, lineStarts []int, offset int) int {
	i := sort.SearchInts(ends, offset+1)
	local := offset
	if i > 0 {
		local -= ends[i-1]
	}
	position := segments[i].Start + max(0, local-segments[i].Padding)
	return sort.SearchInts(lineStarts, position+1)
}

// htmlLinkDestination reads an href value as a browser does: leading and trailing
// control characters and spaces are dropped and tabs and line breaks removed.
func htmlLinkDestination(href string) string {
	href = strings.TrimFunc(href, func(r rune) bool { return r <= ' ' })
	return strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(href)
}

func parseOpenAPIMarkdownLinks(source []byte) ([]markdownLink, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(source, &root); err != nil {
		return nil, err
	}
	var links []markdownLink
	collectOpenAPIMarkdownLinks(&root, false, &links)
	return links, nil
}

func collectOpenAPIMarkdownLinks(node *yaml.Node, inExternalDocs bool, links *[]markdownLink) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			collectOpenAPIMarkdownLinks(child, false, links)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			val := node.Content[i+1]
			if key.Kind == yaml.ScalarNode && val.Kind == yaml.ScalarNode {
				switch {
				case key.Value == "description":
					doc := parseMarkdownDocument([]byte(val.Value))
					baseLine := val.Line
					if val.Style == yaml.LiteralStyle || val.Style == yaml.FoldedStyle {
						baseLine++
					}
					for _, link := range doc.links {
						*links = append(*links, markdownLink{
							target: link.target,
							line:   baseLine + link.line - 1,
						})
					}
				case inExternalDocs && key.Value == "url" && strings.TrimSpace(val.Value) != "":
					*links = append(*links, markdownLink{
						target: strings.TrimSpace(val.Value),
						line:   val.Line,
					})
				}
			}
			collectOpenAPIMarkdownLinks(val, key.Kind == yaml.ScalarNode && key.Value == "externalDocs", links)
		}
	}
}

func TestParseMarkdownDocument(t *testing.T) {
	source := strings.Join([]string{
		"# Mixed `Case`, under_score & hy-phen!",
		"# Mixed Case under_score  hy-phen-1",
		"# Mixed `Case`, under_score & hy-phen!",
		"Café Guide",
		"----------",
		"",
		`<a id="CaseSensitive"></a>`,
		"",
		`Inline <a name='old-name'></a> [label with [brackets]](<spaced name.md#café-guide> "Title").`,
		"",
		"````text",
		"### Ignored",
		"```",
		`<a id="ignored"></a> [ignored](missing.md)`,
		"````",
		"",
		"`[also ignored](missing.md)` [reference][ref] [same](#CaseSensitive)",
		"",
		"[ref]: missing.md",
	}, "\n")
	doc := parseMarkdownDocument([]byte(source))
	require.Len(t, doc.anchors, 6)
	for _, anchor := range []string{
		"mixed-case-under_score--hy-phen", "mixed-case-under_score--hy-phen-1",
		"mixed-case-under_score--hy-phen-2", "café-guide", "CaseSensitive", "old-name",
	} {
		require.True(t, doc.anchors[anchor], "missing anchor %q", anchor)
	}
	require.Equal(t, []markdownLink{
		{target: "spaced name.md#café-guide", line: 9},
		{target: "missing.md", line: 17},
		{target: "#CaseSensitive", line: 17},
	}, doc.links)
}

// markdownRenderedLinkCases lists documents with at most one link. A line of 0
// means no link; fail marks a link whose anchor must be reported missing.
var markdownRenderedLinkCases = []struct {
	name string
	body string
	line int
	fail bool
}{
	{"full reference after use", "[broken][ref]\n\n[ref]: docs/api.md#missing-anchor", 1, true},
	{"collapsed reference before use", "[ref]: docs/api.md#missing-anchor\n\n[ref][]", 3, true},
	{"shortcut reference after use", "[ref]\n\n[ref]: docs/api.md#missing-anchor", 1, true},
	{"valid reference before use", "[ref]: docs/api.md#authentication\n\n[link][ref]", 3, false},
	{"table reference", "| Link |\n| --- |\n| [ref][] |\n\n[ref]: docs/api.md#missing-anchor", 3, true},
	{"table inline link", "| Link |\n| --- |\n| [api](docs/api.md#missing-anchor) |", 3, true},
	{"literal table cell", "| Link |\n| --- |\n| [literal](docs/missing|file.md) |", 0, false},
	{"fenced code", "```md\n[script](missing.md)\n```", 0, false},
	{"leading space entity", "# &#x20;a\n\n[link](#-a)", 3, false},
	{"trimmed leading space", "# &#x20;a\n\n[link](#a)", 3, true},
	{"trailing space entity", "# a&#32;\n\n[link](#a-)", 3, false},
	{"trimmed trailing space", "# a&#32;\n\n[link](#a)", 3, true},
	{"rendered code padding", "# `  a  `\n\n[link](#-a-)", 3, false},
	{"multiline Setext code", "First `Two\nThree`\n------------------\n\n[link](#first-two-three)", 5, false},
	{"multiline CRLF code", "First `Two\r\nThree`\r\n------------------\r\n\r\n[link](#first-two-three)", 5, false},
	{"named heading entity", "# A&amp;copy;\n\n[link](#acopy)", 3, false},
	{"escaped heading entity", "# A\\&copy;\n\n[link](#acopy)", 3, false},
	{"numeric heading entity", "# A&#38;copy;\n\n[link](#acopy)", 3, false},
	{"decoded heading twice", "# A&#38;copy;\n\n[link](#a)", 3, true},
	{"escaped ampersand", "<a name=\"literal&amp;copy;\"></a>\n\n[link](#literal\\&copy;)", 3, false},
	{"numeric ampersand", "<a name=\"literal&amp;copy;\"></a>\n\n[link](#literal&#38;copy;)", 3, false},
	{"named ampersand", "<a name=\"literal&amp;copy;\"></a>\n\n[link](#literal&amp;copy;)", 3, false},
	{"decoded fragment twice", "<a name=\"literal&amp;copy;\"></a>\n\n[link](#literal&copy;)", 3, true},
	{"percent escape after entity", "<a id=\"literal&amp;copy;\"></a>\n\n[link](#literal&#37;26copy;)", 3, false},
	{"percent escape stays literal", "<a id=\"literal%26copy;\"></a>\n\n[link](#literal%2526copy;)", 3, false},
	{"html inline broken fragment", `<a href="docs/api.md#missing-anchor">link</a>`, 1, true},
	{"html inline valid fragment", `See <a href="docs/api.md#authentication">auth</a>.`, 1, false},
	{"html block broken fragment", "<a href=\"docs/api.md#missing-anchor\">\nlink\n</a>", 1, true},
	{"html tag split across lines", "Text\n<a\nhref=\"docs/api.md#missing-anchor\">x</a>", 2, true},
	{"html CRLF tag split", "Text <a\r\nhref=\"docs/api.md#missing-anchor\">x</a>", 1, true},
	{"html in block quote", "> <div>\n> <a href=\"docs/api.md#missing-anchor\">x</a>\n> </div>", 2, true},
	{"html in list with tab", "- item\n\n\t<div>\n\t<a href=\"docs/api.md#missing-anchor\">\n", 4, true},
	{"html comment closing line", "<!--\nnote\n--> <a href=\"docs/api.md#missing-anchor\">x</a>", 3, true},
	{"html pre closing line", "<pre>\ntext\n</pre> <a href=\"docs/api.md#missing-anchor\">x</a>", 3, true},
	{"html closing line anchor", "<!--\nnote\n--> <a id=\"closure-anchor\"></a>\n\n[link](#closure-anchor)", 5, false},
	{"html table cell", "| Link |\n| --- |\n| <a href=\"docs/api.md#missing-anchor\">x</a> |", 3, true},
	{"html in heading", `# Title <a href="docs/api.md#missing-anchor">x</a>`, 1, true},
	{"html numeric reference", `<a href="docs/api.md&#35;authentication">x</a>`, 1, false},
	{"html named ampersand", "<a name=\"literal&amp;copy;\"></a>\n\n<a href=\"#literal&amp;copy;\">x</a>", 3, false},
	{"html decoded twice", "<a name=\"literal&amp;copy;\"></a>\n\n<a href=\"#literal&copy;\">x</a>", 3, true},
	{"html surrounding whitespace", "<a href=\" docs/api.md#authen\ntication \">x</a>", 1, false},
	{"html uppercase duplicate", `<A HREF="docs/api.md#missing-anchor" href="docs/api.md#authentication">x</A>`, 1, true},
	{"html external scheme", `<a href="mailto:security">x</a>`, 1, false},
	{"html empty href", `<a href>x</a>`, 1, false},
	{"html comment", `<!-- <a href="missing.md"> -->`, 0, false},
	{"html escaped tag", `\<a href="missing.md">x`, 0, false},
	{"html entity tag", `&lt;a href="missing.md"&gt;`, 0, false},
	{"html code span", "`<a href=\"missing.md\">`", 0, false},
	{"html fenced code", "```html\n<a href=\"missing.md\">\n```", 0, false},
	{"html indented code", "Text\n\n    <a href=\"missing.md\">", 0, false},
	{"html script block", "<script>\n<a href=\"missing.md\">\n</script>", 0, false},
	{"html end tag and other element", `</a href="missing.md"> <abbr href="missing.md">x</abbr>`, 0, false},
	{"html anchor without href", `<a name="only-name"></a>`, 0, false},
}

func TestMarkdownRenderedLinks(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	require.NoError(t, root.WriteFile("SECURITY.md", nil, 0o600))
	require.NoError(t, root.Mkdir("docs", 0o700))
	require.NoError(t, root.WriteFile("docs/api.md", nil, 0o600))
	tree, err := parseMarkdownTree("100644 abc 0\tSECURITY.md\x00100644 abc 0\tdocs/api.md\x00")
	require.NoError(t, err)
	api := parseMarkdownDocument([]byte("# Authentication\n"))

	for _, tc := range markdownRenderedLinkCases {
		t.Run(tc.name, func(t *testing.T) {
			doc := parseMarkdownDocument([]byte(tc.body + "\n"))
			if tc.line == 0 {
				require.Empty(t, doc.links)
				return
			}
			require.Len(t, doc.links, 1)
			require.Equal(t, tc.line, doc.links[0].line)
			load := func(name string) (markdownDocument, error) {
				if name == "docs/api.md" {
					return api, nil
				}
				return doc, nil
			}
			err := tree.checkLink(root, "SECURITY.md", doc.links[0].target, load)
			if tc.fail {
				require.ErrorContains(t, err, "anchor")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestMarkdownHTMLLinkOrderAndErrors(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	require.NoError(t, root.WriteFile("SECURITY.md", nil, 0o600))
	tree, err := parseMarkdownTree("100644 abc 0\tSECURITY.md\x00")
	require.NoError(t, err)

	t.Run("document order across syntaxes", func(t *testing.T) {
		doc := parseMarkdownDocument([]byte("[one](a.md) <a href=\"b.md\">b</a> [three](c.md)\n\n<div>\n<a href=\"d.md\">\n<a href=\"e.md\">\n</div>\n"))
		require.Equal(t, []markdownLink{
			{target: "a.md", line: 1}, {target: "b.md", line: 1}, {target: "c.md", line: 1},
			{target: "d.md", line: 4}, {target: "e.md", line: 5},
		}, doc.links)
	})

	for _, tc := range []struct {
		name   string
		body   string
		reason string
	}{
		{"invalid destination", `<a href="%zz">x</a>`, "invalid link destination"},
		{"escaping path", `<a href="../outside.md">x</a>`, "absent from the Git index"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := parseMarkdownDocument([]byte(tc.body + "\n"))
			require.Len(t, doc.links, 1)
			load := func(string) (markdownDocument, error) { return doc, nil }
			err := tree.checkLink(root, "SECURITY.md", doc.links[0].target, load)
			require.ErrorContains(t, err, tc.reason)
		})
	}
}

func TestMarkdownLinkRepositoryPaths(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	require.NoError(t, root.MkdirAll("docs/internal", 0o700))
	require.NoError(t, root.Mkdir("review-local-only", 0o700))
	require.NoError(t, root.Mkdir("removed", 0o700))
	for _, file := range []string{"docs/api.md", "review-local-only.md", "docs/internal/review-only.md"} {
		require.NoError(t, root.WriteFile(filepath.FromSlash(file), []byte("# Local only\n"), 0o600))
	}
	require.NoError(t, root.WriteFile("LICENSE", nil, 0o600))
	tree, err := parseMarkdownTree("100644 abc 0\tdocs/api.md\x00100644 abc 0\tLICENSE\x00" +
		"100644 abc 0\tremoved/file.md\x00120000 abc 0\tdocs/linked.md\x00")
	require.NoError(t, err)
	require.Equal(t, []string{"docs/api.md", "removed/file.md"}, tree.sources)
	load := func(name string) (markdownDocument, error) {
		require.Equal(t, "docs/api.md", name)
		data, err := root.ReadFile(filepath.FromSlash(name))
		return parseMarkdownDocument(data), err
	}
	for _, target := range []string{"#local-only", "/docs/api.md#local-only", "../LICENSE", "/docs/", "..", "/"} {
		require.NoError(t, tree.checkLink(root, "docs/api.md", target, load), "%s", target)
	}
	for _, target := range []string{
		"API.md#local-only", "../review-local-only.md#local-only", "../review-local-only/",
		"internal/review-only.md#local-only", "internal/", "../../LICENSE", "/../LICENSE", "%2e%2e/../LICENSE",
	} {
		require.ErrorContains(t, tree.checkLink(root, "docs/api.md", target, load), "absent from the Git index", "%s", target)
	}
	require.ErrorIs(t, tree.checkLink(root, "docs/api.md", "/removed/file.md", load), fs.ErrNotExist)

	t.Run("symlink checked out as regular file", func(t *testing.T) {
		require.NoError(t, root.WriteFile("docs/linked.md", []byte("api.md"), 0o600))
		t.Cleanup(func() { require.NoError(t, root.Remove("docs/linked.md")) })
		require.NoError(t, tree.checkLink(root, "docs/api.md", "linked.md", load))
		require.ErrorContains(t, tree.checkLink(root, "docs/api.md", "linked.md#local-only", load), "has no Markdown content")
	})
	t.Run("symlink checked out as symlink", func(t *testing.T) {
		if err := root.Symlink("api.md", "docs/linked.md"); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("cannot create a symlink: %v", err)
			}
			require.NoError(t, err)
		}
		require.NoError(t, tree.checkLink(root, "docs/api.md", "linked.md", load))
		require.ErrorContains(t, tree.checkLink(root, "docs/api.md", "linked.md#local-only", load), "has no Markdown content")
		require.NoError(t, root.Remove("removed"))
		require.NoError(t, root.Symlink("docs", "removed"))
		require.ErrorContains(t, tree.checkLink(root, "docs/api.md", "/removed/file.md", load), "differs from the Git index")
	})
}

func TestMarkdownCheckoutGit(t *testing.T) {
	checkout := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	require.ErrorIs(t, checkMarkdownCheckoutGit(checkout), fs.ErrNotExist)
	require.NoError(t, os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: ../other\n"), 0o600))
	require.ErrorIs(t, checkMarkdownCheckoutGit(checkout), exec.ErrNotFound)
}

func TestMarkdownDocumentRepeatedHeadingsAndDenseLinks(t *testing.T) {
	const repeats = 8000
	var source strings.Builder
	source.WriteString("# Repeat-1\n# Repeat\n# Repeat\n# Repeat-3\n# Repeat\n# Repeat-2\n")
	for range repeats {
		source.WriteString("# Repeat\n")
	}
	source.WriteByte('\n')
	for range repeats {
		source.WriteString("Café [first](#repeat) <a href=\"#repeat-2\">second</a> [third](#repeat-1)\n\n")
	}
	doc := parseMarkdownDocument([]byte(source.String()))
	require.Len(t, doc.anchors, repeats+6)
	require.True(t, doc.anchors["repeat-2-1"])
	for suffix := 1; suffix <= repeats+4; suffix++ {
		require.True(t, doc.anchors[fmt.Sprintf("repeat-%d", suffix)], "suffix %d", suffix)
	}
	require.Len(t, doc.links, 3*repeats)
	for row := range repeats {
		line := repeats + 8 + 2*row
		require.Equal(t, markdownLink{target: "#repeat", line: line}, doc.links[3*row])
		require.Equal(t, markdownLink{target: "#repeat-2", line: line}, doc.links[3*row+1])
		require.Equal(t, markdownLink{target: "#repeat-1", line: line}, doc.links[3*row+2])
	}
}

func TestParseOpenAPIMarkdownLinks(t *testing.T) {
	spec := strings.Join([]string{
		"openapi: 3.1.0",
		"info:",
		"  title: Test",
		"  description: 'See [API](api.md) and [auth](api.md#authentication).'",
		"externalDocs:",
		"  description: 'Read [guide](development.md#evidence-evaluation).'",
		"  url: api.md",
		"paths:",
		"  /health:",
		"    parameters:",
		"      - $ref: '#/components/parameters/RequestID'",
		"    get:",
		"      description: >-",
		"        First line and [broken](api.md#missing-anchor).",
	}, "\n") + "\n"

	links, err := parseOpenAPIMarkdownLinks([]byte(spec))
	require.NoError(t, err)
	require.Equal(t, []markdownLink{
		{target: "api.md", line: 4},
		{target: "api.md#authentication", line: 4},
		{target: "development.md#evidence-evaluation", line: 6},
		{target: "api.md", line: 7},
		{target: "api.md#missing-anchor", line: 14},
	}, links)

	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	require.NoError(t, root.Mkdir("docs", 0o700))
	require.NoError(t, root.WriteFile("docs/api.md", []byte("# Authentication\n"), 0o600))
	require.NoError(t, root.WriteFile("docs/development.md", []byte("# Evidence evaluation\n"), 0o600))
	require.NoError(t, root.WriteFile("docs/openapi.yaml", []byte(spec), 0o600))

	tree, err := parseMarkdownTree("100644 abc 0\tdocs/api.md\x00100644 abc 0\tdocs/development.md\x00100644 abc 0\tdocs/openapi.yaml\x00")
	require.NoError(t, err)
	load := func(name string) (markdownDocument, error) {
		data, readErr := root.ReadFile(filepath.FromSlash(name))
		return parseMarkdownDocument(data), readErr
	}

	for _, link := range links[:4] {
		require.NoError(t, tree.checkLink(root, "docs/openapi.yaml", link.target, load), "link %q", link.target)
	}
	err = tree.checkLink(root, "docs/openapi.yaml", links[4].target, load)
	require.ErrorContains(t, err, `anchor "missing-anchor" missing in "docs/api.md"`)
}

func FuzzParseMarkdownDocument(f *testing.F) {
	for _, tc := range markdownRenderedLinkCases {
		f.Add([]byte(tc.body + "\n"))
	}
	for _, seed := range []string{
		"[one](a.md) <a href=\"b.md\">b</a> [three](c.md)\n\n<div>\n<a href=\"d.md\">\n<a href=\"e.md\">\n</div>\n",
		"<a\n", "<!--", "\t<a href=x>", "",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, source []byte) {
		doc := parseMarkdownDocument(source)
		lines := bytes.Count(source, []byte{'\n'}) + 1
		for _, link := range doc.links {
			require.GreaterOrEqual(t, link.line, 1, "link %q", link.target)
			require.LessOrEqual(t, link.line, lines, "link %q", link.target)
		}
		require.Equal(t, doc, parseMarkdownDocument(source))
	})
}
