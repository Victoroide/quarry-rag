package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	pcstore "github.com/Victoroide/quarry-rag/internal/store/pinecone"
	pgstore "github.com/Victoroide/quarry-rag/internal/store/postgres"
	"github.com/google/uuid"
)

// settlementJournal lists and settles released writer journal rows.
type settlementJournal interface {
	WriterSettlementCandidates(ctx context.Context, after pgstore.WriterSettlementPosition, limit int) ([]pgstore.WriterSettlementCandidate, error)
	SettleWriterOperation(ctx context.Context, op, sender uuid.UUID, host string, watermarks map[string]uint64) (bool, error)
}

// watermarkReader reads the indexed request sequence number of a namespace on
// the pinned index host.
type watermarkReader interface {
	NamespaceWatermark(ctx context.Context, namespace string) (uint64, bool, error)
}

// openWatermarks connects to the index that target and host name, or fails
// with pgstore.ErrGenerationDrift when they are not the active pinned target.
type openWatermarks func(ctx context.Context, target, host string) (watermarkReader, func(), error)

// settlementReport lists every examined row by identifier and result only, and
// the position of the last listed row when more remain. It never carries
// namespaces, target references, hosts or sequence numbers.
type settlementReport struct {
	Applied         bool              `json:"applied"`
	Candidates      int               `json:"candidates"`
	Settled         int               `json:"settled"`
	Kept            map[string]int    `json:"kept,omitempty"`
	More            bool              `json:"more,omitempty"`
	NextSettleAfter string            `json:"next_settle_after,omitempty"`
	Operations      []settlementEntry `json:"operations,omitempty"`

	// reasons holds connection failures for the control report.
	reasons []string
}

type settlementEntry struct {
	OperationID uuid.UUID `json:"operation_id"`
	SenderID    uuid.UUID `json:"sender_id"`
	Kind        string    `json:"kind"`
	Result      string    `json:"result"`
}

// Settlement results besides the blocking reasons the database reports.
const (
	settlementSettled              = "settled"
	settlementEligible             = "eligible"
	settlementRefused              = "settle_refused"
	settlementHostMismatch         = "host_mismatch"
	settlementWatermarkUnavailable = "watermark_unavailable"
	settlementWatermarkBehind      = "watermark_behind"
)

// settlementPaging bounds one pass: it lists pages of up to rows rows, at
// most pages times, after the position after.
type settlementPaging struct {
	rows, pages int
	after       pgstore.WriterSettlementPosition
}

// defaultSettlementPaging lists pages of 1000 rows, the most the database
// returns at once, and stops after ten pages.
var defaultSettlementPaging = settlementPaging{rows: 1000, pages: 10}

// settlementPositionLayout writes a journal start time with the microsecond
// precision the database stores.
const settlementPositionLayout = "2006-01-02T15:04:05.000000Z07:00"

// formatSettlementPosition writes a position as its start time in UTC and
// its operation UUID, separated by a slash.
func formatSettlementPosition(p pgstore.WriterSettlementPosition) string {
	return p.StartedAt.UTC().Format(settlementPositionLayout) + "/" + p.OperationID.String()
}

// parseSettlementPosition reads a position exactly as
// formatSettlementPosition writes it.
func parseSettlementPosition(token string) (pgstore.WriterSettlementPosition, error) {
	started, operation, ok := strings.Cut(token, "/")
	if ok {
		at, err := time.Parse(settlementPositionLayout, started)
		id, idErr := uuid.Parse(operation)
		p := pgstore.WriterSettlementPosition{StartedAt: at, OperationID: id}
		if err == nil && idErr == nil && id != uuid.Nil && formatSettlementPosition(p) == token {
			return p, nil
		}
	}
	return pgstore.WriterSettlementPosition{}, errors.New("must be a next_settle_after value from a settlement report")
}

type watermarkGroup struct {
	target, host string
	rows         []int
}

type watermarkRead struct {
	value uint64
	ok    bool
}

// pinnedWatermarks is one pinned index for the length of a pass: the
// connection, or the result that decides its rows when none could be opened,
// the namespaces already read and whether the host throttled.
type pinnedWatermarks struct {
	target, host string
	reader       watermarkReader
	closeReader  func()
	failed       string
	reads        map[string]watermarkRead
	throttled    bool
}

// watermarkCache opens each pinned index at most once per pass, on its first
// row, and reads each of its namespaces at most once. A host's watermark only
// grows, so a cached one is never higher than the current one: reusing it on a
// later page can keep a row that could settle, never settle one that must stay.
// The database checks every condition again under the row lock.
type watermarkCache struct {
	open    openWatermarks
	indexes []*pinnedWatermarks
}

func (c *watermarkCache) close() {
	for _, index := range c.indexes {
		if index.closeReader != nil {
			index.closeReader()
		}
	}
}

// settleWriters runs one settlement pass. It lists the journal in start order
// page by page and settles each page before it lists the next, so that rows
// kept at the head of the journal hide newer ones only past the page bound.
// A pass starts after paging.after, the oldest row for the zero position;
// NextSettleAfter, set with More, is the position of the last listed row.
// A row is settled only when the database reports no blocking reason and, for
// each Pinecone namespace it acknowledged, the pinned host reports an indexed
// sequence number at least as high. Without apply, such rows are reported
// eligible and nothing changes. More reports that the page bound stopped a
// pass whose last page was full. The report is nil when the first page could
// not be listed; after a later failure or cancellation it holds the rows
// decided so far.
func settleWriters(ctx context.Context, journal settlementJournal, open openWatermarks, apply bool, paging settlementPaging) (*settlementReport, error) {
	rep := &settlementReport{Applied: apply}
	cache := &watermarkCache{open: open}
	defer cache.close()
	var candidates []pgstore.WriterSettlementCandidate
	var results []string
	after := paging.after
	for page := range paging.pages {
		if page > 0 {
			if err := ctx.Err(); err != nil {
				return rep, err
			}
		}
		rows, err := journal.WriterSettlementCandidates(ctx, after, paging.rows)
		if err != nil {
			if page == 0 {
				return nil, err
			}
			return rep, err
		}
		first := len(candidates)
		candidates = append(candidates, rows...)
		results = append(results, make([]string, len(rows))...)
		rep.Candidates = len(candidates)
		err = settlePage(ctx, journal, cache, apply, candidates[first:], results[first:], rep)
		rep.record(candidates, results)
		if err != nil {
			return rep, err
		}
		if len(rows) == 0 || len(rows) < paging.rows {
			return rep, nil
		}
		after = rows[len(rows)-1].Position()
	}
	rep.More = true
	rep.NextSettleAfter = formatSettlementPosition(after)
	return rep, nil
}

// settlePage decides and, with apply, settles one page of rows.
func settlePage(ctx context.Context, journal settlementJournal, cache *watermarkCache, apply bool,
	candidates []pgstore.WriterSettlementCandidate, results []string, rep *settlementReport,
) error {
	watermarks := make([]map[string]uint64, len(candidates))
	hosts := make([]string, len(candidates))
	var groups []*watermarkGroup
	for i, row := range candidates {
		switch {
		case row.Blocking != "":
			results[i] = row.Blocking
		case len(row.Namespaces) == 0:
			// Rejections and S3 acknowledgements need no watermark.
		case row.VectorStore != "pinecone" || row.VectorHost == "" || len(row.RequiredLSNs) != len(row.Namespaces):
			results[i] = settlementHostMismatch
		default:
			at := slices.IndexFunc(groups, func(g *watermarkGroup) bool {
				return g.target == row.VectorTarget && g.host == row.VectorHost
			})
			if at < 0 {
				at = len(groups)
				groups = append(groups, &watermarkGroup{target: row.VectorTarget, host: row.VectorHost})
			}
			groups[at].rows = append(groups[at].rows, i)
		}
	}
	for _, group := range groups {
		index, err := cache.index(ctx, group.target, group.host, rep)
		if err != nil {
			return err
		}
		for _, i := range group.rows {
			row := candidates[i]
			if results[i], err = index.decide(ctx, row); err != nil {
				return err
			}
			if results[i] == "" {
				watermarks[i] = make(map[string]uint64, len(row.Namespaces))
				for _, namespace := range row.Namespaces {
					watermarks[i][namespace] = index.reads[namespace].value
				}
				hosts[i] = group.host
			}
		}
	}
	for i, row := range candidates {
		if results[i] != "" {
			continue
		}
		if !apply {
			results[i] = settlementEligible
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		settled, err := journal.SettleWriterOperation(ctx, row.OperationID, row.SenderID, hosts[i], watermarks[i])
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("settle writer operation %s: %w", row.OperationID, err)
		}
		results[i] = settlementRefused
		if settled {
			results[i] = settlementSettled
		}
	}
	return nil
}

// index returns the pinned index that target and host name, opening it on
// first use. An index that cannot be opened decides every row that names it
// for the rest of the pass.
func (c *watermarkCache) index(ctx context.Context, target, host string, rep *settlementReport) (*pinnedWatermarks, error) {
	if at := slices.IndexFunc(c.indexes, func(p *pinnedWatermarks) bool {
		return p.target == target && p.host == host
	}); at >= 0 {
		return c.indexes[at], nil
	}
	reader, closeReader, err := c.open(ctx, target, host)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}
	index := &pinnedWatermarks{target: target, host: host, reader: reader, closeReader: closeReader, reads: map[string]watermarkRead{}}
	if err != nil {
		index.reader, index.closeReader, index.failed = nil, nil, settlementWatermarkUnavailable
		if errors.Is(err, pgstore.ErrGenerationDrift) {
			index.failed = settlementHostMismatch
		} else if reason := "writer settlement cannot read watermarks: " + err.Error(); !slices.Contains(rep.reasons, reason) {
			rep.reasons = append(rep.reasons, reason)
		}
	}
	c.indexes = append(c.indexes, index)
	return index, nil
}

// decide reads the namespaces of row that this pass has not read yet and
// returns the result that keeps the row, or "" when every watermark is
// high enough.
func (p *pinnedWatermarks) decide(ctx context.Context, row pgstore.WriterSettlementCandidate) (string, error) {
	if p.failed != "" {
		return p.failed, nil
	}
	result := ""
	for j, namespace := range row.Namespaces {
		read, done := p.reads[namespace]
		if !done {
			if !p.throttled {
				value, ok, err := p.reader.NamespaceWatermark(ctx, namespace)
				if ctxErr := ctx.Err(); ctxErr != nil {
					return "", ctxErr
				}
				// A throttled host is not asked again in this pass.
				p.throttled = errors.Is(err, pcstore.ErrWatermarkThrottled)
				read = watermarkRead{value: value, ok: ok && err == nil}
			}
			p.reads[namespace] = read
		}
		switch {
		case !read.ok:
			result = settlementWatermarkUnavailable
		case read.value < row.RequiredLSNs[j] && result == "":
			result = settlementWatermarkBehind
		}
	}
	return result, nil
}

// record lists every decided row in start order and counts the kept ones.
func (r *settlementReport) record(candidates []pgstore.WriterSettlementCandidate, results []string) {
	r.Settled, r.Kept, r.Operations = 0, nil, nil
	for i, row := range candidates {
		result := results[i]
		if result == "" {
			continue
		}
		r.Operations = append(r.Operations, settlementEntry{OperationID: row.OperationID, SenderID: row.SenderID, Kind: row.Kind, Result: result})
		switch result {
		case settlementSettled:
			r.Settled++
		case settlementEligible:
		default:
			if r.Kept == nil {
				r.Kept = map[string]int{}
			}
			r.Kept[result]++
		}
	}
}

// openActiveWatermarks connects to the active generation's pinned Pinecone
// index the same way activation does, after checking that it is the index a
// journal row names.
func (d deps) openActiveWatermarks(ctx context.Context, target, host string) (watermarkReader, func(), error) {
	state, err := d.pg.VectorState(ctx)
	if err != nil {
		return nil, nil, err
	}
	row, err := d.pg.Generation(ctx, state.Active)
	if err != nil {
		return nil, nil, err
	}
	var spec targetSpec
	var bound string
	switch {
	case row != nil:
		spec, bound = targetSpec{Store: row.Store, Target: row.Target, Generation: row.Name, Dimensions: row.Profile.Dimensions}, row.Host
	case state.Active == domain.LegacyGeneration:
		spec, bound = targetSpec{Store: state.LegacyStore, Target: state.LegacyTarget, Generation: state.Active}, state.LegacyHost
	default:
		return nil, nil, fmt.Errorf("%w: active generation %q is not registered", pgstore.ErrGenerationDrift, state.Active)
	}
	if spec.Store != "pinecone" || spec.Target != target || bound == "" || bound != host {
		return nil, nil, fmt.Errorf("%w: the journal row's index is not the active Pinecone target", pgstore.ErrGenerationDrift)
	}
	if d.cfg == nil || d.cfg.IndexVisibilityMode != "lsn" {
		return nil, nil, errors.New("reading Pinecone watermarks needs INDEX_VISIBILITY_MODE=lsn")
	}
	if spec.Dimensions == 0 {
		// The legacy binding records no profile; the client checks the
		// configured dimension against the index.
		spec.Dimensions = d.cfg.EmbeddingDimensions
	}
	store, closeStore, _, err := d.openBound(ctx, spec, bound)
	if err != nil {
		return nil, nil, err
	}
	reader, ok := store.(watermarkReader)
	if !ok {
		closeStore()
		return nil, nil, errors.New("the active target cannot read Pinecone watermarks")
	}
	return reader, closeStore, nil
}

// settle runs one settlement pass for -settle-writers, which lists only unless
// -apply is given.
func (d deps) settle(ctx context.Context, opts options, out io.Writer) error {
	rep := controlReport{Action: string(actionSettle)}
	paging := defaultSettlementPaging
	paging.after = opts.SettleAfter
	settlement, err := settleWriters(ctx, d.pg, d.openActiveWatermarks, opts.Apply, paging)
	rep.Settlement = settlement
	if settlement != nil {
		rep.Applied = settlement.Applied
		rep.Reasons = append(rep.Reasons, settlement.reasons...)
	}
	if err != nil {
		rep.Reasons = append(rep.Reasons, "writer settlement stopped: "+err.Error())
		_ = d.state(context.WithoutCancel(ctx), &rep)
		return errors.Join(err, json.NewEncoder(out).Encode(rep))
	}
	if stateErr := d.state(ctx, &rep); stateErr != nil {
		return stateErr
	}
	return json.NewEncoder(out).Encode(rep)
}

// settleBeforeFreeze runs one applied settlement pass. It never prevents the
// freeze: a failure becomes a reason, and the freeze then refuses as before if
// journal rows remain.
func (d deps) settleBeforeFreeze(ctx context.Context, rep *controlReport) {
	settlement, err := settleWriters(ctx, d.pg, d.openActiveWatermarks, true, defaultSettlementPaging)
	rep.Settlement = settlement
	if settlement != nil {
		rep.Reasons = append(rep.Reasons, settlement.reasons...)
	}
	if err != nil {
		rep.Reasons = append(rep.Reasons, "writer settlement skipped: "+err.Error())
	}
}
