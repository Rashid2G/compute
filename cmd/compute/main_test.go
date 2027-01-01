package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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
	mux.HandleFunc("GET /api/v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ClusterCapabilitiesResponse{
			NodesTotal:        2,
			NodesReady:        2,
			SupportsWireGuard: true,
			SupportsOverlay:   true,
			Features:          []string{"watch", "volumes", "artifacts"},
		})
	})
	mux.HandleFunc("GET /api/v1/api-keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.APIKeyList{Total: 1, Items: []model.APIKey{{ObjectMeta: model.ObjectMeta{ID: "ak-1", Name: "ci"}, Scopes: []string{"read", "write"}}}})
	})
	mux.HandleFunc("POST /api/v1/api-keys", func(w http.ResponseWriter, r *http.Request) {
		var req api.CreateAPIKeyRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, 201, api.CreateAPIKeyResponse{
			APIKey: model.APIKey{ObjectMeta: model.ObjectMeta{ID: "ak-1", Name: req.Name}, Scopes: req.Scopes},
			Secret: "cmp_secret_123",
		})
	})
	mux.HandleFunc("DELETE /api/v1/api-keys/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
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
	mux.HandleFunc("POST /api/v1/sandboxes/bulk", func(w http.ResponseWriter, r *http.Request) {
		var req api.BulkCreateSandboxesRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		created := make([]model.Sandbox, 0, req.Count)
		for i := 1; i <= req.Count; i++ {
			out := sbx
			out.ID = "sbx-" + string(rune('0'+i))
			out.Name = req.NamePrefix + "-" + string(rune('0'+i))
			out.Spec = req.Spec
			created = append(created, out)
		}
		writeJSON(w, 201, api.BulkCreateSandboxesResponse{Created: created})
	})
	mux.HandleFunc("POST /api/v1/sandboxes/bulk-action", func(w http.ResponseWriter, r *http.Request) {
		var req api.BulkSandboxActionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, 200, api.BulkSandboxActionResponse{Action: req.Action, Succeeded: req.SandboxIDs})
	})
	mux.HandleFunc("GET /api/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		out := sbx
		out.ID = r.PathValue("id")
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("PATCH /api/v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req api.UpdateSandboxRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := sbx
		out.ID = r.PathValue("id")
		if req.Name != nil {
			out.Name = *req.Name
		}
		if req.Spec != nil {
			out.Spec = *req.Spec
		}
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
		if len(req.Command) > 0 && req.Command[0] == "timeout-me" {
			writeJSON(w, 200, api.ExecResponse{ExitCode: 0, TimedOut: true})
			return
		}
		prefix := ""
		if req.User != "" {
			prefix = req.User + ":"
		}
		writeJSON(w, 200, api.ExecResponse{ExitCode: 0, Stdout: []byte(prefix + strings.Join(req.Command, " ") + "\n")})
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
		msg := ""
		if r.URL.Query().Get("force") == "true" {
			msg = "forced"
		}
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id"), Message: msg})
	})
	mux.HandleFunc("POST /api/v1/node-tokens", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, api.CreateNodeTokenResponse{Token: model.NodeToken{ObjectMeta: model.ObjectMeta{ID: "nt-1", Name: "join"}}, Secret: "join-secret"})
	})
	mux.HandleFunc("GET /api/v1/node-tokens", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.NodeTokenList{Total: 1, Items: []model.NodeToken{{ObjectMeta: model.ObjectMeta{ID: "nt-1", Name: "join"}, ExpiresAt: time.Now().Add(time.Hour)}}})
	})
	mux.HandleFunc("DELETE /api/v1/node-tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.ActionResponse{OK: true, Action: "delete", ResourceID: r.PathValue("id")})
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
	mux.HandleFunc("PATCH /api/v1/volumes/{id}/resize", func(w http.ResponseWriter, r *http.Request) {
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
	mux.HandleFunc("HEAD /api/v1/artifacts/blobs/chunks/{hash}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("PUT /api/v1/artifacts/blobs/chunks/{hash}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /api/v1/artifacts/blobs/manifests", func(w http.ResponseWriter, r *http.Request) {
		var art model.Artifact
		_ = json.NewDecoder(r.Body).Decode(&art)
		art.ID = "art-push-1"
		art.Status.Phase = "Ready"
		writeJSON(w, 201, art)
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

	mux.HandleFunc("GET /api/v1/port-forwards", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, api.PortForwardList{Total: 1, Items: []model.PortForward{{ObjectMeta: model.ObjectMeta{ID: "pf-1", Name: "ssh"}, Spec: model.PortForwardSpec{SandboxID: "sbx-1", ListenPort: 2222, TargetPort: 22}}}})
	})
	mux.HandleFunc("POST /api/v1/port-forwards", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 201, model.PortForward{ObjectMeta: model.ObjectMeta{ID: "pf-1", Name: "ssh"}})
	})
	mux.HandleFunc("DELETE /api/v1/port-forwards/{id}", func(w http.ResponseWriter, r *http.Request) {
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

func TestCLISandboxBulkCreateAndAction(t *testing.T) {
	srv := newMockServer(t)
	defer srv.Close()
	cfgPath := filepath.Join(t.TempDir(), "config.json")

	code, out, stderr := runCLI(t, srv.URL, cfgPath, "sandbox", "create", "--name", "dev", "--count", "3", "--runtime", "podman", "--json")
	if code != 0 {
		t.Fatalf("bulk create failed (%d): out=%q err=%q", code, out, stderr)
	}
	var bc api.BulkCreateSandboxesResponse
	if err := json.Unmarshal([]byte(out), &bc); err != nil {
		t.Fatalf("decode bulk create output: %v (%s)", err, out)
	}
	if len(bc.Created) != 3 || bc.Created[0].Name != "dev-1" || bc.Created[2].Name != "dev-3" {
		t.Fatalf("unexpected bulk create response: %+v", bc)
	}

	for _, action := range []string{"start", "stop", "pause", "resume", "hibernate", "delete"} {
		code, out, stderr := runCLI(t, srv.URL, cfgPath, "sandbox", action, "sbx-1", "sbx-2", "--json")
		if code != 0 {
			t.Fatalf("bulk %s failed (%d): out=%q err=%q", action, code, out, stderr)
		}
		var ba api.BulkSandboxActionResponse
		if err := json.Unmarshal([]byte(out), &ba); err != nil {
			t.Fatalf("decode bulk %s output: %v (%s)", action, err, out)
		}
		if ba.Action != action || len(ba.Succeeded) != 2 {
			t.Fatalf("unexpected bulk %s response: %+v", action, ba)
		}
	}
}

func TestCLIClusterSubcommandsAndHelpers(t *testing.T) {
	// URL normalization
	cases := map[string]string{
		"http://10.0.0.1:8080":                  "ws://10.0.0.1:8080/api/v1/nodelink",
		"https://cp.example.com/":               "wss://cp.example.com/api/v1/nodelink",
		"ws://127.0.0.1:8080/api/v1/nodelink":   "ws://127.0.0.1:8080/api/v1/nodelink",
		"wss://cp.example.com/api/v1/nodelink/": "wss://cp.example.com/api/v1/nodelink",
		"10.0.0.2:8080":                         "ws://10.0.0.2:8080/api/v1/nodelink",
	}
	for in, want := range cases {
		got, err := normalizeNodelinkURL(in)
		if err != nil || got != want {
			t.Fatalf("normalizeNodelinkURL(%q) = %q, err=%v; want %q", in, got, err, want)
		}
	}
	if _, err := normalizeNodelinkURL("ftp://example.com"); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}

	// OS / WSL2 detection helpers
	id, name, ver := parseOSRelease("ID=ubuntu\nPRETTY_NAME=\"Ubuntu 24.04 LTS\"\nVERSION_ID=\"24.04\"\n")
	if id != "ubuntu" || name != "Ubuntu 24.04 LTS" || ver != "24.04" {
		t.Fatalf("unexpected parseOSRelease: id=%q name=%q ver=%q", id, name, ver)
	}
	if !isWSL2("Linux version 5.15.153.1-microsoft-standard-WSL2") {
		t.Fatal("expected WSL2 detection to return true")
	}
	if isWSL2("Linux version 6.8.0-45-generic (buildd@ubuntu)") {
		t.Fatal("expected WSL2 detection to return false")
	}

	srv := newMockServer(t)
	defer srv.Close()
	cfgPath := filepath.Join(t.TempDir(), "config.json")

	// cluster doctor --json (also via bootstrap alias)
	for _, root := range []string{"cluster", "bootstrap"} {
		code, out, stderr := runCLI(t, srv.URL, cfgPath, root, "doctor", "--data-dir", t.TempDir(), "--json")
		if code != 0 {
			t.Fatalf("%s doctor failed (%d): out=%q err=%q", root, code, out, stderr)
		}
		var doc clusterDoctorReport
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("decode %s doctor JSON: %v (%s)", root, err, out)
		}
		if len(doc.Report.Checks) == 0 {
			t.Fatalf("expected doctor checks in %s doctor output", root)
		}
	}

	// cluster token create | list | delete
	expectedJoinURL := advertiseURLForJoin(srv.URL, detectPrimaryIPv4)
	code, out, stderr := runCLI(t, srv.URL, cfgPath, "cluster", "token", "create", "--name", "w1")
	if code != 0 ||
		!strings.Contains(out, "sudo compute cluster join "+expectedJoinURL+" --token join-secret") ||
		!strings.Contains(out, "curl -fsSL "+expectedJoinURL+"/api/v1/join/install.sh | sudo COMPUTE_NODE_TOKEN=\"join-secret\" bash -s -- --role worker --server "+expectedJoinURL) {
		t.Fatalf("cluster token create failed (%d): out=%q err=%q", code, out, stderr)
	}
	// node token create prints both join options as well
	code, out, stderr = runCLI(t, srv.URL, cfgPath, "node", "token", "create", "--name", "w2")
	if code != 0 ||
		!strings.Contains(out, "sudo compute cluster join "+expectedJoinURL+" --token join-secret") ||
		!strings.Contains(out, "/api/v1/join/install.sh") {
		t.Fatalf("node token create failed (%d): out=%q err=%q", code, out, stderr)
	}
	code, out, stderr = runCLI(t, srv.URL, cfgPath, "cluster", "token", "list", "--json")
	if code != 0 || !strings.Contains(out, `"id": "nt-1"`) {
		t.Fatalf("cluster token list failed (%d): out=%q err=%q", code, out, stderr)
	}
	code, out, stderr = runCLI(t, srv.URL, cfgPath, "cluster", "token", "delete", "nt-1", "--json")
	if code != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("cluster token delete failed (%d): out=%q err=%q", code, out, stderr)
	}

	// cluster usage error
	code, _, stderr = runCLI(t, srv.URL, cfgPath, "cluster")
	if code != 1 || !strings.Contains(stderr, "usage: compute cluster") {
		t.Fatalf("expected cluster usage error, got %d stderr=%q", code, stderr)
	}
}

func TestClusterSystemdHardeningAndHelpers(t *testing.T) {
	// 1. Smart systemd auto-detection + --systemd / --no-systemd backwards compatibility.
	sysOS := osInfo{Systemd: true, WSL2: false}
	wslOS := osInfo{Systemd: true, WSL2: true}
	noSysOS := osInfo{Systemd: false, WSL2: false}

	if got, err := resolveUseSystemd(false, false, 0, sysOS); err != nil || !got {
		t.Fatalf("expected auto-systemd=true for root on systemd host, got %v err=%v", got, err)
	}
	if got, err := resolveUseSystemd(false, false, 1000, sysOS); err != nil || got {
		t.Fatalf("expected auto-systemd=false for non-root, got %v err=%v", got, err)
	}
	if got, err := resolveUseSystemd(false, true, 0, sysOS); err != nil || got {
		t.Fatalf("expected --no-systemd to disable systemd for root, got %v err=%v", got, err)
	}
	if got, err := resolveUseSystemd(true, false, 0, sysOS); err != nil || !got {
		t.Fatalf("expected explicit --systemd=true on systemd host, got %v err=%v", got, err)
	}
	if got, err := resolveUseSystemd(true, false, 0, wslOS); err != nil || got {
		t.Fatalf("expected systemd=false on WSL2, got %v err=%v", got, err)
	}
	if got, err := resolveUseSystemd(false, false, 0, noSysOS); err != nil || got {
		t.Fatalf("expected systemd=false when systemd inactive, got %v err=%v", got, err)
	}
	if _, err := resolveUseSystemd(true, true, 0, sysOS); err == nil {
		t.Fatal("expected error when combining --systemd and --no-systemd")
	}

	// 2. 0600 env file persistence + secret-free systemd unit generation.
	tmp := t.TempDir()
	envPath := filepath.Join(tmp, "etc", "compute", "worker.env")
	if err := writeEnvFile0600(envPath, map[string]string{
		"COMPUTE_SERVER_URL": "ws://10.0.0.5:8080/api/v1/nodelink",
		"COMPUTE_NODE_TOKEN": "ntok_super_secret_token",
	}); err != nil {
		t.Fatalf("writeEnvFile0600: %v", err)
	}
	fi, err := os.Stat(envPath)
	if err != nil {
		t.Fatalf("stat envPath: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("env file permissions = %04o, want 0600", perm)
	}
	envRaw, _ := os.ReadFile(envPath)
	if !strings.Contains(string(envRaw), "COMPUTE_NODE_TOKEN=ntok_super_secret_token") ||
		!strings.Contains(string(envRaw), "COMPUTE_SERVER_URL=ws://10.0.0.5:8080/api/v1/nodelink") {
		t.Fatalf("unexpected env file contents:\n%s", string(envRaw))
	}

	unit := renderSystemdUnit("compute-worker", "/var/lib/compute-worker", "/etc/compute/worker.env", "/usr/local/bin/compute-worker", []string{"--pool", "default", "--state-dir", "/var/lib/compute-worker"})
	if strings.Contains(unit, "ntok_super_secret_token") || strings.Contains(unit, "--token") || strings.Contains(unit, "COMPUTE_ADMIN_PASSWORD") {
		t.Fatalf("systemd unit leaked secret:\n%s", unit)
	}
	for _, required := range []string{
		"EnvironmentFile=-/etc/compute/worker.env",
		"Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"KillMode=process",
		"LimitNOFILE=65536",
		"TasksMax=infinity",
		"Restart=always",
		"RestartSec=3",
	} {
		if !strings.Contains(unit, required) {
			t.Fatalf("systemd unit missing %q:\n%s", required, unit)
		}
	}

	// 3. Host modules & sysctl persistence helper.
	modConf := filepath.Join(tmp, "modules-load.d", "compute.conf")
	sysConf := filepath.Join(tmp, "sysctl.d", "99-compute.conf")
	ipFwd := filepath.Join(tmp, "ip_forward")
	var loadedMods []string
	persistHostModulesAndSysctl(modConf, sysConf, ipFwd, func(m string) {
		loadedMods = append(loadedMods, m)
	})
	modRaw, _ := os.ReadFile(modConf)
	for _, mod := range []string{"kvm", "vhost_vsock", "wireguard", "tun", "nf_tables"} {
		if !strings.Contains(string(modRaw), mod+"\n") {
			t.Fatalf("modules-load.d missing %s:\n%s", mod, string(modRaw))
		}
	}
	if len(loadedMods) != 5 {
		t.Fatalf("expected 5 modprobe calls, got %v", loadedMods)
	}
	sysRaw, _ := os.ReadFile(sysConf)
	if !strings.Contains(string(sysRaw), "net.ipv4.ip_forward = 1") {
		t.Fatalf("sysctl conf missing ip_forward:\n%s", string(sysRaw))
	}
	ipRaw, _ := os.ReadFile(ipFwd)
	if strings.TrimSpace(string(ipRaw)) != "1" {
		t.Fatalf("ip_forward = %q, want 1", string(ipRaw))
	}

	// 4. Reachable advertise URL vs local check URL.
	fakeDetect := func() string { return "192.168.50.10" }
	if got := httpURLFromListen("0.0.0.0:8080"); got != "http://127.0.0.1:8080" {
		t.Fatalf("httpURLFromListen(0.0.0.0:8080) = %q, want http://127.0.0.1:8080", got)
	}
	if got := advertiseURLFromListen("0.0.0.0:8080", fakeDetect); got != "http://192.168.50.10:8080" {
		t.Fatalf("advertiseURLFromListen(0.0.0.0:8080) = %q, want http://192.168.50.10:8080", got)
	}
	if got := advertiseURLFromListen(":8080", fakeDetect); got != "http://192.168.50.10:8080" {
		t.Fatalf("advertiseURLFromListen(:8080) = %q, want http://192.168.50.10:8080", got)
	}
	if got := advertiseURLFromListen("127.0.0.1:8080", fakeDetect); got != "http://127.0.0.1:8080" {
		t.Fatalf("advertiseURLFromListen(127.0.0.1:8080) = %q, want http://127.0.0.1:8080", got)
	}
	if got := advertiseURLForJoin("http://127.0.0.1:8080", fakeDetect); got != "http://192.168.50.10:8080" {
		t.Fatalf("advertiseURLForJoin(http://127.0.0.1:8080) = %q, want http://192.168.50.10:8080", got)
	}
	if got := advertiseURLForJoin("http://localhost:8080", fakeDetect); got != "http://192.168.50.10:8080" {
		t.Fatalf("advertiseURLForJoin(http://localhost:8080) = %q, want http://192.168.50.10:8080", got)
	}
	if got := advertiseURLForJoin("https://cp.example.com:8443", fakeDetect); got != "https://cp.example.com:8443" {
		t.Fatalf("advertiseURLForJoin(https://cp.example.com:8443) = %q, want https://cp.example.com:8443", got)
	}
}

func TestCLIAudit5FixesAndArtifactPush(t *testing.T) {
	srv := newMockServer(t)
	defer srv.Close()
	cfgPath := filepath.Join(t.TempDir(), "config.json")

	// 1. Subcommand --help must show subcommand flags, not top-level usage, and exit 0.
	code, out, stderr := runCLI(t, srv.URL, cfgPath, "sandbox", "create", "--help")
	if code != 0 || !strings.Contains(stderr, "-milli-vcpu") {
		t.Fatalf("sandbox create --help: code=%d stdout=%q stderr=%q", code, out, stderr)
	}

	// 2. sandbox exec supports flags after <sandbox-id> and fails on timeout.
	code, out, stderr = runCLI(t, srv.URL, cfgPath, "sandbox", "exec", "sbx-1", "--user", "root", "--", "echo", "ok")
	if code != 0 || strings.TrimSpace(out) != "root:echo ok" {
		t.Fatalf("sandbox exec flags after id: code=%d out=%q err=%q", code, out, stderr)
	}
	code, _, stderr = runCLI(t, srv.URL, cfgPath, "sandbox", "exec", "sbx-1", "--", "timeout-me")
	if code == 0 || !strings.Contains(stderr, "timed out") {
		t.Fatalf("sandbox exec timeout should fail: code=%d err=%q", code, stderr)
	}

	// 3. node delete --force passes ?force=true and node token delete works.
	code, out, stderr = runCLI(t, srv.URL, cfgPath, "node", "delete", "node-1", "--force", "--json")
	if code != 0 || !strings.Contains(out, `"message": "forced"`) {
		t.Fatalf("node delete --force: code=%d out=%q err=%q", code, out, stderr)
	}
	code, out, stderr = runCLI(t, srv.URL, cfgPath, "node", "token", "delete", "nt-1", "--json")
	if code != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("node token delete: code=%d out=%q err=%q", code, out, stderr)
	}

	// 4. sandbox update, api-key CRUD, and capabilities.
	code, out, stderr = runCLI(t, srv.URL, cfgPath, "sandbox", "update", "sbx-1", "--name", "renamed", "--json")
	if code != 0 || !strings.Contains(out, `"name": "renamed"`) {
		t.Fatalf("sandbox update: code=%d out=%q err=%q", code, out, stderr)
	}
	for _, cmd := range [][]string{
		{"api-key", "list"},
		{"api-key", "create", "--name", "ci", "--scopes", "read,write"},
		{"api-key", "delete", "ak-1"},
		{"capabilities", "--json"},
	} {
		code, out, stderr = runCLI(t, srv.URL, cfgPath, cmd...)
		if code != 0 {
			t.Fatalf("command %v failed (%d): out=%q err=%q", cmd, code, out, stderr)
		}
	}

	// 5. artifact push uploads chunks and commits manifest.
	imgPath := filepath.Join(t.TempDir(), "custom.ext4")
	if err := os.WriteFile(imgPath, []byte("fake-rootfs-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr = runCLI(t, srv.URL, cfgPath, "artifact", "push", imgPath, "--name", "custom-img", "--kind", "rootfs-ext4", "--json")
	if code != 0 || !strings.Contains(out, `"id": "art-push-1"`) || !strings.Contains(out, `"name": "custom-img"`) {
		t.Fatalf("artifact push: code=%d out=%q err=%q", code, out, stderr)
	}
}
