package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// CreateNetwork inserts a new virtual network record.
func (s *Store) CreateNetwork(ctx context.Context, n *Network) error {
	if n == nil {
		return fmt.Errorf("network cannot be nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	if n.ID == "" {
		cleanU := strings.ReplaceAll(uuid.New().String(), "-", "")
		n.ID = fmt.Sprintf("net_%s", cleanU[:16])
	}
	if n.EgressMode == "" {
		n.EgressMode = "nat"
	}
	if n.CreatedAt.IsZero() {
		n.CreatedAt = now
	}
	if n.UpdatedAt.IsZero() {
		n.UpdatedAt = now
	}

	_, err := s.writer().ExecContext(ctx, `
		INSERT INTO networks (
			id, owner_id, name, cidr, gateway_ip, vni, egress_mode, dns_enabled, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`, n.ID, n.OwnerID, n.Name, n.CIDR, n.GatewayIP, n.VNI, n.EgressMode, boolInt(n.DNSEnabled), n.CreatedAt, n.UpdatedAt)
	return err
}

// GetNetwork retrieves a network by ID or name scoped to ownerID (if non-empty).
func (s *Store) GetNetwork(ctx context.Context, ownerID, idOrName string) (*Network, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id, owner_id, name, cidr, gateway_ip, vni, egress_mode, dns_enabled, created_at, updated_at
		FROM networks
		WHERE (id = ? OR name = ?)
		  AND (? = '' OR owner_id = ?)
		ORDER BY CASE WHEN id = ? THEN 1 ELSE 2 END
		LIMIT 1;
	`
	row := s.reader().QueryRowContext(ctx, query, idOrName, idOrName, ownerID, ownerID, idOrName)
	return scanNetwork(row)
}

// GetNetworkByID retrieves a network by its exact ID.
func (s *Store) GetNetworkByID(ctx context.Context, id string) (*Network, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id, owner_id, name, cidr, gateway_ip, vni, egress_mode, dns_enabled, created_at, updated_at
		FROM networks
		WHERE id = ?
		LIMIT 1;
	`
	row := s.reader().QueryRowContext(ctx, query, id)
	return scanNetwork(row)
}

// ListNetworks returns networks for ownerID, or all networks if ownerID is empty.
func (s *Store) ListNetworks(ctx context.Context, ownerID string) ([]*Network, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id, owner_id, name, cidr, gateway_ip, vni, egress_mode, dns_enabled, created_at, updated_at
		FROM networks
		WHERE (? = '' OR owner_id = ?)
		ORDER BY created_at DESC;
	`
	rows, err := s.reader().QueryContext(ctx, query, ownerID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Network
	for rows.Next() {
		var n Network
		var dnsInt int
		var rawCreated, rawUpdated any
		if err := rows.Scan(
			&n.ID, &n.OwnerID, &n.Name, &n.CIDR, &n.GatewayIP, &n.VNI,
			&n.EgressMode, &dnsInt, &rawCreated, &rawUpdated,
		); err != nil {
			return nil, err
		}
		n.DNSEnabled = dnsInt != 0
		n.CreatedAt = parseDBTime(rawCreated)
		n.UpdatedAt = parseDBTime(rawUpdated)
		out = append(out, &n)
	}
	return out, rows.Err()
}

// DeleteNetwork removes a network by ID or name scoped to ownerID (if non-empty).
// Dependent rows in network_ip_allocations are removed via ON DELETE CASCADE.
func (s *Store) DeleteNetwork(ctx context.Context, ownerID, idOrName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.writer().ExecContext(ctx, `
		DELETE FROM networks
		WHERE (id = ? OR name = ?)
		  AND (? = '' OR owner_id = ?);
	`, idOrName, idOrName, ownerID, ownerID)
	return err
}

// AllocateNetworkIP inserts a new IP/MAC allocation for a VM within a network.
func (s *Store) AllocateNetworkIP(ctx context.Context, alloc *NetworkIPAllocation) error {
	if alloc == nil {
		return fmt.Errorf("allocation cannot be nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if alloc.ID == "" {
		cleanU := strings.ReplaceAll(uuid.New().String(), "-", "")
		alloc.ID = fmt.Sprintf("nip_%s", cleanU[:16])
	}
	if alloc.CreatedAt.IsZero() {
		alloc.CreatedAt = time.Now().UTC()
	}

	_, err := s.writer().ExecContext(ctx, `
		INSERT INTO network_ip_allocations (
			id, network_id, ip, vm_id, mac, node_id, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?);
	`, alloc.ID, alloc.NetworkID, alloc.IP, alloc.VMID, alloc.MAC, alloc.NodeID, alloc.CreatedAt)
	return err
}

// ReleaseNetworkIPByVM removes any network IP allocation owned by vmID.
func (s *Store) ReleaseNetworkIPByVM(ctx context.Context, vmID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.writer().ExecContext(ctx, `
		DELETE FROM network_ip_allocations WHERE vm_id = ?;
	`, vmID)
	return err
}

// ListNetworkIPAllocations returns all IP allocations for networkID, or all if networkID is empty.
func (s *Store) ListNetworkIPAllocations(ctx context.Context, networkID string) ([]*NetworkIPAllocation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id, network_id, ip, vm_id, mac, node_id, created_at
		FROM network_ip_allocations
		WHERE (? = '' OR network_id = ?)
		ORDER BY ip ASC;
	`
	rows, err := s.reader().QueryContext(ctx, query, networkID, networkID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*NetworkIPAllocation
	for rows.Next() {
		var a NetworkIPAllocation
		var rawCreated any
		if err := rows.Scan(&a.ID, &a.NetworkID, &a.IP, &a.VMID, &a.MAC, &a.NodeID, &rawCreated); err != nil {
			return nil, err
		}
		a.CreatedAt = parseDBTime(rawCreated)
		out = append(out, &a)
	}
	return out, rows.Err()
}

// GetNetworkIPAllocationByVM retrieves the IP allocation assigned to vmID, or nil if none exists.
func (s *Store) GetNetworkIPAllocationByVM(ctx context.Context, vmID string) (*NetworkIPAllocation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
		SELECT id, network_id, ip, vm_id, mac, node_id, created_at
		FROM network_ip_allocations
		WHERE vm_id = ?
		LIMIT 1;
	`
	var a NetworkIPAllocation
	var rawCreated any
	err := s.reader().QueryRowContext(ctx, query, vmID).Scan(
		&a.ID, &a.NetworkID, &a.IP, &a.VMID, &a.MAC, &a.NodeID, &rawCreated,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.CreatedAt = parseDBTime(rawCreated)
	return &a, nil
}

func scanNetwork(row *sql.Row) (*Network, error) {
	var n Network
	var dnsInt int
	var rawCreated, rawUpdated any
	err := row.Scan(
		&n.ID, &n.OwnerID, &n.Name, &n.CIDR, &n.GatewayIP, &n.VNI,
		&n.EgressMode, &dnsInt, &rawCreated, &rawUpdated,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	n.DNSEnabled = dnsInt != 0
	n.CreatedAt = parseDBTime(rawCreated)
	n.UpdatedAt = parseDBTime(rawUpdated)
	return &n, nil
}
