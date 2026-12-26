package postgres

import (
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestExtractionProjectionMarksOutdatedDocuments(t *testing.T) {
	c := jobsDatabase(t)
	setRules(c, map[extractor.FileType]int{"": 2, extractor.FileTypeText: 2, extractor.FileTypeDOCX: 1})
	rows := []struct {
		fileType *string
		status   string
		version  *int
		outdated bool
	}{
		{nil, "completed", nil, true},
		{nil, "completed", new(1), true},
		{nil, "completed", new(2), false},
		{new("text"), "completed", new(1), true},
		{new("docx"), "completed", new(1), false},
		{new("docx"), "completed", new(2), false}, // A newer release runs next to this one.
		{new("docx"), "processing", nil, false},
		{new("docx"), "failed", nil, false},
	}
	for i, row := range rows {
		grantExec(t, c, `INSERT INTO documents(id,content,status,collection,file_type,extraction_version,metadata) VALUES($1,'text',$2,'archive',$3,$4,'{"a":1}')`,
			uuid.UUID{15: byte(i + 1)}, row.status, row.fileType, row.version)
	}
	check := func(i int, doc domain.DocumentSummary) {
		t.Helper()
		require.Equal(t, &domain.DocumentExtraction{Version: rows[i].version, Outdated: rows[i].outdated}, doc.Extraction, "row %d", i+1)
	}
	extraction := c.WithDocumentIncarnations().(domain.DocumentMetadataLister).WithDocumentMetadata().(domain.DocumentExtractionLister).WithDocumentExtraction()
	for _, lister := range []domain.DocumentLister{c.WithDocumentExtraction(), extraction} {
		page, err := lister.(domain.CollectionDocumentLister).ListDocumentsPageInCollection(t.Context(), "", 100, "archive")
		require.NoError(t, err)
		require.Len(t, page, len(rows))
		streamed := 0
		require.NoError(t, lister.StreamDocuments(t.Context(), func(doc domain.DocumentSummary) error {
			check(streamed, doc)
			streamed++
			return nil
		}))
		require.Equal(t, len(rows), streamed)
		for i, doc := range page {
			check(i, doc)
			status, err := lister.GetDocumentSummary(t.Context(), domain.DocumentID(doc.ID))
			require.NoError(t, err)
			check(i, *status)
		}
	}
	page, err := extraction.ListDocumentsPage(t.Context(), "", 1)
	require.NoError(t, err)
	require.JSONEq(t, `{"a":1}`, string(page[0].Metadata))
	require.NotEmpty(t, page[0].Incarnation)
	page, err = c.ListDocumentsPage(t.Context(), "", 1)
	require.NoError(t, err)
	require.Nil(t, page[0].Extraction)
}

func TestScopedExtractionNeedsNoNewPrivilege(t *testing.T) {
	databaseURL := startTestDatabase(t)
	admin := migrationTestClient(t, databaseURL)
	applyMigrationPrefix(t, admin, 54)
	roles := newGrantRoles(t, databaseURL, servingRoles...)
	grantExec(t, admin, roles.sql(`CREATE ROLE {quarry_service}; CREATE ROLE {quarry_operator}; CREATE ROLE {quarry_auditor}`))
	// The privileges of an installation that ran the previous release.
	grantExec(t, admin, publishedServingSQL(t, roles, "grant-catalog.md", "GRANT USAGE ON SCHEMA public"))
	require.NoError(t, admin.RunMigrations(t.Context()))
	f := provisionOwnedFixture(t, admin)
	service := grantRoleClient(t, databaseURL, "SET SESSION AUTHORIZATION "+pgx.Identifier{roles.name("quarry_service")}.Sanitize())
	setRules(service, map[extractor.FileType]int{"": 1})
	_, err := admin.ActivateDeletion(t.Context())
	require.NoError(t, err)

	ids := map[string]domain.DocumentID{}
	for name, principal := range map[string]domain.Principal{"owner": f.owner, "outsider": f.outsider} {
		req := ownedRequest(principal, "", name)
		req.SupportsScopedVectors = true
		accepted, acceptErr := service.AcceptDocument(t.Context(), req)
		require.NoError(t, acceptErr)
		require.Equal(t, domain.AcceptAccepted, accepted.Outcome)
		ids[name] = req.Document.ID
		completeJob(t, service, claimAnyJob(t, service))
	}
	setRules(service, map[extractor.FileType]int{"": 2})
	lister := service.WithScopedExtraction()
	want := &domain.DocumentExtraction{Version: new(1), Outdated: true}
	for name, principal := range map[string]domain.Principal{"owner": f.owner, "outsider": f.outsider} {
		plain, plainErr := service.ListScopedDocumentsPage(t.Context(), principal, "", 10, "", true)
		require.NoError(t, plainErr)
		page, pageErr := lister.ListScopedDocumentsPage(t.Context(), principal, "", 10, "", true)
		require.NoError(t, pageErr)
		require.Len(t, page.Documents, 1)
		require.Equal(t, string(ids[name]), page.Documents[0].ID)
		require.Equal(t, want, page.Documents[0].Extraction)
		page.Documents[0].Extraction = nil
		require.Equal(t, plain.Documents, page.Documents)
		status, statusErr := lister.GetScopedDocumentSummary(t.Context(), principal, ids[name], false)
		require.NoError(t, statusErr)
		require.Equal(t, want, status.Document.Extraction)
	}
	status, err := lister.GetScopedDocumentSummary(t.Context(), f.owner, ids["outsider"], false)
	require.NoError(t, err)
	require.Nil(t, status.Document)
}

// A table that an earlier release stored as plain text is listed, and stays so after a new cut
// of its text, which only its file can turn into rows.
func TestTableAndMessageStoredAsTextStayOutdated(t *testing.T) {
	c, _, _ := recutDatabase(t)
	ctx := t.Context()
	text := extractor.CurrentRules(extractor.FileTypeText).Version
	stored := func(name, fileType string) domain.DocumentID {
		id := storeNumbered(t, c, name, fileType, new(text), new(text))
		grantExec(t, c, `UPDATE documents SET file_name=$2 WHERE id=$1`, string(id), name)
		return id
	}
	table, message := stored("Prices.CSV", "text"), stored("Note.EML", "text")
	note, sent := stored("prices.txt", "text"), stored("sent.csv", "")
	// Files of OpenDocument could not be stored, so a text with such a name was never one of them.
	letter, sheet := stored("letter.odt", "text"), stored("Sheet.ODS", "text")
	outdated, err := c.RecutDocumentIDs(ctx, nil, true, "", 10)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{string(table), string(message)}, outdated)
	for id, want := range map[domain.DocumentID]bool{table: true, message: true, note: false, sent: false, letter: false, sheet: false} {
		listed, listErr := c.WithDocumentExtraction().GetDocumentSummary(ctx, id)
		require.NoError(t, listErr)
		require.Equal(t, want, listed.Extraction.Outdated, *listed.FileName)
		doc := loadStored(ctx, t, c, id)
		require.Equal(t, want, doc.Outdated)
		require.Equal(t, want, doc.TextOutdated)
		require.False(t, doc.UnknownType)
	}
	doc := loadStored(ctx, t, c, table)
	require.Equal(t, "text", *doc.FileType, "a new cut follows the rules of the stored type")
	marked, err := c.MarkCurrent(ctx, doc)
	require.NoError(t, err)
	require.True(t, marked)
	exchanged, err := c.ExchangeChunks(ctx, doc, "", recutChunks(ctx, table, doc.Text, 12))
	require.NoError(t, err)
	require.True(t, exchanged)
	require.True(t, loadStored(ctx, t, c, table).TextOutdated)
}
