package main

import (
	"path/filepath"
	"testing"

	"github.com/Victoroide/quarry-rag/client"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestStoredAsText(t *testing.T) {
	outdated := &client.DocumentExtraction{Outdated: true}
	current := &client.DocumentExtraction{}
	for name, test := range map[string]struct {
		extension, fileType string
		extraction          *client.DocumentExtraction
		want                bool
	}{
		"table without a type":         {extension: ".csv", want: true},
		"table in upper case":          {extension: ".TSV", want: true},
		"message without a type":       {extension: ".eml", want: true},
		"workbook without a type":      {extension: ".xlsx", want: true},
		"OpenDocument sheet":           {extension: ".ODS", want: true},
		"text file without a type":     {extension: ".txt"},
		"page without a type":          {extension: ".html"},
		"OpenDocument text":            {extension: ".odt"},
		"file without an extension":    {extension: ""},
		"table as outdated text":       {extension: ".csv", fileType: typeOfText, extraction: outdated, want: true},
		"message as outdated text":     {extension: ".eml", fileType: typeOfText, extraction: outdated, want: true},
		"table as current text":        {extension: ".csv", fileType: typeOfText, extraction: current},
		"table as text without state":  {extension: ".csv", fileType: typeOfText},
		"text file as outdated text":   {extension: ".txt", fileType: typeOfText, extraction: outdated},
		"table with its own type":      {extension: ".csv", fileType: typeOfTables, extraction: outdated},
		"workbook with its own type":   {extension: ".xlsx", fileType: typeOfWorkbooks},
		"OpenDocument with its type":   {extension: ".ods", fileType: "ods"},
		"workbook with a later type":   {extension: ".xlsx", fileType: "a type of a later release"},
		"workbook as text, not marked": {extension: ".xlsx", fileType: typeOfText, extraction: outdated},
	} {
		t.Run(name, func(t *testing.T) {
			d := &client.DocumentIncarnationSummary{}
			d.Extraction = test.extraction
			if test.fileType != "" {
				d.FileType = &test.fileType
			}
			require.Equal(t, test.want, storedAsText(test.extension, d))
		})
	}
}

// A copy that was exported and imported without original files holds the text of every document and no file
// type. The next apply sends the table, workbook and message files again and replaces the text, and the run after
// that finds nothing. A text file stays, and so does a document that somebody uploaded by hand. The real service
// answers 409 to the first ID, because the fingerprint of a workbook or a message differs from that of a text.
func TestAnImportWithoutOriginalFilesIsReplacedByTheNextApply(t *testing.T) {
	dir := preparedFolder(t)
	from := newArchive(t)
	book := domain.FormatSheets([]domain.SheetTable{{Name: "S", Rows: [][]string{{"Town", "Price"}, {"Aach", "1.5"}}}})
	for name, text := range map[string]string{"prices.ods": book, "mail.eml": "Subject: Prices\n\nSee the list.", "notes.txt": "The notes."} {
		file := "bytes of " + name
		if name == "notes.txt" {
			file = text
		}
		writeFile(t, dir, name, file)
		d := from.documents[from.find(from.store(testFolder, name, file))]
		d["text"], d["file_name"] = text, name
	}
	copyDir := filepath.Join(t.TempDir(), "copy")
	require.Equal(t, exitInStep, from.run(t, "export", "--collection", "handbook", copyDir).code)

	var to service
	require.Equal(t, exitInStep, to.run(t, "import", copyDir).code)
	require.Len(t, to.documents, 3)
	for _, d := range to.documents {
		require.NotContains(t, d, "file_type", "an import of text has no file type")
	}
	byHand := "99999999-0000-4000-8000-000000000000"
	to.add(byHand, "handbook", "document", statusCompleted, nil)
	to.documents[to.find(byHand)]["text"] = "by hand"

	got := to.run(t, "plan", dir)
	require.Equal(t, exitDifferent, got.code, got.stdout+got.stderr)
	require.Contains(t, got.stdout, "replace  mail.eml\nreplace  prices.ods\n1 unchanged, 2 replace, ")
	got = to.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Contains(t, got.stdout, "2 replace, 2 delete")
	require.Equal(t, []string{"mail.eml=bytes of mail.eml", "notes.txt=The notes.", "prices.ods=bytes of prices.ods"}, to.paths())
	require.Equal(t, "by hand", to.documents[to.find(byHand)]["text"])
	require.Len(t, to.documents, 4)
	for _, d := range to.documents {
		if d["document_id"] != byHand && d["file_name"] != nil {
			require.Equal(t, fileTypeOf(d["file_name"].(string)), d["file_type"])
		}
	}

	to.requests = nil
	got = to.run(t, "apply", dir)
	require.Equal(t, exitInStep, got.code, got.stdout+got.stderr)
	require.Empty(t, to.writes())
	require.Contains(t, got.stdout, "3 unchanged, ")
}
