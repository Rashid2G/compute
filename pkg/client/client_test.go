package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

func TestConfigSaveLoadProfilesAndEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	t.Setenv(EnvConfigPath, cfgPath)
	t.Setenv(EnvProfile, "")
	t.Setenv(EnvAPIURL, "")
	t.Setenv(EnvAPIToken, "")
	t.Setenv(EnvTenant, "")

	// Missing file returns empty config without error.
	empty, err := LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig missing file: %v", err)
	}
	if p := empty.Resolve(""); p.ServerURL != DefaultServerURL {
		t.Fatalf("expected default server URL %q, got %q", DefaultServerURL, p.ServerURL)
	}

	cfg := &Config{
		CurrentProfile: "home",
		DefaultTenant:  "t-default",
	}
	cfg.SetProfile("home", Profile{
		ServerURL: "http://home.local:8080/",
		Token:     "tok-home",
	})
	cfg.SetProfile("prod", Profile{
		ServerURL:     "https://prod.example.com",
		Token:         "tok-prod",
		DefaultTenant: "t-prod",
	})

	saved, err := SaveConfig(cfg, "")
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if saved != cfgPath {
		t.Fatalf("expected saved path %q, got %q", cfgPath, saved)
	}

	loaded, err := LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	home := loaded.Resolve("")
	if home.ServerURL != "http://home.local:8080" || home.Token != "tok-home" || home.DefaultTenant != "t-default" {
		t.Fatalf("unexpected resolved home profile: %+v", home)
	}

	prod := loaded.Resolve("prod")
	if prod.ServerURL != "https://prod.example.com" || prod.Token != "tok-prod" || prod.DefaultTenant != "t-prod" {
		t.Fatalf("unexpected resolved prod profile: %+v", prod)
	}

	t.Setenv(EnvAPIURL, "https://override.example.com/")
	t.Setenv(EnvAPIToken, "tok-override")
	t.Setenv(EnvTenant, "t-override")
	ov := loaded.Resolve("prod")
	if ov.ServerURL != "https://override.example.com" || ov.Token != "tok-override" || ov.DefaultTenant != "t-override" {
		t.Fatalf("unexpected env-overridden profile: %+v", ov)
	}

	if err := RemoveConfig(""); err != nil {
		t.Fatalf("RemoveConfig: %v", err)
	}
}

func TestClientRESTMethods(t *testing.T) {
	mux := http.NewServeMux()
	checkAuth := func(t *testing.T, r *http.Request) {
		t.Helper()
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("%s %s: expected Bearer test-token, got %q", r.Method, r.URL.Path, got)
		}
		if got := r.Header.Get("X-Compute-Tenant"); got != "ten-1" {
			t.Errorf("%s %s: expected X-Compute-Tenant ten-1, got %q", r.Method, r.URL.Path, got)
		}
	}
	writeJSON := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}

	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.HealthResponse{Status: "ok", Timestamp: time.Now().UTC()})
	})
	mux.HandleFunc("GET /api/v1/ready", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ReadyResponse{Ready: true, Status: "ready"})
	})
	mux.HandleFunc("GET /api/v1/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.VersionInfo{Version: "0.2.0", APIVersion: "v1"})
	})
	mux.HandleFunc("GET /api/v1/overview", func(w http.ResponseWriter, r *http.Request) {
		checkAuth(t, r)
		writeJSON(w, 200, api.ClusterOverview{NodesTotal: 2, NodesReady: 2, SandboxesRunning: 3})
	})
	mux.HandleFunc("POST /api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var req api.LoginRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Username != "alice" || req.Password != "secret" {
			writeJSON(w, 401, api.NewAPIError(api.ErrCodeUnauthenticated, "bad credentials", "tr-1"))
			return
		}
		writeJSON(w, 200, api.LoginResponse{Token: "session-tok", User: model.User{Username: "alice"}})
	})
	mux.HandleFunc("GET /api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		checkAuth(t, r)
		writeJSON(w, 200, model.User{Username: "alice", Role: "admin"})
	})

	// Nodes & tokens
	mux.HandleFunc("GET /api/v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.NodeList{Total: 1, Items: []model.Node{{ObjectMeta: model.ObjectMeta{ID: "n1", Name: "node-1"}}}})
	})
	mux.HandleFunc("GET /api/v1/nodes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Node{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id"), Name: "node-1"}})
	})
	mux.HandleFunc("PATCH /api/v1/nodes/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req api.UpdateNodeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, 200, model.Node{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id")}, Spec: *req.Spec})
	})
	mux.HandleFunc("DELETE /api/v1/nodes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})
	mux.HandleFunc("POST /api/v1/node-tokens", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, api.CreateNodeTokenResponse{Token: model.NodeToken{ObjectMeta: model.ObjectMeta{ID: "nt1"}}, Secret: "sec-1"})
	})
	mux.HandleFunc("GET /api/v1/node-tokens", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.NodeTokenList{Total: 1, Items: []model.NodeToken{{ObjectMeta: model.ObjectMeta{ID: "nt1"}}}})
	})
	mux.HandleFunc("DELETE /api/v1/node-tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})

	// Sandboxes
	mux.HandleFunc("GET /api/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.SandboxList{Total: 1, Items: []model.Sandbox{{ObjectMeta: model.ObjectMeta{ID: "sbx-1", Name: "dev"}}}})
	})
	mux.HandleFunc("POST /api/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var req api.CreateSandboxRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, 201, model.Sandbox{ObjectMeta: model.ObjectMeta{ID: "sbx-1", Name: req.Name}, Spec: req.Spec})
	})
	mux.HandleFunc("POST /api/v1/sandboxes/bulk", func(w http.ResponseWriter, r *http.Request) {
		var req api.BulkCreateSandboxesRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		created := make([]model.Sandbox, 0, req.Count)
		for i := 1; i <= req.Count; i++ {
			created = append(created, model.Sandbox{
				ObjectMeta: model.ObjectMeta{ID: "sbx-" + string(rune('0'+i)), Name: req.NamePrefix},
				Spec:       req.Spec,
			})
		}
		writeJSON(w, 201, api.BulkCreateSandboxesResponse{Created: created})
	})
	mux.HandleFunc("POST /api/v1/sandboxes/bulk-action", func(w http.ResponseWriter, r *http.Request) {
		var req api.BulkSandboxActionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, 200, api.BulkSandboxActionResponse{Action: req.Action, Succeeded: req.SandboxIDs})
	})
	mux.HandleFunc("GET /api/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Sandbox{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id"), Name: "dev"}})
	})
	mux.HandleFunc("PATCH /api/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Sandbox{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id"), Name: "dev-2"}})
	})
	mux.HandleFunc("DELETE /api/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})
	for _, act := range []string{"start", "stop", "pause", "resume", "hibernate"} {
		a := act
		mux.HandleFunc("POST /api/v1/sandboxes/{id}/"+a, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, api.ActionResponse{OK: true, Action: a, ResourceID: r.PathValue("id")})
		})
	}
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ExecResponse{ExitCode: 0, Stdout: []byte("hello\n")})
	})

	// Jobs
	mux.HandleFunc("GET /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.JobList{Total: 1})
	})
	mux.HandleFunc("POST /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.Job{ObjectMeta: model.ObjectMeta{ID: "job-1"}})
	})
	mux.HandleFunc("GET /api/v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Job{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id")}})
	})
	mux.HandleFunc("DELETE /api/v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})

	// Networks
	mux.HandleFunc("GET /api/v1/networks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.NetworkList{Total: 1})
	})
	mux.HandleFunc("POST /api/v1/networks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.Network{ObjectMeta: model.ObjectMeta{ID: "net-1"}})
	})
	mux.HandleFunc("GET /api/v1/networks/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Network{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id")}})
	})
	mux.HandleFunc("DELETE /api/v1/networks/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})
	mux.HandleFunc("GET /api/v1/networks/{id}/endpoints", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.NetworkEndpointList{Total: 2})
	})

	// Volumes
	mux.HandleFunc("GET /api/v1/volumes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.VolumeList{Total: 1})
	})
	mux.HandleFunc("POST /api/v1/volumes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.Volume{ObjectMeta: model.ObjectMeta{ID: "vol-1"}})
	})
	mux.HandleFunc("GET /api/v1/volumes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Volume{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id")}})
	})
	mux.HandleFunc("PATCH /api/v1/volumes/{id}/resize", func(w http.ResponseWriter, r *http.Request) {
		var req api.ResizeVolumeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, 200, model.Volume{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id")}, Spec: model.VolumeSpec{SizeMB: req.SizeMB}})
	})
	mux.HandleFunc("DELETE /api/v1/volumes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})
	mux.HandleFunc("POST /api/v1/volumes/{id}/snapshots", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.VolumeSnapshot{ObjectMeta: model.ObjectMeta{ID: "snap-1"}})
	})
	mux.HandleFunc("GET /api/v1/volumes/{id}/snapshots", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.VolumeSnapshotList{Total: 1})
	})
	mux.HandleFunc("POST /api/v1/volumes/{id}/attach", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.VolumeAttachment{ObjectMeta: model.ObjectMeta{ID: "att-1"}})
	})
	mux.HandleFunc("POST /api/v1/volumes/{id}/detach", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "detach", ResourceID: r.PathValue("id")})
	})

	// Artifacts
	mux.HandleFunc("GET /api/v1/artifacts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ArtifactList{Total: 1})
	})
	mux.HandleFunc("POST /api/v1/artifacts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.Artifact{ObjectMeta: model.ObjectMeta{ID: "art-1"}})
	})
	mux.HandleFunc("GET /api/v1/artifacts/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Artifact{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id")}})
	})
	mux.HandleFunc("DELETE /api/v1/artifacts/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})

	// Migrations
	mux.HandleFunc("GET /api/v1/migrations", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.MigrationList{Total: 1})
	})
	mux.HandleFunc("POST /api/v1/migrations", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.Migration{ObjectMeta: model.ObjectMeta{ID: "mig-1"}})
	})
	mux.HandleFunc("GET /api/v1/migrations/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Migration{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id")}})
	})
	mux.HandleFunc("DELETE /api/v1/migrations/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})

	// Ingress & Ports
	mux.HandleFunc("GET /api/v1/ingress", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.IngressRouteList{Total: 1})
	})
	mux.HandleFunc("POST /api/v1/ingress", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.IngressRoute{ObjectMeta: model.ObjectMeta{ID: "ing-1"}})
	})
	mux.HandleFunc("DELETE /api/v1/ingress/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})
	mux.HandleFunc("GET /api/v1/port-forwards", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.PortForwardList{Total: 1})
	})
	mux.HandleFunc("POST /api/v1/port-forwards", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.PortForward{ObjectMeta: model.ObjectMeta{ID: "pf-1"}})
	})
	mux.HandleFunc("DELETE /api/v1/port-forwards/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New(srv.URL, WithToken("test-token"), WithTenant("ten-1"), WithUserAgent("unit-test"))
	ctx := context.Background()

	if h, err := c.Health(ctx); err != nil || h.Status != "ok" {
		t.Fatalf("Health: %+v, err=%v", h, err)
	}
	if r, err := c.Ready(ctx); err != nil || !r.Ready {
		t.Fatalf("Ready: %+v, err=%v", r, err)
	}
	if v, err := c.Version(ctx); err != nil || v.APIVersion != "v1" {
		t.Fatalf("Version: %+v, err=%v", v, err)
	}
	if ov, err := c.Overview(ctx); err != nil || ov.NodesReady != 2 {
		t.Fatalf("Overview: %+v, err=%v", ov, err)
	}
	if lr, err := c.Login(ctx, api.LoginRequest{Username: "alice", Password: "secret"}); err != nil || lr.Token != "session-tok" {
		t.Fatalf("Login: %+v, err=%v", lr, err)
	}
	if _, err := c.Login(ctx, api.LoginRequest{Username: "alice", Password: "wrong"}); err == nil {
		t.Fatal("expected Login error on wrong password")
	} else {
		var apiErr *api.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeUnauthenticated {
			t.Fatalf("expected unauthenticated APIError, got %T %v", err, err)
		}
	}
	if me, err := c.Me(ctx); err != nil || me.Username != "alice" {
		t.Fatalf("Me: %+v, err=%v", me, err)
	}

	if nl, err := c.ListNodes(ctx); err != nil || nl.Total != 1 {
		t.Fatalf("ListNodes: %+v, err=%v", nl, err)
	}
	if n, err := c.GetNode(ctx, "n1"); err != nil || n.ID != "n1" {
		t.Fatalf("GetNode: %+v, err=%v", n, err)
	}
	if n, err := c.UpdateNode(ctx, "n1", api.UpdateNodeRequest{Spec: &model.NodeSpec{Unschedulable: true}}); err != nil || !n.Spec.Unschedulable {
		t.Fatalf("UpdateNode: %+v, err=%v", n, err)
	}
	if res, err := c.DeleteNode(ctx, "n1"); err != nil || !res.OK {
		t.Fatalf("DeleteNode: %+v, err=%v", res, err)
	}
	if nt, err := c.CreateNodeToken(ctx, api.CreateNodeTokenRequest{Name: "tok"}); err != nil || nt.Secret != "sec-1" {
		t.Fatalf("CreateNodeToken: %+v, err=%v", nt, err)
	}
	if ntl, err := c.ListNodeTokens(ctx); err != nil || ntl.Total != 1 {
		t.Fatalf("ListNodeTokens: %+v, err=%v", ntl, err)
	}
	if res, err := c.DeleteNodeToken(ctx, "nt1"); err != nil || !res.OK {
		t.Fatalf("DeleteNodeToken: %+v, err=%v", res, err)
	}

	if sl, err := c.ListSandboxes(ctx); err != nil || sl.Total != 1 {
		t.Fatalf("ListSandboxes: %+v, err=%v", sl, err)
	}
	if s, err := c.CreateSandbox(ctx, api.CreateSandboxRequest{Name: "dev"}); err != nil || s.Name != "dev" {
		t.Fatalf("CreateSandbox: %+v, err=%v", s, err)
	}
	if bc, err := c.BulkCreateSandboxes(ctx, api.BulkCreateSandboxesRequest{NamePrefix: "dev", Count: 3}); err != nil || len(bc.Created) != 3 {
		t.Fatalf("BulkCreateSandboxes: %+v, err=%v", bc, err)
	}
	if ba, err := c.BulkSandboxAction(ctx, api.BulkSandboxActionRequest{Action: "stop", SandboxIDs: []string{"sbx-1", "sbx-2"}}); err != nil || ba.Action != "stop" || len(ba.Succeeded) != 2 {
		t.Fatalf("BulkSandboxAction: %+v, err=%v", ba, err)
	}
	if s, err := c.GetSandbox(ctx, "sbx-1"); err != nil || s.ID != "sbx-1" {
		t.Fatalf("GetSandbox: %+v, err=%v", s, err)
	}
	if s, err := c.UpdateSandbox(ctx, "sbx-1", api.UpdateSandboxRequest{}); err != nil || s.Name != "dev-2" {
		t.Fatalf("UpdateSandbox: %+v, err=%v", s, err)
	}
	for name, fn := range map[string]func(context.Context, string) (*api.ActionResponse, error){
		"start":     c.StartSandbox,
		"stop":      c.StopSandbox,
		"pause":     c.PauseSandbox,
		"resume":    c.ResumeSandbox,
		"hibernate": c.HibernateSandbox,
		"delete":    c.DeleteSandbox,
	} {
		if res, err := fn(ctx, "sbx-1"); err != nil || !res.OK || res.Action != name {
			t.Fatalf("Sandbox %s: %+v, err=%v", name, res, err)
		}
	}
	if ex, err := c.ExecSandbox(ctx, "sbx-1", api.ExecRequest{Command: []string{"echo", "hello"}}); err != nil || string(ex.Stdout) != "hello\n" {
		t.Fatalf("ExecSandbox: %+v, err=%v", ex, err)
	}

	if jl, err := c.ListJobs(ctx); err != nil || jl.Total != 1 {
		t.Fatalf("ListJobs: %+v, err=%v", jl, err)
	}
	if j, err := c.CreateJob(ctx, api.CreateJobRequest{Name: "build"}); err != nil || j.ID != "job-1" {
		t.Fatalf("CreateJob: %+v, err=%v", j, err)
	}
	if j, err := c.GetJob(ctx, "job-1"); err != nil || j.ID != "job-1" {
		t.Fatalf("GetJob: %+v, err=%v", j, err)
	}
	if res, err := c.DeleteJob(ctx, "job-1"); err != nil || !res.OK {
		t.Fatalf("DeleteJob: %+v, err=%v", res, err)
	}

	if nl, err := c.ListNetworks(ctx); err != nil || nl.Total != 1 {
		t.Fatalf("ListNetworks: %+v, err=%v", nl, err)
	}
	if n, err := c.CreateNetwork(ctx, api.CreateNetworkRequest{Name: "lan"}); err != nil || n.ID != "net-1" {
		t.Fatalf("CreateNetwork: %+v, err=%v", n, err)
	}
	if n, err := c.GetNetwork(ctx, "net-1"); err != nil || n.ID != "net-1" {
		t.Fatalf("GetNetwork: %+v, err=%v", n, err)
	}
	if eps, err := c.ListNetworkEndpoints(ctx, "net-1"); err != nil || eps.Total != 2 {
		t.Fatalf("ListNetworkEndpoints: %+v, err=%v", eps, err)
	}
	if res, err := c.DeleteNetwork(ctx, "net-1"); err != nil || !res.OK {
		t.Fatalf("DeleteNetwork: %+v, err=%v", res, err)
	}

	if vl, err := c.ListVolumes(ctx); err != nil || vl.Total != 1 {
		t.Fatalf("ListVolumes: %+v, err=%v", vl, err)
	}
	if v, err := c.CreateVolume(ctx, api.CreateVolumeRequest{Name: "data"}); err != nil || v.ID != "vol-1" {
		t.Fatalf("CreateVolume: %+v, err=%v", v, err)
	}
	if v, err := c.GetVolume(ctx, "vol-1"); err != nil || v.ID != "vol-1" {
		t.Fatalf("GetVolume: %+v, err=%v", v, err)
	}
	if v, err := c.ResizeVolume(ctx, "vol-1", api.ResizeVolumeRequest{SizeMB: 4096}); err != nil || v.Spec.SizeMB != 4096 {
		t.Fatalf("ResizeVolume: %+v, err=%v", v, err)
	}
	if sn, err := c.CreateVolumeSnapshot(ctx, "vol-1", api.CreateVolumeSnapshotRequest{Name: "s1"}); err != nil || sn.ID != "snap-1" {
		t.Fatalf("CreateVolumeSnapshot: %+v, err=%v", sn, err)
	}
	if snl, err := c.ListVolumeSnapshots(ctx, "vol-1"); err != nil || snl.Total != 1 {
		t.Fatalf("ListVolumeSnapshots: %+v, err=%v", snl, err)
	}
	if att, err := c.AttachVolume(ctx, "vol-1", api.AttachVolumeRequest{SandboxID: "sbx-1", MountPath: "/data"}); err != nil || att.ID != "att-1" {
		t.Fatalf("AttachVolume: %+v, err=%v", att, err)
	}
	if res, err := c.DetachVolume(ctx, "vol-1"); err != nil || !res.OK {
		t.Fatalf("DetachVolume: %+v, err=%v", res, err)
	}
	if res, err := c.DeleteVolume(ctx, "vol-1"); err != nil || !res.OK {
		t.Fatalf("DeleteVolume: %+v, err=%v", res, err)
	}

	if al, err := c.ListArtifacts(ctx); err != nil || al.Total != 1 {
		t.Fatalf("ListArtifacts: %+v, err=%v", al, err)
	}
	if a, err := c.CreateArtifact(ctx, api.CreateArtifactRequest{Name: "ubuntu"}); err != nil || a.ID != "art-1" {
		t.Fatalf("CreateArtifact: %+v, err=%v", a, err)
	}
	if a, err := c.GetArtifact(ctx, "art-1"); err != nil || a.ID != "art-1" {
		t.Fatalf("GetArtifact: %+v, err=%v", a, err)
	}
	if res, err := c.DeleteArtifact(ctx, "art-1"); err != nil || !res.OK {
		t.Fatalf("DeleteArtifact: %+v, err=%v", res, err)
	}

	if ml, err := c.ListMigrations(ctx); err != nil || ml.Total != 1 {
		t.Fatalf("ListMigrations: %+v, err=%v", ml, err)
	}
	if m, err := c.CreateMigration(ctx, api.CreateMigrationRequest{Name: "m1"}); err != nil || m.ID != "mig-1" {
		t.Fatalf("CreateMigration: %+v, err=%v", m, err)
	}
	if m, err := c.GetMigration(ctx, "mig-1"); err != nil || m.ID != "mig-1" {
		t.Fatalf("GetMigration: %+v, err=%v", m, err)
	}
	if res, err := c.DeleteMigration(ctx, "mig-1"); err != nil || !res.OK {
		t.Fatalf("DeleteMigration: %+v, err=%v", res, err)
	}

	if il, err := c.ListIngressRoutes(ctx); err != nil || il.Total != 1 {
		t.Fatalf("ListIngressRoutes: %+v, err=%v", il, err)
	}
	if ing, err := c.CreateIngressRoute(ctx, api.CreateIngressRouteRequest{Name: "web"}); err != nil || ing.ID != "ing-1" {
		t.Fatalf("CreateIngressRoute: %+v, err=%v", ing, err)
	}
	if res, err := c.DeleteIngressRoute(ctx, "ing-1"); err != nil || !res.OK {
		t.Fatalf("DeleteIngressRoute: %+v, err=%v", res, err)
	}
	if pl, err := c.ListPortForwards(ctx); err != nil || pl.Total != 1 {
		t.Fatalf("ListPortForwards: %+v, err=%v", pl, err)
	}
	if pf, err := c.CreatePortForward(ctx, api.CreatePortForwardRequest{Name: "ssh"}); err != nil || pf.ID != "pf-1" {
		t.Fatalf("CreatePortForward: %+v, err=%v", pf, err)
	}
	if res, err := c.DeletePortForward(ctx, "pf-1"); err != nil || !res.OK {
		t.Fatalf("DeletePortForward: %+v, err=%v", res, err)
	}
}

func TestClientWatchAndConsole(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/watch", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("kind") != string(model.KindSandbox) || r.URL.Query().Get("since_rv") != "7" {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ev := model.WatchEvent{
			Type:            model.WatchEventAdded,
			Kind:            model.KindSandbox,
			ResourceVersion: 8,
			ObjectID:        "sbx-42",
		}
		data, _ := json.Marshal(ev)
		_ = conn.Write(r.Context(), websocket.MessageText, data)
		time.Sleep(50 * time.Millisecond)
	})
	mux.HandleFunc("GET /api/v1/sandboxes/{id}/console", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("rows") != "40" || r.URL.Query().Get("cols") != "120" {
			http.Error(w, "bad dimensions", http.StatusBadRequest)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		// Echo input frame and resize frame back to verify round-trip.
		for range 2 {
			mt, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			_ = conn.Write(r.Context(), mt, data)
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New(srv.URL, WithToken("tok"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ch, err := c.Watch(ctx, model.KindSandbox, 7)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("watch channel closed early")
		}
		if ev.ObjectID != "sbx-42" || ev.ResourceVersion != 8 || ev.Type != model.WatchEventAdded {
			t.Fatalf("unexpected watch event: %+v", ev)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for watch event")
	}

	sess, err := c.OpenConsole(ctx, "sbx-42", 40, 120)
	if err != nil {
		t.Fatalf("OpenConsole: %v", err)
	}
	defer sess.Close()

	if err := sess.Write(ctx, []byte("ls\n")); err != nil {
		t.Fatalf("Console Write: %v", err)
	}
	mt, data, err := sess.Read(ctx)
	if err != nil || mt != websocket.MessageBinary || string(data) != "ls\n" {
		t.Fatalf("Console Read input echo: mt=%v data=%q err=%v", mt, data, err)
	}

	if err := sess.Resize(ctx, 50, 140); err != nil {
		t.Fatalf("Console Resize: %v", err)
	}
	mt, data, err = sess.Read(ctx)
	if err != nil || mt != websocket.MessageText || !strings.Contains(string(data), `"rows":50`) {
		t.Fatalf("Console Read resize echo: mt=%v data=%q err=%v", mt, data, err)
	}
}
