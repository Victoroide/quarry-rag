package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	// looseScanAge is how long a stored file can wait for the acceptance of its document.
	looseScanAge = `interval '15 minutes'`
	// removedScanAge is how long a removed file counts toward the limit of the bytes.
	removedScanAge = `interval '1 hour'`
)

// UseStoredScans makes this client claim the scans whose files are in PostgreSQL. It fails when the login lacks a right on
// their tables.
func (c *Client) UseStoredScans(ctx context.Context) error {
	var allowed bool
	err := c.Pool.QueryRow(ctx, `SELECT bool_and(has_table_privilege(name,needed)) FROM (VALUES
		('waiting_scans','SELECT'),('waiting_scans','INSERT'),('waiting_scans','UPDATE'),('waiting_scans','DELETE'),
		('removed_scans','SELECT'),('removed_scans','DELETE')) rights(name,needed)`).Scan(&allowed)
	if err != nil {
		return fmt.Errorf("postgres: check the rights on waiting_scans: %w", err)
	}
	if !allowed {
		return errors.New("postgres: the database login needs SELECT, INSERT, UPDATE and DELETE on waiting_scans, and SELECT and DELETE on removed_scans")
	}
	c.storedScans.Store(true)
	return nil
}

// KeepScan stores the file of a scan in a transaction of its own, before its document is accepted.
func (c *Client) KeepScan(ctx context.Context, tenant string, pages int, file []byte) (string, error) {
	var owner any
	if tenant != "" {
		parsed, err := uuid.Parse(tenant)
		if err != nil {
			return "", errors.New("postgres: keep a scan: the tenant is not a UUID")
		}
		owner = [16]byte(parsed)
	}
	id := uuid.New()
	_, err := c.Pool.CopyFrom(ctx, pgx.Identifier{"waiting_scans"}, []string{"id", "tenant_id", "pages", "content"},
		pgx.CopyFromRows([][]any{{[16]byte(id), owner, int32(pages), file}})) // #nosec G115 -- The table allows at most 1,000 pages.
	if err != nil {
		return "", fmt.Errorf("postgres: keep a scan: %w", err)
	}
	return id.String(), nil
}

// DropScan removes a stored file that no document took.
func (c *Client) DropScan(ctx context.Context, id string) error {
	if _, err := c.Pool.Exec(ctx, `DELETE FROM waiting_scans WHERE id=$1 AND document_id IS NULL`, id); err != nil {
		return fmt.Errorf("postgres: drop a scan: %w", err)
	}
	return nil
}

// CleanScans removes files that no document took for 15 minutes, and the sizes that no longer count. A client that does not
// keep scans removes what another one left, when its login has the rights.
func (c *Client) CleanScans(ctx context.Context) error {
	if !c.storedScans.Load() {
		var allowed bool
		if err := c.Pool.QueryRow(ctx, `SELECT COALESCE(bool_and(has_table_privilege(to_regclass(name),needed)),FALSE) FROM (VALUES
			('waiting_scans','SELECT'),('waiting_scans','DELETE'),('removed_scans','SELECT'),('removed_scans','DELETE')) rights(name,needed)`).Scan(&allowed); err != nil {
			return fmt.Errorf("postgres: check the rights on waiting_scans: %w", err)
		}
		if !allowed {
			return nil
		}
	}
	for _, statement := range []string{
		`DELETE FROM waiting_scans WHERE document_id IS NULL AND stored_at<clock_timestamp()-` + looseScanAge,
		`DELETE FROM removed_scans WHERE removed_at<clock_timestamp()-` + removedScanAge,
	} {
		if _, err := c.Pool.Exec(ctx, statement); err != nil {
			return fmt.Errorf("postgres: clean scans: %w", err)
		}
	}
	return nil
}

// WaitingScan returns the file of a scan and its number of pages to the attempt that holds the lease, and notes that the
// scan began.
func (c *Client) WaitingScan(ctx context.Context, job domain.Job) (file []byte, pages int, err error) {
	if job.Incarnation == "" || job.LeaseToken == "" {
		return nil, 0, domain.ErrJobNotOwned
	}
	args := []any{string(job.Document.ID), job.LeaseOwner, job.Attempts, job.LeaseToken, job.Incarnation}
	const live = jobLive + ` AND EXISTS(SELECT 1 FROM documents d WHERE d.id=$1 AND COALESCE(d.incarnation,d.id)=$5)`
	err = c.Pool.QueryRow(ctx, `UPDATE waiting_scans SET started_at=clock_timestamp()
		WHERE document_id=(SELECT document_id FROM ingest_jobs WHERE `+live+`) RETURNING content,pages`, args...).Scan(&file, &pages)
	if errors.Is(err, pgx.ErrNoRows) {
		var owned bool
		if err = c.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ingest_jobs WHERE `+live+`)`, args...).Scan(&owned); err == nil {
			if owned {
				return nil, 0, domain.Permanent(domain.ErrScanMissing)
			}
			return nil, 0, domain.ErrJobNotOwned
		}
	}
	if err != nil {
		return nil, 0, fmt.Errorf("postgres: read a waiting scan: %w", err)
	}
	return file, pages, nil
}

// readableScan is the condition for a scan whose file the text detection of this client can read. A scan without any file
// is left to the replicas that read files from PostgreSQL, whose attempt then reports it.
func (c *Client) readableScan() string {
	if c.storedScans.Load() {
		return `(candidate.s3_key IS NULL OR EXISTS(SELECT 1 FROM waiting_scans stored WHERE stored.document_id=ready.document_id))`
	}
	return `candidate.s3_key IS NOT NULL`
}

// scanOrder takes the tenant whose last scan began longest ago, and then its oldest scan.
const scanOrder = `(SELECT max(begun.started_at) FROM (
			SELECT tenant_id,started_at FROM waiting_scans UNION ALL
			SELECT tenant_id,started_at FROM removed_scans WHERE removed_at>=clock_timestamp()-` + removedScanAge + `
		) begun WHERE begun.tenant_id=(SELECT own.tenant_id FROM waiting_scans own WHERE own.document_id=ready.document_id)) NULLS FIRST,ready.created_at`

// admitScan decides under the admission lock whether a document can be queued that has a file here or needs one. id is the
// failed document that is tried again, or empty for a new one. The outcome is AcceptAccepted when nothing speaks against it.
// link then says that the document takes the stored file.
func admitScan(ctx context.Context, tx pgx.Tx, req domain.AcceptRequest, id string) (outcome domain.AcceptOutcome, link bool, err error) {
	if id != "" {
		var waits, inBucket bool
		if stateErr := tx.QueryRow(ctx, `SELECT text_source='ocr_pending',s3_key IS NOT NULL FROM documents WHERE id=$1`, id).Scan(&waits, &inBucket); stateErr != nil {
			return domain.AcceptConflict, false, stateErr
		}
		if !waits {
			return domain.AcceptAccepted, false, nil
		}
		if req.Scan == nil && !inBucket {
			return domain.AcceptOCRUnavailable, false, nil
		}
	}
	if req.Scan == nil {
		return domain.AcceptAccepted, false, nil
	}
	tenant := ""
	if req.Owner != nil {
		tenant = req.Owner.Principal.TenantID
	}
	room, err := roomForScan(ctx, tx, *req.Scan, tenant)
	switch {
	case err != nil:
		return domain.AcceptConflict, false, err
	case !room:
		return domain.AcceptQueueFull, false, nil
	case req.Scan.ID == "":
		return domain.AcceptNeedsSource, false, nil
	}
	return domain.AcceptAccepted, true, nil
}

// roomForScan compares the files of all others, and of the tenant, with the limits. Before the file is stored, every file
// counts. After that, files that never had a document count only when they were stored earlier, or removed before the file
// was stored. So of uploads at the same moment the first ones get in, also when a later one was refused and removed already.
func roomForScan(ctx context.Context, tx pgx.Tx, scan domain.WaitingScan, tenant string) (bool, error) {
	var all, own domain.ScanLimits
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE waits),COALESCE(sum(size),0)::bigint,
			count(*) FILTER (WHERE waits AND tenant_id=NULLIF($2,'')::uuid),COALESCE(sum(size) FILTER (WHERE tenant_id=NULLIF($2,'')::uuid),0)::bigint
		FROM (SELECT TRUE AS waits,tenant_id,octet_length(content)::bigint AS size FROM waiting_scans WHERE $1='' OR id<>NULLIF($1,'')::uuid
				AND (document_id IS NOT NULL OR (stored_at,id)<(SELECT own.stored_at,own.id FROM waiting_scans own WHERE own.id=NULLIF($1,'')::uuid))
			UNION ALL SELECT FALSE,tenant_id,size FROM removed_scans WHERE removed_at>=clock_timestamp()-`+removedScanAge+`
				AND ($1='' OR accepted OR removed_at<(SELECT own.stored_at FROM waiting_scans own WHERE own.id=NULLIF($1,'')::uuid))) used`,
		scan.ID, tenant).Scan(&all.Files, &all.Bytes, &own.Files, &own.Bytes)
	if err != nil {
		return false, err
	}
	fits := func(used, limit domain.ScanLimits) bool {
		return used.Files < limit.Files && scan.Size <= limit.Bytes-used.Bytes
	}
	return fits(all, scan.Limits) && (tenant == "" || fits(own, scan.Limits.Tenant())), nil
}

// linkScan gives the stored file to its queued document. It reports false when the file is no longer there.
func linkScan(ctx context.Context, tx pgx.Tx, scan domain.WaitingScan, id string) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE waiting_scans SET document_id=$2 WHERE id=$1 AND document_id IS NULL AND octet_length(content)=$3`, scan.ID, id, scan.Size)
	return err == nil && tag.RowsAffected() == 1, err
}
