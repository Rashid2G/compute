package network

import (
	"errors"
	"fmt"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	// WireGuardInterfaceName is the canonical cross-node L3 WireGuard interface.
	WireGuardInterfaceName = "wg-compute"
	// WireGuardMTU is the WireGuard interface MTU leaving headroom for outer encapsulation.
	WireGuardMTU = 1420
	// WireGuardTCPMSS is the companion TCP MSS clamp value (MTU 1420 - 40 bytes IP/TCP).
	WireGuardTCPMSS = 1380
	// WireGuardDefaultListenPort is the default UDP listen port for wg-compute.
	WireGuardDefaultListenPort = 51820
)

// CommandRunner executes an external command (ip, wg) and returns any error.
type CommandRunner func(name string, args ...string) error

// WGPeer describes a remote worker node peer on wg-compute.
// AllowedIPs must contain strictly IPv4 /32 host routes (no L2/VXLAN/subnet routes).
type WGPeer struct {
	PublicKey           string   `json:"public_key"`
	Endpoint            string   `json:"endpoint,omitempty"`
	AllowedIPs          []string `json:"allowed_ips"`
	PersistentKeepalive int      `json:"persistent_keepalive,omitempty"`
}

// WireGuardConfig configures a WireGuardController.
type WireGuardConfig struct {
	InterfaceName  string
	ListenPort     int
	PrivateKeyPath string
	AddressCIDR    string
	MTU            int
}

func (c WireGuardConfig) withDefaults() WireGuardConfig {
	if c.InterfaceName == "" {
		c.InterfaceName = WireGuardInterfaceName
	}
	if c.ListenPort <= 0 {
		c.ListenPort = WireGuardDefaultListenPort
	}
	if c.MTU <= 0 {
		c.MTU = WireGuardMTU
	}
	return c
}

// WireGuardController manages the wg-compute L3 WireGuard interface, peers,
// and /32 kernel host routes via an injectable CommandRunner.
type WireGuardController struct {
	mu           sync.Mutex
	cfg          WireGuardConfig
	runner       CommandRunner
	activePeers  map[string]WGPeer
	activeRoutes map[string]struct{}
}

// NewWireGuardController creates a WireGuardController with defaults applied.
func NewWireGuardController(cfg WireGuardConfig, runner CommandRunner) *WireGuardController {
	if runner == nil {
		runner = func(name string, args ...string) error {
			return exec.Command(name, args...).Run()
		}
	}
	return &WireGuardController{
		cfg:          cfg.withDefaults(),
		runner:       runner,
		activePeers:  make(map[string]WGPeer),
		activeRoutes: make(map[string]struct{}),
	}
}

// InterfaceName returns the managed WireGuard interface name.
func (w *WireGuardController) InterfaceName() string {
	return w.cfg.InterfaceName
}

// MTU returns the configured interface MTU.
func (w *WireGuardController) MTU() int {
	return w.cfg.MTU
}

// ListenPort returns the configured WireGuard UDP listen port.
func (w *WireGuardController) ListenPort() int {
	return w.cfg.ListenPort
}

// EnsureInterface ensures wg-compute exists, sets MTU 1420, configures listen port
// (and optional private key file path), assigns an optional address, and brings it UP.
func (w *WireGuardController) EnsureInterface() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	iface := w.cfg.InterfaceName
	if err := w.runner("ip", "link", "show", "dev", iface); err != nil {
		if addErr := w.runner("ip", "link", "add", "dev", iface, "type", "wireguard"); addErr != nil {
			return fmt.Errorf("wireguard: failed to create interface %s: %w", iface, addErr)
		}
	}

	if err := w.runner("ip", "link", "set", "dev", iface, "mtu", strconv.Itoa(w.cfg.MTU)); err != nil {
		return fmt.Errorf("wireguard: failed to set MTU %d on %s: %w", w.cfg.MTU, iface, err)
	}

	if w.cfg.AddressCIDR != "" {
		if err := w.runner("ip", "addr", "replace", w.cfg.AddressCIDR, "dev", iface); err != nil {
			return fmt.Errorf("wireguard: failed to assign address %s to %s: %w", w.cfg.AddressCIDR, iface, err)
		}
	}

	wgArgs := []string{"set", iface, "listen-port", strconv.Itoa(w.cfg.ListenPort)}
	if w.cfg.PrivateKeyPath != "" {
		wgArgs = append(wgArgs, "private-key", w.cfg.PrivateKeyPath)
	}
	if err := w.runner("wg", wgArgs...); err != nil {
		return fmt.Errorf("wireguard: failed to configure %s: %w", iface, err)
	}

	if err := w.runner("ip", "link", "set", "dev", iface, "up"); err != nil {
		return fmt.Errorf("wireguard: failed to bring %s up: %w", iface, err)
	}

	return nil
}

// SyncPeers reconciles remote WireGuard peers and their IPv4 /32 kernel routes.
// Any previously installed peer or /32 route absent from peers is removed cleanly.
func (w *WireGuardController) SyncPeers(peers []WGPeer) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	desiredPeers := make(map[string]WGPeer, len(peers))
	desiredRoutes := make(map[string]struct{})

	for _, raw := range peers {
		norm, err := normalizeWGPeer(raw)
		if err != nil {
			return err
		}
		if _, dup := desiredPeers[norm.PublicKey]; dup {
			return fmt.Errorf("wireguard: duplicate peer public key %q", norm.PublicKey)
		}
		desiredPeers[norm.PublicKey] = norm
		for _, cidr := range norm.AllowedIPs {
			desiredRoutes[cidr] = struct{}{}
		}
	}

	iface := w.cfg.InterfaceName

	// 1. Remove stale peers.
	for pubKey := range w.activePeers {
		if _, keep := desiredPeers[pubKey]; !keep {
			if err := w.runner("wg", "set", iface, "peer", pubKey, "remove"); err != nil {
				return fmt.Errorf("wireguard: failed to remove peer %s: %w", pubKey, err)
			}
			delete(w.activePeers, pubKey)
		}
	}

	// 2. Add or update desired peers.
	for pubKey, peer := range desiredPeers {
		if prev, exists := w.activePeers[pubKey]; exists && peersEqual(prev, peer) {
			continue
		}
		args := []string{"set", iface, "peer", peer.PublicKey}
		if peer.Endpoint != "" {
			args = append(args, "endpoint", peer.Endpoint)
		}
		if peer.PersistentKeepalive > 0 {
			args = append(args, "persistent-keepalive", strconv.Itoa(peer.PersistentKeepalive))
		}
		args = append(args, "allowed-ips", strings.Join(peer.AllowedIPs, ","))
		if err := w.runner("wg", args...); err != nil {
			return fmt.Errorf("wireguard: failed to configure peer %s: %w", peer.PublicKey, err)
		}
		w.activePeers[pubKey] = peer
	}

	// 3. Install new /32 routes.
	for _, cidr := range sortedKeys(desiredRoutes) {
		if _, exists := w.activeRoutes[cidr]; exists {
			continue
		}
		if err := w.runner("ip", "route", "replace", cidr, "dev", iface); err != nil {
			return fmt.Errorf("wireguard: failed to install route %s dev %s: %w", cidr, iface, err)
		}
		w.activeRoutes[cidr] = struct{}{}
	}

	// 4. Prune stale /32 routes.
	for _, cidr := range sortedKeys(w.activeRoutes) {
		if _, keep := desiredRoutes[cidr]; keep {
			continue
		}
		if err := w.runner("ip", "route", "del", cidr, "dev", iface); err != nil {
			return fmt.Errorf("wireguard: failed to remove route %s dev %s: %w", cidr, iface, err)
		}
		delete(w.activeRoutes, cidr)
	}

	return nil
}

func normalizeWGPeer(raw WGPeer) (WGPeer, error) {
	pubKey := strings.TrimSpace(raw.PublicKey)
	if pubKey == "" {
		return WGPeer{}, errors.New("wireguard: peer public_key cannot be empty")
	}
	allowed := make([]string, 0, len(raw.AllowedIPs))
	seen := make(map[string]struct{}, len(raw.AllowedIPs))
	for _, rawCIDR := range raw.AllowedIPs {
		cidr, err := normalizeHostRoute32(rawCIDR)
		if err != nil {
			return WGPeer{}, fmt.Errorf("wireguard: peer %s invalid allowed IP %q: %w", pubKey, rawCIDR, err)
		}
		if _, ok := seen[cidr]; !ok {
			seen[cidr] = struct{}{}
			allowed = append(allowed, cidr)
		}
	}
	slices.Sort(allowed)
	return WGPeer{
		PublicKey:           pubKey,
		Endpoint:            strings.TrimSpace(raw.Endpoint),
		AllowedIPs:          allowed,
		PersistentKeepalive: raw.PersistentKeepalive,
	}, nil
}

func normalizeHostRoute32(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("empty address")
	}
	ip, ipNet, err := net.ParseCIDR(s)
	if err != nil {
		return "", err
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return "", errors.New("only IPv4 /32 host routes are supported")
	}
	ones, bits := ipNet.Mask.Size()
	if ones != 32 || bits != 32 {
		return "", fmt.Errorf("expected /32 host route, got /%d", ones)
	}
	return ip4.String() + "/32", nil
}

func peersEqual(a, b WGPeer) bool {
	return a.PublicKey == b.PublicKey &&
		a.Endpoint == b.Endpoint &&
		a.PersistentKeepalive == b.PersistentKeepalive &&
		slices.Equal(a.AllowedIPs, b.AllowedIPs)
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
