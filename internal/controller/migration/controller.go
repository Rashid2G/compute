package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Rashid2G/compute/internal/controller/reconcile"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// ControllerName identifies the migration controller in logs and metrics.
	ControllerName = "migration"

	// DefaultMigrationTimeout bounds total migration duration before failing cleanly.
	DefaultMigrationTimeout = 15 * time.Minute

	// Migration state-machine phases.
	PhasePending        = "Pending"
	PhaseReserving      = "Reserving"
	PhaseSyncing        = "Syncing"
	PhaseSwitching      = "Switching"
	PhaseCleaningSource = "CleaningSource"
	PhaseSucceeded      = "Succeeded"
	PhaseFailed         = "Failed"
)

// TransferFunc performs disk delta transfer from source to target node.
type TransferFunc func(ctx context.Context, mig *model.Migration, sbx *model.Sandbox) (bytesTransferred int64, err error)

// CleanupSourceFunc tears down source node state after atomic switchover completes.
type CleanupSourceFunc func(ctx context.Context, mig *model.Migration, sbx *model.Sandbox) error

// RollbackClaimFunc releases the scheduler's target capacity claim if migration fails.
type RollbackClaimFunc func(ctx context.Context, mig *model.Migration) error

// Options injects transport/scheduler callbacks into the Migration reconcile.
type Options struct {
	TransferFunc      TransferFunc
	CleanupSourceFunc CleanupSourceFunc
	RollbackClaimFunc RollbackClaimFunc
	Timeout           time.Duration
}

// Controller drives the Migration state machine:
// Pending -> Reserving -> Syncing -> Switching -> CleaningSource -> Succeeded (or Failed).
type Controller struct {
	deps  reconcile.Deps
	opts  Options
	queue *store.WorkQueue[string]
}

// New constructs a Migration reconcile.
func New(deps reconcile.Deps, opts Options) *Controller {
	return &Controller{
		deps:  deps,
		opts:  opts,
		queue: store.NewWorkQueue[string](),
	}
}

// Name returns the controller name.
func (c *Controller) Name() string { return ControllerName }

// Run starts watching Migrations, Sandboxes, and NetworkEndpoints.
func (c *Controller) Run(ctx context.Context) error {
	defer c.queue.ShutDown()

	rv, err := c.resync(ctx)
	if err != nil {
		if reconcile.IsContextDone(ctx, err) {
			return nil
		}
		return err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindMigration, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" && ev.Type != model.WatchEventDeleted {
				c.queue.Add(ev.ObjectID)
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindSandbox, rv, func(ev model.WatchEvent) {
			if ev.ObjectID == "" {
				return
			}
			migs, _, err := store.ListTyped[model.Migration](gctx, c.deps.Store, model.KindMigration, store.ListFilter{})
			if err != nil {
				return
			}
			for _, m := range migs {
				if m.Spec.SandboxID == ev.ObjectID && m.Status.Phase != PhaseSucceeded && m.Status.Phase != PhaseFailed {
					c.queue.Add(m.ID)
				}
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindNetworkEndpoint, rv, func(ev model.WatchEvent) {
			var ep model.NetworkEndpoint
			if len(ev.Object) == 0 || json.Unmarshal(ev.Object, &ep) != nil || ep.Spec.SandboxID == "" {
				return
			}
			migs, _, err := store.ListTyped[model.Migration](gctx, c.deps.Store, model.KindMigration, store.ListFilter{})
			if err != nil {
				return
			}
			for _, m := range migs {
				if m.Spec.SandboxID == ep.Spec.SandboxID && m.Status.Phase != PhaseSucceeded && m.Status.Phase != PhaseFailed {
					c.queue.Add(m.ID)
				}
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.ReconcileLoop(gctx, c.deps, ControllerName, c.queue, c.Reconcile)
	})

	if err := g.Wait(); err != nil && !reconcile.IsContextDone(ctx, err) {
		return err
	}
	return nil
}

func (c *Controller) resync(ctx context.Context) (int64, error) {
	migs, rv, err := store.ListTyped[model.Migration](ctx, c.deps.Store, model.KindMigration, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return 0, fmt.Errorf("list migrations: %w", err)
	}
	for _, m := range migs {
		if m.IsDeleting() || (m.Status.Phase != PhaseSucceeded && m.Status.Phase != PhaseFailed) {
			c.queue.Add(m.ID)
		}
	}
	return rv, nil
}

// Reconcile advances a single Migration through its state machine.
func (c *Controller) Reconcile(ctx context.Context, migrationID string) error {
	var mig model.Migration
	if err := c.deps.Store.Get(ctx, model.KindMigration, migrationID, &mig); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}

	if mig.IsDeleting() {
		return c.reconcileDeleting(ctx, &mig)
	}
	if mig.Status.Phase == PhaseSucceeded || mig.Status.Phase == PhaseFailed {
		return nil
	}

	now := c.deps.NowTime()

	timeout := c.opts.Timeout
	if timeout <= 0 {
		timeout = DefaultMigrationTimeout
	}
	if mig.Status.StartedAt != nil && now.Sub(*mig.Status.StartedAt) > timeout {
		return c.failMigration(ctx, &mig, "MigrationTimedOut", fmt.Sprintf("migration exceeded %s timeout", timeout))
	}

	var sbx model.Sandbox
	if err := c.deps.Store.Get(ctx, model.KindSandbox, mig.Spec.SandboxID, &sbx); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return c.failMigration(ctx, &mig, "SandboxNotFound", fmt.Sprintf("sandbox %s not found", mig.Spec.SandboxID))
		}
		return err
	}

	if sbx.IsDeleting() && mig.Status.Phase != PhaseCleaningSource {
		return c.failMigration(ctx, &mig, "SandboxDeleting", fmt.Sprintf("sandbox %s is being deleted", sbx.ID))
	}

	// Guard against unbound sandbox before switchover.
	if mig.Status.Phase != PhaseCleaningSource && (sbx.Binding == nil || sbx.Binding.NodeID == "") {
		return c.failMigration(ctx, &mig, "SandboxUnbound", fmt.Sprintf("sandbox %s is not bound to any node", sbx.ID))
	}

	// Guard against self-migration (source == target), which would corrupt/delete live sandbox data.
	srcNode := mig.Status.SourceNodeID
	if srcNode == "" && sbx.Binding != nil {
		srcNode = sbx.Binding.NodeID
	}
	if mig.Status.Phase != PhaseCleaningSource {
		if (mig.Spec.TargetNodeID != "" && mig.Spec.TargetNodeID == srcNode) ||
			(mig.Status.TargetNodeID != "" && mig.Status.TargetNodeID == srcNode) {
			return c.failMigration(ctx, &mig, "SelfMigration", fmt.Sprintf("target node %s equals source node", srcNode))
		}
	}

	switch mig.Status.Phase {
	case "", PhasePending:
		// Guard against local volumes that cannot be migrated across nodes.
		if len(sbx.Spec.Volumes) > 0 {
			return c.failMigration(ctx, &mig, "LocalVolumesAttached", "sandboxes with attached local volumes cannot be migrated across nodes")
		}
		// Guard against concurrent active migrations for the same sandbox.
		allMigs, _, err := store.ListTyped[model.Migration](ctx, c.deps.Store, model.KindMigration, store.ListFilter{})
		if err != nil {
			return err
		}
		for _, other := range allMigs {
			if other.ID == mig.ID || other.Spec.SandboxID != mig.Spec.SandboxID {
				continue
			}
			if other.Status.Phase != PhaseSucceeded && other.Status.Phase != PhaseFailed {
				return c.failMigration(ctx, &mig, "ConcurrentMigration", fmt.Sprintf("migration %s is already active for sandbox %s", other.ID, sbx.ID))
			}
		}

		status := mig.Status
		status.Phase = PhaseReserving
		status.ObservedGeneration = mig.Generation
		if sbx.Binding != nil && status.SourceNodeID == "" {
			status.SourceNodeID = sbx.Binding.NodeID
		}
		if status.StartedAt == nil {
			t := now
			status.StartedAt = &t
		}
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Progressing",
			Status:             model.ConditionTrue,
			Reason:             "Reserving",
			Message:            "waiting for scheduler to reserve target capacity",
			ObservedGeneration: mig.Generation,
			LastTransitionTime: now,
		})
		if _, err := c.deps.Store.UpdateStatus(ctx, model.KindMigration, mig.ID, mig.ResourceVersion, status, status.Phase); err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindMigration)
			}
			return err
		}
		c.queue.Add(mig.ID)
		return nil

	case PhaseReserving:
		// Wait for scheduler to assign TargetNodeID and TargetClaimID.
		if mig.Status.TargetNodeID == "" || mig.Status.TargetClaimID == "" {
			if mig.Spec.TargetNodeID != "" {
				var targetNode model.Node
				if err := c.deps.Store.Get(ctx, model.KindNode, mig.Spec.TargetNodeID, &targetNode); err != nil {
					if errors.Is(err, store.ErrNotFound) {
						return c.failMigration(ctx, &mig, "TargetNodeNotFound", fmt.Sprintf("target node %s not found", mig.Spec.TargetNodeID))
					}
					return err
				}
			}
			return nil
		}
		status := mig.Status
		status.Phase = PhaseSyncing
		status.ObservedGeneration = mig.Generation
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Progressing",
			Status:             model.ConditionTrue,
			Reason:             "Syncing",
			Message:            fmt.Sprintf("transferring state from %s to %s", status.SourceNodeID, status.TargetNodeID),
			ObservedGeneration: mig.Generation,
			LastTransitionTime: now,
		})
		if _, err := c.deps.Store.UpdateStatus(ctx, model.KindMigration, mig.ID, mig.ResourceVersion, status, status.Phase); err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindMigration)
			}
			return err
		}
		c.queue.Add(mig.ID)
		return nil

	case PhaseSyncing:
		// For cold migrations, quiesce a running sandbox before transferring its rootfs disk
		// so we never copy a live dirty writable ext4 filesystem.
		if mig.Spec.Strategy != model.MigrationStrategyPreCopy {
			if sbx.Spec.DesiredState == model.DesiredStateRunning && sbx.Status.Phase == "Running" {
				if mig.Annotations["compute.io/migration-was-running"] != "true" {
					if _, err := c.deps.Store.UpdateMeta(ctx, model.KindMigration, mig.ID, mig.ResourceVersion, func(meta *model.ObjectMeta) error {
						if meta.Annotations == nil {
							meta.Annotations = make(map[string]string)
						}
						meta.Annotations["compute.io/migration-was-running"] = "true"
						return nil
					}); err != nil {
						if errors.Is(err, store.ErrConflict) {
							c.deps.RecordOCCConflict(model.KindMigration)
						}
						return err
					}
				}
				if _, err := c.deps.Store.UpdateSpec(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(cur json.RawMessage) (any, error) {
					var sp model.SandboxSpec
					if err := json.Unmarshal(cur, &sp); err != nil {
						return nil, err
					}
					sp.DesiredState = model.DesiredStateStopped
					return sp, nil
				}); err != nil {
					if errors.Is(err, store.ErrConflict) {
						c.deps.RecordOCCConflict(model.KindSandbox)
					}
					return err
				}
				// Wait for source nodeagent to report Stopped before disk transfer.
				return nil
			}
		}

		var bytesTransferred int64
		if c.opts.TransferFunc != nil {
			n, err := c.opts.TransferFunc(ctx, &mig, &sbx)
			if err != nil {
				return c.failMigration(ctx, &mig, "TransferFailed", err.Error())
			}
			bytesTransferred = n
		}
		status := mig.Status
		status.BytesTransferred = bytesTransferred
		status.Phase = PhaseSwitching
		status.ObservedGeneration = mig.Generation
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Progressing",
			Status:             model.ConditionTrue,
			Reason:             "Switching",
			Message:            fmt.Sprintf("atomically switching sandbox binding to %s", status.TargetNodeID),
			ObservedGeneration: mig.Generation,
			LastTransitionTime: now,
		})
		if _, err := c.deps.Store.UpdateStatus(ctx, model.KindMigration, mig.ID, mig.ResourceVersion, status, status.Phase); err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindMigration)
			}
			return err
		}
		c.queue.Add(mig.ID)
		return nil

	case PhaseSwitching:
		// Atomically update Sandbox.Binding (NodeID + Epoch++), add FinalizerMigrationSource,
		// update every NetworkEndpoint.Spec.NodeID, and advance Migration status to CleaningSource.
		eps, _, err := store.ListTyped[model.NetworkEndpoint](ctx, c.deps.Store, model.KindNetworkEndpoint, store.ListFilter{})
		if err != nil {
			return err
		}

		err = c.deps.Store.WithTx(ctx, func(tx *store.Tx) error {
			// 1. Add FinalizerMigrationSource on Sandbox.
			sbxRV, err := tx.UpdateMeta(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(meta *model.ObjectMeta) error {
				meta.AddFinalizer(model.FinalizerMigrationSource)
				return nil
			})
			if err != nil {
				return err
			}

			// 2. Update Sandbox.Binding atomically with incremented Epoch.
			var nextEpoch int64 = 1
			if sbx.Binding != nil {
				nextEpoch = sbx.Binding.Epoch + 1
			}
			newBinding := &model.SandboxBinding{
				NodeID:  mig.Status.TargetNodeID,
				BoundAt: now,
				Epoch:   nextEpoch,
			}
			sbxRV, err = tx.UpdateBinding(ctx, model.KindSandbox, sbx.ID, sbxRV, newBinding)
			if err != nil {
				return err
			}

			// 2b. If the sandbox was running before cold migration quiesced it, restart it on the target node.
			if mig.Annotations["compute.io/migration-was-running"] == "true" && sbx.Spec.DesiredState != model.DesiredStateRunning {
				if _, err := tx.UpdateSpec(ctx, model.KindSandbox, sbx.ID, sbxRV, func(cur json.RawMessage) (any, error) {
					var sp model.SandboxSpec
					if err := json.Unmarshal(cur, &sp); err != nil {
						return nil, err
					}
					sp.DesiredState = model.DesiredStateRunning
					return sp, nil
				}); err != nil {
					return err
				}
			}

			// 3. Update every NetworkEndpoint for this sandbox to point to TargetNodeID.
			for _, ep := range eps {
				if ep.Spec.SandboxID != sbx.ID {
					continue
				}
				updatedSpec := ep.Spec
				updatedSpec.NodeID = mig.Status.TargetNodeID
				if _, err := tx.UpdateSpec(ctx, model.KindNetworkEndpoint, ep.ID, ep.ResourceVersion, func(_ json.RawMessage) (any, error) {
					return updatedSpec, nil
				}); err != nil {
					return err
				}
			}

			// 4. Advance Migration to CleaningSource.
			status := mig.Status
			status.Phase = PhaseCleaningSource
			status.ObservedGeneration = mig.Generation
			model.SetCondition(&status.Conditions, model.Condition{
				Type:               "Progressing",
				Status:             model.ConditionTrue,
				Reason:             "CleaningSource",
				Message:            fmt.Sprintf("cleaning source node %s", status.SourceNodeID),
				ObservedGeneration: mig.Generation,
				LastTransitionTime: now,
			})
			if _, err := tx.UpdateStatus(ctx, model.KindMigration, mig.ID, mig.ResourceVersion, status, status.Phase); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindMigration)
			}
			return err
		}
		c.queue.Add(mig.ID)
		return nil

	case PhaseCleaningSource:
		if c.opts.CleanupSourceFunc != nil {
			if err := c.opts.CleanupSourceFunc(ctx, &mig, &sbx); err != nil {
				return err
			}
		}

		// Atomically remove FinalizerMigrationSource from Sandbox and mark Migration Succeeded.
		err := c.deps.Store.WithTx(ctx, func(tx *store.Tx) error {
			if sbx.HasFinalizer(model.FinalizerMigrationSource) {
				if _, err := tx.UpdateMeta(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(meta *model.ObjectMeta) error {
					meta.RemoveFinalizer(model.FinalizerMigrationSource)
					return nil
				}); err != nil {
					return err
				}
			}

			status := mig.Status
			status.Phase = PhaseSucceeded
			status.ObservedGeneration = mig.Generation
			t := now
			status.FinishedAt = &t
			model.SetCondition(&status.Conditions, model.Condition{
				Type:               "Complete",
				Status:             model.ConditionTrue,
				Reason:             "Succeeded",
				Message:            fmt.Sprintf("migrated from %s to %s", status.SourceNodeID, status.TargetNodeID),
				ObservedGeneration: mig.Generation,
				LastTransitionTime: now,
			})
			if _, err := tx.UpdateStatus(ctx, model.KindMigration, mig.ID, mig.ResourceVersion, status, status.Phase); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindMigration)
			}
			return err
		}
		return nil

	default:
		return nil
	}
}

func (c *Controller) reconcileDeleting(ctx context.Context, mig *model.Migration) error {
	// Roll back any active target capacity claim if migration did not complete switchover.
	if mig.Status.TargetClaimID != "" && mig.Status.Phase != PhaseSucceeded && mig.Status.Phase != PhaseFailed && c.opts.RollbackClaimFunc != nil {
		if err := c.opts.RollbackClaimFunc(ctx, mig); err != nil {
			c.deps.Log().Warn("rollback claim during migration deletion failed",
				"migration_id", mig.ID, "error", err)
		}
	}

	// If sandbox still carries FinalizerMigrationSource, clean it up so the sandbox isn't stuck.
	if mig.Spec.SandboxID != "" {
		var sbx model.Sandbox
		if err := c.deps.Store.Get(ctx, model.KindSandbox, mig.Spec.SandboxID, &sbx); err == nil && sbx.HasFinalizer(model.FinalizerMigrationSource) {
			if mig.Status.Phase == PhaseCleaningSource && c.opts.CleanupSourceFunc != nil {
				_ = c.opts.CleanupSourceFunc(ctx, mig, &sbx)
			}
			if _, err := c.deps.Store.UpdateMeta(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(meta *model.ObjectMeta) error {
				meta.RemoveFinalizer(model.FinalizerMigrationSource)
				return nil
			}); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
	}

	// Strip FinalizerMigrationSource from the Migration itself so deletion finishes cleanly.
	if mig.HasFinalizer(model.FinalizerMigrationSource) {
		if _, err := c.deps.Store.UpdateMeta(ctx, model.KindMigration, mig.ID, mig.ResourceVersion, func(meta *model.ObjectMeta) error {
			meta.RemoveFinalizer(model.FinalizerMigrationSource)
			return nil
		}); err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindMigration)
			}
			return err
		}
	}
	return nil
}

func (c *Controller) failMigration(ctx context.Context, mig *model.Migration, reason, message string) error {
	if mig.Status.TargetClaimID != "" && c.opts.RollbackClaimFunc != nil {
		if err := c.opts.RollbackClaimFunc(ctx, mig); err != nil {
			c.deps.Log().Warn("failed to rollback target migration claim",
				"migration_id", mig.ID, "claim_id", mig.Status.TargetClaimID, "error", err)
		}
	}

	now := c.deps.NowTime()
	status := mig.Status
	status.Phase = PhaseFailed
	status.ObservedGeneration = mig.Generation
	t := now
	status.FinishedAt = &t
	model.SetCondition(&status.Conditions, model.Condition{
		Type:               "Complete",
		Status:             model.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: mig.Generation,
		LastTransitionTime: now,
	})
	_, err := c.deps.Store.UpdateStatus(ctx, model.KindMigration, mig.ID, mig.ResourceVersion, status, status.Phase)
	if err != nil && errors.Is(err, store.ErrConflict) {
		c.deps.RecordOCCConflict(model.KindMigration)
	}
	return err
}
