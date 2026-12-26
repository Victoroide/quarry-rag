package postgres

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/stretchr/testify/require"
)

// newCutRules makes the client act as a release whose number 3 only cuts in a new
// way, after number 2 changed the extraction.
func newCutRules(c *Client) {
	c.rules = func(ft extractor.FileType) extractor.Rules {
		if ft == "" {
			return extractor.Rules{Version: 3, Text: 1}
		}
		return extractor.Rules{Version: 3, Text: 2}
	}
}

// storeNumbered stores a document of the given type and numbers; nil stands for no number.
func storeNumbered(t *testing.T, c *Client, name, fileType string, text, version *int) domain.DocumentID {
	t.Helper()
	id := storeCut(t.Context(), t, c, recutText+name, 40)
	grantExec(t, c, `UPDATE documents SET file_type=NULLIF($2,''),text_extraction_version=$3,extraction_version=$4,updated_at=completed_at WHERE id=$1`,
		string(id), fileType, text, version)
	return id
}

func TestNewCutSetsTheExtractionVersion(t *testing.T) {
	c, _, _ := recutDatabase(t)
	newCutRules(c)
	for _, tc := range []struct {
		name, fileType string
		text, version  *int
		textOutdated   bool
		exchanged      *int // the number after an exchange
		marked         *int // the number after a comparison that finds the same chunks
	}{
		{"text read under the number of the last extraction", "pdf", new(2), new(2), false, new(3), new(3)},
		{"text of a newer server, cut by an older worker", "docx", new(3), new(2), false, new(3), new(3)},
		{"text of an older extraction", "pdf", new(1), new(1), true, new(1), new(1)},
		{"text without a number", "text", nil, nil, true, nil, nil},
		{"sent text", "", new(1), new(1), false, new(3), new(3)},
		{"sent text without a number", "", nil, nil, true, nil, nil},
		{"text and cut of a newer release", "pdf", new(4), new(4), false, new(3), new(4)},
		{"text file with a replaced letter \uFFFD", "text", new(2), new(2), true, new(2), new(2)},
		{"sent text with the letter \uFFFD", "", new(2), new(2), false, new(3), new(3)},
		{"symbol without a known letter \uFFFD", "docx", new(2), new(2), false, new(3), new(3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			same := storeNumbered(t, c, tc.name+" same", tc.fileType, tc.text, tc.version)
			doc := loadStored(ctx, t, c, same)
			require.Equal(t, tc.version == nil || *tc.version < 3, doc.Outdated)
			require.Equal(t, tc.textOutdated, doc.TextOutdated)
			require.False(t, doc.UnknownType)
			before := storedRowWithoutVersion(ctx, t, c, same)
			marked, err := c.MarkCurrent(ctx, doc)
			require.NoError(t, err)
			require.True(t, marked, "the document is still the one that was read")
			text, version := extractionVersions(t, c, same)
			require.Equal(t, tc.text, text, "nothing read the text again")
			require.Equal(t, tc.marked, version)
			require.Equal(t, before, storedRowWithoutVersion(ctx, t, c, same), "only the number changes")

			cut := storeNumbered(t, c, tc.name+" cut", tc.fileType, tc.text, tc.version)
			doc = loadStored(ctx, t, c, cut)
			exchanged, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, cut, doc.Text, 12))
			require.NoError(t, err)
			require.True(t, exchanged)
			text, version = extractionVersions(t, c, cut)
			require.Equal(t, tc.text, text)
			require.Equal(t, tc.exchanged, version)
		})
	}
}

func storedRowWithoutVersion(ctx context.Context, t *testing.T, c *Client, id domain.DocumentID) (row string) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(ctx, `SELECT (to_jsonb(d)-'extraction_version')::text FROM documents d WHERE id=$1`, string(id)).Scan(&row))
	return row
}

func TestTypeOfALaterReleaseIsUnknown(t *testing.T) {
	c, _, _ := recutDatabase(t)
	require.True(t, loadStored(t.Context(), t, c, storeNumbered(t, c, "", "slides", new(1), new(1))).UnknownType)
}

// TestNumberIsNotSetForChunksOfAnotherCommand lets a command compare the chunks
// before another one exchanges them.
func TestNumberIsNotSetForChunksOfAnotherCommand(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	id := storeNumbered(t, c, "", "pdf", new(2), new(2))
	setRules(c, map[extractor.FileType]int{extractor.FileTypePDF: 2})
	doc := loadStored(ctx, t, c, id)
	exchanged, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, id, doc.Text, 12))
	require.NoError(t, err)
	require.True(t, exchanged)
	newCutRules(c)
	marked, err := c.MarkCurrent(ctx, doc)
	require.NoError(t, err)
	require.False(t, marked)
	_, version := extractionVersions(t, c, id)
	require.Equal(t, new(2), version, "an older command records its own number")
}

// TestOutdatedSelectionIsThatOfTheListing compares every type and number.
func TestOutdatedSelectionIsThatOfTheListing(t *testing.T) {
	c := jobsDatabase(t)
	ctx := t.Context()
	c.rules = func(ft extractor.FileType) extractor.Rules {
		version := map[extractor.FileType]int{extractor.FileTypePDF: 1, extractor.FileTypeDOCX: 4, extractor.FileTypeDOC: 2}[ft]
		if version == 0 {
			version = 3
		}
		return extractor.Rules{Version: version, Text: 1}
	}
	n := 0
	for _, fileType := range []*string{nil, new("text"), new("pdf"), new("docx"), new("doc"), new("other")} {
		for _, version := range []*int{nil, new(1), new(2), new(3), new(4)} {
			grantExec(t, c, `INSERT INTO documents(id,content,metadata,status,chunk_count,collection,file_type,text_extraction_version,extraction_version) VALUES($1,'text','{}','completed',0,$2,$3,$4,$4)`,
				fmt.Sprintf("10000000-0000-4000-8000-%012d", n), []string{"", "b"}[n%2], fileType, version)
			n++
		}
	}
	listed := func(collection string) (ids []string) {
		require.NoError(t, c.WithDocumentExtraction().(documentLister).StreamDocumentsInCollection(ctx, collection, func(doc domain.DocumentSummary) error {
			if doc.Extraction.Outdated {
				ids = append(ids, doc.ID)
			}
			return nil
		}))
		return ids
	}
	all, named := listed(""), listed("b")
	require.Len(t, all, 3+3+1+4+2+3)
	name := "b"
	for _, window := range []int{1, 3, 7, 1000} {
		for _, limit := range []int{1, 4, 1000} {
			for collection, want := range map[*string][]string{nil: all, &name: named} {
				var got []string
				for after := ""; ; after = got[len(got)-1] {
					page, err := c.outdatedDocumentIDs(ctx, collection, after, limit, window)
					require.NoError(t, err)
					require.LessOrEqual(t, len(page), limit)
					got = append(got, page...)
					if len(page) < limit {
						break
					}
				}
				require.Equal(t, want, got, "window %d, limit %d", window, limit)
			}
		}
	}
	selected, err := c.RecutDocumentIDs(ctx, nil, true, all[2], 3)
	require.NoError(t, err)
	require.Equal(t, all[3:6], selected)

	// A number that changes behind the cursor or before it moves no other document.
	grantExec(t, c, `UPDATE documents SET extraction_version=9 WHERE id=ANY($1::uuid[])`, []string{all[2], all[4]})
	selected, err = c.RecutDocumentIDs(ctx, nil, true, all[2], 3)
	require.NoError(t, err)
	require.Equal(t, slices.Concat(all[3:4], all[5:7]), selected)
}

// TestOtherReleasesReadTheNewNumber lists a document that was cut again with the
// rules of an older server, of one that went back, and of a later release.
func TestOtherReleasesReadTheNewNumber(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	newCutRules(c)
	id := storeNumbered(t, c, "", "pdf", new(2), new(2))
	_, err := c.MarkCurrent(ctx, loadStored(ctx, t, c, id))
	require.NoError(t, err)
	for version, want := range map[int]bool{1: false, 2: false, 3: false, 4: true} {
		setRules(c, map[extractor.FileType]int{extractor.FileTypePDF: version})
		doc, getErr := c.WithDocumentExtraction().(documentLister).GetDocumentSummary(ctx, id)
		require.NoError(t, getErr)
		require.Equal(t, want, doc.Extraction.Outdated, "release with number %d", version)
	}
}
