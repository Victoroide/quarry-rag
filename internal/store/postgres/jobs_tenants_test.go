package postgres

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

// grantsFixture is an owned fixture on a database in grants mode.
func grantsFixture(t *testing.T) *ownedFixture {
	t.Helper()
	f := newOwnedFixture(t)
	_, err := f.c.ActivateDeletion(t.Context())
	require.NoError(t, err)
	_, err = f.c.ActivateGrants(t.Context(), false)
	require.NoError(t, err)
	f.c.SetAuthzMode("grants")
	return f
}

// queue accepts count documents of p and returns their IDs, the oldest first.
func (f *ownedFixture) queue(t *testing.T, p domain.Principal, count int) []domain.DocumentID {
	t.Helper()
	ids := make([]domain.DocumentID, count)
	for i := range ids {
		req := ownedRequest(p, "", fmt.Sprintf("document %d of %s", i, p.ID))
		require.Equal(t, domain.AcceptAccepted, f.accept(t, req).Outcome)
		ids[i] = req.Document.ID
	}
	return ids
}

func TestAcceptLimitsTheJobsOfATenantToTheFreePlaces(t *testing.T) {
	f := newOwnedFixture(t)
	accept := func(p domain.Principal, content string) domain.AcceptOutcome {
		t.Helper()
		req := ownedRequest(p, "", content)
		req.MaxPending = 6
		return f.accept(t, req).Outcome
	}
	for i := range 3 {
		require.Equal(t, domain.AcceptAccepted, accept(f.owner, fmt.Sprintf("document %d", i)))
	}
	require.Equal(t, domain.AcceptQueueFull, accept(f.owner, "fourth document"), "3 jobs, 3 free places")
	require.Equal(t, domain.AcceptQueueFull, accept(f.peer, "document of a colleague"), "principals of a tenant share its places")

	require.Equal(t, domain.AcceptAccepted, accept(f.outsider, "first document of the other tenant"))
	require.Equal(t, domain.AcceptAccepted, accept(f.outsider, "second document of the other tenant"))
	require.Equal(t, domain.AcceptQueueFull, accept(f.outsider, "third document of the other tenant"), "2 jobs, 1 free place")

	_, err := f.c.Pool.Exec(t.Context(), `DELETE FROM ingest_jobs j USING grant_catalog_document_ownership o
		WHERE o.document_id=j.document_id AND o.tenant_id=$1::uuid`, f.otherTenant)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptQueueFull, accept(f.owner, "still as many jobs as free places"))
	_, err = f.c.Pool.Exec(t.Context(), `DELETE FROM ingest_jobs WHERE document_id=(SELECT document_id FROM ingest_jobs LIMIT 1)`)
	require.NoError(t, err)
	require.Equal(t, domain.AcceptAccepted, accept(f.peer, "2 jobs, 4 free places"))
}

func TestAcceptLimitsTheRetriesOfATenantToTheFreePlaces(t *testing.T) {
	f := newOwnedFixture(t)
	req := ownedRequest(f.owner, "", "retry text")
	require.Equal(t, domain.AcceptAccepted, f.accept(t, req).Outcome)
	require.NoError(t, f.c.FailJob(t.Context(), *f.claim(t), "provider failed"))
	f.queue(t, f.peer, 2)

	retry := suppliedOwnedRequest(f.owner, "", "retry text", string(req.Document.ID), req.Owner.Incarnation)
	retry.MaxPending = 4
	require.Equal(t, domain.AcceptQueueFull, f.accept(t, retry).Outcome, "2 jobs, 2 free places")
	retry.MaxPending = 5
	require.Equal(t, domain.AcceptRequeued, f.accept(t, retry).Outcome, "2 jobs, 3 free places")
}

func TestAcceptCountsJobsWithoutATenantOnlyInTheQueue(t *testing.T) {
	f := newOwnedFixture(t)
	for i := range 3 {
		content := fmt.Sprintf("document %d without a tenant", i)
		req := ownedRequest(f.owner, "", content)
		req.Owner = nil
		req.MaxPending = 4
		require.Equal(t, domain.AcceptAccepted, f.accept(t, req).Outcome)
	}
	req := ownedRequest(f.owner, "", "document of a tenant")
	req.MaxPending = 4
	require.Equal(t, domain.AcceptAccepted, f.accept(t, req).Outcome, "no job, 1 free place")
}

func TestAcceptCountsHistoricalDocumentsForTheirTenant(t *testing.T) {
	f := newOwnedFixture(t)
	var assignments []grantEntry
	for i := range 3 {
		id := uuid.NewString()
		grantExec(t, f.c, `INSERT INTO documents(id,content,status,incarnation) VALUES($1,$2,'processing',NULL)`, id, fmt.Sprintf("historical document %d", i))
		grantExec(t, f.c, `INSERT INTO ingest_jobs(document_id) VALUES($1)`, id)
		assignments = append(assignments, grantAssignment(t, f.c, f.tenant, f.owner.ID, id))
	}
	f.importBatch(t, func(b map[string]any) { b["assignments"] = assignments })
	accept := func(p domain.Principal) domain.AcceptOutcome {
		t.Helper()
		req := ownedRequest(p, "", "document of "+p.ID)
		req.MaxPending = 6
		return f.accept(t, req).Outcome
	}
	require.Equal(t, domain.AcceptQueueFull, accept(f.owner), "3 jobs, 3 free places")
	require.Equal(t, domain.AcceptAccepted, accept(f.outsider), "no job, 3 free places")
	require.Equal(t, f.tenant, f.claim(t).Tenant)
}

func TestClaimPrefersTheTenantWithFewerRunningJobs(t *testing.T) {
	f := grantsFixture(t)
	first := f.queue(t, f.owner, 5)
	second := f.queue(t, f.outsider, 2)

	claimed := map[string][]domain.DocumentID{}
	for range 4 {
		job := f.claim(t)
		claimed[job.Tenant] = append(claimed[job.Tenant], job.Document.ID)
	}
	require.Equal(t, first[:2], claimed[f.tenant], "the oldest documents of a tenant come first")
	require.Equal(t, second, claimed[f.otherTenant])
	for _, id := range first[2:] {
		require.Equal(t, id, f.claim(t).Document.ID)
	}
	job, err := f.c.ClaimJob(t.Context(), "worker", time.Minute, 5)
	require.NoError(t, err)
	require.Nil(t, job)
}

func TestClaimTakesTurnsBetweenTenantsWithoutRunningJobs(t *testing.T) {
	f := grantsFixture(t)
	f.queue(t, f.owner, 40)
	last := f.queue(t, f.outsider, 1)[0]
	claims := 0
	for {
		job := f.claim(t)
		claims++
		if job.Document.ID == last {
			break
		}
		require.NoError(t, f.c.FailJob(t.Context(), *job, "done"))
	}
	require.LessOrEqual(t, claims, 40, "both tenants get their turn")
}

func TestClaimIgnoresTenantsOutsideGrantsMode(t *testing.T) {
	f := newOwnedFixture(t)
	want := append(f.queue(t, f.owner, 3), f.queue(t, f.outsider, 1)...)
	for _, id := range want {
		require.Equal(t, id, f.claim(t).Document.ID, "the oldest document comes first")
	}
}
