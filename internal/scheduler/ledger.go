package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

var (
	// ErrInsufficientCapacity is returned when a node does not have enough available resources.
	ErrInsufficientCapacity = errors.New("scheduler: insufficient node capacity")

	// ErrNodeNotReady is returned when a target node is not in Ready phase.
	ErrNodeNotReady = errors.New("scheduler: node is not ready")

	// ErrSandboxNotBound is returned when ReserveStart is called for an unbound sandbox.
	ErrSandboxNotBound = errors.New("scheduler: sandbox is not bound to a node")

	// ErrResourceDeleting is returned when attempting to schedule or reserve a deleting resource.
	ErrResourceDeleting = errors.New("scheduler: resource is being deleted")
)

// Ledger computes authoritative per-node Allocated, Allocatable, and Available capacity
// strictly from committed objects in Store. Heartbeat ActualUsage telemetry never
// overwrites Allocated.
type Ledger struct {
	store          *store.Store
	systemReserved model.ResourceVector
	metrics        *telemetry.ComputeMetrics
	logger         *slog.Logger
}

// LedgerOptions configures the authoritative capacity Ledger.
type LedgerOptions struct {
	// SystemReserved is subtracted from Node.Status.Capacity when Node.Status.Allocatable is unset.
	SystemReserved model.ResourceVector
	Metrics        *telemetry.ComputeMetrics
	Logger         *slog.Logger
}

// NewLedger creates a new authoritative capacity Ledger backed by s.
func NewLedger(s *store.Store, opts ...LedgerOptions) *Ledger {
	var opt LedgerOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	logger := opt.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Ledger{
		store:          s,
		systemReserved: opt.SystemReserved,
		metrics:        opt.Metrics,
		logger:         logger,
	}
}

// NodeCapacity summarizes the authoritative capacity accounting for a single node.
type NodeCapacity struct {
	Allocatable model.ResourceVector
	Allocated   model.ResourceVector
	Available   model.ResourceVector
}

// IsActiveSandboxPhase reports whether a sandbox status phase holds active compute resources.
func IsActiveSandboxPhase(phase string) bool {
	switch phase {
	case "Starting", "Running", "Suspending":
		return true
	default:
		return false
	}
}

// IsActiveMigrationPhase reports whether a migration phase holds a dual capacity claim on TargetNodeID.
func IsActiveMigrationPhase(phase string) bool {
	switch phase {
	case "Reserving", "Syncing", "Switching":
		return true
	default:
		return false
	}
}

// SandboxComputeResources returns the compute subset (excluding DiskMB) requested by sbx.
func SandboxComputeResources(sbx *model.Sandbox) model.ResourceVector {
	if sbx == nil {
		return model.ResourceVector{}
	}
	req := sbx.Spec.Resources.Requests.ClampNonNegative()
	return model.ResourceVector{
		MilliVCPU: req.MilliVCPU,
		MemoryMB:  req.MemoryMB,
		IOPS:      req.IOPS,
		NetMbps:   req.NetMbps,
		GPUs:      req.GPUs,
	}
}

func isHibernatedSandbox(sbx *model.Sandbox) bool {
	if sbx == nil {
		return false
	}
	if sbx.Status.Phase == "Hibernated" {
		return true
	}
	if sbx.Annotations != nil && sbx.Annotations["compute.io/suspend-mode"] == "hibernate" {
		return true
	}
	return false
}

// SandboxAllocatedResources returns the authoritative ResourceVector currently allocated
// by a bound sandbox (including deleting sandboxes whose finalizers have not yet completed):
//   - DiskMB is always counted until hard deletion.
//   - MilliVCPU, MemoryMB, IOPS, NetMbps, GPUs are counted when DesiredState is Running (or
//     empty while not stopped/exited/failed/deleting) OR Status.Phase is active.
//   - Paused (non-hibernated Suspended) VMs continue to occupy MemoryMB and GPUs in host RAM.
func SandboxAllocatedResources(sbx *model.Sandbox) model.ResourceVector {
	if sbx == nil {
		return model.ResourceVector{}
	}
	req := sbx.Spec.Resources.Requests.ClampNonNegative()
	allocated := model.ResourceVector{
		DiskMB: req.DiskMB,
	}
	activePhase := IsActiveSandboxPhase(sbx.Status.Phase)
	wantRunning := !sbx.IsDeleting() && (sbx.Spec.DesiredState == model.DesiredStateRunning ||
		(sbx.Spec.DesiredState == "" && sbx.Status.Phase != "Stopped" && sbx.Status.Phase != "Exited" && sbx.Status.Phase != "Failed"))
	if wantRunning || activePhase {
		allocated.MilliVCPU = req.MilliVCPU
		allocated.MemoryMB = req.MemoryMB
		allocated.IOPS = req.IOPS
		allocated.NetMbps = req.NetMbps
		allocated.GPUs = req.GPUs
		return allocated
	}
	// Paused (non-hibernated) sandboxes keep RAM and GPUs pinned on the host.
	if !sbx.IsDeleting() && (sbx.Spec.DesiredState == model.DesiredStateSuspended || sbx.Status.Phase == "Suspended" || sbx.Status.Phase == "Paused") && !isHibernatedSandbox(sbx) {
		allocated.MemoryMB = req.MemoryMB
		allocated.GPUs = req.GPUs
	}
	return allocated
}

// SandboxRequiredForBind returns the resources required to initially bind an unbound sandbox.
func SandboxRequiredForBind(sbx *model.Sandbox) model.ResourceVector {
	if sbx == nil {
		return model.ResourceVector{}
	}
	req := sbx.Spec.Resources.Requests.ClampNonNegative()
	res := model.ResourceVector{DiskMB: req.DiskMB}
	if sbx.Spec.DesiredState == model.DesiredStateRunning || sbx.Spec.DesiredState == "" || IsActiveSandboxPhase(sbx.Status.Phase) {
		res.MilliVCPU = req.MilliVCPU
		res.MemoryMB = req.MemoryMB
		res.IOPS = req.IOPS
		res.NetMbps = req.NetMbps
		res.GPUs = req.GPUs
	}
	return res
}

// Allocatable returns the node's allocatable capacity.
// It uses Node.Status.Allocatable when populated, falling back to
// Node.Status.Capacity - SystemReserved (clamped non-negative) when unset.
func (l *Ledger) Allocatable(node *model.Node) model.ResourceVector {
	if node == nil {
		return model.ResourceVector{}
	}
	if !node.Status.Allocatable.IsZero() {
		return node.Status.Allocatable
	}
	return node.Status.Capacity.Sub(l.systemReserved).ClampNonNegative()
}

// ComputeAllAllocated computes the authoritative Allocated ResourceVector for every node
// strictly from committed Sandboxes, Volumes, and active Migrations in Store.
// Deleting sandboxes and volumes with pending finalizers still occupy host capacity until
// hard-deleted.
func (l *Ledger) ComputeAllAllocated(ctx context.Context) (map[string]model.ResourceVector, error) {
	sandboxes, _, err := store.ListTyped[model.Sandbox](ctx, l.store, model.KindSandbox, store.ListFilter{IncludeDeleting: true})
	if err != nil {
		return nil, fmt.Errorf("ledger list sandboxes: %w", err)
	}
	volumes, _, err := store.ListTyped[model.Volume](ctx, l.store, model.KindVolume, store.ListFilter{IncludeDeleting: true})
	if err != nil {
		return nil, fmt.Errorf("ledger list volumes: %w", err)
	}
	migrations, _, err := store.ListTyped[model.Migration](ctx, l.store, model.KindMigration, store.ListFilter{})
	if err != nil {
		return nil, fmt.Errorf("ledger list migrations: %w", err)
	}

	return computeAllocatedFromObjects(sandboxes, volumes, migrations), nil
}

func computeAllocatedFromObjects(
	sandboxes []model.Sandbox,
	volumes []model.Volume,
	migrations []model.Migration,
) map[string]model.ResourceVector {
	allocated := make(map[string]model.ResourceVector)
	sbxByID := make(map[string]*model.Sandbox, len(sandboxes))

	for i := range sandboxes {
		sbx := &sandboxes[i]
		if !sbx.IsDeleting() {
			sbxByID[sbx.ID] = sbx
		}
		if sbx.Binding == nil || sbx.Binding.NodeID == "" {
			continue
		}
		nodeID := sbx.Binding.NodeID
		allocated[nodeID] = allocated[nodeID].Add(SandboxAllocatedResources(sbx))
	}

	for i := range volumes {
		vol := &volumes[i]
		if vol.Binding == nil || vol.Binding.NodeID == "" {
			continue
		}
		sizeMB := vol.Spec.SizeMB
		if sizeMB < 0 {
			sizeMB = 0
		}
		nodeID := vol.Binding.NodeID
		allocated[nodeID] = allocated[nodeID].Add(model.ResourceVector{DiskMB: sizeMB})
	}

	for i := range migrations {
		mig := &migrations[i]
		if mig.IsDeleting() || mig.Status.TargetNodeID == "" || mig.Status.TargetClaimID == "" || !IsActiveMigrationPhase(mig.Status.Phase) {
			continue
		}
		sbx, ok := sbxByID[mig.Spec.SandboxID]
		if !ok {
			continue
		}
		// Avoid double-counting once the sandbox binding has already switched to TargetNodeID.
		if sbx.Binding != nil && sbx.Binding.NodeID == mig.Status.TargetNodeID {
			continue
		}
		targetID := mig.Status.TargetNodeID
		allocated[targetID] = allocated[targetID].Add(SandboxRequiredForBind(sbx))
	}

	return allocated
}

// AllocatedForNode returns the authoritative Allocated ResourceVector for nodeID.
func (l *Ledger) AllocatedForNode(ctx context.Context, nodeID string) (model.ResourceVector, error) {
	all, err := l.ComputeAllAllocated(ctx)
	if err != nil {
		return model.ResourceVector{}, err
	}
	return all[nodeID], nil
}

// Available computes Allocatable - Allocated (clamped non-negative) for nodeID.
func (l *Ledger) Available(ctx context.Context, nodeID string) (model.ResourceVector, error) {
	var node model.Node
	if err := l.store.Get(ctx, model.KindNode, nodeID, &node); err != nil {
		return model.ResourceVector{}, fmt.Errorf("ledger get node %s: %w", nodeID, err)
	}
	allocated, err := l.AllocatedForNode(ctx, nodeID)
	if err != nil {
		return model.ResourceVector{}, err
	}
	return l.Allocatable(&node).Sub(allocated).ClampNonNegative(), nil
}

// NodeCapacity returns Allocatable, Allocated, and Available for nodeID.
func (l *Ledger) NodeCapacity(ctx context.Context, nodeID string) (NodeCapacity, error) {
	var node model.Node
	if err := l.store.Get(ctx, model.KindNode, nodeID, &node); err != nil {
		return NodeCapacity{}, fmt.Errorf("ledger get node %s: %w", nodeID, err)
	}
	allocated, err := l.AllocatedForNode(ctx, nodeID)
	if err != nil {
		return NodeCapacity{}, err
	}
	allocatable := l.Allocatable(&node)
	return NodeCapacity{
		Allocatable: allocatable,
		Allocated:   allocated,
		Available:   allocatable.Sub(allocated).ClampNonNegative(),
	}, nil
}

// ReserveStart atomically transitions a bound Stopped/Suspended sandbox to DesiredState=Running
// inside store.WithTx. It verifies the bound node is Ready, verifies Available(nodeID) fits the
// sandbox's compute Requests, and commits DesiredState=Running with OCC so concurrent start
// requests can never overcommit the node.
func (l *Ledger) ReserveStart(ctx context.Context, sandboxID string) error {
	return l.store.WithTx(ctx, func(tx *store.Tx) error {
		var sbx model.Sandbox
		if err := l.store.Get(ctx, model.KindSandbox, sandboxID, &sbx); err != nil {
			return fmt.Errorf("reserve start get sandbox %s: %w", sandboxID, err)
		}
		if sbx.IsDeleting() {
			return fmt.Errorf("%w: sandbox %s", ErrResourceDeleting, sandboxID)
		}
		if sbx.Binding == nil || sbx.Binding.NodeID == "" {
			return fmt.Errorf("%w: sandbox %s", ErrSandboxNotBound, sandboxID)
		}
		if sbx.Spec.DesiredState == model.DesiredStateRunning {
			return nil
		}

		nodeID := sbx.Binding.NodeID
		var node model.Node
		if err := l.store.Get(ctx, model.KindNode, nodeID, &node); err != nil {
			return fmt.Errorf("reserve start get node %s: %w", nodeID, err)
		}
		if node.IsDeleting() || node.Status.Phase != "Ready" {
			return fmt.Errorf("%w: node %s phase=%q", ErrNodeNotReady, nodeID, node.Status.Phase)
		}

		// Only check additional compute capacity if the sandbox is not already in an active phase
		// (when active, its compute resources are already counted in Allocated).
		if !IsActiveSandboxPhase(sbx.Status.Phase) {
			allocated, err := l.AllocatedForNode(ctx, nodeID)
			if err != nil {
				return fmt.Errorf("reserve start compute allocated: %w", err)
			}
			avail := l.Allocatable(&node).Sub(allocated).ClampNonNegative()
			// Subtract any resources already counted by a paused (non-hibernated) sandbox.
			alreadyHeld := SandboxAllocatedResources(&sbx)
			alreadyHeld.DiskMB = 0
			need := SandboxComputeResources(&sbx).Sub(alreadyHeld).ClampNonNegative()
			if !need.FitsIn(avail) {
				return fmt.Errorf(
					"%w: node %s needs cpu=%dm mem=%dMB iops=%d net=%dMbps gpus=%d, available cpu=%dm mem=%dMB iops=%d net=%dMbps gpus=%d",
					ErrInsufficientCapacity, nodeID,
					need.MilliVCPU, need.MemoryMB, need.IOPS, need.NetMbps, need.GPUs,
					avail.MilliVCPU, avail.MemoryMB, avail.IOPS, avail.NetMbps, avail.GPUs,
				)
			}
		}

		_, err := tx.UpdateSpec(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(currentSpec json.RawMessage) (any, error) {
			var spec model.SandboxSpec
			if err := json.Unmarshal(currentSpec, &spec); err != nil {
				return nil, err
			}
			spec.DesiredState = model.DesiredStateRunning
			return spec, nil
		})
		if err != nil {
			return fmt.Errorf("reserve start update spec %s: %w", sandboxID, err)
		}
		return nil
	})
}

// SyncNodeAllocatedStatus computes authoritative Allocated capacity for every node,
// publishes it onto Node.Status.Allocated (without touching ActualUsage or other status fields),
// and updates Prometheus metrics compute_node_allocatable and compute_node_allocated.
func (l *Ledger) SyncNodeAllocatedStatus(ctx context.Context) error {
	nodes, _, err := store.ListTyped[model.Node](ctx, l.store, model.KindNode, store.ListFilter{})
	if err != nil {
		return fmt.Errorf("sync node allocated list nodes: %w", err)
	}
	allocatedMap, err := l.ComputeAllAllocated(ctx)
	if err != nil {
		return fmt.Errorf("sync node allocated compute: %w", err)
	}

	for i := range nodes {
		node := nodes[i]
		allocatable := l.Allocatable(&node)
		allocated := allocatedMap[node.ID]

		l.recordNodeMetrics(node.ID, allocatable, allocated)

		if node.Status.Allocated == allocated {
			continue
		}

		// Update only Status.Allocated under OCC; retry once if a concurrent heartbeat updated ActualUsage.
		for attempt := 0; attempt < 2; attempt++ {
			status := node.Status
			status.Allocated = allocated
			_, err := l.store.UpdateStatus(ctx, model.KindNode, node.ID, node.ResourceVersion, status, status.Phase)
			if err == nil {
				break
			}
			if !errors.Is(err, store.ErrConflict) {
				if errors.Is(err, store.ErrNotFound) {
					break
				}
				return fmt.Errorf("sync node %s allocated status: %w", node.ID, err)
			}
			if getErr := l.store.Get(ctx, model.KindNode, node.ID, &node); getErr != nil {
				if errors.Is(getErr, store.ErrNotFound) {
					break
				}
				return fmt.Errorf("sync node %s reload on conflict: %w", node.ID, getErr)
			}
		}
	}
	return nil
}

func (l *Ledger) recordNodeMetrics(nodeID string, allocatable, allocated model.ResourceVector) {
	if l.metrics == nil {
		return
	}
	setResourceMetrics := func(gv *telemetry.GaugeVec, rv model.ResourceVector) {
		if gv == nil {
			return
		}
		gv.Set(float64(rv.MilliVCPU), nodeID, "milli_vcpu")
		gv.Set(float64(rv.MemoryMB), nodeID, "memory_mb")
		gv.Set(float64(rv.DiskMB), nodeID, "disk_mb")
		gv.Set(float64(rv.IOPS), nodeID, "iops")
		gv.Set(float64(rv.NetMbps), nodeID, "net_mbps")
		gv.Set(float64(rv.GPUs), nodeID, "gpus")
	}
	setResourceMetrics(l.metrics.NodeAllocatable, allocatable)
	setResourceMetrics(l.metrics.NodeAllocated, allocated)
}
