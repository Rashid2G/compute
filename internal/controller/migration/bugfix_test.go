package migration

import (
	"context"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/controller/reconcile"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

func TestMigrationFailsWhenTargetNodeNotFound(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_mig_notfound", Name: "mig-nf", TenantID: "ten_1"},
		Spec:       model.SandboxSpec{Runtime: model.RuntimeFirecracker},
		Binding:    &model.SandboxBinding{NodeID: "nod_src", BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := st.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	mig := model.Migration{
		ObjectMeta: model.ObjectMeta{ID: "mig_nf_1", Name: "mig-nf", TenantID: "ten_1"},
		Spec: model.MigrationSpec{
			SandboxID:    sbx.ID,
			TargetNodeID: "nod_does_not_exist",
		},
	}
	if err := st.Create(ctx, model.KindMigration, &mig); err != nil {
		t.Fatalf("create migration: %v", err)
	}

	ctrl := New(reconcile.Deps{Store: st}, Options{})

	// First reconcile: Pending -> Reserving.
	if err := ctrl.Reconcile(ctx, mig.ID); err != nil {
		t.Fatalf("Reconcile 1: %v", err)
	}
	// Second reconcile: Reserving -> Failed (TargetNodeNotFound).
	if err := ctrl.Reconcile(ctx, mig.ID); err != nil {
		t.Fatalf("Reconcile 2: %v", err)
	}

	var got model.Migration
	if err := st.Get(ctx, model.KindMigration, mig.ID, &got); err != nil {
		t.Fatalf("get migration: %v", err)
	}
	if got.Status.Phase != PhaseFailed {
		t.Fatalf("migration phase = %q, want %q", got.Status.Phase, PhaseFailed)
	}
	var found bool
	for _, c := range got.Status.Conditions {
		if c.Type == "Complete" && c.Reason == "TargetNodeNotFound" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected Complete condition with Reason=TargetNodeNotFound, got %+v", got.Status.Conditions)
	}
}
