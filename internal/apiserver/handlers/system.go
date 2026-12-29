package handlers

import (
	"net/http"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
	"github.com/Rashid2G/compute/pkg/version"
)

// Health handles GET /api/v1/health.
func (d *Deps) Health(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
	})
}

// Ready handles GET /api/v1/ready.
func (d *Deps) Ready(w http.ResponseWriter, r *http.Request) {
	if d.Store == nil {
		WriteJSON(w, http.StatusServiceUnavailable, api.NewAPIError(api.ErrCodeServiceUnavailable, "store not initialized", TraceID(r)))
		return
	}
	rv, err := d.Store.LatestResourceVersion(r.Context())
	if err != nil {
		WriteJSON(w, http.StatusServiceUnavailable, api.NewAPIError(api.ErrCodeServiceUnavailable, err.Error(), TraceID(r)))
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"ready":            true,
		"status":           "ready",
		"resource_version": rv,
	})
}

// Version handles GET /api/v1/version.
func (d *Deps) Version(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, struct {
		version.Info
		APIVersion string `json:"api_version"`
	}{
		Info:       version.Get("computed", "Compute Daemon"),
		APIVersion: api.APIVersion,
	})
}

// Capabilities handles GET /api/v1/capabilities.
func (d *Deps) Capabilities(w http.ResponseWriter, r *http.Request) {
	runtimes := make(map[model.RuntimeKind]model.RuntimeCapability)
	nodes, rv, err := store.ListTyped[model.Node](r.Context(), d.Store, model.KindNode, store.ListFilter{})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	for i := range nodes {
		for _, rc := range nodes[i].Status.Runtimes {
			existing, ok := runtimes[rc.Name]
			if !ok || (rc.Available && !existing.Available) {
				runtimes[rc.Name] = rc
			}
		}
	}
	list := make([]model.RuntimeCapability, 0, len(runtimes))
	for _, rc := range runtimes {
		list = append(list, rc)
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"api_version":      api.APIVersion,
		"runtimes":         list,
		"nodes_total":      len(nodes),
		"resource_version": rv,
	})
}

// Overview handles GET /api/v1/overview (pure read computing api.ClusterOverview).
func (d *Deps) Overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	filter := d.ListFilterFor(r)

	nodes, rv, err := store.ListTyped[model.Node](ctx, d.Store, model.KindNode, store.ListFilter{})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	sandboxes, _, err := store.ListTyped[model.Sandbox](ctx, d.Store, model.KindSandbox, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	jobs, _, err := store.ListTyped[model.Job](ctx, d.Store, model.KindJob, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	networks, _, err := store.ListTyped[model.Network](ctx, d.Store, model.KindNetwork, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	volumes, _, err := store.ListTyped[model.Volume](ctx, d.Store, model.KindVolume, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	artifacts, _, err := store.ListTyped[model.Artifact](ctx, d.Store, model.KindArtifact, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	migrations, _, err := store.ListTyped[model.Migration](ctx, d.Store, model.KindMigration, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	ov := api.ClusterOverview{
		NodesTotal:      len(nodes),
		SandboxesTotal:  len(sandboxes),
		NetworksTotal:   len(networks),
		VolumesTotal:    len(volumes),
		ArtifactsTotal:  len(artifacts),
		ResourceVersion: rv,
	}

	for i := range nodes {
		n := &nodes[i]
		if n.Status.Phase == "Ready" {
			ov.NodesReady++
		}
		ov.Capacity = ov.Capacity.Add(n.Status.Capacity)
		ov.Allocatable = ov.Allocatable.Add(n.Status.Allocatable)
		ov.Allocated = ov.Allocated.Add(n.Status.Allocated)
		ov.ActualUsage = ov.ActualUsage.Add(n.Status.ActualUsage)
	}
	for i := range sandboxes {
		if sandboxes[i].Status.Phase == "Running" {
			ov.SandboxesRunning++
		}
	}
	for i := range jobs {
		p := jobs[i].Status.Phase
		if p == "Pending" || p == "Running" || p == "Active" {
			ov.JobsActive++
		}
	}
	for i := range migrations {
		p := migrations[i].Status.Phase
		if p != "Completed" && p != "Succeeded" && p != "Failed" {
			ov.MigrationsActive++
		}
	}

	WriteJSON(w, http.StatusOK, ov)
}

// ServeMetrics handles GET /metrics using the telemetry Prometheus registry.
func (d *Deps) ServeMetrics(w http.ResponseWriter, r *http.Request) {
	if d.Metrics == nil || d.Metrics.Registry == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	d.Metrics.Registry.Handler().ServeHTTP(w, r)
}
