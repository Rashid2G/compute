package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// DefaultStateCacheFile is the default cache filename inside a worker's data directory.
	DefaultStateCacheFile = "worker-network-state.json"
	// StateCacheVersion is the on-disk schema version for worker-network-state.json.
	StateCacheVersion = 1
)

// CachedNetwork persists active network metadata so bridges and DNS survive control-plane restarts.
type CachedNetwork struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	CIDR       string            `json:"cidr"`
	GatewayIP  string            `json:"gateway_ip"`
	VNI        uint32            `json:"vni"`
	EgressMode string            `json:"egress_mode"`
	DNSEnabled bool              `json:"dns_enabled"`
	DNSRecords map[string]string `json:"dns_records,omitempty"`
}

// CachedAllocation persists a running sandbox's L2/L3 network allocation.
type CachedAllocation struct {
	VMID      string `json:"vm_id"`
	NetworkID string `json:"network_id"`
	IP        string `json:"ip"`
	MAC       string `json:"mac"`
	TapOrVeth string `json:"tap_or_veth"`
}

// CachedState is the root JSON payload persisted at worker-network-state.json.
type CachedState struct {
	Version     int                         `json:"version"`
	UpdatedAt   time.Time                   `json:"updated_at"`
	Networks    map[string]CachedNetwork    `json:"networks"`
	Allocations map[string]CachedAllocation `json:"allocations"`
	WGPeers     []WGPeer                    `json:"wg_peers,omitempty"`
}

func newEmptyState() CachedState {
	return CachedState{
		Version:     StateCacheVersion,
		Networks:    make(map[string]CachedNetwork),
		Allocations: make(map[string]CachedAllocation),
	}
}

// LocalStateCache persists worker network state atomically (temp file + fsync + rename, mode 0600)
// so already-running sandboxes and bridges survive master restarts or brief WAN blips.
type LocalStateCache struct {
	mu    sync.RWMutex
	path  string
	state CachedState
}

// StateCachePath returns the canonical state cache path inside dataDir.
func StateCachePath(dataDir string) string {
	return filepath.Join(dataDir, DefaultStateCacheFile)
}

// NewLocalStateCache constructs a LocalStateCache backed by path.
func NewLocalStateCache(path string) *LocalStateCache {
	return &LocalStateCache{
		path:  path,
		state: newEmptyState(),
	}
}

// Path returns the backing JSON file path.
func (c *LocalStateCache) Path() string {
	return c.path
}

// Load reads cached state from disk. Missing files initialize an empty cache without error.
func (c *LocalStateCache) Load() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	data, err := os.ReadFile(c.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.state = newEmptyState()
			return nil
		}
		return fmt.Errorf("cache: read %s: %w", c.path, err)
	}

	var loaded CachedState
	if err := json.Unmarshal(data, &loaded); err != nil {
		return fmt.Errorf("cache: decode %s: %w", c.path, err)
	}
	if loaded.Networks == nil {
		loaded.Networks = make(map[string]CachedNetwork)
	}
	if loaded.Allocations == nil {
		loaded.Allocations = make(map[string]CachedAllocation)
	}
	if loaded.Version == 0 {
		loaded.Version = StateCacheVersion
	}
	c.state = loaded
	return nil
}

// Save atomically persists the current state to disk (temp file + chmod 0600 + fsync + rename).
func (c *LocalStateCache) Save() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saveLocked()
}

func (c *LocalStateCache) saveLocked() error {
	c.state.Version = StateCacheVersion
	c.state.UpdatedAt = time.Now().UTC()

	payload, err := json.MarshalIndent(c.state, "", "  ")
	if err != nil {
		return fmt.Errorf("cache: encode state: %w", err)
	}
	payload = append(payload, '\n')

	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cache: mkdir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".worker-network-state-*.tmp")
	if err != nil {
		return fmt.Errorf("cache: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("cache: chmod temp file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		cleanup()
		return fmt.Errorf("cache: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("cache: fsync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("cache: close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, c.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("cache: atomic rename to %s: %w", c.path, err)
	}

	// Best-effort directory fsync for crash durability.
	if dirF, err := os.Open(dir); err == nil {
		_ = dirF.Sync()
		_ = dirF.Close()
	}

	return nil
}

// Snapshot returns a deep copy of the cached state.
func (c *LocalStateCache) Snapshot() CachedState {
	c.mu.RLock()
	defer c.mu.RUnlock()

	out := CachedState{
		Version:     c.state.Version,
		UpdatedAt:   c.state.UpdatedAt,
		Networks:    make(map[string]CachedNetwork, len(c.state.Networks)),
		Allocations: make(map[string]CachedAllocation, len(c.state.Allocations)),
	}
	for id, nw := range c.state.Networks {
		out.Networks[id] = cloneNetwork(nw)
	}
	for id, alloc := range c.state.Allocations {
		out.Allocations[id] = alloc
	}
	if len(c.state.WGPeers) > 0 {
		out.WGPeers = cloneWGPeers(c.state.WGPeers)
	}
	return out
}

// GetNetwork returns a deep copy of the cached network for id.
func (c *LocalStateCache) GetNetwork(networkID string) (CachedNetwork, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	nw, ok := c.state.Networks[networkID]
	if !ok {
		return CachedNetwork{}, false
	}
	return cloneNetwork(nw), true
}

// GetAllocation returns the cached allocation for vmID.
func (c *LocalStateCache) GetAllocation(vmID string) (CachedAllocation, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	alloc, ok := c.state.Allocations[vmID]
	return alloc, ok
}

// UpsertNetwork saves or updates a network entry and atomically persists to disk.
func (c *LocalStateCache) UpsertNetwork(nw CachedNetwork) error {
	if nw.ID == "" {
		return errors.New("cache: network ID cannot be empty")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state.Networks[nw.ID] = cloneNetwork(nw)
	return c.saveLocked()
}

// DeleteNetwork removes a network entry and atomically persists to disk.
func (c *LocalStateCache) DeleteNetwork(networkID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.state.Networks, networkID)
	return c.saveLocked()
}

// UpsertAllocation saves or updates a VM allocation entry and atomically persists to disk.
func (c *LocalStateCache) UpsertAllocation(alloc CachedAllocation) error {
	if alloc.VMID == "" {
		return errors.New("cache: allocation VMID cannot be empty")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state.Allocations[alloc.VMID] = alloc
	return c.saveLocked()
}

// DeleteAllocation removes a VM allocation entry and atomically persists to disk.
func (c *LocalStateCache) DeleteAllocation(vmID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.state.Allocations, vmID)
	return c.saveLocked()
}

// SetWGPeers replaces the cached WireGuard peer list and atomically persists to disk.
func (c *LocalStateCache) SetWGPeers(peers []WGPeer) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state.WGPeers = cloneWGPeers(peers)
	return c.saveLocked()
}

// Prune removes any networks not present in activeNetworkIDs and any allocations not
// present in activeVMIDs (or whose NetworkID was removed), then persists atomically.
func (c *LocalStateCache) Prune(activeNetworkIDs, activeVMIDs map[string]struct{}) (prunedNets, prunedAllocs int, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for id := range c.state.Networks {
		if _, keep := activeNetworkIDs[id]; !keep {
			delete(c.state.Networks, id)
			prunedNets++
		}
	}

	for vmID, alloc := range c.state.Allocations {
		_, keepVM := activeVMIDs[vmID]
		_, keepNet := activeNetworkIDs[alloc.NetworkID]
		if !keepVM || (alloc.NetworkID != "" && !keepNet) {
			delete(c.state.Allocations, vmID)
			prunedAllocs++
		}
	}

	if prunedNets > 0 || prunedAllocs > 0 {
		if err := c.saveLocked(); err != nil {
			return prunedNets, prunedAllocs, err
		}
	}
	return prunedNets, prunedAllocs, nil
}

func cloneNetwork(nw CachedNetwork) CachedNetwork {
	out := nw
	if nw.DNSRecords != nil {
		out.DNSRecords = make(map[string]string, len(nw.DNSRecords))
		for k, v := range nw.DNSRecords {
			out.DNSRecords[k] = v
		}
	}
	return out
}

func cloneWGPeers(peers []WGPeer) []WGPeer {
	if len(peers) == 0 {
		return nil
	}
	out := make([]WGPeer, len(peers))
	for i, p := range peers {
		out[i] = p
		if p.AllowedIPs != nil {
			out[i].AllowedIPs = append([]string(nil), p.AllowedIPs...)
		}
	}
	return out
}
