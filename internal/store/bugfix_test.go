package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/pkg/model"
)

func TestFlatObjectUpdateSpecPreservesMeta(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	tok := &model.NodeToken{
		ObjectMeta: model.ObjectMeta{
			TenantID: "system",
			Name:     "join-tok-1",
		},
		TokenHash: "sha256:abc",
		SingleUse: true,
	}
	if err := s.Create(ctx, model.KindNodeToken, tok); err != nil {
		t.Fatalf("create node token: %v", err)
	}
	origID := tok.ID
	origRV := tok.ResourceVersion
	origCreated := tok.CreatedAt

	// Simulate UpdateSpec returning a typed flat struct with zero ObjectMeta.
	newRV, err := s.UpdateSpec(ctx, model.KindNodeToken, origID, origRV, func(cur json.RawMessage) (any, error) {
		var updated model.NodeToken
		updated.TokenHash = "sha256:abc"
		updated.SingleUse = true
		updated.UsedByNodeID = "nod_worker1"
		return updated, nil
	})
	if err != nil {
		t.Fatalf("update spec: %v", err)
	}
	if newRV <= origRV {
		t.Fatalf("expected rv > %d, got %d", origRV, newRV)
	}

	var got model.NodeToken
	if err := s.Get(ctx, model.KindNodeToken, origID, &got); err != nil {
		t.Fatalf("get node token: %v", err)
	}
	if got.ID != origID {
		t.Fatalf("expected ID %q, got %q", origID, got.ID)
	}
	if got.ResourceVersion != newRV {
		t.Fatalf("expected RV %d, got %d", newRV, got.ResourceVersion)
	}
	if got.Generation != 2 {
		t.Fatalf("expected generation 2, got %d", got.Generation)
	}
	if got.Name != "join-tok-1" || got.TenantID != "system" {
		t.Fatalf("unexpected meta: name=%q tenant=%q", got.Name, got.TenantID)
	}
	if got.UsedByNodeID != "nod_worker1" {
		t.Fatalf("expected used_by_node_id nod_worker1, got %q", got.UsedByNodeID)
	}
	if got.CreatedAt.IsZero() || !got.CreatedAt.Equal(origCreated) {
		t.Fatalf("expected CreatedAt preserved (%v), got %v", origCreated, got.CreatedAt)
	}
}

func TestGetByNameEmptyReturnsNotFound(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	sbx := &model.Sandbox{ObjectMeta: model.ObjectMeta{TenantID: "t1"}}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("create: %v", err)
	}

	var out model.Sandbox
	if err := s.GetByName(ctx, model.KindSandbox, "t1", "", &out); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for empty name, got %v", err)
	}
}

func TestWatchReplayAfterRestartWithNewWrite(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	s1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	ctx := context.Background()

	sbx1 := &model.Sandbox{ObjectMeta: model.ObjectMeta{TenantID: "t1", Name: "sbx-1"}}
	if err := s1.Create(ctx, model.KindSandbox, sbx1); err != nil {
		t.Fatalf("create sbx1: %v", err)
	}
	sinceRV := sbx1.ResourceVersion

	sbx2 := &model.Sandbox{ObjectMeta: model.ObjectMeta{TenantID: "t1", Name: "sbx-2"}}
	if err := s1.Create(ctx, model.KindSandbox, sbx2); err != nil {
		t.Fatalf("create sbx2: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	// Reopen (simulating master restart) and perform 1 new write so ringCount == 1, ringEvicted == false.
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open s2: %v", err)
	}
	defer s2.Close()

	sbx3 := &model.Sandbox{ObjectMeta: model.ObjectMeta{TenantID: "t1", Name: "sbx-3"}}
	if err := s2.Create(ctx, model.KindSandbox, sbx3); err != nil {
		t.Fatalf("create sbx3: %v", err)
	}

	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ch, err := s2.Watch(wctx, WatchFilter{Kind: model.KindSandbox}, sinceRV)
	if err != nil {
		t.Fatalf("watch: %v", err)
	}

	var got []string
	for len(got) < 2 {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("watch closed early after %v", got)
			}
			got = append(got, ev.ObjectID)
		case <-wctx.Done():
			t.Fatalf("timeout waiting for replayed events, got %v", got)
		}
	}
	if got[0] != sbx2.ID || got[1] != sbx3.ID {
		t.Fatalf("expected [%s, %s], got %v", sbx2.ID, sbx3.ID, got)
	}
}

func TestWatchFilterNodeIDUnbindAndMigrationAway(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{TenantID: "t1", Name: "mig-sbx"},
		Binding:    &model.SandboxBinding{NodeID: "nod_1"},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("create: %v", err)
	}
	sinceRV := sbx.ResourceVersion

	chNode1, err := s.Watch(ctx, WatchFilter{Kind: model.KindSandbox, NodeID: "nod_1"}, sinceRV)
	if err != nil {
		t.Fatalf("watch nod_1: %v", err)
	}

	// Migrate sandbox from nod_1 to nod_2.
	newRV, err := s.UpdateBinding(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, &model.SandboxBinding{NodeID: "nod_2"})
	if err != nil {
		t.Fatalf("update binding: %v", err)
	}

	select {
	case ev := <-chNode1:
		if ev.Type != model.WatchEventDeleted {
			t.Fatalf("expected DELETED for nod_1 on migration away, got %s", ev.Type)
		}
		if ev.ObjectID != sbx.ID || ev.ResourceVersion != newRV {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for migration-away DELETED event on nod_1")
	}

	// Verify DB replay from sinceRV also delivers the migration-away DELETED event to nod_1.
	events, err := s.queryEventsSince(ctx, WatchFilter{Kind: model.KindSandbox, NodeID: "nod_1"}, sinceRV)
	if err != nil {
		t.Fatalf("queryEventsSince: %v", err)
	}
	if len(events) != 1 || events[0].Type != model.WatchEventDeleted || events[0].ObjectID != sbx.ID {
		t.Fatalf("expected 1 replayed DELETED event, got %+v", events)
	}
}

func TestWithTxPanicRollsBackAndDoesNotDeadlock(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	sbx := &model.Sandbox{ObjectMeta: model.ObjectMeta{TenantID: "t1", Name: "panic-sbx"}}

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic")
			}
		}()
		_ = s.WithTx(ctx, func(tx *Tx) error {
			if err := tx.Create(ctx, model.KindSandbox, sbx); err != nil {
				return err
			}
			panic("boom")
		})
	}()

	// Pointer must not have been mutated since tx rolled back.
	if sbx.ID != "" {
		t.Fatalf("expected caller pointer not mutated on rollback, got ID=%q", sbx.ID)
	}

	// Subsequent write must succeed without deadlocking writerDB.
	sbx2 := &model.Sandbox{ObjectMeta: model.ObjectMeta{TenantID: "t1", Name: "after-panic"}}
	if err := s.Create(ctx, model.KindSandbox, sbx2); err != nil {
		t.Fatalf("create after panic failed: %v", err)
	}
}

func TestStoreCloseRacesSafelyWithWithTx(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	started := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = s.WithTx(ctx, func(tx *Tx) error {
			close(started)
			time.Sleep(25 * time.Millisecond)
			return tx.Create(ctx, model.KindSandbox, &model.Sandbox{ObjectMeta: model.ObjectMeta{TenantID: "t1"}})
		})
	}()
	<-started
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	wg.Wait()
}

func TestWorkQueueSupersededAddAfterAndUnknownDone(t *testing.T) {
	q := NewWorkQueue[string]()
	defer q.ShutDown()

	// Superseded AddAfter must not fire early.
	q.AddAfter("k1", 30*time.Millisecond)
	q.AddAfter("k1", 200*time.Millisecond)

	time.Sleep(60 * time.Millisecond)
	if q.Len() != 0 {
		t.Fatalf("expected superseded timer not to enqueue early, len=%d", q.Len())
	}

	// Done on a non-processing key must not duplicate an already-queued item.
	q.Add("k2")
	q.Done("k2")
	if q.Len() != 1 {
		t.Fatalf("expected len=1 after Done on non-processing key, got %d", q.Len())
	}
}
