package handlers

import (
	"net/http"
	"runtime"
	"sort"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
	"github.com/Rashid2G/compute/pkg/version"
)

// Health handles GET /api/v1/health.
func (d *Deps) Health(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, api.HealthResponse{
		Status:    "ok",
		Timestamp: time.Now().UTC(),
	})
}

// Ready handles GET /api/v1/ready.
func (d *Deps) Ready(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if d.Store == nil {
		WriteJSON(w, http.StatusServiceUnavailable, api.NewAPIError(api.ErrCodeServiceUnavailable, "store not initialized", TraceID(r)))
		return
	}
	if _, err := d.Store.LatestResourceVersion(r.Context()); err != nil {
		WriteJSON(w, http.StatusServiceUnavailable, api.NewAPIError(api.ErrCodeServiceUnavailable, "store unavailable", TraceID(r)))
		return
	}
	WriteJSON(w, http.StatusOK, api.ReadyResponse{
		Ready:  true,
		Status: "ready",
		Checks: []api.ReadyCheck{
			{
				Name:      "store",
				OK:        true,
				LatencyMs: time.Since(start).Milliseconds(),
			},
		},
		Timestamp: time.Now().UTC(),
	})
}

// Version handles GET /api/v1/version.
func (d *Deps) Version(w http.ResponseWriter, r *http.Request) {
	info := version.Get("computed", "Compute Daemon")
	WriteJSON(w, http.StatusOK, api.VersionInfo{
		Version:    info.Version,
		GitCommit:  info.GitCommit,
		BuildDate:  info.BuildDate,
		GoVersion:  info.GoVersion,
		Platform:   runtime.GOOS + "/" + runtime.GOARCH,
		APIVersion: api.APIVersion,
	})
}

// Capabilities handles GET /api/v1/capabilities.
func (d *Deps) Capabilities(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	runtimes := make(map[model.RuntimeKind]model.RuntimeCapability)
	nodes, _, err := store.ListTyped[model.Node](r.Context(), d.Store, model.KindNode, store.ListFilter{})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	nodesReady := 0
	supportsWG := false
	for i := range nodes {
		if nodes[i].Status.Phase == "Ready" {
			nodesReady++
		}
		if nodes[i].Status.WireGuardPubKey != "" {
			supportsWG = true
		}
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
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })

	resp := api.ClusterCapabilitiesResponse{
		Runtimes:          list,
		SupportsWireGuard: supportsWG,
		SupportsOverlay:   supportsWG,
		Features:          []string{"watch", "volumes", "artifacts", "ingress", "jobs"},
	}
	if p != nil && p.IsAdmin() {
		resp.NodesTotal = len(nodes)
		resp.NodesReady = nodesReady
	}
	WriteJSON(w, http.StatusOK, resp)
}

// Overview handles GET /api/v1/overview (pure read computing api.ClusterOverview).
// Cluster-wide node counts and capacity vectors are gated on admin role.
func (d *Deps) Overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := d.PrincipalFrom(r)
	isAdmin := p != nil && p.IsAdmin()
	filter := d.ListFilterFor(r)

	var nodes []model.Node
	var rv int64
	var err error
	if isAdmin {
		nodes, rv, err = store.ListTyped[model.Node](ctx, d.Store, model.KindNode, store.ListFilter{})
		if err != nil {
			WriteError(w, r, err)
			return
		}
	} else {
		rv, err = d.Store.LatestResourceVersion(ctx)
		if err != nil {
			WriteError(w, r, err)
			return
		}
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
	artFilter := filter
	if !isAdmin {
		artFilter.TenantID = ""
	}
	artifacts, _, err := store.ListTyped[model.Artifact](ctx, d.Store, model.KindArtifact, artFilter)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !isAdmin && p != nil {
		visible := artifacts[:0]
		for i := range artifacts {
			if artifacts[i].TenantID == p.TenantID || artifacts[i].Spec.Visibility == "public" {
				visible = append(visible, artifacts[i])
			}
		}
		artifacts = visible
	}
	migrations, _, err := store.ListTyped[model.Migration](ctx, d.Store, model.KindMigration, filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}

	ov := api.ClusterOverview{
		SandboxesTotal:  len(sandboxes),
		NetworksTotal:   len(networks),
		VolumesTotal:    len(volumes),
		ArtifactsTotal:  len(artifacts),
		ResourceVersion: rv,
	}

	if isAdmin {
		ov.NodesTotal = len(nodes)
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
