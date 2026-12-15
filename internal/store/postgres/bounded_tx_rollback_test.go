package postgres

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func prepareTestGrantBatch(t *testing.T, raw map[string]any) GrantBatch {
	t.Helper()
	body, err := json.Marshal(raw)
	require.NoError(t, err)
	batch, err := PrepareGrantBatch(bytes.NewReader(body))
	require.NoError(t, err)
	return batch
}

func TestBoundedTxRollsBackAfterCancellation(t *testing.T) {
	parallelDatabaseTest(t)
	c, observer, ctx := ingestRollbackDatabase(t, ingestTxTracer{})

	rawBatch := testGrantBatch(1)
	rawBatch["tenants"] = []grantEntry{{"tenant_id": uuid.NewString()}}
	batch := prepareTestGrantBatch(t, rawBatch)
	setReq := DocumentSetRequest{
		TenantID:    uuid.NewString(),
		OwnerID:     uuid.NewString(),
		DocumentIDs: []string{},
		MaxMembers:  10,
	}

	cases := []struct {
		name      string
		statement string
		prefix    string
		call      func(context.Context) error
	}{
		{
			name:      "ImportPreparedGrantBatch",
			statement: "grant_catalog_import_batch(",
			prefix:    "grant import interrupted: ",
			call: func(opCtx context.Context) error {
				_, err := c.ImportPreparedGrantBatch(opCtx, batch, false)
				return err
			},
		},
		{
			name:      "ActivateGrants",
			statement: "grant_catalog_activate_grants(",
			prefix:    "grants activation interrupted: ",
			call: func(opCtx context.Context) error {
				_, err := c.ActivateGrants(opCtx, false)
				return err
			},
		},
		{
			name:      "CreateDocumentSet",
			statement: "grant_catalog_create_document_set(",
			prefix:    "document set interrupted: ",
			call: func(opCtx context.Context) error {
				_, err := c.CreateDocumentSet(opCtx, setReq)
				return err
			},
		},
		{
			name:      "PurgeExpiredDocumentSets",
			statement: "grant_catalog_purge_document_sets(",
			prefix:    "document set interrupted: ",
			call: func(opCtx context.Context) error {
				_, err := c.PurgeExpiredDocumentSets(opCtx)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			watchdog, stopWatchdog := context.WithCancel(context.WithoutCancel(ctx))
			stopWatchdog()
			parent, cancel := context.WithCancel(ctx)
			defer cancel()
			trace := &ingestTxTrace{
				statement:       tc.statement,
				cancelOperation: cancel,
				operationPaused: make(chan ingestQueryObservation, 1),
				watchdog:        watchdog,
			}
			opCtx := context.WithValue(parent, ingestTraceKey{}, trace)
			err := tc.call(opCtx)
			require.ErrorIs(t, err, context.Canceled)
			require.True(t, strings.HasPrefix(err.Error(), tc.prefix), "unexpected error text: %q", err.Error())
			requirePromptRollbackWithin(ctx, t, c, observer, trace, pooledRollbackLimit)
			require.Zero(t, trace.commits)
		})
	}
}

func TestBoundedTxCommits(t *testing.T) {
	parallelDatabaseTest(t)
	c, _, ctx := ingestRollbackDatabase(t, ingestTxTracer{})

	_, err := c.ActivateDeletion(ctx)
	require.NoError(t, err)

	t.Run("ActivateGrants dry-run", func(t *testing.T) {
		trace := &ingestTxTrace{}
		opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
		res, actErr := c.ActivateGrants(opCtx, true)
		require.NoError(t, actErr)
		require.True(t, res.DryRun)
		require.Equal(t, "grants", res.AuthzMode)
		require.False(t, res.AlreadyActive)
		requireIngestCommit(t, trace)
	})

	var activation GrantsActivationResult
	t.Run("ActivateGrants", func(t *testing.T) {
		trace := &ingestTxTrace{}
		opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
		var actErr error
		activation, actErr = c.ActivateGrants(opCtx, false)
		require.NoError(t, actErr)
		require.False(t, activation.DryRun)
		require.Positive(t, activation.Revision)
		requireIngestCommit(t, trace)
	})

	tenantID := uuid.NewString()
	ownerID := uuid.NewString()
	rawBatch := testGrantBatch(activation.Revision)
	rawBatch["tenants"] = []grantEntry{{"tenant_id": tenantID}}
	rawBatch["principals"] = []grantEntry{grantPrincipal(tenantID, ownerID, "bounded-tx-owner", true)}
	batch := prepareTestGrantBatch(t, rawBatch)

	t.Run("ImportPreparedGrantBatch dry-run", func(t *testing.T) {
		trace := &ingestTxTrace{}
		opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
		res, impErr := c.ImportPreparedGrantBatch(opCtx, batch, true)
		require.NoError(t, impErr)
		require.True(t, res.DryRun)
		require.Positive(t, res.Revision)
		requireIngestCommit(t, trace)
	})

	t.Run("ImportPreparedGrantBatch", func(t *testing.T) {
		trace := &ingestTxTrace{}
		opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
		res, impErr := c.ImportPreparedGrantBatch(opCtx, batch, false)
		require.NoError(t, impErr)
		require.False(t, res.DryRun)
		require.Greater(t, res.Revision, activation.Revision)
		requireIngestCommit(t, trace)
	})

	t.Run("CreateDocumentSet", func(t *testing.T) {
		trace := &ingestTxTrace{}
		opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
		set, setErr := c.CreateDocumentSet(opCtx, DocumentSetRequest{
			TenantID:    tenantID,
			OwnerID:     ownerID,
			DocumentIDs: []string{},
			MaxMembers:  10,
		})
		require.NoError(t, setErr)
		require.NotEmpty(t, set.ID)
		require.NotEqual(t, uuid.Nil.String(), set.ID)
		requireIngestCommit(t, trace)
	})

	t.Run("PurgeExpiredDocumentSets", func(t *testing.T) {
		trace := &ingestTxTrace{}
		opCtx := context.WithValue(ctx, ingestTraceKey{}, trace)
		removed, purgeErr := c.PurgeExpiredDocumentSets(opCtx)
		require.NoError(t, purgeErr)
		require.GreaterOrEqual(t, removed, 0)
		requireIngestCommit(t, trace)
	})
}
