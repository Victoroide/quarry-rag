package domain

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestUpstreamThrottledCarriesTheWait(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want time.Duration
	}{
		{"wait", UpstreamThrottled(3 * time.Second), 3 * time.Second},
		{"wrapped", fmt.Errorf("provider: %w", UpstreamThrottled(time.Minute)), time.Minute},
		{"negative", UpstreamThrottled(-time.Second), 0},
		{"none", UpstreamThrottled(0), 0},
		{"plain sentinel", ErrUpstreamThrottled, 0},
		{"other error", errors.New("other"), 0},
		{"nil", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ThrottledWait(tc.err); got != tc.want {
				t.Fatalf("ThrottledWait = %s, want %s", got, tc.want)
			}
		})
	}
	err := UpstreamThrottled(time.Second)
	if !errors.Is(err, ErrUpstreamThrottled) || err.Error() != ErrUpstreamThrottled.Error() {
		t.Fatalf("throttled error lost its identity or text: %v", err)
	}
}

func TestModelThrottledKeepsTheError(t *testing.T) {
	cause := errors.New("StatusCode: 429, Too many requests")
	err := ModelThrottled(cause)
	if !errors.Is(err, ErrUpstreamThrottled) || !errors.Is(err, cause) || err.Error() != cause.Error() {
		t.Fatalf("marked error lost its identity or text: %v", err)
	}
	if got := ThrottledWait(err); got != 0 {
		t.Fatalf("ThrottledWait = %s without a wait from the provider", got)
	}
	if _, ok := ThrottleWait(t.Context(), err, 0); !ok {
		t.Fatal("a marked error does not wait")
	}
}

func TestThrottleWait(t *testing.T) {
	throttled := func(wait time.Duration) error { return fmt.Errorf("provider: %w", UpstreamThrottled(wait)) }
	for _, tc := range []struct {
		name string
		err  error
		idle int
		low  time.Duration
		high time.Duration
		ok   bool
	}{
		{name: "not throttled", err: errors.New("provider unavailable"), idle: 0},
		{name: "no error", err: nil},
		{name: "no wait named", err: throttled(0), idle: 0, low: time.Second, high: 2 * time.Second, ok: true},
		{name: "wait doubles", err: throttled(0), idle: 3, low: 8 * time.Second, high: 9 * time.Second, ok: true},
		{name: "last idle wait", err: throttled(0), idle: maxIdleWaits - 1, low: 32 * time.Second, high: 33 * time.Second, ok: true},
		{name: "idle waits used", err: throttled(0), idle: maxIdleWaits},
		{name: "retry after above the doubling", err: throttled(20 * time.Second), idle: 2, low: 20 * time.Second, high: 21 * time.Second, ok: true},
		{name: "doubling above retry after", err: throttled(time.Second), idle: 4, low: 16 * time.Second, high: 17 * time.Second, ok: true},
		{name: "retry after at the limit", err: throttled(maxThrottleWait), low: maxThrottleWait, high: maxThrottleWait + time.Second, ok: true},
		{name: "retry after above the limit", err: throttled(maxThrottleWait + time.Second)},
		{name: "plain sentinel", err: ErrUpstreamThrottled, low: time.Second, high: 2 * time.Second, ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 50 {
				wait, ok := ThrottleWait(t.Context(), tc.err, tc.idle)
				if ok != tc.ok {
					t.Fatalf("ThrottleWait ok = %t, want %t", ok, tc.ok)
				}
				if !ok {
					if wait != 0 {
						t.Fatalf("ThrottleWait = %s with ok false, want 0", wait)
					}
					return
				}
				if wait < tc.low || wait >= tc.high {
					t.Fatalf("ThrottleWait = %s, want [%s, %s)", wait, tc.low, tc.high)
				}
			}
		})
	}
}

func TestThrottleWaitStopsAtTheDeadline(t *testing.T) {
	err := UpstreamThrottled(10 * time.Second)
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		ok      bool
	}{
		{"deadline before the wait", 5 * time.Second, false},
		{"deadline at the asked wait", 10 * time.Second, false},
		{"deadline after the wait", time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			defer cancel()
			wait, ok := ThrottleWait(ctx, err, 0)
			if ok != tc.ok || (!ok && wait != 0) {
				t.Fatalf("ThrottleWait = %s, %t; want ok %t", wait, ok, tc.ok)
			}
		})
	}
	t.Run("no deadline", func(t *testing.T) {
		if _, ok := ThrottleWait(context.Background(), err, 0); !ok {
			t.Fatal("a context without a deadline must allow the wait")
		}
	})
}
