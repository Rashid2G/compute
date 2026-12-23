package main

import (
	"bytes"
	"encoding/json"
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

func newMockServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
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
		writeJSON(w, 200, api.ClusterOverview{
			NodesTotal:       2,
			NodesReady:       2,
			SandboxesTotal:   3,
			SandboxesRunning: 2,
			JobsActive:       1,
			NetworksTotal:    1,
			VolumesTotal:     2,
			ArtifactsTotal:   4,
			Allocatable:      model.ResourceVector{MilliVCPU: 8000, MemoryMB: 16384, DiskMB: 100000},
			Allocated:        model.ResourceVector{MilliVCPU: 2000, MemoryMB: 4096, DiskMB: 16384},
		})
	})

	// Auth
	mux.HandleFunc("POST /api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var req api.LoginRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, 200, api.LoginResponse{
			Token: "tok-login-123",
			User:  model.User{ObjectMeta: model.ObjectMeta{ID: "u1", TenantID: "t1"}, Username: req.Username},
		})
	})
	mux.HandleFunc("GET /api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.User{ObjectMeta: model.ObjectMeta{ID: "u1", TenantID: "t1"}, Username: "alice", Email: "alice@example.com", Role: "admin"})
	})

	// Sandboxes
	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx-1", Name: "dev"},
		Spec:       model.SandboxSpec{Runtime: model.RuntimeFirecracker, DesiredState: model.DesiredStateRunning},
		Binding:    &model.SandboxBinding{NodeID: "node-1"},
		Status:     model.SandboxStatus{Phase: "Running", Endpoints: model.SandboxEndpoints{OverlayIP: "10.42.0.10", SSHPort: 2222}},
	}
	mux.HandleFunc("GET /api/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.SandboxList{Total: 1, Items: []model.Sandbox{sbx}})
	})
	mux.HandleFunc("POST /api/v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var req api.CreateSandboxRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := sbx
		out.Name = req.Name
		out.Spec = req.Spec
		writeJSON(w, 201, out)
	})
	mux.HandleFunc("GET /api/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		out := sbx
		out.ID = r.PathValue("id")
		writeJSON(w, 200, out)
	})
	for _, act := range []string{"start", "stop", "pause", "resume", "hibernate"} {
		a := act
		mux.HandleFunc("POST /api/v1/sandboxes/{id}/"+a, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, api.ActionResponse{OK: true, Action: a, ResourceID: r.PathValue("id")})
		})
	}
	mux.HandleFunc("DELETE /api/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})
	mux.HandleFunc("POST /api/v1/sandboxes/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		var req api.ExecRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, 200, api.ExecResponse{ExitCode: 0, Stdout: []byte(strings.Join(req.Command, " ") + "\n")})
	})
	mux.HandleFunc("GET /api/v1/watch", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		data, _ := json.Marshal(model.WatchEvent{
			Type:            model.WatchEventModified,
			Kind:            model.KindSandbox,
			ResourceVersion: 12,
			ObjectID:        "sbx-1",
		})
		_ = conn.Write(r.Context(), websocket.MessageText, data)
		time.Sleep(50 * time.Millisecond)
	})

	// Nodes
	node := model.Node{
		ObjectMeta: model.ObjectMeta{ID: "node-1", Name: "laptop", ResourceVersion: 5},
		Spec:       model.NodeSpec{PoolID: "default"},
		Status:     model.NodeStatus{Phase: "Ready", OS: "linux", Arch: "amd64"},
	}
	mux.HandleFunc("GET /api/v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.NodeList{Total: 1, Items: []model.Node{node}})
	})
	mux.HandleFunc("GET /api/v1/nodes/{id}", func(w http.ResponseWriter, r *http.Request) {
		out := node
		out.ID = r.PathValue("id")
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("PATCH /api/v1/nodes/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req api.UpdateNodeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := node
		out.ID = r.PathValue("id")
		if req.Spec != nil {
			out.Spec = *req.Spec
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("DELETE /api/v1/nodes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})
	mux.HandleFunc("POST /api/v1/node-tokens", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, api.CreateNodeTokenResponse{Token: model.NodeToken{ObjectMeta: model.ObjectMeta{ID: "nt-1", Name: "join"}}, Secret: "join-secret"})
	})
	mux.HandleFunc("GET /api/v1/node-tokens", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.NodeTokenList{Total: 1, Items: []model.NodeToken{{ObjectMeta: model.ObjectMeta{ID: "nt-1", Name: "join"}, ExpiresAt: time.Now().Add(time.Hour)}}})
	})

	// Networks
	netObj := model.Network{ObjectMeta: model.ObjectMeta{ID: "net-1", Name: "lan"}, Spec: model.NetworkSpec{CIDR: "10.42.0.0/24", Mode: model.NetworkModeShared, VNI: 100}}
	mux.HandleFunc("GET /api/v1/networks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.NetworkList{Total: 1, Items: []model.Network{netObj}})
	})
	mux.HandleFunc("POST /api/v1/networks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, netObj)
	})
	mux.HandleFunc("GET /api/v1/networks/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, netObj)
	})
	mux.HandleFunc("DELETE /api/v1/networks/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})
	mux.HandleFunc("GET /api/v1/networks/{id}/endpoints", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.NetworkEndpointList{Total: 1, Items: []model.NetworkEndpoint{{ObjectMeta: model.ObjectMeta{ID: "ep-1"}, Spec: model.NetworkEndpointSpec{SandboxID: "sbx-1", IP: "10.42.0.10"}}}})
	})

	// Volumes
	vol := model.Volume{ObjectMeta: model.ObjectMeta{ID: "vol-1", Name: "data"}, Spec: model.VolumeSpec{SizeMB: 2048}}
	mux.HandleFunc("GET /api/v1/volumes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.VolumeList{Total: 1, Items: []model.Volume{vol}})
	})
	mux.HandleFunc("POST /api/v1/volumes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, vol)
	})
	mux.HandleFunc("GET /api/v1/volumes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, vol)
	})
	mux.HandleFunc("POST /api/v1/volumes/{id}/resize", func(w http.ResponseWriter, r *http.Request) {
		var req api.ResizeVolumeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := vol
		out.Spec.SizeMB = req.SizeMB
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("DELETE /api/v1/volumes/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})
	mux.HandleFunc("POST /api/v1/volumes/{id}/snapshots", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.VolumeSnapshot{ObjectMeta: model.ObjectMeta{ID: "snap-1", Name: "s1"}})
	})
	mux.HandleFunc("GET /api/v1/volumes/{id}/snapshots", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.VolumeSnapshotList{Total: 1, Items: []model.VolumeSnapshot{{ObjectMeta: model.ObjectMeta{ID: "snap-1", Name: "s1"}}}})
	})
	mux.HandleFunc("POST /api/v1/volumes/{id}/attach", func(w http.ResponseWriter, r *http.Request) {
		var req api.AttachVolumeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, 200, model.VolumeAttachment{ObjectMeta: model.ObjectMeta{ID: "att-1"}, Spec: model.VolumeAttachmentSpec{VolumeID: req.VolumeID, SandboxID: req.SandboxID, MountPath: req.MountPath}})
	})
	mux.HandleFunc("POST /api/v1/volumes/{id}/detach", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "detach", ResourceID: r.PathValue("id")})
	})

	// Jobs, Artifacts, Migrations, Ingress, Ports
	mux.HandleFunc("GET /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.JobList{Total: 1, Items: []model.Job{{ObjectMeta: model.ObjectMeta{ID: "job-1", Name: "build"}, Status: model.JobStatus{Phase: "Running"}}}})
	})
	mux.HandleFunc("POST /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.Job{ObjectMeta: model.ObjectMeta{ID: "job-1", Name: "build"}})
	})
	mux.HandleFunc("GET /api/v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Job{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id"), Name: "build"}})
	})
	mux.HandleFunc("DELETE /api/v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})

	mux.HandleFunc("GET /api/v1/artifacts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ArtifactList{Total: 1, Items: []model.Artifact{{ObjectMeta: model.ObjectMeta{ID: "art-1", Name: "ubuntu"}}}})
	})
	mux.HandleFunc("POST /api/v1/artifacts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.Artifact{ObjectMeta: model.ObjectMeta{ID: "art-1", Name: "ubuntu"}})
	})
	mux.HandleFunc("GET /api/v1/artifacts/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Artifact{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id"), Name: "ubuntu"}})
	})
	mux.HandleFunc("DELETE /api/v1/artifacts/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})

	mux.HandleFunc("GET /api/v1/migrations", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.MigrationList{Total: 1, Items: []model.Migration{{ObjectMeta: model.ObjectMeta{ID: "mig-1"}, Spec: model.MigrationSpec{SandboxID: "sbx-1", Strategy: model.MigrationStrategyCold}}}})
	})
	mux.HandleFunc("POST /api/v1/migrations", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.Migration{ObjectMeta: model.ObjectMeta{ID: "mig-1"}, Spec: model.MigrationSpec{SandboxID: "sbx-1"}})
	})
	mux.HandleFunc("GET /api/v1/migrations/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, model.Migration{ObjectMeta: model.ObjectMeta{ID: r.PathValue("id")}, Spec: model.MigrationSpec{SandboxID: "sbx-1"}})
	})
	mux.HandleFunc("DELETE /api/v1/migrations/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})

	mux.HandleFunc("GET /api/v1/ingress", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.IngressRouteList{Total: 1, Items: []model.IngressRoute{{ObjectMeta: model.ObjectMeta{ID: "ing-1", Name: "web"}, Spec: model.IngressRouteSpec{Hostname: "web.local", SandboxID: "sbx-1", TargetPort: 80}}}})
	})
	mux.HandleFunc("POST /api/v1/ingress", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.IngressRoute{ObjectMeta: model.ObjectMeta{ID: "ing-1", Name: "web"}})
	})
	mux.HandleFunc("DELETE /api/v1/ingress/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})

	mux.HandleFunc("GET /api/v1/ports", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.PortForwardList{Total: 1, Items: []model.PortForward{{ObjectMeta: model.ObjectMeta{ID: "pf-1", Name: "ssh"}, Spec: model.PortForwardSpec{SandboxID: "sbx-1", ListenPort: 2222, TargetPort: 22}}}})
	})
	mux.HandleFunc("POST /api/v1/ports", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.PortForward{ObjectMeta: model.ObjectMeta{ID: "pf-1", Name: "ssh"}})
	})
	mux.HandleFunc("DELETE /api/v1/ports/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
	})

	return httptest.NewServer(mux)
}

func runCLI(t *testing.T, srvURL, cfgPath string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	full := append([]string{"--server", srvURL, "--config", cfgPath}, args...)
	code := run(full, strings.NewReader(""), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestCLIAuthAndStatusAndVersion(t *testing.T) {
	srv := newMockServer(t)
	defer srv.Close()
	cfgPath := filepath.Join(t.TempDir(), "config.json")

	code, out, stderr := runCLI(t, srv.URL, cfgPath, "auth", "login", "--username", "alice", "--password", "pw", "--json")
	if code != 0 {
		t.Fatalf("auth login failed (%d): %s %s", code, out, stderr)
	}
	if !strings.Contains(out, `"ok": true`) {
		t.Fatalf("unexpected auth login output: %s", out)
	}

	code, out, stderr = runCLI(t, srv.URL, cfgPath, "auth", "token")
	if code != 0 || strings.TrimSpace(out) != "tok-login-123" {
		t.Fatalf("auth token failed (%d): out=%q err=%q", code, out, stderr)
	}

	code, out, stderr = runCLI(t, srv.URL, cfgPath, "auth", "whoami", "--json")
	if code != 0 || !strings.Contains(out, `"username": "alice"`) {
		t.Fatalf("auth whoami failed (%d): out=%q err=%q", code, out, stderr)
	}

	code, out, stderr = runCLI(t, srv.URL, cfgPath, "status", "--json")
	if code != 0 || !strings.Contains(out, `"nodes_ready": 2`) {
		t.Fatalf("status failed (%d): out=%q err=%q", code, out, stderr)
	}

	code, out, stderr = runCLI(t, srv.URL, cfgPath, "version", "--json")
	if code != 0 || !strings.Contains(out, `"api_version": "v1"`) {
		t.Fatalf("version failed (%d): out=%q err=%q", code, out, stderr)
	}
}

func TestCLISandboxAliasesAndCommands(t *testing.T) {
	srv := newMockServer(t)
	defer srv.Close()
	cfgPath := filepath.Join(t.TempDir(), "config.json")

	commands := [][]string{
		{"sandbox", "list"},
		{"sbx", "list", "--json"},
		{"vm", "create", "--name", "box", "--runtime", "qemu", "--image", "ubuntu", "--memory-mb", "1024", "--json"},
		{"sandbox", "get", "sbx-1"},
		{"sandbox", "start", "sbx-1"},
		{"sandbox", "stop", "sbx-1"},
		{"sandbox", "pause", "sbx-1"},
		{"sandbox", "resume", "sbx-1"},
		{"sandbox", "hibernate", "sbx-1"},
		{"sandbox", "delete", "sbx-1"},
		{"sandbox", "exec", "sbx-1", "--", "echo", "hi"},
		{"sandbox", "ssh", "sbx-1", "--print"},
		{"sandbox", "watch", "--limit", "1", "--json"},
	}
	for _, cmd := range commands {
		code, out, stderr := runCLI(t, srv.URL, cfgPath, cmd...)
		if code != 0 {
			t.Fatalf("command %v failed (%d): stdout=%q stderr=%q", cmd, code, out, stderr)
		}
	}
}

func TestCLIAllResourceCommands(t *testing.T) {
	srv := newMockServer(t)
	defer srv.Close()
	cfgPath := filepath.Join(t.TempDir(), "config.json")

	commands := [][]string{
		{"node", "list"},
		{"node", "get", "node-1"},
		{"node", "cordon", "node-1", "--json"},
		{"node", "uncordon", "node-1"},
		{"node", "token", "create", "--name", "join", "--single-use"},
		{"node", "token", "list"},
		{"node", "delete", "node-1"},

		{"network", "list"},
		{"net", "create", "--name", "lan", "--cidr", "10.42.0.0/24", "--mode", "Shared"},
		{"network", "get", "net-1"},
		{"network", "endpoints", "net-1"},
		{"network", "delete", "net-1"},

		{"volume", "list"},
		{"vol", "create", "--name", "data", "--size-mb", "2048"},
		{"volume", "get", "vol-1"},
		{"volume", "resize", "vol-1", "--size-mb", "4096"},
		{"volume", "snapshot", "vol-1", "--name", "s1"},
		{"volume", "snapshot", "vol-1", "--list"},
		{"volume", "attach", "vol-1", "--sandbox", "sbx-1", "--mount", "/data"},
		{"volume", "detach", "vol-1"},
		{"volume", "delete", "vol-1"},

		{"job", "list"},
		{"job", "create", "--name", "build", "--command", "sh,-c,echo ok"},
		{"job", "get", "job-1"},
		{"job", "delete", "job-1"},

		{"artifact", "list"},
		{"artifact", "create", "--name", "ubuntu", "--digest", "sha256:abc"},
		{"artifact", "get", "art-1"},
		{"artifact", "delete", "art-1"},

		{"migration", "list"},
		{"migration", "create", "--sandbox", "sbx-1", "--target-node", "node-2"},
		{"migration", "get", "mig-1"},
		{"migration", "delete", "mig-1"},

		{"ingress", "list"},
		{"ingress", "create", "--name", "web", "--sandbox", "sbx-1", "--host", "web.local", "--port", "80"},
		{"ingress", "delete", "ing-1"},

		{"port", "list"},
		{"port", "create", "--name", "ssh", "--sandbox", "sbx-1", "--listen", "2222", "--target", "22"},
		{"port", "delete", "pf-1"},
	}

	for _, cmd := range commands {
		code, out, stderr := runCLI(t, srv.URL, cfgPath, cmd...)
		if code != 0 {
			t.Fatalf("command %v failed (%d): stdout=%q stderr=%q", cmd, code, out, stderr)
		}
	}
}

func TestCLIUnknownCommandAndGlobalFlagPlacement(t *testing.T) {
	srv := newMockServer(t)
	defer srv.Close()
	cfgPath := filepath.Join(t.TempDir(), "config.json")

	code, _, stderr := runCLI(t, srv.URL, cfgPath, "nonexistent")
	if code != 2 || !strings.Contains(stderr, "unknown command") {
		t.Fatalf("expected exit 2 unknown command, got %d stderr=%q", code, stderr)
	}

	code, out, stderr := runCLI(t, srv.URL, cfgPath, "--json", "sandbox", "list")
	if code != 0 || !strings.Contains(out, `"total": 1`) {
		t.Fatalf("leading --json failed (%d): out=%q err=%q", code, out, stderr)
	}
}
