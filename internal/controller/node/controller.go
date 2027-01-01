package node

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
	// ControllerName identifies the node controller in logs and metrics.
	ControllerName = "node"

	// Taint keys managed by the node reconcile.
	TaintKeyUnreachable    = "node.compute.io/unreachable"
	TaintKeyMemoryPressure = "node.compute.io/memory-pressure"
	TaintKeyDiskPressure   = "node.compute.io/disk-pressure"

	// DefaultLeaseDurationSec is the default grace window when a lease omits LeaseDurationSec.
	DefaultLeaseDurationSec = 15

	// DefaultPressureThreshold is the ActualUsage/Allocatable ratio triggering pressure conditions.
	DefaultPressureThreshold = 0.90

	// DefaultScanInterval is the default periodic interval for checking lease expiry.
	DefaultScanInterval = 2 * time.Second

	// DefaultEvictionGrace is how long a node must stay NotReady before NoExecute taints
	// transition bound sandboxes to Failed.
	DefaultEvictionGrace = 30 * time.Second
)

// Options configures optional behavior for the Node reconcile.
type Options struct {
	ScanInterval      time.Duration
	DefaultLeaseGrace time.Duration
	EvictionGrace     time.Duration
	PressureThreshold float64
}

// Controller watches Node and NodeLease objects, enforces lease expiry/reconnect
// taints, and translates ActualUsage pressure into NoSchedule taints.
type Controller struct {
	deps  reconcile.Deps
	opts  Options
	queue *store.WorkQueue[string]
}

// New constructs a Node reconcile.
func New(deps reconcile.Deps, opts Options) *Controller {
	if opts.ScanInterval <= 0 {
		opts.ScanInterval = DefaultScanInterval
	}
	if opts.DefaultLeaseGrace <= 0 {
		opts.DefaultLeaseGrace = DefaultLeaseDurationSec * time.Second
	}
	if opts.EvictionGrace <= 0 {
		opts.EvictionGrace = DefaultEvictionGrace
	}
	if opts.PressureThreshold <= 0 {
		opts.PressureThreshold = DefaultPressureThreshold
	}
	return &Controller{
		deps:  deps,
		opts:  opts,
		queue: store.NewWorkQueue[string](),
	}
}

// Name returns the controller name.
func (c *Controller) Name() string { return ControllerName }

// Run starts watching Nodes and NodeLeases, periodically scans lease expiry,
// and reconciles queued Node IDs until ctx is cancelled.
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
		return reconcile.WatchKind(gctx, c.deps, model.KindNode, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" && ev.Type != model.WatchEventDeleted {
				c.queue.Add(ev.ObjectID)
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindNodeLease, rv, func(ev model.WatchEvent) {
			if ev.NodeID != "" {
				c.queue.Add(ev.NodeID)
				return
			}
			var lease model.NodeLease
			if len(ev.Object) > 0 && json.Unmarshal(ev.Object, &lease) == nil && lease.Spec.NodeID != "" {
				c.queue.Add(lease.Spec.NodeID)
			}
		}, c.resync)
	})
	g.Go(func() error {
		ticker := time.NewTicker(c.opts.ScanInterval)
		defer ticker.Stop()
		for {
			select {
			case <-gctx.Done():
				return nil
			case <-ticker.C:
				nodes, _, err := store.ListTyped[model.Node](gctx, c.deps.Store, model.KindNode, store.ListFilter{})
				if err != nil {
					if gctx.Err() != nil {
						return nil
					}
					c.deps.Log().Warn("node lease scan failed", "error", err)
					continue
				}
				for _, n := range nodes {
					c.queue.Add(n.ID)
				}
			}
		}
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
	nodes, rv, err := store.ListTyped[model.Node](ctx, c.deps.Store, model.KindNode, store.ListFilter{})
	if err != nil {
		return 0, fmt.Errorf("list nodes: %w", err)
	}
	for _, n := range nodes {
		c.queue.Add(n.ID)
	}
	return rv, nil
}

// Reconcile converges a single Node's Ready phase, unreachable taint, and pressure taints.
func (c *Controller) Reconcile(ctx context.Context, nodeID string) error {
	var node model.Node
	if err := c.deps.Store.Get(ctx, model.KindNode, nodeID, &node); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if node.IsDeleting() {
		return nil
	}

	now := c.deps.NowTime()
	lease, err := c.latestLease(ctx, nodeID)
	if err != nil {
		return err
	}

	status := node.Status
	statusChanged := false
	wantAddTaints := make([]model.Taint, 0, 3)
	wantRemoveTaints := make([]model.Taint, 0, 3)
	isUnreachable := false

	// 1. Evaluate NodeLease expiry / missing / reconnect.
	if lease == nil {
		// Missing or deleted NodeLease: if the node has lived past lease grace, mark NotReady.
		if !node.CreatedAt.IsZero() && now.After(node.CreatedAt.Add(c.opts.DefaultLeaseGrace)) {
			isUnreachable = true
			if status.Phase != "NotReady" {
				status.Phase = "NotReady"
				statusChanged = true
			}
			if model.SetCondition(&status.Conditions, model.Condition{
				Type:               "Ready",
				Status:             model.ConditionFalse,
				Reason:             "LeaseMissing",
				Message:            "node lease missing",
				ObservedGeneration: node.Generation,
				LastTransitionTime: now,
			}) {
				statusChanged = true
			}
			wantAddTaints = append(wantAddTaints, model.Taint{Key: TaintKeyUnreachable, Effect: model.TaintEffectNoExecute})
		}
	} else {
		grace := c.opts.DefaultLeaseGrace
		if lease.Spec.LeaseDurationSec > 0 {
			grace = time.Duration(lease.Spec.LeaseDurationSec) * time.Second
		}
		expired := lease.Spec.RenewTime.IsZero() || now.After(lease.Spec.RenewTime.Add(grace))
		if expired {
			isUnreachable = true
			if status.Phase != "NotReady" {
				status.Phase = "NotReady"
				statusChanged = true
			}
			if model.SetCondition(&status.Conditions, model.Condition{
				Type:               "Ready",
				Status:             model.ConditionFalse,
				Reason:             "LeaseExpired",
				Message:            "node lease expired",
				ObservedGeneration: node.Generation,
				LastTransitionTime: now,
			}) {
				statusChanged = true
			}
			wantAddTaints = append(wantAddTaints, model.Taint{Key: TaintKeyUnreachable, Effect: model.TaintEffectNoExecute})
		} else {
			if status.Phase != "Ready" {
				status.Phase = "Ready"
				statusChanged = true
			}
			if model.SetCondition(&status.Conditions, model.Condition{
				Type:               "Ready",
				Status:             model.ConditionTrue,
				Reason:             "LeaseActive",
				Message:            "node lease is active",
				ObservedGeneration: node.Generation,
				LastTransitionTime: now,
			}) {
				statusChanged = true
			}
			wantRemoveTaints = append(wantRemoveTaints, model.Taint{Key: TaintKeyUnreachable, Effect: model.TaintEffectNoExecute})
		}
	}

	// 2. Translate ActualUsage pressure into NoSchedule taints without touching Allocated.
	memLimit := status.Allocatable.MemoryMB
	if memLimit <= 0 {
		memLimit = status.Capacity.MemoryMB
	}
	memPressure := memLimit > 0 && float64(status.ActualUsage.MemoryMB)/float64(memLimit) > c.opts.PressureThreshold
	if memPressure {
		if model.SetCondition(&status.Conditions, model.Condition{
			Type:               "MemoryPressure",
			Status:             model.ConditionTrue,
			Reason:             "HighMemoryUsage",
			Message:            fmt.Sprintf("actual memory usage %dMB exceeds %.0f%% of %dMB", status.ActualUsage.MemoryMB, c.opts.PressureThreshold*100, memLimit),
			ObservedGeneration: node.Generation,
			LastTransitionTime: now,
		}) {
			statusChanged = true
		}
		wantAddTaints = append(wantAddTaints, model.Taint{Key: TaintKeyMemoryPressure, Effect: model.TaintEffectNoSchedule})
	} else {
		if model.SetCondition(&status.Conditions, model.Condition{
			Type:               "MemoryPressure",
			Status:             model.ConditionFalse,
			Reason:             "SufficientMemory",
			ObservedGeneration: node.Generation,
			LastTransitionTime: now,
		}) {
			statusChanged = true
		}
		wantRemoveTaints = append(wantRemoveTaints, model.Taint{Key: TaintKeyMemoryPressure, Effect: model.TaintEffectNoSchedule})
	}

	diskLimit := status.Allocatable.DiskMB
	if diskLimit <= 0 {
		diskLimit = status.Capacity.DiskMB
	}
	diskPressure := diskLimit > 0 && float64(status.ActualUsage.DiskMB)/float64(diskLimit) > c.opts.PressureThreshold
	if diskPressure {
		if model.SetCondition(&status.Conditions, model.Condition{
			Type:               "DiskPressure",
			Status:             model.ConditionTrue,
			Reason:             "HighDiskUsage",
			Message:            fmt.Sprintf("actual disk usage %dMB exceeds %.0f%% of %dMB", status.ActualUsage.DiskMB, c.opts.PressureThreshold*100, diskLimit),
			ObservedGeneration: node.Generation,
			LastTransitionTime: now,
		}) {
			statusChanged = true
		}
		wantAddTaints = append(wantAddTaints, model.Taint{Key: TaintKeyDiskPressure, Effect: model.TaintEffectNoSchedule})
	} else {
		if model.SetCondition(&status.Conditions, model.Condition{
			Type:               "DiskPressure",
			Status:             model.ConditionFalse,
			Reason:             "SufficientDisk",
			ObservedGeneration: node.Generation,
			LastTransitionTime: now,
		}) {
			statusChanged = true
		}
		wantRemoveTaints = append(wantRemoveTaints, model.Taint{Key: TaintKeyDiskPressure, Effect: model.TaintEffectNoSchedule})
	}

	// Determine whether our managed taint deltas actually change node.Spec.Taints.
	previewTaints := append([]model.Taint(nil), node.Spec.Taints...)
	taintsChanged := applyTaintDeltas(&previewTaints, wantAddTaints, wantRemoveTaints)

	rv := node.ResourceVersion
	if statusChanged {
		newRV, err := c.deps.Store.UpdateStatus(ctx, model.KindNode, node.ID, rv, status, status.Phase)
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindNode)
			}
			return err
		}
		rv = newRV
	}

	if taintsChanged {
		// Apply deltas against currentSpec inside UpdateSpec so user-managed taints
		// added concurrently are never overwritten.
		_, err := c.deps.Store.UpdateSpec(ctx, model.KindNode, node.ID, rv, func(currentSpec json.RawMessage) (any, error) {
			var spec model.NodeSpec
			if err := json.Unmarshal(currentSpec, &spec); err != nil {
				return nil, err
			}
			applyTaintDeltas(&spec.Taints, wantAddTaints, wantRemoveTaints)
			return spec, nil
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindNode)
			}
			return err
		}
	}

	// 3. Enforce NoExecute eviction once node has been NotReady longer than EvictionGrace.
	if isUnreachable {
		var readyCond *model.Condition
		for i := range status.Conditions {
			if status.Conditions[i].Type == "Ready" {
				readyCond = &status.Conditions[i]
				break
			}
		}
		if readyCond != nil && readyCond.Status == model.ConditionFalse && !now.Before(readyCond.LastTransitionTime.Add(c.opts.EvictionGrace)) {
			if err := c.evictUnreachableNodeSandboxes(ctx, node.ID, now); err != nil {
				return err
			}
		}
	}

	return nil
}

func (c *Controller) evictUnreachableNodeSandboxes(ctx context.Context, nodeID string, now time.Time) error {
	sbxs, _, err := store.ListTyped[model.Sandbox](ctx, c.deps.Store, model.KindSandbox, store.ListFilter{
		NodeID: nodeID,
	})
	if err != nil {
		return err
	}
	unreachableTaint := model.Taint{Key: TaintKeyUnreachable, Effect: model.TaintEffectNoExecute}
	for _, sbx := range sbxs {
		if sbx.IsDeleting() {
			continue
		}
		if sbx.Status.Phase != "Starting" && sbx.Status.Phase != "Running" {
			continue
		}
		if toleratesTaint(unreachableTaint, sbx.Spec.Placement.Tolerations) {
			continue
		}
		st := sbx.Status
		st.Phase = "Failed"
		model.SetCondition(&st.Conditions, model.Condition{
			Type:               "Ready",
			Status:             model.ConditionFalse,
			Reason:             "NodeUnreachable",
			Message:            fmt.Sprintf("node %s became unreachable (NoExecute eviction)", nodeID),
			ObservedGeneration: sbx.Generation,
			LastTransitionTime: now,
		})
		if _, err := c.deps.Store.UpdateStatus(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, st, st.Phase); err != nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

func toleratesTaint(taint model.Taint, tolerations []model.Toleration) bool {
	for _, tol := range tolerations {
		if tol.Effect != "" && tol.Effect != taint.Effect {
			continue
		}
		op := tol.Operator
		if op == "" {
			op = "Equal"
		}
		if tol.Key == "" && op == "Exists" {
			return true
		}
		if tol.Key != taint.Key {
			continue
		}
		if op == "Exists" || tol.Value == taint.Value {
			return true
		}
	}
	return false
}

func applyTaintDeltas(taints *[]model.Taint, adds, removes []model.Taint) bool {
	changed := false
	for _, t := range adds {
		if ensureTaint(taints, t) {
			changed = true
		}
	}
	for _, t := range removes {
		if removeTaint(taints, t.Key, t.Effect) {
			changed = true
		}
	}
	return changed
}

func (c *Controller) latestLease(ctx context.Context, nodeID string) (*model.NodeLease, error) {
	leases, _, err := store.ListTyped[model.NodeLease](ctx, c.deps.Store, model.KindNodeLease, store.ListFilter{
		NodeID: nodeID,
	})
	if err != nil {
		return nil, err
	}
	var best *model.NodeLease
	for i := range leases {
		if leases[i].Spec.NodeID != nodeID {
			continue
		}
		if best == nil || leases[i].Spec.RenewTime.After(best.Spec.RenewTime) {
			best = &leases[i]
		}
	}
	return best, nil
}

func ensureTaint(taints *[]model.Taint, want model.Taint) bool {
	for _, t := range *taints {
		if t.Key == want.Key && t.Effect == want.Effect {
			return false
		}
	}
	*taints = append(*taints, want)
	return true
}

func removeTaint(taints *[]model.Taint, key string, effect model.TaintEffect) bool {
	for i, t := range *taints {
		if t.Key == key && t.Effect == effect {
			*taints = append((*taints)[:i], (*taints)[i+1:]...)
			return true
		}
	}
	return false
}
