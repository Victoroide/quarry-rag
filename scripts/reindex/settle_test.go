package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// fakeJournal lists its rows the way the database does: in start order,
// strictly after the given position and up to the limit. A settled row is
// removed, so a later page never lists it.
type fakeJournal struct {
	candidates []pgstore.WriterSettlementCandidate
	listErr    error
	// failList, when set, fails the listing with the given 1-based number.
	failList  func(listing int) error
	onList    func(listing int)
	refuse    map[uuid.UUID]bool
	settleErr error
	onSettle  func()
	calls     []settleCall
	listings  []pgstore.WriterSettlementPosition
	events    []string
	settled   map[uuid.UUID]bool
}

func comparePositions(a, b pgstore.WriterSettlementPosition) int {
	if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
		return c
	}
	return bytes.Compare(a.OperationID[:], b.OperationID[:])
}

func (j *fakeJournal) WriterSettlementCandidates(_ context.Context, after pgstore.WriterSettlementPosition, limit int) ([]pgstore.WriterSettlementCandidate, error) {
	j.listings = append(j.listings, after)
	j.events = append(j.events, "list")
	listing := len(j.listings)
	if j.onList != nil {
		j.onList(listing)
	}
	if j.failList != nil {
		if err := j.failList(listing); err != nil {
			return nil, err
		}
	}
	if j.listErr != nil {
		return nil, j.listErr
	}
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("unexpected limit %d", limit)
	}
	rows := slices.SortedFunc(slices.Values(j.candidates), func(a, b pgstore.WriterSettlementCandidate) int {
		return comparePositions(a.Position(), b.Position())
	})
	var page []pgstore.WriterSettlementCandidate
	for _, row := range rows {
		if len(page) == limit {
			break
		}
		if j.settled[row.OperationID] {
			continue
		}
		if after != (pgstore.WriterSettlementPosition{}) && comparePositions(row.Position(), after) <= 0 {
			continue
		}
		page = append(page, row)
	}
	return page, nil
}

func (j *fakeJournal) SettleWriterOperation(ctx context.Context, op, _ uuid.UUID, host string, watermarks map[string]uint64) (bool, error) {
	j.calls = append(j.calls, settleCall{operation: op, host: host, watermarks: watermarks})
	j.events = append(j.events, "settle "+op.String())
	if j.onSettle != nil {
		j.onSettle()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if j.settleErr != nil {
		return false, j.settleErr
	}
	if j.refuse[op] {
		return false, nil
	}
	if j.settled == nil {
		j.settled = map[uuid.UUID]bool{}
	}
	j.settled[op] = true
	return true, nil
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

// fixtureStarts gives every fixture row a later start time than the rows
// made before it, so creation order is start order.
var fixtureStarts atomic.Int64

func nextStart() time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(fixtureStarts.Add(1)) * time.Microsecond)
}

func blockedRow(reason string) pgstore.WriterSettlementCandidate {
	return pgstore.WriterSettlementCandidate{OperationID: uuid.New(), SenderID: uuid.New(), Kind: "delete",
		VectorStore: "pinecone", VectorTarget: "index-secret", VectorHost: "host-secret", StartedAt: nextStart(), Blocking: reason}
}

func pineconeRow(target, host string, lsns map[string]uint64) pgstore.WriterSettlementCandidate {
	row := pgstore.WriterSettlementCandidate{OperationID: uuid.New(), SenderID: uuid.New(), Kind: "reconcile",
		VectorStore: "pinecone", VectorTarget: target, VectorHost: host, StartedAt: nextStart()}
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
	for name, paging := range map[string]settlementPaging{
		"one page":      defaultSettlementPaging,
		"pages of two":  {rows: 2, pages: 10},
		"pages of five": {rows: 5, pages: 4},
	} {
		t.Run(name, func(t *testing.T) { testSettleWritersResults(t, paging) })
	}
}

// testSettleWritersResults gives the same results, reads and connections
// however the pass pages the journal.
func testSettleWritersResults(t *testing.T, paging settlementPaging) {
	f := newSettlementFixture()
	rep, err := settleWriters(t.Context(), f.journal, f.indexes.open, true, paging)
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

	require.Equal(t, []string{"ns-secret-a", "ns-secret-b", "ns-secret-c"}, f.reader.reads, "each namespace is read once per index and pass")
	require.Equal(t, []string{"index-secret/host-secret", "drifted-secret/host-secret", "down-secret/host-secret"}, f.indexes.opened,
		"one connection per pinned index, none for a store or host that cannot match")
	require.Equal(t, 1, f.indexes.closed, "the connection is closed once, at the end of the pass")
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
	rep, err := settleWriters(t.Context(), f.journal, f.indexes.open, false, defaultSettlementPaging)
	require.NoError(t, err)
	requireDryRun(t, f, rep)

	// Eighteen rows in pages of two: nine full pages, then an empty one.
	f = newSettlementFixture()
	require.Len(t, f.journal.candidates, 18)
	rep, err = settleWriters(t.Context(), f.journal, f.indexes.open, false, settlementPaging{rows: 2, pages: 10})
	require.NoError(t, err)
	requireDryRun(t, f, rep)
	require.Len(t, f.journal.listings, 10, "every page is listed")
	require.False(t, rep.More)
	require.Equal(t, 18, rep.Candidates)
}

func requireDryRun(t *testing.T, f *settlementFixture, rep *settlementReport) {
	t.Helper()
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
	rep, err := settleWriters(t.Context(), f.journal, f.indexes.open, true, settlementPaging{rows: 9, pages: 2})
	require.NoError(t, err)
	require.True(t, rep.More)
	require.Equal(t, formatSettlementPosition(f.journal.candidates[len(f.journal.candidates)-1].Position()), rep.NextSettleAfter)
	data, err := json.Marshal(controlReport{Action: string(actionSettle), Settlement: rep})
	require.NoError(t, err)
	for _, secret := range []string{"secret", "987654321", "987654322"} {
		require.NotContains(t, string(data), secret)
	}
	var decoded struct {
		Settlement struct {
			NextSettleAfter string           `json:"next_settle_after"`
			Operations      []map[string]any `json:"operations"`
		} `json:"settlement"`
	}
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, rep.NextSettleAfter, decoded.Settlement.NextSettleAfter)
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
	rep, err := settleWriters(t.Context(), journal, indexes.open, true, defaultSettlementPaging)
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

func blockedRows(n int, reason string) []pgstore.WriterSettlementCandidate {
	rows := make([]pgstore.WriterSettlementCandidate, n)
	for i := range rows {
		rows[i] = blockedRow(reason)
	}
	return rows
}

func TestSettleWritersReportsMoreRows(t *testing.T) {
	for _, test := range []struct {
		rows, listings, examined int
		more                     bool
	}{
		{rows: 999, listings: 1, examined: 999},
		{rows: 1000, listings: 2, examined: 1000},
		{rows: 9999, listings: 10, examined: 9999},
		{rows: 10000, listings: 10, examined: 10000, more: true},
		{rows: 10001, listings: 10, examined: 10000, more: true},
	} {
		t.Run(fmt.Sprint(test.rows), func(t *testing.T) {
			rows := blockedRows(test.rows, "not_released")
			journal := &fakeJournal{candidates: rows}
			rep, err := settleWriters(t.Context(), journal, nil, true, defaultSettlementPaging)
			require.NoError(t, err)
			require.Len(t, journal.listings, test.listings)
			require.Equal(t, test.more, rep.More, "more only when the page bound stopped a full pass")
			if test.more {
				require.Equal(t, formatSettlementPosition(rows[test.examined-1].Position()), rep.NextSettleAfter)
			} else {
				require.Empty(t, rep.NextSettleAfter)
			}
			require.Equal(t, test.examined, rep.Candidates)
			require.Equal(t, map[string]int{"not_released": test.examined}, rep.Kept)
			require.Len(t, rep.Operations, test.examined)
			if test.examined < test.rows {
				require.NotContains(t, resultsOf(rep), rows[test.examined].OperationID, "the row past the bound is not examined")
			}
		})
	}

	journal := &fakeJournal{}
	rep, err := settleWriters(t.Context(), journal, nil, true, defaultSettlementPaging)
	require.NoError(t, err)
	require.Equal(t, &settlementReport{Applied: true}, rep, "an empty journal has nothing to report")
	require.Len(t, journal.listings, 1)
}

func TestSettleWritersReachesRowsPastKeptHead(t *testing.T) {
	rows := blockedRows(1000, "lsn_missing")
	plain := blockedRow("")
	journal := &fakeJournal{candidates: append(rows, plain)}
	rep, err := settleWriters(t.Context(), journal, nil, true, defaultSettlementPaging)
	require.NoError(t, err)
	require.Equal(t, []settleCall{{operation: plain.OperationID}}, journal.calls, "the row after the kept head is settled")
	require.Equal(t, 1, rep.Settled)
	require.Equal(t, 1001, rep.Candidates)
	require.Equal(t, map[string]int{"lsn_missing": 1000}, rep.Kept)
	require.False(t, rep.More)
	require.Empty(t, rep.NextSettleAfter)
	require.Equal(t, settlementSettled, resultsOf(rep)[plain.OperationID])
	require.Equal(t, plain.OperationID, rep.Operations[1000].OperationID, "the report keeps start order across pages")
}

func TestSettleWritersStartsEachPassAtTheOldestRow(t *testing.T) {
	rows := blockedRows(10000, "lsn_missing")
	journal := &fakeJournal{candidates: append(rows, blockedRow(""))}

	first, err := settleWriters(t.Context(), journal, nil, true, defaultSettlementPaging)
	require.NoError(t, err)
	require.True(t, first.More)
	require.Zero(t, first.Settled)
	require.Equal(t, formatSettlementPosition(rows[9999].Position()), first.NextSettleAfter)
	require.Equal(t, pgstore.WriterSettlementPosition{}, journal.listings[0])

	secondStart := len(journal.listings)
	second, err := settleWriters(t.Context(), journal, nil, true, defaultSettlementPaging)
	require.NoError(t, err)
	require.True(t, second.More)
	require.Zero(t, second.Settled)
	require.Equal(t, first.NextSettleAfter, second.NextSettleAfter)
	require.Equal(t, pgstore.WriterSettlementPosition{}, journal.listings[secondStart])
	require.Empty(t, journal.calls)
}

func TestSettleWritersContinuesAfterReportedPosition(t *testing.T) {
	rows := blockedRows(10000, "lsn_missing")
	plain := blockedRow("")
	journal := &fakeJournal{candidates: append(rows, plain)}

	first, err := settleWriters(t.Context(), journal, nil, true, defaultSettlementPaging)
	require.NoError(t, err)
	require.True(t, first.More)
	require.Zero(t, first.Settled)
	require.Equal(t, 10000, first.Candidates)
	require.Equal(t, map[string]int{"lsn_missing": 10000}, first.Kept)
	require.Equal(t, formatSettlementPosition(rows[9999].Position()), first.NextSettleAfter)

	after, err := parseSettlementPosition(first.NextSettleAfter)
	require.NoError(t, err)
	paging := defaultSettlementPaging
	paging.after = after

	dryStart := len(journal.listings)
	dry, err := settleWriters(t.Context(), journal, nil, false, paging)
	require.NoError(t, err)
	require.False(t, dry.Applied)
	require.False(t, dry.More)
	require.Empty(t, dry.NextSettleAfter)
	require.Equal(t, 1, dry.Candidates)
	require.Zero(t, dry.Settled)
	require.Equal(t, map[uuid.UUID]string{plain.OperationID: settlementEligible}, resultsOf(dry))
	require.Equal(t, []pgstore.WriterSettlementPosition{rows[9999].Position()}, journal.listings[dryStart:])
	require.Empty(t, journal.calls)

	applyStart := len(journal.listings)
	second, err := settleWriters(t.Context(), journal, nil, true, paging)
	require.NoError(t, err)
	require.True(t, second.Applied)
	require.False(t, second.More)
	require.Empty(t, second.NextSettleAfter)
	require.Equal(t, 1, second.Candidates)
	require.Equal(t, 1, second.Settled)
	require.Empty(t, second.Kept)
	require.Equal(t, map[uuid.UUID]string{plain.OperationID: settlementSettled}, resultsOf(second))
	require.Equal(t, []settleCall{{operation: plain.OperationID}}, journal.calls)
	require.Equal(t, []pgstore.WriterSettlementPosition{rows[9999].Position()}, journal.listings[applyStart:])
}

func TestSettlementPosition(t *testing.T) {
	const id = "7d3c4a2b-1e5f-4c8d-9a0b-3e2f1d4c5b6a"
	loc := time.FixedZone("UTC+2", 2*3600)
	pos := pgstore.WriterSettlementPosition{
		StartedAt:   time.Date(2026, 12, 16, 11, 15, 2, 123456000, loc),
		OperationID: uuid.MustParse(id),
	}
	token := formatSettlementPosition(pos)
	require.Equal(t, "2026-12-16T09:15:02.123456Z/"+id, token)

	parsed, err := parseSettlementPosition(token)
	require.NoError(t, err)
	require.True(t, parsed.StartedAt.Equal(pos.StartedAt))
	require.Equal(t, time.UTC, parsed.StartedAt.Location())
	require.Equal(t, pos.OperationID, parsed.OperationID)

	wholeSecond := pgstore.WriterSettlementPosition{
		StartedAt:   time.Date(2026, 12, 16, 9, 15, 2, 0, time.UTC),
		OperationID: uuid.MustParse(id),
	}
	wholeToken := formatSettlementPosition(wholeSecond)
	require.Equal(t, "2026-12-16T09:15:02.000000Z/"+id, wholeToken)
	parsedWhole, err := parseSettlementPosition(wholeToken)
	require.NoError(t, err)
	require.Equal(t, wholeSecond, parsedWhole)

	for name, bad := range map[string]string{
		"zero offset":      "2026-12-16T09:15:02.123456+00:00/" + id,
		"nonzero offset":   "2026-12-16T10:15:02.123456+01:00/" + id,
		"three digits":     "2026-12-16T09:15:02.123Z/" + id,
		"nine digits":      "2026-12-16T09:15:02.123456789Z/" + id,
		"nine zero digits": "2026-12-16T09:15:02.123456000Z/" + id,
		"no fraction":      "2026-12-16T09:15:02Z/" + id,
		"uppercase uuid":   "2026-12-16T09:15:02.123456Z/" + strings.ToUpper(id),
		"unhyphenated":     "2026-12-16T09:15:02.123456Z/" + strings.ReplaceAll(id, "-", ""),
		"braced uuid":      "2026-12-16T09:15:02.123456Z/{" + id + "}",
		"nil uuid":         "2026-12-16T09:15:02.123456Z/00000000-0000-0000-0000-000000000000",
		"no slash":         "2026-12-16T09:15:02.123456Z" + id,
		"two slashes":      "2026-12-16T09:15:02.123456Z/" + id + "/extra",
		"trailing text":    "2026-12-16T09:15:02.123456Z/" + id + " ",
		"leading space":    " 2026-12-16T09:15:02.123456Z/" + id,
		"empty":            "",
	} {
		t.Run(name, func(t *testing.T) {
			_, parseErr := parseSettlementPosition(bad)
			require.ErrorContains(t, parseErr, "next_settle_after")
		})
	}
}

func FuzzParseSettlementPosition(f *testing.F) {
	const id = "7d3c4a2b-1e5f-4c8d-9a0b-3e2f1d4c5b6a"
	for _, seed := range []string{
		"2026-12-16T09:15:02.123456Z/" + id,
		"2026-12-16T09:15:02.000000Z/" + id,
		"2026-12-16T09:15:02.123456+00:00/" + id,
		"2026-12-16T09:15:02.123Z/" + id,
		"2026-12-16T09:15:02Z/" + id,
		"2026-12-16T09:15:02.123456Z/00000000-0000-0000-0000-000000000000",
		"",
		"/",
		"\xff",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, token string) {
		p, err := parseSettlementPosition(token)
		if err != nil {
			return
		}
		require.NotEqual(t, uuid.Nil, p.OperationID)
		require.Equal(t, time.UTC, p.StartedAt.Location())
		require.Zero(t, p.StartedAt.Nanosecond()%1000)
		require.Equal(t, token, formatSettlementPosition(p))
	})
}

func TestSettleWritersSettlesEachPageFirst(t *testing.T) {
	rows := []pgstore.WriterSettlementCandidate{blockedRow(""), blockedRow(""), blockedRow("")}
	journal := &fakeJournal{candidates: rows}
	rep, err := settleWriters(t.Context(), journal, nil, true, settlementPaging{rows: 2, pages: 10})
	require.NoError(t, err)
	require.Equal(t, []string{
		"list", "settle " + rows[0].OperationID.String(), "settle " + rows[1].OperationID.String(),
		"list", "settle " + rows[2].OperationID.String(),
	}, journal.events, "a page is settled before the next one is listed")
	require.Equal(t, []pgstore.WriterSettlementPosition{{}, rows[1].Position()}, journal.listings,
		"the next page starts after the last row of the previous one, which settlement removed")
	require.Equal(t, 3, rep.Settled)
	require.False(t, rep.More)
}

func TestSettleWritersReadsWatermarksOncePerPass(t *testing.T) {
	paging := settlementPaging{rows: 2, pages: 10}

	t.Run("one connection and one read", func(t *testing.T) {
		rows := []pgstore.WriterSettlementCandidate{
			pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-a": 1}),
			blockedRow("lsn_missing"),
			pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-a": 2}),
		}
		reader := &fakeReader{marks: map[string]fakeWatermark{"ns-secret-a": {value: 2, ok: true}}}
		indexes := &fakeIndexes{readers: map[string]*fakeReader{"index-secret/host-secret": reader}}
		journal := &fakeJournal{candidates: rows}
		rep, err := settleWriters(t.Context(), journal, indexes.open, true, paging)
		require.NoError(t, err)
		require.Len(t, journal.listings, 2)
		require.Equal(t, []string{"index-secret/host-secret"}, indexes.opened, "the second page reuses the connection")
		require.Equal(t, []string{"ns-secret-a"}, reader.reads, "the second page reuses the read")
		require.Equal(t, 1, indexes.closed)
		require.Equal(t, map[uuid.UUID]string{
			rows[0].OperationID: settlementSettled, rows[1].OperationID: "lsn_missing", rows[2].OperationID: settlementSettled,
		}, resultsOf(rep))
		require.Equal(t, map[string]uint64{"ns-secret-a": 2}, journal.calls[1].watermarks)
	})

	t.Run("a throttled host is not asked on a later page", func(t *testing.T) {
		rows := []pgstore.WriterSettlementCandidate{
			pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-a": 1}),
			blockedRow("lsn_missing"),
			pineconeRow("index-secret", "host-secret", map[string]uint64{"ns-secret-b": 1}),
		}
		reader := &fakeReader{marks: map[string]fakeWatermark{
			"ns-secret-a": {err: fmt.Errorf("%w: 429", pcstore.ErrWatermarkThrottled)},
			"ns-secret-b": {value: 1, ok: true},
		}}
		indexes := &fakeIndexes{readers: map[string]*fakeReader{"index-secret/host-secret": reader}}
		journal := &fakeJournal{candidates: rows}
		rep, err := settleWriters(t.Context(), journal, indexes.open, true, paging)
		require.NoError(t, err)
		require.Equal(t, []string{"ns-secret-a"}, reader.reads)
		require.Len(t, indexes.opened, 1)
		require.Equal(t, settlementWatermarkUnavailable, resultsOf(rep)[rows[2].OperationID])
		require.Empty(t, journal.calls)
	})

	for name, test := range map[string]struct {
		err  error
		want string
	}{
		"an unreachable index": {errors.New("pinecone: describe index: unavailable"), settlementWatermarkUnavailable},
		"a moved index":        {fmt.Errorf("%w: index moved", pgstore.ErrGenerationDrift), settlementHostMismatch},
	} {
		t.Run(name+" is opened once", func(t *testing.T) {
			rows := []pgstore.WriterSettlementCandidate{
				pineconeRow("down-secret", "host-secret", map[string]uint64{"ns-secret-a": 1}),
				blockedRow(""),
				pineconeRow("down-secret", "host-secret", map[string]uint64{"ns-secret-b": 1}),
			}
			indexes := &fakeIndexes{errs: map[string]error{"down-secret/host-secret": test.err}}
			journal := &fakeJournal{candidates: rows}
			rep, err := settleWriters(t.Context(), journal, indexes.open, true, paging)
			require.NoError(t, err)
			require.Equal(t, []string{"down-secret/host-secret"}, indexes.opened)
			require.Zero(t, indexes.closed)
			require.Equal(t, map[uuid.UUID]string{
				rows[0].OperationID: test.want, rows[1].OperationID: settlementSettled, rows[2].OperationID: test.want,
			}, resultsOf(rep))
			require.LessOrEqual(t, len(rep.reasons), 1, "a connection failure is reported once")
		})
	}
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
		rep, err := settleWriters(ctx, journal, indexes.open, true, defaultSettlementPaging)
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
		rep, err := settleWriters(ctx, journal, nil, true, defaultSettlementPaging)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, resultsOf(rep), "a settlement whose reply was lost to cancellation has no result")
		require.Len(t, journal.calls, 1)
	})

	t.Run("between pages", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first, second := blockedRow(""), blockedRow("")
		journal := &fakeJournal{candidates: []pgstore.WriterSettlementCandidate{first, second}}
		// The first page's settlement commits, and the cancellation arrives
		// before the next listing.
		rep, err := settleWriters(ctx, &cancelAfterSettle{fakeJournal: journal, cancel: cancel}, nil, true, settlementPaging{rows: 1, pages: 10})
		require.ErrorIs(t, err, context.Canceled)
		require.Len(t, journal.listings, 1, "no page is listed after cancellation")
		require.Equal(t, map[uuid.UUID]string{first.OperationID: settlementSettled}, resultsOf(rep), "the first page's report")
		require.Equal(t, 1, rep.Settled)
		require.Equal(t, 1, rep.Candidates)
		require.False(t, rep.More)
	})
}

// cancelAfterSettle cancels the pass after a settlement commits.
type cancelAfterSettle struct {
	*fakeJournal
	cancel context.CancelFunc
}

func (j *cancelAfterSettle) SettleWriterOperation(ctx context.Context, op, sender uuid.UUID, host string, watermarks map[string]uint64) (bool, error) {
	settled, err := j.fakeJournal.SettleWriterOperation(ctx, op, sender, host, watermarks)
	j.cancel()
	return settled, err
}

func TestSettleWritersFailures(t *testing.T) {
	listErr := errors.New("list failed")
	rep, err := settleWriters(t.Context(), &fakeJournal{listErr: listErr}, nil, true, defaultSettlementPaging)
	require.ErrorIs(t, err, listErr)
	require.Nil(t, rep, "nothing was examined")

	kept, plain := blockedRow("not_released"), blockedRow("")
	journal := &fakeJournal{candidates: []pgstore.WriterSettlementCandidate{kept, plain}, failList: func(listing int) error {
		if listing == 2 {
			return listErr
		}
		return nil
	}}
	rep, err = settleWriters(t.Context(), journal, nil, true, settlementPaging{rows: 1, pages: 10})
	require.ErrorIs(t, err, listErr)
	require.Equal(t, map[uuid.UUID]string{kept.OperationID: "not_released"}, resultsOf(rep), "a later listing failure keeps the rows decided so far")
	require.Equal(t, 1, rep.Candidates)
	require.Empty(t, journal.calls)

	settleErr := errors.New("connection reset")
	first, second := blockedRow("not_released"), blockedRow("")
	journal = &fakeJournal{candidates: []pgstore.WriterSettlementCandidate{first, second}, settleErr: settleErr}
	rep, err = settleWriters(t.Context(), journal, nil, true, defaultSettlementPaging)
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

	pos := pgstore.WriterSettlementPosition{
		StartedAt:   time.Date(2026, 12, 16, 9, 15, 2, 123456000, time.UTC),
		OperationID: uuid.MustParse("7d3c4a2b-1e5f-4c8d-9a0b-3e2f1d4c5b6a"),
	}
	token := formatSettlementPosition(pos)
	opts, err = parse(t, "-settle-writers", "-settle-after", token)
	require.NoError(t, err)
	require.Equal(t, actionSettle, opts.action())
	require.False(t, opts.Apply)
	require.Equal(t, pos, opts.SettleAfter)

	opts, err = parse(t, "-settle-writers", "-apply", "-settle-after", token)
	require.NoError(t, err)
	require.Equal(t, actionSettle, opts.action())
	require.True(t, opts.Apply)
	require.Equal(t, pos, opts.SettleAfter)

	for _, args := range [][]string{
		{"-settle-after", token},
		{"-generation", "g2", "-profile", "p.json", "-settle-after", token},
		{"-generation", "g2", "-profile", "p.json", "-apply", "-settle-after", token},
		{"-freeze", "-generation", "g2", "-settle-after", token},
		{"-freeze", "-apply", "-generation", "g2", "-settle-after", token},
		{"-thaw", "-settle-after", token},
		{"-verify", "-generation", "g2", "-sample-size", "1", "-min-recall", "0.5", "-max-p95", "1s", "-settle-after", token},
		{"-activate", "-generation", "g2", "-settle-after", token},
		{"-attest-source", "-profile", "p.json", "-settle-after", token},
	} {
		_, err = parse(t, args...)
		require.ErrorContains(t, err, "-settle-after applies only to -settle-writers", args)
	}
	_, err = parse(t, "-settle-writers", "-settle-after", token, "-settle-after", token)
	require.ErrorContains(t, err, "may be supplied only once")
	_, err = parse(t, "-settle-writers", "-settle-after", "not-a-position")
	require.ErrorContains(t, err, "next_settle_after")
}
