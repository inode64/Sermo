package operation

import (
	"errors"
	"testing"
	"time"
)

// A service whose stop_policy graceful wait exceeds the fixed 5-minute default
// must get an operation-lock TTL that outlives the operation, or the lock could
// expire mid-stop and let a second operation run concurrently.
func TestLockTTLCoversLongGracefulStop(t *testing.T) {
	tree := map[string]any{
		"stop_policy": map[string]any{
			"graceful_timeout": "6m",
		},
	}
	engine := New(Config{
		Service: "db",
		Unit:    "db.service",
		Tree:    tree,
	})
	var ttl time.Duration
	engine.AcquireLock = func(d time.Duration) (func() error, error) {
		ttl = d
		return nil, errors.New("only the lifetime matters here")
	}
	engine.Do(t.Context(), actionStop)
	minWanted := 6 * time.Minute // must at least cover the graceful wait
	if ttl <= minWanted {
		t.Fatalf("lock TTL = %v, want > the 6m graceful stop", ttl)
	}
	if ttl <= engine.OperationTimeout {
		t.Fatalf("lock TTL %v must outlive the operation timeout %v", ttl, engine.OperationTimeout)
	}
}
