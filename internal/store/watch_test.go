package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Rashid2G/compute/pkg/model"
)

func readEventWithTimeout(t *testing.T, ch <-chan model.WatchEvent) model.WatchEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatalf("watch channel closed unexpectedly")
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for watch event")
		return model.WatchEvent{}
	}
}

func TestWatchReplayFromRingAndSQLiteOutboxNoDuplicates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Small ring buffer (4) forces older events to be replayed from SQLite resource_events.
	s := openTestStore(t, OpenOptions{RingBufferSize: 4, WatchBufferSize: 64})

	const totalBeforeWatch = 12
	for i := 1; i <= totalBeforeWatch; i++ {
		sbx := &model.Sandbox{
			ObjectMeta: model.ObjectMeta{
				TenantID: "tnt_1",
				Name:     fmt.Sprintf("sbx-%d", i),
			},
			Spec: model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker},
		}
		if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}

	// 1. Replay from sinceRV=0: must fetch from SQLite outbox + ring buffer with zero gaps/duplicates.
	chAll, err := s.Watch(ctx, WatchFilter{Kind: model.KindSandbox}, 0)
	if err != nil {
		t.Fatalf("Watch(0): %v", err)
	}

	// Emit 3 more live events after watch starts.
	for i := totalBeforeWatch + 1; i <= totalBeforeWatch+3; i++ {
		sbx := &model.Sandbox{
			ObjectMeta: model.ObjectMeta{
				TenantID: "tnt_1",
				Name:     fmt.Sprintf("sbx-%d", i),
			},
			Spec: model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker},
		}
		if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
			t.Fatalf("Create live %d: %v", i, err)
		}
	}

	expectedTotal := totalBeforeWatch + 3
	for expectedRV := int64(1); expectedRV <= int64(expectedTotal); expectedRV++ {
		ev := readEventWithTimeout(t, chAll)
		if ev.ResourceVersion != expectedRV {
			t.Fatalf("SQLite+live watch expected RV %d, got %d", expectedRV, ev.ResourceVersion)
		}
		if ev.Type != model.WatchEventAdded {
			t.Fatalf("expected ADDED, got %s", ev.Type)
		}
	}

	// 2. Replay purely from ring buffer (sinceRV = expectedTotal - 2 -> should get last 2 events).
	chRing, err := s.Watch(ctx, WatchFilter{Kind: model.KindSandbox}, int64(expectedTotal-2))
	if err != nil {
		t.Fatalf("Watch(ring): %v", err)
	}
	for expectedRV := int64(expectedTotal - 1); expectedRV <= int64(expectedTotal); expectedRV++ {
		ev := readEventWithTimeout(t, chRing)
		if ev.ResourceVersion != expectedRV {
			t.Fatalf("ring watch expected RV %d, got %d", expectedRV, ev.ResourceVersion)
		}
	}
}

func TestWatchFilterByNodeAndTenant(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := openTestStore(t)

	chNode1, err := s.Watch(ctx, WatchFilter{Kind: model.KindSandbox, NodeID: "nod_1"}, 0)
	if err != nil {
		t.Fatalf("Watch node1: %v", err)
	}

	sbx1 := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{TenantID: "tnt_1", Name: "on-node-1"},
		Spec:       model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker},
	}
	sbx2 := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{TenantID: "tnt_2", Name: "on-node-2"},
		Spec:       model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx1); err != nil {
		t.Fatalf("Create sbx1: %v", err)
	}
	if err := s.Create(ctx, model.KindSandbox, sbx2); err != nil {
		t.Fatalf("Create sbx2: %v", err)
	}

	if _, err := s.UpdateBinding(ctx, model.KindSandbox, sbx2.ID, sbx2.ResourceVersion, &model.SandboxBinding{NodeID: "nod_2"}); err != nil {
		t.Fatalf("Bind sbx2: %v", err)
	}
	if _, err := s.UpdateBinding(ctx, model.KindSandbox, sbx1.ID, sbx1.ResourceVersion, &model.SandboxBinding{NodeID: "nod_1"}); err != nil {
		t.Fatalf("Bind sbx1: %v", err)
	}

	ev := readEventWithTimeout(t, chNode1)
	if ev.ObjectID != sbx1.ID || ev.NodeID != "nod_1" {
		t.Fatalf("expected event for %s on nod_1, got %+v", sbx1.ID, ev)
	}
}

func TestWatchSlowSubscriberDroppedCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := openTestStore(t, OpenOptions{RingBufferSize: 32, WatchBufferSize: 2})

	slowCh, err := s.Watch(ctx, WatchFilter{Kind: model.KindSandbox}, 0)
	if err != nil {
		t.Fatalf("Watch slow: %v", err)
	}

	// Publish far more events than WatchBufferSize without reading slowCh.
	// Publisher must not block.
	for i := 0; i < 20; i++ {
		if err := s.Create(ctx, model.KindSandbox, &model.Sandbox{
			ObjectMeta: model.ObjectMeta{TenantID: "tnt_1"},
			Spec:       model.SandboxSpec{DesiredState: model.DesiredStateStopped, Runtime: model.RuntimePodman},
		}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}

	// Drain slowCh; it must close cleanly (possibly ending with WatchEventClosed).
	deadline := time.After(2 * time.Second)
	closed := false
	for !closed {
		select {
		case _, ok := <-slowCh:
			if !ok {
				closed = true
			}
		case <-deadline:
			t.Fatalf("slow subscriber channel was not closed after buffer overflow")
		}
	}
}
