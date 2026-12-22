package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Rashid2G/compute/internal/network"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.EffectiveMode() != ModeAllInOne || cfg.IsMasterOnly() {
		t.Fatalf("expected default mode %q, got %q", ModeAllInOne, cfg.EffectiveMode())
	}
	if cfg.Server.ListenAddr != "127.0.0.1:18080" {
		t.Fatalf("expected 127.0.0.1:18080, got %s", cfg.Server.ListenAddr)
	}
	if cfg.Network.Mode != network.ModeNAT {
		t.Fatalf("expected mode nat, got %s", cfg.Network.Mode)
	}
	if cfg.Defaults.VCPUs != 1 || cfg.Defaults.MemoryMB != 2048 {
		t.Fatalf("unexpected defaults: %+v", cfg.Defaults)
	}
	if cfg.Defaults.DiskSizeMB != DefaultDiskSizeMB {
		t.Fatalf("expected %d disk, got %d", DefaultDiskSizeMB, cfg.Defaults.DiskSizeMB)
	}
	if cfg.Defaults.Image != "ubuntu-24" {
		t.Fatalf("expected image ubuntu-24, got %s", cfg.Defaults.Image)
	}
	if cfg.Resources.MinFreeDiskSpaceMB != 512 {
		t.Fatalf("expected 512MB min free, got %d", cfg.Resources.MinFreeDiskSpaceMB)
	}
	if !cfg.Server.CgroupEnforce {
		t.Fatalf("expected CgroupEnforce to be true by default")
	}
	if cfg.Server.JailerEnabled {
		t.Fatalf("expected JailerEnabled to be false by default")
	}
	if cfg.Server.JailerBinary != "/usr/local/bin/jailer" {
		t.Fatalf("expected default JailerBinary /usr/local/bin/jailer, got %s", cfg.Server.JailerBinary)
	}
	if cfg.Server.JailerBaseDir != "/srv/jailer" {
		t.Fatalf("expected default JailerBaseDir /srv/jailer, got %s", cfg.Server.JailerBaseDir)
	}
	if cfg.Server.AdminUsername != "admin" {
		t.Fatalf("expected default AdminUsername admin, got %s", cfg.Server.AdminUsername)
	}
	if cfg.Server.AdminEmail != "admin@compute.local" {
		t.Fatalf("expected default AdminEmail admin@compute.local, got %s", cfg.Server.AdminEmail)
	}
	if cfg.Server.SignupEnabled {
		t.Fatalf("expected SignupEnabled to be false by default")
	}
}

func TestTiersAndValidation(t *testing.T) {
	tiers := GetSupportedTiers()
	if len(tiers) != 3 {
		t.Fatalf("expected 3 fixed tiers, got %d", len(tiers))
	}

	// Valid tiers: 1, 2, 4, 8, 16
	v, m, d, err := ValidateAndNormalizeSpecs(1, 0, 0)
	if err != nil || v != 1 || m != 2048 || d != DefaultDiskSizeMB {
		t.Fatalf("tier 1 normalization failed: v=%d m=%d d=%d err=%v", v, m, d, err)
	}

	v, m, d, err = ValidateAndNormalizeSpecs(2, 0, 0)
	if err != nil || v != 2 || m != 4096 || d != DefaultDiskSizeMB {
		t.Fatalf("tier 2 normalization failed: v=%d m=%d d=%d err=%v", v, m, d, err)
	}

	v, m, d, err = ValidateAndNormalizeSpecs(4, 0, 102400)
	if err != nil || v != 4 || m != 8192 || d != DiskSize100GB {
		t.Fatalf("tier 4 normalization failed: v=%d m=%d d=%d err=%v", v, m, d, err)
	}

	v, m, d, err = ValidateAndNormalizeSpecs(8, 0, 0)
	if err != nil || v != 8 || m != 16384 || d != DefaultDiskSizeMB {
		t.Fatalf("tier 8 normalization failed: v=%d m=%d d=%d err=%v", v, m, d, err)
	}

	v, m, d, err = ValidateAndNormalizeSpecs(16, 0, 0)
	if err != nil || v != 16 || m != 32768 || d != DefaultDiskSizeMB {
		t.Fatalf("tier 16 normalization failed: v=%d m=%d d=%d err=%v", v, m, d, err)
	}

	// Explicit 50GB and 100GB remain backwards-compatible
	v, m, d, err = ValidateAndNormalizeSpecs(1, 0, 50)
	if err != nil || v != 1 || m != 2048 || d != DiskSize50GB {
		t.Fatalf("50GB normalization failed: v=%d m=%d d=%d err=%v", v, m, d, err)
	}

	// 100GB via 100
	v, m, d, err = ValidateAndNormalizeSpecs(2, 2048, 100)
	if err != nil || v != 2 || m != 2048 || d != DiskSize100GB {
		t.Fatalf("100GB normalization failed: v=%d m=%d d=%d err=%v", v, m, d, err)
	}

	// Invalid vCPUs
	_, _, _, err = ValidateAndNormalizeSpecs(3, 0, 0)
	if err == nil {
		t.Fatalf("expected error for 3 vcpus, got nil")
	}

	_, _, _, err = ValidateAndNormalizeSpecs(32, 0, 0)
	if err == nil {
		t.Fatalf("expected error for 32 vcpus, got nil")
	}

	// Custom disk sizes: 2048 MB, 20 GB, 100 GB
	v, m, d, err = ValidateAndNormalizeSpecs(1, 0, 2048)
	if err != nil || v != 1 || m != 2048 || d != 2048 {
		t.Fatalf("custom 2048 MB disk normalization failed: v=%d m=%d d=%d err=%v", v, m, d, err)
	}

	v, m, d, err = ValidateAndNormalizeSpecs(2, 0, 20)
	if err != nil || v != 2 || m != 4096 || d != 20480 {
		t.Fatalf("custom 20 GB disk normalization failed: v=%d m=%d d=%d err=%v", v, m, d, err)
	}

	// Invalid disk size (< 512 MB or negative)
	_, _, d, err = ValidateAndNormalizeSpecs(1, 0, -10)
	// negative defaults to DefaultDiskSizeMB
	if err != nil || d != DefaultDiskSizeMB {
		t.Fatalf("expected negative disk to default to %d, got %d (err: %v)", DefaultDiskSizeMB, d, err)
	}

	// ValidateImage
	img, err := ValidateImage("ubuntu-24")
	if err != nil || img != "ubuntu-24" {
		t.Fatalf("expected valid ubuntu-24, got %s, err: %v", img, err)
	}
	img, err = ValidateImage("ubuntu-24.04")
	if err != nil || img != "ubuntu-24" {
		t.Fatalf("expected valid ubuntu-24, got %s, err: %v", img, err)
	}
	_, err = ValidateImage("alpine")
	if err == nil {
		t.Fatalf("expected error for alpine, got nil")
	}
	_, err = ValidateImage("debian")
	if err == nil {
		t.Fatalf("expected error for debian, got nil")
	}
}

func TestLoadGlobalConfigFile(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.json")

	content := `{
		"server": {
			"listen": "127.0.0.1:19090",
			"db_path": "/tmp/test.db",
			"firecracker_bin": "/usr/bin/firecracker"
		},
		"network": {
			"mode": "wired",
			"bridge_name": "br-wired",
			"physical_nic": "eth1",
			"subnet": "192.168.10.0/24",
			"gateway_ip": "192.168.10.1"
		},
		"defaults": {
			"vcpus": 4,
			"memory_mb": 2048,
			"disk_size_mb": 51200,
			"image": "ubuntu-24"
		},
		"resources": {
			"max_running_vms": 3,
			"max_total_vcpus": 8,
			"max_total_memory_mb": 8192,
			"max_total_disk_mb": 20480,
			"min_free_disk_space_mb": 1024
		}
	}`

	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfigFile(configPath)
	if err != nil {
		t.Fatalf("LoadConfigFile error = %v", err)
	}

	if cfg.ConfigPath != configPath {
		t.Fatalf("expected ConfigPath %s, got %s", configPath, cfg.ConfigPath)
	}
	if cfg.Server.ListenAddr != "127.0.0.1:19090" {
		t.Fatalf("expected listen addr 127.0.0.1:19090, got %s", cfg.Server.ListenAddr)
	}
	if cfg.Network.Mode != network.ModeWired {
		t.Fatalf("expected mode wired, got %s", cfg.Network.Mode)
	}
	if cfg.Network.GatewayIP != "192.168.10.1" {
		t.Fatalf("expected gateway 192.168.10.1, got %s", cfg.Network.GatewayIP)
	}
	if cfg.Defaults.VCPUs != 4 || cfg.Defaults.MemoryMB != 2048 || cfg.Defaults.Image != "ubuntu-24" {
		t.Fatalf("unexpected defaults: %+v", cfg.Defaults)
	}
	if cfg.Resources.MaxRunningVMs != 3 || cfg.Resources.MaxTotalVCPUs != 8 {
		t.Fatalf("unexpected resources: %+v", cfg.Resources)
	}
}

func TestLoadLegacyNetworkConfig(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "network.json")

	content := `{
		"mode": "nat",
		"bridge_name": "mft3br0",
		"bridge_ip": "172.16.0.1/16",
		"subnet": "172.16.0.0/16"
	}`

	if err := os.WriteFile(legacyPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfigFile(legacyPath)
	if err != nil {
		t.Fatalf("LoadConfigFile legacy error = %v", err)
	}

	if cfg.ConfigPath != legacyPath {
		t.Fatalf("expected ConfigPath %s, got %s", legacyPath, cfg.ConfigPath)
	}
	if cfg.Network.Mode != network.ModeNAT {
		t.Fatalf("expected mode nat, got %s", cfg.Network.Mode)
	}
	if cfg.Network.BridgeName != "mft3br0" {
		t.Fatalf("expected bridge mft3br0, got %s", cfg.Network.BridgeName)
	}
	if cfg.Network.BridgeIP != "172.16.0.1/16" {
		t.Fatalf("expected bridge ip 172.16.0.1/16, got %s", cfg.Network.BridgeIP)
	}
	if cfg.Network.SubnetCIDR != "172.16.0.0/16" {
		t.Fatalf("expected subnet 172.16.0.0/16, got %s", cfg.Network.SubnetCIDR)
	}
}

func TestResolveConfigPath(t *testing.T) {
	dir := t.TempDir()
	customPath := filepath.Join(dir, "custom.json")
	if err := os.WriteFile(customPath, []byte(`{"server":{"listen":"127.0.0.1:12345"}}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, resolvedPath, err := ResolveConfig(customPath)
	if err != nil {
		t.Fatalf("ResolveConfig error = %v", err)
	}
	if resolvedPath != customPath {
		t.Fatalf("expected resolvedPath %s, got %s", customPath, resolvedPath)
	}
	if cfg.ConfigPath != customPath {
		t.Fatalf("expected cfg.ConfigPath %s, got %s", customPath, cfg.ConfigPath)
	}
}

func TestServerConfigNormalizedPublicURL(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"https://compute-lab.tailb1be99.ts.net/", "https://compute-lab.tailb1be99.ts.net"},
		{"http://127.0.0.1:18080", "http://127.0.0.1:18080"},
		{"compute-lab.tailb1be99.ts.net", "https://compute-lab.tailb1be99.ts.net"},
		{"  https://example.com/base/  ", "https://example.com/base"},
	}
	for _, tc := range cases {
		if got := (ServerConfig{PublicURL: tc.in}).NormalizedPublicURL(); got != tc.want {
			t.Errorf("NormalizedPublicURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestServeModeSelection(t *testing.T) {
	cases := []struct {
		name   string
		server ServerConfig
		mode   string
		domain string
	}{
		{
			name:   "explicit serve domain",
			server: ServerConfig{ListenAddr: "0.0.0.0:18080", ServeDomain: "serves.example.com"},
			mode:   "subdomain",
			domain: "serves.example.com",
		},
		{
			name:   "loopback defaults to localhost subdomains",
			server: ServerConfig{ListenAddr: "127.0.0.1:18080"},
			mode:   "subdomain",
			domain: "localhost",
		},
		{
			name:   "public URL forces port mode",
			server: ServerConfig{ListenAddr: "127.0.0.1:18080", PublicURL: "https://compute-lab.tailb1be99.ts.net"},
			mode:   "port",
			domain: "",
		},
		{
			name:   "non-loopback bind without a domain uses ports",
			server: ServerConfig{ListenAddr: "0.0.0.0:18080"},
			mode:   "port",
			domain: "",
		},
	}
	for _, tc := range cases {
		cfg := GlobalConfig{Server: tc.server}
		if got := cfg.ServeMode(); got != tc.mode {
			t.Errorf("%s: ServeMode() = %q, want %q", tc.name, got, tc.mode)
		}
		if got := cfg.ServeDomainResolved(); got != tc.domain {
			t.Errorf("%s: ServeDomainResolved() = %q, want %q", tc.name, got, tc.domain)
		}
	}
}

func TestServePortRangeAndScheme(t *testing.T) {
	cfg := GlobalConfig{Server: ServerConfig{}}
	start, end := cfg.ServePortRange()
	if start != 18400 || end != 18500 {
		t.Fatalf("default range = %d-%d", start, end)
	}

	cfg.Server.ServePortStart = 20000
	cfg.Server.ServePortEnd = 19999
	start, end = cfg.ServePortRange()
	if start != 20000 || end != 20000 {
		t.Fatalf("clamped range = %d-%d", start, end)
	}

	if got := (GlobalConfig{Server: ServerConfig{ServeDomain: "serves.example.com"}}).ServeScheme(); got != "https" {
		t.Fatalf("subdomain scheme = %q, want https", got)
	}
	if got := (GlobalConfig{Server: ServerConfig{PublicURL: "https://compute.example.com"}}).ServeScheme(); got != "http" {
		t.Fatalf("port-mode scheme = %q, want http without serve TLS", got)
	}
	if got := (GlobalConfig{Server: ServerConfig{}}).ServeScheme(); got != "http" {
		t.Fatalf("scheme = %q, want http", got)
	}
	if got := (GlobalConfig{Server: ServerConfig{ServeTLSCertFile: "/cert"}}).ServeScheme(); got != "https" {
		t.Fatalf("scheme with serve TLS = %q, want https", got)
	}
}

func TestEnvAPIPortPreservesListenHostAndZeroIntOverride(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	content := `{
		"server": {"listen": "0.0.0.0:18080"},
		"resources": {"max_running_vms": 5, "min_free_disk_space_mb": 1024}
	}`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMPUTE_API_PORT", "19090")
	t.Setenv("COMPUTE_MAX_RUNNING_VMS", "0")
	t.Setenv("COMPUTE_MIN_FREE_DISK_MB", "0")

	cfg, err := LoadConfigFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFile: %v", err)
	}
	if cfg.Server.ListenAddr != "0.0.0.0:19090" {
		t.Fatalf("expected ListenAddr 0.0.0.0:19090, got %s", cfg.Server.ListenAddr)
	}
	if cfg.Resources.MaxRunningVMs != 0 {
		t.Fatalf("expected MaxRunningVMs 0, got %d", cfg.Resources.MaxRunningVMs)
	}
	if cfg.Resources.MinFreeDiskSpaceMB != 0 {
		t.Fatalf("expected MinFreeDiskSpaceMB 0, got %d", cfg.Resources.MinFreeDiskSpaceMB)
	}
}

func TestModeNormalizationAndConfigFile(t *testing.T) {
	clearEnv(t)
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", ModeAllInOne, false},
		{"all-in-one", ModeAllInOne, false},
		{"allinone", ModeAllInOne, false},
		{"standalone", ModeAllInOne, false},
		{"local", ModeAllInOne, false},
		{"master", ModeMaster, false},
		{"MASTER", ModeMaster, false},
		{"control-plane", ModeMaster, false},
		{"controlplane", ModeMaster, false},
		{"worker", "", true},
		{"invalid", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeMode(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("NormalizeMode(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Fatalf("NormalizeMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "master.json")
	if err := os.WriteFile(path, []byte(`{"server":{"mode":"master","listen":"0.0.0.0:18080","firecracker_bin":"/nonexistent/firecracker"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfigFile(path)
	if err != nil {
		t.Fatalf("LoadConfigFile(master): %v", err)
	}
	if !cfg.IsMasterOnly() || cfg.EffectiveMode() != ModeMaster {
		t.Fatalf("expected master mode, got %+v", cfg.Server)
	}
	if cfg.Server.FirecrackerBin != "/nonexistent/firecracker" {
		t.Fatalf("master mode should not rewrite firecracker_bin via LookPath, got %q", cfg.Server.FirecrackerBin)
	}

	badPath := filepath.Join(dir, "bad-mode.json")
	if err := os.WriteFile(badPath, []byte(`{"server":{"mode":"bogus"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfigFile(badPath); err == nil {
		t.Fatal("expected error for invalid server.mode in JSON config")
	}
}

func TestValidateAndNormalizeSpecsForRuntime(t *testing.T) {
	t.Run("firecracker preserves legacy behavior", func(t *testing.T) {
		for _, rt := range []string{"", "firecracker", "microvm", "Firecracker"} {
			v, m, d, err := ValidateAndNormalizeSpecsForRuntime(rt, 0, 0, 0)
			if err != nil || v != 1 || m != 2048 || d != DefaultDiskSizeMB {
				t.Fatalf("rt=%q defaults mismatch: v=%d m=%d d=%d err=%v", rt, v, m, d, err)
			}
			v, m, d, err = ValidateAndNormalizeSpecsForRuntime(rt, 4, 0, 20)
			if err != nil || v != 4 || m != 8192 || d != 20480 {
				t.Fatalf("rt=%q tier4 mismatch: v=%d m=%d d=%d err=%v", rt, v, m, d, err)
			}
			if _, _, _, err := ValidateAndNormalizeSpecsForRuntime(rt, 3, 0, 0); err == nil {
				t.Fatalf("rt=%q expected error for 3 vcpus", rt)
			}
			if _, _, _, err := ValidateAndNormalizeSpecsForRuntime(rt, 1, 64, 0); err == nil {
				t.Fatalf("rt=%q expected error for 64 MB RAM", rt)
			}
		}
	})

	t.Run("qemu flexible specs", func(t *testing.T) {
		for _, rt := range []string{"qemu", "full-vm", "fullvm"} {
			v, m, d, err := ValidateAndNormalizeSpecsForRuntime(rt, 0, 0, 0)
			if err != nil || v != 2 || m != 2048 || d != 20480 {
				t.Fatalf("rt=%q defaults mismatch: v=%d m=%d d=%d err=%v", rt, v, m, d, err)
			}
		}
		v, m, d, err := ValidateAndNormalizeSpecsForRuntime("qemu", 3, 0, 40)
		if err != nil || v != 3 || m != 3072 || d != 40960 {
			t.Fatalf("qemu 3vcpu mismatch: v=%d m=%d d=%d err=%v", v, m, d, err)
		}
		v, m, d, err = ValidateAndNormalizeSpecsForRuntime("qemu", 1, 256, 1)
		if err != nil || v != 1 || m != 256 || d != 1024 {
			t.Fatalf("qemu min valid mismatch: v=%d m=%d d=%d err=%v", v, m, d, err)
		}
		if _, _, _, err := ValidateAndNormalizeSpecsForRuntime("qemu", 1, 128, 0); err == nil {
			t.Fatal("expected error for qemu 128 MB RAM")
		}
		if _, _, _, err := ValidateAndNormalizeSpecsForRuntime("qemu", 1, 512, 512); err == nil {
			t.Fatal("expected error for qemu 512 MB disk")
		}
		if _, _, _, err := ValidateAndNormalizeSpecsForRuntime("qemu", MaxVCPUsPerVM+1, 0, 0); err == nil {
			t.Fatal("expected error for qemu vcpus above max")
		}
	})

	t.Run("podman container specs", func(t *testing.T) {
		for _, rt := range []string{"podman", "container", "oci"} {
			v, m, d, err := ValidateAndNormalizeSpecsForRuntime(rt, 0, 0, 0)
			if err != nil || v != 1 || m != 512 || d != 0 {
				t.Fatalf("rt=%q defaults mismatch: v=%d m=%d d=%d err=%v", rt, v, m, d, err)
			}
		}
		v, m, d, err := ValidateAndNormalizeSpecsForRuntime("podman", 3, 64, 0)
		if err != nil || v != 3 || m != 64 || d != 0 {
			t.Fatalf("podman 64MB RAM / 0 disk failed: v=%d m=%d d=%d err=%v", v, m, d, err)
		}
		v, m, d, err = ValidateAndNormalizeSpecsForRuntime("podman", 2, 256, 10)
		if err != nil || v != 2 || m != 256 || d != 10240 {
			t.Fatalf("podman GB disk conversion failed: v=%d m=%d d=%d err=%v", v, m, d, err)
		}
		v, m, d, err = ValidateAndNormalizeSpecsForRuntime("podman", 2, 256, -5)
		if err != nil || v != 2 || m != 256 || d != 0 {
			t.Fatalf("podman negative disk should normalize to 0: v=%d m=%d d=%d err=%v", v, m, d, err)
		}
		v, m, d, err = ValidateAndNormalizeSpecsForRuntime("podman", 1, 128, 1024)
		if err != nil || v != 1 || m != 128 || d != 1024 {
			t.Fatalf("podman MB disk mismatch: v=%d m=%d d=%d err=%v", v, m, d, err)
		}
		if _, _, _, err := ValidateAndNormalizeSpecsForRuntime("podman", 1, 32, 0); err == nil {
			t.Fatal("expected error for podman 32 MB RAM")
		}
		if _, _, _, err := ValidateAndNormalizeSpecsForRuntime("podman", MaxVCPUsPerVM+1, 0, 0); err == nil {
			t.Fatal("expected error for podman vcpus above max")
		}
	})

	t.Run("unknown runtime rejected", func(t *testing.T) {
		if _, _, _, err := ValidateAndNormalizeSpecsForRuntime("docker-swarm", 1, 512, 0); err == nil {
			t.Fatal("expected error for unknown runtime")
		}
	})
}

func TestValidateImageForRuntime(t *testing.T) {
	cases := []struct {
		name    string
		rt      string
		in      string
		want    string
		wantErr bool
	}{
		// Firecracker defaults and custom images
		{"fc empty", "", "", DefaultImageName, false},
		{"fc ubuntu alias", "firecracker", "ubuntu-24.04", DefaultImageName, false},
		{"fc custom name", "microvm", "team/dev_base:v1.2-rc1", "team/dev_base:v1.2-rc1", false},
		{"fc traversal", "firecracker", "../escape", "", true},
		{"fc shell meta", "firecracker", "ubuntu;rm -rf /", "", true},
		{"fc too long", "firecracker", string(make([]byte, 129)), "", true},

		// QEMU defaults, names, URIs, and local image files
		{"qemu empty", "qemu", "", DefaultQEMUImageName, false},
		{"qemu name", "full-vm", "debian-12-cloudimg", "debian-12-cloudimg", false},
		{"qemu local qcow2", "qemu", "/var/lib/compute/images/fedora.qcow2", "/var/lib/compute/images/fedora.qcow2", false},
		{"qemu local img", "qemu", "images/rootfs.img", "images/rootfs.img", false},
		{"qemu local iso", "qemu", "/isos/installer.iso", "/isos/installer.iso", false},
		{"qemu https uri", "qemu", "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img", "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img", false},
		{"qemu file uri", "qemu", "file:///var/lib/compute/base.qcow2", "file:///var/lib/compute/base.qcow2", false},
		{"qemu bad file uri ext", "qemu", "file:///etc/passwd", "", true},
		{"qemu unsupported scheme", "qemu", "ftp://example.com/disk.qcow2", "", true},
		{"qemu traversal", "qemu", "/var/lib/../../etc/passwd.qcow2", "", true},
		{"qemu shell meta", "qemu", "debian.qcow2$(id)", "", true},

		// Podman OCI references
		{"podman empty", "podman", "", DefaultPodmanImageName, false},
		{"podman short name", "container", "alpine", "alpine", false},
		{"podman name tag", "oci", "ubuntu:24.04", "ubuntu:24.04", false},
		{"podman registry port", "podman", "localhost:5000/org/app:v1.0", "localhost:5000/org/app:v1.0", false},
		{"podman ghcr digest", "podman", "ghcr.io/example/my_app:1.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "ghcr.io/example/my_app:1.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", false},
		{"podman digest only", "podman", "docker.io/library/nginx@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "docker.io/library/nginx@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", false},
		{"podman whitespace", "podman", "ubuntu:24.04 --privileged", "", true},
		{"podman traversal", "podman", "registry.local/a/../b:latest", "", true},
		{"podman shell meta", "podman", "ubuntu:24.04;whoami", "", true},
		{"podman empty tag", "podman", "ubuntu:", "", true},
		{"podman bad digest", "podman", "ubuntu@sha256:nothex", "", true},
		{"podman empty segment", "podman", "docker.io//ubuntu:24.04", "", true},

		// Unknown runtime
		{"unknown runtime", "kata", "ubuntu:24.04", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateImageForRuntime(tc.rt, tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateImageForRuntime(%q, %q) got=%q err=%v wantErr=%v", tc.rt, tc.in, got, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Fatalf("ValidateImageForRuntime(%q, %q) = %q, want %q", tc.rt, tc.in, got, tc.want)
			}
		})
	}

	// Backward compatibility: legacy ValidateImage must still reject non-Ubuntu-24 names.
	if _, err := ValidateImage("team/dev_base:v1.2-rc1"); err == nil {
		t.Fatal("expected legacy ValidateImage to remain restricted to Ubuntu 24 aliases")
	}
}
