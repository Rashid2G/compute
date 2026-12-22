package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/internal/sandbox"
)

type reconcileStubDriver struct {
	stubWorkerRuntimeDriver
	events map[string]cruntime.ReconcileEvent
}

func (d *reconcileStubDriver) Reconcile(_ context.Context, known []cruntime.SandboxInstance) ([]cruntime.ReconcileEvent, error) {
	out := make([]cruntime.ReconcileEvent, 0, len(known))
	for _, inst := range known {
		if ev, ok := d.events[inst.ID]; ok {
			out = append(out, ev)
		}
	}
	return out, nil
}

func TestReconcileDriverSandboxes(t *testing.T) {
	ctx := context.Background()
	podmanDrv := &reconcileStubDriver{
		stubWorkerRuntimeDriver: stubWorkerRuntimeDriver{kind: cruntime.KindPodman},
		events: map[string]cruntime.ReconcileEvent{
			"ins_p_alive":   {SandboxID: "ins_p_alive", Kind: cruntime.KindPodman, State: cruntime.NewRuntimeState(cruntime.StateRunning, 101, "running"), Action: "none"},
			"ins_p_gone":    {SandboxID: "ins_p_gone", Kind: cruntime.KindPodman, State: cruntime.NewRuntimeState(cruntime.StateStopped, 0, "missing"), Action: "missing"},
			"ins_p_created": {SandboxID: "ins_p_created", Kind: cruntime.KindPodman, State: cruntime.NewRuntimeState(cruntime.StateStopped, 0, "missing"), Action: "missing"},
		},
	}
	qemuDrv := &reconcileStubDriver{
		stubWorkerRuntimeDriver: stubWorkerRuntimeDriver{kind: cruntime.KindQEMU},
		events: map[string]cruntime.ReconcileEvent{
			"ins_q_alive": {SandboxID: "ins_q_alive", Kind: cruntime.KindQEMU, State: cruntime.NewRuntimeState(cruntime.StateRunning, 300, "running"), Action: "keep"},
			"ins_q_err":   {SandboxID: "ins_q_err", Kind: cruntime.KindQEMU, State: cruntime.NewRuntimeState(cruntime.StateUnknown, 400, "probe failed"), Err: errors.New("probe failed")},
		},
	}

	c, st := newTestWorkerWithSandboxService(t, podmanDrv, qemuDrv)
	svc := sandbox.NewService(cruntime.NewRegistry(podmanDrv, qemuDrv))

	seed := []*db.VM{
		{ID: "p-alive", InternalID: "ins_p_alive", Name: "p-alive", Runtime: "podman", Status: db.StatusRunning, PID: 100},
		{ID: "p-gone", InternalID: "ins_p_gone", Name: "p-gone", Runtime: "podman", Status: db.StatusRunning, PID: 200},
		{ID: "p-created", InternalID: "ins_p_created", Name: "p-created", Runtime: "podman", Status: db.StatusCreated, PID: 0},
		{ID: "q-alive", InternalID: "ins_q_alive", Name: "q-alive", Runtime: "qemu", Status: db.StatusRunning, PID: 300},
		{ID: "q-err", InternalID: "ins_q_err", Name: "q-err", Runtime: "qemu", Status: db.StatusRunning, PID: 400},
		{ID: "fc-skip", InternalID: "ins_fc_skip", Name: "fc-skip", Runtime: "firecracker", Status: db.StatusRunning, PID: 500},
	}
	for _, v := range seed {
		if err := st.SaveVM(ctx, v); err != nil {
			t.Fatalf("seed %s: %v", v.ID, err)
		}
	}

	updated, err := c.ReconcileDriverSandboxes(ctx, c.VMManager, svc)
	if err != nil {
		t.Fatalf("ReconcileDriverSandboxes returned error: %v", err)
	}
	if updated != 2 {
		t.Fatalf("expected 2 updated records (p-alive PID, p-gone stopped), got %d", updated)
	}

	check := func(iid string, wantStatus db.VMStatus, wantPID int) {
		t.Helper()
		got, err := st.GetVM(ctx, iid)
		if err != nil || got == nil {
			t.Fatalf("get %s: %v", iid, err)
		}
		if got.Status != wantStatus || got.PID != wantPID {
			t.Fatalf("%s: got status=%s pid=%d, want status=%s pid=%d", iid, got.Status, got.PID, wantStatus, wantPID)
		}
	}
	check("ins_p_alive", db.StatusRunning, 101)
	check("ins_p_gone", db.StatusStopped, 0)
	check("ins_p_created", db.StatusCreated, 0)
	check("ins_q_alive", db.StatusRunning, 300)
	check("ins_q_err", db.StatusRunning, 400)
	check("ins_fc_skip", db.StatusRunning, 500)
}
