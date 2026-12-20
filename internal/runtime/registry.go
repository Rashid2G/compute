package runtime

import (
	"context"
	"fmt"
	"sort"
	"sync"
)

var preferenceOrder = []Kind{
	KindFirecracker,
	KindQEMU,
	KindPodman,
}

// Registry stores runtime drivers keyed by canonical Kind in a thread-safe map.
type Registry struct {
	mu      sync.RWMutex
	drivers map[Kind]Driver
}

// NewRegistry constructs a Registry and registers any provided drivers.
func NewRegistry(drivers ...Driver) *Registry {
	r := &Registry{
		drivers: make(map[Kind]Driver, len(drivers)),
	}
	for _, d := range drivers {
		r.Register(d)
	}
	return r
}

// Register adds or replaces a driver in the registry keyed by d.Kind().
// Nil drivers are ignored.
func (r *Registry) Register(d Driver) {
	if d == nil {
		return
	}
	kind := d.Kind()
	if !ValidKind(kind) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drivers == nil {
		r.drivers = make(map[Kind]Driver)
	}
	r.drivers[kind] = d
}

// Get returns the registered driver matching kind (accepting aliases normalized by NormalizeKind).
func (r *Registry) Get(kind Kind) (Driver, error) {
	normalized, err := NormalizeKind(string(kind))
	if err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[normalized]
	if !ok {
		return nil, fmt.Errorf("%w: runtime driver %q is not registered", ErrNotFound, normalized)
	}
	return d, nil
}

// List returns all registered drivers in deterministic preference order.
func (r *Registry) List() []Driver {
	r.mu.RLock()
	defer r.mu.RUnlock()

	seen := make(map[Kind]struct{}, len(r.drivers))
	out := make([]Driver, 0, len(r.drivers))
	for _, k := range preferenceOrder {
		if d, ok := r.drivers[k]; ok {
			out = append(out, d)
			seen[k] = struct{}{}
		}
	}

	var extra []Kind
	for k := range r.drivers {
		if _, ok := seen[k]; !ok {
			extra = append(extra, k)
		}
	}
	sort.Slice(extra, func(i, j int) bool { return extra[i] < extra[j] })
	for _, k := range extra {
		out = append(out, r.drivers[k])
	}
	return out
}

// ProbeAll probes every registered driver and returns capabilities keyed by Kind.
func (r *Registry) ProbeAll(ctx context.Context) map[Kind]Capabilities {
	drivers := r.List()
	results := make(map[Kind]Capabilities, len(drivers))
	for _, d := range drivers {
		caps := d.Probe(ctx)
		if caps.Kind == "" {
			caps.Kind = d.Kind()
		}
		results[d.Kind()] = caps
	}
	return results
}

// AvailableKinds returns the kinds of registered drivers that report Available == true,
// ordered by preference (Firecracker -> QEMU -> Podman).
func (r *Registry) AvailableKinds(ctx context.Context) []Kind {
	caps := r.ProbeAll(ctx)
	var out []Kind
	for _, k := range preferenceOrder {
		if c, ok := caps[k]; ok && c.Available {
			out = append(out, k)
		}
	}
	return out
}

// DefaultKind returns the preferred available runtime kind (Firecracker -> QEMU -> Podman),
// falling back to KindFirecracker if none are available.
func (r *Registry) DefaultKind(ctx context.Context) Kind {
	avail := r.AvailableKinds(ctx)
	if len(avail) > 0 {
		return avail[0]
	}
	return KindFirecracker
}
