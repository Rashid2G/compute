package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

// ErrNoNodesAvailable is returned when no candidate node passes all Filter plugins.
var ErrNoNodesAvailable = errors.New("scheduler: no feasible nodes available")

// ScoringStrategy selects the built-in resource scoring policy.
type ScoringStrategy string

const (
	StrategyLeastAllocated ScoringStrategy = "LeastAllocated"
	StrategyBinPack        ScoringStrategy = "BinPack"

	cycleKeyBoundVolumeNodes = "bound_volume_nodes"
	cycleKeyArtifactArch     = "artifact_arch"
)

// CycleState holds per-scheduling-cycle shared data passed across PreFilter, Filter, and Score plugins.
type CycleState struct {
	mu   sync.RWMutex
	data map[string]any
}

// NewCycleState initializes an empty CycleState.
func NewCycleState() *CycleState {
	return &CycleState{data: make(map[string]any)}
}

// Write stores a key-value entry in the cycle state.
func (s *CycleState) Write(key string, val any) {
	s.mu.Lock()
	s.data[key] = val
	s.mu.Unlock()
}

// Read retrieves a value from the cycle state.
func (s *CycleState) Read(key string) (any, bool) {
	s.mu.RLock()
	val, ok := s.data[key]
	s.mu.RUnlock()
	return val, ok
}

// NodeInfo is the scheduling-cycle snapshot of a candidate node, its authoritative capacity,
// and its locality metadata (cached artifacts and hosted volumes).
type NodeInfo struct {
	Node            *model.Node
	Allocatable     model.ResourceVector
	Allocated       model.ResourceVector
	Available       model.ResourceVector
	CachedArtifacts map[string]bool
	HostedVolumes   map[string]bool
}

// ScheduleRequest normalizes a Sandbox, Volume, or Migration for the scheduling pipeline.
type ScheduleRequest struct {
	Kind              model.ObjectKind
	ID                string
	TenantID          string
	Sandbox           *model.Sandbox
	Volume            *model.Volume
	Migration         *model.Migration
	RequiredResources model.ResourceVector
	Placement         model.PlacementSpec
	Runtime           model.RuntimeKind
	ImageRef          string
	VolumeIDs         []string
	ExcludeNodeID     string
}

// FilterResult is returned by a FilterPlugin to accept or reject a candidate node.
type FilterResult struct {
	Accepted bool
	Reason   string
	Message  string
}

// Accept returns an accepting FilterResult.
func Accept() *FilterResult {
	return &FilterResult{Accepted: true}
}

// Reject returns a rejecting FilterResult with a structured reason and message.
func Reject(reason, message string) *FilterResult {
	return &FilterResult{
		Accepted: false,
		Reason:   reason,
		Message:  message,
	}
}

// Plugin is the base interface implemented by all scheduling plugins.
type Plugin interface {
	Name() string
}

// PreFilterPlugin validates or precomputes request-scoped state before per-node filtering.
type PreFilterPlugin interface {
	Plugin
	PreFilter(ctx context.Context, state *CycleState, req *ScheduleRequest) error
}

// FilterPlugin evaluates whether a candidate node can host the requested resource.
type FilterPlugin interface {
	Plugin
	Filter(ctx context.Context, state *CycleState, req *ScheduleRequest, node *NodeInfo) *FilterResult
}

// ScorePlugin scores a feasible candidate node in [0, 100].
type ScorePlugin interface {
	Plugin
	Score(ctx context.Context, state *CycleState, req *ScheduleRequest, node *NodeInfo) (int64, error)
	Weight() int64
}

// ScheduleResult describes the outcome of a scheduling pipeline run.
type ScheduleResult struct {
	NodeID          string
	Score           int64
	FeasibleNodes   int
	FilteredReasons map[string]string
}

// FrameworkOptions configures the pluggable scheduling pipeline.
type FrameworkOptions struct {
	Strategy         ScoringStrategy
	PreFilterPlugins []PreFilterPlugin
	FilterPlugins    []FilterPlugin
	ScorePlugins     []ScorePlugin
	Metrics          *telemetry.ComputeMetrics
}

// Framework runs the PreFilter -> Filter -> Score -> Atomic Bind pipeline.
type Framework struct {
	store      *store.Store
	ledger     *Ledger
	metrics    *telemetry.ComputeMetrics
	preFilters []PreFilterPlugin
	filters    []FilterPlugin
	scorers    []ScorePlugin
}

// NewFramework creates a Framework with default built-in plugins unless custom lists are provided.
func NewFramework(s *store.Store, ledger *Ledger, opts ...FrameworkOptions) *Framework {
	var opt FrameworkOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	strategy := opt.Strategy
	if strategy == "" {
		strategy = StrategyLeastAllocated
	}

	filters := opt.FilterPlugins
	if len(filters) == 0 {
		filters = DefaultFilterPlugins()
	}

	scorers := opt.ScorePlugins
	if len(scorers) == 0 {
		scorers = DefaultScorePlugins(strategy)
	}

	return &Framework{
		store:      s,
		ledger:     ledger,
		metrics:    opt.Metrics,
		preFilters: append([]PreFilterPlugin(nil), opt.PreFilterPlugins...),
		filters:    append([]FilterPlugin(nil), filters...),
		scorers:    append([]ScorePlugin(nil), scorers...),
	}
}

// DefaultFilterPlugins returns the standard built-in FilterPlugin chain.
func DefaultFilterPlugins() []FilterPlugin {
	return []FilterPlugin{
		&NodeReadyFilter{},
		&TaintTolerationFilter{},
		&RuntimeCapabilityFilter{},
		&NodeSelectorAndPoolFilter{},
		&VolumeLocalityFilter{},
		&ArchFilter{},
		&ResourcesFitFilter{},
	}
}

// DefaultScorePlugins returns the standard built-in ScorePlugin chain for the given strategy.
func DefaultScorePlugins(strategy ScoringStrategy) []ScorePlugin {
	var resScorer ScorePlugin
	if strategy == StrategyBinPack {
		resScorer = &BinPackScorer{weight: 1}
	} else {
		resScorer = &LeastAllocatedScorer{weight: 1}
	}
	return []ScorePlugin{
		resScorer,
		&LocalityAffinityScorer{weight: 1},
	}
}

// Schedule runs PreFilter -> Filter -> Score over all committed nodes in Store.
func (f *Framework) Schedule(ctx context.Context, req *ScheduleRequest) (*ScheduleResult, error) {
	if req == nil {
		return nil, errors.New("scheduler: nil schedule request")
	}

	state := NewCycleState()
	for _, pf := range f.preFilters {
		if err := pf.PreFilter(ctx, state, req); err != nil {
			return nil, fmt.Errorf("prefilter %s: %w", pf.Name(), err)
		}
	}

	nodeInfos, boundVolNodes, artArch, err := f.snapshotNodes(ctx)
	if err != nil {
		return nil, err
	}
	state.Write(cycleKeyBoundVolumeNodes, boundVolNodes)
	state.Write(cycleKeyArtifactArch, artArch)
	if len(nodeInfos) == 0 {
		return nil, fmt.Errorf("%w: no nodes registered", ErrNoNodesAvailable)
	}

	feasible := make([]*NodeInfo, 0, len(nodeInfos))
	filteredReasons := make(map[string]string)

	for _, ni := range nodeInfos {
		rejected := false
		for _, flt := range f.filters {
			res := flt.Filter(ctx, state, req, ni)
			if res != nil && !res.Accepted {
				reason := res.Reason
				if res.Message != "" {
					reason = fmt.Sprintf("%s: %s", res.Reason, res.Message)
				}
				filteredReasons[ni.Node.ID] = reason
				rejected = true
				break
			}
		}
		if !rejected {
			feasible = append(feasible, ni)
		}
	}

	if len(feasible) == 0 {
		return &ScheduleResult{
			FeasibleNodes:   0,
			FilteredReasons: filteredReasons,
		}, fmt.Errorf("%w: %s", ErrNoNodesAvailable, formatFilteredReasons(filteredReasons))
	}

	type scoredNode struct {
		nodeID string
		score  int64
	}
	scored := make([]scoredNode, 0, len(feasible))
	for _, ni := range feasible {
		var total int64
		for _, sc := range f.scorers {
			val, err := sc.Score(ctx, state, req, ni)
			if err != nil {
				return nil, fmt.Errorf("score %s on node %s: %w", sc.Name(), ni.Node.ID, err)
			}
			w := sc.Weight()
			if w <= 0 {
				w = 1
			}
			total += val * w
		}
		scored = append(scored, scoredNode{nodeID: ni.Node.ID, score: total})
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].nodeID < scored[j].nodeID
	})

	return &ScheduleResult{
		NodeID:          scored[0].nodeID,
		Score:           scored[0].score,
		FeasibleNodes:   len(feasible),
		FilteredReasons: filteredReasons,
	}, nil
}

func (f *Framework) snapshotNodes(ctx context.Context) ([]*NodeInfo, map[string]string, map[string]string, error) {
	nodes, _, err := store.ListTyped[model.Node](ctx, f.store, model.KindNode, store.ListFilter{})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list nodes: %w", err)
	}
	allocatedMap, err := f.ledger.ComputeAllAllocated(ctx)
	if err != nil {
		return nil, nil, nil, err
	}

	// Load artifacts and volumes for LocalityAffinityScorer, VolumeLocalityFilter, and ArchFilter.
	artifacts, _, err := store.ListTyped[model.Artifact](ctx, f.store, model.KindArtifact, store.ListFilter{})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list artifacts: %w", err)
	}
	volumes, _, err := store.ListTyped[model.Volume](ctx, f.store, model.KindVolume, store.ListFilter{IncludeDeleting: true})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list volumes: %w", err)
	}

	artifactsByNode := make(map[string]map[string]bool)
	artifactArch := make(map[string]string)
	for i := range artifacts {
		art := &artifacts[i]
		if art.Spec.Arch != "" {
			if art.ID != "" {
				artifactArch[art.ID] = art.Spec.Arch
			}
			if art.Name != "" {
				artifactArch[art.Name] = art.Spec.Arch
			}
			if art.Spec.Digest != "" {
				artifactArch[art.Spec.Digest] = art.Spec.Arch
			}
		}
		for _, nodeID := range art.Status.CachedNodes {
			if artifactsByNode[nodeID] == nil {
				artifactsByNode[nodeID] = make(map[string]bool)
			}
			if art.ID != "" {
				artifactsByNode[nodeID][art.ID] = true
			}
			if art.Name != "" {
				artifactsByNode[nodeID][art.Name] = true
			}
			if art.Spec.Digest != "" {
				artifactsByNode[nodeID][art.Spec.Digest] = true
			}
		}
	}

	volumesByNode := make(map[string]map[string]bool)
	boundVolumeNodes := make(map[string]string)
	for i := range volumes {
		vol := &volumes[i]
		if vol.Binding == nil || vol.Binding.NodeID == "" {
			continue
		}
		nodeID := vol.Binding.NodeID
		boundVolumeNodes[vol.ID] = nodeID
		if volumesByNode[nodeID] == nil {
			volumesByNode[nodeID] = make(map[string]bool)
		}
		volumesByNode[nodeID][vol.ID] = true
	}

	infos := make([]*NodeInfo, 0, len(nodes))
	for i := range nodes {
		n := nodes[i]
		allocatable := f.ledger.Allocatable(&n)
		allocated := allocatedMap[n.ID]
		infos = append(infos, &NodeInfo{
			Node:            &n,
			Allocatable:     allocatable,
			Allocated:       allocated,
			Available:       allocatable.Sub(allocated).ClampNonNegative(),
			CachedArtifacts: artifactsByNode[n.ID],
			HostedVolumes:   volumesByNode[n.ID],
		})
	}
	return infos, boundVolumeNodes, artifactArch, nil
}

func validateNodeForBind(node *model.Node, placement model.PlacementSpec, rt model.RuntimeKind) error {
	if node == nil || node.IsDeleting() || node.Status.Phase != "Ready" || node.Spec.Unschedulable {
		nodeID := ""
		if node != nil {
			nodeID = node.ID
		}
		return fmt.Errorf("%w: node %s", ErrNodeNotReady, nodeID)
	}
	req := &ScheduleRequest{Placement: placement, Runtime: rt}
	ni := &NodeInfo{Node: node}
	for _, flt := range []FilterPlugin{&TaintTolerationFilter{}, &RuntimeCapabilityFilter{}, &NodeSelectorAndPoolFilter{}} {
		if res := flt.Filter(context.Background(), nil, req, ni); res != nil && !res.Accepted {
			return fmt.Errorf("%w: node %s (%s: %s)", ErrNodeNotReady, node.ID, res.Reason, res.Message)
		}
	}
	return nil
}

// BindSandbox atomically re-checks Available(nodeID) inside store.WithTx and binds the sandbox
// with OCC, updating the Scheduled=True condition and emitting compute_scheduler_bind_total.
func (f *Framework) BindSandbox(ctx context.Context, sandboxID, nodeID string) error {
	err := f.store.WithTx(ctx, func(tx *store.Tx) error {
		var sbx model.Sandbox
		if err := f.store.Get(ctx, model.KindSandbox, sandboxID, &sbx); err != nil {
			return err
		}
		if sbx.IsDeleting() {
			return fmt.Errorf("%w: sandbox %s", ErrResourceDeleting, sandboxID)
		}
		if sbx.Binding != nil && sbx.Binding.NodeID != "" {
			return nil
		}

		var node model.Node
		if err := f.store.Get(ctx, model.KindNode, nodeID, &node); err != nil {
			return err
		}
		if err := validateNodeForBind(&node, sbx.Spec.Placement, sbx.Spec.Runtime); err != nil {
			return err
		}
		for _, v := range sbx.Spec.Volumes {
			if v.VolumeID == "" {
				continue
			}
			var vol model.Volume
			if err := f.store.Get(ctx, model.KindVolume, v.VolumeID, &vol); err == nil {
				if vol.Binding != nil && vol.Binding.NodeID != "" && vol.Binding.NodeID != nodeID {
					return fmt.Errorf("%w: volume %s is bound to node %s, not %s", ErrNodeNotReady, vol.ID, vol.Binding.NodeID, nodeID)
				}
			}
		}

		allocated, err := f.ledger.AllocatedForNode(ctx, nodeID)
		if err != nil {
			return err
		}
		avail := f.ledger.Allocatable(&node).Sub(allocated).ClampNonNegative()
		need := SandboxRequiredForBind(&sbx)
		if !need.FitsIn(avail) {
			return fmt.Errorf("%w: node %s cannot fit sandbox %s", ErrInsufficientCapacity, nodeID, sandboxID)
		}

		now := time.Now().UTC()
		binding := &model.SandboxBinding{
			NodeID:  nodeID,
			BoundAt: now,
			Epoch:   1,
		}
		newRV, err := tx.UpdateBinding(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, binding)
		if err != nil {
			return err
		}

		status := sbx.Status
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Scheduled",
			Status:             model.ConditionTrue,
			Reason:             "Bound",
			Message:            fmt.Sprintf("bound to node %s", nodeID),
			ObservedGeneration: sbx.Generation,
			LastTransitionTime: now,
		})
		if _, err := tx.UpdateStatus(ctx, model.KindSandbox, sbx.ID, newRV, status, status.Phase); err != nil {
			return err
		}
		return nil
	})
	f.recordBindMetric(model.KindSandbox, err)
	return err
}

// BindVolume atomically re-checks Available(nodeID) inside store.WithTx and binds the volume
// with OCC, updating the Scheduled=True condition and emitting compute_scheduler_bind_total.
func (f *Framework) BindVolume(ctx context.Context, volumeID, nodeID string) error {
	err := f.store.WithTx(ctx, func(tx *store.Tx) error {
		var vol model.Volume
		if err := f.store.Get(ctx, model.KindVolume, volumeID, &vol); err != nil {
			return err
		}
		if vol.IsDeleting() {
			return fmt.Errorf("%w: volume %s", ErrResourceDeleting, volumeID)
		}
		if vol.Binding != nil && vol.Binding.NodeID != "" {
			return nil
		}

		var node model.Node
		if err := f.store.Get(ctx, model.KindNode, nodeID, &node); err != nil {
			return err
		}
		if err := validateNodeForBind(&node, model.PlacementSpec{NodeID: vol.Spec.NodeAffinity}, ""); err != nil {
			return err
		}

		allocated, err := f.ledger.AllocatedForNode(ctx, nodeID)
		if err != nil {
			return err
		}
		avail := f.ledger.Allocatable(&node).Sub(allocated).ClampNonNegative()
		need := model.ResourceVector{DiskMB: vol.Spec.SizeMB}
		if !need.FitsIn(avail) {
			return fmt.Errorf("%w: node %s cannot fit volume %s (%dMB)", ErrInsufficientCapacity, nodeID, volumeID, vol.Spec.SizeMB)
		}

		now := time.Now().UTC()
		binding := &model.VolumeBinding{
			NodeID:  nodeID,
			Driver:  vol.Spec.StorageClass,
			BoundAt: now,
		}
		newRV, err := tx.UpdateBinding(ctx, model.KindVolume, vol.ID, vol.ResourceVersion, binding)
		if err != nil {
			return err
		}

		status := vol.Status
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Scheduled",
			Status:             model.ConditionTrue,
			Reason:             "Bound",
			Message:            fmt.Sprintf("bound to node %s", nodeID),
			ObservedGeneration: vol.Generation,
			LastTransitionTime: now,
		})
		if _, err := tx.UpdateStatus(ctx, model.KindVolume, vol.ID, newRV, status, status.Phase); err != nil {
			return err
		}
		return nil
	})
	f.recordBindMetric(model.KindVolume, err)
	return err
}

// ReserveMigrationTarget atomically re-checks Available(targetNodeID) inside store.WithTx
// and claims target capacity by transitioning the Migration to Phase=Reserving with TargetNodeID.
func (f *Framework) ReserveMigrationTarget(ctx context.Context, migrationID, targetNodeID string) error {
	err := f.store.WithTx(ctx, func(tx *store.Tx) error {
		var mig model.Migration
		if err := f.store.Get(ctx, model.KindMigration, migrationID, &mig); err != nil {
			return err
		}
		if mig.IsDeleting() {
			return fmt.Errorf("%w: migration %s", ErrResourceDeleting, migrationID)
		}
		if mig.Status.TargetClaimID != "" && IsActiveMigrationPhase(mig.Status.Phase) {
			return nil
		}
		if mig.Status.Phase != "" && mig.Status.Phase != "Pending" && mig.Status.Phase != "Reserving" {
			return fmt.Errorf("scheduler: migration %s in phase %q cannot reserve target", migrationID, mig.Status.Phase)
		}

		var sbx model.Sandbox
		if err := f.store.Get(ctx, model.KindSandbox, mig.Spec.SandboxID, &sbx); err != nil {
			return fmt.Errorf("migration %s get sandbox %s: %w", migrationID, mig.Spec.SandboxID, err)
		}
		if sbx.IsDeleting() {
			return fmt.Errorf("%w: sandbox %s", ErrResourceDeleting, sbx.ID)
		}
		if sbx.Binding == nil || sbx.Binding.NodeID == "" {
			return fmt.Errorf("%w: sandbox %s", ErrSandboxNotBound, sbx.ID)
		}
		if sbx.Binding.NodeID == targetNodeID {
			return fmt.Errorf("scheduler: migration %s target node %s equals source node", migrationID, targetNodeID)
		}

		var node model.Node
		if err := f.store.Get(ctx, model.KindNode, targetNodeID, &node); err != nil {
			return err
		}
		placement := sbx.Spec.Placement
		if mig.Spec.TargetNodeID != "" {
			placement.NodeID = mig.Spec.TargetNodeID
		} else {
			placement.NodeID = ""
		}
		if mig.Spec.TargetPoolID != "" {
			placement.PoolID = mig.Spec.TargetPoolID
		}
		if err := validateNodeForBind(&node, placement, sbx.Spec.Runtime); err != nil {
			return err
		}

		allocated, err := f.ledger.AllocatedForNode(ctx, targetNodeID)
		if err != nil {
			return err
		}
		avail := f.ledger.Allocatable(&node).Sub(allocated).ClampNonNegative()
		need := SandboxRequiredForBind(&sbx)
		if !need.FitsIn(avail) {
			return fmt.Errorf("%w: target node %s cannot fit migrating sandbox %s", ErrInsufficientCapacity, targetNodeID, sbx.ID)
		}

		now := time.Now().UTC()
		status := mig.Status
		status.Phase = "Reserving"
		status.SourceNodeID = sbx.Binding.NodeID
		status.TargetNodeID = targetNodeID
		if status.TargetClaimID == "" {
			status.TargetClaimID = fmt.Sprintf("claim_%s_%s", mig.ID, targetNodeID)
		}
		status.ObservedGeneration = mig.Generation
		if status.StartedAt == nil {
			status.StartedAt = &now
		}
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Scheduled",
			Status:             model.ConditionTrue,
			Reason:             "TargetReserved",
			Message:            fmt.Sprintf("reserved migration target node %s", targetNodeID),
			ObservedGeneration: mig.Generation,
			LastTransitionTime: now,
		})

		if _, err := tx.UpdateStatus(ctx, model.KindMigration, mig.ID, mig.ResourceVersion, status, status.Phase); err != nil {
			return err
		}
		return nil
	})
	f.recordBindMetric(model.KindMigration, err)
	return err
}

func (f *Framework) recordBindMetric(kind model.ObjectKind, err error) {
	if f.metrics == nil || f.metrics.SchedulerBindTotal == nil {
		return
	}
	result := "bound"
	if err != nil {
		switch {
		case errors.Is(err, store.ErrConflict):
			result = "conflict"
		case errors.Is(err, ErrInsufficientCapacity), errors.Is(err, ErrNoNodesAvailable):
			result = "unschedulable"
		default:
			result = "error"
		}
	}
	f.metrics.SchedulerBindTotal.Inc(result, string(kind))
}

func formatFilteredReasons(reasons map[string]string) string {
	if len(reasons) == 0 {
		return "no feasible nodes"
	}
	ids := make([]string, 0, len(reasons))
	for id := range reasons {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("%s (%s)", id, reasons[id]))
	}
	return strings.Join(parts, "; ")
}
