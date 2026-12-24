package chunker

import (
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pageText chunks a saved page and joins the text of its chunks.
func pageText(t *testing.T, name string) string {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS("testdata/pages"), name)
	require.NoError(t, err)
	var texts []string
	for _, chunk := range NewChunker(512, 0).Chunk(domain.DocumentID(name), string(data)) {
		texts = append(texts, chunk.Text)
	}
	return strings.Join(texts, "\n\n")
}

// The pages are small saved exports of a wiki, a documentation generator and a help
// center. Each names what the text of a page keeps and what it leaves out.
func TestSavedPagesKeepTheirContentAndDropTheRest(t *testing.T) {
	for _, tt := range []struct {
		page    string
		kept    []string
		dropped []string
	}{
		{"wiki.html", []string{
			"Backup schedule - Operations Wiki",                                                              // title
			"Backup schedule\n\nFrom Operations Wiki",                                                        // headings
			"The nightly backup of the document database starts at 02:30",                                    // inline markup removed
			"Database: quarry on host db01",                                                                  // list items, link text
			"Files: the object store",                                                                        // link text without its address
			"Target Time Copies\n\nDatabase 02:30 7\n\nFiles 03:15 30",                                       // table rows, cells apart
			"1. Stop the service.\n\n2. Restore the database copy.\n\n3. Start the service & check /health.", // numbered list, entity
			"Main page", // menus stay
			"This page was last edited on 3 March 2026.", // footers stay
		}, []string{"window.RLQ", "mw.config", "secret script text", ".hatnote", "font-style", "wgPageName", "/wiki/Db01", "stylesheet", "class="}},
		{"docs-site.html", []string{
			"Configuring retention — Quarry Documentation 1.0",
			"Retention decides how long a document stays. See Deleting documents for the commands.",
			"RETENTION_DAYS\n\nDays to keep a document. The default is 365.",
			"RETENTION_DAYS=90",
			"Note\n\nA change applies at the next restart.",
			"Table of Contents",
		}, []string{"DOCUMENTATION_OPTIONS", ".highlight .k", "pygments", "headerlink", "deletion.html", "class="}},
		{"help-center.html", []string{
			"How to reset your password",
			"you can reset it in three steps.",
			"1. Open the sign-in page and choose Forgot password.\n\n2. Enter the email address of your account.\n\n3. Follow the link in the message. It is valid for 24 hours.",
			"Plan Resets per day\n\nFree 3\n\nTeam 10",
			"Still stuck? Contact support or read about two-step sign-in.",
			"Sign in", "Copyright 2026 Example Corp. All rights reserved.",
		}, []string{"_gaq", "font-family", "hidden-menu", "/contact", "/articles/2fa", "border=", "cellpadding"}},
	} {
		t.Run(tt.page, func(t *testing.T) {
			text := pageText(t, tt.page)
			for _, kept := range tt.kept {
				assert.Contains(t, text, kept)
			}
			for _, dropped := range tt.dropped {
				assert.NotContains(t, text, dropped)
			}
			// The doctype declaration is the one piece of markup that stays, as the first line.
			rest, found := strings.CutPrefix(text, "<!DOCTYPE html>\n\n")
			assert.True(t, found)
			assert.NotContains(t, rest, "<")
		})
	}
}

// A page that is cut off or built to be hard to read still gives its text, and an unclosed
// construct stays as text, as for any other text.
func TestPagesThatAreMalformedKeepTheirText(t *testing.T) {
	for _, tt := range []struct{ name, page, want string }{
		{"script that is not closed", "<html><body><p>Before</p><script>var a = 1; <p>After script</p>", "Before\n\nvar a = 1;\n\nAfter script"},
		{"comment that is not closed", "<html><body><p>Before</p><!-- never closed <p>After comment</p>", "Before\n\n<!-- never closed\n\nAfter comment"},
		{"style that is not closed", "<html><body><p>Before</p><style>p{} <p>After style</p>", "Before\n\np{}\n\nAfter style"},
		{"tag that is not closed", "<html><body><p>Open <a href='x>text after the quote", "Open text after the quote"},
		{"cells and rows that are not closed", "<html><body><table><tr><td>A<td>B<tr><td>C<td>D</table><p>after</p>", "A B\n\nC D\n\nafter"},
		{"entities", "<html><body><p>One &amp;amp; two &#65; &#x42; &bogus; &#99999999999; &amp</p>", "One &amp; two A B &bogus; \uFFFD &"},
		{"nesting", "<html><body>" + strings.Repeat("<div>", 3000) + "Deep text" + strings.Repeat("</div>", 10), "Deep text"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := tt.want
			chunks := NewChunker(512, 0).Chunk(domain.DocumentID("page"), tt.page)
			require.Len(t, chunks, 1)
			assert.Equal(t, want, chunks[0].Text)
		})
	}
}
