package scheduler

import (
	"context"
	"fmt"

	"github.com/Rashid2G/compute/pkg/model"
)

// --- Filter Plugins ---

// NodeReadyFilter requires Node.Status.Phase == "Ready" and !Node.Spec.Unschedulable.
// It also excludes ExcludeNodeID (used by Migration to avoid picking the source node).
type NodeReadyFilter struct{}

func (f *NodeReadyFilter) Name() string { return "NodeReady" }

func (f *NodeReadyFilter) Filter(_ context.Context, _ *CycleState, req *ScheduleRequest, ni *NodeInfo) *FilterResult {
	if ni == nil || ni.Node == nil {
		return Reject("NodeMissing", "node info is nil")
	}
	if ni.Node.IsDeleting() {
		return Reject("NodeDeleting", "node is being deleted")
	}
	if req != nil && req.ExcludeNodeID != "" && ni.Node.ID == req.ExcludeNodeID {
		return Reject("SourceNodeExcluded", "cannot schedule migration onto source node")
	}
	if ni.Node.Status.Phase != "Ready" {
		return Reject("NodeNotReady", fmt.Sprintf("node phase is %q", ni.Node.Status.Phase))
	}
	if ni.Node.Spec.Unschedulable {
		return Reject("NodeUnschedulable", "node is cordoned (unschedulable)")
	}
	return Accept()
}

// TaintTolerationFilter rejects nodes with NoSchedule or NoExecute taints unless
// matched by a Toleration in Placement.Tolerations.
type TaintTolerationFilter struct{}

func (f *TaintTolerationFilter) Name() string { return "TaintToleration" }

func (f *TaintTolerationFilter) Filter(_ context.Context, _ *CycleState, req *ScheduleRequest, ni *NodeInfo) *FilterResult {
	if ni == nil || ni.Node == nil {
		return Reject("NodeMissing", "node info is nil")
	}
	var tolerations []model.Toleration
	if req != nil {
		tolerations = req.Placement.Tolerations
	}
	for _, taint := range ni.Node.Spec.Taints {
		if taint.Effect != model.TaintEffectNoSchedule && taint.Effect != model.TaintEffectNoExecute {
			continue
		}
		if !taintTolerated(taint, tolerations) {
			return Reject("TaintNotTolerated", fmt.Sprintf("untolerated taint %s=%s:%s", taint.Key, taint.Value, taint.Effect))
		}
	}
	return Accept()
}

func taintTolerated(taint model.Taint, tolerations []model.Toleration) bool {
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
		switch op {
		case "Exists":
			return true
		case "Equal":
			if tol.Value == taint.Value {
				return true
			}
		}
	}
	return false
}

// RuntimeCapabilityFilter requires the node to advertise req.Runtime as available in Node.Status.Runtimes.
type RuntimeCapabilityFilter struct{}

func (f *RuntimeCapabilityFilter) Name() string { return "RuntimeCapability" }

func (f *RuntimeCapabilityFilter) Filter(_ context.Context, _ *CycleState, req *ScheduleRequest, ni *NodeInfo) *FilterResult {
	if req == nil || req.Runtime == "" {
		return Accept()
	}
	if ni == nil || ni.Node == nil {
		return Reject("NodeMissing", "node info is nil")
	}
	for _, rt := range ni.Node.Status.Runtimes {
		if rt.Name == req.Runtime && rt.Available {
			return Accept()
		}
	}
	return Reject("RuntimeUnavailable", fmt.Sprintf("runtime %q not available on node", req.Runtime))
}

// NodeSelectorAndPoolFilter matches Placement.NodeID, Placement.PoolID, and Placement.NodeSelector.
type NodeSelectorAndPoolFilter struct{}

func (f *NodeSelectorAndPoolFilter) Name() string { return "NodeSelectorAndPool" }

func (f *NodeSelectorAndPoolFilter) Filter(_ context.Context, _ *CycleState, req *ScheduleRequest, ni *NodeInfo) *FilterResult {
	if req == nil {
		return Accept()
	}
	if ni == nil || ni.Node == nil {
		return Reject("NodeMissing", "node info is nil")
	}
	p := req.Placement
	if p.NodeID != "" && ni.Node.ID != p.NodeID {
		return Reject("NodeIDMismatch", fmt.Sprintf("requested node %q", p.NodeID))
	}
	if p.PoolID != "" && ni.Node.Spec.PoolID != p.PoolID {
		return Reject("PoolMismatch", fmt.Sprintf("node pool %q != requested %q", ni.Node.Spec.PoolID, p.PoolID))
	}
	for k, want := range p.NodeSelector {
		got, ok := ni.Node.Spec.Labels[k]
		if !ok {
			got, ok = ni.Node.Labels[k]
		}
		if !ok || got != want {
			return Reject("NodeSelectorMismatch", fmt.Sprintf("missing label %s=%s", k, want))
		}
	}
	return Accept()
}

// VolumeLocalityFilter enforces hard node locality for any attached volume that is
// already bound to a specific node, preventing split-brain placement on a node that
// does not host the local volume.
type VolumeLocalityFilter struct{}

func (f *VolumeLocalityFilter) Name() string { return "VolumeLocality" }

func (f *VolumeLocalityFilter) Filter(_ context.Context, state *CycleState, req *ScheduleRequest, ni *NodeInfo) *FilterResult {
	if req == nil || len(req.VolumeIDs) == 0 {
		return Accept()
	}
	if ni == nil || ni.Node == nil {
		return Reject("NodeMissing", "node info is nil")
	}
	if state == nil {
		return Accept()
	}
	raw, ok := state.Read(cycleKeyBoundVolumeNodes)
	if !ok {
		return Accept()
	}
	boundMap, ok := raw.(map[string]string)
	if !ok {
		return Accept()
	}
	for _, vid := range req.VolumeIDs {
		if boundNode, isBound := boundMap[vid]; isBound && boundNode != "" && boundNode != ni.Node.ID {
			return Reject("VolumeLocalityMismatch", fmt.Sprintf("volume %s is bound to node %s", vid, boundNode))
		}
	}
	return Accept()
}

// ArchFilter ensures that if the requested artifact declares a CPU architecture,
// the candidate node's Status.Arch matches it.
type ArchFilter struct{}

func (f *ArchFilter) Name() string { return "ArchMatch" }

func (f *ArchFilter) Filter(_ context.Context, state *CycleState, req *ScheduleRequest, ni *NodeInfo) *FilterResult {
	if req == nil || req.ImageRef == "" || state == nil {
		return Accept()
	}
	if ni == nil || ni.Node == nil {
		return Reject("NodeMissing", "node info is nil")
	}
	if ni.Node.Status.Arch == "" {
		return Accept()
	}
	raw, ok := state.Read(cycleKeyArtifactArch)
	if !ok {
		return Accept()
	}
	archMap, ok := raw.(map[string]string)
	if !ok {
		return Accept()
	}
	if wantArch := archMap[req.ImageRef]; wantArch != "" && wantArch != ni.Node.Status.Arch {
		return Reject("ArchMismatch", fmt.Sprintf("artifact requires arch %q, node is %q", wantArch, ni.Node.Status.Arch))
	}
	return Accept()
}

// ResourcesFitFilter checks that Available(node) fits req.RequiredResources.
type ResourcesFitFilter struct{}

func (f *ResourcesFitFilter) Name() string { return "ResourcesFit" }

func (f *ResourcesFitFilter) Filter(_ context.Context, _ *CycleState, req *ScheduleRequest, ni *NodeInfo) *FilterResult {
	if req == nil {
		return Accept()
	}
	need := req.RequiredResources
	if need.MilliVCPU < 0 || need.MemoryMB < 0 || need.DiskMB < 0 || need.IOPS < 0 || need.NetMbps < 0 || need.GPUs < 0 {
		return Reject("InvalidResources", "negative resource request is not permitted")
	}
	if need.IsZero() {
		return Accept()
	}
	if ni == nil {
		return Reject("NodeMissing", "node info is nil")
	}
	avail := ni.Available
	if !need.FitsIn(avail) {
		return Reject("InsufficientResources", fmt.Sprintf(
			"need cpu=%dm mem=%dMB disk=%dMB iops=%d net=%dMbps gpus=%d, avail cpu=%dm mem=%dMB disk=%dMB iops=%d net=%dMbps gpus=%d",
			need.MilliVCPU, need.MemoryMB, need.DiskMB, need.IOPS, need.NetMbps, need.GPUs,
			avail.MilliVCPU, avail.MemoryMB, avail.DiskMB, avail.IOPS, avail.NetMbps, avail.GPUs,
		))
	}
	return Accept()
}

// --- Score Plugins ---

// LeastAllocatedScorer prefers nodes with the lowest post-placement resource utilization (0..100).
type LeastAllocatedScorer struct {
	weight int64
}

func (s *LeastAllocatedScorer) Name() string { return "LeastAllocated" }
func (s *LeastAllocatedScorer) Weight() int64 {
	if s.weight <= 0 {
		return 1
	}
	return s.weight
}

func (s *LeastAllocatedScorer) Score(_ context.Context, _ *CycleState, req *ScheduleRequest, ni *NodeInfo) (int64, error) {
	util := postPlacementUtilization(req, ni)
	score := int64((1.0 - util) * 100.0)
	return clampScore(score), nil
}

// BinPackScorer prefers nodes with the highest post-placement resource utilization (0..100).
type BinPackScorer struct {
	weight int64
}

func (s *BinPackScorer) Name() string { return "BinPack" }
func (s *BinPackScorer) Weight() int64 {
	if s.weight <= 0 {
		return 1
	}
	return s.weight
}

func (s *BinPackScorer) Score(_ context.Context, _ *CycleState, req *ScheduleRequest, ni *NodeInfo) (int64, error) {
	util := postPlacementUtilization(req, ni)
	score := int64(util * 100.0)
	return clampScore(score), nil
}

// LocalityAffinityScorer prefers nodes that already cache the requested Artifact/ImageRef
// or already host attached Volumes (0..100).
type LocalityAffinityScorer struct {
	weight int64
}

func (s *LocalityAffinityScorer) Name() string { return "LocalityAffinity" }
func (s *LocalityAffinityScorer) Weight() int64 {
	if s.weight <= 0 {
		return 1
	}
	return s.weight
}

func (s *LocalityAffinityScorer) Score(_ context.Context, _ *CycleState, req *ScheduleRequest, ni *NodeInfo) (int64, error) {
	if req == nil || ni == nil {
		return 0, nil
	}
	var score int64
	if req.ImageRef != "" && ni.CachedArtifacts[req.ImageRef] {
		score += 50
	}
	if len(req.VolumeIDs) > 0 && len(ni.HostedVolumes) > 0 {
		var matched int64
		for _, vid := range req.VolumeIDs {
			if ni.HostedVolumes[vid] {
				matched++
			}
		}
		score += (matched * 50) / int64(len(req.VolumeIDs))
	}
	return clampScore(score), nil
}

func postPlacementUtilization(req *ScheduleRequest, ni *NodeInfo) float64 {
	if ni == nil {
		return 1.0
	}
	var need model.ResourceVector
	if req != nil {
		need = req.RequiredResources
	}
	postAlloc := ni.Allocated.Add(need)
	capVec := ni.Allocatable

	var sum float64
	var dims int
	addDim := func(used, capVal int64) {
		if capVal <= 0 {
			return
		}
		r := float64(used) / float64(capVal)
		if r < 0 {
			r = 0
		}
		if r > 1 {
			r = 1
		}
		sum += r
		dims++
	}

	addDim(postAlloc.MilliVCPU, capVec.MilliVCPU)
	addDim(postAlloc.MemoryMB, capVec.MemoryMB)
	addDim(postAlloc.DiskMB, capVec.DiskMB)
	if capVec.GPUs > 0 {
		addDim(postAlloc.GPUs, capVec.GPUs)
	}
	if dims == 0 {
		return 1.0
	}
	return sum / float64(dims)
}

func clampScore(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
