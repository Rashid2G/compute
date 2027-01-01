package cni

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/curve25519"
)

const (
	// WireGuardInterfaceName is the canonical cross-node mesh WireGuard interface.
	WireGuardInterfaceName = "wg-compute"
	// WireGuardDefaultMeshCIDR is the default mesh subnet CIDR.
	WireGuardDefaultMeshCIDR = "10.244.0.1/16"
	// WireGuardDefaultMTU leaves headroom for WireGuard UDP encapsulation.
	WireGuardDefaultMTU = 1420
	// WireGuardDefaultTCPMSS is the companion TCP MSS clamp value (1420 - 40).
	WireGuardDefaultTCPMSS uint16 = 1380
	// WireGuardDefaultListenPort is the default UDP listen port for wg-compute.
	WireGuardDefaultListenPort = 51820
	// WireGuardDefaultKeepalive maintains NAT traversal mappings for personal/laptop nodes.
	WireGuardDefaultKeepalive = 25 * time.Second
)

// WireGuardPeer describes a remote Compute node peer on wg-compute.
type WireGuardPeer struct {
	NodeID              string        `json:"node_id,omitempty"`
	PublicKey           string        `json:"public_key"`
	Endpoint            string        `json:"endpoint,omitempty"`
	AllowedIPs          []string      `json:"allowed_ips"`
	PersistentKeepalive time.Duration `json:"persistent_keepalive,omitempty"`
}

// WireGuardConfig configures a WireGuardManager.
type WireGuardConfig struct {
	InterfaceName    string
	AddressCIDR      string
	ListenPort       int
	PrivateKey       string // Base64-encoded 32-byte Curve25519 private key
	MTU              int
	DefaultKeepalive time.Duration
}

func (c WireGuardConfig) withDefaults() WireGuardConfig {
	if strings.TrimSpace(c.InterfaceName) == "" {
		c.InterfaceName = WireGuardInterfaceName
	}
	if strings.TrimSpace(c.AddressCIDR) == "" {
		c.AddressCIDR = WireGuardDefaultMeshCIDR
	}
	if c.ListenPort <= 0 {
		c.ListenPort = WireGuardDefaultListenPort
	}
	if c.MTU <= 0 {
		c.MTU = WireGuardDefaultMTU
	}
	if c.DefaultKeepalive <= 0 {
		c.DefaultKeepalive = WireGuardDefaultKeepalive
	}
	return c
}

// WireGuardBackend abstracts kernel WireGuard link, peer, and route operations.
type WireGuardBackend interface {
	EnsureDevice(cfg WireGuardConfig) error
	UpsertPeer(iface string, peer WireGuardPeer) error
	RemovePeer(iface, publicKey string) error
	ReplaceRoute(iface, cidr string) error
	DeleteRoute(iface, cidr string) error
	DeleteDevice(iface string) error
}

// GenerateWireGuardKeyPair generates a Curve25519 WireGuard keypair in pure Go
// using crypto/rand and RFC 7748 key clamping (zero external CLI calls).
func GenerateWireGuardKeyPair() (privateKey, publicKey string, err error) {
	var priv [32]byte
	if _, err := rand.Read(priv[:]); err != nil {
		return "", "", fmt.Errorf("cni: generate wireguard key: %w", err)
	}
	// RFC 7748 / WireGuard Curve25519 clamping.
	priv[0] &= 248
	priv[31] &= 127
	priv[31] |= 64

	pub, err := curve25519.X25519(priv[:], curve25519.Basepoint)
	if err != nil {
		return "", "", fmt.Errorf("cni: derive wireguard public key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(priv[:]), base64.StdEncoding.EncodeToString(pub), nil
}

// WireGuardPublicKey derives the base64-encoded Curve25519 public key from a
// base64-encoded 32-byte WireGuard private key.
func WireGuardPublicKey(privateKey string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(privateKey))
	if err != nil {
		return "", fmt.Errorf("cni: decode wireguard private key: %w", err)
	}
	if len(raw) != 32 {
		return "", fmt.Errorf("cni: invalid wireguard private key length %d (want 32)", len(raw))
	}
	pub, err := curve25519.X25519(raw, curve25519.Basepoint)
	if err != nil {
		return "", fmt.Errorf("cni: derive wireguard public key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

// ValidateWireGuardKey verifies that key is a valid base64-encoded 32-byte key.
func ValidateWireGuardKey(key string) error {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key))
	if err != nil {
		return fmt.Errorf("cni: invalid base64 wireguard key: %w", err)
	}
	if len(raw) != 32 {
		return fmt.Errorf("cni: invalid wireguard key length %d (want 32)", len(raw))
	}
	return nil
}

// WireGuardMeshIP derives a deterministic mesh interface address in 10.244.0.0/16
// (10.244.<h1%250+1>.<h2%250+1>/16) from nodeID.
func WireGuardMeshIP(nodeID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(nodeID)))
	return fmt.Sprintf("10.244.%d.%d/16", int(sum[0])%250+1, int(sum[1])%250+1)
}

// WireGuardMeshHostCIDR returns the peer AllowedIPs /32 CIDR corresponding to
// WireGuardMeshIP(nodeID).
func WireGuardMeshHostCIDR(nodeID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(nodeID)))
	return fmt.Sprintf("10.244.%d.%d/32", int(sum[0])%250+1, int(sum[1])%250+1)
}

// LoadOrGenerateWireGuardKey loads a persisted Curve25519 WireGuard private key
// from path, or generates and atomically persists a new one with 0600 permissions.
func LoadOrGenerateWireGuardKey(path string) (privateKey, publicKey string, err error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return GenerateWireGuardKeyPair()
	}
	if raw, readErr := os.ReadFile(path); readErr == nil {
		priv := strings.TrimSpace(string(raw))
		pub, pubErr := WireGuardPublicKey(priv)
		if pubErr != nil {
			return "", "", fmt.Errorf("cni: corrupt wireguard key at %s: %w", path, pubErr)
		}
		_ = os.Chmod(path, 0o600)
		return priv, pub, nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return "", "", fmt.Errorf("cni: read wireguard key %s: %w", path, readErr)
	}

	priv, pub, err := GenerateWireGuardKeyPair()
	if err != nil {
		return "", "", err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", "", fmt.Errorf("cni: create wireguard key dir: %w", err)
	}
	tmpFile, err := os.CreateTemp(dir, ".wg-key-*.tmp")
	if err != nil {
		return "", "", fmt.Errorf("cni: create temp wireguard key: %w", err)
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("cni: chmod temp wireguard key: %w", err)
	}
	if _, err := tmpFile.WriteString(priv + "\n"); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("cni: write wireguard key: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("cni: sync wireguard key: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("cni: close wireguard key: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("cni: persist wireguard key: %w", err)
	}
	return priv, pub, nil
}

// WireGuardManager manages the wg-compute mesh interface, peer reconciliation
// with endpoint roaming, and kernel routes for remote node overlay subnets.
type WireGuardManager struct {
	mu           sync.Mutex
	cfg          WireGuardConfig
	publicKey    string
	backend      WireGuardBackend
	activePeers  map[string]WireGuardPeer
	activeRoutes map[string]struct{}
}

// NewWireGuardManager creates a WireGuardManager. If cfg.PrivateKey is empty,
// a fresh Curve25519 keypair is generated automatically in pure Go.
func NewWireGuardManager(cfg WireGuardConfig, backend WireGuardBackend) (*WireGuardManager, error) {
	cfg = cfg.withDefaults()
	var pubKey string
	var err error
	if strings.TrimSpace(cfg.PrivateKey) == "" {
		cfg.PrivateKey, pubKey, err = GenerateWireGuardKeyPair()
		if err != nil {
			return nil, err
		}
	} else {
		pubKey, err = WireGuardPublicKey(cfg.PrivateKey)
		if err != nil {
			return nil, err
		}
	}
	if backend == nil {
		backend = newPlatformWireGuardBackend()
	}
	return &WireGuardManager{
		cfg:          cfg,
		publicKey:    pubKey,
		backend:      backend,
		activePeers:  make(map[string]WireGuardPeer),
		activeRoutes: make(map[string]struct{}),
	}, nil
}

// PublicKey returns this node's base64-encoded WireGuard public key.
func (m *WireGuardManager) PublicKey() string {
	return m.publicKey
}

// InterfaceName returns the managed WireGuard interface name.
func (m *WireGuardManager) InterfaceName() string {
	return m.cfg.InterfaceName
}

// AddressCIDR returns the configured mesh interface CIDR (e.g. 10.244.x.y/16).
func (m *WireGuardManager) AddressCIDR() string {
	return m.cfg.AddressCIDR
}

// EnsureInterface ensures wg-compute exists with the configured address, MTU,
// listen port, and private key, and is UP.
func (m *WireGuardManager) EnsureInterface() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.backend.EnsureDevice(m.cfg)
}

// ReconcilePeers converges WireGuard peers and remote overlay subnet routes.
// Existing peers whose endpoint changes are updated in-place (endpoint roaming)
// without removing the peer or dropping the tunnel.
func (m *WireGuardManager) ReconcilePeers(peers []WireGuardPeer) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	desiredPeers := make(map[string]WireGuardPeer, len(peers))
	desiredRoutes := make(map[string]struct{})
	type claimedPrefix struct {
		prefix netip.Prefix
		pubKey string
	}
	var claimed []claimedPrefix

	for _, raw := range peers {
		norm, err := normalizeWireGuardPeer(raw, m.cfg.DefaultKeepalive)
		if err != nil {
			return err
		}
		if norm.PublicKey == m.publicKey {
			// Never peer with self.
			continue
		}
		if _, dup := desiredPeers[norm.PublicKey]; dup {
			return fmt.Errorf("cni: duplicate wireguard peer public key %q", norm.PublicKey)
		}
		for _, cidr := range norm.AllowedIPs {
			pfx, err := netip.ParsePrefix(cidr)
			if err != nil {
				return fmt.Errorf("cni: wireguard peer %s invalid allowed IP %q: %w", norm.PublicKey, cidr, err)
			}
			for _, prev := range claimed {
				if prev.pubKey != norm.PublicKey && prev.prefix.Overlaps(pfx) {
					return fmt.Errorf("cni: conflicting wireguard AllowedIPs %s (peer %s) overlaps %s (peer %s)", cidr, norm.PublicKey, prev.prefix.String(), prev.pubKey)
				}
			}
			claimed = append(claimed, claimedPrefix{prefix: pfx, pubKey: norm.PublicKey})
			desiredRoutes[cidr] = struct{}{}
		}
		desiredPeers[norm.PublicKey] = norm
	}

	iface := m.cfg.InterfaceName

	// 1. Remove stale peers absent from desired set.
	staleKeys := make([]string, 0)
	for pubKey := range m.activePeers {
		if _, keep := desiredPeers[pubKey]; !keep {
			staleKeys = append(staleKeys, pubKey)
		}
	}
	slices.Sort(staleKeys)
	for _, pubKey := range staleKeys {
		if err := m.backend.RemovePeer(iface, pubKey); err != nil {
			return fmt.Errorf("cni: remove wireguard peer %s: %w", pubKey, err)
		}
		delete(m.activePeers, pubKey)
	}

	// 2. Add new peers or update changed peers (including endpoint roaming) in-place.
	desiredKeys := make([]string, 0, len(desiredPeers))
	for pubKey := range desiredPeers {
		desiredKeys = append(desiredKeys, pubKey)
	}
	slices.Sort(desiredKeys)
	for _, pubKey := range desiredKeys {
		peer := desiredPeers[pubKey]
		if prev, exists := m.activePeers[pubKey]; exists && wireGuardPeersEqual(prev, peer) {
			continue
		}
		if err := m.backend.UpsertPeer(iface, peer); err != nil {
			return fmt.Errorf("cni: configure wireguard peer %s: %w", pubKey, err)
		}
		m.activePeers[pubKey] = peer
	}

	// 3. Install new kernel routes for remote overlay subnets via wg-compute.
	desiredRouteList := sortedSetKeys(desiredRoutes)
	for _, cidr := range desiredRouteList {
		if _, exists := m.activeRoutes[cidr]; exists {
			continue
		}
		if err := m.backend.ReplaceRoute(iface, cidr); err != nil {
			return fmt.Errorf("cni: install route %s via %s: %w", cidr, iface, err)
		}
		m.activeRoutes[cidr] = struct{}{}
	}

	// 4. Prune stale routes no longer advertised by any peer.
	activeRouteList := sortedSetKeys(m.activeRoutes)
	for _, cidr := range activeRouteList {
		if _, keep := desiredRoutes[cidr]; keep {
			continue
		}
		if err := m.backend.DeleteRoute(iface, cidr); err != nil {
			return fmt.Errorf("cni: delete route %s via %s: %w", cidr, iface, err)
		}
		delete(m.activeRoutes, cidr)
	}

	return nil
}

// ActivePeers returns a snapshot of currently reconciled peers.
func (m *WireGuardManager) ActivePeers() []WireGuardPeer {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]WireGuardPeer, 0, len(m.activePeers))
	for _, p := range m.activePeers {
		cp := p
		cp.AllowedIPs = append([]string(nil), p.AllowedIPs...)
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b WireGuardPeer) int {
		return strings.Compare(a.PublicKey, b.PublicKey)
	})
	return out
}

// Close removes managed routes and clears active peer tracking.
func (m *WireGuardManager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var firstErr error
	for _, cidr := range sortedSetKeys(m.activeRoutes) {
		if err := m.backend.DeleteRoute(m.cfg.InterfaceName, cidr); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(m.activeRoutes, cidr)
	}
	m.activePeers = make(map[string]WireGuardPeer)
	return firstErr
}

func normalizeWireGuardPeer(raw WireGuardPeer, defaultKeepalive time.Duration) (WireGuardPeer, error) {
	pubKey := strings.TrimSpace(raw.PublicKey)
	if pubKey == "" {
		return WireGuardPeer{}, errors.New("cni: wireguard peer public_key cannot be empty")
	}
	if err := ValidateWireGuardKey(pubKey); err != nil {
		return WireGuardPeer{}, fmt.Errorf("cni: wireguard peer %q: %w", raw.NodeID, err)
	}

	allowed := make([]string, 0, len(raw.AllowedIPs))
	seen := make(map[string]struct{}, len(raw.AllowedIPs))
	for _, rawCIDR := range raw.AllowedIPs {
		cidr := strings.TrimSpace(rawCIDR)
		if cidr == "" {
			continue
		}
		_, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			return WireGuardPeer{}, fmt.Errorf("cni: wireguard peer %s invalid allowed IP %q: %w", pubKey, rawCIDR, err)
		}
		canonical := ipNet.String()
		if _, ok := seen[canonical]; !ok {
			seen[canonical] = struct{}{}
			allowed = append(allowed, canonical)
		}
	}
	slices.Sort(allowed)

	keepalive := raw.PersistentKeepalive
	if keepalive <= 0 {
		keepalive = defaultKeepalive
	}

	return WireGuardPeer{
		NodeID:              strings.TrimSpace(raw.NodeID),
		PublicKey:           pubKey,
		Endpoint:            strings.TrimSpace(raw.Endpoint),
		AllowedIPs:          allowed,
		PersistentKeepalive: keepalive,
	}, nil
}

func wireGuardPeersEqual(a, b WireGuardPeer) bool {
	return a.PublicKey == b.PublicKey &&
		a.Endpoint == b.Endpoint &&
		a.PersistentKeepalive == b.PersistentKeepalive &&
		slices.Equal(a.AllowedIPs, b.AllowedIPs)
}

func sortedSetKeys(m map[string]struct{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
