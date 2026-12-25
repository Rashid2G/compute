package cni

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/Rashid2G/compute/pkg/model"
)

// LocalEndpointAttachment provides node-local runtime attachment details for a
// sandbox bound to this node.
type LocalEndpointAttachment struct {
	SandboxID   string
	SandboxName string
	NetworkID   string
	Runtime     model.RuntimeKind
	NetnsPID    int // required for model.RuntimePodman
	IP          string
	MAC         string
	Gateway     string
	MTU         int
}

// DesiredState is the complete node-scoped networking state reconciled by Manager.
type DesiredState struct {
	NodeID          string
	HostUplinkIface string
	Networks        []model.Network
	Endpoints       []model.NetworkEndpoint
	LocalEndpoints  []LocalEndpointAttachment
	PortForwards    []model.PortForward
	WireGuardPeers  []WireGuardPeer
	DNSRecords      map[string][]DNSRecord // networkID -> local + remote peer DNS records
}

// ManagerConfig configures a CNI Manager.
type ManagerConfig struct {
	StateDir            string
	NodeID              string
	Netlink             NetlinkClient
	Firewall            Firewall
	WireGuard           *WireGuardManager
	WireGuardBackend    WireGuardBackend
	WireGuardListenPort int
	DisableWireGuard    bool
	BridgeDNS           *BridgeDNSManager
	DisableDNS          bool
	FlushOnClose        bool
	DNSUpstreams        []string
	DNSPort             int
	DNSEphemeral        bool
}

// Manager coordinates netlink bridges/TAPs/veths, atomic nftables policy,
// WireGuard mesh peering, and scoped per-bridge DNS responders.
type Manager struct {
	mu           sync.Mutex
	netlink      NetlinkClient
	firewall     Firewall
	wireguard    *WireGuardManager
	bridgeDNS    *BridgeDNSManager
	disableDNS   bool
	flushOnClose bool

	managedBridges map[uint32]string // vni -> bridgeName
	managedIfaces  map[string]string // sandboxID -> hostInterface (cmptap-* or cmpveth-*)
}

// NewManager constructs a CNI Manager with sensible defaults for any nil components.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	nl := cfg.Netlink
	if nl == nil {
		nl = NewNetlinkClient()
	}
	fw := cfg.Firewall
	if fw == nil {
		var err error
		fw, err = NewFirewall()
		if err != nil {
			return nil, err
		}
	}
	wgMgr := cfg.WireGuard
	if wgMgr == nil && !cfg.DisableWireGuard && (runtime.GOOS == "linux" || cfg.WireGuardBackend != nil) &&
		(strings.TrimSpace(cfg.StateDir) != "" || strings.TrimSpace(cfg.NodeID) != "") {
		var keyPath string
		if strings.TrimSpace(cfg.StateDir) != "" {
			keyPath = filepath.Join(strings.TrimSpace(cfg.StateDir), "wireguard.key")
		}
		privKey, _, err := LoadOrGenerateWireGuardKey(keyPath)
		if err != nil {
			return nil, err
		}
		wgMgr, err = NewWireGuardManager(WireGuardConfig{
			AddressCIDR: WireGuardMeshIP(cfg.NodeID),
			ListenPort:  cfg.WireGuardListenPort,
			PrivateKey:  privKey,
		}, cfg.WireGuardBackend)
		if err != nil {
			return nil, err
		}
	}
	dnsMgr := cfg.BridgeDNS
	if dnsMgr == nil && !cfg.DisableDNS {
		dnsMgr = NewBridgeDNSManager(cfg.DNSPort, cfg.DNSEphemeral, cfg.DNSUpstreams)
	}
	return &Manager{
		netlink:        nl,
		firewall:       fw,
		wireguard:      wgMgr,
		bridgeDNS:      dnsMgr,
		disableDNS:     cfg.DisableDNS,
		flushOnClose:   cfg.FlushOnClose,
		managedBridges: make(map[uint32]string),
		managedIfaces:  make(map[string]string),
	}, nil
}

// Reconcile converges host bridges, sandbox TAP/veth attachments, WireGuard mesh,
// atomic nftables ruleset, and per-bridge DNS responders to match desired.
func (m *Manager) Reconcile(ctx context.Context, desired DesiredState) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	netByID := make(map[string]model.Network, len(desired.Networks))
	desiredVNIs := make(map[uint32]struct{}, len(desired.Networks))
	netPolicies := make([]NetworkPolicy, 0, len(desired.Networks))
	dnsDesired := make([]BridgeDNSDesired, 0, len(desired.Networks))

	// 1. Ensure bridges for all desired networks.
	for _, nw := range desired.Networks {
		if err := ctx.Err(); err != nil {
			return err
		}
		netByID[nw.ID] = nw
		desiredVNIs[nw.Spec.VNI] = struct{}{}

		gwIP, gwCIDR, err := deriveGateway(nw.Spec.CIDR, nw.Spec.Gateway)
		if err != nil {
			return fmt.Errorf("cni: network %s gateway: %w", nw.ID, err)
		}
		brName, err := m.netlink.EnsureBridge(nw.Spec.VNI, gwCIDR, nw.Spec.MTU)
		if err != nil {
			return fmt.Errorf("cni: ensure bridge for network %s: %w", nw.ID, err)
		}
		m.managedBridges[nw.Spec.VNI] = brName

		netPolicies = append(netPolicies, NetworkPolicy{
			NetworkID:    nw.ID,
			VNI:          nw.Spec.VNI,
			BridgeName:   brName,
			CIDR:         nw.Spec.CIDR,
			GatewayIP:    gwIP,
			Mode:         nw.Spec.Mode,
			EgressPolicy: nw.Spec.EgressPolicy,
		})

		if !m.disableDNS && m.bridgeDNS != nil && gwIP != "" {
			dnsDesired = append(dnsDesired, BridgeDNSDesired{
				BridgeName:    brName,
				NetworkName:   nw.Name,
				GatewayIP:     gwIP,
				DNSZone:       nw.Spec.DNSZone,
				AllowInternet: nw.Spec.EgressPolicy.AllowInternet,
				Records:       desired.DNSRecords[nw.ID],
			})
		}
	}

	// 2. Ensure local TAP / veth interfaces for local sandbox attachments.
	endpointBySandbox := make(map[string]model.NetworkEndpoint, len(desired.Endpoints))
	for _, ep := range desired.Endpoints {
		endpointBySandbox[ep.Spec.SandboxID] = ep
	}

	desiredLocalSandboxes := make(map[string]struct{}, len(desired.LocalEndpoints))
	epPolicies := make([]EndpointPolicy, 0, len(desired.LocalEndpoints))

	for _, att := range desired.LocalEndpoints {
		if err := ctx.Err(); err != nil {
			return err
		}
		nw, ok := netByID[att.NetworkID]
		if !ok {
			return fmt.Errorf("cni: local endpoint sandbox %s references unknown network %s", att.SandboxID, att.NetworkID)
		}
		brName := m.managedBridges[nw.Spec.VNI]
		mtu := att.MTU
		if mtu <= 0 {
			mtu = nw.Spec.MTU
		}

		var hostIf string
		var err error
		switch att.Runtime {
		case model.RuntimePodman:
			if att.NetnsPID <= 0 {
				// Podman container has not started yet; defer veth attachment until CRI starts it.
				continue
			}
			ipCIDR := formatIPWithMask(att.IP, nw.Spec.CIDR)
			gw := att.Gateway
			if gw == "" {
				gw, _, _ = deriveGateway(nw.Spec.CIDR, nw.Spec.Gateway)
			}
			hostIf, err = m.netlink.EnsureVethPair(att.SandboxID, brName, att.NetnsPID, ipCIDR, gw, att.MAC, mtu)
		default:
			// Firecracker & QEMU share identical TAP attachment onto cmpbr-<vni>.
			hostIf, err = m.netlink.EnsureTAP(att.SandboxID, brName, mtu)
		}
		if err != nil {
			return fmt.Errorf("cni: attach sandbox %s (%s): %w", att.SandboxID, att.Runtime, err)
		}
		desiredLocalSandboxes[att.SandboxID] = struct{}{}
		m.managedIfaces[att.SandboxID] = hostIf

		epPolicies = append(epPolicies, EndpointPolicy{
			SandboxID:  att.SandboxID,
			NetworkID:  att.NetworkID,
			BridgeName: brName,
			IfName:     hostIf,
			IP:         att.IP,
			MAC:        att.MAC,
			Runtime:    att.Runtime,
		})
	}

	// Prune stale local sandbox interfaces no longer in desired state.
	for sbID, iface := range m.managedIfaces {
		if _, keep := desiredLocalSandboxes[sbID]; !keep {
			if err := m.netlink.DeleteInterface(iface); err != nil {
				return fmt.Errorf("cni: remove stale interface %s: %w", iface, err)
			}
			delete(m.managedIfaces, sbID)
		}
	}

	// Prune stale bridges no longer in desired networks.
	for vni := range m.managedBridges {
		if _, keep := desiredVNIs[vni]; !keep {
			if err := m.netlink.DeleteBridge(vni); err != nil {
				return fmt.Errorf("cni: remove stale bridge for VNI %d: %w", vni, err)
			}
			delete(m.managedBridges, vni)
		}
	}

	// 3. Reconcile WireGuard mesh if configured (bring up wg-compute even with 0 peers).
	wgIface := WireGuardInterfaceName
	if m.wireguard != nil {
		wgIface = m.wireguard.InterfaceName()
		if err := m.wireguard.EnsureInterface(); err != nil {
			return err
		}
		if err := m.wireguard.ReconcilePeers(desired.WireGuardPeers); err != nil {
			return err
		}
	}

	// 4. Compile & apply atomic nftables PolicyState.
	pfPolicies := make([]PortForwardPolicy, 0, len(desired.PortForwards))
	for _, pf := range desired.PortForwards {
		ep, ok := endpointBySandbox[pf.Spec.SandboxID]
		if !ok || strings.TrimSpace(ep.Spec.IP) == "" {
			continue
		}
		pfPolicies = append(pfPolicies, PortForwardPolicy{
			ID:         pf.ID,
			Protocol:   pf.Spec.Protocol,
			ListenPort: pf.Spec.ListenPort,
			EndpointIP: ep.Spec.IP,
			TargetPort: pf.Spec.TargetPort,
			Public:     pf.Spec.Public,
		})
	}

	policyState := PolicyState{
		Endpoints:       epPolicies,
		Networks:        netPolicies,
		PortForwards:    pfPolicies,
		HostUplinkIface: desired.HostUplinkIface,
		WireGuardIface:  wgIface,
	}
	if err := m.firewall.Apply(policyState); err != nil {
		return err
	}

	// 5. Reconcile scoped per-bridge DNS servers.
	if !m.disableDNS && m.bridgeDNS != nil {
		if err := m.bridgeDNS.Reconcile(dnsDesired); err != nil {
			return err
		}
	}

	return nil
}

// HostInterface returns the reconciled host interface name (cmptap-* or cmpveth-*)
// for sandboxID, if currently managed.
func (m *Manager) HostInterface(sandboxID string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name, ok := m.managedIfaces[sandboxID]
	return name, ok
}

// WireGuardPublicKey returns this node's base64-encoded WireGuard public key,
// or an empty string if WireGuard is not configured.
func (m *Manager) WireGuardPublicKey() string {
	if m == nil || m.wireguard == nil {
		return ""
	}
	return m.wireguard.PublicKey()
}

// WireGuardMeshCIDR returns this node's configured WireGuard mesh CIDR,
// or an empty string if WireGuard is not configured.
func (m *Manager) WireGuardMeshCIDR() string {
	if m == nil || m.wireguard == nil {
		return ""
	}
	return m.wireguard.AddressCIDR()
}

// Close stops all BridgeDNS responders, closes WireGuard route state, and
// optionally flushes Compute's nftables tables.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	var firstErr error
	if m.bridgeDNS != nil {
		if err := m.bridgeDNS.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if m.wireguard != nil {
		if err := m.wireguard.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if m.flushOnClose && m.firewall != nil {
		if err := m.firewall.FlushTable(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func deriveGateway(cidr, explicitGW string) (gwIP, gwCIDR string, err error) {
	cidr = strings.TrimSpace(cidr)
	explicitGW = strings.TrimSpace(explicitGW)
	if cidr == "" {
		return explicitGW, "", nil
	}
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return "", "", fmt.Errorf("invalid CIDR %q: %w", cidr, err)
	}
	ones, _ := ipNet.Mask.Size()
	if explicitGW != "" {
		ip4 := net.ParseIP(explicitGW).To4()
		if ip4 == nil {
			return "", "", fmt.Errorf("invalid gateway IPv4 %q", explicitGW)
		}
		return ip4.String(), fmt.Sprintf("%s/%d", ip4.String(), ones), nil
	}
	ip4 := ipNet.IP.To4()
	if ip4 == nil {
		return "", "", fmt.Errorf("CIDR %q is not IPv4", cidr)
	}
	gw := make(net.IP, 4)
	copy(gw, ip4)
	gw[3]++
	return gw.String(), fmt.Sprintf("%s/%d", gw.String(), ones), nil
}

func formatIPWithMask(ipStr, networkCIDR string) string {
	ipStr = strings.TrimSpace(ipStr)
	if strings.Contains(ipStr, "/") {
		return ipStr
	}
	if _, ipNet, err := net.ParseCIDR(strings.TrimSpace(networkCIDR)); err == nil {
		ones, _ := ipNet.Mask.Size()
		return fmt.Sprintf("%s/%d", ipStr, ones)
	}
	return ipStr + "/24"
}
