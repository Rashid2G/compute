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
)

// Re-export shared controller interfaces and dependencies for callers of internal/controller.
type (
	Controller = reconcile.Controller
	Deps       = reconcile.Deps
)

// ManagerOptions configures optional per-controller settings on Manager.
type ManagerOptions struct {
	Now       func() time.Time
	Node      node.Options
	Artifact  artifact.Options
	Migration migration.Options
	Ingress   ingress.Options
}

// Manager runs all 7 level-triggered Compute controllers under a single root context and errgroup.
type Manager struct {
	deps        Deps
	controllers []Controller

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
	jobCtrl := job.New(deps)
	netCtrl := network.New(deps)
	volCtrl := volume.New(deps)
	artCtrl := artifact.New(deps, opts.Artifact)
	migCtrl := migration.New(deps, opts.Migration)
	ingCtrl := ingress.New(deps, opts.Ingress)

	return &Manager{
		deps:      deps,
		Node:      nodeCtrl,
		Job:       jobCtrl,
		Network:   netCtrl,
		Volume:    volCtrl,
		Artifact:  artCtrl,
		Migration: migCtrl,
		Ingress:   ingCtrl,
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
// until ctx is cancelled or any controller returns a fatal error.
func (m *Manager) Run(ctx context.Context) error {
	log := m.deps.Log()
	g, gctx := errgroup.WithContext(ctx)
	for _, c := range m.controllers {
		ctrl := c
		g.Go(func() error {
			log.Info("starting controller", "controller", ctrl.Name())
			err := ctrl.Run(gctx)
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Error("controller stopped with error", "controller", ctrl.Name(), "error", err)
				return err
			}
			log.Info("controller stopped", "controller", ctrl.Name())
			return nil
		})
	}
	if err := g.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
