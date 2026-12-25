package cri

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/Rashid2G/compute/pkg/model"
)

// Registry manages all available CRI Runtime drivers on a node.
type Registry struct {
	mu       sync.RWMutex
	runtimes map[model.RuntimeKind]Runtime
}

// NewRegistry creates an empty Runtime registry.
func NewRegistry() *Registry {
	return &Registry{
		runtimes: make(map[model.RuntimeKind]Runtime),
	}
}

// Register adds a Runtime driver to the registry keyed by its Kind().
func (r *Registry) Register(rt Runtime) error {
	if rt == nil {
		return fmt.Errorf("%w: runtime cannot be nil", ErrInvalidConfig)
	}
	kind := rt.Kind()
	if kind == "" {
		return fmt.Errorf("%w: runtime kind cannot be empty", ErrInvalidConfig)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runtimes[kind] = rt
	return nil
}

// Get retrieves the Runtime driver for kind.
func (r *Registry) Get(kind model.RuntimeKind) (Runtime, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rt, ok := r.runtimes[kind]
	return rt, ok
}

// List returns all registered runtimes sorted deterministically by Kind.
func (r *Registry) List() []Runtime {
	r.mu.RLock()
	defer r.mu.RUnlock()

	kinds := make([]model.RuntimeKind, 0, len(r.runtimes))
	for k := range r.runtimes {
		kinds = append(kinds, k)
	}
	sort.Slice(kinds, func(i, j int) bool {
		return string(kinds[i]) < string(kinds[j])
	})

	out := make([]Runtime, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, r.runtimes[k])
	}
	return out
}

// Capabilities probes all registered runtimes and returns their capabilities sorted by Name.
func (r *Registry) Capabilities(ctx context.Context) []model.RuntimeCapability {
	rts := r.List()
	caps := make([]model.RuntimeCapability, 0, len(rts))
	for _, rt := range rts {
		c := rt.Capabilities(ctx)
		if c.Name == "" {
			c.Name = rt.Kind()
		}
		caps = append(caps, c)
	}
	return caps
}

// ProbeAll probes all registered runtimes and returns a map keyed by RuntimeKind.
func (r *Registry) ProbeAll(ctx context.Context) map[model.RuntimeKind]model.RuntimeCapability {
	caps := r.Capabilities(ctx)
	res := make(map[model.RuntimeKind]model.RuntimeCapability, len(caps))
	for _, c := range caps {
		res[c.Name] = c
	}
	return res
}
