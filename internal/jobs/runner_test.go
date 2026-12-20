package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/project"
	"github.com/Rashid2G/compute/pkg/api"
)

func TestBuildJobCommand(t *testing.T) {
	got := buildJobCommand("/workspace", api.JobSpec{
		Command: []string{"python3", "test.py"},
		Env:     map[string]string{"MODE": "test"},
	})
	if !strings.Contains(got, "cd '/workspace'") {
		t.Fatalf("command missing working directory: %s", got)
	}
	if !strings.Contains(got, "export MODE='test';") {
		t.Fatalf("command missing environment: %s", got)
	}
	if !strings.HasSuffix(got, "python3 test.py") {
		t.Fatalf("command missing payload: %s", got)
	}
}

func TestShellQuote(t *testing.T) {
	if got := shellQuote("it's fine"); got != `'it'\''s fine'` {
		t.Fatalf("shellQuote = %s", got)
	}
}

func TestJobSandboxName(t *testing.T) {
	if got := jobSandboxName("job_ab12/cd34"); got != "job-job-ab12-cd34" {
		t.Fatalf("jobSandboxName = %s", got)
	}
}

func TestBuildJobCommandQuotesMultilineScript(t *testing.T) {
	script := "set -e\nmkdir -p /workspace\ngit clone \"$REPO_URL\" repo"
	got := buildJobCommand("/workspace", api.JobSpec{
		Command: []string{"bash", "-lc", script},
		Env:     map[string]string{"GITHUB_TOKEN": "ghp_secret123"},
	})
	wantSuffix := "bash -lc 'set -e\nmkdir -p /workspace\ngit clone \"$REPO_URL\" repo'"
	if !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("expected script to be single-quoted, got: %s", got)
	}
}

func TestBuildImageConfigCommand(t *testing.T) {
	cmd := buildImageConfigCommand([]string{"curl", "git,nodejs", "npm"}, "npm install -g pnpm\necho ready")
	if len(cmd) != 3 || cmd[0] != "bash" || cmd[1] != "-c" {
		t.Fatalf("unexpected cmd structure: %+v", cmd)
	}
	script := cmd[2]
	if !strings.Contains(script, "set -euo pipefail") {
		t.Fatalf("missing set -euo pipefail in %s", script)
	}
	if !strings.Contains(script, "apt-get update -y") {
		t.Fatalf("missing apt-get update in %s", script)
	}
	if !strings.Contains(script, "apt-get install -y --no-install-recommends") || !strings.Contains(script, "'curl' 'git' 'nodejs' 'npm'") {
		t.Fatalf("missing packages installation in %s", script)
	}
	if !strings.Contains(script, "DPkg::Lock::Timeout=120") || !strings.Contains(script, "Acquire::Retries=3") {
		t.Fatalf("missing apt retry/lock hardening options in %s", script)
	}
	if !strings.Contains(script, "npm install -g pnpm") {
		t.Fatalf("missing user script in %s", script)
	}
	if !strings.Contains(script, "sync") {
		t.Fatalf("missing sync in %s", script)
	}
}

func TestBuildImageConfigCommandEmpty(t *testing.T) {
	cmd := buildImageConfigCommand(nil, "")
	if len(cmd) != 3 {
		t.Fatalf("unexpected cmd len: %d", len(cmd))
	}
	script := cmd[2]
	if !strings.Contains(script, "apt-get update -y") {
		t.Fatalf("missing apt-get update in %s", script)
	}
	if strings.Contains(script, "apt-get install") {
		t.Fatalf("unexpected apt-get install when packages empty in %s", script)
	}
}

func TestBuildImageConfigCommand_DiverseScenarios(t *testing.T) {
	scenarios := []struct {
		name         string
		packages     []string
		script       string
		wantPackages []string
		wantInScript []string
	}{
		{
			name:         "only packages without script",
			packages:     []string{"python3-pip", "htop", "tmux"},
			script:       "",
			wantPackages: []string{"'python3-pip'", "'htop'", "'tmux'"},
			wantInScript: []string{"[1/2] Updating package repositories", "[2/2] Installing pre-configured packages"},
		},
		{
			name:         "only custom script without packages",
			packages:     nil,
			script:       "curl -fsSL https://get.pnpm.io/install.sh | sh -\nexport PNPM_HOME=\"$HOME/.local/share/pnpm\"",
			wantPackages: nil,
			wantInScript: []string{"[1/2] Updating package repositories", "[2/2] Running custom configuration script", "https://get.pnpm.io/install.sh"},
		},
		{
			name:         "comma separated and messy whitespace packages",
			packages:     []string{"  curl , git  ", "", "docker.io,  rustc ", " "},
			script:       "echo 'hello world'",
			wantPackages: []string{"'curl'", "'git'", "'docker.io'", "'rustc'"},
			wantInScript: []string{"[1/3] Updating package repositories", "[2/3] Installing pre-configured packages", "[3/3] Running custom configuration script", "echo 'hello world'"},
		},
		{
			name:         "special character quotes and multiline script",
			packages:     []string{"libssl-dev"},
			script:       "cat << 'EOF' > /etc/motd\nWelcome to custom image!\nEOF\nchmod 644 /etc/motd",
			wantPackages: []string{"'libssl-dev'"},
			wantInScript: []string{"Welcome to custom image!", "chmod 644 /etc/motd"},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			cmd := buildImageConfigCommand(sc.packages, sc.script)
			if len(cmd) != 3 || cmd[0] != "bash" || cmd[1] != "-c" {
				t.Fatalf("unexpected command structure: %+v", cmd)
			}
			scriptText := cmd[2]
			if !strings.Contains(scriptText, "set -euo pipefail") {
				t.Fatalf("expected set -euo pipefail in script")
			}
			if !strings.Contains(scriptText, "export DEBIAN_FRONTEND=noninteractive") {
				t.Fatalf("expected DEBIAN_FRONTEND=noninteractive in script")
			}
			if !strings.Contains(scriptText, "sync") {
				t.Fatalf("expected sync in script")
			}
			for _, wp := range sc.wantPackages {
				if !strings.Contains(scriptText, wp) {
					t.Fatalf("missing expected package %s in script:\n%s", wp, scriptText)
				}
			}
			for _, ws := range sc.wantInScript {
				if !strings.Contains(scriptText, ws) {
					t.Fatalf("missing expected text %s in script:\n%s", ws, scriptText)
				}
			}
		})
	}
}

func TestDetectProjectConfig(t *testing.T) {
	// Absent compute.json returns (nil, nil) and does not walk to parent dir.
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	if err := os.WriteFile(filepath.Join(parent, project.ConfigFileName), []byte(`{"name":"parent"}`), 0o644); err != nil {
		t.Fatalf("write parent config: %v", err)
	}
	cfg, err := DetectProjectConfig(repo)
	if err != nil {
		t.Fatalf("unexpected error when absent: %v", err)
	}
	if cfg != nil {
		t.Fatalf("expected nil config when absent in repoDir, got %+v", cfg)
	}

	// Valid compute.json in repoDir loads cleanly.
	raw := `{"name":"ci-repo","runtime":"qemu","image":"ubuntu-24","resources":{"vcpus":4,"memory_mb":4096},"dependencies":{"setup":["make deps"]}}`
	if err := os.WriteFile(filepath.Join(repo, project.ConfigFileName), []byte(raw), 0o644); err != nil {
		t.Fatalf("write repo config: %v", err)
	}
	cfg, err = DetectProjectConfig(repo)
	if err != nil {
		t.Fatalf("DetectProjectConfig failed: %v", err)
	}
	if cfg == nil || cfg.Name != "ci-repo" || cfg.Runtime != "qemu" {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	// Invalid compute.json returns an error.
	badRepo := t.TempDir()
	if err := os.WriteFile(filepath.Join(badRepo, project.ConfigFileName), []byte(`{"name":"bad","dependencies":{"secrets":["LEAK=1"]}}`), 0o644); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	if _, err := DetectProjectConfig(badRepo); err == nil {
		t.Fatalf("expected error for invalid compute.json")
	}

	// Symlinked compute.json is refused.
	symRepo := t.TempDir()
	target := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(target, []byte(`{"name":"outside"}`), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(symRepo, project.ConfigFileName)); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := DetectProjectConfig(symRepo); err == nil {
		t.Fatalf("expected error for symlinked compute.json")
	}
}

func TestApplyProjectConfigToJob(t *testing.T) {
	cfg := &project.Config{
		Name:      "demo",
		Runtime:   "podman",
		Image:     "ubuntu-24-go",
		Resources: project.ResourceSpec{VCPUs: 4, MemoryMB: 4096},
		Dependencies: project.DependencySpec{
			Setup: []string{"go mod download", "go vet ./..."},
		},
	}

	t.Run("fills unset fields", func(t *testing.T) {
		job := &db.Job{SpecJSON: `{"command":["go","test","./..."],"cwd":"/workspace"}`}
		if !ApplyProjectConfigToJob(job, cfg) {
			t.Fatalf("expected ApplyProjectConfigToJob to report changes")
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(job.SpecJSON), &got); err != nil {
			t.Fatalf("unmarshal SpecJSON: %v", err)
		}
		if got["runtime"] != "podman" {
			t.Fatalf("runtime = %v, want podman", got["runtime"])
		}
		if got["image_id"] != "ubuntu-24-go" {
			t.Fatalf("image_id = %v, want ubuntu-24-go", got["image_id"])
		}
		if got["vcpus"] != float64(4) || got["memory_mb"] != float64(4096) {
			t.Fatalf("resources = (%v, %v), want (4, 4096)", got["vcpus"], got["memory_mb"])
		}
		if got["script"] != "go mod download\ngo vet ./..." {
			t.Fatalf("script = %v", got["script"])
		}
		if got["cwd"] != "/workspace" {
			t.Fatalf("expected cwd preserved, got %v", got["cwd"])
		}
	})

	t.Run("preserves explicit job overrides", func(t *testing.T) {
		job := &db.Job{
			SpecJSON: `{"runtime":"firecracker","image_id":"custom-img","vcpus":8,"memory_mb":8192,"script":"echo custom"}`,
		}
		if ApplyProjectConfigToJob(job, cfg) {
			t.Fatalf("expected no changes when all fields are explicitly overridden")
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(job.SpecJSON), &got); err != nil {
			t.Fatalf("unmarshal SpecJSON: %v", err)
		}
		if got["runtime"] != "firecracker" || got["image_id"] != "custom-img" || got["vcpus"] != float64(8) || got["memory_mb"] != float64(8192) || got["script"] != "echo custom" {
			t.Fatalf("explicit overrides were modified: %+v", got)
		}
	})

	t.Run("handles empty and invalid inputs safely", func(t *testing.T) {
		if ApplyProjectConfigToJob(nil, cfg) {
			t.Fatalf("expected false for nil job")
		}
		if ApplyProjectConfigToJob(&db.Job{}, nil) {
			t.Fatalf("expected false for nil cfg")
		}
		bad := &db.Job{SpecJSON: "{not-json"}
		if ApplyProjectConfigToJob(bad, cfg) {
			t.Fatalf("expected false for invalid JSON")
		}
		empty := &db.Job{}
		if !ApplyProjectConfigToJob(empty, cfg) {
			t.Fatalf("expected empty SpecJSON to receive defaults")
		}
	})
}
