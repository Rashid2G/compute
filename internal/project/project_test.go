package project

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDiscover(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	cfgPath := filepath.Join(root, ConfigFileName)
	if err := os.WriteFile(cfgPath, []byte(`{"name":"demo"}`), 0o644); err != nil {
		t.Fatalf("write compute.json: %v", err)
	}
	sampleFile := filepath.Join(nested, "main.go")
	if err := os.WriteFile(sampleFile, []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write sample file: %v", err)
	}

	gotCfg, gotRoot, err := Discover(nested)
	if err != nil {
		t.Fatalf("Discover(nested) unexpected error: %v", err)
	}
	if gotCfg != cfgPath || gotRoot != root {
		t.Fatalf("Discover(nested) = (%q, %q), want (%q, %q)", gotCfg, gotRoot, cfgPath, root)
	}

	gotCfg, gotRoot, err = Discover(sampleFile)
	if err != nil {
		t.Fatalf("Discover(file) unexpected error: %v", err)
	}
	if gotCfg != cfgPath || gotRoot != root {
		t.Fatalf("Discover(file) = (%q, %q), want (%q, %q)", gotCfg, gotRoot, cfgPath, root)
	}

	empty := t.TempDir()
	if _, _, err := Discover(empty); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Discover(empty) error = %v, want ErrNotFound", err)
	}
}

func TestLoadDefaultsAndValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ConfigFileName)
	raw := `{
		"name": "my-service",
		"runtime": "microvm",
		"image": "ubuntu-24",
		"resources": {"vcpus": 4, "memory_mb": 4096, "disk_gb": 20},
		"dependencies": {
			"apt": ["git", "curl"],
			"secrets": ["GITHUB_TOKEN", "API_KEY_1"],
			"cache_keys": ["go.mod", "go.sum"]
		},
		"workspace": {
			"outputs": ["dist/app", "coverage.out"]
		},
		"scripts": {"test": "go test ./..."}
	}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Runtime != "firecracker" {
		t.Fatalf("Runtime = %q, want firecracker", cfg.Runtime)
	}
	if cfg.Network.Mode != "isolated" || cfg.Network.EgressDuringRun != "nat" {
		t.Fatalf("unexpected network defaults: %+v", cfg.Network)
	}
	if cfg.Lifecycle != "warm" {
		t.Fatalf("Lifecycle = %q, want warm", cfg.Lifecycle)
	}
	if cfg.Workspace.Workdir != "/workspace" || !cfg.Workspace.ShouldRespectGitignore() {
		t.Fatalf("unexpected workspace defaults: %+v", cfg.Workspace)
	}

	invalidCases := []struct {
		name string
		cfg  Config
	}{
		{
			name: "missing name",
			cfg:  Config{Runtime: "firecracker"},
		},
		{
			name: "invalid runtime",
			cfg:  Config{Name: "app", Runtime: "docker"},
		},
		{
			name: "secret value assignment rejected",
			cfg: Config{
				Name:         "app",
				Dependencies: DependencySpec{Secrets: []string{"FOO=bar"}},
			},
		},
		{
			name: "secret with whitespace rejected",
			cfg: Config{
				Name:         "app",
				Dependencies: DependencySpec{Secrets: []string{"FOO BAR"}},
			},
		},
		{
			name: "lowercase secret rejected",
			cfg: Config{
				Name:         "app",
				Dependencies: DependencySpec{Secrets: []string{"github_token"}},
			},
		},
		{
			name: "output .git rejected",
			cfg: Config{
				Name:      "app",
				Workspace: WorkspaceSpec{Outputs: []string{".git"}},
			},
		},
		{
			name: "output .git/config rejected",
			cfg: Config{
				Name:      "app",
				Workspace: WorkspaceSpec{Outputs: []string{".git/config"}},
			},
		},
		{
			name: "output compute.json rejected",
			cfg: Config{
				Name:      "app",
				Workspace: WorkspaceSpec{Outputs: []string{"compute.json"}},
			},
		},
		{
			name: "output ./compute.json rejected",
			cfg: Config{
				Name:      "app",
				Workspace: WorkspaceSpec{Outputs: []string{"./compute.json"}},
			},
		},
		{
			name: "output traversal rejected",
			cfg: Config{
				Name:      "app",
				Workspace: WorkspaceSpec{Outputs: []string{"../x"}},
			},
		},
		{
			name: "output absolute rejected",
			cfg: Config{
				Name:      "app",
				Workspace: WorkspaceSpec{Outputs: []string{"/etc/passwd"}},
			},
		},
		{
			name: "cache_keys traversal rejected",
			cfg: Config{
				Name:         "app",
				Dependencies: DependencySpec{CacheKeys: []string{"sub/../../secret"}},
			},
		},
		{
			name: "cache_keys .git rejected",
			cfg: Config{
				Name:         "app",
				Dependencies: DependencySpec{CacheKeys: []string{".git/HEAD"}},
			},
		},
		{
			name: "cache_keys compute.json rejected",
			cfg: Config{
				Name:         "app",
				Dependencies: DependencySpec{CacheKeys: []string{"compute.json"}},
			},
		},
		{
			name: "invalid lifecycle",
			cfg: Config{
				Name:      "app",
				Lifecycle: "persistent",
			},
		},
		{
			name: "invalid network mode",
			cfg: Config{
				Name:    "app",
				Network: NetworkSpec{Mode: "mesh"},
			},
		},
		{
			name: "invalid egress_during_run",
			cfg: Config{
				Name:    "app",
				Network: NetworkSpec{EgressDuringRun: "allow-all"},
			},
		},
		{
			name: "negative resources",
			cfg: Config{
				Name:      "app",
				Resources: ResourceSpec{MemoryMB: -128},
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestGenerateStarter(t *testing.T) {
	cases := []struct {
		name      string
		files     map[string]string
		wantApt   string
		wantCache string
		wantTest  string
	}{
		{
			name:      "go",
			files:     map[string]string{"go.mod": "module example.com/demo\n", "go.sum": ""},
			wantApt:   "golang",
			wantCache: "go.sum",
			wantTest:  "go test ./...",
		},
		{
			name:      "node",
			files:     map[string]string{"package.json": `{"name":"web"}`, "package-lock.json": `{}`},
			wantApt:   "nodejs",
			wantCache: "package-lock.json",
			wantTest:  "npm test",
		},
		{
			name:      "rust",
			files:     map[string]string{"Cargo.toml": "[package]\nname = \"demo\"\n", "Cargo.lock": ""},
			wantApt:   "pkg-config",
			wantCache: "Cargo.lock",
			wantTest:  "cargo test",
		},
		{
			name:      "python",
			files:     map[string]string{"pyproject.toml": "[project]\nname = \"demo\"\n"},
			wantApt:   "python3",
			wantCache: "pyproject.toml",
			wantTest:  "pytest",
		},
		{
			name:      "makefile",
			files:     map[string]string{"Makefile": "test:\n\techo ok\n"},
			wantApt:   "make",
			wantCache: "Makefile",
			wantTest:  "make test",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for rel, content := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
					t.Fatalf("write %s: %v", rel, err)
				}
			}
			cfg, err := GenerateStarter(dir)
			if err != nil {
				t.Fatalf("GenerateStarter failed: %v", err)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("starter config failed Validate: %v", err)
			}
			if !containsString(cfg.Dependencies.Apt, tc.wantApt) {
				t.Fatalf("expected apt %q in %v", tc.wantApt, cfg.Dependencies.Apt)
			}
			if !containsString(cfg.Dependencies.CacheKeys, tc.wantCache) {
				t.Fatalf("expected cache key %q in %v", tc.wantCache, cfg.Dependencies.CacheKeys)
			}
			if cfg.Scripts["test"] != tc.wantTest {
				t.Fatalf("scripts[test] = %q, want %q", cfg.Scripts["test"], tc.wantTest)
			}
		})
	}
}

func TestComputeEnvHash(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "go.sum")
	if err := os.WriteFile(lockPath, []byte("mod-v1\n"), 0o644); err != nil {
		t.Fatalf("write go.sum: %v", err)
	}

	baseCfg := &Config{
		Name:    "svc",
		Runtime: "firecracker",
		Dependencies: DependencySpec{
			Apt:       []string{"curl", "git"},
			Setup:     []string{"go mod download"},
			Env:       map[string]string{"CGO_ENABLED": "0", "GOOS": "linux", "API_TOKEN": "secret-a"},
			Secrets:   []string{"API_TOKEN"},
			CacheKeys: []string{"go.sum", "go.mod"},
		},
		Scripts: map[string]string{"test": "go test ./..."},
	}

	h1, err := ComputeEnvHash(baseCfg, dir, "sha256:base1", "amd64")
	if err != nil {
		t.Fatalf("ComputeEnvHash h1: %v", err)
	}
	if !strings.HasPrefix(h1, "env_") || len(h1) != len("env_")+32 {
		t.Fatalf("unexpected hash format: %q", h1)
	}

	// Reordered apt, env insertion order, changed scripts, changed secret value must not change hash.
	reorderedCfg := &Config{
		Name:    "svc-renamed",
		Runtime: "microvm",
		Dependencies: DependencySpec{
			Apt:       []string{"git", "curl"},
			Setup:     []string{"go mod download"},
			Env:       map[string]string{"GOOS": "linux", "API_TOKEN": "completely-different-secret", "CGO_ENABLED": "0"},
			Secrets:   []string{"API_TOKEN"},
			CacheKeys: []string{"go.mod", "go.sum"},
		},
		Scripts: map[string]string{"test": "go test -race ./..."},
	}
	h2, err := ComputeEnvHash(reorderedCfg, dir, "sha256:base1", "amd64")
	if err != nil {
		t.Fatalf("ComputeEnvHash h2: %v", err)
	}
	if h1 != h2 {
		t.Fatalf("expected deterministic hash across order/scripts/secret value changes: %s != %s", h1, h2)
	}

	// Empty arch defaults explicitly to amd64.
	hDefaultArch, err := ComputeEnvHash(baseCfg, dir, "sha256:base1", "")
	if err != nil {
		t.Fatalf("ComputeEnvHash default arch: %v", err)
	}
	if h1 != hDefaultArch {
		t.Fatalf("empty targetArch should default to amd64: %s != %s", h1, hDefaultArch)
	}

	// targetArch sensitivity: amd64 != arm64.
	hArm64, err := ComputeEnvHash(baseCfg, dir, "sha256:base1", "arm64")
	if err != nil {
		t.Fatalf("ComputeEnvHash arm64: %v", err)
	}
	if h1 == hArm64 {
		t.Fatalf("expected amd64 and arm64 hashes to differ, both %s", h1)
	}

	// baseImageDigest sensitivity.
	hBase2, err := ComputeEnvHash(baseCfg, dir, "sha256:base2", "amd64")
	if err != nil {
		t.Fatalf("ComputeEnvHash base2: %v", err)
	}
	if h1 == hBase2 {
		t.Fatalf("expected different baseImageDigest to change hash")
	}

	// cache_keys file content sensitivity.
	if err := os.WriteFile(lockPath, []byte("mod-v2\n"), 0o644); err != nil {
		t.Fatalf("update go.sum: %v", err)
	}
	hUpdatedLock, err := ComputeEnvHash(baseCfg, dir, "sha256:base1", "amd64")
	if err != nil {
		t.Fatalf("ComputeEnvHash updated lock: %v", err)
	}
	if h1 == hUpdatedLock {
		t.Fatalf("expected cache_keys content change to change hash")
	}
}

func TestLeaseManager(t *testing.T) {
	mgr := NewLeaseManager()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	mgr.now = func() time.Time { return now }

	tok1, ok := mgr.TryAcquire("owner-a", "proj-1", "holder-1", 30*time.Second)
	if !ok || tok1 == "" {
		t.Fatalf("expected first acquire to succeed")
	}
	if !mgr.IsHeld("owner-a", "proj-1") {
		t.Fatalf("expected lease to be held")
	}

	// Mutual exclusion for same (owner, project).
	if _, ok := mgr.TryAcquire("owner-a", "proj-1", "holder-2", 30*time.Second); ok {
		t.Fatalf("expected second acquire for same key to fail")
	}

	// Independence across owners and projects.
	tokOtherOwner, ok := mgr.TryAcquire("owner-b", "proj-1", "holder-2", 30*time.Second)
	if !ok {
		t.Fatalf("expected different owner lease to succeed")
	}
	tokOtherProj, ok := mgr.TryAcquire("owner-a", "proj-2", "holder-2", 30*time.Second)
	if !ok {
		t.Fatalf("expected different project lease to succeed")
	}

	// Wrong token cannot release.
	if mgr.Release("owner-a", "proj-1", "wrong-token") {
		t.Fatalf("release with wrong token must fail")
	}
	if mgr.Release("owner-a", "proj-1", tok1) != true {
		t.Fatalf("release with valid token must succeed")
	}
	if mgr.IsHeld("owner-a", "proj-1") {
		t.Fatalf("expected lease to be released")
	}

	// TTL expiration auto-reclaims stale lease.
	now = now.Add(31 * time.Second)
	if mgr.IsHeld("owner-b", "proj-1") {
		t.Fatalf("expected expired lease to report not held")
	}
	if mgr.Release("owner-a", "proj-2", tokOtherProj) {
		t.Fatalf("expected releasing expired lease to return false")
	}
	if tokReclaimed, ok := mgr.TryAcquire("owner-b", "proj-1", "holder-3", 10*time.Second); !ok || tokReclaimed == tokOtherOwner {
		t.Fatalf("expected expired lease to be re-acquirable with fresh token")
	}

	// Concurrent acquisition has exactly one winner.
	var wg sync.WaitGroup
	winners := make(chan string, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if tok, ok := mgr.TryAcquire("race-owner", "race-proj", "h", time.Minute); ok {
				winners <- tok
			}
		}(i)
	}
	wg.Wait()
	close(winners)
	count := 0
	for range winners {
		count++
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 concurrent winner, got %d", count)
	}
}

func TestSyncScanDeltaAndCreateTar(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	mustWrite(".gitignore", "*.log\nbuild/\n")
	mustWrite(".git/config", "[core]\n")
	mustWrite("src/main.go", "package main\n")
	mustWrite("debug.log", "ignored")
	mustWrite("build/out.bin", "ignored-build")
	mustWrite("tmp.skip", "custom-ignore")

	manifest, err := ScanWorkspace(dir, WorkspaceSpec{Ignore: []string{"*.skip"}})
	if err != nil {
		t.Fatalf("ScanWorkspace failed: %v", err)
	}
	if _, ok := manifest.Files["src/main.go"]; !ok {
		t.Fatalf("expected src/main.go in manifest: %+v", manifest.Files)
	}
	for _, skipped := range []string{".git/config", "debug.log", "build/out.bin", "tmp.skip"} {
		if _, ok := manifest.Files[skipped]; ok {
			t.Fatalf("expected %s to be ignored", skipped)
		}
	}

	if err := SaveSyncManifest(dir, manifest); err != nil {
		t.Fatalf("SaveSyncManifest failed: %v", err)
	}
	reloaded, err := LoadSyncManifest(dir)
	if err != nil {
		t.Fatalf("LoadSyncManifest failed: %v", err)
	}
	if !reflect.DeepEqual(manifest, reloaded) {
		t.Fatalf("reloaded manifest mismatch: %+v != %+v", reloaded, manifest)
	}

	// Verify ComputeSyncDelta preserves untracked guest build caches.
	prev := SyncManifest{Files: map[string]string{
		"src/keep.go":   "h1",
		"src/edit.go":   "h1",
		"src/delete.go": "h1",
	}}
	curr := SyncManifest{Files: map[string]string{
		"src/keep.go": "h1",
		"src/edit.go": "h2",
		"src/new.go":  "h3",
	}}
	changed, deleted := ComputeSyncDelta(prev, curr)
	wantChanged := []string{"src/edit.go", "src/new.go"}
	wantDeleted := []string{"src/delete.go"}
	if !reflect.DeepEqual(changed, wantChanged) {
		t.Fatalf("changed = %v, want %v", changed, wantChanged)
	}
	if !reflect.DeepEqual(deleted, wantDeleted) {
		t.Fatalf("deleted = %v, want %v", deleted, wantDeleted)
	}
	for _, cachePath := range []string{"target/", "node_modules/", ".cache/", "target/debug/app", "node_modules/pkg/index.js", ".cache/go-build"} {
		if containsString(deleted, cachePath) {
			t.Fatalf("untracked guest cache %q must never be deleted", cachePath)
		}
	}

	// Verify CreateDeltaTar produces a valid gzip-compressed tar.
	var buf bytes.Buffer
	if err := CreateDeltaTar(dir, []string{"src/main.go"}, &buf); err != nil {
		t.Fatalf("CreateDeltaTar failed: %v", err)
	}
	gzr, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatalf("open gzip: %v", err)
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatalf("read tar entry: %v", err)
	}
	if hdr.Name != "src/main.go" {
		t.Fatalf("tar entry name = %q, want src/main.go", hdr.Name)
	}
	data, err := io.ReadAll(tr)
	if err != nil {
		t.Fatalf("read tar payload: %v", err)
	}
	if string(data) != "package main\n" {
		t.Fatalf("tar payload = %q", string(data))
	}

	// Verify ScanWorkspace rejects symlink escapes.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape_link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := ScanWorkspace(dir, WorkspaceSpec{}); err == nil {
		t.Fatalf("expected ScanWorkspace to reject escaping symlink")
	}
}

func TestScanWorkspace_GitignoreNegationSkipsIgnoredDirsAndUnreadableChildren(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// Mirrors this repository's real .gitignore: an unanchored negation
	// `!.env.example` alongside `/data/` and `.venv/`.
	mustWrite(".gitignore", ".env\n.env.*\n!.env.example\n/data/\n.venv/\n")
	mustWrite(".env", "SECRET=1\n")
	mustWrite(".env.example", "SECRET=\n")
	mustWrite("src/app.go", "package main\n")
	mustWrite("data/data/state.db", "root-owned-db\n")

	// Simulate root-owned 0700 directory inside ignored /data/ by removing
	// permissions on data/data (skip chmod assertion if running as root).
	unreadableDir := filepath.Join(dir, "data", "data")
	if err := os.Chmod(unreadableDir, 0o000); err != nil {
		t.Fatalf("chmod unreadable dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadableDir, 0o700) })

	// Also place an external symlink inside an ignored .venv directory (like Python venvs).
	outsideBin := filepath.Join(t.TempDir(), "python3")
	if err := os.WriteFile(outsideBin, []byte("bin"), 0o755); err != nil {
		t.Fatalf("write outside bin: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".venv", "bin"), 0o755); err != nil {
		t.Fatalf("mkdir .venv/bin: %v", err)
	}
	if err := os.Symlink(outsideBin, filepath.Join(dir, ".venv", "bin", "python")); err != nil {
		t.Fatalf("symlink venv python: %v", err)
	}

	manifest, err := ScanWorkspace(dir, WorkspaceSpec{})
	if err != nil {
		t.Fatalf("ScanWorkspace failed on ignored unreadable dir / venv symlink: %v", err)
	}
	if _, ok := manifest.Files["src/app.go"]; !ok {
		t.Fatalf("expected src/app.go in manifest: %+v", manifest.Files)
	}
	if _, ok := manifest.Files[".env.example"]; !ok {
		t.Fatalf("expected !.env.example to remain unignored: %+v", manifest.Files)
	}
	if _, ok := manifest.Files[".env"]; ok {
		t.Fatalf("expected .env to be ignored")
	}
	if _, ok := manifest.Files["data/data/state.db"]; ok {
		t.Fatalf("expected /data/ to be ignored")
	}
}

func TestSafeExtractOutputs(t *testing.T) {
	buildTar := func(entries ...tarEntry) []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, e := range entries {
			mode := e.mode
			if mode == 0 {
				if e.typeflag == tar.TypeDir {
					mode = 0o755
				} else {
					mode = 0o644
				}
			}
			tf := e.typeflag
			if tf == 0 {
				tf = tar.TypeReg
			}
			hdr := &tar.Header{
				Name:     e.name,
				Mode:     mode,
				Size:     int64(len(e.body)),
				Typeflag: tf,
				Linkname: e.linkname,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatalf("write header %s: %v", e.name, err)
			}
			if tf == tar.TypeReg || tf == tar.TypeRegA {
				if _, err := tw.Write([]byte(e.body)); err != nil {
					t.Fatalf("write body %s: %v", e.name, err)
				}
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("close tar: %v", err)
		}
		return buf.Bytes()
	}

	t.Run("extracts clean outputs and strips setuid bits", func(t *testing.T) {
		root := t.TempDir()
		raw := buildTar(
			tarEntry{name: "dist/", typeflag: tar.TypeDir, mode: 0o755},
			tarEntry{name: "dist/app", body: "binary-bytes", mode: 0o4755},
			tarEntry{name: "dist/lib.so", body: "lib-bytes", mode: 0o2755},
		)
		extracted, err := SafeExtractOutputs(bytes.NewReader(raw), root, []string{"dist"})
		if err != nil {
			t.Fatalf("SafeExtractOutputs failed: %v", err)
		}
		want := []string{"dist/app", "dist/lib.so"}
		if !reflect.DeepEqual(extracted, want) {
			t.Fatalf("extracted = %v, want %v", extracted, want)
		}

		fi, err := os.Stat(filepath.Join(root, "dist", "app"))
		if err != nil {
			t.Fatalf("stat dist/app: %v", err)
		}
		if fi.Mode()&os.ModeSetuid != 0 || fi.Mode().Perm() != 0o755 {
			t.Fatalf("dist/app mode = %o, want 0755 without setuid", fi.Mode())
		}
		fiLib, err := os.Stat(filepath.Join(root, "dist", "lib.so"))
		if err != nil {
			t.Fatalf("stat dist/lib.so: %v", err)
		}
		if fiLib.Mode()&os.ModeSetgid != 0 || fiLib.Mode().Perm() != 0o755 {
			t.Fatalf("dist/lib.so mode = %o, want 0755 without setgid", fiLib.Mode())
		}
	})

	t.Run("blocks traversal, protected files, special types, and disallowed prefixes", func(t *testing.T) {
		cases := []struct {
			name     string
			entries  []tarEntry
			prefixes []string
		}{
			{
				name:    "dot-dot traversal",
				entries: []tarEntry{{name: "../escape", body: "boom"}},
			},
			{
				name:    "absolute path",
				entries: []tarEntry{{name: "/tmp/escape", body: "boom"}},
			},
			{
				name:    "git config overwrite",
				entries: []tarEntry{{name: ".git/config", body: "[core]"}},
			},
			{
				name:    "compute.json overwrite",
				entries: []tarEntry{{name: "compute.json", body: `{"name":"pwn"}`}},
			},
			{
				name:    "symlink entry",
				entries: []tarEntry{{name: "dist/link", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}},
			},
			{
				name:    "hardlink entry",
				entries: []tarEntry{{name: "dist/hard", typeflag: tar.TypeLink, linkname: "/etc/passwd"}},
			},
			{
				name:    "fifo entry",
				entries: []tarEntry{{name: "dist/pipe", typeflag: tar.TypeFifo}},
			},
			{
				name:     "outside allowedPrefixes",
				entries:  []tarEntry{{name: "dist2/app", body: "sneaky"}},
				prefixes: []string{"dist"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				raw := buildTar(tc.entries...)
				if _, err := SafeExtractOutputs(bytes.NewReader(raw), root, tc.prefixes); err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})

	t.Run("blocks symlink escape via existing symlink file in projectRoot", func(t *testing.T) {
		root := t.TempDir()
		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "victim.txt")
		if err := os.WriteFile(outsideFile, []byte("original"), 0o644); err != nil {
			t.Fatalf("write victim: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(root, "dist"), 0o755); err != nil {
			t.Fatalf("mkdir dist: %v", err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(root, "dist", "app")); err != nil {
			t.Fatalf("create symlink: %v", err)
		}

		raw := buildTar(tarEntry{name: "dist/app", body: "overwritten!", mode: 0o644})
		if _, err := SafeExtractOutputs(bytes.NewReader(raw), root, []string{"dist"}); err == nil {
			t.Fatalf("expected O_NOFOLLOW symlink escape error, got nil")
		}
		got, err := os.ReadFile(outsideFile)
		if err != nil {
			t.Fatalf("read victim: %v", err)
		}
		if string(got) != "original" {
			t.Fatalf("outside victim file was modified: %q", string(got))
		}
	})

	t.Run("blocks symlink escape via existing symlink parent directory", func(t *testing.T) {
		root := t.TempDir()
		outsideDir := t.TempDir()
		if err := os.Symlink(outsideDir, filepath.Join(root, "dist")); err != nil {
			t.Fatalf("create dir symlink: %v", err)
		}

		raw := buildTar(tarEntry{name: "dist/pwned.txt", body: "nope", mode: 0o644})
		if _, err := SafeExtractOutputs(bytes.NewReader(raw), root, []string{"dist"}); err == nil {
			t.Fatalf("expected parent symlink escape error, got nil")
		}
		if _, err := os.Stat(filepath.Join(outsideDir, "pwned.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("outside dir must remain untouched, stat err = %v", err)
		}
	})
}

func TestSecretsHelpers(t *testing.T) {
	store := map[string]string{
		"GITHUB_TOKEN": "ghp_secret",
		"EMPTY_SECRET": "",
	}
	resolved, missing := ResolveExecSecrets(
		[]string{"GITHUB_TOKEN", "EMPTY_SECRET", "MISSING_A", "MISSING_A", "MISSING_B"},
		func(k string) (string, bool) {
			v, ok := store[k]
			return v, ok
		},
	)
	if resolved["GITHUB_TOKEN"] != "ghp_secret" {
		t.Fatalf("expected GITHUB_TOKEN resolved, got %+v", resolved)
	}
	if _, ok := resolved["EMPTY_SECRET"]; !ok {
		t.Fatalf("expected EMPTY_SECRET present in resolved map")
	}
	wantMissing := []string{"MISSING_A", "MISSING_B"}
	if !reflect.DeepEqual(missing, wantMissing) {
		t.Fatalf("missing = %v, want %v", missing, wantMissing)
	}

	env := map[string]string{
		"GITHUB_TOKEN": "ghp_secret",
		"MODE":         "ci",
	}
	redacted := RedactEnvForLog(env, []string{"GITHUB_TOKEN"})
	if redacted["GITHUB_TOKEN"] != "[REDACTED]" {
		t.Fatalf("expected redacted token, got %q", redacted["GITHUB_TOKEN"])
	}
	if redacted["MODE"] != "ci" {
		t.Fatalf("expected non-secret MODE preserved, got %q", redacted["MODE"])
	}
	if env["GITHUB_TOKEN"] != "ghp_secret" {
		t.Fatalf("original env map must not be mutated")
	}
}

type tarEntry struct {
	name     string
	body     string
	mode     int64
	typeflag byte
	linkname string
}

func containsString(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
