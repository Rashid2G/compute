package volume

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/Rashid2G/compute/internal/controller/reconcile"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// ControllerName identifies the volume controller in logs and metrics.
	ControllerName = "volume"
)

// Controller watches Volume, VolumeAttachment, VolumeSnapshot, and Sandbox objects.
// It manages FinalizerStorageCleanup and FinalizerVolumeInUse protection and creates
// VolumeAttachment records once Sandboxes are bound to a Node.
type Controller struct {
	deps  reconcile.Deps
	queue *store.WorkQueue[string]
}

// New constructs a Volume reconcile.
func New(deps reconcile.Deps) *Controller {
	return &Controller{
		deps:  deps,
		queue: store.NewWorkQueue[string](),
	}
}

// Name returns the controller name.
func (c *Controller) Name() string { return ControllerName }

// Run starts watching Volumes, VolumeAttachments, VolumeSnapshots, and Sandboxes.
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
		return reconcile.WatchKind(gctx, c.deps, model.KindVolume, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" && ev.Type != model.WatchEventDeleted {
				c.queue.Add("vol:" + ev.ObjectID)
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindVolumeAttachment, rv, func(ev model.WatchEvent) {
			var att model.VolumeAttachment
			if len(ev.Object) > 0 && json.Unmarshal(ev.Object, &att) == nil {
				if att.Spec.VolumeID != "" {
					c.queue.Add("vol:" + att.Spec.VolumeID)
				}
				if att.Spec.SandboxID != "" {
					c.queue.Add("sbx:" + att.Spec.SandboxID)
				}
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindVolumeSnapshot, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" && ev.Type != model.WatchEventDeleted {
				c.queue.Add("vsn:" + ev.ObjectID)
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindSandbox, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" {
				c.queue.Add("sbx:" + ev.ObjectID)
			}
			var sbx model.Sandbox
			if len(ev.Object) > 0 && json.Unmarshal(ev.Object, &sbx) == nil {
				for _, ref := range sbx.Spec.Volumes {
					if ref.VolumeID != "" {
						c.queue.Add("vol:" + ref.VolumeID)
					}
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
	vols, rv, err := store.ListTyped[model.Volume](ctx, c.deps.Store, model.KindVolume, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return 0, fmt.Errorf("list volumes: %w", err)
	}
	for _, v := range vols {
		c.queue.Add("vol:" + v.ID)
	}
	sbxs, _, err := store.ListTyped[model.Sandbox](ctx, c.deps.Store, model.KindSandbox, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return 0, fmt.Errorf("list sandboxes: %w", err)
	}
	for _, s := range sbxs {
		if len(s.Spec.Volumes) > 0 || s.IsDeleting() {
			c.queue.Add("sbx:" + s.ID)
		}
	}
	snaps, _, err := store.ListTyped[model.VolumeSnapshot](ctx, c.deps.Store, model.KindVolumeSnapshot, store.ListFilter{})
	if err != nil {
		return 0, fmt.Errorf("list volume snapshots: %w", err)
	}
	for _, sn := range snaps {
		c.queue.Add("vsn:" + sn.ID)
	}
	return rv, nil
}

// Reconcile dispatches prefixed keys ("vol:<id>", "sbx:<id>", "vsn:<id>").
func (c *Controller) Reconcile(ctx context.Context, key string) error {
	switch {
	case strings.HasPrefix(key, "vol:"):
		return c.ReconcileVolume(ctx, strings.TrimPrefix(key, "vol:"))
	case strings.HasPrefix(key, "sbx:"):
		return c.ReconcileSandbox(ctx, strings.TrimPrefix(key, "sbx:"))
	case strings.HasPrefix(key, "vsn:"):
		return c.ReconcileSnapshot(ctx, strings.TrimPrefix(key, "vsn:"))
	default:
		return c.ReconcileVolume(ctx, key)
	}
}

// ReconcileSandbox creates VolumeAttachment records once a Sandbox is bound and
// deletes them when the Sandbox is deleted.
func (c *Controller) ReconcileSandbox(ctx context.Context, sandboxID string) error {
	var sbx model.Sandbox
	sbxErr := c.deps.Store.Get(ctx, model.KindSandbox, sandboxID, &sbx)
	sbxMissing := errors.Is(sbxErr, store.ErrNotFound)
	if sbxErr != nil && !sbxMissing {
		return sbxErr
	}

	atts, _, err := store.ListTyped[model.VolumeAttachment](ctx, c.deps.Store, model.KindVolumeAttachment, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return err
	}

	existingByVol := make(map[string]model.VolumeAttachment)
	otherAttachmentsByVol := make(map[string][]model.VolumeAttachment)
	for _, att := range atts {
		if att.Spec.SandboxID != sandboxID {
			if !att.IsDeleting() {
				otherAttachmentsByVol[att.Spec.VolumeID] = append(otherAttachmentsByVol[att.Spec.VolumeID], att)
			}
			continue
		}
		if sbxMissing || sbx.IsDeleting() || !sandboxReferencesVolume(&sbx, att.Spec.VolumeID) {
			if _, err := c.deps.Store.Delete(ctx, model.KindVolumeAttachment, att.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if att.Spec.VolumeID != "" {
				c.queue.Add("vol:" + att.Spec.VolumeID)
			}
			continue
		}
		existingByVol[att.Spec.VolumeID] = att
	}

	if sbxMissing || sbx.IsDeleting() || sbx.Binding == nil || sbx.Binding.NodeID == "" {
		return nil
	}

	for _, ref := range sbx.Spec.Volumes {
		if ref.VolumeID == "" {
			continue
		}
		// Enforce RWO exclusion: reject creating/updating a read-write attachment if another
		// sandbox holds the volume, or any attachment if another sandbox holds it read-write.
		rwoConflict := false
		for _, other := range otherAttachmentsByVol[ref.VolumeID] {
			if !ref.ReadOnly || !other.Spec.ReadOnly {
				rwoConflict = true
				break
			}
		}
		if rwoConflict {
			c.deps.Log().Warn("refusing volume attachment due to RWO conflict",
				"sandbox_id", sbx.ID, "volume_id", ref.VolumeID, "read_only", ref.ReadOnly)
			continue
		}

		// Verify volume node locality if already bound.
		var vol model.Volume
		if vErr := c.deps.Store.Get(ctx, model.KindVolume, ref.VolumeID, &vol); vErr == nil {
			if vol.Binding != nil && vol.Binding.NodeID != "" && vol.Binding.NodeID != sbx.Binding.NodeID {
				c.deps.Log().Warn("refusing volume attachment across nodes",
					"sandbox_id", sbx.ID, "sandbox_node", sbx.Binding.NodeID,
					"volume_id", vol.ID, "volume_node", vol.Binding.NodeID)
				continue
			}
		}

		if existing, ok := existingByVol[ref.VolumeID]; ok {
			if existing.Spec.NodeID != sbx.Binding.NodeID || existing.Spec.MountPath != ref.MountPath || existing.Spec.ReadOnly != ref.ReadOnly {
				updated := existing.Spec
				updated.NodeID = sbx.Binding.NodeID
				updated.MountPath = ref.MountPath
				updated.ReadOnly = ref.ReadOnly
				if _, err := c.deps.Store.UpdateSpec(ctx, model.KindVolumeAttachment, existing.ID, existing.ResourceVersion, func(_ json.RawMessage) (any, error) {
					return updated, nil
				}); err != nil {
					if errors.Is(err, store.ErrConflict) {
						c.deps.RecordOCCConflict(model.KindVolumeAttachment)
					}
					return err
				}
			}
			c.queue.Add("vol:" + ref.VolumeID)
			continue
		}

		att := &model.VolumeAttachment{
			ObjectMeta: model.ObjectMeta{
				Name:     fmt.Sprintf("%s-%s", sbx.Name, ref.VolumeID),
				TenantID: sbx.TenantID,
			},
			Spec: model.VolumeAttachmentSpec{
				VolumeID:  ref.VolumeID,
				SandboxID: sbx.ID,
				NodeID:    sbx.Binding.NodeID,
				MountPath: ref.MountPath,
				ReadOnly:  ref.ReadOnly,
			},
			Status: model.VolumeAttachmentStatus{
				Attached: false,
			},
		}
		if err := c.deps.Store.Create(ctx, model.KindVolumeAttachment, att); err != nil {
			return err
		}
		c.queue.Add("vol:" + ref.VolumeID)
	}

	return nil
}

// ReconcileVolume enforces FinalizerStorageCleanup and FinalizerVolumeInUse
// protection so volumes cannot be deleted while mounted by any non-deleted Sandbox.
func (c *Controller) ReconcileVolume(ctx context.Context, volumeID string) error {
	var vol model.Volume
	if err := c.deps.Store.Get(ctx, model.KindVolume, volumeID, &vol); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}

	inUse, err := c.isVolumeInUse(ctx, vol.ID)
	if err != nil {
		return err
	}

	now := c.deps.NowTime()
	rv := vol.ResourceVersion

	if vol.IsDeleting() {
		if inUse {
			// Volume is still mounted: keep FinalizerVolumeInUse and report Terminating.
			status := vol.Status
			changed := false
			if status.Phase != "Terminating" {
				status.Phase = "Terminating"
				changed = true
			}
			if model.SetCondition(&status.Conditions, model.Condition{
				Type:               "InUse",
				Status:             model.ConditionTrue,
				Reason:             "VolumeInUse",
				Message:            "volume cannot be deleted while attached to an active sandbox",
				ObservedGeneration: vol.Generation,
				LastTransitionTime: now,
			}) {
				changed = true
			}
			if changed {
				_, err := c.deps.Store.UpdateStatus(ctx, model.KindVolume, vol.ID, rv, status, status.Phase)
				if err != nil && errors.Is(err, store.ErrConflict) {
					c.deps.RecordOCCConflict(model.KindVolume)
				}
				return err
			}
			return nil
		}

		// Detached: remove FinalizerVolumeInUse. Only remove FinalizerStorageCleanup
		// directly if the volume was never bound to a node (no .ext4 on disk) or the
		// bound node no longer exists in Store. For bound volumes on live nodes,
		// nodeagent owns removing FinalizerStorageCleanup AFTER deleting the .ext4 file.
		canStripStorage := vol.Binding == nil || vol.Binding.NodeID == ""
		if !canStripStorage {
			var boundNode model.Node
			if nErr := c.deps.Store.Get(ctx, model.KindNode, vol.Binding.NodeID, &boundNode); errors.Is(nErr, store.ErrNotFound) {
				canStripStorage = true
			}
		}

		needRemoveInUse := vol.HasFinalizer(model.FinalizerVolumeInUse)
		needRemoveStorage := canStripStorage && vol.HasFinalizer(model.FinalizerStorageCleanup)
		if needRemoveInUse || needRemoveStorage {
			_, err := c.deps.Store.UpdateMeta(ctx, model.KindVolume, vol.ID, rv, func(meta *model.ObjectMeta) error {
				meta.RemoveFinalizer(model.FinalizerVolumeInUse)
				if canStripStorage {
					meta.RemoveFinalizer(model.FinalizerStorageCleanup)
				}
				return nil
			})
			if err != nil && errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindVolume)
			}
			return err
		}
		if vol.Status.Phase != "Terminating" {
			status := vol.Status
			status.Phase = "Terminating"
			_, err := c.deps.Store.UpdateStatus(ctx, model.KindVolume, vol.ID, rv, status, status.Phase)
			if err != nil && errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindVolume)
			}
			return err
		}
		return nil
	}

	// Non-deleting volume: ensure FinalizerStorageCleanup and sync FinalizerVolumeInUse.
	needMeta := !vol.HasFinalizer(model.FinalizerStorageCleanup) ||
		(inUse && !vol.HasFinalizer(model.FinalizerVolumeInUse)) ||
		(!inUse && vol.HasFinalizer(model.FinalizerVolumeInUse))

	if needMeta {
		newRV, err := c.deps.Store.UpdateMeta(ctx, model.KindVolume, vol.ID, rv, func(meta *model.ObjectMeta) error {
			meta.AddFinalizer(model.FinalizerStorageCleanup)
			if inUse {
				meta.AddFinalizer(model.FinalizerVolumeInUse)
			} else {
				meta.RemoveFinalizer(model.FinalizerVolumeInUse)
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindVolume)
			}
			return err
		}
		rv = newRV
	}

	desiredPhase := "Available"
	inUseStatus := model.ConditionFalse
	inUseReason := "Detached"
	if inUse {
		desiredPhase = "InUse"
		inUseStatus = model.ConditionTrue
		inUseReason = "Attached"
	}

	status := vol.Status
	statusChanged := false
	if status.Phase != desiredPhase {
		status.Phase = desiredPhase
		statusChanged = true
	}
	if model.SetCondition(&status.Conditions, model.Condition{
		Type:               "InUse",
		Status:             inUseStatus,
		Reason:             inUseReason,
		ObservedGeneration: vol.Generation,
		LastTransitionTime: now,
	}) {
		statusChanged = true
	}
	if statusChanged {
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindVolume, vol.ID, rv, status, status.Phase)
		if err != nil && errors.Is(err, store.ErrConflict) {
			c.deps.RecordOCCConflict(model.KindVolume)
		}
		return err
	}
	return nil
}

// ReconcileSnapshot initializes snapshot phase and validates the source volume exists.
func (c *Controller) ReconcileSnapshot(ctx context.Context, snapID string) error {
	var snap model.VolumeSnapshot
	if err := c.deps.Store.Get(ctx, model.KindVolumeSnapshot, snapID, &snap); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if snap.IsDeleting() || snap.Status.Phase == "Ready" || snap.Status.Phase == "Failed" {
		return nil
	}

	now := c.deps.NowTime()
	var vol model.Volume
	if err := c.deps.Store.Get(ctx, model.KindVolume, snap.Spec.VolumeID, &vol); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			status := snap.Status
			status.Phase = "Failed"
			model.SetCondition(&status.Conditions, model.Condition{
				Type:               "Ready",
				Status:             model.ConditionFalse,
				Reason:             "SourceVolumeNotFound",
				Message:            fmt.Sprintf("volume %s not found", snap.Spec.VolumeID),
				ObservedGeneration: snap.Generation,
				LastTransitionTime: now,
			})
			_, uerr := c.deps.Store.UpdateStatus(ctx, model.KindVolumeSnapshot, snap.ID, snap.ResourceVersion, status, status.Phase)
			return uerr
		}
		return err
	}

	rv := snap.ResourceVersion
	// Backfill Spec.NodeID once the source volume is bound so nodeagent picks up snapshots
	// requested before volume binding completed.
	if snap.Spec.NodeID == "" && vol.Binding != nil && vol.Binding.NodeID != "" {
		updatedSpec := snap.Spec
		updatedSpec.NodeID = vol.Binding.NodeID
		newRV, err := c.deps.Store.UpdateSpec(ctx, model.KindVolumeSnapshot, snap.ID, rv, func(_ json.RawMessage) (any, error) {
			return updatedSpec, nil
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindVolumeSnapshot)
			}
			return err
		}
		rv = newRV
	}

	if snap.Status.Phase == "" {
		status := snap.Status
		status.Phase = "Pending"
		status.SizeMB = vol.Spec.SizeMB
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindVolumeSnapshot, snap.ID, rv, status, status.Phase)
		return err
	}
	return nil
}

func (c *Controller) isVolumeInUse(ctx context.Context, volumeID string) (bool, error) {
	atts, _, err := store.ListTyped[model.VolumeAttachment](ctx, c.deps.Store, model.KindVolumeAttachment, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return false, err
	}
	for _, att := range atts {
		if att.Spec.VolumeID != volumeID {
			continue
		}
		var sbx model.Sandbox
		if err := c.deps.Store.Get(ctx, model.KindSandbox, att.Spec.SandboxID, &sbx); err == nil {
			return true, nil
		}
	}
	sbxs, _, err := store.ListTyped[model.Sandbox](ctx, c.deps.Store, model.KindSandbox, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return false, err
	}
	for _, sbx := range sbxs {
		if sandboxReferencesVolume(&sbx, volumeID) {
			return true, nil
		}
	}
	return false, nil
}

func sandboxReferencesVolume(sbx *model.Sandbox, volumeID string) bool {
	for _, ref := range sbx.Spec.Volumes {
		if ref.VolumeID == volumeID {
			return true
		}
	}
	return false
}
