package domain

import (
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
