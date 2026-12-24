package postgres

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Victoroide/quarry-rag/internal/chunker"
	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// scanFile is a file of the given size whose bytes do not compress to a constant.
func scanFile(seed byte, size int) []byte {
	file := make([]byte, size)
	for i := range file {
		file[i] = byte(i*7+i/251) ^ seed
	}
	return file
}

// scanUpload is the upload of a scan whose file the database keeps.
type scanUpload struct {
	req  domain.AcceptRequest
	file []byte
}

func newScan(seed byte, size int) scanUpload {
	file := scanFile(seed, size)
	req := jobsRequest("")
	req.Document.TextSource = "ocr_pending"
	req.Fingerprint = chunker.ScopedFingerprint("", string(file))
	req.Scan = &domain.WaitingScan{Size: int64(size), Pages: 2, Limits: domain.ScanLimits{Files: 100, Bytes: 1 << 30}}
	return scanUpload{req, file}
}

func (u scanUpload) tenant() string {
	if u.req.Owner == nil {
		return ""
	}
	return u.req.Owner.Principal.TenantID
}

// ask is the acceptance before the file is stored, and store the one after it.
func (u scanUpload) ask(t *testing.T, c *Client) domain.AcceptResult {
	t.Helper()
	scan := *u.req.Scan
	scan.ID, u.req.Scan = "", &scan
	return acceptScan(t, c, u.req)
}

func (u scanUpload) store(t *testing.T, c *Client) domain.AcceptResult {
	t.Helper()
	id, err := c.KeepScan(t.Context(), u.tenant(), u.req.Scan.Pages, u.file)
	require.NoError(t, err)
	scan := *u.req.Scan
	scan.ID, u.req.Scan = id, &scan
	result := acceptScan(t, c, u.req)
	if result.Outcome != domain.AcceptAccepted && result.Outcome != domain.AcceptRequeued {
		require.NoError(t, c.DropScan(t.Context(), id))
	}
	return result
}

func scanDatabase(t *testing.T) *Client {
	t.Helper()
	parallelDatabaseTest(t)
	c := jobsDatabase(t)
	require.NoError(t, c.UseStoredScans(t.Context()))
	return c
}

func acceptScan(t *testing.T, c *Client, req domain.AcceptRequest) domain.AcceptResult {
	t.Helper()
	result, err := c.AcceptDocument(t.Context(), req)
	require.NoError(t, err)
	return result
}

func nextScan(t *testing.T, c *Client) *domain.Job {
	t.Helper()
	job, err := c.ClaimJobInScope(t.Context(), "scans", time.Minute, 5, "", true, false, false, domain.ClaimScope{Detection: true, Kind: domain.ClaimScans})
	require.NoError(t, err)
	return job
}

func claimScan(t *testing.T, c *Client) domain.Job {
	t.Helper()
	job := nextScan(t, c)
	require.NotNil(t, job)
	return *job
}

// storedScans returns the documents whose files wait, and an empty text for a file without a document.
func storedScans(t *testing.T, c *Client) []string {
	t.Helper()
	ids := []string{}
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT COALESCE(array_agg(COALESCE(document_id::text,'') ORDER BY document_id),'{}') FROM waiting_scans`).Scan(&ids))
	return ids
}

func keepScan(t *testing.T, c *Client, scan *scanUpload) {
	t.Helper()
	id, err := c.KeepScan(t.Context(), scan.tenant(), scan.req.Scan.Pages, scan.file)
	require.NoError(t, err)
	scan.req.Scan.ID = id
}

func removedScans(t *testing.T, c *Client) (count int, size int64) {
	t.Helper()
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*),COALESCE(sum(size),0)::bigint FROM removed_scans`).Scan(&count, &size))
	return count, size
}

func TestScanWaitsInTheDatabaseUntilItsTextIsStored(t *testing.T) {
	c := scanDatabase(t)
	scan := newScan(1, 3<<20)

	require.Equal(t, domain.AcceptNeedsSource, scan.ask(t, c).Outcome)
	require.Empty(t, storedScans(t, c))
	require.Equal(t, domain.AcceptAccepted, scan.store(t, c).Outcome)
	require.Equal(t, []string{string(scan.req.Document.ID)}, storedScans(t, c))

	job := claimScan(t, c)
	require.Equal(t, scan.req.Document.ID, job.Document.ID)
	file, pages, err := c.WaitingScan(t.Context(), job)
	require.NoError(t, err)
	require.True(t, bytes.Equal(scan.file, file), "the file comes back byte for byte")
	require.Equal(t, 2, pages)

	require.NoError(t, c.StoreOCRText(t.Context(), job, "recognized text"))
	require.Empty(t, storedScans(t, c))
	_, _, err = c.WaitingScan(t.Context(), job)
	require.ErrorIs(t, err, domain.ErrScanMissing)
	require.ErrorIs(t, err, domain.ErrPermanent)
}

func TestScanLeavesWithItsDocument(t *testing.T) {
	for name, end := range map[string]func(*testing.T, *Client, domain.Job){
		"failed": func(t *testing.T, c *Client, job domain.Job) {
			require.NoError(t, c.FailJob(t.Context(), job, "no_text"))
		},
		"attempts used up": func(t *testing.T, c *Client, _ domain.Job) {
			_, err := c.Pool.Exec(t.Context(), `UPDATE ingest_jobs SET attempts=5,lease_until=clock_timestamp()-interval '1 second'`)
			require.NoError(t, err)
			require.Nil(t, nextScan(t, c))
		},
		"deleted": func(t *testing.T, c *Client, job domain.Job) {
			require.NoError(t, c.DeleteDocument(t.Context(), job.Document.ID))
		},
		"deletion begun": func(t *testing.T, c *Client, _ domain.Job) {
			_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET status='deleting'`)
			require.NoError(t, err)
		},
		"text stored by an earlier release": func(t *testing.T, c *Client, _ domain.Job) {
			_, err := c.Pool.Exec(t.Context(), `UPDATE documents SET content='text',text_source='ocr'`)
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := scanDatabase(t)
			require.Equal(t, domain.AcceptAccepted, newScan(2, 100_000).store(t, c).Outcome)
			end(t, c, claimScan(t, c))
			require.Empty(t, storedScans(t, c))
			count, size := removedScans(t, c)
			require.Equal(t, 1, count)
			require.EqualValues(t, 100_000, size)
		})
	}
}

func TestScanStaysForAnotherAttempt(t *testing.T) {
	c := scanDatabase(t)
	scan := newScan(3, 100_000)
	require.Equal(t, domain.AcceptAccepted, scan.store(t, c).Outcome)
	for name, end := range map[string]func(domain.Job) error{
		"retried":   func(job domain.Job) error { return c.RetryJob(t.Context(), job, 0, "timeout") },
		"postponed": func(job domain.Job) error { return c.PostponeJob(t.Context(), job, 0, "away") },
		"released":  func(job domain.Job) error { return c.ReleaseJob(t.Context(), job) },
	} {
		require.NoError(t, end(claimScan(t, c)), name)
		require.Equal(t, []string{string(scan.req.Document.ID)}, storedScans(t, c), name)
	}
}

func TestFailedScanGetsItsBytesAgain(t *testing.T) {
	c := scanDatabase(t)
	first := newScan(4, 100_000)
	require.Equal(t, domain.AcceptAccepted, first.store(t, c).Outcome)
	require.NoError(t, c.FailJob(t.Context(), claimScan(t, c), "ocr: time ran out"))

	// An upload without an ID has a new one, and the content leads to the stored document.
	again := newScan(4, 100_000)
	require.Equal(t, domain.AcceptNeedsSource, again.ask(t, c).Outcome, "without the file the document keeps its error")
	var state string
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT status FROM documents WHERE id=$1`, string(first.req.Document.ID)).Scan(&state))
	require.Equal(t, "failed", state)

	result := again.store(t, c)
	require.Equal(t, domain.AcceptRequeued, result.Outcome)
	require.Equal(t, first.req.Document.ID, result.DocumentID)
	require.Equal(t, []string{string(first.req.Document.ID)}, storedScans(t, c))
	file, _, err := c.WaitingScan(t.Context(), claimScan(t, c))
	require.NoError(t, err)
	require.True(t, bytes.Equal(first.file, file))
}

func TestFailedDocumentWithStoredTextNeedsNoScan(t *testing.T) {
	c := scanDatabase(t)
	scan := newScan(5, 100_000)
	require.Equal(t, domain.AcceptAccepted, scan.store(t, c).Outcome)
	job := claimScan(t, c)
	require.NoError(t, c.StoreOCRText(t.Context(), job, "recognized text"))
	require.NoError(t, c.FailJob(t.Context(), job, "embedding failed"))

	again := newScan(5, 100_000)
	again.req.Scan.Limits = domain.ScanLimits{Files: 1, Bytes: 1}
	require.Equal(t, domain.AcceptRequeued, again.ask(t, c).Outcome, "the limits hold only for files that wait")
	next, err := c.ClaimJob(t.Context(), "text", time.Minute, 5)
	require.NoError(t, err)
	require.Equal(t, "recognized text", next.Document.Content)
}

func TestWaitingScansHaveLimitsTogether(t *testing.T) {
	t.Run("bytes", func(t *testing.T) {
		c := scanDatabase(t)
		limited := func(seed byte) scanUpload {
			scan := newScan(seed, 100_000)
			scan.req.Scan.Limits.Bytes = 250_000
			return scan
		}
		first := limited(1)
		require.Equal(t, domain.AcceptAccepted, first.store(t, c).Outcome)
		// A file whose upload is not accepted yet counts too.
		loose, err := c.KeepScan(t.Context(), "", 1, scanFile(2, 100_000))
		require.NoError(t, err)
		require.Equal(t, domain.AcceptQueueFull, limited(3).ask(t, c).Outcome)
		require.Equal(t, domain.AcceptAccepted, acceptScan(t, c, jobsRequest("other documents continue")).Outcome)
		require.Equal(t, domain.AcceptInProgress, limited(1).ask(t, c).Outcome, "a known scan needs no room")

		// A removed file counts for one hour more.
		require.NoError(t, c.DropScan(t.Context(), loose))
		require.NoError(t, c.DeleteDocument(t.Context(), first.req.Document.ID))
		require.Empty(t, storedScans(t, c))
		require.Equal(t, domain.AcceptQueueFull, limited(3).ask(t, c).Outcome)
		_, err = c.Pool.Exec(t.Context(), `UPDATE removed_scans SET removed_at=removed_at-interval '61 minutes'`)
		require.NoError(t, err)
		require.Equal(t, domain.AcceptAccepted, limited(3).store(t, c).Outcome)
	})
	t.Run("admission checks again", func(t *testing.T) {
		c := scanDatabase(t)
		scan := newScan(1, 100_000)
		scan.req.Scan.Limits.Bytes = 150_000
		require.Equal(t, domain.AcceptNeedsSource, scan.ask(t, c).Outcome)
		require.Equal(t, domain.AcceptAccepted, newScan(2, 100_000).store(t, c).Outcome)
		require.Equal(t, domain.AcceptQueueFull, scan.store(t, c).Outcome)
		require.Len(t, storedScans(t, c), 1)
	})
	t.Run("a file with a document counts after its removal too", func(t *testing.T) {
		c := scanDatabase(t)
		scans := make([]scanUpload, 3)
		for i := range scans {
			scans[i] = newScan(byte(i), 100_000)
			scans[i].req.Scan.Limits.Bytes = 200_000
		}
		require.Equal(t, domain.AcceptAccepted, scans[0].store(t, c).Outcome)
		for i := range scans[1:] {
			keepScan(t, c, &scans[i+1])
		}
		require.NoError(t, c.DeleteDocument(t.Context(), scans[0].req.Document.ID))
		require.Equal(t, domain.AcceptAccepted, acceptScan(t, c, scans[1].req).Outcome)
		require.Equal(t, domain.AcceptQueueFull, acceptScan(t, c, scans[2].req).Outcome)
	})
	t.Run("files", func(t *testing.T) {
		c := scanDatabase(t)
		limited := func(seed byte) scanUpload {
			scan := newScan(seed, 1000)
			scan.req.Scan.Limits.Files = 2
			return scan
		}
		first := limited(1)
		require.Equal(t, domain.AcceptAccepted, first.store(t, c).Outcome)
		require.Equal(t, domain.AcceptAccepted, limited(2).store(t, c).Outcome)
		require.Equal(t, domain.AcceptQueueFull, limited(3).ask(t, c).Outcome)
		require.NoError(t, c.DeleteDocument(t.Context(), first.req.Document.ID))
		require.Equal(t, domain.AcceptAccepted, limited(3).store(t, c).Outcome, "only files that wait count here")
	})
}

// Every upload has stored its file before the first one is accepted, so each sees the files of all others.
func TestOfUploadsAtOnceTheFirstGetIn(t *testing.T) {
	const room = 4
	limits := map[string]domain.ScanLimits{
		"files": {Files: room, Bytes: 1 << 30},
		"bytes": {Files: 100, Bytes: room * 1000},
	}
	orders := map[string]func(admit []func()){
		"together": func(admit []func()) {
			var admissions sync.WaitGroup
			for _, one := range admit {
				admissions.Go(one)
			}
			admissions.Wait()
		},
		// Each refused file is removed before the first ones are admitted.
		"last first": func(admit []func()) {
			for _, one := range slices.Backward(admit) {
				one()
			}
		},
	}
	for limit, scanLimits := range limits {
		for order, run := range orders {
			t.Run(limit+" "+order, func(t *testing.T) {
				c := scanDatabase(t)
				uploads := make([]scanUpload, 12)
				for i := range uploads {
					uploads[i] = newScan(byte(i), 1000)
					uploads[i].req.Scan.Limits = scanLimits
					require.Equal(t, domain.AcceptNeedsSource, uploads[i].ask(t, c).Outcome)
				}
				for i := range uploads {
					keepScan(t, c, &uploads[i])
				}
				outcomes, failures := make([]domain.AcceptOutcome, len(uploads)), make([]error, len(uploads))
				admit := make([]func(), len(uploads))
				for i := range uploads {
					admit[i] = func() {
						result, err := c.AcceptDocument(t.Context(), uploads[i].req)
						if err == nil && result.Outcome != domain.AcceptAccepted {
							err = c.DropScan(t.Context(), uploads[i].req.Scan.ID)
						}
						outcomes[i], failures[i] = result.Outcome, err
					}
				}
				run(admit)
				for i := range uploads {
					require.NoError(t, failures[i])
					want := domain.AcceptQueueFull
					if i < room {
						want = domain.AcceptAccepted
					}
					require.Equal(t, want, outcomes[i], "upload %d", i+1)
				}
				require.Len(t, storedScans(t, c), room)
			})
		}
	}
}

func (f *ownedFixture) scan(t *testing.T, p domain.Principal, seed byte, size int) scanUpload {
	t.Helper()
	id, incarnation := f.reserve(t, p, "")
	scan := newScan(seed, size)
	req := suppliedOwnedRequest(p, "", "", id, incarnation)
	req.Document.TextSource, req.Fingerprint, req.Scan = "ocr_pending", scan.req.Fingerprint, scan.req.Scan
	return scanUpload{req, scan.file}
}

func TestOneTenantUsesHalfOfTheScanLimits(t *testing.T) {
	parallelDatabaseTest(t)
	f := newOwnedFixture(t)
	require.NoError(t, f.c.UseStoredScans(t.Context()))
	limited := func(p domain.Principal, seed byte, limits domain.ScanLimits) scanUpload {
		scan := f.scan(t, p, seed, 100_000)
		scan.req.Scan.Limits = limits
		return scan
	}
	bytesOnly, filesOnly := domain.ScanLimits{Files: 100, Bytes: 390_000}, domain.ScanLimits{Files: 3, Bytes: 1 << 30}
	require.Equal(t, domain.AcceptAccepted, limited(f.owner, 1, bytesOnly).store(t, f.c).Outcome)
	require.Equal(t, domain.AcceptQueueFull, limited(f.peer, 2, bytesOnly).ask(t, f.c).Outcome, "both belong to one tenant")
	require.Equal(t, domain.AcceptQueueFull, limited(f.peer, 2, filesOnly).ask(t, f.c).Outcome)
	require.Equal(t, domain.AcceptAccepted, limited(f.outsider, 3, bytesOnly).store(t, f.c).Outcome)
}

func TestScanOfTheTenantThatWaitedLongestComesFirst(t *testing.T) {
	parallelDatabaseTest(t)
	f := grantsFixture(t)
	require.NoError(t, f.c.UseStoredScans(t.Context()))
	accepted := map[domain.DocumentID]string{}
	for i, scan := range []struct {
		name string
		by   domain.Principal
	}{{"a1", f.owner}, {"a2", f.owner}, {"a3", f.peer}, {"b1", f.outsider}, {"b2", f.outsider}} {
		upload := f.scan(t, scan.by, byte(i+1), 1000)
		require.Equal(t, domain.AcceptAccepted, upload.store(t, f.c).Outcome)
		accepted[upload.req.Document.ID] = scan.name
	}
	var order []string
	for range accepted {
		job := claimScan(t, f.c)
		_, _, err := f.c.WaitingScan(t.Context(), job)
		require.NoError(t, err)
		order = append(order, accepted[job.Document.ID])
		if len(order)%2 == 0 { // A finished scan still tells when its tenant had its last turn.
			require.NoError(t, f.c.StoreOCRText(t.Context(), job, "recognized text"))
		}
	}
	require.Equal(t, []string{"a1", "b1", "a2", "b2", "a3"}, order)
}

func TestRefusedScanLeavesNoBytes(t *testing.T) {
	c := scanDatabase(t)
	known := newScan(6, 100_000)
	require.Equal(t, domain.AcceptAccepted, known.store(t, c).Outcome)
	kept := storedScans(t, c)
	refused := func(want domain.AcceptOutcome, scan scanUpload) {
		t.Helper()
		require.Equal(t, want, scan.ask(t, c).Outcome)
		require.Equal(t, want, scan.store(t, c).Outcome)
		require.Equal(t, kept, storedScans(t, c))
	}
	refused(domain.AcceptInProgress, newScan(6, 100_000))

	conflict := newScan(7, 100_000)
	conflict.req.Document.ID, conflict.req.CallerSupplied = known.req.Document.ID, true
	refused(domain.AcceptConflict, conflict)

	full := newScan(8, 100_000)
	full.req.MaxPending = 1
	refused(domain.AcceptQueueFull, full)

	_, err := c.Pool.Exec(t.Context(), `UPDATE vector_state SET frozen=TRUE,frozen_at=clock_timestamp(),freeze_generation='g2'`)
	require.NoError(t, err)
	refused(domain.AcceptFrozen, newScan(9, 100_000))
}

func TestOwnedScanNeedsThePermissionBeforeItsBytes(t *testing.T) {
	parallelDatabaseTest(t)
	f := newOwnedFixture(t)
	require.NoError(t, f.c.UseStoredScans(t.Context()))
	scan := f.scan(t, f.owner, 1, 1000)
	require.Equal(t, domain.AcceptAccepted, scan.store(t, f.c).Outcome)
	require.NoError(t, f.c.FailJob(t.Context(), claimScan(t, f.c), "ocr: time ran out"))

	foreign := scan
	owner := *scan.req.Owner
	owner.Principal = f.peer
	foreign.req.Owner = &owner
	require.Equal(t, domain.AcceptNotFound, foreign.ask(t, f.c).Outcome)
	other := scan
	other.req.Fingerprint = "another file"
	require.Equal(t, domain.AcceptConflict, other.ask(t, f.c).Outcome)
	require.Equal(t, domain.AcceptNeedsSource, scan.ask(t, f.c).Outcome)
	f.setCreate(t, f.owner, "", false)
	require.Equal(t, domain.AcceptForbidden, scan.store(t, f.c).Outcome, "admission checks the permission again")
	require.Empty(t, storedScans(t, f.c))
}

func TestScanWithoutADocumentIsRemovedLater(t *testing.T) {
	c := scanDatabase(t)
	ctx := t.Context()
	require.Equal(t, domain.AcceptAccepted, newScan(1, 1000).store(t, c).Outcome)
	old, err := c.KeepScan(ctx, "", 1, scanFile(2, 1000))
	require.NoError(t, err)
	_, err = c.KeepScan(ctx, "", 1, scanFile(3, 1000))
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `UPDATE waiting_scans SET stored_at=stored_at-interval '16 minutes' WHERE id=$1 OR document_id IS NOT NULL`, old)
	require.NoError(t, err)
	other, err := NewClient(ctx, c.Pool.Config().ConnString())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close(context.Background())) })
	require.NoError(t, other.CleanScans(ctx), "a replica that does not keep scans removes the file too")
	require.Len(t, storedScans(t, c), 2)

	late := newScan(2, 1000)
	late.req.Scan.ID = old
	require.Equal(t, domain.AcceptUploadExpired, acceptScan(t, c, late.req).Outcome, "admission needs the file that was stored")

	_, err = c.Pool.Exec(ctx, `UPDATE removed_scans SET removed_at=removed_at-interval '61 minutes'`)
	require.NoError(t, err)
	require.NoError(t, c.CleanScans(ctx))
	count, _ := removedScans(t, c)
	require.Zero(t, count)
}

func TestOneFileBelongsToOneDocument(t *testing.T) {
	c := scanDatabase(t)
	first, second := newScan(1, 1000), newScan(2, 1000)
	id, err := c.KeepScan(t.Context(), "", 2, first.file)
	require.NoError(t, err)
	first.req.Scan.ID, second.req.Scan.ID = id, id
	require.Equal(t, domain.AcceptAccepted, acceptScan(t, c, first.req).Outcome)
	require.Equal(t, domain.AcceptUploadExpired, acceptScan(t, c, second.req).Outcome)
	require.NoError(t, c.DropScan(t.Context(), id))
	require.Equal(t, []string{string(first.req.Document.ID)}, storedScans(t, c), "a taken file is not dropped")
}

func TestScanIsWrittenOutsideOfTheAdmission(t *testing.T) {
	c := scanDatabase(t)
	ctx := t.Context()
	lock, err := c.Pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = lock.Rollback(context.WithoutCancel(ctx)) }()
	_, err = lock.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, ingestAdmissionLock)
	require.NoError(t, err)
	for range cap(c.admissions) { // No place is left for an admission.
		require.NoError(t, c.admissions.take(ctx))
	}
	defer func() {
		for range cap(c.admissions) {
			c.admissions.giveBack()
		}
	}()
	_, err = c.KeepScan(ctx, "", 1, scanFile(1, 1<<20))
	require.NoError(t, err)
	require.Equal(t, []string{""}, storedScans(t, c), "the file is committed before its document is accepted")
}

func TestEachRecognizerClaimsTheScansItCanRead(t *testing.T) {
	c := scanDatabase(t)
	ctx := t.Context()
	bucket, err := NewClient(ctx, c.Pool.Config().ConnString())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bucket.Close(context.Background())) })
	key := "documents/scan.pdf"
	inBucket := jobsRequest("")
	inBucket.Document.TextSource, inBucket.Document.S3Key, inBucket.Fingerprint = "ocr_pending", &key, "bucket"
	require.Equal(t, domain.AcceptAccepted, acceptScan(t, c, inBucket).Outcome)
	inDatabase := newScan(1, 1000)
	require.Equal(t, domain.AcceptAccepted, inDatabase.store(t, c).Outcome)

	for name, client := range map[string]*Client{"bucket": bucket, "database": c} {
		waiting, countErr := client.CountJobsWaitingForOCR(ctx, true, true, true)
		require.NoError(t, countErr)
		require.EqualValues(t, 1, waiting, "the scan of the other place waits for another worker: %s", name)
	}
	require.Equal(t, inDatabase.req.Document.ID, claimScan(t, c).Document.ID)
	require.Nil(t, nextScan(t, c))
	require.Equal(t, inBucket.Document.ID, claimScan(t, bucket).Document.ID)

	// A dump can leave the files out. The document then has neither, and its attempt says so.
	_, err = c.Pool.Exec(ctx, `DELETE FROM waiting_scans`)
	require.NoError(t, err)
	_, err = c.Pool.Exec(ctx, `UPDATE ingest_jobs SET state='pending',lease_owner=NULL,lease_until=NULL,lease_token=NULL`)
	require.NoError(t, err)
	job := claimScan(t, c)
	require.Equal(t, inDatabase.req.Document.ID, job.Document.ID)
	_, _, err = c.WaitingScan(ctx, job)
	require.ErrorIs(t, err, domain.ErrScanMissing)
}

func TestClaimOfOneKindLeavesOutTheOther(t *testing.T) {
	c := scanDatabase(t)
	ctx := t.Context()
	scan := newScan(1, 1000)
	require.Equal(t, domain.AcceptAccepted, scan.store(t, c).Outcome)
	text := jobsAccept(t, c, "text")
	claim := func(scope domain.ClaimScope) string {
		job, err := c.ClaimJobInScope(ctx, "kinds", time.Minute, 5, "", true, false, false, scope)
		require.NoError(t, err)
		if job == nil {
			return ""
		}
		require.NoError(t, c.ReleaseJob(ctx, *job))
		return string(job.Document.ID)
	}
	const day = 24 * time.Hour
	for _, tc := range []struct {
		scope domain.ClaimScope
		want  string
	}{
		{domain.ClaimScope{Kind: domain.ClaimScans, Detection: true, MinAge: day}, string(scan.req.Document.ID)},
		{domain.ClaimScope{Kind: domain.ClaimScans, Text: true, MinAge: day}, ""},
		{domain.ClaimScope{Kind: domain.ClaimScans, Text: true}, string(scan.req.Document.ID)}, // Old enough.
		{domain.ClaimScope{Kind: domain.ClaimTexts, Text: true, MinAge: day}, string(text)},
		{domain.ClaimScope{Kind: domain.ClaimTexts, Detection: true, MinAge: day}, ""},
		{domain.ClaimScope{Kind: domain.ClaimTexts, Detection: true}, string(text)},
	} {
		require.Equal(t, tc.want, claim(tc.scope), "%+v", tc.scope)
	}
}

func TestFailedScanWithoutABucketNeedsAServerThatKeepsScans(t *testing.T) {
	c := scanDatabase(t)
	require.Equal(t, domain.AcceptAccepted, newScan(1, 1000).store(t, c).Outcome)
	require.NoError(t, c.FailJob(t.Context(), claimScan(t, c), "ocr: time ran out"))

	other := newScan(1, 1000).req
	other.Scan, other.RequireSource = nil, true
	require.Equal(t, domain.AcceptOCRUnavailable, acceptScan(t, c, other).Outcome)
	var jobs int
	require.NoError(t, c.Pool.QueryRow(t.Context(), `SELECT count(*) FROM ingest_jobs`).Scan(&jobs))
	require.Zero(t, jobs, "no worker of that server could read it")
}

func TestOnlyALiveLeaseReadsTheScan(t *testing.T) {
	c := scanDatabase(t)
	ctx := t.Context()
	require.Equal(t, domain.AcceptAccepted, newScan(1, 1000).store(t, c).Outcome)
	job := claimScan(t, c)
	for name, change := range map[string]func(*domain.Job){
		"earlier lifetime": func(j *domain.Job) { j.Incarnation = uuid.NewString() },
		"other lease":      func(j *domain.Job) { j.LeaseToken = uuid.NewString() },
		"other attempt":    func(j *domain.Job) { j.Attempts++ },
	} {
		stale := job
		change(&stale)
		_, _, err := c.WaitingScan(ctx, stale)
		require.ErrorIs(t, err, domain.ErrJobNotOwned, name)
	}
	_, err := c.Pool.Exec(ctx, `UPDATE ingest_jobs SET lease_until=clock_timestamp()-interval '1 second'`)
	require.NoError(t, err)
	_, _, err = c.WaitingScan(ctx, job)
	require.ErrorIs(t, err, domain.ErrJobNotOwned)
}

func TestOnlyTheServingLoginHasRightsOnScans(t *testing.T) {
	owner, serving, roles := restrictedDatabase(t)
	ctx := t.Context()
	require.ErrorContains(t, serving.UseStoredScans(ctx), "waiting_scans")
	require.NoError(t, serving.CleanScans(ctx), "without the rights there is nothing to remove")

	// Without the rights, a login that does not keep scans works as before.
	key := "documents/scan.pdf"
	req := jobsRequest("")
	req.Document.TextSource, req.Document.S3Key, req.Fingerprint = "ocr_pending", &key, "bucket"
	require.Equal(t, domain.AcceptAccepted, acceptScan(t, serving, req).Outcome)
	require.NoError(t, serving.StoreOCRText(ctx, claimScan(t, serving), "text of the other recognizer"))

	grantExecContext(ctx, t, owner, publishedServingSQL(t, roles, "grant-catalog.md", "public.waiting_scans"))
	require.NoError(t, serving.UseStoredScans(ctx))
	require.Equal(t, domain.AcceptAccepted, newScan(1, 1000).store(t, serving).Outcome)
	job := claimScan(t, serving)
	_, _, err := serving.WaitingScan(ctx, job)
	require.NoError(t, err)
	require.NoError(t, serving.StoreOCRText(ctx, job, "recognized text"))
	require.NoError(t, serving.CleanScans(ctx))
	require.Empty(t, storedScans(t, owner))

	for _, role := range servingRoles {
		for _, table := range []string{"waiting_scans", "removed_scans"} {
			var granted bool
			require.NoError(t, owner.Pool.QueryRow(ctx, `SELECT has_table_privilege($1,$2,'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')`, roles.name(role), table).Scan(&granted))
			require.Equal(t, role == "quarry_service", granted, fmt.Sprint(role, " on ", table))
		}
	}
	rows, err := owner.Pool.Query(ctx, `SELECT p.proname,p.prosecdef,p.proconfig @> ARRAY['search_path=pg_catalog, pg_temp'],
		EXISTS(SELECT 1 FROM aclexplode(COALESCE(p.proacl,acldefault('f',p.proowner))) a WHERE a.grantee=0)
		FROM pg_proc p WHERE p.proname IN ('remove_waiting_scan','record_removed_scan') ORDER BY 1`)
	require.NoError(t, err)
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		var definer, fixed, public bool
		require.NoError(t, rows.Scan(&name, &definer, &fixed, &public))
		require.True(t, definer && fixed, name)
		require.False(t, public, name)
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"record_removed_scan", "remove_waiting_scan"}, names)
}
