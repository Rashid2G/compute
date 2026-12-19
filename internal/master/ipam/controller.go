package ipam

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/Rashid2G/compute/internal/db"
)

const (
	// DefaultSupernet is the default IPv4 supernet from which /24 overlay networks are carved.
	// 10.64.0.0/10 provides 16,384 non-overlapping /24 subnets (10.64.0.0/24 .. 10.127.255.0/24).
	DefaultSupernet = "10.64.0.0/10"

	// DefaultSubnetPrefixBits is the prefix length carved automatically from the supernet.
	DefaultSubnetPrefixBits = 24

	// MinCustomPrefixBits and MaxCustomPrefixBits bound user-supplied IPv4 CIDRs.
	MinCustomPrefixBits = 16
	MaxCustomPrefixBits = 29

	// MinVNI and MaxVNI bound 24-bit VXLAN Network Identifiers.
	MinVNI = 1
	MaxVNI = 16777215

	// LegacyAccountNetworkName is the per-owner network name created for migrated account-mode VMs.
	LegacyAccountNetworkName = "legacy-account"

	maxMACRetries = 32
)

var (
	// ErrCIDROverlap is returned when a requested CIDR overlaps any existing network cluster-wide.
	ErrCIDROverlap = errors.New("network CIDR overlaps an existing network")

	// ErrSubnetExhausted is returned when a network has no remaining usable host IPs.
	ErrSubnetExhausted = errors.New("network subnet exhausted")

	// ErrNetworkInUse is returned when attempting to delete a network with active IP allocations without force.
	ErrNetworkInUse = errors.New("network has active IP allocations")

	// ErrNetworkNotFound is returned when the referenced network does not exist.
	ErrNetworkNotFound = errors.New("network not found")

	// ErrSupernetExhausted is returned when no free /24 block remains in the cluster supernet.
	ErrSupernetExhausted = errors.New("cluster IPAM supernet exhausted")

	// ErrVNIExhausted is returned when all VXLAN Network Identifiers are allocated.
	ErrVNIExhausted = errors.New("VNI space exhausted")

	networkNameRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

// CreateNetworkRequest defines parameters for creating an isolated virtual network.
type CreateNetworkRequest struct {
	OwnerID    string `json:"owner_id"`
	Name       string `json:"name"`
	CIDR       string `json:"cidr,omitempty"`
	EgressMode string `json:"egress_mode,omitempty"`
	DNSEnabled bool   `json:"dns_enabled,omitempty"`
}

// Controller manages cluster-wide non-overlapping IPAM allocations and VNI-salted MAC assignment.
type Controller struct {
	store    *db.Store
	supernet netip.Prefix
	mu       sync.Mutex
}

// NewController constructs an IPAM Controller using DefaultSupernet.
func NewController(store *db.Store) *Controller {
	supernet := netip.MustParsePrefix(DefaultSupernet).Masked()
	return &Controller{
		store:    store,
		supernet: supernet,
	}
}

// NewControllerWithSupernet constructs an IPAM Controller with a custom IPv4 supernet CIDR.
func NewControllerWithSupernet(store *db.Store, supernetCIDR string) (*Controller, error) {
	prefix, err := parseIPv4Prefix(strings.TrimSpace(supernetCIDR))
	if err != nil {
		return nil, fmt.Errorf("invalid supernet CIDR %q: %w", supernetCIDR, err)
	}
	if prefix.Bits() > DefaultSubnetPrefixBits {
		return nil, fmt.Errorf("supernet CIDR %q must be /%d or larger", supernetCIDR, DefaultSubnetPrefixBits)
	}
	return &Controller{
		store:    store,
		supernet: prefix.Masked(),
	}, nil
}

// CreateNetwork validates parameters, allocates a non-overlapping CIDR and unique VNI,
// and persists the network record.
func (c *Controller) CreateNetwork(ctx context.Context, req CreateNetworkRequest) (*db.Network, error) {
	if c.store == nil {
		return nil, errors.New("ipam controller store is nil")
	}

	name := strings.TrimSpace(req.Name)
	if !networkNameRegexp.MatchString(name) {
		return nil, fmt.Errorf("invalid network name %q: must match ^[a-z0-9][a-z0-9-]{0,62}$", req.Name)
	}

	egressMode, err := normalizeEgressMode(req.EgressMode)
	if err != nil {
		return nil, err
	}
	ownerID := strings.TrimSpace(req.OwnerID)

	c.mu.Lock()
	defer c.mu.Unlock()

	existing, err := c.store.ListAllNetworks(ctx)
	if err != nil {
		return nil, fmt.Errorf("list existing networks: %w", err)
	}

	existingPrefixes := make([]netip.Prefix, 0, len(existing))
	usedVNIs := make(map[int]struct{}, len(existing))
	for _, n := range existing {
		if n.OwnerID == ownerID && n.Name == name {
			return nil, fmt.Errorf("network %q already exists for owner %q", name, ownerID)
		}
		usedVNIs[n.VNI] = struct{}{}
		if p, parseErr := parseIPv4Prefix(n.CIDR); parseErr == nil {
			existingPrefixes = append(existingPrefixes, p.Masked())
		}
	}

	var chosen netip.Prefix
	if rawCIDR := strings.TrimSpace(req.CIDR); rawCIDR != "" {
		p, err := parseIPv4Prefix(rawCIDR)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", rawCIDR, err)
		}
		if p.Bits() < MinCustomPrefixBits || p.Bits() > MaxCustomPrefixBits {
			return nil, fmt.Errorf("invalid CIDR prefix length /%d: must be between /%d and /%d", p.Bits(), MinCustomPrefixBits, MaxCustomPrefixBits)
		}
		chosen = p.Masked()
		for i, ep := range existingPrefixes {
			if chosen.Overlaps(ep) {
				return nil, fmt.Errorf("%w: %s overlaps %s (%s)", ErrCIDROverlap, chosen, existing[i].Name, ep)
			}
		}
	} else {
		p, err := c.carveNextSubnet(existingPrefixes)
		if err != nil {
			return nil, err
		}
		chosen = p
	}

	vni, err := allocateVNI(usedVNIs)
	if err != nil {
		return nil, err
	}

	gatewayIP := chosen.Addr().Next().String()
	net := &db.Network{
		OwnerID:    ownerID,
		Name:       name,
		CIDR:       chosen.String(),
		GatewayIP:  gatewayIP,
		VNI:        vni,
		EgressMode: egressMode,
		DNSEnabled: req.DNSEnabled,
	}
	if err := c.store.CreateNetwork(ctx, net); err != nil {
		return nil, fmt.Errorf("persist network: %w", err)
	}
	return net, nil
}

// AllocateIP idempotently assigns the next unused host IP and a VNI-salted CSPRNG MAC
// to vmID within networkID.
func (c *Controller) AllocateIP(ctx context.Context, networkID, vmID, nodeID string) (*db.NetworkIPAllocation, error) {
	if c.store == nil {
		return nil, errors.New("ipam controller store is nil")
	}
	networkID = strings.TrimSpace(networkID)
	vmID = strings.TrimSpace(vmID)
	nodeID = strings.TrimSpace(nodeID)
	if networkID == "" {
		return nil, errors.New("network_id is required")
	}
	if vmID == "" {
		return nil, errors.New("vm_id is required")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, err := c.store.GetNetworkIPAllocationByVM(ctx, vmID); err != nil {
		return nil, fmt.Errorf("lookup existing IP allocation: %w", err)
	} else if existing != nil {
		if existing.NetworkID == networkID {
			return existing, nil
		}
		return nil, fmt.Errorf("vm %q already has an IP allocation on network %q", vmID, existing.NetworkID)
	}

	net, err := c.store.GetNetworkByID(ctx, networkID)
	if err != nil {
		return nil, fmt.Errorf("get network %q: %w", networkID, err)
	}
	if net == nil {
		return nil, fmt.Errorf("%w: %s", ErrNetworkNotFound, networkID)
	}

	prefix, err := parseIPv4Prefix(net.CIDR)
	if err != nil {
		return nil, fmt.Errorf("invalid stored CIDR %q for network %q: %w", net.CIDR, net.ID, err)
	}
	prefix = prefix.Masked()

	allAllocs, err := c.store.ListAllNetworkIPAllocations(ctx)
	if err != nil {
		return nil, fmt.Errorf("list network IP allocations: %w", err)
	}

	usedIPs := make(map[netip.Addr]struct{})
	usedMACs := make(map[string]struct{}, len(allAllocs))
	for _, a := range allAllocs {
		if a.MAC != "" {
			usedMACs[strings.ToLower(a.MAC)] = struct{}{}
		}
		if a.NetworkID == net.ID {
			if addr, parseErr := netip.ParseAddr(strings.TrimSpace(a.IP)); parseErr == nil && addr.Is4() {
				usedIPs[addr] = struct{}{}
			}
		}
	}

	gwAddr := prefix.Addr().Next()
	if net.GatewayIP != "" {
		if parsedGW, parseErr := netip.ParseAddr(strings.TrimSpace(net.GatewayIP)); parseErr == nil && parsedGW.Is4() {
			gwAddr = parsedGW
		}
	}

	chosenIP, err := pickNextHostIP(prefix, gwAddr, usedIPs)
	if err != nil {
		return nil, err
	}

	mac, err := generateVNISaltedMAC(net.VNI, usedMACs)
	if err != nil {
		return nil, err
	}

	alloc := &db.NetworkIPAllocation{
		NetworkID: net.ID,
		IP:        chosenIP.String(),
		VMID:      vmID,
		MAC:       mac,
		NodeID:    nodeID,
	}
	if err := c.store.AllocateNetworkIP(ctx, alloc); err != nil {
		return nil, fmt.Errorf("persist IP allocation: %w", err)
	}
	return alloc, nil
}

// ReleaseIP frees any network IP allocation owned by vmID.
func (c *Controller) ReleaseIP(ctx context.Context, vmID string) error {
	if c.store == nil {
		return errors.New("ipam controller store is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.store.ReleaseNetworkIPByVM(ctx, strings.TrimSpace(vmID))
}

// GetNetwork retrieves a network by ID or name scoped to ownerID (if non-empty).
func (c *Controller) GetNetwork(ctx context.Context, ownerID, idOrName string) (*db.Network, error) {
	if c.store == nil {
		return nil, errors.New("ipam controller store is nil")
	}
	return c.store.GetNetwork(ctx, strings.TrimSpace(ownerID), strings.TrimSpace(idOrName))
}

// ListNetworks lists networks for ownerID, or all networks if ownerID is empty.
func (c *Controller) ListNetworks(ctx context.Context, ownerID string) ([]*db.Network, error) {
	if c.store == nil {
		return nil, errors.New("ipam controller store is nil")
	}
	return c.store.ListNetworks(ctx, strings.TrimSpace(ownerID))
}

// DeleteNetwork removes a network by ID or name scoped to ownerID.
// Unless force is true, deletion is refused with ErrNetworkInUse when active allocations exist.
func (c *Controller) DeleteNetwork(ctx context.Context, ownerID, idOrName string, force bool) error {
	if c.store == nil {
		return errors.New("ipam controller store is nil")
	}
	ownerID = strings.TrimSpace(ownerID)
	idOrName = strings.TrimSpace(idOrName)

	c.mu.Lock()
	defer c.mu.Unlock()

	net, err := c.store.GetNetwork(ctx, ownerID, idOrName)
	if err != nil {
		return fmt.Errorf("lookup network %q: %w", idOrName, err)
	}
	if net == nil {
		return fmt.Errorf("%w: %s", ErrNetworkNotFound, idOrName)
	}

	if !force {
		allocs, err := c.store.ListNetworkIPAllocations(ctx, net.ID)
		if err != nil {
			return fmt.Errorf("check active allocations for network %q: %w", net.ID, err)
		}
		if len(allocs) > 0 {
			return fmt.Errorf("%w: network %s has %d active allocation(s)", ErrNetworkInUse, net.ID, len(allocs))
		}
	}

	return c.store.DeleteNetwork(ctx, ownerID, net.ID)
}

// ListAllocations returns all IP allocations belonging to networkID.
func (c *Controller) ListAllocations(ctx context.Context, networkID string) ([]*db.NetworkIPAllocation, error) {
	if c.store == nil {
		return nil, errors.New("ipam controller store is nil")
	}
	return c.store.ListNetworkIPAllocations(ctx, strings.TrimSpace(networkID))
}

// PinnedNodeForNetwork returns the node ID currently hosting active allocations for networkID,
// or an empty string if no allocation is pinned to a node.
func (c *Controller) PinnedNodeForNetwork(ctx context.Context, networkID string) (string, error) {
	if c.store == nil {
		return "", errors.New("ipam controller store is nil")
	}
	allocs, err := c.store.ListNetworkIPAllocations(ctx, strings.TrimSpace(networkID))
	if err != nil {
		return "", fmt.Errorf("list allocations for network %q: %w", networkID, err)
	}

	counts := make(map[string]int)
	for _, a := range allocs {
		nodeID := strings.TrimSpace(a.NodeID)
		if nodeID == "" {
			continue
		}
		counts[nodeID]++
	}
	if len(counts) == 0 {
		return "", nil
	}

	bestNode := ""
	bestCount := -1
	for nodeID, cnt := range counts {
		if cnt > bestCount || (cnt == bestCount && nodeID < bestNode) {
			bestNode = nodeID
			bestCount = cnt
		}
	}
	return bestNode, nil
}

// BuildDNSRecords returns the network name and a sandbox_name -> IP map for all active
// allocations in networkID.
func (c *Controller) BuildDNSRecords(ctx context.Context, networkID string) (string, map[string]string, error) {
	if c.store == nil {
		return "", nil, errors.New("ipam controller store is nil")
	}
	networkID = strings.TrimSpace(networkID)

	net, err := c.store.GetNetworkByID(ctx, networkID)
	if err != nil {
		return "", nil, fmt.Errorf("get network %q: %w", networkID, err)
	}
	if net == nil {
		return "", nil, fmt.Errorf("%w: %s", ErrNetworkNotFound, networkID)
	}

	allocs, err := c.store.ListNetworkIPAllocations(ctx, net.ID)
	if err != nil {
		return "", nil, fmt.Errorf("list allocations for network %q: %w", net.ID, err)
	}

	records := make(map[string]string, len(allocs))
	for _, a := range allocs {
		if a.IP == "" || a.VMID == "" {
			continue
		}
		vm, err := c.store.GetVM(ctx, a.VMID)
		if err != nil {
			return "", nil, fmt.Errorf("lookup VM %q: %w", a.VMID, err)
		}
		if vm == nil || strings.TrimSpace(vm.Name) == "" {
			continue
		}
		records[vm.Name] = a.IP
	}
	return net.Name, records, nil
}

// MigrateLegacyAccountVMs finds existing VMs configured with network_isolation='account'
// and an empty network_id, creates (or reuses) a per-owner "legacy-account" network, and
// attaches those VMs to it without modifying their existing IP/MAC assignments.
func (c *Controller) MigrateLegacyAccountVMs(ctx context.Context) (int, error) {
	if c.store == nil {
		return 0, errors.New("ipam controller store is nil")
	}

	vms, err := c.store.ListVMs(ctx)
	if err != nil {
		return 0, fmt.Errorf("list VMs for legacy account migration: %w", err)
	}

	byOwner := make(map[string][]*db.VM)
	for _, vm := range vms {
		if vm == nil {
			continue
		}
		if vm.NetworkIsolation != db.NetworkIsolationAccount {
			continue
		}
		if strings.TrimSpace(vm.NetworkID) != "" {
			continue
		}
		ownerID := strings.TrimSpace(vm.OwnerID)
		if ownerID == "" {
			ownerID = "default"
		}
		byOwner[ownerID] = append(byOwner[ownerID], vm)
	}
	if len(byOwner) == 0 {
		return 0, nil
	}

	owners := make([]string, 0, len(byOwner))
	for ownerID := range byOwner {
		owners = append(owners, ownerID)
	}
	sort.Strings(owners)

	migrated := 0
	for _, ownerID := range owners {
		net, err := c.GetNetwork(ctx, ownerID, LegacyAccountNetworkName)
		if err != nil {
			return migrated, fmt.Errorf("lookup legacy-account network for owner %q: %w", ownerID, err)
		}
		if net == nil {
			net, err = c.CreateNetwork(ctx, CreateNetworkRequest{
				OwnerID:    ownerID,
				Name:       LegacyAccountNetworkName,
				EgressMode: "nat",
				DNSEnabled: true,
			})
			if err != nil {
				return migrated, fmt.Errorf("create legacy-account network for owner %q: %w", ownerID, err)
			}
		}

		for _, vm := range byOwner[ownerID] {
			vmKey := strings.TrimSpace(vm.InternalID)
			if vmKey == "" {
				vmKey = strings.TrimSpace(vm.ID)
			}
			if vmKey == "" {
				continue
			}
			if err := c.store.UpdateVMNetworkID(ctx, vmKey, net.ID); err != nil {
				return migrated, fmt.Errorf("attach VM %q to network %q: %w", vmKey, net.ID, err)
			}
			migrated++
		}
	}
	return migrated, nil
}

func (c *Controller) carveNextSubnet(existing []netip.Prefix) (netip.Prefix, error) {
	base := c.supernet.Addr()
	step := uint32(1) << (32 - DefaultSubnetPrefixBits) // 256 addresses per /24

	for offset := uint64(0); ; offset += uint64(step) {
		if offset > math.MaxUint32 {
			break
		}
		addr, ok := nextAddrByOffset(base, uint32(offset))
		if !ok || !c.supernet.Contains(addr) {
			break
		}
		candidate := netip.PrefixFrom(addr, DefaultSubnetPrefixBits).Masked()
		if !c.supernet.Contains(lastAddr(candidate)) {
			break
		}
		overlaps := false
		for _, ep := range existing {
			if candidate.Overlaps(ep) {
				overlaps = true
				break
			}
		}
		if !overlaps {
			return candidate, nil
		}
	}
	return netip.Prefix{}, ErrSupernetExhausted
}

func allocateVNI(used map[int]struct{}) (int, error) {
	for vni := MinVNI; vni <= MaxVNI; vni++ {
		if _, exists := used[vni]; !exists {
			return vni, nil
		}
	}
	return 0, ErrVNIExhausted
}

func pickNextHostIP(prefix netip.Prefix, gwAddr netip.Addr, used map[netip.Addr]struct{}) (netip.Addr, error) {
	netAddr := prefix.Addr()
	bcastAddr := lastAddr(prefix)
	for ip := netAddr.Next(); ip.IsValid() && prefix.Contains(ip) && ip != bcastAddr; ip = ip.Next() {
		if ip == gwAddr {
			continue
		}
		if _, taken := used[ip]; taken {
			continue
		}
		return ip, nil
	}
	return netip.Addr{}, fmt.Errorf("%w: %s", ErrSubnetExhausted, prefix)
}

func generateVNISaltedMAC(vni int, used map[string]struct{}) (string, error) {
	var b [6]byte
	b[0] = 0x02 // locally administered, unicast
	b[1] = byte((vni >> 8) & 0xff)
	b[2] = byte(vni & 0xff)

	for attempt := 0; attempt < maxMACRetries; attempt++ {
		if _, err := rand.Read(b[3:6]); err != nil {
			return "", fmt.Errorf("generate random MAC suffix: %w", err)
		}
		mac := fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4], b[5])
		if _, exists := used[mac]; !exists {
			return mac, nil
		}
	}
	return "", fmt.Errorf("failed to generate unique MAC for VNI %d after %d attempts", vni, maxMACRetries)
}

func normalizeEgressMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "nat":
		return "nat", nil
	case "none":
		return "none", nil
	default:
		return "", fmt.Errorf("invalid egress_mode %q: expected %q or %q", mode, "nat", "none")
	}
}

func parseIPv4Prefix(raw string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(raw)
	if err != nil {
		return netip.Prefix{}, err
	}
	if !p.Addr().Is4() {
		return netip.Prefix{}, errors.New("only IPv4 CIDRs are supported")
	}
	return p, nil
}

func nextAddrByOffset(addr netip.Addr, offset uint32) (netip.Addr, bool) {
	raw := addr.As4()
	sum := uint64(binary.BigEndian.Uint32(raw[:])) + uint64(offset)
	if sum > math.MaxUint32 {
		return netip.Addr{}, false
	}
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], uint32(sum))
	return netip.AddrFrom4(out), true
}

func lastAddr(prefix netip.Prefix) netip.Addr {
	p := prefix.Masked()
	raw := p.Addr().As4()
	v := binary.BigEndian.Uint32(raw[:])
	hostBits := 32 - p.Bits()
	mask := uint32((uint64(1) << hostBits) - 1)
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], v|mask)
	return netip.AddrFrom4(out)
}
