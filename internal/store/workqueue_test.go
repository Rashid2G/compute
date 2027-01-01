package store

import (
	"context"
	"testing"
	"time"
)

func TestWorkQueueInFlightDeduplication(t *testing.T) {
	ctx := context.Background()
	q := NewWorkQueue[string]()
	defer q.ShutDown()

	// Duplicate adds before Get collapse into a single item.
	q.Add("sbx_1")
	q.Add("sbx_1")
	q.Add("sbx_2")
	if q.Len() != 2 {
		t.Fatalf("expected Len=2, got %d", q.Len())
	}

	k1, ok := q.Get(ctx)
	if !ok || k1 != "sbx_1" {
		t.Fatalf("expected sbx_1, got %q ok=%v", k1, ok)
	}

	// Re-adding sbx_1 multiple times while it is in-flight must NOT enqueue it yet.
	q.Add("sbx_1")
	q.Add("sbx_1")
	q.Add("sbx_1")
	if q.Len() != 1 { // only sbx_2 should be waiting
		t.Fatalf("expected Len=1 while sbx_1 is in-flight, got %d", q.Len())
	}

	// Calling Done(sbx_1) must immediately re-enqueue sbx_1 once.
	q.Done("sbx_1")
	if q.Len() != 2 {
		t.Fatalf("expected Len=2 after Done(sbx_1), got %d", q.Len())
	}

	k2, ok := q.Get(ctx)
	if !ok || k2 != "sbx_2" {
		t.Fatalf("expected sbx_2, got %q ok=%v", k2, ok)
	}
	q.Done("sbx_2")

	k3, ok := q.Get(ctx)
	if !ok || k3 != "sbx_1" {
		t.Fatalf("expected re-enqueued sbx_1, got %q ok=%v", k3, ok)
	}
	q.Done("sbx_1")

	if q.Len() != 0 {
		t.Fatalf("expected Len=0 after draining, got %d", q.Len())
	}
}

func TestWorkQueueExponentialBackoffAndForget(t *testing.T) {
	ctx := context.Background()
	q := NewWorkQueueWithBackoff[string](10*time.Millisecond, 40*time.Millisecond)
	defer q.ShutDown()

	// Verify nextBackoff progression: 10ms -> 20ms -> 40ms -> 40ms (capped).
	want := []time.Duration{
		10 * time.Millisecond,
		20 * time.Millisecond,
		40 * time.Millisecond,
		40 * time.Millisecond,
	}
	for i, exp := range want {
		got := q.nextBackoff("key_a")
		if got != exp {
			t.Fatalf("step %d: expected %v, got %v", i, exp, got)
		}
	}

	// Forget resets backoff to baseDelay.
	q.Forget("key_a")
	if got := q.nextBackoff("key_a"); got != 10*time.Millisecond {
		t.Fatalf("expected 10ms after Forget, got %v", got)
	}

	// AddRateLimited actually delivers the key after backoff.
	q.Forget("key_b")
	start := time.Now()
	q.AddRateLimited("key_b")
	k, ok := q.Get(ctx)
	elapsed := time.Since(start)
	if !ok || k != "key_b" {
		t.Fatalf("expected key_b, got %q ok=%v", k, ok)
	}
	if elapsed < 8*time.Millisecond {
		t.Fatalf("expected rate-limited delay >= ~10ms, got %v", elapsed)
	}
	q.Done("key_b")
}

func TestWorkQueueShutDownAndContextCancel(t *testing.T) {
	q := NewWorkQueue[string]()

	// Context cancellation unblocks Get cleanly.
	cancelCtx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan bool, 1)
	go func() {
		_, ok := q.Get(cancelCtx)
		doneCh <- ok
	}()
	cancel()
	select {
	case ok := <-doneCh:
		if ok {
			t.Fatalf("expected ok=false on context cancel")
		}
	case <-time.After(time.Second):
		t.Fatalf("Get did not unblock on context cancel")
	}

	// Pending AddAfter timer is cancelled on ShutDown and waiting Get unblocks.
	q.AddAfter("late_key", 10*time.Second)

	waiterDone := make(chan bool, 1)
	go func() {
		_, ok := q.Get(context.Background())
		waiterDone <- ok
	}()

	time.Sleep(10 * time.Millisecond)
	q.ShutDown()

	select {
	case ok := <-waiterDone:
		if ok {
			t.Fatalf("expected ok=false after ShutDown")
		}
	case <-time.After(time.Second):
		t.Fatalf("Get did not unblock on ShutDown")
	}
}
