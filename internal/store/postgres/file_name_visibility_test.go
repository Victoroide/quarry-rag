package postgres

import (
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const fileNameProjection = ", CASE WHEN octet_length(d.file_name)<=1024 THEN d.file_name END"

func namedChecks(t testing.TB, checks domain.EvidenceVisibility) domain.EvidenceVisibility {
	t.Helper()
	named, ok := checks.(domain.FileNameVisibility)
	require.True(t, ok)
	return named.WithFileNames()
}

func (f *retrievalFixture) nameFile(t *testing.T, id string, name any) {
	t.Helper()
	grantExec(t, f.c, `UPDATE documents SET file_name=$2 WHERE id=$1`, id, name)
}

// candidates returns the hits of an unscoped search, each with a file name that
// the search supplied and that no check may keep.
func (f *retrievalFixture) candidates(t *testing.T) []domain.ScoredChunk {
	t.Helper()
	hits, err := f.vectors.QueryFiltered(t.Context(), retrievalQuery, 10, domain.VectorFilter{})
	require.NoError(t, err)
	require.Len(t, hits, 4)
	for i := range hits {
		hits[i].FileName = "supplied.pdf"
	}
	return hits
}

func verifiedNames(t *testing.T, checks domain.EvidenceVisibility, hits []domain.ScoredChunk) map[string]string {
	t.Helper()
	visible, err := checks.VisibleEvidence(t.Context(), hits)
	require.NoError(t, err)
	names := make(map[string]string, len(visible))
	for _, hit := range visible {
		names[string(hit.Chunk.DocumentID)] = hit.FileName
	}
	require.Len(t, names, len(visible))
	return names
}

func explainStatement(t *testing.T, c *Client, statement plannedStatement) []string {
	t.Helper()
	rows, err := c.Pool.Query(t.Context(), "EXPLAIN (COSTS OFF) "+statement.sql, statement.args...)
	require.NoError(t, err)
	plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return plan
}

func TestFileNamesCoverOnlyVerifiedDocuments(t *testing.T) {
	f := newRetrievalFixture(t)
	names := map[string]string{f.own: "own.pdf", f.shared: "shared.pdf", f.peerOnly: "peer only.pdf", f.other: "other tenant.pdf"}
	for id, name := range names {
		f.nameFile(t, id, name)
	}
	set := f.createSet(t, f.owner, "", f.shared)
	hits := f.candidates(t)
	client, tracer, _ := singleConnection(t, f.c)
	reader := GrantReader{Pool: client.Pool}
	// A running server knows the rights of its login from an earlier query.
	verifiedNames(t, Visibility{Pool: client.Pool}, hits)
	for _, tc := range []struct {
		name   string
		checks domain.EvidenceVisibility
		want   []string
	}{
		{"service", Visibility{Pool: client.Pool}, []string{f.own, f.shared, f.peerOnly, f.other}},
		{"grants", reader.Evidence(f.owner, "", "").Visibility, []string{f.own, f.shared}},
		{"document set", reader.EvidenceInSet(f.owner, *f.setRef(set), "", "").Visibility, []string{f.shared}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			with, without := map[string]string{}, map[string]string{}
			for _, id := range tc.want {
				with[id], without[id] = names[id], ""
			}
			tracer.statements = nil
			require.Equal(t, without, verifiedNames(t, tc.checks, hits))
			require.Equal(t, with, verifiedNames(t, namedChecks(t, tc.checks), hits))
			require.NoError(t, tracer.err)
			require.Len(t, tracer.statements, 2, "the names need no statement of their own")

			plain, named := tracer.statements[0], tracer.statements[1]
			require.NotContains(t, plain.sql, "file_name")
			require.Equal(t, plain.sql, strings.Replace(named.sql, fileNameProjection, "", 1))
			require.Equal(t, plain.args, named.args)
			require.Equal(t, explainStatement(t, f.c, plain), explainStatement(t, f.c, named))
		})
	}
}

func TestFileNamesKeepTheCollectionAndTypeOfTheChecks(t *testing.T) {
	f := newRetrievalFixture(t)
	f.nameFile(t, f.own, "own.pdf")
	hits := f.candidates(t)
	for _, tc := range []struct {
		name, collection, docType string
		visible                   bool
	}{
		{"matching type", "", "guide", true},
		{"another collection", "archive", "", false},
		{"another type", "", "report", false},
	} {
		for mode, checks := range map[string]domain.EvidenceVisibility{
			"service": Visibility{Pool: f.c.Pool, Collection: tc.collection, DocType: tc.docType},
			"grants":  f.reader.Evidence(f.owner, tc.collection, tc.docType).Visibility,
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				got := verifiedNames(t, namedChecks(t, checks), hits)
				if !tc.visible {
					require.Empty(t, got)
					return
				}
				require.Equal(t, "own.pdf", got[f.own])
			})
		}
	}
}

func TestFileNameIsReturnedWholeOrLeftOut(t *testing.T) {
	f := newRetrievalFixture(t)
	hits := f.candidates(t)
	checks := namedChecks(t, f.reader.Evidence(f.owner, "", "").Visibility)
	for _, tc := range []struct {
		name         string
		stored, want any
	}{
		{"no stored name", nil, ""},
		{"empty name", "", ""},
		{"longest name", strings.Repeat("é", 512), strings.Repeat("é", 512)},
		{"one byte longer", strings.Repeat("é", 512) + "x", ""},
		{"Unicode name", "Informe año 2026 – 概要 \u202e\n\"final\".pdf", "Informe año 2026 – 概要 \u202e\n\"final\".pdf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.nameFile(t, f.own, tc.stored)
			got := verifiedNames(t, checks, hits)
			require.Len(t, got, 2, "a name never decides whether a hit is visible")
			require.Equal(t, tc.want, got[f.own])
		})
	}
}

func TestReplacedDocumentNeverLendsItsFileName(t *testing.T) {
	c := jobsDatabase(t)
	id := uuid.NewString()
	chunk := domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(id), Text: "Unchanged text."}
	insert := func(name string) {
		t.Helper()
		grantExec(t, c, `INSERT INTO documents(id,incarnation,content,status,file_name) VALUES($1,$2,'Unchanged text.','completed',$3)`, id, uuid.NewString(), name)
		require.NoError(t, c.InsertChunks(t.Context(), []domain.Chunk{chunk}))
	}
	checks := namedChecks(t, Visibility{Pool: c.Pool})
	insert("first.pdf")
	pinned, err := checks.VisibleEvidence(t.Context(), []domain.ScoredChunk{{Chunk: chunk}})
	require.NoError(t, err)
	require.Len(t, pinned, 1)
	require.Equal(t, map[string]string{id: "first.pdf"}, verifiedNames(t, checks, pinned))

	grantExec(t, c, `DELETE FROM documents WHERE id=$1`, id)
	require.Empty(t, verifiedNames(t, checks, pinned), "a deleted document has no name")
	insert("second.pdf")
	require.Empty(t, verifiedNames(t, checks, pinned), "the earlier hit belongs to the replaced document")
	require.Equal(t, map[string]string{id: "second.pdf"}, verifiedNames(t, checks, []domain.ScoredChunk{{Chunk: chunk}}))
}

func TestFileNameFollowsRevocationAndDeletion(t *testing.T) {
	f := newRetrievalFixture(t)
	f.nameFile(t, f.own, "own.pdf")
	f.nameFile(t, f.shared, "shared.pdf")
	set := f.createSet(t, f.owner, "", f.own, f.shared)
	hits := f.candidates(t)
	service := namedChecks(t, Visibility{Pool: f.c.Pool})
	grants := namedChecks(t, f.reader.Evidence(f.owner, "", "").Visibility)
	inSet := namedChecks(t, f.reader.EvidenceInSet(f.owner, *f.setRef(set), "", "").Visibility)
	for _, checks := range []domain.EvidenceVisibility{grants, inSet} {
		require.Equal(t, map[string]string{f.own: "own.pdf", f.shared: "shared.pdf"}, verifiedNames(t, checks, hits))
	}

	f.grantRead(t, f.peer, f.shared, f.owner, false)
	for _, checks := range []domain.EvidenceVisibility{grants, inSet} {
		require.Equal(t, map[string]string{f.own: "own.pdf"}, verifiedNames(t, checks, hits))
	}

	grantExec(t, f.c, `UPDATE documents SET status='deleting' WHERE id=$1`, f.own)
	for _, checks := range []domain.EvidenceVisibility{grants, inSet} {
		require.Empty(t, verifiedNames(t, checks, hits))
	}
	require.NotContains(t, verifiedNames(t, service, hits), f.own)
}

func TestFileNameAndLineBoundariesShareOneRow(t *testing.T) {
	f := newRetrievalFixture(t)
	f.nameFile(t, f.own, "own.pdf")
	grantExec(t, f.c, `UPDATE chunks SET source_line_boundaries=ARRAY[5] WHERE document_id=$1`, f.own)
	hits := f.candidates(t)
	for name, checks := range map[string]domain.EvidenceVisibility{
		"service": Visibility{Pool: f.c.Pool},
		"grants":  f.reader.Evidence(f.owner, "", "").Visibility,
	} {
		t.Run(name, func(t *testing.T) {
			named := namedChecks(t, checks)
			require.Implements(t, (*domain.EvidenceSnapshotObserver)(nil), named)
			reader, ok := named.(domain.SourceLineBoundaryVisibility)
			require.True(t, ok)
			visible, err := reader.VisibleEvidenceWithLineBoundaries(t.Context(), hits)
			require.NoError(t, err)
			require.Contains(t, documentIDs(visible), f.own)
			for _, hit := range visible {
				if string(hit.Chunk.DocumentID) == f.own {
					require.Equal(t, "own.pdf", hit.FileName)
					require.Equal(t, []domain.SourceLineBoundary{{Offset: 5, Kind: domain.SourceLineBreak}}, hit.Chunk.SourceLineBoundaries)
					continue
				}
				require.Empty(t, hit.FileName)
				require.Nil(t, hit.Chunk.SourceLineBoundaries)
			}
		})
	}
}
