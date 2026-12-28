package app

import (
	"context"
	"time"
)

// clockOrNow resolves an injectable clock. Nil means the real wall clock.
func clockOrNow(clock func() time.Time) func() time.Time {
	if clock == nil {
		return time.Now
	}
	return clock
}

// RunEvery runs fn at once and then on every interval until ctx is cancelled.
func RunEvery(ctx context.Context, interval time.Duration, fn func()) {
	fn()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fn()
		}
	}
}
