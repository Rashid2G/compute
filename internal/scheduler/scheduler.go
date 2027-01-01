package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

// Options configures the watch-driven Scheduler.
type Options struct {
	Strategy       ScoringStrategy
	SystemReserved model.ResourceVector
	Metrics        *telemetry.ComputeMetrics
	Logger         *slog.Logger
	// SyncInterval periodically reconciles Node.Status.Allocated and Prometheus gauges.
	// Defaults to 30s when <= 0.
	SyncInterval time.Duration
	// FrameworkOptions overrides default framework plugins if non-nil.
	FrameworkOptions *FrameworkOptions
}

// Scheduler watches Sandbox, Volume, Migration, Node, and Tenant objects in Store,
// enqueues unbound/pending workloads into a per-tenant DRRQueue, runs the pluggable
// scheduling framework, and commits atomic bindings under OCC.
type Scheduler struct {
	store        *store.Store
	ledger       *Ledger
	queue        *DRRQueue
	framework    *Framework
	metrics      *telemetry.ComputeMetrics
	logger       *slog.Logger
	syncInterval time.Duration
}

// New creates a new Scheduler backed by s.
func New(s *store.Store, opts ...Options) *Scheduler {
	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}
	logger := opt.Logger
	if logger == nil {
		logger = slog.Default()
	}
	syncInterval := opt.SyncInterval
	if syncInterval <= 0 {
		syncInterval = 30 * time.Second
	}

	ledger := NewLedger(s, LedgerOptions{
		SystemReserved: opt.SystemReserved,
		Metrics:        opt.Metrics,
		Logger:         logger,
	})
	queue := NewDRRQueue(opt.Metrics)

	fwOpt := FrameworkOptions{
		Strategy: opt.Strategy,
		Metrics:  opt.Metrics,
	}
	if opt.FrameworkOptions != nil {
		fwOpt = *opt.FrameworkOptions
		if fwOpt.Metrics == nil {
			fwOpt.Metrics = opt.Metrics
		}
		if fwOpt.Strategy == "" {
			fwOpt.Strategy = opt.Strategy
		}
	}
	fw := NewFramework(s, ledger, fwOpt)

	return &Scheduler{
		store:        s,
		ledger:       ledger,
		queue:        queue,
		framework:    fw,
		metrics:      opt.Metrics,
		logger:       logger,
		syncInterval: syncInterval,
	}
}

// Ledger returns the authoritative capacity Ledger.
func (s *Scheduler) Ledger() *Ledger { return s.ledger }

// Queue returns the per-tenant DRR fair queue.
func (s *Scheduler) Queue() *DRRQueue { return s.queue }

// Framework returns the scheduling pipeline Framework.
func (s *Scheduler) Framework() *Framework { return s.framework }

// Run starts the watch loops and scheduling worker, blocking until ctx is canceled
// and all goroutines exit cleanly.
func (s *Scheduler) Run(ctx context.Context) error {
	sinceRV, err := s.bootstrap(ctx)
	if err != nil {
		return fmt.Errorf("scheduler bootstrap: %w", err)
	}

	_ = s.ledger.SyncNodeAllocatedStatus(ctx)

	watchKinds := []model.ObjectKind{
		model.KindTenant,
		model.KindNode,
		model.KindSandbox,
		model.KindVolume,
		model.KindMigration,
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var wg sync.WaitGroup

	// Start watch loops for all relevant resource kinds.
	for _, kind := range watchKinds {
		ch, err := s.store.Watch(runCtx, store.WatchFilter{Kind: kind}, sinceRV)
		if err != nil {
			cancelRun()
			s.queue.Close()
			wg.Wait()
			return fmt.Errorf("scheduler watch %s: %w", kind, err)
		}
		wg.Add(1)
		go func(k model.ObjectKind, events <-chan model.WatchEvent) {
			defer wg.Done()
			s.runWatchLoop(runCtx, k, events, sinceRV)
		}(kind, ch)
	}

	// Periodic authoritative Allocated status & metrics sync.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(s.syncInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if err := s.ledger.SyncNodeAllocatedStatus(runCtx); err != nil && !errors.Is(err, context.Canceled) {
					s.logger.Warn("periodic node allocated sync failed", slog.String("error", err.Error()))
				}
			}
		}
	}()

	// Scheduling worker loop consuming from DRRQueue.
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.runWorker(runCtx)
	}()

	<-ctx.Done()
	cancelRun()
	s.queue.Close()
	wg.Wait()
	return nil
}

func (s *Scheduler) bootstrap(ctx context.Context) (int64, error) {
	tenants, rvT, err := store.ListTyped[model.Tenant](ctx, s.store, model.KindTenant, store.ListFilter{})
	if err != nil {
		return 0, err
	}
	for i := range tenants {
		s.queue.SetTenantWeight(tenants[i].ID, tenants[i].Spec.Weight)
	}

	sandboxes, rvS, err := store.ListTyped[model.Sandbox](ctx, s.store, model.KindSandbox, store.ListFilter{})
	if err != nil {
		return 0, err
	}
	for i := range sandboxes {
		s.maybeEnqueueSandbox(&sandboxes[i])
	}

	volumes, rvV, err := store.ListTyped[model.Volume](ctx, s.store, model.KindVolume, store.ListFilter{})
	if err != nil {
		return 0, err
	}
	for i := range volumes {
		s.maybeEnqueueVolume(&volumes[i])
	}

	migrations, rvM, err := store.ListTyped[model.Migration](ctx, s.store, model.KindMigration, store.ListFilter{})
	if err != nil {
		return 0, err
	}
	for i := range migrations {
		s.maybeEnqueueMigration(&migrations[i])
	}

	// Start watches from the minimum snapshot RV so no intermediate events are missed.
	minRV := rvT
	for _, rv := range []int64{rvS, rvV, rvM} {
		if rv < minRV {
			minRV = rv
		}
	}
	return minRV, nil
}

func (s *Scheduler) runWatchLoop(ctx context.Context, kind model.ObjectKind, ch <-chan model.WatchEvent, initialRV int64) {
	lastRV := initialRV
	backoff := 100 * time.Millisecond
	reconnect := func() (<-chan model.WatchEvent, bool) {
		for {
			if ctx.Err() != nil {
				return nil, false
			}
			// Re-sync pending workloads and read latest RV on watch drop/eviction.
			s.requeuePending(ctx)
			nextCh, err := s.store.Watch(ctx, store.WatchFilter{Kind: kind}, lastRV)
			if err == nil {
				backoff = 100 * time.Millisecond
				return nextCh, true
			}
			if errors.Is(err, store.ErrStoreClosed) || errors.Is(err, store.ErrWatchClosed) {
				return nil, false
			}
			select {
			case <-ctx.Done():
				return nil, false
			case <-time.After(backoff):
				if backoff < 2*time.Second {
					backoff *= 2
				}
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				nextCh, ok := reconnect()
				if !ok {
					return
				}
				ch = nextCh
				continue
			}
			if ev.Type == store.WatchEventClosed {
				nextCh, ok := reconnect()
				if !ok {
					return
				}
				ch = nextCh
				continue
			}
			if ev.ResourceVersion > lastRV {
				lastRV = ev.ResourceVersion
			}
			s.handleWatchEvent(ctx, ev)
		}
	}
}

func (s *Scheduler) handleWatchEvent(ctx context.Context, ev model.WatchEvent) {
	switch ev.Kind {
	case model.KindTenant:
		if ev.Type == model.WatchEventDeleted {
			s.queue.SetTenantWeight(ev.ObjectID, DefaultTenantWeight)
			return
		}
		var t model.Tenant
		if err := json.Unmarshal(ev.Object, &t); err == nil {
			s.queue.SetTenantWeight(t.ID, t.Spec.Weight)
		}

	case model.KindNode:
		_ = s.ledger.SyncNodeAllocatedStatus(ctx)
		if ev.Type != model.WatchEventDeleted {
			s.requeuePending(ctx)
		}

	case model.KindSandbox:
		if ev.Type == model.WatchEventDeleted {
			_ = s.ledger.SyncNodeAllocatedStatus(ctx)
			s.requeuePending(ctx)
			return
		}
		var sbx model.Sandbox
		if err := json.Unmarshal(ev.Object, &sbx); err != nil {
			return
		}
		if sbx.Binding == nil || sbx.Binding.NodeID == "" {
			s.maybeEnqueueSandbox(&sbx)
		} else {
			_ = s.ledger.SyncNodeAllocatedStatus(ctx)
			if sbx.Spec.DesiredState == model.DesiredStateStopped || sbx.Spec.DesiredState == model.DesiredStateSuspended {
				s.requeuePending(ctx)
			}
		}

	case model.KindVolume:
		if ev.Type == model.WatchEventDeleted {
			_ = s.ledger.SyncNodeAllocatedStatus(ctx)
			s.requeuePending(ctx)
			return
		}
		var vol model.Volume
		if err := json.Unmarshal(ev.Object, &vol); err != nil {
			return
		}
		if vol.Binding == nil || vol.Binding.NodeID == "" {
			s.maybeEnqueueVolume(&vol)
		} else {
			_ = s.ledger.SyncNodeAllocatedStatus(ctx)
		}

	case model.KindMigration:
		if ev.Type == model.WatchEventDeleted {
			_ = s.ledger.SyncNodeAllocatedStatus(ctx)
			s.requeuePending(ctx)
			return
		}
		var mig model.Migration
		if err := json.Unmarshal(ev.Object, &mig); err != nil {
			return
		}
		if mig.Status.TargetClaimID == "" && (mig.Status.Phase == "" || mig.Status.Phase == "Pending" || mig.Status.Phase == "Reserving") {
			s.maybeEnqueueMigration(&mig)
		} else {
			_ = s.ledger.SyncNodeAllocatedStatus(ctx)
			if mig.Status.Phase == "Completed" || mig.Status.Phase == "Succeeded" || mig.Status.Phase == "Failed" {
				s.requeuePending(ctx)
			}
		}
	}
}

func (s *Scheduler) requeuePending(ctx context.Context) {
	if sandboxes, _, err := store.ListTyped[model.Sandbox](ctx, s.store, model.KindSandbox, store.ListFilter{}); err == nil {
		for i := range sandboxes {
			s.maybeEnqueueSandbox(&sandboxes[i])
		}
	}
	if volumes, _, err := store.ListTyped[model.Volume](ctx, s.store, model.KindVolume, store.ListFilter{}); err == nil {
		for i := range volumes {
			s.maybeEnqueueVolume(&volumes[i])
		}
	}
	if migrations, _, err := store.ListTyped[model.Migration](ctx, s.store, model.KindMigration, store.ListFilter{}); err == nil {
		for i := range migrations {
			s.maybeEnqueueMigration(&migrations[i])
		}
	}
}

func (s *Scheduler) maybeEnqueueSandbox(sbx *model.Sandbox) {
	if sbx == nil || sbx.IsDeleting() || (sbx.Binding != nil && sbx.Binding.NodeID != "") {
		return
	}
	cost := sbx.Spec.Resources.Requests.MilliVCPU
	if cost <= 0 {
		cost = DefaultItemCost
	}
	s.queue.Push(SchedulableItem{
		Kind:       model.KindSandbox,
		ID:         sbx.ID,
		TenantID:   sbx.TenantID,
		Cost:       cost,
		EnqueuedAt: time.Now().UTC(),
	})
}

func (s *Scheduler) maybeEnqueueVolume(vol *model.Volume) {
	if vol == nil || vol.IsDeleting() || (vol.Binding != nil && vol.Binding.NodeID != "") {
		return
	}
	// Normalize volume scheduling cost to the same scale as sandbox milli-vCPU requests
	// so large disks don't starve small tenants in DRR virtual time.
	cost := vol.Spec.SizeMB / 1024 * DefaultItemCost
	if cost <= 0 {
		cost = DefaultItemCost
	}
	if cost > 4000 {
		cost = 4000
	}
	s.queue.Push(SchedulableItem{
		Kind:       model.KindVolume,
		ID:         vol.ID,
		TenantID:   vol.TenantID,
		Cost:       cost,
		EnqueuedAt: time.Now().UTC(),
	})
}

func (s *Scheduler) maybeEnqueueMigration(mig *model.Migration) {
	if mig == nil || mig.IsDeleting() || mig.Status.TargetClaimID != "" {
		return
	}
	if mig.Status.Phase != "" && mig.Status.Phase != "Pending" && mig.Status.Phase != "Reserving" {
		return
	}
	s.queue.Push(SchedulableItem{
		Kind:       model.KindMigration,
		ID:         mig.ID,
		TenantID:   mig.TenantID,
		Cost:       DefaultItemCost,
		EnqueuedAt: time.Now().UTC(),
	})
}

func (s *Scheduler) runWorker(ctx context.Context) {
	for {
		item, err := s.queue.Pop(ctx)
		if err != nil {
			return
		}
		if err := s.ScheduleOne(ctx, item); err != nil && !errors.Is(err, context.Canceled) {
			s.logger.Debug("schedule item failed",
				slog.String("kind", string(item.Kind)),
				slog.String("id", item.ID),
				slog.String("tenant_id", item.TenantID),
				slog.String("error", err.Error()),
			)
		}
	}
}

// ScheduleOne runs a single scheduling attempt for item (PreFilter -> Filter -> Score -> Atomic Bind)
// and updates the Scheduled condition to False/Unschedulable if no feasible node is found.
func (s *Scheduler) ScheduleOne(ctx context.Context, item SchedulableItem) error {
	switch item.Kind {
	case model.KindSandbox:
		return s.scheduleSandbox(ctx, item.ID)
	case model.KindVolume:
		return s.scheduleVolume(ctx, item.ID)
	case model.KindMigration:
		return s.scheduleMigration(ctx, item.ID)
	default:
		return fmt.Errorf("scheduler: unsupported kind %q", item.Kind)
	}
}

func (s *Scheduler) scheduleSandbox(ctx context.Context, sandboxID string) error {
	var sbx model.Sandbox
	if err := s.store.Get(ctx, model.KindSandbox, sandboxID, &sbx); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if sbx.IsDeleting() || (sbx.Binding != nil && sbx.Binding.NodeID != "") {
		return nil
	}

	volIDs := make([]string, 0, len(sbx.Spec.Volumes))
	for _, v := range sbx.Spec.Volumes {
		if v.VolumeID != "" {
			volIDs = append(volIDs, v.VolumeID)
		}
	}

	req := &ScheduleRequest{
		Kind:              model.KindSandbox,
		ID:                sbx.ID,
		TenantID:          sbx.TenantID,
		Sandbox:           &sbx,
		RequiredResources: SandboxRequiredForBind(&sbx),
		Placement:         sbx.Spec.Placement,
		Runtime:           sbx.Spec.Runtime,
		ImageRef:          sbx.Spec.ImageRef,
		VolumeIDs:         volIDs,
	}

	res, err := s.framework.Schedule(ctx, req)
	if err != nil {
		if errors.Is(err, ErrNoNodesAvailable) {
			s.framework.recordBindMetric(model.KindSandbox, err)
			return s.markSandboxUnschedulable(ctx, &sbx, err.Error())
		}
		return err
	}

	if err := s.framework.BindSandbox(ctx, sbx.ID, res.NodeID); err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, ErrInsufficientCapacity) || errors.Is(err, ErrNodeNotReady) {
			s.requeueAfter(ctx, 75*time.Millisecond, func() { s.maybeEnqueueSandbox(&sbx) })
		}
		return err
	}
	return s.ledger.SyncNodeAllocatedStatus(ctx)
}

func (s *Scheduler) scheduleVolume(ctx context.Context, volumeID string) error {
	var vol model.Volume
	if err := s.store.Get(ctx, model.KindVolume, volumeID, &vol); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if vol.IsDeleting() || (vol.Binding != nil && vol.Binding.NodeID != "") {
		return nil
	}

	nodeAffinity := vol.Spec.NodeAffinity
	if nodeAffinity == "" && vol.Spec.SourceSnapshotID != "" {
		var snap model.VolumeSnapshot
		if err := s.store.Get(ctx, model.KindVolumeSnapshot, vol.Spec.SourceSnapshotID, &snap); err == nil && snap.Spec.VolumeID != "" {
			var srcVol model.Volume
			if err := s.store.Get(ctx, model.KindVolume, snap.Spec.VolumeID, &srcVol); err == nil && srcVol.Binding != nil && srcVol.Binding.NodeID != "" {
				nodeAffinity = srcVol.Binding.NodeID
			}
		}
	}

	req := &ScheduleRequest{
		Kind:              model.KindVolume,
		ID:                vol.ID,
		TenantID:          vol.TenantID,
		Volume:            &vol,
		RequiredResources: model.ResourceVector{DiskMB: vol.Spec.SizeMB},
		Placement: model.PlacementSpec{
			NodeID: nodeAffinity,
		},
		ImageRef: vol.Spec.SourceArtifactID,
	}

	res, err := s.framework.Schedule(ctx, req)
	if err != nil {
		if errors.Is(err, ErrNoNodesAvailable) {
			s.framework.recordBindMetric(model.KindVolume, err)
			return s.markVolumeUnschedulable(ctx, &vol, err.Error())
		}
		return err
	}

	if err := s.framework.BindVolume(ctx, vol.ID, res.NodeID); err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, ErrInsufficientCapacity) || errors.Is(err, ErrNodeNotReady) {
			s.requeueAfter(ctx, 75*time.Millisecond, func() { s.maybeEnqueueVolume(&vol) })
		}
		return err
	}
	return s.ledger.SyncNodeAllocatedStatus(ctx)
}

func (s *Scheduler) scheduleMigration(ctx context.Context, migrationID string) error {
	var mig model.Migration
	if err := s.store.Get(ctx, model.KindMigration, migrationID, &mig); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if mig.IsDeleting() || mig.Status.TargetClaimID != "" {
		return nil
	}
	if mig.Status.Phase != "" && mig.Status.Phase != "Pending" && mig.Status.Phase != "Reserving" {
		return nil
	}

	var sbx model.Sandbox
	if err := s.store.Get(ctx, model.KindSandbox, mig.Spec.SandboxID, &sbx); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if sbx.IsDeleting() || sbx.Binding == nil || sbx.Binding.NodeID == "" {
		return nil
	}

	placement := sbx.Spec.Placement
	if mig.Spec.TargetNodeID != "" {
		placement.NodeID = mig.Spec.TargetNodeID
	} else {
		// Clear pinned source NodeID so migration can choose a different node.
		placement.NodeID = ""
	}
	if mig.Spec.TargetPoolID != "" {
		placement.PoolID = mig.Spec.TargetPoolID
	}

	req := &ScheduleRequest{
		Kind:              model.KindMigration,
		ID:                mig.ID,
		TenantID:          mig.TenantID,
		Sandbox:           &sbx,
		Migration:         &mig,
		RequiredResources: SandboxRequiredForBind(&sbx),
		Placement:         placement,
		Runtime:           sbx.Spec.Runtime,
		ImageRef:          sbx.Spec.ImageRef,
		ExcludeNodeID:     sbx.Binding.NodeID,
	}

	res, err := s.framework.Schedule(ctx, req)
	if err != nil {
		if errors.Is(err, ErrNoNodesAvailable) {
			s.framework.recordBindMetric(model.KindMigration, err)
			return s.markMigrationUnschedulable(ctx, &mig, err.Error())
		}
		return err
	}

	if err := s.framework.ReserveMigrationTarget(ctx, mig.ID, res.NodeID); err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, ErrInsufficientCapacity) || errors.Is(err, ErrNodeNotReady) {
			s.requeueAfter(ctx, 75*time.Millisecond, func() { s.maybeEnqueueMigration(&mig) })
		}
		return err
	}
	return s.ledger.SyncNodeAllocatedStatus(ctx)
}

func (s *Scheduler) requeueAfter(ctx context.Context, delay time.Duration, fn func()) {
	go func() {
		select {
		case <-ctx.Done():
		case <-time.After(delay):
			fn()
		}
	}()
}

func (s *Scheduler) markSandboxUnschedulable(ctx context.Context, sbx *model.Sandbox, msg string) error {
	status := sbx.Status
	changed := model.SetCondition(&status.Conditions, model.Condition{
		Type:               "Scheduled",
		Status:             model.ConditionFalse,
		Reason:             "Unschedulable",
		Message:            msg,
		ObservedGeneration: sbx.Generation,
		LastTransitionTime: time.Now().UTC(),
	})
	if !changed {
		return nil
	}
	_, err := s.store.UpdateStatus(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, status, status.Phase)
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

func (s *Scheduler) markVolumeUnschedulable(ctx context.Context, vol *model.Volume, msg string) error {
	status := vol.Status
	changed := model.SetCondition(&status.Conditions, model.Condition{
		Type:               "Scheduled",
		Status:             model.ConditionFalse,
		Reason:             "Unschedulable",
		Message:            msg,
		ObservedGeneration: vol.Generation,
		LastTransitionTime: time.Now().UTC(),
	})
	if !changed {
		return nil
	}
	_, err := s.store.UpdateStatus(ctx, model.KindVolume, vol.ID, vol.ResourceVersion, status, status.Phase)
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

func (s *Scheduler) markMigrationUnschedulable(ctx context.Context, mig *model.Migration, msg string) error {
	status := mig.Status
	changed := model.SetCondition(&status.Conditions, model.Condition{
		Type:               "Scheduled",
		Status:             model.ConditionFalse,
		Reason:             "Unschedulable",
		Message:            msg,
		ObservedGeneration: mig.Generation,
		LastTransitionTime: time.Now().UTC(),
	})
	if !changed {
		return nil
	}
	_, err := s.store.UpdateStatus(ctx, model.KindMigration, mig.ID, mig.ResourceVersion, status, status.Phase)
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}
