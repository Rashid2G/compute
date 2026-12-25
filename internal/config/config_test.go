package config

import (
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
