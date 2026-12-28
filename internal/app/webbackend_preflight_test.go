package app

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"sermo/internal/checks"
	"sermo/internal/operation"
)

func TestWebBackendPreflight(t *testing.T) {
	engine := operation.Engine{
		Preflight: func(context.Context) checks.Outcome {
			return checks.Outcome{
				OK: false,
				Results: []checks.Result{
					{Check: "storage", OK: false, Message: "no space"},
					{Check: "warn", OK: false, Optional: true, Message: "stale"},
				},
			}
		},
	}
	b := &WebBackend{
		entries: map[string]*webEntry{
			"web": {engine: engine},
		},
	}

	res, ok := b.Preflight(context.Background(), "web")
	if !ok {
		t.Fatal("preflight not found")
	}
	if res.OK || len(res.Checks) != 2 {
		t.Fatalf("result = %+v", res)
	}
	if res.Checks[0].Name != "storage" || res.Checks[0].OK {
		t.Fatalf("storage check = %+v", res.Checks[0])
	}
}

// A config test may declare more time than engine.default_timeout. On demand it
// gets what the operation would give it, or the page reports a failure that the
// restart does not have.
func TestWebBackendPreflightGetsTheOperationTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &WebBackend{
			defaultTimeout: 10 * time.Second,
			entries: map[string]*webEntry{"web": {engine: operation.Engine{
				OperationTimeout: 90 * time.Second,
				Preflight: func(ctx context.Context) checks.Outcome {
					select {
					case <-time.After(time.Minute):
						return checks.Outcome{OK: true}
					case <-ctx.Done():
						return checks.Outcome{}
					}
				},
			}}},
		}
		start := time.Now()
		if res, _ := b.Preflight(t.Context(), "web"); !res.OK {
			t.Fatalf("a one-minute config test was cut after %s", time.Since(start))
		}
	})
}

func TestWebBackendPreflightUnknown(t *testing.T) {
	b := &WebBackend{entries: map[string]*webEntry{}}
	if _, ok := b.Preflight(context.Background(), "ghost"); ok {
		t.Fatal("unknown service should not be found")
	}
}

func TestWebBackendPreflightNoChecks(t *testing.T) {
	b := &WebBackend{
		entries: map[string]*webEntry{"web": {engine: operation.Engine{}}},
	}
	res, ok := b.Preflight(context.Background(), "web")
	if !ok || !res.OK || len(res.Checks) != 0 {
		t.Fatalf("empty preflight = %+v", res)
	}
}
