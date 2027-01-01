package config

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestControlPlaneDefaults(t *testing.T) {
	cfg := DefaultControlPlaneConfig()
	if cfg.Mode != ModeAllInOne {
		t.Fatalf("mode = %q, want %q", cfg.Mode, ModeAllInOne)
	}
	if cfg.ListenAddr != "127.0.0.1:8080" {
		t.Fatalf("listen = %q, want 127.0.0.1:8080", cfg.ListenAddr)
	}
	if cfg.DataDir != "./data" {
		t.Fatalf("data_dir = %q, want ./data", cfg.DataDir)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestLoadControlPlaneConfigPrecedence(t *testing.T) {
	tmp := t.TempDir()
	cfgFile := filepath.Join(tmp, "compute.json")
	if err := os.WriteFile(cfgFile, []byte(`{
		"mode": "control-plane",
		"listen_addr": "0.0.0.0:9090",
		"data_dir": "/tmp/file-data",
		"dns_enabled": true,
		"dns_base_domain": "compute.local"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("COMPUTE_ADMIN_PASSWORD", "s3cret")
	t.Setenv("COMPUTE_JWT_SECRET", "jwt-key")
	t.Setenv("COMPUTE_LISTEN", "127.0.0.1:18080")

	cfg, err := LoadControlPlaneConfig(cfgFile)
	if err != nil {
		t.Fatalf("LoadControlPlaneConfig: %v", err)
	}
	if cfg.Mode != ModeControlPlane {
		t.Fatalf("mode = %q, want %q", cfg.Mode, ModeControlPlane)
	}
	if cfg.ListenAddr != "127.0.0.1:18080" {
		t.Fatalf("listen = %q, want env override 127.0.0.1:18080", cfg.ListenAddr)
	}
	if cfg.AdminPassword != "s3cret" || cfg.JWTSecret != "jwt-key" {
		t.Fatalf("secrets not loaded from env")
	}
	if !cfg.DNSEnabled || len(cfg.DNSBaseDomains()) != 1 || cfg.DNSBaseDomains()[0] != "compute.local" {
		t.Fatalf("dns fields mismatch: enabled=%v domains=%v", cfg.DNSEnabled, cfg.DNSBaseDomains())
	}
}

func TestLoadNodeConfigEnvAndLabels(t *testing.T) {
	t.Setenv("COMPUTE_SERVER_URL", "wss://cp.example.com/api/v1/nodelink")
	t.Setenv("COMPUTE_NODE_TOKEN", "ntok_abc")
	t.Setenv("COMPUTE_NODE_NAME", "laptop-1")
	t.Setenv("COMPUTE_NODE_POOL", "home")
	t.Setenv("COMPUTE_NODE_LABELS", "tier=edge,region=local")
	t.Setenv("COMPUTE_NO_CNI", "true")

	cfg, err := LoadNodeConfig("")
	if err != nil {
		t.Fatalf("LoadNodeConfig: %v", err)
	}
	if err := cfg.ValidateStandalone(); err != nil {
		t.Fatalf("ValidateStandalone: %v", err)
	}
	if cfg.NodeName != "laptop-1" || cfg.PoolID != "home" || !cfg.NoCNI {
		t.Fatalf("unexpected node config: %+v", cfg)
	}
	if cfg.Labels["tier"] != "edge" || cfg.Labels["region"] != "local" {
		t.Fatalf("unexpected labels: %+v", cfg.Labels)
	}
}

func TestNormalizeMode(t *testing.T) {
	cases := map[string]string{
		"":              ModeAllInOne,
		"all-in-one":    ModeAllInOne,
		"control-plane": ModeControlPlane,
		"master":        ModeControlPlane,
	}
	for in, want := range cases {
		got, err := NormalizeMode(in)
		if err != nil || got != want {
			t.Errorf("NormalizeMode(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	if _, err := NormalizeMode("bogus"); err == nil {
		t.Fatal("expected error for invalid mode")
	}
}

func TestRepoDaemonJSONValidates(t *testing.T) {
	cfg, err := LoadControlPlaneConfig(filepath.Join("..", "..", "config", "daemon.json"))
	if err != nil {
		t.Fatalf("LoadControlPlaneConfig(config/daemon.json): %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate(config/daemon.json): %v", err)
	}
}

func TestConfigDerivedPathsAndValidation(t *testing.T) {
	tmp := t.TempDir()

	// 1. JSON setting only data_dir must update all derived paths.
	cfgPath := filepath.Join(tmp, "only-datadir.json")
	if err := os.WriteFile(cfgPath, []byte(`{"data_dir": "/var/lib/custom"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadControlPlaneConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadControlPlaneConfig: %v", err)
	}
	if cfg.DBPath != "/var/lib/custom/compute.db" ||
		cfg.ArtifactsDir != "/var/lib/custom/artifacts" ||
		cfg.Node.StateDir != "/var/lib/custom/node" ||
		cfg.Node.PodmanStorageDir != "/var/lib/custom/node/podman" {
		t.Fatalf("derived paths did not follow JSON data_dir: db=%q art=%q state=%q podman=%q",
			cfg.DBPath, cfg.ArtifactsDir, cfg.Node.StateDir, cfg.Node.PodmanStorageDir)
	}

	// 2. COMPUTE_DATA_DIR must NOT clobber explicit db_path set in JSON.
	cfgExplicit := filepath.Join(tmp, "explicit-db.json")
	if err := os.WriteFile(cfgExplicit, []byte(`{"data_dir": "/var/lib/file", "db_path": "/mnt/fast/compute.db"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMPUTE_DATA_DIR", "/var/lib/envdata")
	cfg2, err := LoadControlPlaneConfig(cfgExplicit)
	if err != nil {
		t.Fatalf("LoadControlPlaneConfig(explicit): %v", err)
	}
	if cfg2.DBPath != "/mnt/fast/compute.db" {
		t.Fatalf("COMPUTE_DATA_DIR clobbered explicit JSON db_path: got %q", cfg2.DBPath)
	}
	if cfg2.ArtifactsDir != "/var/lib/envdata/artifacts" {
		t.Fatalf("non-explicit artifacts_dir did not follow COMPUTE_DATA_DIR: got %q", cfg2.ArtifactsDir)
	}

	// 3. LoadNodeConfig with COMPUTE_STATE_DIR derives PodmanStorageDir.
	t.Setenv("COMPUTE_STATE_DIR", "/var/lib/worker-node")
	ncfg, err := LoadNodeConfig("")
	if err != nil {
		t.Fatalf("LoadNodeConfig: %v", err)
	}
	if ncfg.PodmanStorageDir != "/var/lib/worker-node/podman" {
		t.Fatalf("PodmanStorageDir = %q, want /var/lib/worker-node/podman", ncfg.PodmanStorageDir)
	}

	// 4. Validate rejects negative/NaN/Inf rate limits and negative min_free_disk_mb.
	bad := DefaultControlPlaneConfig()
	bad.RateLimitRPS = -1
	if err := bad.Validate(); err == nil {
		t.Fatal("expected Validate error for negative rate_limit_rps")
	}
	bad.RateLimitRPS = math.NaN()
	if err := bad.Validate(); err == nil {
		t.Fatal("expected Validate error for NaN rate_limit_rps")
	}
	bad.RateLimitRPS = 10
	bad.RateLimitBurst = -5
	if err := bad.Validate(); err == nil {
		t.Fatal("expected Validate error for negative rate_limit_burst")
	}
	bad.RateLimitBurst = 10
	bad.Node.MinFreeDiskMB = -1
	if err := bad.Validate(); err == nil {
		t.Fatal("expected Validate error for negative min_free_disk_mb")
	}
}
