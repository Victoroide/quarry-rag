package middleware

import (
	"context"
	"fmt"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
)

const (
	// refusalAuditLimit bounds the record of a refusal. Canceling a statement
	// closes its connection, so the record that follows can need a new one, and
	// the PostgreSQL pool allows ten seconds to open it.
	refusalAuditLimit = 15 * time.Second
	// maxLateRecords limits the records that outlive their answers. It equals the
	// default size of the PostgreSQL pool, so that other requests wait for at most
	// one turn of late records.
	maxLateRecords = 16
)

// lateRecords holds one entry for each record that outlives its answer.
var lateRecords = make(chan struct{}, maxLateRecords)

// RecordRefusal stores the audit record of a request that is not served. The
// caller waits for at most wait and can then answer; a record that is not stored
// by then is finished in the background. report receives the error of a record
// that is lost, possibly after RecordRefusal has returned.
func RecordRefusal(ctx context.Context, recorder domain.SecurityAuditRecorder, event domain.SecurityAuditEvent, wait time.Duration, report func(error)) {
	if recorder == nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refusalAuditLimit)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		if err := storeRefusal(writeCtx, recorder, event); err != nil {
			report(err)
		}
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
	}
	select {
	case lateRecords <- struct{}{}:
		go func() {
			<-done
			<-lateRecords
		}()
	default:
		cancel()
		<-done
	}
}

// storeRefusal reports a panic as an error, because Recovery does not cover the
// goroutine of the record.
func storeRefusal(ctx context.Context, recorder domain.SecurityAuditRecorder, event domain.SecurityAuditEvent) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("security audit panic: %v", recovered)
		}
	}()
	return recorder.RecordSecurityAudit(ctx, event)
}

// FinishRefusals waits for the records that outlive their answers, which takes at
// most refusalAuditLimit. Call it when the listeners have stopped and before the
// database pool closes.
func FinishRefusals() {
	for len(lateRecords) > 0 {
		time.Sleep(10 * time.Millisecond)
	}
}
