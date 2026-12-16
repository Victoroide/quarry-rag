package main

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	settlementIndex = "fixture-index"
	settlementHost  = "fixture-host"
)

// settlementDB returns a migrated database whose barrier is on and whose
// legacy generation is bound to a Pinecone index.
func settlementDB(t *testing.T) *pgstore.Client {
	t.Helper()
	pg := vectorDB(t)
	_, err := pg.Pool.Exec(t.Context(), `SELECT vector_bind_legacy($1,$2,$3)`, "pinecone", settlementIndex, settlementHost)
	require.NoError(t, err)
	_, err = pg.Pool.Exec(t.Context(), `UPDATE vector_state SET writer_operations_enabled=TRUE`)
	require.NoError(t, err)
	return pg
}

type journalAttempt struct {
	provider  string
	namespace *string
	outcome   string
	lsn       *string
}

// journalOperation enrolls an operation, records its attempts and, when
// release is set, releases it as an unsettled sender would.
func journalOperation(t *testing.T, pg *pgstore.Client, release bool, attempts ...journalAttempt) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	operation, sender := uuid.New(), uuid.New()
	sqlTrue := func(query string, args ...any) {
		t.Helper()
		var ok bool
		require.NoError(t, pg.Pool.QueryRow(ctx, query, args...).Scan(&ok))
		require.True(t, ok, query)
	}
	sqlTrue(`SELECT vector_writer_operation_begin($1,$2,'legacy','reconcile','scoped','worker',1,$3)`, operation, sender, time.Now())
	for i, attempt := range attempts {
		sqlTrue(`SELECT vector_writer_operation_attempt($1,$2,$3,$4,$5)`, operation, sender, i+1, attempt.provider, attempt.namespace)
		sqlTrue(`SELECT vector_writer_operation_attempt_reply($1,$2,$3,$4,$5::text::numeric,NULL)`, operation, sender, i+1, attempt.outcome, attempt.lsn)
	}
	if release {
		sqlTrue(`SELECT vector_writer_operation_release($1,$2,false)`, operation, sender)
	}
	return operation
}

func settleableOperation(t *testing.T, pg *pgstore.Client) uuid.UUID {
	t.Helper()
	namespace := "ns"
	return journalOperation(t, pg, true,
		journalAttempt{provider: "s3", outcome: "acknowledged"},
		journalAttempt{provider: "pinecone", namespace: &namespace, outcome: "rejected"})
}

func journalCount(t *testing.T, pg *pgstore.Client) int {
	t.Helper()
	var count int
	require.NoError(t, pg.Pool.QueryRow(t.Context(), `SELECT count(*) FROM vector_writer_operations`).Scan(&count))
	return count
}

// settlementDeps fails the test if a Pinecone index is opened.
func settlementDeps(t *testing.T, pg *pgstore.Client) deps {
	return deps{cfg: testConfig(), pg: pg, open: func(context.Context, targetSpec) (vectorTarget, func(), string, error) {
		t.Error("no index is opened for rows without Pinecone sequence numbers")
		return nil, nil, "", context.Canceled
	}}
}

type settlementOutput struct {
	Applied    bool              `json:"applied"`
	Frozen     bool              `json:"frozen"`
	Reasons    []string          `json:"reasons"`
	Settlement *settlementReport `json:"settlement"`
}

func runSettlement(t *testing.T, d deps, opts options) (settlementOutput, error) {
	t.Helper()
	var out bytes.Buffer
	err := execute(t.Context(), d, opts, &out, time.Millisecond)
	var report settlementOutput
	if out.Len() > 0 {
		require.NoError(t, json.Unmarshal(out.Bytes(), &report), out.String())
	}
	return report, err
}

func settleOptions(apply bool) options {
	opts := defaultOptions()
	opts.SettleWriters, opts.Apply = true, apply
	return opts
}

func TestSettleWritersEndToEnd(t *testing.T) {
	pg := settlementDB(t)
	operation := settleableOperation(t, pg)
	d := settlementDeps(t, pg)

	report, err := runSettlement(t, d, settleOptions(false))
	require.NoError(t, err)
	require.False(t, report.Applied)
	require.Equal(t, 1, report.Settlement.Candidates)
	require.Equal(t, []settlementEntry{{OperationID: operation, SenderID: report.Settlement.Operations[0].SenderID, Kind: "reconcile", Result: settlementEligible}},
		report.Settlement.Operations)
	require.Equal(t, 1, journalCount(t, pg), "listing changes nothing")

	report, err = runSettlement(t, d, settleOptions(true))
	require.NoError(t, err)
	require.True(t, report.Applied)
	require.Equal(t, 1, report.Settlement.Settled)
	require.Equal(t, settlementSettled, report.Settlement.Operations[0].Result)
	require.Zero(t, journalCount(t, pg))

	report, err = runSettlement(t, d, freezeOptions("g2", true))
	require.NoError(t, err)
	require.True(t, report.Applied)
	require.True(t, report.Frozen)

	pg = settlementDB(t)
	d = settlementDeps(t, pg)
	namespace := "ns"
	kept := journalOperation(t, pg, true,
		journalAttempt{provider: "pinecone", namespace: &namespace, outcome: "unconfirmed"})
	next := settleableOperation(t, pg)
	firstRows, err := pg.WriterSettlementCandidates(t.Context(), pgstore.WriterSettlementPosition{}, 1)
	require.NoError(t, err)
	require.Len(t, firstRows, 1)
	require.Equal(t, kept, firstRows[0].OperationID)

	opts := settleOptions(true)
	opts.SettleAfter = firstRows[0].Position()
	report, err = runSettlement(t, d, opts)
	require.NoError(t, err)
	require.True(t, report.Applied)
	require.Equal(t, 1, report.Settlement.Candidates)
	require.Equal(t, 1, report.Settlement.Settled)
	require.False(t, report.Settlement.More)
	require.Empty(t, report.Settlement.NextSettleAfter)
	require.Len(t, report.Settlement.Operations, 1)
	require.Equal(t, next, report.Settlement.Operations[0].OperationID)
	require.Equal(t, settlementSettled, report.Settlement.Operations[0].Result)
	require.Equal(t, 1, journalCount(t, pg), "the skipped kept row stays in the journal")
}

func TestFreezeSettlesFirst(t *testing.T) {
	t.Run("a preview does not settle", func(t *testing.T) {
		pg := settlementDB(t)
		settleableOperation(t, pg)
		report, err := runSettlement(t, settlementDeps(t, pg), freezeOptions("g2", false))
		require.NoError(t, err)
		require.Nil(t, report.Settlement)
		require.Equal(t, 1, journalCount(t, pg))
	})

	t.Run("settled rows no longer block the freeze", func(t *testing.T) {
		pg := settlementDB(t)
		settleableOperation(t, pg)
		report, err := runSettlement(t, settlementDeps(t, pg), freezeOptions("g2", true))
		require.NoError(t, err)
		require.True(t, report.Applied)
		require.True(t, report.Frozen)
		require.Equal(t, 1, report.Settlement.Settled)
		require.Empty(t, report.Reasons)
		require.Zero(t, journalCount(t, pg))
	})

	t.Run("a settlement failure does not prevent the freeze", func(t *testing.T) {
		pg := settlementDB(t)
		_, err := pg.Pool.Exec(t.Context(), `DROP FUNCTION vector_writer_operation_settle(uuid,uuid,text,text[],numeric[])`)
		require.NoError(t, err)
		report, err := runSettlement(t, settlementDeps(t, pg), freezeOptions("g2", true))
		require.NoError(t, err)
		require.True(t, report.Applied)
		require.True(t, report.Frozen)
		require.Nil(t, report.Settlement)
		require.Equal(t, []string{"writer settlement skipped: postgres: writer settlement is unavailable: vector_writer_operation_settle is missing; apply migration 050"},
			report.Reasons)
	})

	t.Run("kept rows still refuse the freeze", func(t *testing.T) {
		pg := settlementDB(t)
		namespace := "ns"
		journalOperation(t, pg, true, journalAttempt{provider: "pinecone", namespace: &namespace, outcome: "acknowledged"})
		report, err := runSettlement(t, settlementDeps(t, pg), freezeOptions("g2", true))
		var pending *pgstore.ErrWriterOperationsPending
		require.ErrorAs(t, err, &pending)
		require.Equal(t, settlementOutput{}, report, "a refused freeze stays a bare error")
		require.Equal(t, 1, journalCount(t, pg))

		report, err = runSettlement(t, settlementDeps(t, pg), settleOptions(false))
		require.NoError(t, err)
		require.Equal(t, map[string]int{"lsn_missing": 1}, report.Settlement.Kept, "-settle-writers explains the kept row")
	})
}

func TestSettleWritersPagesEndToEnd(t *testing.T) {
	pg := settlementDB(t)
	namespace := "ns"
	var kept []uuid.UUID
	for range 3 {
		kept = append(kept, journalOperation(t, pg, true,
			journalAttempt{provider: "pinecone", namespace: &namespace, outcome: "unconfirmed"}))
	}
	operation := settleableOperation(t, pg)

	rep, err := settleWriters(t.Context(), pg, settlementDeps(t, pg).openActiveWatermarks, true, settlementPaging{rows: 2, pages: 10})
	require.NoError(t, err)
	require.False(t, rep.More)
	require.Equal(t, 4, rep.Candidates)
	require.Equal(t, 1, rep.Settled)
	require.Equal(t, map[string]int{"attempt_unconfirmed": 3}, rep.Kept)
	results := make([]uuid.UUID, 0, len(rep.Operations))
	for _, entry := range rep.Operations {
		results = append(results, entry.OperationID)
	}
	require.Equal(t, append(kept, operation), results, "the pass reports the journal in start order across pages")
	require.Equal(t, settlementSettled, rep.Operations[3].Result)
	require.Equal(t, 3, journalCount(t, pg), "the row behind the kept head is removed")
	var remaining int
	require.NoError(t, pg.Pool.QueryRow(t.Context(), `SELECT count(*) FROM vector_writer_operations WHERE operation_id = ANY($1)`, kept).Scan(&remaining))
	require.Equal(t, 3, remaining)
}

func TestSettleWritersContinuesEndToEnd(t *testing.T) {
	pg := settlementDB(t)
	namespace := "ns"
	var kept []uuid.UUID
	for range 3 {
		kept = append(kept, journalOperation(t, pg, true,
			journalAttempt{provider: "pinecone", namespace: &namespace, outcome: "unconfirmed"}))
	}
	operation := settleableOperation(t, pg)

	first, err := settleWriters(t.Context(), pg, settlementDeps(t, pg).openActiveWatermarks, true, settlementPaging{rows: 1, pages: 2})
	require.NoError(t, err)
	require.True(t, first.More)
	require.NotEmpty(t, first.NextSettleAfter)
	require.Equal(t, 2, first.Candidates)
	require.Zero(t, first.Settled)
	require.Equal(t, map[string]int{"attempt_unconfirmed": 2}, first.Kept)
	firstIDs := make([]uuid.UUID, 0, len(first.Operations))
	for _, entry := range first.Operations {
		firstIDs = append(firstIDs, entry.OperationID)
	}
	require.Equal(t, kept[:2], firstIDs)

	after, err := parseSettlementPosition(first.NextSettleAfter)
	require.NoError(t, err)
	second, err := settleWriters(t.Context(), pg, settlementDeps(t, pg).openActiveWatermarks, true, settlementPaging{rows: 1, pages: 10, after: after})
	require.NoError(t, err)
	require.False(t, second.More)
	require.Empty(t, second.NextSettleAfter)
	require.Equal(t, 2, second.Candidates)
	require.Equal(t, 1, second.Settled)
	require.Equal(t, map[string]int{"attempt_unconfirmed": 1}, second.Kept)
	secondIDs := make([]uuid.UUID, 0, len(second.Operations))
	for _, entry := range second.Operations {
		secondIDs = append(secondIDs, entry.OperationID)
	}
	require.Equal(t, []uuid.UUID{kept[2], operation}, secondIDs, "continuation neither repeats nor skips a row")
	require.Equal(t, settlementSettled, second.Operations[1].Result)
	require.Equal(t, 3, journalCount(t, pg))
	var remaining int
	require.NoError(t, pg.Pool.QueryRow(t.Context(), `SELECT count(*) FROM vector_writer_operations WHERE operation_id = ANY($1)`, kept).Scan(&remaining))
	require.Equal(t, 3, remaining)
}

func TestSettleWritersUnavailableIsACommandError(t *testing.T) {
	pg := settlementDB(t)
	// The single-page function of migration 050 depends on it and goes too.
	_, err := pg.Pool.Exec(t.Context(), `DROP FUNCTION vector_writer_operation_settlement_candidates(timestamptz,uuid,integer) CASCADE`)
	require.NoError(t, err)
	report, err := runSettlement(t, settlementDeps(t, pg), settleOptions(true))
	require.ErrorIs(t, err, pgstore.ErrWriterSettlementUnavailable)
	require.Nil(t, report.Settlement)
	require.Equal(t, []string{"writer settlement stopped: postgres: writer settlement is unavailable: vector_writer_operation_settlement_candidates is missing; apply migration 054"},
		report.Reasons)
}

func TestOpenActiveWatermarksChecksTheActiveTarget(t *testing.T) {
	pg := settlementDB(t)
	cfg := testConfig()
	cfg.IndexVisibilityMode = "lsn"
	var opened []targetSpec
	resolved := settlementHost
	d := deps{cfg: cfg, pg: pg, open: func(_ context.Context, spec targetSpec) (vectorTarget, func(), string, error) {
		opened = append(opened, spec)
		client := pcstore.NewClientForIndex(pcstore.NewMemoryIndex(testDims), testConfig(), resolved)
		return pineconeStore{client}, func() {}, resolved, nil
	}}

	for name, test := range map[string]struct{ target, host string }{
		"other index": {"other-index", settlementHost},
		"other host":  {settlementIndex, "other-host"},
		"no host":     {settlementIndex, ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := d.openActiveWatermarks(t.Context(), test.target, test.host)
			require.ErrorIs(t, err, pgstore.ErrGenerationDrift)
			require.Empty(t, opened, "nothing is opened for a row that cannot match")
		})
	}

	t.Run("without lsn mode", func(t *testing.T) {
		withoutLSN := d
		withoutLSN.cfg = testConfig()
		_, _, err := withoutLSN.openActiveWatermarks(t.Context(), settlementIndex, settlementHost)
		require.ErrorContains(t, err, "INDEX_VISIBILITY_MODE=lsn")
		require.NotErrorIs(t, err, pgstore.ErrGenerationDrift)
		require.Empty(t, opened)
	})

	t.Run("legacy binding", func(t *testing.T) {
		reader, closeReader, err := d.openActiveWatermarks(t.Context(), settlementIndex, settlementHost)
		require.NoError(t, err)
		defer closeReader()
		require.Equal(t, []targetSpec{{Store: "pinecone", Target: settlementIndex, Generation: "legacy", Dimensions: testDims}}, opened,
			"the legacy binding uses the configured dimension, which the client checks against the index")
		_, ok, err := reader.NamespaceWatermark(t.Context(), "ns")
		require.NoError(t, err)
		require.False(t, ok, "a client without the HTTP plane has no watermark")
	})

	t.Run("moved index", func(t *testing.T) {
		resolved = "moved-host"
		_, _, err := d.openActiveWatermarks(t.Context(), settlementIndex, settlementHost)
		require.ErrorIs(t, err, pgstore.ErrGenerationDrift)
	})
}
