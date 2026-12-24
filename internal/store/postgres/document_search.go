package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var _ domain.DocumentFinder = (*Client)(nil)

// beginDocumentSearchSQL opens the transaction of a document search: one snapshot, a plan of its own and no parallel
// workers, as for a search of chunks. Compiling the statement takes longer than it saves.
const beginDocumentSearchSQL = beginListedSearchSQL + `;
SET LOCAL jit = off`

// FindDocuments returns one page of the completed documents that satisfy every condition, and the numbers of the whole
// search. Both are read in one snapshot. A page with metadata ends early, as a page of the listing does.
func (c *Client) FindDocuments(ctx context.Context, search domain.DocumentSearch) (domain.FoundDocuments, error) {
	query, args, keys, err := documentSearchSQL(search)
	if err != nil {
		return domain.FoundDocuments{}, err
	}
	found, err := c.findDocuments(ctx, search, query, args, keys)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == sqlStateQueryCanceled && ctx.Err() == nil {
		// The statement_timeout of the connection ended the search before ctx.
		err = fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
	}
	return found, err
}

func (c *Client) findDocuments(ctx context.Context, search domain.DocumentSearch, query string, args []any, keys []string) (found domain.FoundDocuments, err error) {
	// No index covers the metadata, so every document of the collection and type is read.
	if err = c.broadSearches.take(ctx); err != nil {
		return domain.FoundDocuments{}, fmt.Errorf("postgres: find documents: %w", err)
	}
	defer c.broadSearches.giveBack()
	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{BeginQuery: beginDocumentSearchSQL})
	if err != nil {
		return domain.FoundDocuments{}, fmt.Errorf("postgres: begin document search: %w", err)
	}
	defer rollbackFencedWriterTx(ctx, tx)

	var missing []int
	var ids []string
	if err = tx.QueryRow(ctx, query, args...).Scan(&found.Total, &found.NotCompleted, &missing, &ids); err != nil {
		return domain.FoundDocuments{}, fmt.Errorf("postgres: find documents: %w", err)
	}
	for i, key := range keys {
		found.Missing = append(found.Missing, domain.MissingMetadata{Key: key, Documents: missing[i]})
	}
	// The statement looks for one document more than the page holds.
	page := ids[:min(len(ids), search.Limit)]
	if len(page) != 0 {
		lister := documentLister{pool: c.Pool}
		if search.IncludeMetadata {
			lister.includeMetadata, lister.metadataPageBytes = true, maxMetadataPageBytes
		}
		columns, columnsErr := lister.columns(ctx, tx)
		if columnsErr != nil {
			return domain.FoundDocuments{}, columnsErr
		}
		rows, pageErr := tx.Query(ctx, `SELECT `+columns+` FROM documents WHERE id=ANY($1::uuid[]) ORDER BY documents.id`, page)
		if pageErr != nil {
			return domain.FoundDocuments{}, fmt.Errorf("postgres: read found documents: %w", pageErr)
		}
		if found.Documents, err = lister.readPage(rows); err != nil {
			return domain.FoundDocuments{}, err
		}
		found.More = len(found.Documents) < len(ids)
	}
	return found, tx.Commit(ctx)
}

// documentSearchSQL counts the documents and lists the IDs of the page in one pass over the documents of the collection
// and type. Its columns are the matching completed documents, the matching ones in another status, the completed ones
// that miss each of keys, and the IDs, one more than the limit unless the search only counts.
func documentSearchSQL(search domain.DocumentSearch) (query string, args []any, keys []string, err error) {
	var labels strings.Builder
	for _, label := range []struct{ column, value string }{{"doc_type", search.DocType}, {"collection", search.Collection}} {
		if label.value != "" {
			args = append(args, label.value)
			fmt.Fprintf(&labels, " AND %s=$%d", label.column, len(args))
		}
	}
	predicates, args, err := appendMetadataPredicates(args, search.Conditions)
	if err != nil {
		return "", nil, nil, err
	}
	var columns, counts strings.Builder
	keys, paths, err := missingMetadataPaths(search.Conditions)
	if err != nil {
		return "", nil, nil, err
	}
	for i, key := range keys {
		types := make([]string, len(paths[key]))
		for j, path := range paths[key] {
			args = append(args, path)
			types[j] = fmt.Sprintf("d.metadata @? $%d::jsonpath", len(args))
		}
		fmt.Fprintf(&columns, ", (%s) AS comparable_%d", strings.Join(types, " AND "), i)
		if i != 0 {
			counts.WriteString(", ")
		}
		fmt.Fprintf(&counts, "count(*) FILTER (WHERE completed AND comparable_%d IS NOT TRUE)", i)
	}
	limit := search.Limit
	if limit > 0 {
		limit++
	}
	args = append(args, search.After, limit)
	// Each OFFSET 0 keeps PostgreSQL from merging a subquery into the one around it. The innermost one reads the metadata of
	// a document once, where every condition would otherwise fetch and unpack a long value again. The next one evaluates
	// each condition once for all numbers. The IDs are sorted outside of the aggregate, which would sort every document.
	return fmt.Sprintf(`SELECT total, not_completed, missing, ARRAY(SELECT page.id::text FROM unnest(ids) AS page(id) ORDER BY page.id LIMIT $%[5]d)
FROM (SELECT count(*) FILTER (WHERE completed AND matched) AS total, count(*) FILTER (WHERE NOT completed AND matched) AS not_completed, ARRAY[%[1]s] AS missing,
array_agg(id) FILTER (WHERE completed AND matched AND $%[5]d>0 AND ($%[4]d='' OR id>NULLIF($%[4]d,'')::uuid)) AS ids
FROM (SELECT d.id, d.status='completed' AS completed, (true%[2]s) AS matched%[3]s
FROM (SELECT id, status, metadata #> '{}' AS metadata FROM documents WHERE status<>'deleting'%[6]s OFFSET 0) d OFFSET 0) found) numbers`,
		counts.String(), predicates, columns.String(), len(args)-1, len(args), labels.String()), args, keys, nil
}

// missingMetadataPaths returns the keys of the conditions in their order, and for each key the paths that a document has
// to satisfy so that every condition on the key has a value to compare with. A path looks into lists as deep as a
// condition does.
func missingMetadataPaths(conditions []domain.MetadataCondition) (keys []string, paths map[string][]string, err error) {
	paths = make(map[string][]string, len(conditions))
	for _, condition := range conditions {
		if !slices.Contains(keys, condition.Key) {
			keys = append(keys, condition.Key)
		}
		values, isList := condition.Value.([]any)
		if !isList {
			values = []any{condition.Value}
		}
		var types []string
		for _, value := range values {
			kind := `@.type() == "string"`
			switch value.(type) {
			case json.Number:
				kind = `@.type() == "number"`
			case bool:
				kind = `@.type() == "boolean"`
			}
			if !slices.Contains(types, kind) {
				types = append(types, kind)
			}
		}
		slices.Sort(types)
		key, keyErr := metadataLiteral(condition.Key)
		if keyErr != nil {
			return nil, nil, keyErr
		}
		path := "$." + key + "[*] ? (" + strings.Join(types, " || ") + ")"
		if !slices.Contains(paths[condition.Key], path) {
			paths[condition.Key] = append(paths[condition.Key], path)
		}
	}
	return keys, paths, nil
}
