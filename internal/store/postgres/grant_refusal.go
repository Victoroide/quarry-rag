package postgres

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	catalogRefusedInput  = "QG001"
	catalogStaleRevision = "QG003"
	catalogOpenSchema    = "QG005"
)

// grantGroupRules lists the entry groups so that each entry depends only on
// stored state and on earlier groups. The rule tells the operator what to
// compare when the catalog refuses an entry of the group.
var grantGroupRules = []struct{ group, rule string }{
	{"tenants", ""}, // no well-formed tenant conflicts with stored state
	{"principals", "its tenant must be in the catalog or in this batch, and a principal_id keeps its tenant, issuer and subject"},
	{"collections", "its tenant must be in the catalog or in this batch"},
	{"create_permissions", "its principal and collection must be in the catalog or in this batch, under the same tenant"},
	{"assignments", "its enabled principal and its collection must be in the catalog or in this batch, collection and source_version must match a new source snapshot, and the document must be neither owned by nor reserved for another principal"},
	{"reservations", "its enabled principal and its collection must be in the catalog or in this batch, and document_id must be unused"},
	{"grants", "its principal and the assigned document must belong to its tenant, incarnation must be the current one of that document, and can_download needs can_read"},
}

// catalogRefusal is a refusal of the grant catalog with the detail that its
// fixed message leaves out.
type catalogRefusal struct {
	message string
	err     error
}

func (r *catalogRefusal) Error() string { return r.message }

func (r *catalogRefusal) Unwrap() error { return r.err }

// refusalMessage returns the text an operator sees for a refusal.
func refusalMessage(err error, postgresErr *pgconn.PgError) string {
	var refusal *catalogRefusal
	if errors.As(err, &refusal) {
		return refusal.message
	}
	return postgresErr.Message
}

// callCatalog runs one operator entry point. A refusal ends only the call, so
// explain can read the state that caused it in the same transaction. Without
// an explanation the refusal stays as the catalog raised it.
func callCatalog(ctx context.Context, tx pgx.Tx, call func() error, explain func(context.Context, pgx.Tx, *pgconn.PgError) string) error {
	err := inCatalogSavepoint(ctx, tx, call)
	var refused *pgconn.PgError
	if !errors.As(err, &refused) {
		return err
	}
	if message := explain(ctx, tx, refused); message != "" {
		return &catalogRefusal{message: message, err: err}
	}
	return err
}

// inCatalogSavepoint keeps the transaction usable when PostgreSQL refuses call.
func inCatalogSavepoint(ctx context.Context, tx pgx.Tx, call func() error) error {
	if _, err := tx.Exec(ctx, `SAVEPOINT grant_catalog_call`); err != nil {
		return err
	}
	callErr := call()
	end := `RELEASE SAVEPOINT grant_catalog_call`
	if callErr != nil {
		end = `ROLLBACK TO SAVEPOINT grant_catalog_call; ` + end
	}
	_, err := tx.Exec(ctx, end)
	return errors.Join(callErr, err)
}

func importCatalogBatch(ctx context.Context, tx pgx.Tx, raw string, dryRun bool, result *GrantImportResult) error {
	return tx.QueryRow(ctx, `SELECT resulting_revision, replayed FROM grant_catalog_import_batch($1,$2)`, raw, dryRun).
		Scan(&result.Revision, &result.Replayed)
}

func (b GrantBatch) explainRefusal(ctx context.Context, tx pgx.Tx, refused *pgconn.PgError) string {
	switch refused.Code {
	case catalogRefusedInput:
		return b.explainEntry(ctx, tx)
	case catalogStaleRevision:
		return b.explainRevision(ctx, tx)
	default:
		return explainSchema(ctx, tx, refused)
	}
}

// explainEntry finds the first entry the catalog refuses. It previews growing
// parts of the batch, which write nothing. In the order of grantGroupRules a
// later entry never makes an earlier one valid, so a binary search finds it.
func (b GrantBatch) explainEntry(ctx context.Context, tx pgx.Tx) string {
	var batch map[string]jsontext.Value
	if json.Unmarshal([]byte(b.raw), &batch) != nil {
		return ""
	}
	groups := make([][]jsontext.Value, len(grantGroupRules))
	total := 0
	for i, known := range grantGroupRules {
		if body, ok := batch[known.group]; ok && json.Unmarshal(body, &groups[i]) != nil {
			return ""
		}
		total += len(groups[i])
	}
	// preview reports how the catalog refuses the first count entries.
	preview := func(count int) (refusal string, ok bool) {
		part := map[string]any{"batch_id": batch["batch_id"], "expected_revision": batch["expected_revision"]}
		for i, known := range grantGroupRules {
			if take := min(count, len(groups[i])); take > 0 {
				part[known.group] = groups[i][:take]
				count -= take
			}
		}
		raw, err := json.Marshal(part)
		if err != nil {
			return "", false
		}
		err = inCatalogSavepoint(ctx, tx, func() error {
			return importCatalogBatch(ctx, tx, string(raw), true, new(GrantImportResult))
		})
		var refused *pgconn.PgError
		if errors.As(err, &refused) && refused.Code == catalogRefusedInput {
			return refused.Message, true
		}
		return "", err == nil
	}
	message, ok := preview(total)
	if !ok || message == "" {
		return ""
	}
	accepted, first := 0, total
	for first-accepted > 1 {
		middle := accepted + (first-accepted)/2
		refusal, ok := preview(middle)
		if !ok {
			return ""
		}
		if refusal == "" {
			accepted = middle
		} else {
			first, message = middle, refusal
		}
	}
	for i, known := range grantGroupRules {
		if first > len(groups[i]) {
			first -= len(groups[i])
			continue
		}
		if message == "invalid or conflicting "+known.group+" entry" {
			return fmt.Sprintf("%s %d: %s", message, first, known.rule)
		}
		if message == "duplicate batch target" {
			return fmt.Sprintf("%s: %s entry %d names the same document, or the same issuer and subject, as an earlier entry", message, known.group, first)
		}
		return fmt.Sprintf("%s: %s entry %d", message, known.group, first)
	}
	return ""
}

func (b GrantBatch) explainRevision(ctx context.Context, tx pgx.Tx) string {
	var batch struct {
		Expected int64 `json:"expected_revision"`
	}
	var current int64
	if json.Unmarshal([]byte(b.raw), &batch) != nil || inCatalogSavepoint(ctx, tx, func() error {
		return tx.QueryRow(ctx, `SELECT revision FROM grant_catalog_policy_revision`).Scan(&current)
	}) != nil || current == batch.Expected {
		return ""
	}
	return fmt.Sprintf("stale revision: expected_revision is %d and the current revision is %d; take new source snapshots and prepare a new batch for the current revision", batch.Expected, current)
}

// explainSchema names the commands that leave CREATE on the catalog schema to
// the owner of the catalog.
func explainSchema(ctx context.Context, tx pgx.Tx, refused *pgconn.PgError) string {
	if refused.Code != catalogOpenSchema {
		return ""
	}
	var schema, catalogOwner string
	var ownerIsGrantee bool
	var others *string
	if inCatalogSavepoint(ctx, tx, func() error {
		return tx.QueryRow(ctx, `SELECT quote_ident(n.nspname), quote_ident(pg_get_userbyid(c.relowner)),
			bool_or(acl.grantee = c.relowner),
			string_agg(CASE acl.grantee WHEN 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(acl.grantee)) END, ', ' ORDER BY acl.grantee)
				FILTER (WHERE acl.grantee <> c.relowner)
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			CROSS JOIN LATERAL aclexplode(coalesce(n.nspacl, acldefault('n', n.nspowner))) acl
			WHERE c.oid = to_regclass('grant_catalog_policy_revision')
			  AND acl.privilege_type = 'CREATE' AND acl.grantee <> n.nspowner
			GROUP BY n.nspname, c.relowner`).Scan(&schema, &catalogOwner, &ownerIsGrantee, &others)
	}) != nil {
		return ""
	}
	role := "the schema owner"
	var commands []string
	if others != nil {
		commands = append(commands, fmt.Sprintf("REVOKE CREATE ON SCHEMA %s FROM %s", schema, *others))
	}
	if ownerIsGrantee {
		// The change of owner comes last: after it, an administrator without
		// superuser rights can no longer revoke.
		role = "a database administrator"
		commands = append(commands, fmt.Sprintf("ALTER SCHEMA %s OWNER TO %s", schema, catalogOwner))
	}
	return fmt.Sprintf("%s: as %s run %s", refused.Message, role, strings.Join(commands, "; "))
}

// grantBatchSyntaxError names the position of a JSON error. The decoder's own
// text can repeat parts of the batch, so it is left out.
func grantBatchSyntaxError(payload []byte, err error) error {
	var syntax *jsontext.SyntacticError
	if !errors.As(err, &syntax) {
		return errors.New("invalid grant batch JSON: the batch must be one object")
	}
	before := payload[:min(max(syntax.ByteOffset, 0), int64(len(payload)))]
	line := bytes.Count(before, []byte("\n")) + 1
	column := utf8.RuneCount(before[bytes.LastIndexByte(before, '\n')+1:]) + 1
	var reason string
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		reason = ": the input ends too early"
	case errors.Is(err, jsontext.ErrDuplicateName):
		reason = ": the field appears twice"
	}
	return fmt.Errorf("invalid grant batch JSON at line %d, column %d%s", line, column, reason)
}
