package middleware

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestRecordRefusalLimitsTheRecordsThatOutliveTheirAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const wait = 2 * time.Second
		hung := auditRecorderFunc(func(ctx context.Context, _ domain.SecurityAuditEvent) error {
			<-ctx.Done()
			return ctx.Err()
		})
		lost := make(chan time.Duration, maxLateRecords+1)
		record := func() {
			start := time.Now()
			RecordRefusal(t.Context(), hung, domain.SecurityAuditEvent{}, wait, func(err error) {
				require.Error(t, err)
				lost <- time.Since(start)
			})
			require.Equal(t, wait, time.Since(start), "the caller waits no longer than it asked for")
		}
		for range maxLateRecords {
			go record()
		}
		time.Sleep(wait)
		synctest.Wait()
		require.Empty(t, lost, "records within the limit go on after the answer")

		record()
		require.Len(t, lost, 1)
		require.Equal(t, wait, <-lost, "a record beyond the limit ends with the wait of its caller")

		time.Sleep(refusalAuditLimit)
		synctest.Wait()
		require.Len(t, lost, maxLateRecords)
		for range maxLateRecords {
			require.Equal(t, refusalAuditLimit, <-lost)
		}
		require.Empty(t, lateRecords)
	})
}

func TestAPanicInTheRecordOfARefusalIsReported(t *testing.T) {
	broken := auditRecorderFunc(func(context.Context, domain.SecurityAuditEvent) error { panic("broken recorder") })
	var lost error
	RecordRefusal(t.Context(), broken, domain.SecurityAuditEvent{}, time.Minute, func(err error) { lost = err })
	require.EqualError(t, lost, "security audit panic: broken recorder")
}

func TestFinishRefusalsWaitsForALateRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const wait, slow = 2 * time.Second, 9 * time.Second
		var stored atomic.Bool
		start := time.Now()
		RecordRefusal(t.Context(), auditRecorderFunc(func(ctx context.Context, _ domain.SecurityAuditEvent) error {
			time.Sleep(slow)
			stored.Store(true)
			return ctx.Err()
		}), domain.SecurityAuditEvent{}, wait, func(err error) { t.Error(errors.Join(errors.New("the record is lost"), err)) })
		require.Equal(t, wait, time.Since(start))
		FinishRefusals()
		require.True(t, stored.Load())
		require.InDelta(t, slow, time.Since(start), float64(20*time.Millisecond))
	})
}
