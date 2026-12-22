package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/pkg/api"
)

func TestCapabilitiesEndpoint_AggregatesClusterRuntimes(t *testing.T) {
	store, err := db.NewStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	cfg := config.DefaultConfig()
	cfg.Server.Mode = config.ModeMaster
	srv := NewMasterServer(store, cfg)

	now := time.Now().UTC()
	// Add a non-KVM container-only ready worker.
	podmanCaps, _ := json.Marshal(map[string]any{
		"protocol_version": 2,
		"features":         []string{"multi_runtime", "virtual_networks", "node_dns"},
		"runtimes": map[string]api.RuntimeCapability{
			"firecracker": {Kind: "firecracker", Available: false, RequiresKVM: true, ReasonUnavailable: "/dev/kvm not present"},
			"qemu":        {Kind: "qemu", Available: false, RequiresKVM: true, ReasonUnavailable: "/dev/kvm not present"},
			"podman":      {Kind: "podman", Available: true, Version: "4.9.3", SupportsDiskExport: true, SupportsConsole: true, SupportsBridgeNet: true},
		},
	})
	if err := store.SaveWorkerNode(context.Background(), &db.WorkerNode{
		ID:               "nod_podman_vps",
		Name:             "vps-01",
		PoolID:           "default",
		Status:           "ready",
		Arch:             "amd64",
		TotalVCPUs:       4,
		TotalMemMB:       8192,
		TotalDiskMB:      50000,
		CapabilitiesJSON: string(podmanCaps),
		LastHeartbeat:    &now,
	}); err != nil {
		t.Fatalf("SaveWorkerNode: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/capabilities status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got api.ClusterCapabilitiesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if got.DefaultRuntime != "podman" {
		t.Fatalf("expected default_runtime=podman on container-only cluster, got %q", got.DefaultRuntime)
	}
	if got.ProtocolVersion != 2 {
		t.Fatalf("expected protocol_version=2, got %d", got.ProtocolVersion)
	}
	if !got.Runtimes["podman"].Available || got.Runtimes["podman"].Version != "4.9.3" {
		t.Fatalf("expected podman available v4.9.3, got %+v", got.Runtimes["podman"])
	}
	if got.Runtimes["firecracker"].Available {
		t.Fatalf("expected firecracker unavailable, got %+v", got.Runtimes["firecracker"])
	}
	if got.Runtimes["firecracker"].ReasonUnavailable != "/dev/kvm not present" {
		t.Fatalf("expected firecracker reason '/dev/kvm not present', got %q", got.Runtimes["firecracker"].ReasonUnavailable)
	}
	if got.DefaultImages["podman"] != config.DefaultPodmanImageName {
		t.Fatalf("expected default podman image %q, got %q", config.DefaultPodmanImageName, got.DefaultImages["podman"])
	}

	// Verify /api/v1/nodes alias works alongside /api/v1/workers.
	nodeReq := httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
	nodeRec := httptest.NewRecorder()
	srv.ServeHTTP(nodeRec, nodeReq)
	if nodeRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/nodes status=%d body=%s", nodeRec.Code, nodeRec.Body.String())
	}
}
