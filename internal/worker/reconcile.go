package worker

import (
	"context"
	"log"
	"time"

	"github.com/Rashid2G/compute/internal/db"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/internal/sandbox"
	"github.com/Rashid2G/compute/internal/vm"
)

// ReconcileDriverSandboxes reconciles non-Firecracker sandboxes (Podman, QEMU)
// persisted in worker.db against their runtime drivers on startup. It preserves
// running rows, reserves live QEMU CIDs, and marks vanished or stopped active
// sandboxes as stopped without clobbering created rows or failing on probe errors.
func (c *Client) ReconcileDriverSandboxes(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service) (int, error) {
	if mgr == nil || svc == nil || mgr.GetStore() == nil {
		return 0, nil
	}
	vms, err := mgr.GetStore().ListVMs(ctx)
	if err != nil {
		return 0, err
	}

	known := make([]cruntime.SandboxInstance, 0)
	byID := make(map[string]*db.VM)
	for _, v := range vms {
		if !isDriverManagedVM(v) {
			continue
		}
		kind, normErr := cruntime.NormalizeKind(v.Runtime)
		if normErr != nil {
			continue
		}
		inst := c.buildDriverSandboxInstance(v, kind, mgr)
		known = append(known, *inst)
		byID[inst.ID] = v
	}
	if len(known) == 0 {
		return 0, nil
	}

	events, recErr := svc.Reconcile(ctx, known)
	updated := 0
	for _, ev := range events {
		if ev.Err != nil {
			log.Printf("[worker] reconcile skipped for %s (%s): %v", ev.SandboxID, ev.Kind, ev.Err)
			continue
		}
		v := byID[ev.SandboxID]
		if v == nil {
			continue
		}
		changed := false
		switch ev.State.State() {
		case cruntime.StateRunning:
			if v.Status != db.StatusRunning {
				v.Status = db.StatusRunning
				changed = true
			}
			if ev.State.PID > 0 && v.PID != ev.State.PID {
				v.PID = ev.State.PID
				changed = true
			}
		case cruntime.StatePaused:
			if v.Status != db.StatusPaused {
				v.Status = db.StatusPaused
				changed = true
			}
		case cruntime.StateStopped:
			if v.Status.IsActiveRunning() || v.Status == db.StatusPaused {
				v.Status = db.StatusStopped
				v.PID = 0
				changed = true
				if ev.Kind == cruntime.KindQEMU && mgr.GetNetworkManager() != nil && v.TAPDevice != "" {
					_ = mgr.GetNetworkManager().RemoveTAP(ctx, v.TAPDevice)
				}
			}
		default:
			// Preserve persisted status on unknown/transient states.
			continue
		}
		if !changed {
			continue
		}
		v.UpdatedAt = time.Now().UTC()
		if err := mgr.SaveVMRecord(ctx, v); err != nil {
			log.Printf("[worker] failed to persist reconciled status for %s (%s): %v", v.Name, v.InternalID, err)
			continue
		}
		updated++
	}
	return updated, recErr
}
