package scheduler

import (
	"testing"
	"time"
)

func TestWorkerRegistryReapStale(t *testing.T) {
	reg := NewWorkerRegistry()

	stale := NewWorker("wrk-stale", "default", nil, nil)
	fresh := NewWorker("wrk-fresh", "default", nil, nil)
	// Manually register into map since we don't need a live TCP socket to verify liveness reaping.
	reg.mu.Lock()
	reg.workers[stale.ID] = stale
	reg.workers[fresh.ID] = fresh
	reg.mu.Unlock()

	stale.lastSeenUnixNano.Store(time.Now().UTC().Add(-2 * time.Minute).UnixNano())
	fresh.Touch()

	reaped := reg.ReapStale(45 * time.Second)
	if len(reaped) != 1 || reaped[0].ID != "wrk-stale" {
		t.Fatalf("expected only wrk-stale to be reaped, got %v", reaped)
	}
	if _, ok := reg.Get("wrk-stale"); ok {
		t.Fatalf("expected wrk-stale removed from registry")
	}
	if _, ok := reg.Get("wrk-fresh"); !ok {
		t.Fatalf("expected wrk-fresh to remain connected")
	}

	// Touching a worker keeps it alive.
	fresh.lastSeenUnixNano.Store(time.Now().UTC().Add(-2 * time.Minute).UnixNano())
	fresh.Touch()
	if got := reg.ReapStale(45 * time.Second); len(got) != 0 {
		t.Fatalf("expected no workers reaped after Touch, got %d", len(got))
	}
}
