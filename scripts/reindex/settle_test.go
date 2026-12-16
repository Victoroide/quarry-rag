package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type settleCall struct {
	operation  uuid.UUID
	host       string
	watermarks map[string]uint64
}

type fakeJournal struct {
	candidates []pgstore.WriterSettlementCandidate
	listErr    error
	refuse     map[uuid.UUID]bool
	settleErr  error
	onSettle   func()
	calls      []settleCall
}

func (j *fakeJournal) WriterSettlementCandidates(_ context.Context, _ pgstore.WriterSettlementPosition, limit int) ([]pgstore.WriterSettlementCandidate, error) {
	if limit != settlementLimit {
		return nil, fmt.Errorf("unexpected limit %d", limit)
	}
	return j.candidates, j.listErr
}

func (j *fakeJournal) SettleWriterOperation(ctx context.Context, op, _ uuid.UUID, host string, watermarks map[string]uint64) (bool, error) {
	j.calls = append(j.calls, settleCall{operation: op, host: host, watermarks: watermarks})
	if j.onSettle != nil {
		j.onSettle()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if j.settleErr != nil {
		return false, j.settleErr
	}
	return !j.refuse[op], nil
}

type fakeWatermark struct {
	value uint64
	ok    bool
	err   error
}

type fakeReader struct {
	marks  map[string]fakeWatermark
	reads  []string
	onRead func()
}

func (r *fakeReader) NamespaceWatermark(_ context.Context, namespace string) (watermark uint64, ok bool, err error) {
	r.reads = append(r.reads, namespace)
	if r.onRead != nil {
		r.onRead()
	}
	mark := r.marks[namespace]
	return mark.value, mark.ok, mark.err
}

type fakeIndexes struct {
	readers map[string]*fakeReader
	errs    map[string]error
	opened  []string
	closed  int
}

func (f *fakeIndexes) open(_ context.Context, target, host string) (watermarkReader, func(), error) {
	key := target + "/" + host
	f.opened = append(f.opened, key)
	if err := f.errs[key]; err != nil {
		return nil, nil, err
	}
	reader, ok := f.readers[key]
	if !ok {
		return nil, nil, fmt.Errorf("unexpected index %s", key)
	}
	return reader, func() { f.closed++ }, nil
}

func blockedRow(reason string) pgstore.WriterSettlementCandidate {
	return pgstore.WriterSettlementCandidate{OperationID: uuid.New(), SenderID: uuid.New(), Kind: "delete",
		VectorStore: "pinecone", VectorTarget: "index-secret", VectorHost: "host-secret", Blocking: reason}
}

func pineconeRow(target, host string, lsns map[string]uint64) pgstore.WriterSettlementCandidate {
	row := pgstore.WriterSettlementCandidate{OperationID: uuid.New(), SenderID: uuid.New(), Kind: "reconcile",
		VectorStore: "pinecone", VectorTarget: target, VectorHost: host}
	for _, namespace := range []string{"ns-secret-a", "ns-secret-b", "ns-secret-c"} {
		if lsn, ok := lsns[namespace]; ok {
			row.Namespaces = append(row.Namespaces, namespace)
			row.RequiredLSNs = append(row.RequiredLSNs, lsn)
		}
	}
	return row
}

func resultsOf(rep *settlementReport) map[uuid.UUID]string {
	results := map[uuid.UUID]string{}
	for _, entry := range rep.Operations {
		results[entry.OperationID] = entry.Result
	}
	return results
}

// settlementFixture lists one row for every result of a pass.
type settlementFixture struct {
	journal *fakeJournal
	indexes *fakeIndexes
	reader  *fakeReader
	want    map[uuid.UUID]string
	plain   uuid.UUID
	indexed uuid.UUID
	refused uuid.UUID
}

func newSettlementFixture() *settlementFixture {
	f := &settlementFixture{want: map[uuid.UUID]string{}}
	var rows []pgstore.WriterSettlementCandidate
	add := func(row pgstore.WriterSettlementCandidate, want string) uuid.UUID {
		rows = append(rows, row)
		f.want[row.OperationID] = want
		return row.OperationID
	}
	for _, reason := range []string{"not_released", "generation_changed", "sql_unconfirmed", "attempts_unrecorded",
		"attempt_pending", "attempt_unconfirmed", "lsn_missing"} {
		add(blockedRow(reason), reason)
	}
	plain := blockedRow("")
	plain.Kind = "held_release"
	f.plain = add(plain, settlementSettled)
	f.indexed = add(pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-a": 987654321}), settlementSettled)
	add(pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-a": 987654322}), settlementWatermarkBehind)
	add(pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-a": 1, "ns-secret-b": 1}), settlementWatermarkUnavailable)
	f.refused = add(pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-a": 5, "ns-secret-c": 3}), settlementRefused)
	add(pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-c": 2, "ns-secret-b": 1}), settlementWatermarkUnavailable)
	postgresRow := pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-a": 1})
	postgresRow.VectorStore = "postgres"
	add(postgresRow, settlementHostMismatch)
	add(pineconeRow("index-secret", "", map[string]uint64{"ns-secret-a": 1}), settlementHostMismatch)
	add(pineconeRow("drifted-secret", "host-secret", map[string]uint64{"ns-secret-a": 1}), settlementHostMismatch)
	add(pineconeRow("down-secret", "host-secret", map[string]uint64{"ns-secret-a": 1}), settlementWatermarkUnavailable)
	add(pineconeRow("down-secret", "host-secret", map[string]uint64{"ns-secret-b": 1}), settlementWatermarkUnavailable)

	f.reader = &fakeReader{marks: map[string]fakeWatermark{
		"ns-secret-a": {value: 987654321, ok: true},
		"ns-secret-b": {err: errors.New("pinecone: HTTP data plane returned 500")},
		"ns-secret-c": {value: 3, ok: true},
	}}
	f.journal = &fakeJournal{candidates: rows, refuse: map[uuid.UUID]bool{f.refused: true}}
	f.indexes = &fakeIndexes{
		readers: map[string]*fakeReader{"index-secret/host-secret": f.reader},
		errs: map[string]error{
			"drifted-secret/host-secret": fmt.Errorf("%w: index moved", pgstore.ErrGenerationDrift),
			"down-secret/host-secret":    errors.New("pinecone: describe index: unavailable"),
		},
	}
	return f
}

func TestSettleWritersResults(t *testing.T) {
	f := newSettlementFixture()
	rep, err := settleWriters(t.Context(), f.journal, f.indexes.open, true)
	require.NoError(t, err)
	require.Equal(t, f.want, resultsOf(rep), "one result per row")
	require.Len(t, rep.Operations, len(f.journal.candidates))
	for i, entry := range rep.Operations {
		require.Equal(t, f.journal.candidates[i].OperationID, entry.OperationID, "rows keep start order")
		require.Equal(t, f.journal.candidates[i].SenderID, entry.SenderID)
		require.Equal(t, f.journal.candidates[i].Kind, entry.Kind)
	}
	require.True(t, rep.Applied)
	require.False(t, rep.More)
	require.Equal(t, len(f.journal.candidates), rep.Candidates)
	require.Equal(t, 2, rep.Settled)
	require.Equal(t, map[string]int{
		"not_released": 1, "generation_changed": 1, "sql_unconfirmed": 1, "attempts_unrecorded": 1,
		"attempt_pending": 1, "attempt_unconfirmed": 1, "lsn_missing": 1,
		settlementWatermarkBehind: 1, settlementWatermarkUnavailable: 4, settlementRefused: 1, settlementHostMismatch: 3,
	}, rep.Kept)

	require.Equal(t, []string{"ns-secret-a", "ns-secret-b", "ns-secret-c"}, f.reader.reads, "each namespace is read once per index")
	require.Equal(t, []string{"index-secret/host-secret", "drifted-secret/host-secret", "down-secret/host-secret"}, f.indexes.opened,
		"one connection per pinned index, none for a store or host that cannot match")
	require.Equal(t, 1, f.indexes.closed)
	require.Equal(t, []string{"writer settlement cannot read watermarks: pinecone: describe index: unavailable"}, rep.reasons,
		"a connection failure is reported once")
	require.Equal(t, []settleCall{
		{operation: f.plain, host: "", watermarks: nil},
		{operation: f.indexed, host: "host-secret", watermarks: map[string]uint64{"ns-secret-a": 987654321}},
		{operation: f.refused, host: "host-secret", watermarks: map[string]uint64{"ns-secret-a": 987654321, "ns-secret-c": 3}},
	}, f.journal.calls, "only rows whose evidence is complete reach the database")
}

func TestSettleWritersDryRun(t *testing.T) {
	f := newSettlementFixture()
	rep, err := settleWriters(t.Context(), f.journal, f.indexes.open, false)
	require.NoError(t, err)
	require.Empty(t, f.journal.calls, "a dry run never settles")
	require.False(t, rep.Applied)
	require.Zero(t, rep.Settled)
	results := resultsOf(rep)
	for operation, want := range f.want {
		if want == settlementSettled || want == settlementRefused {
			want = settlementEligible
		}
		require.Equal(t, want, results[operation])
	}
	require.NotContains(t, rep.Kept, settlementEligible)
}

func TestSettlementReportPrivacy(t *testing.T) {
	f := newSettlementFixture()
	rep, err := settleWriters(t.Context(), f.journal, f.indexes.open, true)
	require.NoError(t, err)
	data, err := json.Marshal(controlReport{Action: string(actionSettle), Settlement: rep})
	require.NoError(t, err)
	for _, secret := range []string{"secret", "987654321", "987654322"} {
		require.NotContains(t, string(data), secret)
	}
	var decoded struct {
		Settlement struct {
			Operations []map[string]any `json:"operations"`
		} `json:"settlement"`
	}
	require.NoError(t, json.Unmarshal(data, &decoded))
	for _, entry := range decoded.Settlement.Operations {
		require.Len(t, entry, 4)
		for _, key := range []string{"operation_id", "sender_id", "kind", "result"} {
			require.Contains(t, entry, key)
		}
	}
}

func TestSettleWritersStopsReadingAThrottledHost(t *testing.T) {
	rows := []pgstore.WriterSettlementCandidate{
		pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-a": 1, "ns-secret-b": 1}),
		pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-c": 1}),
		pineconeRow("other-secret", "host-secret", map[string]uint64{"ns-secret-c": 1}),
	}
	throttled := &fakeReader{marks: map[string]fakeWatermark{
		"ns-secret-a": {err: fmt.Errorf("%w: 429", pcstore.ErrWatermarkThrottled)},
		"ns-secret-b": {value: 1, ok: true},
		"ns-secret-c": {value: 1, ok: true},
	}}
	other := &fakeReader{marks: map[string]fakeWatermark{"ns-secret-c": {value: 1, ok: true}}}
	indexes := &fakeIndexes{readers: map[string]*fakeReader{"index-secret/host-secret": throttled, "other-secret/host-secret": other}}
	journal := &fakeJournal{candidates: rows}
	rep, err := settleWriters(t.Context(), journal, indexes.open, true)
	require.NoError(t, err)
	require.Equal(t, []string{"ns-secret-a"}, throttled.reads, "no read after a throttled reply")
	require.Equal(t, []string{"ns-secret-c"}, other.reads, "another index is still read")
	require.Equal(t, map[uuid.UUID]string{
		rows[0].OperationID: settlementWatermarkUnavailable,
		rows[1].OperationID: settlementWatermarkUnavailable,
		rows[2].OperationID: settlementSettled,
	}, resultsOf(rep))
	require.Len(t, journal.calls, 1)
}

func TestSettleWritersReportsMoreRows(t *testing.T) {
	rows := make([]pgstore.WriterSettlementCandidate, settlementLimit)
	for i := range rows {
		rows[i] = blockedRow("not_released")
	}
	rep, err := settleWriters(t.Context(), &fakeJournal{candidates: rows}, nil, true)
	require.NoError(t, err)
	require.True(t, rep.More)
	require.Equal(t, settlementLimit, rep.Candidates)
	require.Equal(t, map[string]int{"not_released": settlementLimit}, rep.Kept)

	rep, err = settleWriters(t.Context(), &fakeJournal{candidates: rows[:settlementLimit-1]}, nil, true)
	require.NoError(t, err)
	require.False(t, rep.More)

	rep, err = settleWriters(t.Context(), &fakeJournal{}, nil, true)
	require.NoError(t, err)
	require.Equal(t, &settlementReport{Applied: true}, rep, "an empty journal has nothing to report")
}

func TestSettleWritersCancellation(t *testing.T) {
	t.Run("during a watermark read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		blocked := blockedRow("lsn_missing")
		rows := []pgstore.WriterSettlementCandidate{
			blocked,
			pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-a": 1}),
			pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-b": 1}),
		}
		reader := &fakeReader{marks: map[string]fakeWatermark{"ns-secret-a": {value: 1, ok: true}}, onRead: cancel}
		indexes := &fakeIndexes{readers: map[string]*fakeReader{"index-secret/host-secret": reader}}
		journal := &fakeJournal{candidates: rows}
		rep, err := settleWriters(ctx, journal, indexes.open, true)
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, rep)
		require.Equal(t, map[uuid.UUID]string{blocked.OperationID: "lsn_missing"}, resultsOf(rep), "the rows decided so far")
		require.Equal(t, []string{"ns-secret-a"}, reader.reads)
		require.Empty(t, journal.calls)
		require.Equal(t, 1, indexes.closed)
	})

	t.Run("between settlements", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first, second := blockedRow(""), blockedRow("")
		journal := &fakeJournal{candidates: []pgstore.WriterSettlementCandidate{first, second}}
		journal.onSettle = cancel
		rep, err := settleWriters(ctx, journal, nil, true)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, resultsOf(rep), "a settlement whose reply was lost to cancellation has no result")
		require.Len(t, journal.calls, 1)
	})
}

func TestSettleWritersFailures(t *testing.T) {
	listErr := errors.New("list failed")
	rep, err := settleWriters(t.Context(), &fakeJournal{listErr: listErr}, nil, true)
	require.ErrorIs(t, err, listErr)
	require.Nil(t, rep, "nothing was examined")

	settleErr := errors.New("connection reset")
	first, second := blockedRow("not_released"), blockedRow("")
	journal := &fakeJournal{candidates: []pgstore.WriterSettlementCandidate{first, second}, settleErr: settleErr}
	rep, err = settleWriters(t.Context(), journal, nil, true)
	require.ErrorIs(t, err, settleErr)
	require.ErrorContains(t, err, second.OperationID.String())
	require.Equal(t, map[uuid.UUID]string{first.OperationID: "not_released"}, resultsOf(rep))
}

func TestSettleWritersOptions(t *testing.T) {
	opts, err := parse(t, "-settle-writers")
	require.NoError(t, err)
	require.Equal(t, actionSettle, opts.action())
	require.False(t, opts.Apply)
	opts, err = parse(t, "-settle-writers", "-apply")
	require.NoError(t, err)
	require.Equal(t, actionSettle, opts.action(), "-apply settles instead of staging")
	require.True(t, opts.Apply)

	for _, args := range [][]string{
		{"-settle-writers", "-freeze", "-generation", "g2"},
		{"-settle-writers", "-thaw"},
		{"-settle-writers", "-verify"},
		{"-settle-writers", "-activate"},
		{"-settle-writers", "-attest-source"},
	} {
		_, err = parse(t, args...)
		require.ErrorContains(t, err, "choose at most one of -verify, -freeze, -thaw, -activate, -attest-source and -settle-writers", args)
	}
	for _, args := range [][]string{
		{"-settle-writers", "-generation", "g2"},
		{"-settle-writers", "-profile", "p.json"},
		{"-settle-writers", "-apply", "-generation", "g2", "-profile", "p.json"},
	} {
		_, err = parse(t, args...)
		require.ErrorContains(t, err, "-settle-writers takes no -generation and no -profile", args)
	}
	_, err = parse(t, "-settle-writers", "-query-fixtures", "q.json")
	require.ErrorContains(t, err, "-query-fixtures applies only to -verify")
}
