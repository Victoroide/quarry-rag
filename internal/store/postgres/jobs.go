package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/logctx"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// AcceptDocument atomically reserves document identity and queues ingestion.
func (c *Client) AcceptDocument(ctx context.Context, req domain.AcceptRequest) (domain.AcceptResult, error) {
	if req.ContentDedup == "" {
		req.ContentDedup = domain.ContentDedupCollection
	}
	if req.PDF != nil {
		if err := validatePDFAdmission(req); err != nil {
			return domain.AcceptResult{}, err
		}
	}
	if err := validateOwnedRequest(req, false); err != nil {
		return domain.AcceptResult{}, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		result, err := c.acceptDocument(ctx, req, false, false)
		var pgErr *pgconn.PgError
		if attempt == 0 && errors.As(err, &pgErr) && pgErr.Code == "23505" {
			continue
		}
		if err != nil {
			return result, fmt.Errorf("postgres: accept document: %w", err)
		}
		return result, nil
	}
	return domain.AcceptResult{}, errors.New("postgres: acceptance retry exhausted")
}

// AcceptExistingPDF resolves a UUID or a shared original without admitting a new document.
func (c *Client) AcceptExistingPDF(ctx context.Context, req domain.AcceptRequest, includeLegacy bool) (domain.AcceptResult, error) {
	if err := validateOwnedRequest(req, true); err != nil {
		return domain.AcceptResult{}, err
	}
	if !req.CallerSupplied && (req.ContentDedup != domain.ContentDedupCollection || !includeLegacy) {
		return domain.AcceptResult{}, errors.New("postgres: anonymous PDF lookup requires collection deduplication in mixed mode")
	}
	return c.acceptDocument(ctx, req, true, includeLegacy)
}

func identityFingerprint(policy domain.ContentDedup, id domain.DocumentID, fingerprint string) string {
	if policy == domain.ContentDedupOff {
		return chunker.Fingerprint("quarry.document.v1\x00" + string(id) + "\x00" + fingerprint)
	}
	return fingerprint
}

// admissionPart gives the admission of documents one of eight pooled connections.
// ingestAdmissionLock admits one document at a time in the whole database, so more
// connections would only wait for it.
const admissionPart = 8

func (c *Client) acceptDocument(ctx context.Context, req domain.AcceptRequest, existingPDFOnly, includeLegacy bool) (domain.AcceptResult, error) {
	result := domain.AcceptResult{DocumentID: req.Document.ID}
	if req.SourceUpload != nil && req.Document.S3Key == nil {
		return result, errors.New("source upload link requires an object key")
	}
	if err := c.admissions.take(ctx); err != nil {
		return result, err
	}
	defer c.admissions.giveBack()
	// Reads after the advisory lock wait must see the previous holder's commit.
	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return result, err
	}
	defer rollbackIngestTx(ctx, tx)
	// Serialize admission so concurrent requests cannot overfill the durable queue.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, ingestAdmissionLock); err != nil {
		return result, err
	}
	if gateErr := c.gateWriter(ctx, tx); gateErr != nil {
		if errors.Is(gateErr, domain.ErrWritersFrozen) {
			result.Outcome = domain.AcceptFrozen
			return result, nil
		}
		return result, gateErr
	}
	if req.EvaluationReceipt != "" {
		if req.EvaluationVectorIdentity == "" {
			return result, errors.New("evaluation fixture vector store is unspecified")
		}
		if lockErr := lockFixtureDocument(ctx, tx, string(req.Document.ID)); lockErr != nil {
			return result, lockErr
		}
		var reserved bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM evaluation_fixtures WHERE document_id=$1)`, string(req.Document.ID)).Scan(&reserved)
		if err != nil {
			return result, err
		}
		if reserved {
			result.Outcome = domain.AcceptConflict
			return result, nil
		}
	}
	var id, state string
	owned := req.Owner != nil
	if !owned && c.configuredAuthzMode() == "grants" {
		return result, errors.New("postgres: grants mode requires an owner binding")
	}
	var ownedTarget domain.OwnedTarget
	if owned {
		if ownedTarget, err = authorizeOwnedAcceptance(ctx, tx, req); err != nil {
			return result, err
		}
		if !time.Now().Before(req.Owner.ValidUntil) {
			result.Outcome = domain.AcceptUnauthorized
			return result, nil
		}
		switch ownedTarget.Decision {
		case domain.OwnedForbidden:
			result.Outcome = domain.AcceptForbidden
			return result, nil
		case domain.OwnedNotFound:
			result.Outcome = domain.AcceptNotFound
			return result, nil
		}
		result.Incarnation = req.Owner.Incarnation
	}
	if req.CallerSupplied && (!owned || ownedTarget.Decision == domain.OwnedExisting) {
		var fingerprint *string
		var content, collection string
		var policy domain.ContentDedup
		lookup, lookupArgs := `SELECT status,fingerprint,content,collection,content_dedup FROM documents WHERE id=$1 FOR NO KEY UPDATE`, []any{string(req.Document.ID)}
		if owned {
			lookup = `SELECT status,fingerprint,content,collection,content_dedup FROM documents WHERE id=$1 AND COALESCE(incarnation,id)=$2::uuid FOR NO KEY UPDATE`
			lookupArgs = append(lookupArgs, req.Owner.Incarnation)
		}
		err = tx.QueryRow(ctx, lookup, lookupArgs...).Scan(&state, &fingerprint, &content, &collection, &policy)
		if errors.Is(err, pgx.ErrNoRows) && owned {
			// Deleted or replaced since the permission check.
			result.Outcome = domain.AcceptNotFound
			return result, nil
		}
		if err == nil {
			if req.EvaluationReceipt != "" || collection != req.Collection {
				result.Outcome = domain.AcceptConflict
				return result, nil
			}
			if state == "deleting" {
				result.Outcome = domain.AcceptDeletionConflict
				return result, nil
			}
			if fingerprint == nil {
				legacy := chunker.ScopedFingerprint(collection, content)
				fingerprint = &legacy
			}
			matches := *fingerprint == identityFingerprint(policy, req.Document.ID, req.Fingerprint)
			if existingPDFOnly {
				result.Outcome, err = matchExistingPDF(ctx, tx, req, policy, *fingerprint, includeLegacy)
				if err != nil || result.Outcome != domain.AcceptAccepted {
					return result, err
				}
				matches = true
			} else if !matches && req.PDF != nil {
				var needsParserText bool
				matches, needsParserText, err = matchesLegacyPDF(ctx, tx, req, policy, *fingerprint)
				if err != nil {
					return result, err
				}
				if !matches && needsParserText {
					// Release the transaction before the caller extracts the parser identity.
					result.Outcome = domain.AcceptNeedsPDFText
					return result, nil
				}
			}
			if !matches {
				result.Outcome = domain.AcceptConflict
				return result, nil
			}
			id = string(req.Document.ID)
		}
	} else if !owned && req.ContentDedup == domain.ContentDedupCollection {
		id, state, err = findSharedDocument(ctx, tx, req, existingPDFOnly)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result, err
	}
	if id != "" {
		ending, endErr := c.localDeletionOpen(ctx, tx, id)
		if endErr != nil {
			return result, endErr
		}
		if ending && req.CallerSupplied {
			result.DocumentID, result.Outcome = domain.DocumentID(id), domain.AcceptDeletionConflict
			return result, nil
		}
		if ending {
			// The caller named no ID, and shared content must not match a document
			// that is going away. Another copy can take its place.
			going := id
			id, state, err = findStoredCopy(ctx, tx, req, existingPDFOnly)
			if errors.Is(err, pgx.ErrNoRows) {
				// Only now, because the search can wait for a copy that is being completed. That completion
				// writes the entry too, and it would wait for the end of this deletion.
				_, err = tx.Exec(ctx, `DELETE FROM document_fingerprints WHERE document_id=$1`, going)
			}
			if err != nil {
				return result, err
			}
		}
	}
	if existingPDFOnly && id == "" {
		result.Outcome = domain.AcceptNeedsSource
		return result, nil
	}
	if id == "" && req.TryLegacyPDFText && !req.CallerSupplied && req.ContentDedup == domain.ContentDedupCollection && req.PDF != nil && req.PDF.Coverage == domain.PDFComplete {
		result.Outcome = domain.AcceptNeedsPDFText
		return result, nil
	}
	if id != "" {
		result.DocumentID = domain.DocumentID(id)
		switch state {
		case "deleting":
			result.Outcome = domain.AcceptDeletionConflict
			return result, nil
		case "completed":
			result.Outcome = domain.AcceptDuplicate
			if owned {
				if auditErr := recordOwnedIngestAudit(ctx, tx, req, result.Outcome); auditErr != nil {
					return result, auditErr
				}
				return result, tx.Commit(ctx)
			}
			return result, nil
		case "processing":
			result.Outcome = domain.AcceptInProgress
			if owned {
				if auditErr := recordOwnedIngestAudit(ctx, tx, req, result.Outcome); auditErr != nil {
					return result, auditErr
				}
				return result, tx.Commit(ctx)
			}
			return result, nil
		case "failed":
			// Terminal failure removed the job, so a retry needs queue capacity.
		default:
			return result, fmt.Errorf("unexpected document status %q", state)
		}
	}
	var reopenPDF, rotateWindow bool
	var pdfProfile string
	if id != "" {
		var pdfCoverage domain.PDFCoverage
		var unusable, expired, intentExpired bool
		err = tx.QueryRow(ctx, `SELECT p.profile,p.coverage,octet_length(d.content)<$2,
			COALESCE(COALESCE(p.accepted_at,p.start_bound_at,p.started_at)+make_interval(secs=>$3)<=clock_timestamp(),FALSE),
			COALESCE(p.started_at+make_interval(secs=>$3)<=clock_timestamp(),FALSE)
			FROM document_pdf_extractions p JOIN documents d ON d.id=p.document_id WHERE d.id=$1`, id, domain.MinPDFTextBytes, domain.PDFOCRLifetime.Seconds()).Scan(&pdfProfile, &pdfCoverage, &unusable, &expired, &intentExpired)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return result, err
		}
		if err == nil && (req.PDF != nil || existingPDFOnly) {
			unusableCheckpoint := pdfCoverage == domain.PDFPartial && unusable
			reopenPDF = pdfCoverage == domain.PDFFailed || unusableCheckpoint
			if reopenPDF && !req.CallerSupplied {
				result.Outcome = domain.AcceptOCRRetryRequired
				return result, nil
			}
			if reopenPDF && (unusableCheckpoint || intentExpired) && !expired {
				result.Outcome = domain.AcceptOCRRetryAfterExpiry
				return result, nil
			}
			if req.OCRUnavailable && (reopenPDF || pdfProfile == domain.LayoutPDFProfile) {
				// Only a worker with OCR can run this job, so the document keeps its error.
				result.Outcome = domain.AcceptOCRUnavailable
				return result, nil
			}
			rotateWindow = expired
		}
	}

	// An unfinished or held deletion keeps its identity until it is released.
	var reserved bool
	if holdErr := tx.QueryRow(ctx, `SELECT document_deletion_reserved($1)`, string(req.Document.ID)).Scan(&reserved); holdErr != nil {
		return result, holdErr
	}
	if reserved {
		result.Outcome = domain.AcceptDeletionConflict
		return result, nil
	}

	var count int
	if countErr := tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM ingest_jobs LIMIT $1) q`, req.MaxPending).Scan(&count); countErr != nil {
		return result, countErr
	}
	full := count >= req.MaxPending
	if free := req.MaxPending - count; owned && !full && count >= free {
		if full, err = tenantHoldsJobs(ctx, tx, req.Owner.Principal.TenantID, free); err != nil {
			return result, err
		}
	}
	if full {
		result.Outcome = domain.AcceptQueueFull
		return result, nil
	}
	outcome, takesScan, err := admitScan(ctx, tx, req, id)
	if err != nil || outcome != domain.AcceptAccepted {
		result.Outcome = outcome
		return result, err
	}
	if id != "" {
		if reopenPDF {
			if requeueErr := requeuePDF(ctx, tx, id, pdfProfile, rotateWindow); requeueErr != nil {
				return result, requeueErr
			}
			if _, err = tx.Exec(ctx, `UPDATE documents SET status='processing',last_error=NULL,index_visibility=NULL,index_visibility_observed_at=NULL,updated_at=NOW() WHERE id=$1`, id); err != nil {
				return result, err
			}
		} else {
			if pdfProfile == domain.LayoutPDFProfile {
				if compatErr := requirePDFQueueCompatibility(ctx, tx, pdfProfile); compatErr != nil {
					return result, compatErr
				}
			}
			if _, err = tx.Exec(ctx, `UPDATE documents SET status='processing',last_error=NULL,index_visibility=NULL,index_visibility_observed_at=NULL,updated_at=NOW() WHERE id=$1`, id); err != nil {
				return result, err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO ingest_jobs(document_id,pdf_required) VALUES($1,$2) ON CONFLICT DO NOTHING`, id, pdfProfile == domain.LayoutPDFProfile); err != nil {
				return result, err
			}
		}
		if takesScan {
			if linked, linkErr := linkScan(ctx, tx, *req.Scan, id); linkErr != nil || !linked {
				result.Outcome = domain.AcceptUploadExpired
				return result, linkErr
			}
		}
		result.Outcome = domain.AcceptRequeued
		if owned {
			if auditErr := recordOwnedIngestAudit(ctx, tx, req, result.Outcome); auditErr != nil {
				return result, auditErr
			}
		}
		return result, tx.Commit(ctx)
	}
	if req.RequireSource && req.Document.S3Key == nil {
		result.Outcome = domain.AcceptNeedsSource
		return result, nil
	}
	metadata := req.Document.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["doc_type"] = req.DocType
	if req.DocType == "" {
		metadata["doc_type"] = domain.DefaultDocType
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return result, err
	}
	preview := []rune(req.Document.Content)
	if len(preview) > 120 {
		preview = preview[:120]
	}
	fingerprint := identityFingerprint(req.ContentDedup, req.Document.ID, req.Fingerprint)
	// A capable backend selects the tagged format only while it holds the
	// activation marker in share mode, through an owner-defined function that
	// needs no table privilege.
	scoped := false
	if req.SupportsScopedVectors && c.vectorDimensions.Load() == 0 {
		query := `SELECT document_deletion_active_shared()`
		if owned {
			query = `SELECT ` + c.metadataName(`grant_catalog_corpus_authz_mode()`) + ` = 'grants' OR document_deletion_active_shared()`
		}
		if err = tx.QueryRow(ctx, query).Scan(&scoped); err != nil {
			return result, fmt.Errorf("postgres: read deletion mode: %w", err)
		}
	}
	insert := `INSERT INTO documents(id,content,content_preview,metadata,chunk_count,
		file_name,file_type,s3_key,doc_type,status,fingerprint,collection,content_dedup,scoped_vectors,text_extraction_version)
		VALUES($1,$2,$3,$4,0,$5,$6,$7,$8,'processing',$9,$10,$11,$12,$13)`
	args := []any{string(req.Document.ID), req.Document.Content, string(preview), encoded, req.Document.FileName, req.Document.FileType, req.Document.S3Key, metadata["doc_type"], fingerprint, req.Collection, req.ContentDedup, scoped, c.textExtractionVersion(req.Document)}
	if owned {
		insert = `INSERT INTO documents(id,content,content_preview,metadata,chunk_count,
		file_name,file_type,s3_key,doc_type,status,fingerprint,collection,content_dedup,scoped_vectors,text_extraction_version,incarnation)
		VALUES($1,$2,$3,$4,0,$5,$6,$7,$8,'processing',$9,$10,$11,$12,$13,$14::uuid)`
		args = append(args, req.Owner.Incarnation)
	}
	if req.EvaluationReceipt == "" {
		_, err = tx.Exec(ctx, insert, args...)
	} else {
		err = tx.QueryRow(ctx, insert+` RETURNING incarnation::text`, args...).Scan(&result.Incarnation)
	}
	if err != nil {
		return result, err
	}
	if req.EvaluationReceipt != "" {
		if _, err = tx.Exec(ctx, `INSERT INTO evaluation_fixtures(document_id, receipt, incarnation, active_document_id, vector_identity)
			VALUES($1,$2,$3,$1,$4)`, string(req.Document.ID), req.EvaluationReceipt, result.Incarnation, req.EvaluationVectorIdentity); err != nil {
			return result, err
		}
	}
	if req.Document.TextSource == "ocr_pending" {
		if _, err = tx.Exec(ctx, `UPDATE documents SET text_source='ocr_pending' WHERE id=$1`, string(req.Document.ID)); err != nil {
			return result, err
		}
	}
	if req.ContentDedup == domain.ContentDedupCollection {
		query := `INSERT INTO document_fingerprints(fingerprint,document_id) VALUES($1,$2)`
		if req.CallerSupplied {
			query += ` ON CONFLICT(fingerprint) DO NOTHING`
		}
		if _, err = tx.Exec(ctx, query, fingerprint, string(req.Document.ID)); err != nil {
			return result, err
		}
	}
	if req.PDF != nil {
		err = c.insertPDFJob(ctx, tx, req)
	} else {
		_, err = tx.Exec(ctx, `INSERT INTO ingest_jobs(document_id) VALUES($1)`, string(req.Document.ID))
	}
	if err != nil {
		return result, err
	}
	if takesScan {
		if linked, linkErr := linkScan(ctx, tx, *req.Scan, string(req.Document.ID)); linkErr != nil || !linked {
			result.Outcome = domain.AcceptUploadExpired
			return result, linkErr
		}
	}
	if owned {
		bound, bindErr := bindAcceptedDocument(ctx, tx, req, req.CallerSupplied)
		if bindErr != nil {
			return result, bindErr
		}
		if !bound {
			result.Outcome = domain.AcceptForbidden
			return result, nil
		}
	}
	if req.SourceUpload != nil {
		// Cleanup claims a staged upload under a row lock, so exactly one of
		// the claim and this adoption succeeds.
		tag, linkErr := tx.Exec(ctx, `UPDATE source_uploads SET state='linked',linked_document_id=$2,linked_at=NOW(),acknowledged_at=COALESCE(acknowledged_at,NOW()),version_id=COALESCE(NULLIF($5,''),version_id)
			WHERE id=$1 AND state='staged' AND document_id=$2 AND collection=$3 AND object_key=$4`,
			req.SourceUpload.ID, string(req.Document.ID), req.Collection, *req.Document.S3Key, req.SourceUpload.VersionID)
		if linkErr != nil {
			return result, linkErr
		}
		if tag.RowsAffected() != 1 {
			result.Outcome = domain.AcceptUploadExpired
			return result, nil
		}
	}
	result.Outcome = domain.AcceptAccepted
	if owned {
		if auditErr := recordOwnedIngestAudit(ctx, tx, req, result.Outcome); auditErr != nil {
			return result, auditErr
		}
	}
	return result, tx.Commit(ctx)
}

// tenantHoldsJobs reports whether the queue has at least limit jobs of the tenant.
func tenantHoldsJobs(ctx context.Context, tx pgx.Tx, tenant string, limit int) (bool, error) {
	var count int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM ingest_jobs j JOIN documents d ON d.id=j.document_id
		WHERE d.grant_catalog_assigned AND `+documentTenantSQL+`=$1::uuid::text LIMIT $2) q`, tenant, limit).Scan(&count)
	return count >= limit, err
}

func recordOwnedIngestAudit(ctx context.Context, tx pgx.Tx, req domain.AcceptRequest, outcome domain.AcceptOutcome) error {
	reason := "accepted"
	switch outcome {
	case domain.AcceptDuplicate:
		reason = "already_ingested"
	case domain.AcceptInProgress:
		reason = "in_progress"
	case domain.AcceptRequeued:
		reason = "requeued"
	}
	return recordSecurityAuditTx(ctx, tx, domain.SecurityAuditEvent{
		RequestID:   logctx.RequestID(ctx),
		TenantID:    req.Owner.Principal.TenantID,
		PrincipalID: req.Owner.Principal.ID,
		Action:      "ingest",
		Outcome:     "allow",
		Reason:      reason,
		DocumentID:  string(req.Document.ID),
		Incarnation: req.Owner.Incarnation,
	})
}

// Every claim sets pdf_claim_attempt, with or without OCR. It tells the database that this
// binary reads pdf_required and leaves the jobs it cannot run. Binaries from before migration
// 015 do not set it, so the database refuses their claims while such a job is queued.
const claimJobUpdateHeader = `WITH claimed AS (
	UPDATE ingest_jobs j SET state='running',attempts=j.attempts+1,lease_owner=$1,lease_until=clock_timestamp()+make_interval(secs=>$2),
		pdf_claim_attempt=j.attempts+1`

const claimJobSetLayout = `,
		layout_claim_attempt=CASE WHEN $4 AND EXISTS(
			SELECT 1 FROM document_pdf_extractions lp WHERE lp.document_id=j.document_id AND lp.profile='` + domain.LayoutPDFProfile + `'
		) THEN j.attempts+1 END`

const claimJobTail = `,lease_token=gen_random_uuid(),updated_at=now()`

const claimCandidates = `ingest_jobs ready
		JOIN documents candidate ON candidate.id=ready.document_id AND candidate.status='processing'
		LEFT JOIN document_pdf_extractions candidate_pdf ON candidate_pdf.document_id=ready.document_id`

const claimReadyPrefix = `
	FROM documents d WHERE j.document_id=d.id AND d.status='processing'
	AND j.document_id=(SELECT ready.document_id FROM ` + claimCandidates

// claimTenants adds the tenant of each candidate and the number of its documents that workers run.
const claimTenants = `
		CROSS JOIN LATERAL (SELECT ` + documentTenantSQL + ` AS id FROM (SELECT candidate.id,candidate.incarnation,candidate.grant_catalog_assigned) d OFFSET 0) tenant
		LEFT JOIN (SELECT ` + documentTenantSQL + ` AS id,count(*) AS jobs FROM ingest_jobs r JOIN documents d ON d.id=r.document_id
			WHERE r.state='running' AND r.lease_until>clock_timestamp() GROUP BY 1) running ON running.id=tenant.id`

// claimTenantOrder puts the tenants with the fewest running documents first, in a random order for each claim.
const claimTenantOrder = `COALESCE(running.jobs,0),md5(tenant.id||(SELECT random())::text),` + claimAgeOrder

const claimAgeOrder = `ready.next_attempt_at,ready.created_at`

// claimProfileRule selects the jobs that a worker can run. The arguments are SQL conditions that
// tell whether it detects text in whole documents, detects text on the pages of mixed PDFs, and
// analyzes PDF layouts. A scan that waits for whole-document detection has only its text source
// as a mark.
func claimProfileRule(text, mixed, layout string) string {
	return `(
			(candidate_pdf.document_id IS NULL AND NOT ready.pdf_required AND (candidate.text_source<>'ocr_pending' OR ` + text + `))
			OR (candidate_pdf.profile='` + domain.MixedPDFProfile + `' AND (NOT ready.pdf_required OR ` + mixed + `))
			OR (candidate_pdf.profile='` + domain.LayoutPDFProfile + `' AND ` + layout + `)
		)`
}

const claimReadySchedule = `
		AND ((ready.state='pending' AND ready.next_attempt_at<=(SELECT clock_timestamp()))
			OR (ready.state='running' AND ready.lease_until<=(SELECT clock_timestamp())))
		AND (candidate.vector_mutation_until IS NULL OR candidate.vector_mutation_until<=clock_timestamp())
		AND `

// manifestHeadStart is how long a worker without manifests leaves a job to the workers with them, when a write
// without a known result allows only those to publish the document. A worker cannot see the settings of the others.
// The time is that of the longest wait between two attempts.
const manifestHeadStart = 5 * time.Minute

// claimAfterHeadStart applies manifestHeadStart to untagged documents. After a delete without a known result no
// worker can publish the document, so that job does not wait.
var claimAfterHeadStart = fmt.Sprintf(`(candidate.scoped_vectors
			OR NOT (candidate.vector_mutation_uncertain OR candidate.vector_mutation_pending)
			OR candidate.vector_delete_uncertain OR candidate.vector_mutation_deletes
			OR COALESCE(ready.lease_until,ready.next_attempt_at)<=clock_timestamp()-make_interval(secs=>%d))
		AND `, int(manifestHeadStart.Seconds()))

// prior is the job as it was before the claim, because the statement does not see its own update. A
// job that was running then had a lease that ended without a result. A waiting one still has the times of
// its last change, and their difference is the wait that was chosen then.
const claimJobSuffix = ` FOR UPDATE OF ready SKIP LOCKED LIMIT 1)
	RETURNING j.document_id,j.attempts,j.lease_token)
	SELECT d.id::text,j.attempts,d.content,d.metadata,d.file_name,d.file_type,d.s3_key,d.doc_type,d.fingerprint,d.collection,
		d.text_source,COALESCE(d.incarnation,d.id)::text,j.lease_token::text,d.scoped_vectors,p.profile,p.coverage,p.manifest,p.page_results,
		d.grant_catalog_assigned,prior.state='running',
		GREATEST(EXTRACT(EPOCH FROM clock_timestamp()-prior.created_at),0)::float8,
		CASE WHEN prior.state='pending' THEN GREATEST(EXTRACT(EPOCH FROM prior.next_attempt_at-prior.updated_at),0) ELSE 0 END::float8
	FROM claimed j JOIN documents d ON d.id=j.document_id
	JOIN ingest_jobs prior ON prior.document_id=j.document_id
	LEFT JOIN document_pdf_extractions p ON p.document_id=d.id`

// The reservation predicates are owner-defined, so a serving login needs no
// privilege on the receipt table to lease ordinary work. An unfinished or held
// deletion receipt keeps a worker from leasing the document, so no new broad
// vector work starts under a reservation.
const claimFixturePredicate = `evaluation_fixture_claimable(ready.document_id, NULLIF($6::text, ''))
		AND NOT document_deletion_reserved(ready.document_id)`

const claimBeforeFixturePredicate = `to_regclass('evaluation_fixtures') IS NULL`

// claimScopeGuard is the condition for a claim within scope. A PDF has its own record of the detection, and only other
// documents show it by their text source.
func claimScopeGuard(scope domain.ClaimScope) string {
	const needsDetection = `COALESCE(candidate_pdf.coverage='pending',candidate.text_source='ocr_pending')`
	allowed := fmt.Sprintf(`ready.created_at<=clock_timestamp()-make_interval(secs=>%f)`, scope.MinAge.Seconds())
	switch {
	case scope.Text && scope.Detection:
		allowed = "TRUE"
	case scope.Text:
		allowed += ` OR NOT ` + needsDetection
	case scope.Detection:
		allowed += ` OR ` + needsDetection
	}
	kind := ""
	switch scope.Kind {
	case domain.ClaimScans:
		kind = needsDetection + " AND "
	case domain.ClaimTexts:
		kind = "NOT " + needsDetection + " AND "
	}
	return kind + "(" + allowed + `)
		AND `
}

// claimRules are the parts of a claim that depend on its scope and on the settings of the client.
type claimRules struct {
	scope, readableScan, joins, order string
}

func (c *Client) claimRules(scope domain.ClaimScope) claimRules {
	rules := claimRules{scope: claimScopeGuard(scope), readableScan: c.readableScan(), order: claimAgeOrder}
	switch {
	case scope.Kind == domain.ClaimScans && c.storedScans.Load():
		rules.order = scanOrder
	case c.configuredAuthzMode() == "grants":
		rules.joins, rules.order = claimTenants, claimTenantOrder
	}
	return rules
}

func claimStatement(hasLayoutColumn, hasFixtureGuards, headStart bool, rules claimRules) string {
	// Before migration 040 no worker may claim a layout job. The condition still names $4,
	// because every variant of the statement gets the same arguments.
	layoutSet := ""
	text := "($5 AND " + rules.readableScan + ")"
	profileRule := claimProfileRule(text, "$3", "$4 AND FALSE")
	if hasLayoutColumn {
		layoutSet = claimJobSetLayout
		profileRule = claimProfileRule(text, "$3", "$4")
	}
	guard := claimBeforeFixturePredicate
	if hasFixtureGuards {
		guard = claimFixturePredicate
	}
	if headStart {
		guard = claimAfterHeadStart + guard
	}
	return claimJobUpdateHeader + layoutSet + claimJobTail + claimReadyPrefix + rules.joins + `
		WHERE ` + profileRule + claimReadySchedule + rules.scope + guard + `
		ORDER BY ` + rules.order + claimJobSuffix
}

// ClaimJob leases ordinary work on both current and pre-fixture schemas.
func (c *Client) ClaimJob(ctx context.Context, owner string, lease time.Duration, maxAttempts int) (*domain.Job, error) {
	return c.ClaimJobForFixtureStore(ctx, owner, lease, maxAttempts, "")
}

// ClaimJobForFixtureStore permits fixture jobs only for their reserved vector store.
func (c *Client) ClaimJobForFixtureStore(ctx context.Context, owner string, lease time.Duration, maxAttempts int, vectorIdentity string) (*domain.Job, error) {
	return c.ClaimPDFProfilesForFixtureStore(ctx, owner, lease, maxAttempts, vectorIdentity, false, false, false)
}

// ClaimPDFJob also leases jobs that require a mixed-PDF worker.
func (c *Client) ClaimPDFJob(ctx context.Context, owner string, lease time.Duration, maxAttempts int) (*domain.Job, error) {
	return c.ClaimPDFJobForFixtureStore(ctx, owner, lease, maxAttempts, "")
}

// ClaimPDFJobForFixtureStore applies both the PDF and fixture claim rules.
func (c *Client) ClaimPDFJobForFixtureStore(ctx context.Context, owner string, lease time.Duration, maxAttempts int, vectorIdentity string) (*domain.Job, error) {
	return c.ClaimPDFProfilesForFixtureStore(ctx, owner, lease, maxAttempts, vectorIdentity, true, true, false)
}

// ClaimPDFProfilesForFixtureStore leases jobs matching the worker's OCR capabilities and fixture store binding.
func (c *Client) ClaimPDFProfilesForFixtureStore(ctx context.Context, owner string, lease time.Duration, maxAttempts int, vectorIdentity string, text, mixed, layout bool) (*domain.Job, error) {
	return c.claimGuarded(ctx, owner, lease, maxAttempts, text, mixed, layout, vectorIdentity, domain.ClaimScope{Text: true, Detection: true})
}

// ClaimJobInScope is ClaimPDFProfilesForFixtureStore for the documents of scope.
func (c *Client) ClaimJobInScope(ctx context.Context, owner string, lease time.Duration, maxAttempts int, vectorIdentity string, text, mixed, layout bool, scope domain.ClaimScope) (*domain.Job, error) {
	return c.claimGuarded(ctx, owner, lease, maxAttempts, text, mixed, layout, vectorIdentity, scope)
}

// CountJobsWaitingForOCR counts the queued jobs that no worker runs at the moment and that a worker
// with the given capabilities leaves to others.
// The rule is NULL for a scan, which has no extraction record.
func (c *Client) CountJobsWaitingForOCR(ctx context.Context, text, mixed, layout bool) (int64, error) {
	var count int64
	err := c.Pool.QueryRow(ctx, `SELECT count(*) FROM `+claimCandidates+`
		WHERE (ready.state='pending' OR ready.lease_until<=clock_timestamp())
		AND `+claimProfileRule("($1 AND "+c.readableScan()+")", "$2", "$3")+` IS NOT TRUE`, text, mixed, layout).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("postgres: count jobs waiting for OCR: %w", err)
	}
	return count, nil
}

func (c *Client) isLayoutClaimColumnMissing(ctx context.Context) (bool, error) {
	_, err := c.Pool.Exec(ctx, `SELECT layout_claim_attempt FROM ingest_jobs WHERE FALSE`)
	if err == nil {
		return false, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42703" {
		return true, nil
	}
	return false, fmt.Errorf("postgres: check layout claim column: %w", err)
}

func (c *Client) claimGuarded(ctx context.Context, owner string, lease time.Duration, maxAttempts int, text, mixed, layout bool, vectorIdentity string, scope domain.ClaimScope) (*domain.Job, error) {
	// Vectors in PostgreSQL have no manifests, so no other worker could publish the document.
	headStart, rules := !c.hostedManifests.Load() && c.vectorDimensions.Load() == 0, c.claimRules(scope)
	job, err := c.claimJob(ctx, owner, maxAttempts, claimStatement(true, true, headStart, rules), owner, lease.Seconds(), mixed, layout, text, vectorIdentity)
	if err == nil {
		return job, nil
	}
	hasLayoutCol := true
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42703" {
		missing, checkErr := c.isLayoutClaimColumnMissing(ctx)
		if checkErr != nil {
			return nil, checkErr
		}
		if !missing {
			return nil, err
		}
		hasLayoutCol = false
		job, err = c.claimJob(ctx, owner, maxAttempts, claimStatement(false, true, headStart, rules), owner, lease.Seconds(), mixed, layout, text, vectorIdentity)
		if err == nil {
			return job, nil
		}
	}
	if errors.As(err, &pgErr) && pgErr.Code == "42883" {
		// Before the fixture migration, only claim while the reservation table is absent.
		job, err = c.claimJob(ctx, owner, maxAttempts, claimStatement(hasLayoutCol, false, headStart, rules), owner, lease.Seconds(), mixed, layout, text)
		if err != nil && hasLayoutCol && errors.As(err, &pgErr) && pgErr.Code == "42703" {
			missing, checkErr := c.isLayoutClaimColumnMissing(ctx)
			if checkErr != nil {
				return nil, checkErr
			}
			if !missing {
				return nil, err
			}
			return c.claimJob(ctx, owner, maxAttempts, claimStatement(false, false, headStart, rules), owner, lease.Seconds(), mixed, layout, text)
		}
	}
	return job, err
}

func (c *Client) claimJob(ctx context.Context, owner string, maxAttempts int, statement string, args ...any) (*domain.Job, error) {
	var leaseExpired bool
	var age, lastWait float64
	job, err := c.claimJobRow(ctx, owner, maxAttempts, statement, args, func() {
		if leaseExpired {
			metrics.FromContext(ctx).IngestLeasesExpired.WithLabelValues().Inc()
		}
	}, &leaseExpired, &age, &lastWait)
	if job != nil {
		job.Age = time.Duration(age * float64(time.Second))
		job.LastWait = time.Duration(lastWait * float64(time.Second))
	}
	return job, err
}

// claimJobRow claims with a statement that returns the columns of a job and then those of extra.
// It calls claimed after each committed lease, also for a job that has no attempts left.
func (c *Client) claimJobRow(ctx context.Context, owner string, maxAttempts int, statement string, args []any, claimed func(), extra ...any) (*domain.Job, error) {
	for range 10 {
		j := &domain.Job{LeaseOwner: owner}
		var id string
		var metadata, manifest, pageResults []byte
		var fingerprint, profile *string
		var coverage *domain.PDFCoverage
		var assigned bool
		var refused error
		err := c.claimJobLease(ctx, statement, args, func(tx pgx.Tx, row pgx.Row) error {
			scanErr := row.Scan(append([]any{&id, &j.Attempts, &j.Document.Content, &metadata, &j.Document.FileName, &j.Document.FileType,
				&j.Document.S3Key, &j.DocType, &fingerprint, &j.Collection, &j.Document.TextSource, &j.Incarnation, &j.LeaseToken, &j.ScopedVectors, &profile, &coverage, &manifest, &pageResults, &assigned}, extra...)...)
			if scanErr != nil || !assigned || j.Attempts > maxAttempts {
				return scanErr
			}
			// Only an assigned document needs the catalog, so service-mode logins need no catalog privilege. A claim that
			// is cut here leaves no lease.
			tenantErr := inCatalogSavepoint(ctx, tx, func() (err error) {
				j.Tenant, err = documentTenant(ctx, tx, id, j.Incarnation)
				return err
			})
			var pgErr *pgconn.PgError
			if errors.As(tenantErr, &pgErr) {
				// PostgreSQL can refuse this each time, for example without the privilege. The claim then counts as an
				// attempt, because the same document would otherwise come first in every claim.
				refused = tenantErr
				return nil
			}
			return tenantErr
		})
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, domain.ErrWritersFrozen) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("postgres: claim job: %w", err)
		}
		claimed()
		j.Document.ID = domain.DocumentID(id)
		if profile != nil && coverage != nil {
			j.PDF = &domain.PDFExtraction{Profile: *profile, Coverage: *coverage}
		}
		if j.Attempts > maxAttempts {
			if failErr := c.FailJob(ctx, *j, "exceeded maximum attempts"); failErr != nil && !errors.Is(failErr, domain.ErrJobNotOwned) {
				return nil, failErr
			}
			continue
		}
		if refused != nil {
			return nil, refused
		}
		if assigned && j.Tenant == "" {
			// No owner is recorded for this incarnation, so no tenant can limit its vectors.
			continue
		}
		if fingerprint != nil {
			j.Document.Fingerprint = *fingerprint
		}
		if j.PDF != nil && j.PDF.Coverage == domain.PDFPending {
			j.PDF.Pages, err = domain.DecodePDFPages(manifest)
			if err != nil {
				return nil, fmt.Errorf("postgres: load PDF job manifest: %w", err)
			}
		} else if j.PDF != nil && j.PDF.Profile == domain.LayoutPDFProfile && len(pageResults) > 0 {
			if err = json.Unmarshal(pageResults, &j.PDF.PageResults); err != nil {
				return nil, fmt.Errorf("postgres: load PDF layout sections: %w", err)
			}
		}
		if err = decodeMetadata(metadata, &j.Document.Metadata); err != nil {
			return nil, fmt.Errorf("postgres: decode job metadata: %w", err)
		}
		return j, nil
	}
	return nil, nil
}

// jobClaim identifies one lease of a job by $1 document, $2 owner, $3 attempt
// and $4 lease token. Owner and attempt numbers repeat after release or
// replacement, so the token is part of the identity.
const jobClaim = `document_id=$1 AND lease_owner=$2 AND attempts=$3 AND lease_token=$4 AND state='running'`

// jobLive also requires the database clock to be before the lease deadline.
const jobLive = jobClaim + ` AND lease_until>clock_timestamp()`

// lockClaimedJob takes the job row lock of a claim, waiting for any other
// transaction that holds it. A statement that qualifies the row before such a
// wait can still apply its effect afterwards if the holder released the row
// unchanged, so a lease deadline must be tested by a later statement.
func lockClaimedJob(ctx context.Context, tx pgx.Tx, j domain.Job) (bool, error) {
	var locked int
	err := tx.QueryRow(ctx, `SELECT 1 FROM ingest_jobs WHERE `+jobClaim+` AND EXISTS(SELECT 1 FROM documents WHERE id=$1 AND COALESCE(incarnation,id)=$5) FOR UPDATE`, string(j.Document.ID), j.LeaseOwner, j.Attempts, j.LeaseToken, j.Incarnation).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// claimJobLease runs the claim statement in a transaction that holds the
// writer gate until the lease commits.
func (c *Client) claimJobLease(ctx context.Context, statement string, args []any, scan func(pgx.Tx, pgx.Row) error) error {
	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer rollbackIngestTx(ctx, tx)
	if gateErr := c.gateWriter(ctx, tx); gateErr != nil {
		return gateErr
	}
	if scanErr := scan(tx, tx.QueryRow(ctx, statement, args...)); scanErr != nil {
		return scanErr
	}
	return tx.Commit(ctx)
}

// HeartbeatJob renews a live lease without reviving an expired attempt.
func (c *Client) HeartbeatJob(ctx context.Context, j domain.Job, lease time.Duration) (bool, error) {
	if j.Incarnation == "" || j.LeaseToken == "" {
		return false, nil
	}
	tag, err := c.Pool.Exec(ctx, `WITH owned AS MATERIALIZED (
		SELECT j.document_id,j.lease_until FROM ingest_jobs j JOIN documents d ON d.id=j.document_id
		WHERE j.document_id=$1 AND j.lease_owner=$2 AND j.attempts=$3 AND j.lease_token=$4 AND j.state='running'
			AND COALESCE(d.incarnation,d.id)=$5 AND d.status='processing' FOR UPDATE OF j
	) UPDATE ingest_jobs j SET lease_until=clock_timestamp()+make_interval(secs=>$6),updated_at=now()
		FROM owned WHERE j.document_id=owned.document_id AND owned.lease_until>clock_timestamp()`,
		j.Document.ID, j.LeaseOwner, j.Attempts, j.LeaseToken, j.Incarnation, lease.Seconds())
	return tag.RowsAffected() == 1, err
}

// CompleteJob commits chunks and completion only while the document and lease remain valid.
func (c *Client) CompleteJob(ctx context.Context, j domain.Job, chunks []domain.Chunk, observation domain.IndexObservation) (bool, error) {
	if j.Incarnation == "" || j.LeaseToken == "" {
		return false, nil
	}
	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, err
	}
	defer rollbackIngestTx(ctx, tx)
	// A leased job can publish during a vector freeze, but must still match
	// the corpus authorization mode before taking document or job locks.
	if modeErr := c.checkWriterAuthzMode(ctx, tx); modeErr != nil {
		return false, modeErr
	}
	var policy domain.ContentDedup
	var fingerprint *string
	var collection string
	var scoped, pending, uncertain, deleteUncertain, assigned bool
	err = tx.QueryRow(ctx, `SELECT content_dedup,fingerprint,collection,
		scoped_vectors,vector_mutation_pending,vector_mutation_uncertain,vector_delete_uncertain,grant_catalog_assigned
		FROM documents WHERE id=$1 AND status='processing' AND COALESCE(incarnation,id)=$2 FOR UPDATE`,
		j.Document.ID, j.Incarnation).Scan(&policy, &fingerprint, &collection, &scoped, &pending, &uncertain, &deleteUncertain, &assigned)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	leaseArgs := []any{string(j.Document.ID), j.LeaseOwner, j.Attempts, j.LeaseToken}
	// Look without locking: persistence can be slow, and the heartbeat needs the
	// job row to renew the lease while it runs.
	var live int
	err = tx.QueryRow(ctx, `SELECT 1 FROM ingest_jobs WHERE `+jobLive, leaseArgs...).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	safeToPublish := !pending && (scoped || !uncertain)
	if j.RevisionID != "" {
		if pending {
			if _, settleErr := settleExpiredVectorMutation(ctx, tx, j.Document.ID); settleErr != nil {
				return false, settleErr
			}
			err = tx.QueryRow(ctx, `SELECT vector_mutation_pending,vector_delete_uncertain FROM documents WHERE id=$1`,
				j.Document.ID).Scan(&pending, &deleteUncertain)
			if err != nil {
				return false, err
			}
		}
		// Manifested revisions use disjoint keys from legacy upserts. A broad
		// legacy delete can still match their metadata. The requests of a tagged
		// attempt reach only tagged vectors, never those of a manifested revision.
		safeToPublish = !pending && (scoped || !deleteUncertain)
	}
	if !safeToPublish {
		return false, domain.ErrVectorTargetUnresolved
	}
	if chunkErr := replaceChunkRows(ctx, tx, j.Document.ID, chunks); chunkErr != nil {
		return false, chunkErr
	}
	if c.vectorDimensions.Load() != 0 {
		if err = c.replaceVectorRows(ctx, tx, j.Document.ID, j.DocType, j.Collection, chunks); err != nil {
			return false, fmt.Errorf("postgres: complete vectors: %w", err)
		}
		observation = domain.IndexObservation{Visibility: domain.VisibilityTransactional}
	}
	// A document assigned in the grant catalog never registers a shared match,
	// even when a historical row kept the collection policy.
	if policy == domain.ContentDedupCollection && !assigned && c.configuredAuthzMode() != "grants" {
		if fingerprint == nil {
			legacy := chunker.ScopedFingerprint(collection, j.Document.Content)
			fingerprint = &legacy
			if _, err = tx.Exec(ctx, `UPDATE documents SET fingerprint=$2 WHERE id=$1`, string(j.Document.ID), *fingerprint); err != nil {
				return false, err
			}
		}
		if _, err = tx.Exec(ctx, `INSERT INTO document_fingerprints(fingerprint,document_id) VALUES($1,$2) ON CONFLICT(fingerprint) DO NOTHING`, *fingerprint, string(j.Document.ID)); err != nil {
			return false, err
		}
	}
	vectorIncarnationRequired := slices.ContainsFunc(chunks, func(ch domain.Chunk) bool { return ch.VectorIncarnation != "" })
	version := c.extractionVersion(j.Document.FileType)
	if j.Document.WithoutSheetLines {
		version = min(version, extractor.VersionBeforeSheetLines)
	}
	tableRows, args := setTableRows(chunks, j.Document.ID, len(chunks), observation.Visibility, observation.ObservedAt, j.LeaseToken, vectorIncarnationRequired, version)
	embeddedName, args := setEmbeddedName("", j.Document.EmbeddedName, args) // A document completes once.
	if _, err = tx.Exec(ctx, `UPDATE documents SET status='completed',chunk_count=$2`+tableRows+embeddedName+`,completed_at=statement_timestamp(),updated_at=statement_timestamp(),last_error=NULL,
        index_visibility=NULLIF($3,''),index_visibility_observed_at=CASE WHEN $3='transactional' THEN statement_timestamp() ELSE $4 END,
        vector_attempt=CASE WHEN scoped_vectors THEN $5::uuid ELSE NULL END,vector_incarnation_required=$6,
        extraction_version=CASE WHEN text_extraction_version IS NOT NULL THEN LEAST(text_extraction_version,$7) END
        WHERE id=$1`, args...); err != nil {
		return false, err
	}
	if j.RevisionID != "" {
		if actErr := activateVectorManifest(ctx, tx, j); actErr != nil {
			return false, actErr
		}
	}
	if assigned {
		if _, err = tx.Exec(ctx, `SELECT grant_catalog_publish_accepted_document($1::uuid,$2::uuid)`, string(j.Document.ID), j.Incarnation); err != nil {
			return false, fmt.Errorf("postgres: publish accepted document: %w", err)
		}
	}
	// Persistence can outlast the lease, and a renewal may have extended it.
	// Lock the job row only now, then test the lease in the next statement.
	if held, lockErr := lockClaimedJob(ctx, tx, j); lockErr != nil || !held {
		return false, lockErr
	}
	tag, err := tx.Exec(ctx, `DELETE FROM ingest_jobs WHERE `+jobLive, leaseArgs...)
	if err != nil || tag.RowsAffected() != 1 {
		return false, err
	}
	if commitErr := tx.Commit(ctx); commitErr != nil {
		return false, commitErr
	}
	return true, nil
}

func jobError(message string) string {
	r := []rune(message)
	if len(r) > 1000 {
		r = r[:1000]
	}
	return string(r)
}

func (c *Client) changeJob(ctx context.Context, j domain.Job, query string, args []any, message *string) error {
	tx, err := c.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackIngestTx(ctx, tx)
	if lockErr := lockLiveJob(ctx, tx, j); lockErr != nil {
		return lockErr
	}
	params := append([]any{j.Document.ID}, args...)
	tag, err := tx.Exec(ctx, query, params...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrJobNotOwned
	}
	if message != nil {
		state := "processing"
		if args == nil {
			state = "failed"
			if _, settleErr := settleExpiredVectorMutation(ctx, tx, j.Document.ID); settleErr != nil {
				return settleErr
			}
			if j.PDF != nil {
				if _, err = tx.Exec(ctx, `UPDATE document_pdf_extractions SET coverage='failed' WHERE document_id=$1 AND coverage='pending'`, j.Document.ID); err != nil {
					return err
				}
			}
		}
		_, err = tx.Exec(ctx, `UPDATE documents SET status=$2,last_error=$3,updated_at=NOW() WHERE id=$1`, j.Document.ID, state, jobError(*message))
		if err != nil {
			return err
		}
	}
	// A failure retires every manifest of the document through the status
	// trigger. An attempt that is only retried or released abandons its own.
	if j.RevisionID != "" && (args != nil || message == nil) {
		if retErr := abandonAttemptManifest(ctx, tx, string(j.Document.ID), j.RevisionID); retErr != nil {
			return retErr
		}
	}
	return tx.Commit(ctx)
}

// activateVectorManifest publishes the attempt's revision. Every other
// unretired manifest of the document is retired first, because at most one
// manifest may be active, and the superseded revisions wait for the sweeper.
func activateVectorManifest(ctx context.Context, tx pgx.Tx, j domain.Job) error {
	if _, err := tx.Exec(ctx, `
		WITH retired AS (
			UPDATE hosted_vector_manifests
			   SET state = 'retired',
			       retired_at = COALESCE(retired_at, statement_timestamp())
			 WHERE document_id = $1
			   AND revision_id <> $2
			   AND state IN ('writing', 'active')
			RETURNING revision_id, document_id, incarnation, collection, vector_namespace, id_prefix, vector_ids, retired_at
		)
		INSERT INTO hosted_vector_cleanups (
			revision_id, document_id, incarnation, collection, vector_namespace, id_prefix, vector_ids,
			next_attempt_at, retired_at, reason
		)
		SELECT revision_id, document_id, incarnation, collection, vector_namespace, id_prefix, vector_ids,
		       statement_timestamp(), retired_at, 'superseded'
		FROM retired
		ON CONFLICT (revision_id) DO NOTHING`,
		string(j.Document.ID), j.RevisionID); err != nil {
		return fmt.Errorf("postgres: retire superseded vector manifests: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE hosted_vector_manifests
		   SET state = 'active',
		       activated_at = statement_timestamp()
		 WHERE revision_id = $1
		   AND document_id = $2
		   AND incarnation = $3
		   AND attempt = $4
		   AND lease_token IS NOT DISTINCT FROM NULLIF($5, '')::uuid
		   AND state = 'writing'`,
		j.RevisionID, string(j.Document.ID), j.Incarnation, j.Attempts, j.LeaseToken)
	if err != nil {
		return fmt.Errorf("postgres: activate vector manifest: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("postgres: vector manifest %s is not active for this attempt", j.RevisionID)
	}
	if _, err = tx.Exec(ctx, `
		INSERT INTO hosted_vector_revisions (document_id, incarnation, active_revision_id, updated_at)
		VALUES ($1, $2, $3, statement_timestamp())
		ON CONFLICT (document_id) DO UPDATE
		  SET incarnation = EXCLUDED.incarnation,
		      active_revision_id = EXCLUDED.active_revision_id,
		      updated_at = EXCLUDED.updated_at`,
		string(j.Document.ID), j.Incarnation, j.RevisionID); err != nil {
		return fmt.Errorf("postgres: set active vector revision: %w", err)
	}
	return nil
}

// abandonAttemptManifest retires the revision of an attempt that stops without
// completing, so the sweeper removes whatever it wrote.
func abandonAttemptManifest(ctx context.Context, tx pgx.Tx, docID, revisionID string) error {
	_, err := tx.Exec(ctx, `
		WITH retired AS (
			UPDATE hosted_vector_manifests
			   SET state = 'retired',
			       retired_at = COALESCE(retired_at, statement_timestamp())
			 WHERE document_id = $1
			   AND revision_id = $2
			   AND state = 'writing'
			RETURNING revision_id, document_id, incarnation, collection, vector_namespace, id_prefix, vector_ids, retired_at
		)
		INSERT INTO hosted_vector_cleanups (
			revision_id, document_id, incarnation, collection, vector_namespace, id_prefix, vector_ids,
			next_attempt_at, retired_at, reason
		)
		SELECT revision_id, document_id, incarnation, collection, vector_namespace, id_prefix, vector_ids,
		       statement_timestamp(), retired_at, 'abandoned'
		FROM retired
		ON CONFLICT (revision_id) DO NOTHING`,
		docID, revisionID)
	if err != nil {
		return fmt.Errorf("postgres: retire attempt vector manifest: %w", err)
	}
	return nil
}

// RetryJob reschedules an owned attempt and records its latest failure.
func (c *Client) RetryJob(ctx context.Context, j domain.Job, delay time.Duration, message string) error {
	return c.changeJob(ctx, j, `UPDATE ingest_jobs SET state='pending',lease_owner=NULL,lease_until=NULL,lease_token=NULL,
		next_attempt_at=clock_timestamp()+make_interval(secs=>$2),last_error=$3,updated_at=now()
		WHERE document_id=$1 AND lease_until>clock_timestamp()`, []any{delay.Seconds(), jobError(message)}, &message)
}

// PostponeJob reschedules an owned attempt like RetryJob, without consuming it.
func (c *Client) PostponeJob(ctx context.Context, j domain.Job, delay time.Duration, message string) error {
	return c.changeJob(ctx, j, `UPDATE ingest_jobs SET state='pending',lease_owner=NULL,lease_until=NULL,lease_token=NULL,
		next_attempt_at=clock_timestamp()+make_interval(secs=>$2),last_error=$3,attempts=GREATEST(attempts-1,0),updated_at=now()
		WHERE document_id=$1 AND lease_until>clock_timestamp()`, []any{delay.Seconds(), jobError(message)}, &message)
}

// FailJob records a terminal failure and removes the owned work.
func (c *Client) FailJob(ctx context.Context, j domain.Job, message string) error {
	return c.changeJob(ctx, j, `DELETE FROM ingest_jobs WHERE document_id=$1 AND lease_until>clock_timestamp()`, nil, &message)
}

// ReleaseJob returns interrupted work without consuming an attempt.
func (c *Client) ReleaseJob(ctx context.Context, j domain.Job) error {
	return c.changeJob(ctx, j, `UPDATE ingest_jobs SET state='pending',lease_owner=NULL,lease_until=NULL,lease_token=NULL,
		next_attempt_at=clock_timestamp(),attempts=GREATEST(attempts-1,0),updated_at=now()
		WHERE document_id=$1 AND lease_until>clock_timestamp()`, nil, nil)
}

// lockLiveJob locks the document before the job and compares lease time after acquiring both.
func lockLiveJob(ctx context.Context, tx pgx.Tx, job domain.Job) error {
	if job.Incarnation == "" || job.LeaseToken == "" {
		return domain.ErrJobNotOwned
	}
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM documents WHERE id=$1 AND status='processing'
		AND COALESCE(incarnation,id)=$2 FOR UPDATE`, job.Document.ID, job.Incarnation).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrJobNotOwned
	}
	if err != nil {
		return err
	}
	var live bool
	err = tx.QueryRow(ctx, `WITH owned AS MATERIALIZED (
		SELECT lease_until FROM ingest_jobs WHERE document_id=$1 AND lease_owner=$2
			AND attempts=$3 AND lease_token=$4 AND state='running' FOR UPDATE
	) SELECT lease_until>clock_timestamp() FROM owned`, id, job.LeaseOwner, job.Attempts, job.LeaseToken).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return domain.ErrJobNotOwned
	}
	return err
}

// DocumentExists reports whether deletion has removed a document.
func (c *Client) DocumentExists(ctx context.Context, id domain.DocumentID) (bool, error) {
	var exists bool
	err := c.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM documents WHERE id=$1)`, string(id)).Scan(&exists)
	return exists, err
}

// StoreOCRText saves detected content only while its ingestion lease is live.
func (c *Client) StoreOCRText(ctx context.Context, j domain.Job, text string) error {
	tx, err := c.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackIngestTx(ctx, tx)
	if lockErr := lockLiveJob(ctx, tx, j); lockErr != nil {
		return lockErr
	}
	preview := []rune(text)
	if len(preview) > 120 {
		preview = preview[:120]
	}
	// Recheck the lease after any wait for the document and job row locks.
	tag, err := tx.Exec(ctx, `UPDATE documents d SET content=$2,content_preview=$3,text_source='ocr',text_extraction_version=$4,updated_at=NOW() WHERE d.id=$1
		AND EXISTS(SELECT 1 FROM ingest_jobs j WHERE j.document_id=d.id AND j.lease_until>clock_timestamp())`, j.Document.ID, text, string(preview), c.extractionVersion(j.Document.FileType))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return domain.ErrJobNotOwned
	}
	return tx.Commit(ctx)
}
