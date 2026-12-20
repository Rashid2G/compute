package worker

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
)

func TestParseRuntimes(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    []string
		wantErr bool
	}{
		{name: "empty", raw: "", want: nil},
		{name: "auto", raw: "auto", want: nil},
		{name: "all", raw: "all", want: nil},
		{name: "fc_alias_and_dedupe", raw: "fc, podman, firecracker, qemu", want: []string{"firecracker", "podman", "qemu"}},
		{name: "single_podman", raw: "podman", want: []string{"podman"}},
		{name: "invalid", raw: "firecracker,docker", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseRuntimes(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseRuntimes(%q): expected error, got %v", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseRuntimes(%q): unexpected error: %v", tc.raw, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParseRuntimes(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestFilterRuntimes(t *testing.T) {
	detected := map[string]api.RuntimeCapability{
		"firecracker": {Kind: "firecracker", Available: true, Version: "v1.10.1"},
		"qemu":        {Kind: "qemu", Available: false, ReasonUnavailable: "no kvm"},
		"podman":      {Kind: "podman", Available: true, Version: "5.0.0"},
	}

	all := FilterRuntimes(detected, nil)
	if len(all) != 3 {
		t.Fatalf("expected all 3 runtimes when allowed is nil, got %d", len(all))
	}

	onlyPodman := FilterRuntimes(detected, []string{"podman"})
	if len(onlyPodman) != 1 || !onlyPodman["podman"].Available {
		t.Fatalf("unexpected filtered runtimes: %+v", onlyPodman)
	}
	if _, ok := onlyPodman["firecracker"]; ok {
		t.Fatalf("expected firecracker to be filtered out: %+v", onlyPodman)
	}
}

func TestLoadConfigRuntimesEnv(t *testing.T) {
	t.Setenv("COMPUTE_CONTROL_PLANE", "https://cp.example.test")
	t.Setenv("COMPUTE_RUNTIMES", "fc,podman")

	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	want := []string{"firecracker", "podman"}
	if !reflect.DeepEqual(cfg.Runtimes, want) {
		t.Fatalf("cfg.Runtimes = %v, want %v", cfg.Runtimes, want)
	}

	t.Setenv("COMPUTE_RUNTIMES", "invalid-rt")
	if _, err := LoadConfig(""); err == nil {
		t.Fatal("expected error for invalid COMPUTE_RUNTIMES")
	}
}

func TestNodeCredentialsCACertPathPersistence(t *testing.T) {
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	in := &NodeCredentials{
		NodeID:          "nod_ca_test",
		Name:            "edge-ca",
		PoolID:          "default",
		ControlPlaneURL: "https://cp.example.test",
		Credential:      "cmpn_secret_123",
		CACertPath:      "/etc/ssl/certs/compute-ca.pem",
		JoinedAt:        time.Now().UTC(),
	}
	if err := SaveCredentials(credsPath, in); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	loaded, err := LoadCredentials(credsPath)
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if loaded.CACertPath != in.CACertPath {
		t.Fatalf("loaded.CACertPath = %q, want %q", loaded.CACertPath, in.CACertPath)
	}
}
