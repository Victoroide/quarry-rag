package postgres

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// conditionFixture holds one completed document with one chunk for each name.
type conditionFixture struct {
	c       *Client
	vectors *VectorStore
	ids     map[string]string
}

func newConditionFixture(t *testing.T) *conditionFixture {
	t.Helper()
	c, vectors := vectorDatabase(t)
	return &conditionFixture{c: c, vectors: vectors, ids: make(map[string]string)}
}

func (f *conditionFixture) add(t *testing.T, name, docType, collection, metadata string) {
	t.Helper()
	id := uuid.NewString()
	f.ids[name] = id
	seedCompletedDocument(t, f.c, id, docType, collection)
	grantExec(t, f.c, `UPDATE documents SET metadata=$2::jsonb WHERE id=$1`, id, metadata)
	chunk := domain.Chunk{ID: domain.ChunkID(uuid.NewString()), DocumentID: domain.DocumentID(id), Text: name, TokenCount: 1,
		Embedding: []float32{1, 0, 0}, Metadata: map[string]any{"doc_type": docType, "collection": collection}}
	require.NoError(t, f.c.InsertChunks(t.Context(), []domain.Chunk{chunk}))
	require.NoError(t, f.vectors.Upsert(t.Context(), "", []domain.Chunk{chunk}))
}

func (f *conditionFixture) names(t *testing.T, ids []string) []string {
	t.Helper()
	names := []string{}
	for name, id := range f.ids {
		if slices.Contains(ids, id) {
			names = append(names, name)
		}
	}
	require.Len(t, names, len(ids), "a document was found twice or is unknown")
	slices.Sort(names)
	return names
}

// found returns the names that the list of documents, the search and the check of
// all hits agree on.
func (f *conditionFixture) found(t *testing.T, filter domain.VectorFilter) []string {
	t.Helper()
	matching, err := MatchingDocuments(t.Context(), f.c.Pool, filter, 100)
	require.NoError(t, err)
	want := f.names(t, matching)

	hits, report, err := f.vectors.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 100, filter)
	require.NoError(t, err)
	require.Equal(t, want, f.names(t, documentIDs(hits)), "search")
	if filter.DocumentIDs != nil && len(canonicalListedIDs(filter.DocumentIDs)) == 0 {
		require.False(t, report.ProbeAttempted)
	} else {
		require.Equal(t, SearchStrategyExact, report.Strategy)
		require.Equal(t, len(want), report.Candidates)
	}

	everything, err := f.vectors.QueryFiltered(t.Context(), []float32{1, 0, 0}, 100, domain.VectorFilter{DocumentIDs: filter.DocumentIDs})
	require.NoError(t, err)
	checks := Visibility{Pool: f.c.Pool, Collection: filter.Collection, DocType: filter.DocType, Metadata: filter.Metadata}
	visible, err := checks.VisibleEvidence(t.Context(), everything)
	require.NoError(t, err)
	require.Equal(t, want, f.names(t, documentIDs(visible)), "check")
	return want
}

func TestMetadataConditionsOnStoredDocuments(t *testing.T) {
	f := newConditionFixture(t)
	for name, metadata := range map[string]string{
		"text": `{"v":"legal"}`, "upper": `{"v":"Legal"}`, "list": `{"v":["legal","draft"]}`, "empty list": `{"v":[]}`,
		"number": `{"v":2024}`, "decimal": `{"v":2024.0}`, "text number": `{"v":"2024"}`, "large": `{"v":9007199254740993}`, "larger": `{"v":9007199254740994}`,
		"true": `{"v":true}`, "one": `{"v":1}`, "null": `{"v":null}`, "object": `{"v":{"v":"legal"}}`, "missing": `{"w":"legal"}`, "none": `{}`,
		"march": `{"date":"2024-03-01"}`, "april": `{"date":"2024-04-15"}`, "path": `{"a":{"b":1}}`, "dotted": `{"a.b":1}`,
	} {
		f.add(t, name, "report", "team", metadata)
	}
	for _, tc := range []struct {
		name string
		key  string
		op   domain.MetadataOperator
		is   any
		want []string
	}{
		{"text, also in a list", "v", domain.MetadataEqual, "legal", []string{"list", "text"}},
		{"number in both spellings", "v", domain.MetadataEqual, json.Number("2024"), []string{"decimal", "number"}},
		{"number as text", "v", domain.MetadataEqual, "2024", []string{"text number"}},
		{"beyond the precision of a float", "v", domain.MetadataEqual, json.Number("9007199254740993"), []string{"large"}},
		{"boolean", "v", domain.MetadataEqual, true, []string{"true"}},
		{"several types", "v", domain.MetadataIn, []any{"draft", json.Number("1"), true, "x"}, []string{"list", "one", "true"}},
		{"numbers from", "v", domain.MetadataAtLeast, json.Number("2024"), []string{"decimal", "large", "larger", "number"}},
		{"numbers up to", "v", domain.MetadataAtMost, json.Number("2024"), []string{"decimal", "number", "one"}},
		{"text from", "v", domain.MetadataAtLeast, "a", []string{"list", "text"}},
		{"dates from", "date", domain.MetadataAtLeast, "2024-03-02", []string{"april"}},
		{"dates up to", "date", domain.MetadataAtMost, "2024-03-01", []string{"march"}},
		{"literal key", "a.b", domain.MetadataEqual, json.Number("1"), []string{"dotted"}},
		{"unknown key", "u", domain.MetadataEqual, "legal", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, f.found(t, domain.VectorFilter{Metadata: []domain.MetadataCondition{{Key: tc.key, Op: tc.op, Value: tc.is}}}))
		})
	}
}

func TestMetadataConditionsOnlyNarrowTheScope(t *testing.T) {
	f := newConditionFixture(t)
	f.add(t, "wanted", "report", "team", `{"department":"legal","year":2024}`)
	f.add(t, "old", "report", "team", `{"department":"legal","year":2019}`)
	f.add(t, "other type", "memo", "team", `{"department":"legal","year":2024}`)
	f.add(t, "other collection", "report", "archive", `{"department":"legal","year":2024}`)
	f.add(t, "other department", "report", "team", `{"department":"sales","year":2024}`)
	f.add(t, "unfinished", "report", "team", `{"department":"legal","year":2024}`)
	grantExec(t, f.c, `UPDATE documents SET status='processing' WHERE id=$1`, f.ids["unfinished"])

	legal := domain.MetadataCondition{Key: "department", Op: domain.MetadataEqual, Value: "legal"}
	recent := domain.MetadataCondition{Key: "year", Op: domain.MetadataAtLeast, Value: json.Number("2024")}
	both := []domain.MetadataCondition{legal, recent}
	list := func(names ...string) []string {
		ids := []string{}
		for _, name := range names {
			ids = append(ids, f.ids[name])
		}
		return ids
	}
	for _, tc := range []struct {
		name   string
		filter domain.VectorFilter
		want   []string
	}{
		{"one condition", domain.VectorFilter{Metadata: both[:1]}, []string{"old", "other collection", "other type", "wanted"}},
		{"every condition", domain.VectorFilter{Metadata: both}, []string{"other collection", "other type", "wanted"}},
		{"collection", domain.VectorFilter{Metadata: both, Collection: "team"}, []string{"other type", "wanted"}},
		{"type", domain.VectorFilter{Metadata: both, DocType: "report"}, []string{"other collection", "wanted"}},
		{"collection and type", domain.VectorFilter{Metadata: both, Collection: "team", DocType: "report"}, []string{"wanted"}},
		{"list", domain.VectorFilter{Metadata: both, DocumentIDs: list("wanted", "old", "other department", "unfinished")}, []string{"wanted"}},
		{"all parts", domain.VectorFilter{Metadata: both, Collection: "team", DocType: "report", DocumentIDs: list("wanted", "other type", "other collection")}, []string{"wanted"}},
		{"a match only outside the list", domain.VectorFilter{Metadata: both, DocumentIDs: list("old", "other department")}, []string{}},
		{"a match only outside the collection", domain.VectorFilter{Metadata: both, Collection: "missing"}, []string{}},
		{"an empty list", domain.VectorFilter{Metadata: both, DocumentIDs: []string{}}, []string{}},
		{"a list without a canonical ID", domain.VectorFilter{Metadata: both, DocumentIDs: []string{strings.ToUpper(f.ids["wanted"]), "x"}}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, f.found(t, tc.filter))
		})
	}

	t.Run("the limit bounds the list", func(t *testing.T) {
		ids, err := MatchingDocuments(t.Context(), f.c.Pool, domain.VectorFilter{Metadata: both}, 1)
		require.NoError(t, err)
		require.Len(t, ids, 1)
	})
	t.Run("a condition that no request can carry", func(t *testing.T) {
		filter := domain.VectorFilter{Metadata: []domain.MetadataCondition{legal, {Key: "year", Op: "ne", Value: "private"}}}
		_, err := MatchingDocuments(t.Context(), f.c.Pool, filter, 1)
		require.ErrorIs(t, err, errMetadataCondition)
		_, report, err := f.vectors.QueryFilteredDetailed(t.Context(), []float32{1, 0, 0}, 5, filter)
		require.ErrorIs(t, err, errMetadataCondition)
		require.Equal(t, SearchStatusError, report.Status)
		hits, err := f.vectors.QueryFiltered(t.Context(), []float32{1, 0, 0}, 5, domain.VectorFilter{})
		require.NoError(t, err)
		_, err = Visibility{Pool: f.c.Pool, Metadata: filter.Metadata}.VisibleEvidence(t.Context(), hits)
		require.ErrorIs(t, err, errMetadataCondition)
	})
	t.Run("changed metadata fails the check", func(t *testing.T) {
		checks := Visibility{Pool: f.c.Pool, Metadata: both}
		hits, err := f.vectors.QueryFiltered(t.Context(), []float32{1, 0, 0}, 5, domain.VectorFilter{Metadata: both, Collection: "team", DocType: "report"})
		require.NoError(t, err)
		require.Len(t, hits, 1)
		grantExec(t, f.c, `UPDATE documents SET metadata='{"department":"legal","year":2023}' WHERE id=$1`, f.ids["wanted"])
		visible, err := checks.VisibleEvidence(t.Context(), hits)
		require.NoError(t, err)
		require.Empty(t, visible)
	})
}

// A principal's grants stay in force when a filter also has conditions.
func TestMetadataConditionsKeepAnAuthorizedScope(t *testing.T) {
	f := newRetrievalFixture(t)
	grantExec(t, f.c, `UPDATE documents SET metadata='{"department":"legal"}'`)
	grantExec(t, f.c, `UPDATE documents SET metadata='{"department":"sales"}' WHERE id=$1`, f.shared)
	set := f.createSet(t, f.owner, "", f.own, f.shared)
	owner := domain.AuthorizedScope{TenantID: f.owner.TenantID, PrincipalID: f.owner.ID}
	inSet := owner
	inSet.DocumentSet = &domain.DocumentSetRef{ID: set.ID}
	unknown := domain.AuthorizedScope{TenantID: f.owner.TenantID, PrincipalID: uuid.NewString()}
	for _, tc := range []struct {
		name       string
		scope      domain.AuthorizedScope
		department string
		documents  []string
		want       []string
	}{
		{"own document", owner, "legal", nil, []string{f.own}},
		{"shared document", owner, "sales", nil, []string{f.shared}},
		{"foreign documents in the list", owner, "legal", []string{f.own, f.peerOnly, f.other}, []string{f.own}},
		{"document set", inSet, "legal", nil, []string{f.own}},
		{"nothing readable matches", owner, "archive", nil, nil},
		{"principal without grants", unknown, "legal", nil, nil},
	} {
		for _, limit := range []int{0, 5} {
			t.Run(tc.name, func(t *testing.T) {
				filter := domain.VectorFilter{Authorized: &tc.scope, DocumentIDs: tc.documents,
					Metadata: []domain.MetadataCondition{{Key: "department", Op: domain.MetadataEqual, Value: tc.department}}}
				vectors := &VectorStore{client: f.c, dimensions: 3, table: "chunk_vectors", exactScopeMax: limit}
				hits, report, err := vectors.QueryFilteredDetailed(t.Context(), retrievalQuery, 10, filter)
				require.NoError(t, err)
				require.Equal(t, tc.want, documentIDs(hits))
				require.Equal(t, len(tc.want), report.Candidates)
				ids, err := MatchingDocuments(t.Context(), f.c.Pool, filter, 10)
				require.NoError(t, err)
				require.ElementsMatch(t, tc.want, ids)
			})
		}
	}
}
