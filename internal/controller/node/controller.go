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
)

// Options configures optional behavior for the Node reconcile.
type Options struct {
	ScanInterval      time.Duration
	DefaultLeaseGrace time.Duration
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

	if err := g.Wait(); err != nil && !errors.Is(err, context.Canceled) {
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
	taints := append([]model.Taint(nil), node.Spec.Taints...)
	taintsChanged := false

	// 1. Evaluate NodeLease expiry / reconnect.
	if lease != nil {
		grace := c.opts.DefaultLeaseGrace
		if lease.Spec.LeaseDurationSec > 0 {
			grace = time.Duration(lease.Spec.LeaseDurationSec) * time.Second
		}
		expired := lease.Spec.RenewTime.IsZero() || now.After(lease.Spec.RenewTime.Add(grace))
		if expired {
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
			if ensureTaint(&taints, model.Taint{Key: TaintKeyUnreachable, Effect: model.TaintEffectNoExecute}) {
				taintsChanged = true
			}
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
			if removeTaint(&taints, TaintKeyUnreachable, model.TaintEffectNoExecute) {
				taintsChanged = true
			}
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
		if ensureTaint(&taints, model.Taint{Key: TaintKeyMemoryPressure, Effect: model.TaintEffectNoSchedule}) {
			taintsChanged = true
		}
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
		if removeTaint(&taints, TaintKeyMemoryPressure, model.TaintEffectNoSchedule) {
			taintsChanged = true
		}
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
		if ensureTaint(&taints, model.Taint{Key: TaintKeyDiskPressure, Effect: model.TaintEffectNoSchedule}) {
			taintsChanged = true
		}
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
		if removeTaint(&taints, TaintKeyDiskPressure, model.TaintEffectNoSchedule) {
			taintsChanged = true
		}
	}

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
		_, err := c.deps.Store.UpdateSpec(ctx, model.KindNode, node.ID, rv, func(currentSpec json.RawMessage) (any, error) {
			var spec model.NodeSpec
			if err := json.Unmarshal(currentSpec, &spec); err != nil {
				return nil, err
			}
			spec.Taints = taints
			return spec, nil
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindNode)
			}
			return err
		}
	}

	return nil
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
