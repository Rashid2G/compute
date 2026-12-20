// Package qemu implements the runtime.Driver interface backed by full QEMU
// virtual machines, qcow2 copy-on-write overlays, pure-Go NoCloud cloud-init
// seed ISOs, QMP lifecycle control, and kernel AF_VSOCK compute-agent exec.
package qemu

import (
	"errors"
	"fmt"
	"sync"
)

const (
	// MinGuestCID is the lowest valid guest CID for vhost-vsock (0=hypervisor, 1=loopback, 2=host).
	MinGuestCID uint32 = 3
	// MaxGuestCID is the highest guest CID allocated by CIDRegistry.
	MaxGuestCID uint32 = 0x7fffffff
)

var (
	// ErrCIDExhausted indicates no guest CIDs remain available in the registry.
	ErrCIDExhausted = errors.New("no available QEMU guest CIDs")
	// ErrCIDInUse indicates a requested guest CID is already assigned or collided.
	ErrCIDInUse = errors.New("QEMU guest CID already in use")
)

// CIDRegistry tracks QEMU vhost-vsock guest CID allocations in a thread-safe manner.
// CIDs start at 3 and avoid collisions with previously reported EADDRINUSE CIDs.
type CIDRegistry struct {
	mu          sync.Mutex
	nextCID     uint32
	bySandbox   map[string]uint32
	byCID       map[uint32]string
	collidedCID map[uint32]struct{}
}

// NewCIDRegistry constructs a new CIDRegistry starting allocations at MinGuestCID (3).
func NewCIDRegistry() *CIDRegistry {
	return &CIDRegistry{
		nextCID:     MinGuestCID,
		bySandbox:   make(map[string]uint32),
		byCID:       make(map[uint32]string),
		collidedCID: make(map[uint32]struct{}),
	}
}

// Allocate returns the existing CID for sandboxID, or allocates the next free CID >= 3.
func (r *CIDRegistry) Allocate(sandboxID string) (uint32, error) {
	if sandboxID == "" {
		return 0, errors.New("sandbox ID is required to allocate a CID")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if cid, ok := r.bySandbox[sandboxID]; ok {
		return cid, nil
	}
	return r.allocateLocked(sandboxID)
}

// Reserve records a specific CID for sandboxID (used during reconciliation).
func (r *CIDRegistry) Reserve(sandboxID string, cid uint32) error {
	if sandboxID == "" {
		return errors.New("sandbox ID is required to reserve a CID")
	}
	if cid < MinGuestCID || cid > MaxGuestCID {
		return fmt.Errorf("guest CID %d out of valid range [%d, %d]", cid, MinGuestCID, MaxGuestCID)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if existingOwner, used := r.byCID[cid]; used && existingOwner != sandboxID {
		return fmt.Errorf("%w: CID %d held by %s", ErrCIDInUse, cid, existingOwner)
	}
	if prevCID, ok := r.bySandbox[sandboxID]; ok && prevCID != cid {
		delete(r.byCID, prevCID)
	}
	delete(r.collidedCID, cid)
	r.bySandbox[sandboxID] = cid
	r.byCID[cid] = sandboxID
	if cid >= r.nextCID && cid < MaxGuestCID {
		r.nextCID = cid + 1
	}
	return nil
}

// Lookup returns the currently assigned CID for sandboxID, if any.
func (r *CIDRegistry) Lookup(sandboxID string) (uint32, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	cid, ok := r.bySandbox[sandboxID]
	return cid, ok
}

// Release frees the CID assigned to sandboxID.
func (r *CIDRegistry) Release(sandboxID string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	cid, ok := r.bySandbox[sandboxID]
	if !ok {
		return
	}
	delete(r.bySandbox, sandboxID)
	delete(r.byCID, cid)
}

// ReallocateAfterCollision marks sandboxID's current CID as collided (e.g. after
// vhost-vsock returned EADDRINUSE) so it will not be reissued, releases it, and
// allocates a new free CID.
func (r *CIDRegistry) ReallocateAfterCollision(sandboxID string) (uint32, error) {
	if sandboxID == "" {
		return 0, errors.New("sandbox ID is required to reallocate a CID")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if prevCID, ok := r.bySandbox[sandboxID]; ok {
		delete(r.bySandbox, sandboxID)
		delete(r.byCID, prevCID)
		r.collidedCID[prevCID] = struct{}{}
	}
	return r.allocateLocked(sandboxID)
}

func (r *CIDRegistry) allocateLocked(sandboxID string) (uint32, error) {
	poolSize := uint64(MaxGuestCID-MinGuestCID) + 1
	start := r.nextCID
	if start < MinGuestCID || start > MaxGuestCID {
		start = MinGuestCID
	}

	for offset := uint64(0); offset < poolSize; offset++ {
		cand := uint32(uint64(MinGuestCID) + ((uint64(start-MinGuestCID) + offset) % poolSize))
		if _, inUse := r.byCID[cand]; inUse {
			continue
		}
		if _, collided := r.collidedCID[cand]; collided {
			continue
		}
		r.bySandbox[sandboxID] = cand
		r.byCID[cand] = sandboxID
		if cand < MaxGuestCID {
			r.nextCID = cand + 1
		} else {
			r.nextCID = MinGuestCID
		}
		return cand, nil
	}

	return 0, ErrCIDExhausted
}
