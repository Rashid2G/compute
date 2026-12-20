package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
)

func TestDaemonClient_GetCapabilities(t *testing.T) {
	var gotAuth, gotAPIKey, gotPath, gotMethod string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("X-API-Key")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ClusterCapabilitiesResponse{
			DefaultRuntime:  "firecracker",
			ProtocolVersion: 2,
			Runtimes: map[string]api.RuntimeCapability{
				"firecracker": {
					Kind:              "firecracker",
					Available:         true,
					Version:           "1.7.0",
					RequiresKVM:       true,
					SupportsSuspend:   true,
					SupportsConsole:   true,
					SupportsBridgeNet: true,
				},
				"qemu": {
					Kind:              "qemu",
					Available:         false,
					RequiresKVM:       true,
					ReasonUnavailable: "qemu-system-x86_64 not installed",
				},
				"podman": {
					Kind:            "podman",
					Available:       true,
					Version:         "5.0.2",
					RequiresKVM:     false,
					SupportsSuspend: false,
				},
			},
			DefaultImages: map[string]string{
				"firecracker": "ubuntu-24.04",
				"podman":      "alpine:3.20",
			},
			SchedulingPolicy: api.ClusterSchedulingPolicy{
				Strategy:               "least_loaded",
				CPUWeight:              0.5,
				MemoryWeight:           0.4,
				DiskWeight:             0.1,
				CPUSoftOvercommitRatio: 2.0,
				CPUHardOvercommitRatio: 4.0,
				MemoryHardGuarantee:    true,
			},
			Features: []string{"live_migration", "shared_networks"},
		})
	}))
	defer srv.Close()

	c := NewDaemonClientWithAuth(srv.URL, "mfk_test_secret")
	caps, err := c.GetCapabilities(context.Background())
	if err != nil {
		t.Fatalf("GetCapabilities failed: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/v1/capabilities" {
		t.Fatalf("unexpected request: %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer mfk_test_secret" || gotAPIKey != "mfk_test_secret" {
		t.Fatalf("unexpected auth headers: Authorization=%q X-API-Key=%q", gotAuth, gotAPIKey)
	}
	if caps.DefaultRuntime != "firecracker" || caps.ProtocolVersion != 2 {
		t.Fatalf("unexpected capabilities header: %+v", caps)
	}
	if !caps.Runtimes["firecracker"].Available || caps.Runtimes["firecracker"].Version != "1.7.0" {
		t.Fatalf("unexpected firecracker capability: %+v", caps.Runtimes["firecracker"])
	}
	if caps.Runtimes["qemu"].Available || caps.Runtimes["qemu"].ReasonUnavailable != "qemu-system-x86_64 not installed" {
		t.Fatalf("unexpected qemu capability: %+v", caps.Runtimes["qemu"])
	}
	if caps.DefaultImages["podman"] != "alpine:3.20" {
		t.Fatalf("unexpected default images: %+v", caps.DefaultImages)
	}
	if caps.SchedulingPolicy.Strategy != "least_loaded" || !caps.SchedulingPolicy.MemoryHardGuarantee {
		t.Fatalf("unexpected scheduling policy: %+v", caps.SchedulingPolicy)
	}
}

func TestDaemonClient_NetworksCRUD(t *testing.T) {
	var createdReq CreateNetworkRequest
	var deletedForce string

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/networks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			if err := json.NewDecoder(r.Body).Decode(&createdReq); err != nil {
				t.Errorf("decode create network: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(NetworkRecord{
				ID:         "net-1",
				Name:       createdReq.Name,
				CIDR:       createdReq.CIDR,
				GatewayIP:  "10.200.1.1",
				EgressMode: createdReq.EgressMode,
				DNSEnabled: createdReq.DNSEnabled != nil && *createdReq.DNSEnabled,
			})
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode([]*NetworkRecord{
				{ID: "net-1", Name: "appnet", CIDR: "10.200.1.0/24", GatewayIP: "10.200.1.1", EgressMode: "nat", DNSEnabled: true, AllocationsCount: 2},
			})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/api/v1/networks/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			deletedForce = r.URL.Query().Get("force")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/allocations") {
			_ = json.NewEncoder(w).Encode([]*NetworkAllocation{
				{VMID: "vm-1", VMName: "web", IP: "10.200.1.2", Status: "active"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(NetworkDetail{
			NetworkRecord: NetworkRecord{ID: "net-1", Name: "appnet", CIDR: "10.200.1.0/24", GatewayIP: "10.200.1.1", EgressMode: "nat", DNSEnabled: true},
			Allocations:   []*NetworkAllocation{{VMID: "vm-1", VMName: "web", IP: "10.200.1.2"}},
			DNSNames:      []string{"web.appnet.internal"},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewDaemonClientWithAuth(srv.URL, "token-net")
	ctx := context.Background()

	dnsEnabled := true
	created, err := c.CreateNetwork(ctx, CreateNetworkRequest{
		Name:       "appnet",
		CIDR:       "10.200.1.0/24",
		EgressMode: "nat",
		DNSEnabled: &dnsEnabled,
	})
	if err != nil {
		t.Fatalf("CreateNetwork failed: %v", err)
	}
	if created.ID != "net-1" || created.Name != "appnet" || !created.DNSEnabled {
		t.Fatalf("unexpected created network: %+v", created)
	}

	nets, err := c.ListNetworks(ctx)
	if err != nil {
		t.Fatalf("ListNetworks failed: %v", err)
	}
	if len(nets) != 1 || nets[0].AllocationsCount != 2 {
		t.Fatalf("unexpected networks list: %+v", nets)
	}

	detail, err := c.GetNetwork(ctx, "appnet")
	if err != nil {
		t.Fatalf("GetNetwork failed: %v", err)
	}
	if len(detail.Allocations) != 1 || len(detail.DNSNames) != 1 {
		t.Fatalf("unexpected network detail: %+v", detail)
	}

	allocs, err := c.ListNetworkAllocationsByNetwork(ctx, "appnet")
	if err != nil {
		t.Fatalf("ListNetworkAllocationsByNetwork failed: %v", err)
	}
	if len(allocs) != 1 || allocs[0].IP != "10.200.1.2" {
		t.Fatalf("unexpected allocations: %+v", allocs)
	}

	if err := c.DeleteNetwork(ctx, "appnet", true); err != nil {
		t.Fatalf("DeleteNetwork failed: %v", err)
	}
	if deletedForce != "true" {
		t.Fatalf("expected force=true, got %q", deletedForce)
	}
}

func TestDaemonClient_NodeInvites(t *testing.T) {
	var gotReq CreateNodeInviteRequest
	expires := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/nodes/invites", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodPost:
			if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
				t.Errorf("decode invite req: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "inv-1",
				"token":        "mfi_inv1_secret",
				"token_prefix": "mfi_inv1",
				"name":         gotReq.Name,
				"pool_id":      gotReq.PoolID,
				"runtimes":     gotReq.Runtimes,
				"reusable":     gotReq.Reusable,
				"max_uses":     gotReq.MaxUses,
				"expires_at":   expires.Format(time.RFC3339),
				"created_at":   expires.Add(-24 * time.Hour).Unix(),
			})
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"invites": []map[string]any{
					{
						"id":         "inv-1",
						"pool_id":    "gpu",
						"expires_at": expires.UnixMilli(),
					},
				},
			})
		}
	})
	mux.HandleFunc("/api/v1/nodes/invites/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewDaemonClientWithAuth(srv.URL, "admin-key")
	ctx := context.Background()

	inv, err := c.CreateNodeInvite(ctx, CreateNodeInviteRequest{
		Name:             "edge-1",
		PoolID:           "gpu",
		Labels:           map[string]string{"zone": "us-west"},
		Runtimes:         []string{"firecracker", "podman"},
		Reusable:         true,
		MaxUses:          3,
		ExpiresInSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("CreateNodeInvite failed: %v", err)
	}
	if inv.ID != "inv-1" || inv.Token != "mfi_inv1_secret" || !inv.ExpiresAt.Equal(expires) {
		t.Fatalf("unexpected invite: %+v", inv)
	}
	if inv.CreatedAt.IsZero() {
		t.Fatalf("expected CreatedAt parsed from unix seconds")
	}
	if gotReq.Labels["zone"] != "us-west" || gotReq.MaxUses != 3 {
		t.Fatalf("unexpected request sent: %+v", gotReq)
	}

	listed, err := c.ListNodeInvites(ctx)
	if err != nil {
		t.Fatalf("ListNodeInvites failed: %v", err)
	}
	if len(listed) != 1 || !listed[0].ExpiresAt.Equal(expires) {
		t.Fatalf("unexpected listed invites: %+v", listed)
	}

	if err := c.RevokeNodeInvite(ctx, "inv-1"); err != nil {
		t.Fatalf("RevokeNodeInvite failed: %v", err)
	}
}

func TestDaemonClient_AuthAndErrorHandling(t *testing.T) {
	t.Run("explicit auth ignores env key", func(t *testing.T) {
		t.Setenv("COMPUTE_API_KEY", "env-should-not-be-used")

		var gotAuth, gotAPIKey string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotAPIKey = r.Header.Get("X-API-Key")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_runtime":"firecracker","runtimes":{}}`))
		}))
		defer srv.Close()

		c := NewDaemonClientWithAuth(srv.URL, "explicit-key")
		if _, err := c.GetCapabilities(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotAuth != "Bearer explicit-key" || gotAPIKey != "explicit-key" {
			t.Fatalf("got Authorization=%q X-API-Key=%q", gotAuth, gotAPIKey)
		}

		// Empty explicit key also omits auth headers rather than reading env.
		cEmpty := NewDaemonClientWithAuth(srv.URL, "")
		if _, err := cEmpty.GetCapabilities(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotAuth != "" || gotAPIKey != "" {
			t.Fatalf("expected empty auth headers, got Authorization=%q X-API-Key=%q", gotAuth, gotAPIKey)
		}

		// Default constructor picks up COMPUTE_API_KEY.
		cEnv := NewDaemonClient(srv.URL)
		if _, err := cEnv.GetCapabilities(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotAuth != "Bearer env-should-not-be-used" || gotAPIKey != "env-should-not-be-used" {
			t.Fatalf("expected env auth headers, got Authorization=%q X-API-Key=%q", gotAuth, gotAPIKey)
		}
	})

	t.Run("structured and plain HTTP errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/capabilities":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
			case "/api/v1/networks/missing":
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"network not found"}`))
			case "/api/v1/networks":
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte("upstream down"))
			}
		}))
		defer srv.Close()

		c := NewDaemonClientWithAuth(srv.URL, "bad-key")
		ctx := context.Background()

		_, err := c.GetCapabilities(ctx)
		if err == nil {
			t.Fatal("expected error for 401")
		}
		var httpErr *DaemonHTTPError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected DaemonHTTPError 401, got %T: %v", err, err)
		}
		if IsNotFoundError(err) {
			t.Fatal("401 must not be treated as not found")
		}
		if !strings.Contains(err.Error(), "invalid api key") {
			t.Fatalf("unexpected error message: %v", err)
		}

		_, err = c.GetNetwork(ctx, "missing")
		if !IsNotFoundError(err) {
			t.Fatalf("expected IsNotFoundError true for 404, got %v", err)
		}

		_, err = c.ListNetworks(ctx)
		if err == nil || !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadGateway {
			t.Fatalf("expected DaemonHTTPError 502, got %v", err)
		}
		if !strings.Contains(err.Error(), "upstream down") {
			t.Fatalf("unexpected plain error message: %v", err)
		}
	})
}

func TestDaemonClient_ProjectEnvs(t *testing.T) {
	var gotResolve ProjectEnvResolveRequest
	var gotRelease map[string]string
	var gotReady map[string]any
	var gotPrune ProjectEnvPruneRequest
	var rebuiltID, deletedID string

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/project-envs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET /api/v1/project-envs, got %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]*ProjectEnvRecord{
			{
				ID:          "penv_1",
				ProjectName: "demo",
				EnvHash:     "env_abc",
				Runtime:     "firecracker",
				Arch:        "amd64",
				Status:      "ready",
				SizeBytes:   4096,
			},
		})
	})
	mux.HandleFunc("/api/v1/project-envs/resolve", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST resolve, got %s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotResolve); err != nil {
			t.Errorf("decode resolve: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ProjectEnvResolveResponse{
			Environment: &ProjectEnvRecord{
				ID:          "penv_1",
				ProjectName: gotResolve.ProjectName,
				EnvHash:     gotResolve.EnvHash,
				Runtime:     gotResolve.Runtime,
				Arch:        gotResolve.Arch,
				Status:      "ready",
			},
			CacheHit:      true,
			WarmVMID:      "vm-warm-1",
			LeaseAcquired: true,
			LeaseToken:    "tok_123",
			TargetArch:    "amd64",
		})
	})
	mux.HandleFunc("/api/v1/project-envs/penv_1/release-lease", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST release-lease, got %s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotRelease); err != nil {
			t.Errorf("decode release-lease: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/v1/project-envs/penv_1/ready", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST ready, got %s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotReady); err != nil {
			t.Errorf("decode ready: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ProjectEnvRecord{
			ID:          "penv_1",
			ArtifactRef: "vm-warm-1",
			SizeBytes:   2048,
			Status:      "ready",
		})
	})
	mux.HandleFunc("/api/v1/project-envs/penv_1/rebuild", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST rebuild, got %s", r.Method)
		}
		rebuiltID = "penv_1"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ProjectEnvRecord{
			ID:     "penv_1",
			Status: "rebuilding",
		})
	})
	mux.HandleFunc("/api/v1/project-envs/penv_1", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("expected DELETE project env, got %s", r.Method)
		}
		deletedID = "penv_1"
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/v1/project-envs/prune", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST prune, got %s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotPrune); err != nil {
			t.Errorf("decode prune: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ProjectEnvPruneResponse{
			PrunedCount: 2,
			FreedBytes:  8192,
			PrunedIDs:   []string{"penv_old_1", "penv_old_2"},
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewDaemonClientWithAuth(srv.URL, "mfk_test")
	ctx := context.Background()

	list, err := c.ListProjectEnvs(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "penv_1" {
		t.Fatalf("ListProjectEnvs unexpected: %+v, err=%v", list, err)
	}

	res, err := c.ResolveProjectEnv(ctx, ProjectEnvResolveRequest{
		ProjectName: "demo",
		ProjectKey:  "demo-1234",
		EnvHash:     "env_abc",
		Runtime:     "firecracker",
		Arch:        "amd64",
		Lifecycle:   "warm",
	})
	if err != nil || !res.CacheHit || res.WarmVMID != "vm-warm-1" || !res.LeaseAcquired || res.LeaseToken != "tok_123" {
		t.Fatalf("ResolveProjectEnv unexpected: %+v, err=%v", res, err)
	}
	if gotResolve.ProjectKey != "demo-1234" || gotResolve.EnvHash != "env_abc" {
		t.Fatalf("unexpected resolve request payload: %+v", gotResolve)
	}

	if err := c.ReleaseProjectEnvLease(ctx, "penv_1", "demo-1234", "tok_123"); err != nil {
		t.Fatalf("ReleaseProjectEnvLease failed: %v", err)
	}
	if gotRelease["project_key"] != "demo-1234" || gotRelease["lease_token"] != "tok_123" {
		t.Fatalf("unexpected release payload: %+v", gotRelease)
	}

	readyRec, err := c.MarkProjectEnvReady(ctx, "penv_1", "vm-warm-1", 2048)
	if err != nil || readyRec.Status != "ready" || readyRec.ArtifactRef != "vm-warm-1" {
		t.Fatalf("MarkProjectEnvReady unexpected: %+v, err=%v", readyRec, err)
	}
	if gotReady["artifact_ref"] != "vm-warm-1" || gotReady["status"] != "ready" || gotReady["size_bytes"] != float64(2048) {
		t.Fatalf("unexpected ready payload: %+v", gotReady)
	}

	rebuiltRec, err := c.RebuildProjectEnv(ctx, "penv_1")
	if err != nil || rebuiltRec.Status != "rebuilding" || rebuiltID != "penv_1" {
		t.Fatalf("RebuildProjectEnv unexpected: %+v, rebuiltID=%q, err=%v", rebuiltRec, rebuiltID, err)
	}

	if err := c.DeleteProjectEnv(ctx, "penv_1"); err != nil || deletedID != "penv_1" {
		t.Fatalf("DeleteProjectEnv unexpected: deletedID=%q, err=%v", deletedID, err)
	}

	pruned, err := c.PruneProjectEnvs(ctx, ProjectEnvPruneRequest{MaxCacheGB: 10, TTLHours: 72})
	if err != nil || pruned.PrunedCount != 2 || pruned.FreedBytes != 8192 {
		t.Fatalf("PruneProjectEnvs unexpected: %+v, err=%v", pruned, err)
	}
	if gotPrune.MaxCacheGB != 10 || gotPrune.TTLHours != 72 {
		t.Fatalf("unexpected prune payload: %+v", gotPrune)
	}
}
