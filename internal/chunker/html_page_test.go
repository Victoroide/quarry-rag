package chunker

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPageKeepsItsDeclarationsOutOfTheText(t *testing.T) {
	const xhtml = `<!DOCTYPE html PUBLIC "-//W3C//DTD XHTML 1.0 Strict//EN" "xhtml1-strict.dtd">`
	for name, start := range map[string]string{
		"doctype":                     "<!DOCTYPE html>",
		"lower case":                  "<!doctype html>\n",
		"legacy string":               `<!DOCTYPE html SYSTEM "about:legacy-compat">`,
		"over two lines":              "<!DOCTYPE\nhtml PUBLIC \"-//W3C//DTD HTML 4.01//EN\"\n \"strict.dtd\">\n",
		"XML declaration":             "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" + xhtml + "\n",
		"XML declaration before html": `<?xml version="1.0"?><html>`,
		"style sheet":                 `<?xml version="1.0"?><?xml-stylesheet href="a.css" type="text/css"?>` + xhtml,
		"entities":                    `<!DOCTYPE html PUBLIC "a" "b" [ <!ENTITY nbsp "&#160;"> <!ENTITY hr "-"> ]>`,
		"byte order mark":             "\uFEFF<!DOCTYPE html>",
		"comments":                    "<!-- saved --><!DOCTYPE html><!-- by hand -->",
		"second doctype":              "<!DOCTYPE html><html><body><!DOCTYPE html>",
		"namespace of Word":           `<html><?xml:namespace prefix = o ns = "urn:schemas-microsoft-com:office:office" />`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, "Hours\n\nOpen at 10.", chunkText(t, start+"<h1>Hours</h1><p>Open at 10.</p>"))
		})
	}
	assert.Empty(t, chunkText(t, "<!DOCTYPE html><html><body><div id=app></div></body></html>"), "a page without text")
}

// TestTextAboutDeclarationsKeepsThem covers what a reader of the page or of the text sees.
func TestTextAboutDeclarationsKeepsThem(t *testing.T) {
	for _, text := range []string{
		"<!DOCTYPE html> is the first line of a page.",
		"Start a page with <!DOCTYPE html> and a <b>title</b>.",
		"Write `<![if IE]>` and `<!DOCTYPE html>` in <b>code</b>.",
		"<?xml version=\"1.0\"?>\n<note><to>Ann</to></note>",
		"Plain text with <![if IE]> and without an element.",
	} {
		want := strings.NewReplacer("<b>", "", "</b>", "", "<note>", "", "</note>", "", "<to>", "", "</to>", "", "\n", " ").Replace(text)
		assert.Equal(t, want, chunkText(t, text))
	}
	testShown(t, "<!DOCTYPE html>", []shownCase{
		{"escaped", "<p>Start with &lt;!DOCTYPE html&gt; and &lt;?xml version=\"1.0\"?&gt;</p>", `Start with <!DOCTYPE html> and <?xml version="1.0"?>`},
		{"other declarations", "<p>a <!b> c <?php x ?> d</p>", "a <!b> c <?php x ?> d"},
		{"character data", "<p><![CDATA[kept]]></p>", "<![CDATA[kept]]>"},
		{"unclosed declaration", "<p>Hours</p><![if x", "Hours\n\n<![if x"},
	})
}

func TestConditionalMarksOfWordAreNoText(t *testing.T) {
	const item = `<p class=MsoListParagraph><![if !supportLists]><span>1.<span>&nbsp;&nbsp;</span></span><![endif]>Open the valve.</p>`
	for name, page := range map[string]string{
		"page":              "<html>" + item + "</html>",
		"part of a page":    item,
		"upper case":        strings.NewReplacer("if", "IF", "endif", "ENDIF").Replace(item),
		"line break":        strings.Replace(item, "if !", "if\n!", 1),
		"beside a comment":  "<!--[if gte mso 9]><xml>secret</xml><![endif]-->" + item,
		"for new browsers":  "<!--[if !mso]><!-->" + item + "<!--<![endif]-->",
		"inside a sentence": strings.Replace(item, "the valve", "the<![if !vml]> <![endif]>valve", 1),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, "1. Open the valve.", chunkText(t, page))
		})
	}
}

func TestFieldsOfAFormStayApart(t *testing.T) {
	testShown(t, "<!DOCTYPE html>", []shownCase{
		{"select before a text field", "<select><option>Red<option>Blue</select><textarea>free</textarea>", "Red Blue free"},
		{"closed options", "<select><option>Red</option><option>Blue</option></select><textarea>free</textarea>", "Red Blue free"},
		{"text around a field", "Note<textarea>free</textarea>Send", "Note free Send"},
		{"text around a list", "Size<select><option>S</select>now", "Size S now"},
		{"two fields", "<textarea>one</textarea><textarea>two</textarea>", "one two"},
		{"punctuation", "Size (<select><option>Red</select>), price", "Size ( Red), price"},
	})
	assert.Equal(t, "Red Blue free", chunkText(t, "<select><option>Red<option>Blue</select><textarea>free</textarea>"))
	assert.Equal(t, "Use <select>and nothing else.", chunkText(t, "Use &lt;select&gt;and <b>nothing</b> else."))
}

// TestExtractedTextKeepsDeclarations reads text of a Word or PDF file, where a doctype is a word of the document.
func TestExtractedTextKeepsDeclarations(t *testing.T) {
	chunks := NewChunker(512, 0).ForExtractedText().Chunk("document", "<!DOCTYPE html>\nA page starts so. <![if IE]> <b>x</b>")
	assert.Equal(t, "<!DOCTYPE html> A page starts so. <![if IE]> x", chunks[0].Text)
}
