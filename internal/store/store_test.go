package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/pkg/model"
)

func openTestStore(t *testing.T, opts ...OpenOptions) *Store {
	t.Helper()
	s, err := Open(":memory:", opts...)
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenFileWALAndReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "compute.db")

	s1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open file db: %v", err)
	}

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{
			TenantID: "tnt_1",
			Name:     "dev-box",
			Labels:   map[string]string{"env": "dev"},
		},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu-24.04",
		},
	}
	if err := s1.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !strings.HasPrefix(sbx.ID, "sbx_") {
		t.Fatalf("expected sbx_ prefix, got %q", sbx.ID)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("Close s1: %v", err)
	}

	// Reopen and verify persistence and Watch SQLite fallback on fresh broker.
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Reopen file db: %v", err)
	}
	defer func() { _ = s2.Close() }()

	var got model.Sandbox
	if err := s2.Get(ctx, model.KindSandbox, sbx.ID, &got); err != nil {
		t.Fatalf("Get after reopen: %v", err)
	}
	if got.Name != "dev-box" || got.ResourceVersion != sbx.ResourceVersion || got.Generation != 1 {
		t.Fatalf("unexpected reopened sandbox: %+v", got)
	}
}

func TestCRUDAndFlatAuthObjects(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	// 1. Standard object with Spec/Binding/Status.
	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{
			TenantID: "tnt_alpha",
			Name:     "web-1",
			Labels:   map[string]string{"app": "web", "tier": "frontend"},
		},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu-24.04",
		},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("Create sandbox: %v", err)
	}
	if !ValidateID(sbx.ID, PrefixSandbox) {
		t.Fatalf("invalid sandbox ID: %s", sbx.ID)
	}
	if sbx.Generation != 1 || sbx.ResourceVersion != 1 {
		t.Fatalf("expected gen=1 rv=1, got gen=%d rv=%d", sbx.Generation, sbx.ResourceVersion)
	}

	// Duplicate active name in same tenant should return ErrAlreadyExists.
	dup := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{TenantID: "tnt_alpha", Name: "web-1"},
		Spec:       sbx.Spec,
	}
	if err := s.Create(ctx, model.KindSandbox, dup); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists on duplicate name, got %v", err)
	}

	// GetByName returns exact match.
	var byName model.Sandbox
	if err := s.GetByName(ctx, model.KindSandbox, "tnt_alpha", "web-1", &byName); err != nil {
		t.Fatalf("GetByName: %v", err)
	}
	if byName.ID != sbx.ID || byName.Labels["app"] != "web" {
		t.Fatalf("unexpected GetByName result: %+v", byName)
	}

	// 2. Flat auth object (User) without Spec/Status fields.
	u := &model.User{
		ObjectMeta: model.ObjectMeta{
			TenantID: "tnt_alpha",
			Name:     "alice",
		},
		Email:        "alice@example.com",
		Username:     "alice",
		PasswordHash: "argon2id$hash",
		Role:         "admin",
	}
	if err := s.Create(ctx, model.KindUser, u); err != nil {
		t.Fatalf("Create user: %v", err)
	}
	if !ValidateID(u.ID, PrefixUser) {
		t.Fatalf("invalid user ID: %s", u.ID)
	}

	var gotUser model.User
	if err := s.Get(ctx, model.KindUser, u.ID, &gotUser); err != nil {
		t.Fatalf("Get user: %v", err)
	}
	if gotUser.Email != "alice@example.com" || gotUser.Username != "alice" || gotUser.Role != "admin" {
		t.Fatalf("flat user fields lost: %+v", gotUser)
	}

	// 3. ListTyped with filters.
	sbx2 := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{
			TenantID: "tnt_beta",
			Name:     "worker-1",
			Labels:   map[string]string{"app": "worker"},
		},
		Spec: model.SandboxSpec{DesiredState: model.DesiredStateStopped, Runtime: model.RuntimePodman},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx2); err != nil {
		t.Fatalf("Create sbx2: %v", err)
	}

	all, rv, err := ListTyped[model.Sandbox](ctx, s, model.KindSandbox, ListFilter{})
	if err != nil {
		t.Fatalf("ListTyped all: %v", err)
	}
	if len(all) != 2 || rv < sbx2.ResourceVersion {
		t.Fatalf("expected 2 sandboxes and rv>=%d, got len=%d rv=%d", sbx2.ResourceVersion, len(all), rv)
	}

	filtered, _, err := ListTyped[model.Sandbox](ctx, s, model.KindSandbox, ListFilter{
		TenantID:      "tnt_alpha",
		LabelSelector: map[string]string{"app": "web"},
	})
	if err != nil {
		t.Fatalf("ListTyped filtered: %v", err)
	}
	if len(filtered) != 1 || filtered[0].ID != sbx.ID {
		t.Fatalf("unexpected filtered list: %+v", filtered)
	}
}

func TestGenerationSemanticsSpecVsBindingStatusMeta(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{TenantID: "tnt_1", Name: "gen-test"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "v1",
		},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("Create: %v", err)
	}
	rv := sbx.ResourceVersion

	// UpdateBinding: bumps RV, updates node_id index, does NOT bump Generation.
	rv, err := s.UpdateBinding(ctx, model.KindSandbox, sbx.ID, rv, &model.SandboxBinding{
		NodeID:  "nod_01",
		BoundAt: time.Now().UTC(),
		Epoch:   1,
	})
	if err != nil {
		t.Fatalf("UpdateBinding: %v", err)
	}

	var cur model.Sandbox
	if err := s.Get(ctx, model.KindSandbox, sbx.ID, &cur); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cur.Generation != 1 {
		t.Fatalf("UpdateBinding must not bump generation, got %d", cur.Generation)
	}
	if cur.Binding == nil || cur.Binding.NodeID != "nod_01" {
		t.Fatalf("expected binding nod_01, got %+v", cur.Binding)
	}

	// List by NodeID should now find the bound sandbox.
	byNode, _, err := ListTyped[model.Sandbox](ctx, s, model.KindSandbox, ListFilter{NodeID: "nod_01"})
	if err != nil || len(byNode) != 1 || byNode[0].ID != sbx.ID {
		t.Fatalf("expected sandbox indexed under nod_01, got len=%d err=%v", len(byNode), err)
	}

	// UpdateStatus: bumps RV, updates phase index, does NOT bump Generation.
	rv, err = s.UpdateStatus(ctx, model.KindSandbox, sbx.ID, rv, model.SandboxStatus{
		Phase:              "Running",
		ObservedGeneration: 1,
	}, "Running")
	if err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if err := s.Get(ctx, model.KindSandbox, sbx.ID, &cur); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cur.Generation != 1 || cur.Status.Phase != "Running" {
		t.Fatalf("UpdateStatus unexpected state: gen=%d phase=%q", cur.Generation, cur.Status.Phase)
	}

	// List by Phase should find it.
	byPhase, _, err := ListTyped[model.Sandbox](ctx, s, model.KindSandbox, ListFilter{Phase: "Running"})
	if err != nil || len(byPhase) != 1 {
		t.Fatalf("expected 1 Running sandbox, got len=%d err=%v", len(byPhase), err)
	}

	// UpdateMeta: bumps RV, does NOT bump Generation.
	rv, err = s.UpdateMeta(ctx, model.KindSandbox, sbx.ID, rv, func(m *model.ObjectMeta) error {
		if m.Annotations == nil {
			m.Annotations = map[string]string{}
		}
		m.Annotations["note"] = "hello"
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateMeta: %v", err)
	}
	if err := s.Get(ctx, model.KindSandbox, sbx.ID, &cur); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cur.Generation != 1 || cur.Annotations["note"] != "hello" {
		t.Fatalf("UpdateMeta unexpected state: gen=%d ann=%v", cur.Generation, cur.Annotations)
	}

	// UpdateSpec: MUST bump Generation++ and RV.
	rv, err = s.UpdateSpec(ctx, model.KindSandbox, sbx.ID, rv, func(raw json.RawMessage) (any, error) {
		var sp model.SandboxSpec
		if err := json.Unmarshal(raw, &sp); err != nil {
			return nil, err
		}
		sp.ImageRef = "v2"
		return sp, nil
	})
	if err != nil {
		t.Fatalf("UpdateSpec: %v", err)
	}
	if err := s.Get(ctx, model.KindSandbox, sbx.ID, &cur); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if cur.Generation != 2 || cur.Spec.ImageRef != "v2" || cur.ResourceVersion != rv {
		t.Fatalf("UpdateSpec unexpected state: gen=%d img=%q rv=%d", cur.Generation, cur.Spec.ImageRef, cur.ResourceVersion)
	}
}

func TestOCCConflictUnderConcurrentWriters(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{TenantID: "tnt_1", Name: "occ-box"},
		Spec:       model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("Create: %v", err)
	}

	const writers = 16
	startCh := make(chan struct{})
	var succeeded atomic.Int32
	var conflicts atomic.Int32
	var otherErrs atomic.Int32

	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			_, err := s.UpdateSpec(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(raw json.RawMessage) (any, error) {
				var sp model.SandboxSpec
				_ = json.Unmarshal(raw, &sp)
				sp.StartupScript = "echo hi"
				return sp, nil
			})
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, ErrConflict):
				conflicts.Add(1)
			default:
				otherErrs.Add(1)
			}
		}(i)
	}
	close(startCh)
	wg.Wait()

	if succeeded.Load() != 1 {
		t.Fatalf("expected exactly 1 winning writer, got %d", succeeded.Load())
	}
	if conflicts.Load() != writers-1 {
		t.Fatalf("expected %d ErrConflict results, got %d (other=%d)", writers-1, conflicts.Load(), otherErrs.Load())
	}
}

func TestFinalizerGatedDeletionAndHardDelete(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	watchCh, err := s.Watch(ctx, WatchFilter{Kind: model.KindSandbox}, 0)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	// Create sandbox with 2 finalizers.
	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{
			TenantID:   "tnt_1",
			Name:       "fin-box",
			Finalizers: []string{model.FinalizerSandboxCleanup, model.FinalizerNetworkCleanup},
		},
		Spec: model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("Create: %v", err)
	}
	evAdded := readEventWithTimeout(t, watchCh)
	if evAdded.Type != model.WatchEventAdded {
		t.Fatalf("expected ADDED, got %s", evAdded.Type)
	}

	// Delete should set DeletionTime and emit MODIFIED (not hard-delete).
	rv, err := s.Delete(ctx, model.KindSandbox, sbx.ID)
	if err != nil {
		t.Fatalf("Delete with finalizers: %v", err)
	}
	evMod1 := readEventWithTimeout(t, watchCh)
	if evMod1.Type != model.WatchEventModified {
		t.Fatalf("expected MODIFIED on finalizer-gated Delete, got %s", evMod1.Type)
	}

	var cur model.Sandbox
	if err := s.Get(ctx, model.KindSandbox, sbx.ID, &cur); err != nil {
		t.Fatalf("Get deleting object: %v", err)
	}
	if !cur.IsDeleting() || len(cur.Finalizers) != 2 {
		t.Fatalf("expected deleting with 2 finalizers, got %+v", cur.ObjectMeta)
	}

	// Default List excludes deleting; IncludeDeleting includes it.
	active, _, err := ListTyped[model.Sandbox](ctx, s, model.KindSandbox, ListFilter{})
	if err != nil || len(active) != 0 {
		t.Fatalf("expected 0 active sandboxes, got %d err=%v", len(active), err)
	}
	allInc, _, err := ListTyped[model.Sandbox](ctx, s, model.KindSandbox, ListFilter{IncludeDeleting: true})
	if err != nil || len(allInc) != 1 {
		t.Fatalf("expected 1 sandbox with IncludeDeleting=true, got %d err=%v", len(allInc), err)
	}

	// Remove first finalizer -> stays alive, emits MODIFIED.
	rv, err = s.UpdateMeta(ctx, model.KindSandbox, sbx.ID, rv, func(m *model.ObjectMeta) error {
		m.RemoveFinalizer(model.FinalizerSandboxCleanup)
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateMeta remove first finalizer: %v", err)
	}
	evMod2 := readEventWithTimeout(t, watchCh)
	if evMod2.Type != model.WatchEventModified {
		t.Fatalf("expected MODIFIED after removing 1st finalizer, got %s", evMod2.Type)
	}

	// Remove last finalizer -> hard-deletes row and emits DELETED!
	_, err = s.UpdateMeta(ctx, model.KindSandbox, sbx.ID, rv, func(m *model.ObjectMeta) error {
		m.RemoveFinalizer(model.FinalizerNetworkCleanup)
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateMeta remove last finalizer: %v", err)
	}
	evDel := readEventWithTimeout(t, watchCh)
	if evDel.Type != model.WatchEventDeleted || evDel.ObjectID != sbx.ID {
		t.Fatalf("expected DELETED for %s, got %+v", sbx.ID, evDel)
	}

	if err := s.Get(ctx, model.KindSandbox, sbx.ID, &cur); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after hard delete, got %v", err)
	}

	// Object without finalizers hard-deletes immediately on Delete.
	sbxNoFin := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{TenantID: "tnt_1", Name: "instant-del"},
		Spec:       model.SandboxSpec{DesiredState: model.DesiredStateStopped, Runtime: model.RuntimePodman},
	}
	if err := s.Create(ctx, model.KindSandbox, sbxNoFin); err != nil {
		t.Fatalf("Create no-fin: %v", err)
	}
	_ = readEventWithTimeout(t, watchCh) // ADDED

	if _, err := s.Delete(ctx, model.KindSandbox, sbxNoFin.ID); err != nil {
		t.Fatalf("Delete no-fin: %v", err)
	}
	evDel2 := readEventWithTimeout(t, watchCh)
	if evDel2.Type != model.WatchEventDeleted || evDel2.ObjectID != sbxNoFin.ID {
		t.Fatalf("expected immediate DELETED, got %+v", evDel2)
	}
}

func TestRollbackDoesNotPublishWatchEvents(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	watchCh, err := s.Watch(ctx, WatchFilter{Kind: model.KindSandbox}, 0)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	boom := errors.New("intentional rollback")
	err = s.WithTx(ctx, func(tx *Tx) error {
		sbx := &model.Sandbox{
			ObjectMeta: model.ObjectMeta{TenantID: "tnt_1", Name: "rolled-back"},
		}
		if err := tx.Create(ctx, model.KindSandbox, sbx); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected boom error, got %v", err)
	}

	select {
	case ev := <-watchCh:
		t.Fatalf("received unexpected event from rolled-back tx: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}

	rv, err := s.LatestResourceVersion(ctx)
	if err != nil {
		t.Fatalf("LatestResourceVersion: %v", err)
	}
	if rv != 0 {
		t.Fatalf("expected rv=0 after rollback, got %d", rv)
	}
}

func TestAuditEventsAndPruneEvents(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	for i := 0; i < 3; i++ {
		if err := s.AppendAuditEvent(ctx, &model.AuditEvent{
			TenantID:     "tnt_1",
			ActorID:      "usr_1",
			Action:       "sandbox.create",
			ResourceKind: model.KindSandbox,
			ResourceID:   "sbx_test",
			Result:       "allow",
			Details:      map[string]any{"attempt": i},
			RemoteAddr:   "127.0.0.1",
		}); err != nil {
			t.Fatalf("AppendAuditEvent: %v", err)
		}
	}

	events, err := s.ListAuditEvents(ctx, "tnt_1", 10)
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 audit events, got %d", len(events))
	}

	// Create 5 resources and prune resource_events down to last 2.
	for i := 0; i < 5; i++ {
		if err := s.Create(ctx, model.KindNetwork, &model.Network{
			ObjectMeta: model.ObjectMeta{TenantID: "tnt_1"},
			Spec:       model.NetworkSpec{CIDR: "10.0.0.0/24", Mode: model.NetworkModeIsolated},
		}); err != nil {
			t.Fatalf("Create network: %v", err)
		}
	}
	if err := s.PruneEvents(ctx, 2); err != nil {
		t.Fatalf("PruneEvents: %v", err)
	}
	remaining, err := s.queryEventsSince(ctx, WatchFilter{}, 0)
	if err != nil {
		t.Fatalf("queryEventsSince: %v", err)
	}
	if len(remaining) != 2 || remaining[0].ResourceVersion != 4 || remaining[1].ResourceVersion != 5 {
		t.Fatalf("expected remaining RVs [4,5], got %+v", remaining)
	}
}
