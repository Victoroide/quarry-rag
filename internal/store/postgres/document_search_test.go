package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// searchedDocument is a stored document as the tests know it.
type searchedDocument struct {
	id, docType, collection, status string
	metadata                        string
}

func storeSearched(t *testing.T, c *Client, documents ...searchedDocument) {
	t.Helper()
	columns := make([][]string, 5)
	for _, d := range documents {
		for i, value := range []string{d.id, cmp.Or(d.docType, "report"), d.collection, cmp.Or(d.status, "completed"), d.metadata} {
			columns[i] = append(columns[i], value)
		}
	}
	grantExec(t, c, `INSERT INTO documents(id,content,content_preview,doc_type,collection,status,metadata)
		SELECT id::uuid,'Synthetic body','Synthetic preview',doc_type,collection,status,metadata::jsonb
		FROM unnest($1::text[],$2::text[],$3::text[],$4::text[],$5::text[]) AS d(id,doc_type,collection,status,metadata)`,
		columns[0], columns[1], columns[2], columns[3], columns[4])
}

func foundIDs(found domain.FoundDocuments) []string {
	ids := make([]string, 0, len(found.Documents))
	for _, doc := range found.Documents {
		ids = append(ids, doc.ID)
	}
	return ids
}

// numberedID returns an ID whose place in the order of the IDs is n.
func numberedID(n int) string { return fmt.Sprintf("%08d-0000-4000-8000-000000000000", n) }

func atLeast(key string, value any) domain.MetadataCondition {
	return domain.MetadataCondition{Key: key, Op: domain.MetadataAtLeast, Value: value}
}

func atMost(key string, value any) domain.MetadataCondition {
	return domain.MetadataCondition{Key: key, Op: domain.MetadataAtMost, Value: value}
}

func equals(key string, value any) domain.MetadataCondition {
	return domain.MetadataCondition{Key: key, Op: domain.MetadataEqual, Value: value}
}

func TestFindDocumentsCountsMatchesAndDocumentsWithoutTheField(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	storeSearched(t, c,
		searchedDocument{id: numberedID(1), collection: "contracts", metadata: `{"end":"2027-01-01","year":2027}`},
		searchedDocument{id: numberedID(2), collection: "contracts", metadata: `{"end":"2027-12-31","year":"2027"}`},
		searchedDocument{id: numberedID(3), collection: "contracts", metadata: `{"end":"2028-01-01","year":[2027,"x"]}`},
		searchedDocument{id: numberedID(4), collection: "contracts", metadata: `{"end":null}`},
		searchedDocument{id: numberedID(5), collection: "contracts", metadata: `{"end":{"at":"2027-06-01"},"year":[]}`},
		searchedDocument{id: numberedID(6), collection: "contracts", metadata: `{}`},
		searchedDocument{id: numberedID(7), collection: "contracts", metadata: `{"end":20270101,"year":true}`},
		searchedDocument{id: numberedID(8), collection: "contracts", metadata: `{"end":"2027-05-05"}`, status: "processing"},
		searchedDocument{id: numberedID(9), collection: "contracts", metadata: `{"end":"2027-05-06"}`, status: "failed"},
		searchedDocument{id: numberedID(10), collection: "contracts", metadata: `{"end":"2027-05-07"}`, status: "deleting"},
		searchedDocument{id: numberedID(11), collection: "contracts", metadata: `{}`, status: "failed"},
		searchedDocument{id: numberedID(12), collection: "contracts", docType: "invoice", metadata: `{"end":"2027-05-08"}`},
		searchedDocument{id: numberedID(13), metadata: `{"end":"2027-05-09"}`},
		searchedDocument{id: numberedID(14), metadata: `[{"end":"2027-05-10"}]`},
		searchedDocument{id: numberedID(15), metadata: `7`},
	)
	in2027 := []domain.MetadataCondition{atLeast("end", "2027-01-01"), atMost("end", "2027-12-31")}
	for _, tc := range []struct {
		name         string
		search       domain.DocumentSearch
		ids          []int
		notCompleted int
		missing      []domain.MissingMetadata
	}{
		{"collection and type", domain.DocumentSearch{Collection: "contracts", DocType: "report", Conditions: in2027}, []int{1, 2}, 2, []domain.MissingMetadata{{Key: "end", Documents: 4}}},
		{"collection", domain.DocumentSearch{Collection: "contracts", Conditions: in2027}, []int{1, 2, 12}, 2, []domain.MissingMetadata{{Key: "end", Documents: 4}}},
		{"type", domain.DocumentSearch{DocType: "invoice", Conditions: in2027}, []int{12}, 0, []domain.MissingMetadata{{Key: "end"}}},
		{"everything", domain.DocumentSearch{Conditions: in2027}, []int{1, 2, 12, 13, 14}, 2, []domain.MissingMetadata{{Key: "end", Documents: 5}}},
		{"number stored as text", domain.DocumentSearch{Collection: "contracts", DocType: "report", Conditions: []domain.MetadataCondition{equals("year", json.Number("2027"))}}, []int{1, 3}, 0, []domain.MissingMetadata{{Key: "year", Documents: 5}}},
		{"values of two types", domain.DocumentSearch{Collection: "contracts", DocType: "report", Conditions: []domain.MetadataCondition{{Key: "year", Op: domain.MetadataIn, Value: []any{json.Number("2027"), "2027"}}}}, []int{1, 2, 3}, 0, []domain.MissingMetadata{{Key: "year", Documents: 4}}},
		{"one key as two types", domain.DocumentSearch{Collection: "contracts", DocType: "report", Conditions: []domain.MetadataCondition{equals("year", "x"), equals("year", json.Number("2027"))}}, []int{3}, 0, []domain.MissingMetadata{{Key: "year", Documents: 6}}},
		{"two keys", domain.DocumentSearch{Collection: "contracts", DocType: "report", Conditions: []domain.MetadataCondition{equals("year", true), atLeast("end", json.Number("1"))}}, []int{7}, 0, []domain.MissingMetadata{{Key: "year", Documents: 6}, {Key: "end", Documents: 6}}},
		{"other truth value", domain.DocumentSearch{Collection: "contracts", DocType: "report", Conditions: []domain.MetadataCondition{equals("year", false)}}, []int{}, 0, []domain.MissingMetadata{{Key: "year", Documents: 6}}},
		{"unknown key", domain.DocumentSearch{Collection: "contracts", DocType: "report", Conditions: []domain.MetadataCondition{equals(`e"nd`, "x")}}, []int{}, 0, []domain.MissingMetadata{{Key: `e"nd`, Documents: 7}}},
		{"unknown collection", domain.DocumentSearch{Collection: "unknown", Conditions: in2027}, []int{}, 0, []domain.MissingMetadata{{Key: "end"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := make([]string, len(tc.ids))
			for i, n := range tc.ids {
				ids[i] = numberedID(n)
			}
			tc.search.Limit = 100
			found, err := c.FindDocuments(t.Context(), tc.search)
			require.NoError(t, err)
			require.Equal(t, ids, foundIDs(found))
			require.False(t, found.More)
			numbers := domain.FoundDocuments{Total: len(ids), NotCompleted: tc.notCompleted, Missing: tc.missing}
			found.Documents = nil
			require.Equal(t, numbers, found)

			tc.search.Limit = 0
			found, err = c.FindDocuments(t.Context(), tc.search)
			require.NoError(t, err)
			require.Empty(t, found.Documents)
			found.Documents = nil
			require.Equal(t, numbers, found, "a search without a page has the same numbers")
		})
	}
}

func TestFindDocumentsReturnsSummaries(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	storeSearched(t, c, searchedDocument{id: numberedID(1), collection: "team", metadata: `{"year":2024.50}`})
	grantExec(t, c, `UPDATE documents SET file_name='a.pdf', chunk_count=3`)
	search := domain.DocumentSearch{Conditions: []domain.MetadataCondition{atLeast("year", json.Number("2024"))}, Limit: 1}
	listed, err := c.ListDocumentsPage(t.Context(), "", 1)
	require.NoError(t, err)
	found, err := c.FindDocuments(t.Context(), search)
	require.NoError(t, err)
	require.Equal(t, listed, found.Documents, "a summary is the one of the listing")

	search.IncludeMetadata = true
	found, err = c.FindDocuments(t.Context(), search)
	require.NoError(t, err)
	require.JSONEq(t, `{"year":2024.50}`, string(found.Documents[0].Metadata))
	require.Contains(t, string(found.Documents[0].Metadata), "2024.50")
}

func TestFindDocumentsRefusesUnsupportedConditions(t *testing.T) {
	c := &Client{}
	for _, condition := range []domain.MetadataCondition{
		{Key: "private", Op: "ne", Value: "secret"}, equals("private", 1.5), {Key: "private", Op: domain.MetadataIn, Value: []any{}},
	} {
		_, err := c.FindDocuments(t.Context(), domain.DocumentSearch{Conditions: []domain.MetadataCondition{condition}})
		require.Equal(t, errMetadataCondition, err)
	}
}

// metadataTypes returns the types of the values that a condition on key compares with.
func metadataTypes(metadata map[string]any, key string) map[string]bool {
	types := map[string]bool{}
	var visit func(value any, depth int)
	visit = func(value any, depth int) {
		switch value := value.(type) {
		case string:
			types["string"] = true
		case json.Number:
			types["number"] = true
		case bool:
			types["boolean"] = true
		case []any:
			for _, item := range value {
				if depth < 2 {
					visit(item, depth+1)
				}
			}
		}
	}
	visit(metadata[key], 0)
	return types
}

// The reference is written without PostgreSQL. Its conditions have every operator and type, and its documents values of
// every type, lists, lists in lists, and no value at all.
func TestFindDocumentsEqualsACountOfEveryDocument(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	stream := rand.NewChaCha8([32]byte{}) // The documents and searches are the same in every run.
	intN := func(n int) int {
		var next [1]byte
		_, _ = stream.Read(next[:])
		return int(next[0]) % n
	}
	keys := []string{"end date", "year", `k"$.*`, "tags"}
	scalar := func() any {
		switch intN(4) {
		case 0:
			return "2027-" + strconv.Itoa(10+intN(12))
		case 1:
			return json.Number(strconv.Itoa(intN(12)))
		case 2:
			return intN(2) == 0
		default:
			return strconv.Itoa(intN(12))
		}
	}
	stored := func() any {
		switch intN(12) {
		case 0:
			return nil
		case 1:
			return map[string]any{"year": scalar()}
		case 2:
			return []any{scalar(), scalar()}
		case 3:
			return []any{[]any{scalar(), nil}, scalar()}
		case 4:
			return []any{[]any{[]any{scalar()}}}
		case 5:
			return []any{}
		default:
			return scalar()
		}
	}
	collections, statuses := []string{"", "contracts"}, []string{"completed", "completed", "completed", "processing", "failed", "deleting"}
	documents := make([]searchedDocument, 4000)
	metadata := make([]map[string]any, len(documents))
	for i := range documents {
		metadata[i] = map[string]any{}
		for _, key := range keys {
			if intN(5) != 0 {
				metadata[i][key] = stored()
			}
		}
		encoded, err := json.Marshal(metadata[i])
		require.NoError(t, err)
		documents[i] = searchedDocument{id: uuid.NewString(), metadata: string(encoded), collection: collections[intN(2)], status: statuses[intN(len(statuses))]}
	}
	storeSearched(t, c, documents...)

	operators := []domain.MetadataOperator{domain.MetadataEqual, domain.MetadataIn, domain.MetadataAtLeast, domain.MetadataAtMost}
	matches := 0
	for range 200 {
		search := domain.DocumentSearch{Collection: collections[intN(2)], Limit: 1 + intN(100)}
		for range 1 + intN(3) {
			condition := domain.MetadataCondition{Key: keys[intN(len(keys))], Op: operators[intN(len(operators))]}
			switch condition.Op {
			case domain.MetadataIn:
				condition.Value = []any{scalar(), scalar(), scalar()}
			case domain.MetadataEqual:
				condition.Value = scalar()
			default:
				for condition.Value = scalar(); condition.Value == true || condition.Value == false; {
					condition.Value = scalar()
				}
			}
			search.Conditions = append(search.Conditions, condition)
		}

		want := domain.FoundDocuments{}
		var ids []string
		for _, condition := range search.Conditions {
			if !slices.ContainsFunc(want.Missing, func(m domain.MissingMetadata) bool { return m.Key == condition.Key }) {
				want.Missing = append(want.Missing, domain.MissingMetadata{Key: condition.Key})
			}
		}
		for i, document := range documents {
			if document.status == "deleting" || search.Collection != "" && document.collection != search.Collection {
				continue
			}
			matched, completed := true, document.status == "completed"
			without := map[string]bool{}
			for _, condition := range search.Conditions {
				matched = matched && metadataHolds(metadata[i], condition)
				values, isList := condition.Value.([]any)
				if !isList {
					values = []any{condition.Value}
				}
				types, compares := metadataTypes(metadata[i], condition.Key), false
				for kind := range metadataTypes(map[string]any{"": values}, "") {
					compares = compares || types[kind]
				}
				without[condition.Key] = without[condition.Key] || !compares
			}
			switch {
			case matched && completed:
				want.Total++
				ids = append(ids, document.id)
			case matched:
				want.NotCompleted++
			}
			for j := range want.Missing {
				if completed && without[want.Missing[j].Key] {
					want.Missing[j].Documents++
				}
			}
		}
		slices.Sort(ids)
		matches += len(ids)

		var pages []string
		for {
			found, err := c.FindDocuments(t.Context(), search)
			require.NoError(t, err)
			page, more := foundIDs(found), found.More
			require.LessOrEqual(t, len(page), search.Limit)
			found.Documents, found.More = nil, false
			require.Equal(t, want, found, "%v", search)
			pages = append(pages, page...)
			if !more {
				break
			}
			require.Len(t, page, search.Limit)
			search.After = page[len(page)-1]
		}
		require.Equal(t, ids, pages, "%v", search)
	}
	require.Greater(t, matches, 5_000, "the conditions select many documents")
}

func TestFindDocumentsPagesStayInStepWhileDocumentsChange(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	const match, other = `{"state":"open"}`, `{"state":"closed"}`
	var steady []string
	for n := 100; n < 1000; n += 10 {
		steady = append(steady, numberedID(n))
		storeSearched(t, c, searchedDocument{id: numberedID(n), metadata: match}, searchedDocument{id: numberedID(n + 1), metadata: match}, searchedDocument{id: numberedID(n + 2), metadata: other})
	}
	search := domain.DocumentSearch{Conditions: []domain.MetadataCondition{equals("state", "open")}, Limit: 7}
	seen := map[string]int{}
	for page := 0; ; page++ {
		require.Less(t, page, 200, "the pages end")
		found, err := c.FindDocuments(t.Context(), search)
		require.NoError(t, err)
		for _, id := range foundIDs(found) {
			seen[id]++
			require.Greater(t, id, search.After)
		}
		if !found.More {
			break
		}
		search.After = found.Documents[len(found.Documents)-1].ID
		// The cursor itself is deleted, and documents appear, change and disappear before and after it.
		grantExec(t, c, `DELETE FROM documents WHERE id=$1 AND NOT id::text=ANY($2)`, search.After, steady)
		grantExec(t, c, `UPDATE documents SET metadata=CASE WHEN metadata->>'state'='open' THEN $2::jsonb ELSE $3::jsonb END WHERE id IN (SELECT id FROM documents WHERE NOT id::text=ANY($1) ORDER BY random() LIMIT 20)`, steady, other, match)
		storeSearched(t, c, searchedDocument{id: numberedID(page), metadata: match}, searchedDocument{id: numberedID(5000 + page%20), metadata: match}.unlessStored(t, c))
	}
	for _, id := range steady {
		require.Equal(t, 1, seen[id], id)
	}
	for id, times := range seen {
		require.Equal(t, 1, times, id)
	}
}

// unlessStored gives the document another ID if it is stored already.
func (d searchedDocument) unlessStored(t *testing.T, c *Client) searchedDocument {
	t.Helper()
	var stored bool
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT FROM documents WHERE id=$1)`, d.id).Scan(&stored))
	if stored {
		d.id = "9" + uuid.NewString()[1:]
	}
	return d
}

// Every change stores or removes 20 documents at once, so a page and a number of different states would differ.
func TestFindDocumentsNumbersBelongToThePage(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	ctx, cancel := context.WithCancel(t.Context())
	var changes sync.WaitGroup
	changes.Go(func() {
		for ctx.Err() == nil {
			if _, err := c.Pool.Exec(ctx, `INSERT INTO documents(id,content,content_preview,status,metadata) SELECT gen_random_uuid(),'Body','Preview','completed','{"a":1}' FROM generate_series(1,20)`); err != nil {
				return
			}
			_, _ = c.Pool.Exec(ctx, `DELETE FROM documents`)
		}
	})
	defer changes.Wait()
	defer cancel()
	numbers := map[int]int{}
	for ends := time.Now().Add(3 * time.Second); time.Now().Before(ends); {
		found, err := c.FindDocuments(t.Context(), domain.DocumentSearch{Conditions: []domain.MetadataCondition{equals("a", json.Number("1"))}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, found.Documents, found.Total)
		numbers[found.Total]++
	}
	require.NotZero(t, numbers[0], numbers)
	require.NotZero(t, numbers[20], numbers)
}

func TestFindDocumentsEndsAPageWithMuchMetadata(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	large := `{"a":1,"text":"` + strings.Repeat("x", 1<<20) + `"}`
	want := make([]string, 0, 10)
	for n := range 10 {
		want = append(want, numberedID(n))
		storeSearched(t, c, searchedDocument{id: numberedID(n), metadata: large})
	}
	search := domain.DocumentSearch{Conditions: []domain.MetadataCondition{equals("a", json.Number("1"))}, Limit: 10}
	found, err := c.FindDocuments(t.Context(), search)
	require.NoError(t, err)
	require.Len(t, found.Documents, 10, "without the metadata the page is full")
	require.False(t, found.More)

	search.IncludeMetadata = true
	first, err := c.FindDocuments(t.Context(), search)
	require.NoError(t, err)
	require.Len(t, first.Documents, 8)
	require.True(t, first.More)
	require.Equal(t, 10, first.Total)
	search.After = first.Documents[7].ID
	second, err := c.FindDocuments(t.Context(), search)
	require.NoError(t, err)
	require.False(t, second.More)
	require.Equal(t, want, append(foundIDs(first), foundIDs(second)...))
}

func TestFindDocumentsReportsATimeLimitOfTheDatabase(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	limited, err := NewClient(t.Context(), c.Pool.Config().ConnString(), func(cfg *pgxpool.Config) { cfg.ConnConfig.RuntimeParams["statement_timeout"] = "200" })
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, limited.Close(context.Background())) })
	holder, err := c.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, holder.Rollback(context.WithoutCancel(t.Context()))) }()
	_, err = holder.Exec(t.Context(), `LOCK TABLE documents IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)

	_, err = limited.FindDocuments(t.Context(), domain.DocumentSearch{Conditions: []domain.MetadataCondition{equals("a", true)}})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, limited.broadSearches, "a failed search gives its place back")
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = limited.FindDocuments(ended, domain.DocumentSearch{Conditions: []domain.MetadataCondition{equals("a", true)}})
	require.ErrorIs(t, err, context.Canceled)
}

func TestFindDocumentsWaitsWithoutAConnection(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t, func(cfg *pgxpool.Config) { cfg.MaxConns = 5 })
	storeSearched(t, c, searchedDocument{id: numberedID(1), metadata: `{"a":true}`})
	search := domain.DocumentSearch{Conditions: []domain.MetadataCondition{equals("a", true)}, Limit: 1}
	for range cap(c.broadSearches) {
		require.True(t, c.broadSearches.tryTake())
	}
	begins := c.Pool.Stat().AcquireCount()
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := c.FindDocuments(short, search)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, begins, c.Pool.Stat().AcquireCount(), "a search that waits takes no connection")
	c.broadSearches.giveBack()
	found, err := c.FindDocuments(t.Context(), search)
	require.NoError(t, err)
	require.Equal(t, 1, found.Total)
	require.Len(t, c.broadSearches, cap(c.broadSearches)-1, "a finished search gives its place back")
	require.Zero(t, c.Pool.Stat().AcquiredConns())
	c.broadSearches.giveBack()

	holder, err := otherConnection(t, c).Pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = holder.Exec(t.Context(), `LOCK TABLE documents IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)
	running := make(chan error, 1)
	go func() {
		_, findErr := c.FindDocuments(t.Context(), search)
		running <- findErr
	}()
	require.Eventually(t, func() bool { return c.Pool.Stat().AcquiredConns() == 1 }, 10*time.Second, 5*time.Millisecond)
	require.Len(t, c.broadSearches, 1, "a search keeps its place while it runs")
	require.NoError(t, holder.Rollback(t.Context()))
	require.NoError(t, <-running)
	require.Empty(t, c.broadSearches)
}

func TestFindDocumentsLeavesTheSettingsOfTheConnection(t *testing.T) {
	parallelDatabaseTest(t)
	c := jobsDatabase(t, func(cfg *pgxpool.Config) { cfg.MaxConns = 1 })
	const settings = `SELECT concat_ws(' ', current_setting('transaction_isolation'), current_setting('transaction_read_only'), current_setting('plan_cache_mode'), current_setting('max_parallel_workers_per_gather'), current_setting('jit'))`
	var before, inside, after string
	require.NoError(t, c.Pool.QueryRow(t.Context(), settings).Scan(&before))
	tx, err := c.Pool.BeginTx(t.Context(), pgx.TxOptions{BeginQuery: beginDocumentSearchSQL})
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(t.Context(), settings).Scan(&inside))
	require.NoError(t, tx.Commit(t.Context()))
	require.Equal(t, "repeatable read on force_custom_plan 0 off", inside)
	_, err = c.FindDocuments(t.Context(), domain.DocumentSearch{Conditions: []domain.MetadataCondition{equals("a", true)}})
	require.NoError(t, err)
	require.NoError(t, c.Pool.QueryRow(t.Context(), settings).Scan(&after))
	require.Equal(t, before, after)
}
