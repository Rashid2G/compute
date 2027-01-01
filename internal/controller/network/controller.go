package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/netip"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/Rashid2G/compute/internal/controller/reconcile"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// ControllerName identifies the network controller in logs and metrics.
	ControllerName = "network"

	// Valid VNI allocation range.
	MinVNI uint32 = 100
	MaxVNI uint32 = 16777215

	// DefaultCIDR is assigned when a Network omits Spec.CIDR.
	DefaultCIDR = "10.200.0.0/24"
)

// Controller is the sole control-plane IPAM and WireGuard peer-mesh authority.
type Controller struct {
	deps  reconcile.Deps
	queue *store.WorkQueue[string]
}

// New constructs a Network reconcile.
func New(deps reconcile.Deps) *Controller {
	return &Controller{
		deps:  deps,
		queue: store.NewWorkQueue[string](),
	}
}

// Name returns the controller name.
func (c *Controller) Name() string { return ControllerName }

// Run starts watching Networks, Sandboxes, NetworkEndpoints, and Nodes.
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
		return reconcile.WatchKind(gctx, c.deps, model.KindNetwork, rv, func(ev model.WatchEvent) {
			if ev.ObjectID != "" && ev.Type != model.WatchEventDeleted {
				c.queue.Add("net:" + ev.ObjectID)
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
				for _, ref := range sbx.Spec.Networks {
					if ref.NetworkID != "" {
						c.queue.Add("net:" + ref.NetworkID)
					}
				}
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindNetworkEndpoint, rv, func(ev model.WatchEvent) {
			var ep model.NetworkEndpoint
			if len(ev.Object) > 0 && json.Unmarshal(ev.Object, &ep) == nil && ep.Spec.NetworkID != "" {
				c.queue.Add("net:" + ep.Spec.NetworkID)
			}
		}, c.resync)
	})
	g.Go(func() error {
		return reconcile.WatchKind(gctx, c.deps, model.KindNode, rv, func(ev model.WatchEvent) {
			// Only enqueue networks when nodes are added or removed (avoid re-enqueuing on every heartbeat).
			if ev.Type != model.WatchEventAdded && ev.Type != model.WatchEventDeleted {
				return
			}
			nets, _, err := store.ListTyped[model.Network](gctx, c.deps.Store, model.KindNetwork, store.ListFilter{})
			if err != nil {
				return
			}
			for _, n := range nets {
				c.queue.Add("net:" + n.ID)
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
	nets, rv, err := store.ListTyped[model.Network](ctx, c.deps.Store, model.KindNetwork, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return 0, fmt.Errorf("list networks: %w", err)
	}
	for _, n := range nets {
		c.queue.Add("net:" + n.ID)
	}
	sbxs, _, err := store.ListTyped[model.Sandbox](ctx, c.deps.Store, model.KindSandbox, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return 0, fmt.Errorf("list sandboxes: %w", err)
	}
	for _, s := range sbxs {
		if len(s.Spec.Networks) > 0 || s.IsDeleting() {
			c.queue.Add("sbx:" + s.ID)
		}
	}
	return rv, nil
}

// Reconcile dispatches prefixed keys ("net:<id>" or "sbx:<id>").
func (c *Controller) Reconcile(ctx context.Context, key string) error {
	switch {
	case strings.HasPrefix(key, "net:"):
		return c.ReconcileNetwork(ctx, strings.TrimPrefix(key, "net:"))
	case strings.HasPrefix(key, "sbx:"):
		return c.ReconcileSandbox(ctx, strings.TrimPrefix(key, "sbx:"))
	default:
		return c.ReconcileNetwork(ctx, key)
	}
}

// ReconcileNetwork ensures valid CIDR/Gateway/VNI, reconciles NetworkEndpoints,
// updates AllocatedIPs/PeerCount, and handles cleanup finalizers on deletion.
func (c *Controller) ReconcileNetwork(ctx context.Context, networkID string) error {
	var netObj model.Network
	if err := c.deps.Store.Get(ctx, model.KindNetwork, networkID, &netObj); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}

	now := c.deps.NowTime()

	// Handle deletion: remove all endpoints belonging to this network, then clear finalizer.
	if netObj.IsDeleting() {
		eps, _, err := store.ListTyped[model.NetworkEndpoint](ctx, c.deps.Store, model.KindNetworkEndpoint, store.ListFilter{
			IncludeDeleting: true,
		})
		if err != nil {
			return err
		}
		for _, ep := range eps {
			if ep.Spec.NetworkID != netObj.ID {
				continue
			}
			if _, err := c.deps.Store.Delete(ctx, model.KindNetworkEndpoint, ep.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		if netObj.HasFinalizer(model.FinalizerNetworkCleanup) {
			_, err := c.deps.Store.UpdateMeta(ctx, model.KindNetwork, netObj.ID, netObj.ResourceVersion, func(meta *model.ObjectMeta) error {
				meta.RemoveFinalizer(model.FinalizerNetworkCleanup)
				return nil
			})
			if err != nil && errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindNetwork)
			}
			return err
		}
		return nil
	}

	rv := netObj.ResourceVersion

	// Ensure finalizer.
	if !netObj.HasFinalizer(model.FinalizerNetworkCleanup) {
		newRV, err := c.deps.Store.UpdateMeta(ctx, model.KindNetwork, netObj.ID, rv, func(meta *model.ObjectMeta) error {
			meta.AddFinalizer(model.FinalizerNetworkCleanup)
			return nil
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindNetwork)
			}
			return err
		}
		rv = newRV
		netObj.AddFinalizer(model.FinalizerNetworkCleanup)
	}

	// Ensure valid CIDR, Gateway, and unique VNI.
	spec := netObj.Spec
	specChanged := false

	if spec.CIDR == "" {
		spec.CIDR = DefaultCIDR
		specChanged = true
	}

	prefix, err := netip.ParsePrefix(spec.CIDR)
	if err != nil {
		status := netObj.Status
		status.Phase = "Invalid"
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Ready",
			Status:             model.ConditionFalse,
			Reason:             "InvalidCIDR",
			Message:            err.Error(),
			ObservedGeneration: netObj.Generation,
			LastTransitionTime: now,
		})
		_, uerr := c.deps.Store.UpdateStatus(ctx, model.KindNetwork, netObj.ID, rv, status, status.Phase)
		return uerr
	}
	prefix = prefix.Masked()

	gwAddr, ok := firstUsableIP(prefix)
	if !ok {
		status := netObj.Status
		status.Phase = "Invalid"
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               "Ready",
			Status:             model.ConditionFalse,
			Reason:             "CIDRTooSmall",
			Message:            fmt.Sprintf("cidr %s has no usable host addresses", spec.CIDR),
			ObservedGeneration: netObj.Generation,
			LastTransitionTime: now,
		})
		_, uerr := c.deps.Store.UpdateStatus(ctx, model.KindNetwork, netObj.ID, rv, status, status.Phase)
		return uerr
	}
	if spec.Gateway == "" {
		spec.Gateway = gwAddr.String()
		specChanged = true
	}

	if spec.VNI < MinVNI || spec.VNI > MaxVNI {
		vni, err := c.allocateVNI(ctx, netObj.ID)
		if err != nil {
			return err
		}
		spec.VNI = vni
		specChanged = true
	} else {
		// Validate user-supplied VNI is unique across all networks so tenant bridge isolation holds.
		dup, err := c.isDuplicateVNI(ctx, netObj.ID, spec.VNI)
		if err != nil {
			return err
		}
		if dup {
			status := netObj.Status
			status.Phase = "Invalid"
			model.SetCondition(&status.Conditions, model.Condition{
				Type:               "Ready",
				Status:             model.ConditionFalse,
				Reason:             "DuplicateVNI",
				Message:            fmt.Sprintf("VNI %d is already in use by another network", spec.VNI),
				ObservedGeneration: netObj.Generation,
				LastTransitionTime: now,
			})
			_, uerr := c.deps.Store.UpdateStatus(ctx, model.KindNetwork, netObj.ID, rv, status, status.Phase)
			return uerr
		}
	}

	if specChanged {
		newRV, err := c.deps.Store.UpdateSpec(ctx, model.KindNetwork, netObj.ID, rv, func(_ json.RawMessage) (any, error) {
			return spec, nil
		})
		if err != nil {
			if errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindNetwork)
			}
			return err
		}
		rv = newRV
		netObj.Spec = spec
	}

	// Reconcile NetworkEndpoints for all bound non-deleting sandboxes on this network.
	allEps, _, err := store.ListTyped[model.NetworkEndpoint](ctx, c.deps.Store, model.KindNetworkEndpoint, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return err
	}
	allSbxs, _, err := store.ListTyped[model.Sandbox](ctx, c.deps.Store, model.KindSandbox, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return err
	}

	sbxByID := make(map[string]model.Sandbox, len(allSbxs))
	for _, s := range allSbxs {
		sbxByID[s.ID] = s
	}

	epBySandbox := make(map[string]model.NetworkEndpoint)
	usedIPs := make(map[netip.Addr]struct{})
	if gw, err := netip.ParseAddr(spec.Gateway); err == nil {
		usedIPs[gw] = struct{}{}
	}

	for _, ep := range allEps {
		if ep.Spec.NetworkID != netObj.ID {
			continue
		}
		sbx, exists := sbxByID[ep.Spec.SandboxID]
		if !exists || sbx.IsDeleting() || !sandboxReferencesNetwork(&sbx, netObj.ID) {
			if _, err := c.deps.Store.Delete(ctx, model.KindNetworkEndpoint, ep.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			continue
		}
		epBySandbox[ep.Spec.SandboxID] = ep
		if addr, err := netip.ParseAddr(ep.Spec.IP); err == nil {
			usedIPs[addr] = struct{}{}
		}
	}

	allocatedCount := 0
	peerNodes := make(map[string]struct{})

	for _, sbx := range allSbxs {
		if sbx.IsDeleting() || sbx.Binding == nil || sbx.Binding.NodeID == "" {
			continue
		}
		ref, attached := findNetworkRef(&sbx, netObj.ID)
		if !attached {
			continue
		}

		if existing, hasEP := epBySandbox[sbx.ID]; hasEP {
			if existing.Spec.NodeID != sbx.Binding.NodeID || existing.Spec.Gateway != spec.Gateway || existing.Spec.VNI != spec.VNI {
				updated := existing.Spec
				updated.NodeID = sbx.Binding.NodeID
				updated.Gateway = spec.Gateway
				updated.VNI = spec.VNI
				_, err := c.deps.Store.UpdateSpec(ctx, model.KindNetworkEndpoint, existing.ID, existing.ResourceVersion, func(_ json.RawMessage) (any, error) {
					return updated, nil
				})
				if err != nil {
					if errors.Is(err, store.ErrConflict) {
						c.deps.RecordOCCConflict(model.KindNetworkEndpoint)
					}
					return err
				}
			}
			allocatedCount++
			peerNodes[sbx.Binding.NodeID] = struct{}{}
			continue
		}

		// Allocate a new unique IP & deterministic locally-administered MAC (02:42:...).
		// Isolate per-sandbox static IP errors so one misconfigured sandbox doesn't stall IPAM
		// for every other healthy sandbox on the network.
		ipAddr, err := allocateIP(prefix, ref.StaticIP, usedIPs)
		if err != nil {
			c.deps.Log().Warn("skipping sandbox IP allocation due to invalid/conflicting address",
				"network_id", netObj.ID, "sandbox_id", sbx.ID, "static_ip", ref.StaticIP, "error", err)
			continue
		}
		usedIPs[ipAddr] = struct{}{}
		mac := deterministicMAC(ipAddr)

		ep := &model.NetworkEndpoint{
			ObjectMeta: model.ObjectMeta{
				Name:     fmt.Sprintf("%s-%s", sbx.Name, netObj.Name),
				TenantID: sbx.TenantID,
			},
			Spec: model.NetworkEndpointSpec{
				SandboxID: sbx.ID,
				NetworkID: netObj.ID,
				NodeID:    sbx.Binding.NodeID,
				IP:        ipAddr.String(),
				MAC:       mac,
				Gateway:   spec.Gateway,
				VNI:       spec.VNI,
			},
			Status: model.NetworkEndpointStatus{
				Phase: "Allocated",
			},
		}
		if err := c.deps.Store.Create(ctx, model.KindNetworkEndpoint, ep); err != nil {
			return err
		}

		// Ensure the sandbox carries FinalizerNetworkCleanup.
		if !sbx.HasFinalizer(model.FinalizerNetworkCleanup) {
			_, err := c.deps.Store.UpdateMeta(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(meta *model.ObjectMeta) error {
				meta.AddFinalizer(model.FinalizerNetworkCleanup)
				return nil
			})
			if err != nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}

		allocatedCount++
		peerNodes[sbx.Binding.NodeID] = struct{}{}
	}

	status := netObj.Status
	statusChanged := false
	if status.Phase != "Active" {
		status.Phase = "Active"
		statusChanged = true
	}
	if status.AllocatedIPs != allocatedCount {
		status.AllocatedIPs = allocatedCount
		statusChanged = true
	}
	if status.PeerCount != len(peerNodes) {
		status.PeerCount = len(peerNodes)
		statusChanged = true
	}
	if model.SetCondition(&status.Conditions, model.Condition{
		Type:               "Ready",
		Status:             model.ConditionTrue,
		Reason:             "Ready",
		ObservedGeneration: netObj.Generation,
		LastTransitionTime: now,
	}) {
		statusChanged = true
	}

	if statusChanged {
		_, err := c.deps.Store.UpdateStatus(ctx, model.KindNetwork, netObj.ID, rv, status, status.Phase)
		if err != nil && errors.Is(err, store.ErrConflict) {
			c.deps.RecordOCCConflict(model.KindNetwork)
		}
		return err
	}

	return nil
}

// ReconcileSandbox cleans up NetworkEndpoints and removes FinalizerNetworkCleanup
// when a Sandbox is deleted, or triggers network allocation once bound.
func (c *Controller) ReconcileSandbox(ctx context.Context, sandboxID string) error {
	var sbx model.Sandbox
	if err := c.deps.Store.Get(ctx, model.KindSandbox, sandboxID, &sbx); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}

	if sbx.IsDeleting() {
		eps, _, err := store.ListTyped[model.NetworkEndpoint](ctx, c.deps.Store, model.KindNetworkEndpoint, store.ListFilter{
			IncludeDeleting: true,
		})
		if err != nil {
			return err
		}
		affectedNets := make(map[string]struct{})
		for _, ep := range eps {
			if ep.Spec.SandboxID != sbx.ID {
				continue
			}
			affectedNets[ep.Spec.NetworkID] = struct{}{}
			if _, err := c.deps.Store.Delete(ctx, model.KindNetworkEndpoint, ep.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		for netID := range affectedNets {
			c.queue.Add("net:" + netID)
		}
		if sbx.HasFinalizer(model.FinalizerNetworkCleanup) {
			_, err := c.deps.Store.UpdateMeta(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(meta *model.ObjectMeta) error {
				meta.RemoveFinalizer(model.FinalizerNetworkCleanup)
				return nil
			})
			if err != nil && errors.Is(err, store.ErrConflict) {
				c.deps.RecordOCCConflict(model.KindSandbox)
			}
			return err
		}
		return nil
	}

	if len(sbx.Spec.Networks) > 0 {
		if !sbx.HasFinalizer(model.FinalizerNetworkCleanup) {
			if _, err := c.deps.Store.UpdateMeta(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(meta *model.ObjectMeta) error {
				meta.AddFinalizer(model.FinalizerNetworkCleanup)
				return nil
			}); err != nil {
				if errors.Is(err, store.ErrConflict) {
					c.deps.RecordOCCConflict(model.KindSandbox)
				}
				return err
			}
		}
		if sbx.Binding != nil && sbx.Binding.NodeID != "" {
			for _, ref := range sbx.Spec.Networks {
				if ref.NetworkID != "" {
					c.queue.Add("net:" + ref.NetworkID)
				}
			}
		}
	}

	return nil
}

func (c *Controller) isDuplicateVNI(ctx context.Context, excludeID string, vni uint32) (bool, error) {
	nets, _, err := store.ListTyped[model.Network](ctx, c.deps.Store, model.KindNetwork, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return false, err
	}
	for _, n := range nets {
		if n.ID == excludeID {
			continue
		}
		if n.Spec.VNI == vni {
			return true, nil
		}
	}
	return false, nil
}

func (c *Controller) allocateVNI(ctx context.Context, excludeID string) (uint32, error) {
	nets, _, err := store.ListTyped[model.Network](ctx, c.deps.Store, model.KindNetwork, store.ListFilter{
		IncludeDeleting: true,
	})
	if err != nil {
		return 0, err
	}
	used := make(map[uint32]struct{}, len(nets))
	for _, n := range nets {
		if n.ID == excludeID {
			continue
		}
		if n.Spec.VNI >= MinVNI && n.Spec.VNI <= MaxVNI {
			used[n.Spec.VNI] = struct{}{}
		}
	}
	for vni := MinVNI; vni <= MaxVNI; vni++ {
		if _, exists := used[vni]; !exists {
			return vni, nil
		}
	}
	return 0, errors.New("no available VNI in range 100..16777215")
}

func sandboxReferencesNetwork(sbx *model.Sandbox, networkID string) bool {
	_, ok := findNetworkRef(sbx, networkID)
	return ok
}

func findNetworkRef(sbx *model.Sandbox, networkID string) (model.SandboxNetworkRef, bool) {
	for _, ref := range sbx.Spec.Networks {
		if ref.NetworkID == networkID {
			return ref, true
		}
	}
	return model.SandboxNetworkRef{}, false
}

func firstUsableIP(prefix netip.Prefix) (netip.Addr, bool) {
	addr := prefix.Masked().Addr().Next()
	if !addr.IsValid() || !prefix.Contains(addr) {
		return netip.Addr{}, false
	}
	return addr, true
}

func allocateIP(prefix netip.Prefix, staticIP string, used map[netip.Addr]struct{}) (netip.Addr, error) {
	prefix = prefix.Masked()
	netAddr := prefix.Addr()
	bcast := broadcastAddr(prefix)

	if staticIP != "" {
		addr, err := netip.ParseAddr(staticIP)
		if err != nil {
			return netip.Addr{}, fmt.Errorf("invalid static IP %q: %w", staticIP, err)
		}
		if !prefix.Contains(addr) {
			return netip.Addr{}, fmt.Errorf("static IP %s is outside prefix %s", staticIP, prefix)
		}
		if addr == netAddr {
			return netip.Addr{}, fmt.Errorf("static IP %s cannot be the network address", staticIP)
		}
		if bcast.IsValid() && addr == bcast {
			return netip.Addr{}, fmt.Errorf("static IP %s cannot be the broadcast address", staticIP)
		}
		if _, taken := used[addr]; taken {
			return netip.Addr{}, fmt.Errorf("static IP %s is already allocated", staticIP)
		}
		return addr, nil
	}

	for addr := netAddr.Next(); addr.IsValid() && prefix.Contains(addr); addr = addr.Next() {
		if bcast.IsValid() && addr == bcast {
			break
		}
		if _, taken := used[addr]; !taken {
			return addr, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("no free IP addresses in %s", prefix)
}

func broadcastAddr(prefix netip.Prefix) netip.Addr {
	if !prefix.Addr().Is4() {
		return netip.Addr{}
	}
	b := prefix.Masked().Addr().As4()
	hostBits := 32 - prefix.Bits()
	for i := 0; i < hostBits; i++ {
		byteIdx := 3 - (i / 8)
		bitIdx := uint(i % 8)
		b[byteIdx] |= 1 << bitIdx
	}
	return netip.AddrFrom4(b)
}

func deterministicMAC(ip netip.Addr) string {
	if ip.Is4() {
		b := ip.As4()
		return fmt.Sprintf("02:42:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3])
	}
	h := fnv.New32a()
	_, _ = h.Write(ip.AsSlice())
	sum := h.Sum32()
	return fmt.Sprintf("02:42:%02x:%02x:%02x:%02x", byte(sum>>24), byte(sum>>16), byte(sum>>8), byte(sum))
}
