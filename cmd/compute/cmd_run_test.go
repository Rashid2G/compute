package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/project"
	"github.com/Rashid2G/compute/internal/vm"
)

func TestLevenshteinDistance(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"", "", 0},
		{"node", "node", 0},
		{"nod", "node", 1},
		{"netwok", "network", 1},
		{"rn", "run", 1},
		{"vmm", "vm", 1},
		{"make", "node", 3},
		{"build", "run", 4},
	}
	for _, tc := range cases {
		if got := levenshteinDistance(tc.a, tc.b); got != tc.want {
			t.Errorf("levenshteinDistance(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestResolveFallbackDispatch(t *testing.T) {
	dirWithCfg := t.TempDir()
	cfgJSON := `{
  "name": "demo-app",
  "runtime": "firecracker",
  "scripts": {
    "build": "make build",
    "test": "go test ./...",
    "node": "echo should-never-shadow-builtin",
    "env": "echo should-never-shadow-builtin"
  }
}`
	if err := os.WriteFile(filepath.Join(dirWithCfg, "compute.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatalf("write compute.json: %v", err)
	}

	dirNoCfg := t.TempDir()

	t.Run("builtin always wins over compute.json scripts", func(t *testing.T) {
		for _, builtin := range []string{"node", "env", "run", "sandbox", "vm", "vms", "network", "net"} {
			action, _, _ := resolveFallbackDispatch(builtin, nil, dirWithCfg)
			if action != "builtin" {
				t.Errorf("command %q: got action %q, want %q", builtin, action, "builtin")
			}
		}
	})

	t.Run("compute.json script key dispatches to sh -c", func(t *testing.T) {
		action, target, hint := resolveFallbackDispatch("build", []string{"--verbose"}, dirWithCfg)
		if action != "script" || hint != "" {
			t.Fatalf("unexpected result: action=%q target=%v hint=%q", action, target, hint)
		}
		want := []string{"sh", "-c", "make build", "--", "--verbose"}
		if !reflect.DeepEqual(target, want) {
			t.Fatalf("target = %v, want %v", target, want)
		}
	})

	t.Run("edit-distance-1 typos produce disambiguation hint", func(t *testing.T) {
		typos := []struct {
			cmd     string
			wantRef string
		}{
			{"nod", "node"},
			{"netwok", "network"},
			{"rn", "run"},
			{"vmm", "vm"},
		}
		for _, tc := range typos {
			action, target, hint := resolveFallbackDispatch(tc.cmd, nil, dirWithCfg)
			if action != "typo" || target != nil {
				t.Fatalf("typo %q: got action=%q target=%v hint=%q, want action=typo", tc.cmd, action, target, hint)
			}
			wantHint := "Did you mean 'compute " + tc.wantRef + "' or 'compute run -- " + tc.cmd + "'?"
			if hint != wantHint {
				t.Errorf("typo %q: hint = %q, want %q", tc.cmd, hint, wantHint)
			}
		}
	})

	t.Run("non-typo unknown command dispatches to compute run", func(t *testing.T) {
		action, target, hint := resolveFallbackDispatch("make", []string{"build"}, dirWithCfg)
		if action != "run" || hint != "" {
			t.Fatalf("unexpected result: action=%q target=%v hint=%q", action, target, hint)
		}
		want := []string{"make", "build"}
		if !reflect.DeepEqual(target, want) {
			t.Fatalf("target = %v, want %v", target, want)
		}
	})

	t.Run("without compute.json preserves unknown command error", func(t *testing.T) {
		action, target, hint := resolveFallbackDispatch("make", []string{"build"}, dirNoCfg)
		if action != "unknown" || target != nil || hint != "" {
			t.Fatalf("unexpected result: action=%q target=%v hint=%q", action, target, hint)
		}
	})
}

func TestEnvCommands(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	var mu sync.Mutex
	var stored []*ProjectEnvRecord
	var rebuiltID, deletedID string
	var prunedReq ProjectEnvPruneRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]*db.WorkerNode{{ID: "w1", Status: "ready", Arch: "arm64"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/project-envs":
			_ = json.NewEncoder(w).Encode(stored)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/project-envs/penv_1/rebuild":
			rebuiltID = "penv_1"
			_ = json.NewEncoder(w).Encode(ProjectEnvRecord{ID: "penv_1", Status: "rebuilding"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/project-envs/penv_1":
			deletedID = "penv_1"
			stored = nil
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/project-envs/prune":
			_ = json.NewDecoder(r.Body).Decode(&prunedReq)
			_ = json.NewEncoder(w).Encode(ProjectEnvPruneResponse{PrunedCount: 1, FreedBytes: 4096, PrunedIDs: []string{"penv_old"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewDaemonClientWithAuth(srv.URL, "test-key")
	ctx := context.Background()

	// init creates starter compute.json
	var out, errBuf bytes.Buffer
	if code := runEnvCommand(ctx, c, dir, []string{"init"}, &out, &errBuf); code != 0 {
		t.Fatalf("env init failed (%d): %s", code, errBuf.String())
	}
	cfgPath := filepath.Join(dir, "compute.json")
	cfg, err := project.Load(cfgPath)
	if err != nil {
		t.Fatalf("generated compute.json invalid: %v", err)
	}

	// init refuses overwrite without --force
	out.Reset()
	errBuf.Reset()
	if code := runEnvCommand(ctx, c, dir, []string{"init"}, &out, &errBuf); code == 0 {
		t.Fatal("expected env init to refuse overwriting existing compute.json without --force")
	}

	// init succeeds with --force
	out.Reset()
	errBuf.Reset()
	if code := runEnvCommand(ctx, c, dir, []string{"init", "--force"}, &out, &errBuf); code != 0 {
		t.Fatalf("env init --force failed (%d): %s", code, errBuf.String())
	}

	// status miss when no env cached
	out.Reset()
	errBuf.Reset()
	if code := runEnvCommand(ctx, c, dir, []string{"status"}, &out, &errBuf); code != 0 {
		t.Fatalf("env status failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "miss") || !strings.Contains(out.String(), "arm64") {
		t.Fatalf("unexpected status miss output:\n%s", out.String())
	}

	// Seed matching cached env
	envHash, err := project.ComputeEnvHash(cfg, dir, resolveBaseImageDigest(cfg), "arm64")
	if err != nil {
		t.Fatalf("ComputeEnvHash failed: %v", err)
	}
	mu.Lock()
	stored = []*ProjectEnvRecord{
		{
			ID:          "penv_1",
			ProjectName: cfg.Name,
			EnvHash:     envHash,
			Runtime:     cfg.Runtime,
			Arch:        "arm64",
			ArtifactRef: "vm-warm-1",
			SizeBytes:   2048,
			Status:      "ready",
		},
	}
	mu.Unlock()

	// status hit
	out.Reset()
	errBuf.Reset()
	if code := runEnvCommand(ctx, c, dir, []string{"status"}, &out, &errBuf); code != 0 {
		t.Fatalf("env status hit failed (%d): %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "hit") || !strings.Contains(out.String(), "vm-warm-1") {
		t.Fatalf("unexpected status hit output:\n%s", out.String())
	}

	// rebuild
	out.Reset()
	errBuf.Reset()
	if code := runEnvCommand(ctx, c, dir, []string{"rebuild"}, &out, &errBuf); code != 0 {
		t.Fatalf("env rebuild failed (%d): %s", code, errBuf.String())
	}
	if rebuiltID != "penv_1" || !strings.Contains(out.String(), "rebuilding") {
		t.Fatalf("unexpected rebuild state: id=%q out=%q", rebuiltID, out.String())
	}

	// clean
	out.Reset()
	errBuf.Reset()
	if code := runEnvCommand(ctx, c, dir, []string{"clean"}, &out, &errBuf); code != 0 {
		t.Fatalf("env clean failed (%d): %s", code, errBuf.String())
	}
	if deletedID != "penv_1" {
		t.Fatalf("expected deletedID=penv_1, got %q", deletedID)
	}

	// clean --all prunes
	out.Reset()
	errBuf.Reset()
	if code := runEnvCommand(ctx, c, dir, []string{"clean", "--all", "--max-cache-gb", "5", "--ttl-hours", "24"}, &out, &errBuf); code != 0 {
		t.Fatalf("env clean --all failed (%d): %s", code, errBuf.String())
	}
	if prunedReq.MaxCacheGB != 5 || prunedReq.TTLHours != 24 {
		t.Fatalf("unexpected prune request: %+v", prunedReq)
	}
}

func TestComputeRunEndToEndWarmCacheDeltaSecretsAndOutputs(t *testing.T) {
	dir := t.TempDir()
	secretVal := "s3cr3t-runtime-token-never-persist"
	t.Setenv("MY_API_SECRET", secretVal)

	cfgJSON := `{
  "name": "demo-build",
  "runtime": "firecracker",
  "image": "ubuntu-24",
  "dependencies": {
    "env": { "BUILD_MODE": "release" },
    "secrets": ["MY_API_SECRET"],
    "setup": ["echo setup-ok"]
  },
  "workspace": {
    "workdir": "/workspace",
    "outputs": ["dist/app.bin"]
  },
  "lifecycle": "warm",
  "scripts": {
    "build": "make build"
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "compute.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatalf("write compute.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte("build:\n\techo ok\n"), 0o644); err != nil {
		t.Fatalf("write Makefile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.c"), []byte("int main() { return 0; }\n"), 0o644); err != nil {
		t.Fatalf("write main.c: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "old.txt"), []byte("remove me later\n"), 0o644); err != nil {
		t.Fatalf("write old.txt: %v", err)
	}

	// Build a valid tar containing dist/app.bin for output pull verification.
	var outputTar bytes.Buffer
	tw := tar.NewWriter(&outputTar)
	payload := []byte("built-binary-bytes")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "dist/app.bin",
		Mode:     0o755,
		Size:     int64(len(payload)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatalf("write tar payload: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	outputTarB64 := base64.StdEncoding.EncodeToString(outputTar.Bytes())

	var (
		mu              sync.Mutex
		resolveCount    int
		createCount     int
		readyCalled     bool
		leaseReleases   int
		uploadedTarList [][]string
		execCommands    []vm.ExecRequest
		savedSpecJSON   string
		lastGuestTar    string
		nextExitCode    int
	)

	extractTarNames := func(b64 string) []string {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Errorf("decode delta tar base64: %v", err)
			return nil
		}
		gzr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Errorf("open delta gzip: %v", err)
			return nil
		}
		defer gzr.Close()
		tr := tar.NewReader(gzr)
		var names []string
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Errorf("read delta tar entry: %v", err)
				break
			}
			names = append(names, hdr.Name)
		}
		return names
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]*db.WorkerNode{{ID: "node-1", Status: "ready", Arch: "amd64"}})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/project-envs/resolve":
			var req ProjectEnvResolveRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			savedSpecJSON = req.SpecJSON
			resolveCount++
			if resolveCount == 1 {
				// Cache miss on first run.
				_ = json.NewEncoder(w).Encode(ProjectEnvResolveResponse{
					Environment: &ProjectEnvRecord{
						ID:          "penv_demo",
						ProjectName: req.ProjectName,
						EnvHash:     req.EnvHash,
						Runtime:     req.Runtime,
						Arch:        req.Arch,
						Status:      "building",
					},
					CacheHit:      false,
					LeaseAcquired: true,
					LeaseToken:    "lease-1",
					TargetArch:    "amd64",
				})
				return
			}
			// Warm cache hit on second run.
			_ = json.NewEncoder(w).Encode(ProjectEnvResolveResponse{
				Environment: &ProjectEnvRecord{
					ID:          "penv_demo",
					ProjectName: req.ProjectName,
					EnvHash:     req.EnvHash,
					Runtime:     req.Runtime,
					Arch:        req.Arch,
					ArtifactRef: "vm-warm-1",
					Status:      "ready",
				},
				CacheHit:      true,
				WarmVMID:      "vm-warm-1",
				LeaseAcquired: true,
				LeaseToken:    "lease-2",
				TargetArch:    "amd64",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/vms":
			createCount++
			_ = json.NewEncoder(w).Encode(&db.VM{ID: "vm-warm-1", Name: "demo-build", Status: "running"})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/vm-warm-1":
			_ = json.NewEncoder(w).Encode(&db.VM{ID: "vm-warm-1", Name: "demo-build", Status: "running"})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/project-envs/penv_demo/ready":
			readyCalled = true
			_ = json.NewEncoder(w).Encode(ProjectEnvRecord{ID: "penv_demo", ArtifactRef: "vm-warm-1", Status: "ready"})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/project-envs/penv_demo/release-lease":
			leaseReleases++
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandboxes/vm-warm-1/files/mkdir":
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandboxes/vm-warm-1/files/write":
			var req struct {
				Path    string `json:"path"`
				Content string `json:"content"`
				Format  string `json:"format"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			names := extractTarNames(req.Content)
			uploadedTarList = append(uploadedTarList, names)
			lastGuestTar = outputTarB64
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sandboxes/vm-warm-1/files/read":
			_ = json.NewEncoder(w).Encode(SandboxFileReadResult{
				Path:    r.URL.Query().Get("path"),
				Content: lastGuestTar,
				Format:  "base64",
				Size:    len(lastGuestTar),
			})

		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/sandboxes/vm-warm-1/files":
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/vms/vm-warm-1/exec":
			var req vm.ExecRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			execCommands = append(execCommands, req)
			switch {
			case req.Command == "make build":
				_ = json.NewEncoder(w).Encode(vm.ExecResponse{
					Stdout:   "build succeeded\n",
					ExitCode: nextExitCode,
				})
			default:
				_ = json.NewEncoder(w).Encode(vm.ExecResponse{ExitCode: 0})
			}

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewDaemonClientWithAuth(srv.URL, "test-key")
	ctx := context.Background()

	// --- Run 1: Cache miss -> create warm VM, full delta sync, setup (no secret), exec (with secret), pull output ---
	var stdout, stderr bytes.Buffer
	if code := runProjectCommand(ctx, c, dir, []string{"--", "make", "build"}, &stdout, &stderr); code != 0 {
		t.Fatalf("run 1 failed with exit %d: stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "build succeeded") {
		t.Fatalf("expected build stdout, got %q", stdout.String())
	}

	// Verify output was pulled safely onto the host.
	pulledBytes, err := os.ReadFile(filepath.Join(dir, "dist", "app.bin"))
	if err != nil {
		t.Fatalf("expected pulled dist/app.bin: %v", err)
	}
	if string(pulledBytes) != "built-binary-bytes" {
		t.Fatalf("unexpected pulled output contents: %q", string(pulledBytes))
	}

	// Verify secret was NEVER persisted anywhere.
	if strings.Contains(savedSpecJSON, secretVal) {
		t.Fatal("secret value leaked into resolve spec_json")
	}
	cfgOnDisk, _ := os.ReadFile(filepath.Join(dir, "compute.json"))
	if strings.Contains(string(cfgOnDisk), secretVal) {
		t.Fatal("secret value leaked into compute.json")
	}
	manifestOnDisk, err := os.ReadFile(filepath.Join(dir, project.ManifestFileName))
	if err != nil {
		t.Fatalf("expected sync manifest to be written: %v", err)
	}
	if strings.Contains(string(manifestOnDisk), secretVal) {
		t.Fatal("secret value leaked into .compute-sync-manifest")
	}

	mu.Lock()
	if createCount != 1 || !readyCalled || leaseReleases != 1 {
		mu.Unlock()
		t.Fatalf("unexpected run 1 lifecycle: createCount=%d readyCalled=%v leaseReleases=%d", createCount, readyCalled, leaseReleases)
	}
	var sawSetup, sawBuildWithSecret bool
	for _, cmd := range execCommands {
		if cmd.Command == "echo setup-ok" {
			sawSetup = true
			if _, hasSecret := cmd.Env["MY_API_SECRET"]; hasSecret {
				mu.Unlock()
				t.Fatal("secret value must NOT be injected during setup")
			}
		}
		if cmd.Command == "make build" {
			if cmd.Env["MY_API_SECRET"] != secretVal || cmd.Env["BUILD_MODE"] != "release" {
				mu.Unlock()
				t.Fatalf("missing expected env on build exec: %+v", cmd.Env)
			}
			sawBuildWithSecret = true
		}
	}
	if !sawSetup || !sawBuildWithSecret {
		mu.Unlock()
		t.Fatalf("expected setup (%v) and build-with-secret (%v) execs", sawSetup, sawBuildWithSecret)
	}
	execCommands = nil
	mu.Unlock()

	// --- Run 2: Cache hit -> modify main.c, delete old.txt, add new.txt ---
	// Note: dist/app.bin was pulled AFTER manifest save, so simulate guest cache staying untouched.
	if err := os.WriteFile(filepath.Join(dir, "main.c"), []byte("int main() { return 42; }\n"), 0o644); err != nil {
		t.Fatalf("update main.c: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "old.txt")); err != nil {
		t.Fatalf("remove old.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("hello incremental\n"), 0o644); err != nil {
		t.Fatalf("write new.txt: %v", err)
	}

	mu.Lock()
	nextExitCode = 7
	mu.Unlock()

	stdout.Reset()
	stderr.Reset()
	code := runProjectCommand(ctx, c, dir, []string{"--", "make", "build"}, &stdout, &stderr)
	if code != 7 {
		t.Fatalf("expected exact guest exit code 7 propagated, got %d (stderr=%s)", code, stderr.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if createCount != 1 {
		t.Fatalf("expected warm VM reuse without extra CreateVM, createCount=%d", createCount)
	}
	if leaseReleases != 2 {
		t.Fatalf("expected lease released on both runs, got %d", leaseReleases)
	}
	if len(uploadedTarList) != 2 {
		t.Fatalf("expected 2 delta uploads, got %d", len(uploadedTarList))
	}
	secondDelta := uploadedTarList[1]
	joinedDelta := strings.Join(secondDelta, ",")
	if !strings.Contains(joinedDelta, "main.c") || !strings.Contains(joinedDelta, "new.txt") {
		t.Fatalf("expected second delta to contain main.c and new.txt, got %v", secondDelta)
	}
	if strings.Contains(joinedDelta, "Makefile") || strings.Contains(joinedDelta, "compute.json") {
		t.Fatalf("expected unchanged files omitted from second delta, got %v", secondDelta)
	}
	var sawDeleteOld bool
	for _, cmd := range execCommands {
		if strings.HasPrefix(cmd.Command, "rm -f -- ") {
			if strings.Contains(cmd.Command, "old.txt") {
				sawDeleteOld = true
			}
			if strings.Contains(cmd.Command, "target") || strings.Contains(cmd.Command, "node_modules") || strings.Contains(cmd.Command, ".cache") {
				t.Fatalf("delta delete must never touch guest caches: %q", cmd.Command)
			}
		}
	}
	if !sawDeleteOld {
		t.Fatalf("expected rm -f for deleted host-tracked old.txt, execs=%+v", execCommands)
	}
}

func TestComputeRunEphemeralCloneCleanup(t *testing.T) {
	dir := t.TempDir()
	cfgJSON := `{"name": "eph-demo", "runtime": "firecracker", "lifecycle": "warm"}`
	if err := os.WriteFile(filepath.Join(dir, "compute.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatalf("write compute.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}

	var clonedFrom, deletedVM string
	var leaseReleased bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]*db.WorkerNode{})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/project-envs/resolve":
			_ = json.NewEncoder(w).Encode(ProjectEnvResolveResponse{
				Environment:            &ProjectEnvRecord{ID: "penv_eph", Status: "ready"},
				CacheHit:               true,
				WarmVMID:               "vm-warm-base",
				LeaseAcquired:          false,
				EphemeralCloneRequired: true,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/vms/vm-warm-base/clone":
			clonedFrom = "vm-warm-base"
			_ = json.NewEncoder(w).Encode(&db.VM{ID: "vm-eph-clone-1", Status: "running"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandboxes/vm-eph-clone-1/files/mkdir":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandboxes/vm-eph-clone-1/files/write":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/vms/vm-eph-clone-1/exec":
			_ = json.NewEncoder(w).Encode(vm.ExecResponse{Stdout: "ok\n", ExitCode: 0})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/vm-eph-clone-1":
			deletedVM = "vm-eph-clone-1"
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/release-lease"):
			leaseReleased = true
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewDaemonClientWithAuth(srv.URL, "test-key")
	var stdout, stderr bytes.Buffer
	if code := runProjectCommand(context.Background(), c, dir, []string{"--", "echo", "ok"}, &stdout, &stderr); code != 0 {
		t.Fatalf("ephemeral run failed (%d): %s", code, stderr.String())
	}
	if clonedFrom != "vm-warm-base" {
		t.Fatalf("expected CloneVM from vm-warm-base, got %q", clonedFrom)
	}
	if deletedVM != "vm-eph-clone-1" {
		t.Fatalf("expected ephemeral clone deleted on exit, got %q", deletedVM)
	}
	if leaseReleased {
		t.Fatal("should not call release-lease when LeaseAcquired is false")
	}
	if _, err := os.Stat(filepath.Join(dir, project.ManifestFileName)); !os.IsNotExist(err) {
		t.Fatal("ephemeral run should not overwrite host .compute-sync-manifest")
	}
}

func TestComputeRun_ScanBeforeResolveAndRootAptAndRuntimeOverride(t *testing.T) {
	t.Run("workspace scan error fails before calling daemon", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "compute.json"), []byte(`{"name":"scan-fail","runtime":"firecracker"}`), 0o644); err != nil {
			t.Fatalf("write compute.json: %v", err)
		}
		outside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
			t.Fatalf("write outside: %v", err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, "badlink")); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		var daemonCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			daemonCalls++
			http.NotFound(w, r)
		}))
		defer srv.Close()

		c := NewDaemonClientWithAuth(srv.URL, "test-key")
		var out, errBuf bytes.Buffer
		code := runProjectCommand(context.Background(), c, dir, []string{"--", "echo", "hi"}, &out, &errBuf)
		if code == 0 {
			t.Fatal("expected non-zero exit code on workspace scan failure")
		}
		if daemonCalls != 0 {
			t.Fatalf("expected zero daemon calls when workspace scan fails, got %d", daemonCalls)
		}
	})

	t.Run("apt installs run as root with generous timeout and --runtime podman clears ubuntu-24", func(t *testing.T) {
		dir := t.TempDir()
		cfgJSON := `{
  "name": "pkg-demo",
  "runtime": "firecracker",
  "image": "ubuntu-24",
  "dependencies": {
    "apt": ["make"],
    "setup": ["echo user-setup"]
  },
  "lifecycle": "warm"
}`
		if err := os.WriteFile(filepath.Join(dir, "compute.json"), []byte(cfgJSON), 0o644); err != nil {
			t.Fatalf("write compute.json: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.txt"), []byte("hi\n"), 0o644); err != nil {
			t.Fatalf("write main.txt: %v", err)
		}

		var (
			createdReq vm.CreateRequest
			execReqs   []vm.ExecRequest
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workers":
				_ = json.NewEncoder(w).Encode([]*db.WorkerNode{{ID: "n1", Status: "ready", Arch: "amd64"}})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/project-envs/resolve":
				_ = json.NewEncoder(w).Encode(ProjectEnvResolveResponse{
					Environment:   &ProjectEnvRecord{ID: "penv_1", Status: "building"},
					CacheHit:      false,
					LeaseAcquired: true,
					LeaseToken:    "tok-1",
					TargetArch:    "amd64",
				})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/vms":
				_ = json.NewDecoder(r.Body).Decode(&createdReq)
				_ = json.NewEncoder(w).Encode(&db.VM{ID: "vm-pod-1", Status: "running", Runtime: "podman"})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files/mkdir"):
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files/write"):
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/vms/vm-pod-1/exec":
				var req vm.ExecRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				execReqs = append(execReqs, req)
				_ = json.NewEncoder(w).Encode(vm.ExecResponse{Stdout: "ok\n", ExitCode: 0})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ready"):
				_ = json.NewEncoder(w).Encode(ProjectEnvRecord{ID: "penv_1", Status: "ready"})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/release-lease"):
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := NewDaemonClientWithAuth(srv.URL, "test-key")
		var out, errBuf bytes.Buffer
		if code := runProjectCommand(context.Background(), c, dir, []string{"--runtime", "podman", "--", "echo", "ok"}, &out, &errBuf); code != 0 {
			t.Fatalf("run failed (%d): %s", code, errBuf.String())
		}
		if createdReq.Runtime != "podman" || createdReq.Image != "" {
			t.Fatalf("expected runtime=podman with cleared firecracker default image, got runtime=%q image=%q", createdReq.Runtime, createdReq.Image)
		}
		var sawAptRoot, sawUserSetup bool
		for _, er := range execReqs {
			if strings.Contains(er.Command, "apt-get install") {
				if er.User != "root" || er.Timeout < 300 {
					t.Fatalf("expected apt-get install to run as root with timeout >= 300, got user=%q timeout=%d", er.User, er.Timeout)
				}
				sawAptRoot = true
			}
			if er.Command == "echo user-setup" {
				if er.User != "" || er.Timeout < 300 {
					t.Fatalf("expected user setup to run as default user with timeout >= 300, got user=%q timeout=%d", er.User, er.Timeout)
				}
				sawUserSetup = true
			}
		}
		if !sawAptRoot || !sawUserSetup {
			t.Fatalf("expected both apt root (%v) and user setup (%v) steps; execs=%+v", sawAptRoot, sawUserSetup, execReqs)
		}
	})
}
