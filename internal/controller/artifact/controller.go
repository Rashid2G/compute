package artifact

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sync/errgroup"

	"github.com/Rashid2G/compute/internal/controller/reconcile"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// ControllerName identifies the artifact controller in logs and metrics.
	ControllerName = "artifact"

	// FinalizerArtifactCleanup ensures GC runs before an Artifact is removed.
	FinalizerArtifactCleanup = "compute.io/artifact-cleanup"

	// Artifact lifecycle phases.
	PhaseReady    = "Ready"
	PhaseBuilding = "Building"
	PhaseFailed   = "Failed"
)

// Options configures optional hooks for the Artifact reconcile.
type Options struct {
	// OnDelete is invoked to garbage-collect backing blobs when an Artifact is deleted.
	OnDelete func(ctx context.Context, art *model.Artifact) error
}

// Controller watches Artifact and Node objects, tracks Phase and CachedNodes,
// and triggers GC finalizers when Artifacts are deleted.
type Controller struct {
	deps  reconcile.Deps
	opts  Options
	queue *store.WorkQueue[string]
}

// New constructs an Artifact reconcile.
func New(deps reconcile.Deps, opts Options) *Controller {
	return &Controller{
		deps:  deps,
		opts:  opts,
		queue: store.NewWorkQueue[string](),
	}
}

// Name returns the controller name.
func (c *Controller) Name() string { return ControllerName }

// Run starts watching Artifacts and Nodes and reconciles queued Artifact IDs.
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
		return reconcile.WatchKind(gctx, c.deps, model.KindArtifact, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" && ev.Type != model.WatchEventDeleted {
				c.queue.Add(ev.ObjectID)
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindNode, rv, func(ev model.WatchEvent) {
			// Only prune CachedNodes when a Node is actually deleted (avoid O(Nodes*Artifacts) churn on heartbeats).
			if ev.Type != model.WatchEventDeleted {
				return
			}
			arts, _, err := store.ListTyped[model.Artifact](gctx, c.deps.Store, model.KindArtifact, store.ListFilter{})
			if err != nil {
				return
			}
			for _, a := range arts {
				c.queue.Add(a.ID)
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
	arts, rv, err := store.ListTyped[model.Artifact](ctx, c.deps.Store, model.KindArtifact, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return 0, fmt.Errorf("list artifacts: %w", err)
	}
	for _, a := range arts {
		c.queue.Add(a.ID)
	}
	return rv, nil
}

// Reconcile converges a single Artifact's phase, CachedNodes, and cleanup finalizer.
func (c *Controller) Reconcile(ctx context.Context, artifactID string) error {
	var art model.Artifact
	if err := c.deps.Store.Get(ctx, model.KindArtifact, artifactID, &art); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}

	if art.IsDeleting() {
		if c.opts.OnDelete != nil {
			if err := c.opts.OnDelete(ctx, &art); err != nil {
				return err
			}
		}
		if art.HasFinalizer(FinalizerArtifactCleanup) {
			_, err := c.deps.Store.UpdateMeta(ctx, model.KindArtifact, art.ID, art.ResourceVersion, func(meta *model.ObjectMeta) error {
				meta.RemoveFinalizer(FinalizerArtifactCleanup)
				return nil
			})
			if err != nil && errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindArtifact)
			}
			return err
		}
		return nil
	}

	rv := art.ResourceVersion
	if !art.HasFinalizer(FinalizerArtifactCleanup) {
		newRV, err := c.deps.Store.UpdateMeta(ctx, model.KindArtifact, art.ID, rv, func(meta *model.ObjectMeta) error {
			meta.AddFinalizer(FinalizerArtifactCleanup)
			return nil
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindArtifact)
			}
			return err
		}
		rv = newRV
	}

	nodes, _, err := store.ListTyped[model.Node](ctx, c.deps.Store, model.KindNode, store.ListFilter{})
	if err != nil {
		return err
	}
	liveNodes := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		liveNodes[n.ID] = struct{}{}
	}

	status := art.Status
	statusChanged := false

	// Prune deleted nodes from CachedNodes (including when the last node is removed).
	if len(status.CachedNodes) > 0 {
		pruned := make([]string, 0, len(status.CachedNodes))
		for _, nodeID := range status.CachedNodes {
			if _, ok := liveNodes[nodeID]; ok {
				pruned = append(pruned, nodeID)
			} else {
				statusChanged = true
			}
		}
		status.CachedNodes = pruned
	}

	if status.Phase == "" || status.Phase == "Pending" || (status.Phase == PhaseBuilding && art.Spec.Digest != "") {
		if art.Spec.Digest != "" {
			status.Phase = PhaseReady
		} else if status.Phase == "" {
			status.Phase = PhaseBuilding
		}
		statusChanged = true
	}

	now := c.deps.NowTime()
	readyStatus := model.ConditionFalse
	readyReason := status.Phase
	if status.Phase == PhaseReady {
		readyStatus = model.ConditionTrue
		readyReason = "Available"
	}
	if model.SetCondition(&status.Conditions, model.Condition{
		Type:               "Ready",
		Status:             readyStatus,
		Reason:             readyReason,
		ObservedGeneration: art.Generation,
		LastTransitionTime: now,
	}) {
		statusChanged = true
	}

	if statusChanged {
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindArtifact, art.ID, rv, status, status.Phase)
		if err != nil && errors.Is(err, store.ErrConflict) {
			c.deps.RecordOCCConflict(model.KindArtifact)
		}
		return err
	}
	return nil
}
