package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/tracing"
)

// errScanPages refuses a scan with too many pages, or whose number of pages is not known.
var errScanPages = errors.New("scanned document exceeds the page limit")

// keepScanTimeout bounds the time in which the file of a scan reaches the store.
const keepScanTimeout = time.Minute

// storedScans keeps the files of scans until their text is detected.
type storedScans struct {
	keeper   domain.ScanKeeper
	limits   domain.ScanLimits
	maxPages int
}

// WithStoredScans keeps the file of a scan in keeper until its text is detected, within limits. A scan has at most
// maxPages pages. Without this option the text detection reads scans from the object store.
func WithStoredScans(keeper domain.ScanKeeper, limits domain.ScanLimits, maxPages int) IngestOption {
	return func(opts *ingestOptions) {
		opts.scans = &storedScans{keeper: keeper, limits: limits, maxPages: maxPages}
	}
}

// pages returns the number of pages of a scan, which extractErr reports.
func (s *storedScans) pages(extractErr error) (int, error) {
	pages := extractor.ScanPages(extractErr)
	if pages < 1 || pages > s.maxPages {
		return 0, errScanPages
	}
	return pages, nil
}

// question describes the file for an acceptance that asks whether it is needed.
func (s *storedScans) question(pages int, file []byte) *domain.WaitingScan {
	return &domain.WaitingScan{Size: int64(len(file)), Pages: pages, Limits: s.limits}
}

// keep stores the file that req asked for. done must be called with the outcome of the acceptance. It removes a file that
// no document took.
func (s *storedScans) keep(ctx context.Context, req *domain.AcceptRequest, file []byte) (done func(domain.AcceptOutcome), err error) {
	tenant := ""
	if req.Owner != nil {
		tenant = req.Owner.Principal.TenantID
	}
	keepCtx, cancel := context.WithTimeout(ctx, keepScanTimeout)
	defer cancel()
	id, err := s.keeper.KeepScan(keepCtx, tenant, req.Scan.Pages, file)
	if err != nil {
		return nil, err
	}
	req.Scan.ID = id
	return func(outcome domain.AcceptOutcome) {
		if outcome == domain.AcceptAccepted || outcome == domain.AcceptRequeued {
			return
		}
		dropCtx, dropCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer dropCancel()
		if dropErr := s.keeper.DropScan(dropCtx, id); dropErr != nil {
			slog.WarnContext(dropCtx, "remove the file of a refused scan", "error", tracing.ErrorForTelemetry(dropCtx, dropErr))
		}
	}, nil
}

func writeScanNotKept(rw http.ResponseWriter, r *http.Request, err error) {
	slog.ErrorContext(r.Context(), "keep the file of a scan", "error", tracing.ErrorForTelemetry(r.Context(), err))
	writeJSONError(r.Context(), rw, http.StatusServiceUnavailable, "unavailable", "document store unavailable")
}
