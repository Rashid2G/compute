package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/pkg/api"
)

// SandboxPlacementRequest describes the placement constraints and resource needs of a sandbox or job.
type SandboxPlacementRequest struct {
	WorkerID               string            `json:"worker_id,omitempty"`
	PoolID                 string            `json:"pool_id,omitempty"`
	Runtime                string            `json:"runtime,omitempty"`
	RequireProtocolVersion int               `json:"require_protocol_version,omitempty"`
	NetworkID              string            `json:"network_id,omitempty"`
	NetworkPinnedNodeID    string            `json:"network_pinned_node_id,omitempty"`
	AllowMultiNodeNetwork  bool              `json:"allow_multi_node_network,omitempty"`
	VCPUs                  int               `json:"vcpus"`
	MemoryMB               int               `json:"memory_mb"`
	DiskMB                 int               `json:"disk_mb"`
	Labels                 map[string]string `json:"labels,omitempty"`
	SkipCPUCheck           bool              `json:"-"`
}

const defaultSandboxRuntime = "firecracker"

type parsedNodeCapabilities struct {
	ProtocolVersion int
	Runtimes        map[string]api.RuntimeCapability
	HasRuntimesMap  bool
	Features        map[string]bool
	HasWGMesh       bool
	Firecracker     bool
	HasFirecracker  bool
	Virtualization  bool
	HasVirt         bool
	RuntimeReady    bool
	HasRuntimeReady bool
	RuntimeError    string
}

func effectiveRequireProtocolVersion(req SandboxPlacementRequest) int {
	minProto := req.RequireProtocolVersion
	if strings.TrimSpace(req.NetworkID) != "" && minProto < 2 {
		minProto = 2
	}
	return minProto
}

func networkLocalityLabel(networkID string) string {
	if networkID != "" {
		return fmt.Sprintf("network %q", networkID)
	}
	return "network"
}

func normalizeRequestedRuntime(raw string) string {
	rt := strings.ToLower(strings.TrimSpace(raw))
	if rt == "" {
		return defaultSandboxRuntime
	}
	return rt
}

func parseNodeCapabilities(n *db.WorkerNode) parsedNodeCapabilities {
	caps := parsedNodeCapabilities{ProtocolVersion: 1}
	if n == nil || strings.TrimSpace(n.CapabilitiesJSON) == "" {
		return caps
	}
	var raw struct {
		ProtocolVersion *int                             `json:"protocol_version"`
		Runtimes        map[string]api.RuntimeCapability `json:"runtimes"`
		Features        []string                         `json:"features"`
		WGMesh          *bool                            `json:"wg_mesh"`
		WireGuard       *bool                            `json:"wireguard"`
		Firecracker     *bool                            `json:"firecracker"`
		Virtualization  *bool                            `json:"virtualization"`
		RuntimeReady    *bool                            `json:"runtime_ready"`
		RuntimeError    string                           `json:"runtime_error"`
	}
	if err := json.Unmarshal([]byte(n.CapabilitiesJSON), &raw); err != nil {
		return caps
	}
	if raw.Runtimes != nil {
		caps.HasRuntimesMap = true
		caps.ProtocolVersion = 2
		caps.Runtimes = make(map[string]api.RuntimeCapability, len(raw.Runtimes))
		for k, v := range raw.Runtimes {
			caps.Runtimes[strings.ToLower(strings.TrimSpace(k))] = v
		}
	}
	if len(raw.Features) > 0 {
		caps.Features = make(map[string]bool, len(raw.Features))
		for _, f := range raw.Features {
			nf := strings.ToLower(strings.TrimSpace(f))
			if nf == "" {
				continue
			}
			caps.Features[nf] = true
			if nf == "wg_mesh" || nf == "wireguard" {
				caps.HasWGMesh = true
			}
		}
	}
	if raw.WGMesh != nil && *raw.WGMesh {
		caps.HasWGMesh = true
	}
	if raw.WireGuard != nil && *raw.WireGuard {
		caps.HasWGMesh = true
	}
	if raw.ProtocolVersion != nil && *raw.ProtocolVersion > 0 {
		caps.ProtocolVersion = *raw.ProtocolVersion
	}
	if raw.Firecracker != nil {
		caps.HasFirecracker = true
		caps.Firecracker = *raw.Firecracker
	}
	if raw.Virtualization != nil {
		caps.HasVirt = true
		caps.Virtualization = *raw.Virtualization
	}
	if raw.RuntimeReady != nil {
		caps.HasRuntimeReady = true
		caps.RuntimeReady = *raw.RuntimeReady
	}
	caps.RuntimeError = strings.TrimSpace(raw.RuntimeError)
	return caps
}

func nodeSupportsRuntime(caps parsedNodeCapabilities, rt string) bool {
	if caps.HasRuntimesMap {
		rc, ok := caps.Runtimes[rt]
		return ok && rc.Available
	}
	if rt != defaultSandboxRuntime {
		return false
	}
	if caps.HasFirecracker && !caps.Firecracker {
		return false
	}
	if caps.HasVirt && !caps.Virtualization {
		return false
	}
	return true
}

func checkNodeRuntimeCompatibility(n *db.WorkerNode, req SandboxPlacementRequest, caps parsedNodeCapabilities) error {
	rt := normalizeRequestedRuntime(req.Runtime)
	if caps.HasRuntimeReady && !caps.RuntimeReady && rt == defaultSandboxRuntime {
		if caps.RuntimeError != "" {
			return fmt.Errorf("worker %q runtime is not ready: %s", n.ID, caps.RuntimeError)
		}
		return fmt.Errorf("worker %q runtime is not ready", n.ID)
	}
	minProto := effectiveRequireProtocolVersion(req)
	if minProto > 0 && caps.ProtocolVersion < minProto {
		if netID := strings.TrimSpace(req.NetworkID); netID != "" && req.RequireProtocolVersion < 2 {
			return fmt.Errorf("worker %q speaks protocol v%d, but network %q requires protocol v%d", n.ID, caps.ProtocolVersion, netID, minProto)
		}
		return fmt.Errorf("worker %q speaks protocol v%d, but request requires protocol v%d", n.ID, caps.ProtocolVersion, minProto)
	}
	if caps.ProtocolVersion < 2 && rt != defaultSandboxRuntime {
		return fmt.Errorf("worker %q speaks legacy protocol v%d and only supports runtime %q (cannot run %q)", n.ID, caps.ProtocolVersion, defaultSandboxRuntime, rt)
	}
	if caps.HasRuntimesMap {
		rc, ok := caps.Runtimes[rt]
		if !ok {
			return fmt.Errorf("worker %q does not advertise runtime %q", n.ID, rt)
		}
		if !rc.Available {
			if reason := strings.TrimSpace(rc.ReasonUnavailable); reason != "" {
				return fmt.Errorf("worker %q runtime %q is unavailable: %s", n.ID, rt, reason)
			}
			return fmt.Errorf("worker %q runtime %q is unavailable", n.ID, rt)
		}
		return nil
	}
	if rt != defaultSandboxRuntime {
		return fmt.Errorf("worker %q does not advertise runtime %q", n.ID, rt)
	}
	if caps.HasFirecracker && !caps.Firecracker {
		return fmt.Errorf("worker %q does not support runtime %q (firecracker=false)", n.ID, rt)
	}
	if caps.HasVirt && !caps.Virtualization {
		return fmt.Errorf("worker %q does not support runtime %q (virtualization=false)", n.ID, rt)
	}
	return nil
}

func availableRuntimesAcrossNodes(nodes []*db.WorkerNode) []string {
	seen := make(map[string]bool)
	for _, n := range nodes {
		caps := parseNodeCapabilities(n)
		if caps.HasRuntimesMap {
			for k, v := range caps.Runtimes {
				if v.Available {
					seen[k] = true
				}
			}
			continue
		}
		if nodeSupportsRuntime(caps, defaultSandboxRuntime) {
			seen[defaultSandboxRuntime] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var roundRobinCounter atomic.Uint64

// SelectNodeForSandbox chooses the best eligible ready worker node (or localNode)
// according to ClusterSchedulingPolicy and explicit WorkerID/PoolID constraints.
func SelectNodeForSandbox(
	ctx context.Context,
	workers []*db.WorkerNode,
	localNode *db.WorkerNode,
	req SandboxPlacementRequest,
	policy db.ClusterSchedulingPolicy,
) (*db.WorkerNode, error) {
	_ = ctx
	candidates := mergeCandidateNodes(workers, localNode)
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no worker nodes available")
	}

	reqWorker := strings.TrimSpace(req.WorkerID)
	reqPool := strings.TrimSpace(req.PoolID)
	reqNetwork := strings.TrimSpace(req.NetworkID)
	pinnedNode := strings.TrimSpace(req.NetworkPinnedNodeID)
	minProto := effectiveRequireProtocolVersion(req)

	// Step 3A: strict network locality pins placement to the node holding
	// existing sandboxes in this network.
	if pinnedNode != "" && !req.AllowMultiNodeNetwork {
		netLabel := networkLocalityLabel(reqNetwork)
		var pinned *db.WorkerNode
		for _, n := range candidates {
			if n.ID == pinnedNode {
				pinned = n
				break
			}
		}
		if reqWorker != "" {
			var requested *db.WorkerNode
			for _, n := range candidates {
				if n.ID == reqWorker || n.Name == reqWorker {
					requested = n
					break
				}
			}
			if (pinned != nil && (requested == nil || requested.ID != pinned.ID)) || (pinned == nil && reqWorker != pinnedNode) {
				return nil, fmt.Errorf("%s is pinned to node %q for L2/L3 locality, which conflicts with requested worker %q", netLabel, pinnedNode, reqWorker)
			}
		}
		if pinned == nil {
			return nil, fmt.Errorf("%s is pinned to node %q for L2/L3 locality, but node %q was not found", netLabel, pinnedNode, pinnedNode)
		}
		if reqPool != "" && pinned.PoolID != reqPool {
			return nil, fmt.Errorf("%s is pinned to node %q for L2/L3 locality, but node %q is in pool %q (not requested pool %q)", netLabel, pinnedNode, pinned.ID, pinned.PoolID, reqPool)
		}
		if pinned.Status != "ready" {
			return nil, fmt.Errorf("%s is pinned to node %q for L2/L3 locality, but node %q is not ready (status: %s)", netLabel, pinnedNode, pinned.ID, pinned.Status)
		}
		if !nodeMatchesLabels(pinned, req.Labels) {
			return nil, fmt.Errorf("%s is pinned to node %q for L2/L3 locality, but node %q does not match required labels", netLabel, pinnedNode, pinned.ID)
		}
		if err := checkNodeRuntimeCompatibility(pinned, req, parseNodeCapabilities(pinned)); err != nil {
			return nil, fmt.Errorf("%s is pinned to node %q for L2/L3 locality, but node %q is incompatible: %w", netLabel, pinnedNode, pinned.ID, err)
		}
		if err := checkNodeFits(pinned, req, policy); err != nil {
			return nil, fmt.Errorf("%s is pinned to node %q for L2/L3 locality, but node %q cannot accept sandbox: %w", netLabel, pinnedNode, pinned.ID, err)
		}
		return pinned, nil
	}

	if reqWorker != "" {
		var chosen *db.WorkerNode
		for _, n := range candidates {
			if n.ID == reqWorker || n.Name == reqWorker {
				chosen = n
				break
			}
		}
		if chosen == nil {
			return nil, fmt.Errorf("worker %q not found", reqWorker)
		}
		if reqPool != "" && chosen.PoolID != reqPool {
			return nil, fmt.Errorf("worker %q is in pool %q, not requested pool %q", chosen.ID, chosen.PoolID, reqPool)
		}
		if chosen.Status != "ready" {
			return nil, fmt.Errorf("worker %q is not ready (status: %s)", chosen.ID, chosen.Status)
		}
		if !nodeMatchesLabels(chosen, req.Labels) {
			return nil, fmt.Errorf("worker %q does not match required labels", chosen.ID)
		}
		if err := checkNodeRuntimeCompatibility(chosen, req, parseNodeCapabilities(chosen)); err != nil {
			return nil, err
		}
		if err := checkNodeFits(chosen, req, policy); err != nil {
			return nil, err
		}
		return chosen, nil
	}

	if reqPool != "" {
		filtered := make([]*db.WorkerNode, 0, len(candidates))
		for _, n := range candidates {
			if n.PoolID == reqPool {
				filtered = append(filtered, n)
			}
		}
		if len(filtered) == 0 {
			return nil, fmt.Errorf("no workers available in pool %q", reqPool)
		}
		candidates = filtered
	} else {
		// Respect pool boundaries: default-pool requests must not spill into
		// dedicated custom pools.
		filtered := make([]*db.WorkerNode, 0, len(candidates))
		for _, n := range candidates {
			p := strings.TrimSpace(n.PoolID)
			if p == "" || p == "default" || p == "pool_default" {
				filtered = append(filtered, n)
			}
		}
		if len(filtered) > 0 {
			candidates = filtered
		} else {
			return nil, fmt.Errorf("no workers available in default pool")
		}
	}

	readyNodes := make([]*db.WorkerNode, 0, len(candidates))
	for _, n := range candidates {
		if n.Status == "ready" && nodeMatchesLabels(n, req.Labels) {
			readyNodes = append(readyNodes, n)
		}
	}
	if len(readyNodes) == 0 {
		if reqPool != "" {
			return nil, fmt.Errorf("no ready workers available in pool %q", reqPool)
		}
		return nil, fmt.Errorf("no ready worker nodes available")
	}

	rt := normalizeRequestedRuntime(req.Runtime)
	compatibleNodes := make([]*db.WorkerNode, 0, len(readyNodes))
	sawProtocolMismatch := false
	sawRuntimeSupport := false
	for _, n := range readyNodes {
		caps := parseNodeCapabilities(n)
		if nodeSupportsRuntime(caps, rt) {
			sawRuntimeSupport = true
		}
		if err := checkNodeRuntimeCompatibility(n, req, caps); err != nil {
			if minProto > 0 && caps.ProtocolVersion < minProto {
				sawProtocolMismatch = true
			}
			continue
		}
		compatibleNodes = append(compatibleNodes, n)
	}
	if len(compatibleNodes) == 0 {
		avail := availableRuntimesAcrossNodes(readyNodes)
		availStr := "none"
		if len(avail) > 0 {
			availStr = strings.Join(avail, ", ")
		}
		if minProto > 0 && sawProtocolMismatch && sawRuntimeSupport {
			if reqNetwork != "" && req.RequireProtocolVersion < 2 {
				return nil, fmt.Errorf("no ready worker satisfies protocol v%d required for network %q and runtime %q (available runtimes: %s)", minProto, reqNetwork, rt, availStr)
			}
			return nil, fmt.Errorf("no ready worker satisfies protocol v%d for runtime %q (available runtimes: %s)", minProto, rt, availStr)
		}
		if minProto > 0 {
			if reqNetwork != "" && req.RequireProtocolVersion < 2 {
				return nil, fmt.Errorf("no ready worker supports network %q and runtime %q with protocol v%d (available runtimes: %s)", reqNetwork, rt, minProto, availStr)
			}
			return nil, fmt.Errorf("no ready worker supports runtime %q with protocol v%d (available runtimes: %s)", rt, minProto, availStr)
		}
		return nil, fmt.Errorf("no ready worker supports runtime %q (available runtimes: %s)", rt, availStr)
	}

	eligible := make([]*db.WorkerNode, 0, len(compatibleNodes))
	var lastErr error
	for _, n := range compatibleNodes {
		if err := checkNodeFits(n, req, policy); err != nil {
			lastErr = err
			continue
		}
		eligible = append(eligible, n)
	}
	if len(eligible) == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("no worker node has sufficient capacity")
	}

	// Step 3B: multi-node WireGuard mesh prefers the pinned node first if it
	// fits, then falls back to WG-capable v2 nodes before other eligible nodes.
	if pinnedNode != "" && req.AllowMultiNodeNetwork {
		for _, n := range eligible {
			if n.ID == pinnedNode {
				return n, nil
			}
		}
		wgEligible := make([]*db.WorkerNode, 0, len(eligible))
		for _, n := range eligible {
			if parseNodeCapabilities(n).HasWGMesh {
				wgEligible = append(wgEligible, n)
			}
		}
		if len(wgEligible) > 0 {
			return pickNodeByStrategy(wgEligible, policy), nil
		}
	}

	return pickNodeByStrategy(eligible, policy), nil
}

func mergeCandidateNodes(workers []*db.WorkerNode, localNode *db.WorkerNode) []*db.WorkerNode {
	seen := make(map[string]bool, len(workers)+1)
	out := make([]*db.WorkerNode, 0, len(workers)+1)
	for _, n := range workers {
		if n == nil || n.ID == "" || seen[n.ID] {
			continue
		}
		seen[n.ID] = true
		out = append(out, n)
	}
	if localNode != nil && localNode.ID != "" && !seen[localNode.ID] {
		out = append(out, localNode)
	}
	return out
}

func nodeMatchesLabels(n *db.WorkerNode, required map[string]string) bool {
	if len(required) == 0 {
		return true
	}
	var labels map[string]string
	if n.LabelsJSON != "" {
		_ = json.Unmarshal([]byte(n.LabelsJSON), &labels)
	}
	for k, v := range required {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func nodeEffectiveVCPUs(n *db.WorkerNode, policy db.ClusterSchedulingPolicy) int {
	if n.AllocatedVCPUs > 0 {
		return n.AllocatedVCPUs
	}
	if n.TotalVCPUs > 0 {
		return n.TotalVCPUs
	}
	if n.PhysicalVCPUs > 0 {
		avail := n.PhysicalVCPUs - policy.HostReservedVCPUs
		if avail < 1 {
			avail = 1
		}
		return avail
	}
	return 0
}

func nodeEffectiveMemMB(n *db.WorkerNode, policy db.ClusterSchedulingPolicy) int {
	if n.AllocatedMemMB > 0 {
		return n.AllocatedMemMB
	}
	if n.PhysicalMemMB > 0 {
		avail := n.PhysicalMemMB - policy.HostReservedMemoryMB
		if avail < 0 {
			avail = 0
		}
		return avail
	}
	if n.TotalMemMB > 0 {
		return n.TotalMemMB
	}
	return 0
}

func nodeEffectiveDiskMB(n *db.WorkerNode, policy db.ClusterSchedulingPolicy) int {
	if n.AllocatedDiskMB > 0 {
		return n.AllocatedDiskMB
	}
	if n.PhysicalDiskMB > 0 {
		avail := n.PhysicalDiskMB - policy.HostReservedDiskMB
		if avail < 0 {
			avail = 0
		}
		return avail
	}
	if n.TotalDiskMB > 0 {
		return n.TotalDiskMB
	}
	return 0
}

func checkNodeFits(n *db.WorkerNode, req SandboxPlacementRequest, policy db.ClusterSchedulingPolicy) error {
	// 1. Hard disk check: effective disk ceiling applies whenever effDisk > 0;
	// physical disk safety is enforced via HostReservedDiskMB and AvailableDiskMB.
	effDisk := nodeEffectiveDiskMB(n, policy)
	if effDisk > 0 && req.DiskMB > 0 {
		freeLogical := effDisk - n.UsedDiskMB
		if freeLogical < req.DiskMB {
			if freeLogical < 0 {
				freeLogical = 0
			}
			return &api.ResourceLimitError{
				Code:       api.ErrCodeResourceLimitExceeded,
				Resource:   "disk",
				LimitType:  "hard",
				NodeID:     n.ID,
				Requested:  int64(req.DiskMB),
				Available:  int64(freeLogical),
				Limit:      int64(effDisk),
				Message:    fmt.Sprintf("worker %s disk capacity exceeded: %d MB used + %d MB requested > %d MB allocated", n.ID, n.UsedDiskMB, req.DiskMB, effDisk),
				Suggestion: "Choose another worker/pool or delete unused sandboxes",
			}
		}
	}
	minFree := policy.HostReservedDiskMB
	if n.AvailableDiskMB > 0 && minFree > 0 && n.AvailableDiskMB < minFree {
		return &api.ResourceLimitError{
			Code:       api.ErrCodeResourceLimitExceeded,
			Resource:   "disk",
			LimitType:  "hard",
			NodeID:     n.ID,
			Requested:  int64(req.DiskMB),
			Available:  int64(n.AvailableDiskMB),
			Limit:      int64(minFree),
			Message:    fmt.Sprintf("worker %s below minimum free disk reserve: %d MB available < %d MB reserve", n.ID, n.AvailableDiskMB, minFree),
			Suggestion: "Free host disk space or select another worker",
		}
	}
	if effDisk <= 0 && n.AvailableDiskMB > 0 && req.DiskMB > 0 && n.AvailableDiskMB < req.DiskMB {
		// Without an explicit logical capacity, fall back to observed free disk.
		return &api.ResourceLimitError{
			Code:       api.ErrCodeResourceLimitExceeded,
			Resource:   "disk",
			LimitType:  "hard",
			NodeID:     n.ID,
			Requested:  int64(req.DiskMB),
			Available:  int64(n.AvailableDiskMB),
			Limit:      int64(n.AvailableDiskMB),
			Message:    fmt.Sprintf("worker %s insufficient available disk: %d MB requested > %d MB available", n.ID, req.DiskMB, n.AvailableDiskMB),
			Suggestion: "Select another worker or free host disk space",
		}
	}

	// 2. RAM hard guarantee
	allocMem := nodeEffectiveMemMB(n, policy)
	if allocMem > 0 && req.MemoryMB > 0 {
		freeMem := allocMem - n.UsedMemMB
		if freeMem < req.MemoryMB {
			if freeMem < 0 {
				freeMem = 0
			}
			return &api.ResourceLimitError{
				Code:       api.ErrCodeResourceLimitExceeded,
				Resource:   "memory",
				LimitType:  "hard",
				NodeID:     n.ID,
				Requested:  int64(req.MemoryMB),
				Available:  int64(freeMem),
				Limit:      int64(allocMem),
				Message:    fmt.Sprintf("worker %s memory capacity exceeded: %d MB used + %d MB requested > %d MB allocated", n.ID, n.UsedMemMB, req.MemoryMB, allocMem),
				Suggestion: "Stop or snapshot idle sandboxes or pick another worker",
			}
		}
	} else if n.AvailableMemMB > 0 && req.MemoryMB > 0 && n.AvailableMemMB < req.MemoryMB {
		// Only fall back to observed host availability when no explicit memory
		// capacity is configured; otherwise the configured allocation limit and
		// the manager's reclamation path are authoritative.
		return &api.ResourceLimitError{
			Code:       api.ErrCodeResourceLimitExceeded,
			Resource:   "memory",
			LimitType:  "hard",
			NodeID:     n.ID,
			Requested:  int64(req.MemoryMB),
			Available:  int64(n.AvailableMemMB),
			Limit:      int64(n.AvailableMemMB),
			Message:    fmt.Sprintf("worker %s insufficient available RAM: %d MB requested > %d MB available", n.ID, req.MemoryMB, n.AvailableMemMB),
			Suggestion: "Select another worker or free RAM",
		}
	}

	// 3. CPU hard overcommit / split threshold limit
	if !req.SkipCPUCheck {
		allocVCPUs := nodeEffectiveVCPUs(n, policy)
		if allocVCPUs > 0 && req.VCPUs > 0 {
			hardRatio := policy.CPUHardOvercommitRatio
			if hardRatio < 1.0 {
				hardRatio = 1.0
			}
			hardLimit := int(math.Floor(float64(allocVCPUs) * hardRatio))
			if hardLimit < allocVCPUs {
				hardLimit = allocVCPUs
			}
			if n.UsedVCPUs+req.VCPUs > hardLimit {
				avail := hardLimit - n.UsedVCPUs
				if avail < 0 {
					avail = 0
				}
				return &api.ResourceLimitError{
					Code:       api.ErrCodeResourceLimitExceeded,
					Resource:   "cpu",
					LimitType:  "hard",
					NodeID:     n.ID,
					Requested:  int64(req.VCPUs),
					Available:  int64(avail),
					Limit:      int64(hardLimit),
					Message:    fmt.Sprintf("worker %s hard vCPU limit exceeded: %d used + %d requested > %d hard limit", n.ID, n.UsedVCPUs, req.VCPUs, hardLimit),
					Suggestion: "Select another worker, increase CPU hard overcommit ratio, or stop idle sandboxes",
				}
			}
		}
	}

	return nil
}

func nodeHeadroomScore(n *db.WorkerNode, policy db.ClusterSchedulingPolicy) float64 {
	wCPU := policy.CPUWeight
	wMem := policy.MemoryWeight
	wDisk := policy.DiskWeight
	if wCPU <= 0 && wMem <= 0 && wDisk <= 0 {
		wCPU, wMem, wDisk = 0.35, 0.40, 0.25
	}
	weightSum := wCPU + wMem + wDisk
	wCPU /= weightSum
	wMem /= weightSum
	wDisk /= weightSum

	cpuHeadroom := 1.0
	if allocVCPUs := nodeEffectiveVCPUs(n, policy); allocVCPUs > 0 {
		hardRatio := policy.CPUHardOvercommitRatio
		if hardRatio < 1.0 {
			hardRatio = 1.0
		}
		effectiveCPU := float64(allocVCPUs) * hardRatio
		cpuHeadroom = (effectiveCPU - float64(n.UsedVCPUs)) / effectiveCPU
		if cpuHeadroom < 0 {
			cpuHeadroom = 0
		}
	}
	memHeadroom := 1.0
	if allocMem := nodeEffectiveMemMB(n, policy); allocMem > 0 {
		memHeadroom = float64(allocMem-n.UsedMemMB) / float64(allocMem)
		if memHeadroom < 0 {
			memHeadroom = 0
		}
	}
	diskHeadroom := 1.0
	if allocDisk := nodeEffectiveDiskMB(n, policy); allocDisk > 0 {
		diskHeadroom = float64(allocDisk-n.UsedDiskMB) / float64(allocDisk)
		if diskHeadroom < 0 {
			diskHeadroom = 0
		}
	}

	return wCPU*cpuHeadroom + wMem*memHeadroom + wDisk*diskHeadroom
}

func orderNodesByStrategy(eligible []*db.WorkerNode, policy db.ClusterSchedulingPolicy) []*db.WorkerNode {
	ordered := append([]*db.WorkerNode(nil), eligible...)
	strategy := strings.ToLower(strings.TrimSpace(policy.Strategy))
	if strategy == "" {
		strategy = "least_loaded"
	}

	switch strategy {
	case "round_robin":
		sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
		if len(ordered) > 1 {
			start := int((roundRobinCounter.Add(1) - 1) % uint64(len(ordered)))
			rotated := make([]*db.WorkerNode, 0, len(ordered))
			rotated = append(rotated, ordered[start:]...)
			rotated = append(rotated, ordered[:start]...)
			return rotated
		}
		return ordered

	case "bin_pack":
		sort.Slice(ordered, func(i, j int) bool {
			si := nodeHeadroomScore(ordered[i], policy)
			sj := nodeHeadroomScore(ordered[j], policy)
			if math.Abs(si-sj) > 1e-9 {
				return si < sj
			}
			return ordered[i].ID < ordered[j].ID
		})
		return ordered

	case "spread":
		sort.Slice(ordered, func(i, j int) bool {
			if ordered[i].RunningVMs != ordered[j].RunningVMs {
				return ordered[i].RunningVMs < ordered[j].RunningVMs
			}
			if ordered[i].UsedMemMB != ordered[j].UsedMemMB {
				return ordered[i].UsedMemMB < ordered[j].UsedMemMB
			}
			return ordered[i].ID < ordered[j].ID
		})
		return ordered

	default: // "least_loaded"
		sort.Slice(ordered, func(i, j int) bool {
			si := nodeHeadroomScore(ordered[i], policy)
			sj := nodeHeadroomScore(ordered[j], policy)
			if math.Abs(si-sj) > 1e-9 {
				return si > sj
			}
			return ordered[i].ID < ordered[j].ID
		})
		return ordered
	}
}

func pickNodeByStrategy(eligible []*db.WorkerNode, policy db.ClusterSchedulingPolicy) *db.WorkerNode {
	ordered := orderNodesByStrategy(eligible, policy)
	if len(ordered) == 0 {
		return nil
	}
	return ordered[0]
}
