package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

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

// settlementReport lists every examined row by identifier and result only.
// It never carries namespaces, target references, hosts or sequence numbers.
type settlementReport struct {
	Applied    bool              `json:"applied"`
	Candidates int               `json:"candidates"`
	Settled    int               `json:"settled"`
	Kept       map[string]int    `json:"kept,omitempty"`
	More       bool              `json:"more,omitempty"`
	Operations []settlementEntry `json:"operations,omitempty"`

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

// settlementLimit is the most rows one pass examines, the database's cap.
const settlementLimit = 1000

type watermarkGroup struct {
	target, host string
	rows         []int
}

type watermarkRead struct {
	value uint64
	ok    bool
}

// settleWriters runs one settlement pass. A row is settled only when the
// database reports no blocking reason and, for each Pinecone namespace it
// acknowledged, the pinned host reports an indexed sequence number at least as
// high. Without apply, such rows are reported eligible and nothing changes.
// The report is nil when the journal could not be listed; after a later
// failure or cancellation it holds the rows decided so far.
func settleWriters(ctx context.Context, journal settlementJournal, open openWatermarks, apply bool) (*settlementReport, error) {
	candidates, err := journal.WriterSettlementCandidates(ctx, pgstore.WriterSettlementPosition{}, settlementLimit)
	if err != nil {
		return nil, err
	}
	rep := &settlementReport{Applied: apply, Candidates: len(candidates), More: len(candidates) == settlementLimit}
	results := make([]string, len(candidates))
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
		if err = readGroupWatermarks(ctx, open, group, candidates, results, watermarks, hosts, rep); err != nil {
			rep.record(candidates, results)
			return rep, err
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
		if err = ctx.Err(); err != nil {
			rep.record(candidates, results)
			return rep, err
		}
		settled, settleErr := journal.SettleWriterOperation(ctx, row.OperationID, row.SenderID, hosts[i], watermarks[i])
		if settleErr != nil {
			rep.record(candidates, results)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return rep, ctxErr
			}
			return rep, fmt.Errorf("settle writer operation %s: %w", row.OperationID, settleErr)
		}
		results[i] = settlementRefused
		if settled {
			results[i] = settlementSettled
		}
	}
	rep.record(candidates, results)
	return rep, nil
}

// readGroupWatermarks reads each namespace of one pinned index once and
// decides every row of the group that it cannot settle.
func readGroupWatermarks(ctx context.Context, open openWatermarks, group *watermarkGroup, candidates []pgstore.WriterSettlementCandidate,
	results []string, watermarks []map[string]uint64, hosts []string, rep *settlementReport,
) error {
	reader, closeReader, err := open(ctx, group.target, group.host)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		result := settlementWatermarkUnavailable
		if errors.Is(err, pgstore.ErrGenerationDrift) {
			result = settlementHostMismatch
		} else if reason := "writer settlement cannot read watermarks: " + err.Error(); !slices.Contains(rep.reasons, reason) {
			rep.reasons = append(rep.reasons, reason)
		}
		for _, i := range group.rows {
			results[i] = result
		}
		return nil
	}
	defer closeReader()
	reads := map[string]watermarkRead{}
	throttled := false
	for _, i := range group.rows {
		row := candidates[i]
		marks := make(map[string]uint64, len(row.Namespaces))
		result := ""
		for j, namespace := range row.Namespaces {
			read, done := reads[namespace]
			if !done {
				if !throttled {
					value, ok, readErr := reader.NamespaceWatermark(ctx, namespace)
					if ctxErr := ctx.Err(); ctxErr != nil {
						return ctxErr
					}
					// A throttled host is not asked again in this pass.
					throttled = errors.Is(readErr, pcstore.ErrWatermarkThrottled)
					read = watermarkRead{value: value, ok: ok && readErr == nil}
				}
				reads[namespace] = read
			}
			switch {
			case !read.ok:
				result = settlementWatermarkUnavailable
			case read.value < row.RequiredLSNs[j] && result == "":
				result = settlementWatermarkBehind
			}
			marks[namespace] = read.value
		}
		results[i] = result
		if result == "" {
			watermarks[i], hosts[i] = marks, group.host
		}
	}
	return nil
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
	settlement, err := settleWriters(ctx, d.pg, d.openActiveWatermarks, opts.Apply)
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
	settlement, err := settleWriters(ctx, d.pg, d.openActiveWatermarks, true)
	rep.Settlement = settlement
	if settlement != nil {
		rep.Reasons = append(rep.Reasons, settlement.reasons...)
	}
	if err != nil {
		rep.Reasons = append(rep.Reasons, "writer settlement skipped: "+err.Error())
	}
}
