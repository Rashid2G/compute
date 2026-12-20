package project

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"sync"
	"time"
)

type leaseKey struct {
	ownerID    string
	projectKey string
}

type leaseEntry struct {
	holderID  string
	token     string
	expiresAt time.Time
}

// LeaseManager provides thread-safe, TTL-backed mutual-exclusion leases keyed
// by (ownerID, projectKey).
type LeaseManager struct {
	mu     sync.Mutex
	leases map[leaseKey]leaseEntry
	now    func() time.Time
}

// NewLeaseManager creates a new in-memory LeaseManager.
func NewLeaseManager() *LeaseManager {
	return &LeaseManager{
		leases: make(map[leaseKey]leaseEntry),
		now:    time.Now,
	}
}

// TryAcquire attempts to acquire an exclusive lease for (ownerID, projectKey).
// Expired leases are automatically reclaimed. Returns a unique leaseToken and
// true if acquired, or ("", false) if already held or ttl <= 0.
func (m *LeaseManager) TryAcquire(ownerID, projectKey, holderID string, ttl time.Duration) (leaseToken string, acquired bool) {
	if m == nil || ttl <= 0 {
		return "", false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.nowTime()
	key := leaseKey{ownerID: ownerID, projectKey: projectKey}
	if existing, ok := m.leases[key]; ok {
		if now.Before(existing.expiresAt) {
			return "", false
		}
		delete(m.leases, key)
	}

	token := generateLeaseToken()
	m.leases[key] = leaseEntry{
		holderID:  holderID,
		token:     token,
		expiresAt: now.Add(ttl),
	}
	return token, true
}

// Release releases the lease for (ownerID, projectKey) only if it is currently
// active and leaseToken matches the holder's token.
func (m *LeaseManager) Release(ownerID, projectKey, leaseToken string) bool {
	if m == nil || leaseToken == "" {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.nowTime()
	key := leaseKey{ownerID: ownerID, projectKey: projectKey}
	existing, ok := m.leases[key]
	if !ok {
		return false
	}
	if !now.Before(existing.expiresAt) {
		delete(m.leases, key)
		return false
	}
	if subtle.ConstantTimeCompare([]byte(existing.token), []byte(leaseToken)) != 1 {
		return false
	}
	delete(m.leases, key)
	return true
}

// IsHeld reports whether an unexpired lease is currently held for
// (ownerID, projectKey). Expired leases are pruned as a side effect.
func (m *LeaseManager) IsHeld(ownerID, projectKey string) bool {
	if m == nil {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.nowTime()
	key := leaseKey{ownerID: ownerID, projectKey: projectKey}
	existing, ok := m.leases[key]
	if !ok {
		return false
	}
	if !now.Before(existing.expiresAt) {
		delete(m.leases, key)
		return false
	}
	return true
}

func (m *LeaseManager) nowTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func generateLeaseToken() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// Fallback should never trigger on supported platforms.
		panic("project: failed to read random bytes for lease token: " + err.Error())
	}
	return hex.EncodeToString(buf[:])
}
