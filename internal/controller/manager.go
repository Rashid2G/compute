package controller

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Rashid2G/compute/internal/controller/artifact"
	"github.com/Rashid2G/compute/internal/controller/ingress"
	"github.com/Rashid2G/compute/internal/controller/job"
	"github.com/Rashid2G/compute/internal/controller/migration"
	"github.com/Rashid2G/compute/internal/controller/network"
	"github.com/Rashid2G/compute/internal/controller/node"
	"github.com/Rashid2G/compute/internal/controller/reconcile"
	"github.com/Rashid2G/compute/internal/controller/volume"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

// Re-export shared controller interfaces and dependencies for callers of internal/controller.
type (
	Controller = reconcile.Controller
	Deps       = reconcile.Deps
)

// ManagerOptions configures optional per-controller settings on Manager.
type ManagerOptions struct {
	Now              func() time.Time
	TTLCheckInterval time.Duration
	Node             node.Options
	Job              job.Options
	Artifact         artifact.Options
	Migration        migration.Options
	Ingress          ingress.Options
}

const defaultTTLCheckInterval = 2 * time.Second

// Manager runs all 7 level-triggered Compute controllers under a single root context and errgroup.
type Manager struct {
	deps             Deps
	ttlCheckInterval time.Duration
	controllers      []Controller

	Node      *node.Controller
	Job       *job.Controller
	Network   *network.Controller
	Volume    *volume.Controller
	Artifact  *artifact.Controller
	Migration *migration.Controller
	Ingress   *ingress.Controller
}

// NewManager constructs a Manager wiring all 7 controllers with shared Store, Metrics, and Logger.
func NewManager(s *store.Store, metrics *telemetry.ComputeMetrics, logger *slog.Logger, opts ManagerOptions) *Manager {
	deps := Deps{
		Store:   s,
		Metrics: metrics,
		Logger:  logger,
		Now:     opts.Now,
	}

	nodeCtrl := node.New(deps, opts.Node)
	jobCtrl := job.New(deps, opts.Job)
	netCtrl := network.New(deps)
	volCtrl := volume.New(deps)
	artCtrl := artifact.New(deps, opts.Artifact)
	migCtrl := migration.New(deps, opts.Migration)
	ingCtrl := ingress.New(deps, opts.Ingress)

	ttlInterval := opts.TTLCheckInterval
	if ttlInterval <= 0 {
		ttlInterval = defaultTTLCheckInterval
	}

	return &Manager{
		deps:             deps,
		ttlCheckInterval: ttlInterval,
		Node:             nodeCtrl,
		Job:              jobCtrl,
		Network:          netCtrl,
		Volume:           volCtrl,
		Artifact:         artCtrl,
		Migration:        migCtrl,
		Ingress:          ingCtrl,
		controllers: []Controller{
			nodeCtrl,
			jobCtrl,
			netCtrl,
			volCtrl,
			artCtrl,
			migCtrl,
			ingCtrl,
		},
	}
}

// Controllers returns the ordered slice of all managed controllers.
func (m *Manager) Controllers() []Controller {
	out := make([]Controller, len(m.controllers))
	copy(out, m.controllers)
	return out
}

// Run starts all 7 controllers concurrently under errgroup.WithContext(ctx) and blocks
// until ctx is cancelled (including DeadlineExceeded) or any controller returns a fatal error.
func (m *Manager) Run(ctx context.Context) error {
	log := m.deps.Log()
	g, gctx := errgroup.WithContext(ctx)
	for _, c := range m.controllers {
		ctrl := c
		g.Go(func() error {
			log.Info("starting controller", "controller", ctrl.Name())
			err := ctrl.Run(gctx)
			if err != nil && !reconcile.IsContextDone(ctx, err) {
				log.Error("controller stopped with error", "controller", ctrl.Name(), "error", err)
				return err
			}
			log.Info("controller stopped", "controller", ctrl.Name())
			return nil
		})
	}
	g.Go(func() error {
		return m.runSandboxTTLSweeper(gctx)
	})
	if err := g.Wait(); err != nil && !reconcile.IsContextDone(ctx, err) {
		return err
	}
	return nil
}

func (m *Manager) runSandboxTTLSweeper(ctx context.Context) error {
	ticker := time.NewTicker(m.ttlCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			m.sweepExpiredSandboxes(ctx)
		}
	}
}

func (m *Manager) sweepExpiredSandboxes(ctx context.Context) {
	items, _, err := store.ListTyped[model.Sandbox](ctx, m.deps.Store, model.KindSandbox, store.ListFilter{})
	if err != nil {
		if !reconcile.IsContextDone(ctx, err) {
			m.deps.Log().Warn("sandbox TTL sweep list failed", "error", err)
		}
		return
	}

	now := time.Now().UTC()
	if m.deps.Now != nil {
		now = m.deps.Now().UTC()
	}

	for _, sbx := range items {
		if sbx.Spec.TTLSeconds <= 0 || sbx.DeletionTime != nil {
			continue
		}
		if now.Sub(sbx.CreatedAt) < time.Duration(sbx.Spec.TTLSeconds)*time.Second {
			continue
		}
		if (sbx.Binding == nil || sbx.Binding.NodeID == "") && sbx.HasFinalizer(model.FinalizerSandboxCleanup) {
			if _, err := m.deps.Store.UpdateMeta(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(meta *model.ObjectMeta) error {
				meta.RemoveFinalizer(model.FinalizerSandboxCleanup)
				return nil
			}); err != nil {
				if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) {
					continue
				}
				m.deps.Log().Warn("sandbox TTL strip finalizer failed", "sandbox_id", sbx.ID, "error", err)
				continue
			}
		}
		if _, err := m.deps.Store.Delete(ctx, model.KindSandbox, sbx.ID); err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) {
				continue
			}
			m.deps.Log().Warn("sandbox TTL expiration delete failed", "sandbox_id", sbx.ID, "error", err)
			continue
		}
		m.deps.Log().Info("expired sandbox via ttl_seconds", "sandbox_id", sbx.ID, "ttl_seconds", sbx.Spec.TTLSeconds)
	}
}
