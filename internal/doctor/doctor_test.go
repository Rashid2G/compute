package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/image"
)

func writeFakeImages(t *testing.T, dir string) {
	t.Helper()
	kernel := make([]byte, 256)
	copy(kernel, "\x7fELF")
	if err := os.WriteFile(filepath.Join(dir, "vmlinux"), kernel, 0644); err != nil {
		t.Fatal(err)
	}
	rootfs := make([]byte, 4096)
	rootfs[1024+56] = 0x53
	rootfs[1024+57] = 0xEF
	if err := os.WriteFile(filepath.Join(dir, "ubuntu-24.04.ext4"), rootfs, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestImageChecks(t *testing.T) {
	dir := t.TempDir()
	writeFakeImages(t, dir)

	if c := checkKernel(dir, "vmlinux"); !c.OK {
		t.Fatalf("kernel check failed: %+v", c)
	}
	if c := checkRootfs(dir, "ubuntu-24.04.ext4"); !c.OK {
		t.Fatalf("rootfs check failed: %+v", c)
	}
	if c := checkKernel(dir, "missing"); c.OK || c.Remediation == "" {
		t.Fatalf("expected failed kernel check with remediation, got %+v", c)
	}

	if err := os.WriteFile(filepath.Join(dir, "bad.ext4"), []byte("nope"), 0644); err != nil {
		t.Fatal(err)
	}
	if c := checkRootfs(dir, "bad.ext4"); c.OK {
		t.Fatalf("expected failed rootfs check: %+v", c)
	}
}

func TestSSHKeyCheck(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "ssh", "id_ed25519")
	writeFakeImages(t, dir)
	if _, err := image.Bootstrap(context.Background(), image.BootstrapOptions{
		Mode: image.ModePrebuilt, ImagesDir: dir, SSHKeyPath: key, CurrentArch: "amd64",
	}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if c := checkSSHKey(key); !c.OK {
		t.Fatalf("ssh key check failed: %+v", c)
	}
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if c := checkSSHKey(key); c.OK || c.Severity != Warning {
		t.Fatalf("expected permission warning, got %+v", c)
	}
	if c := checkSSHKey(filepath.Join(dir, "missing")); c.OK || c.Remediation == "" {
		t.Fatalf("expected missing key failure, got %+v", c)
	}
}

func TestDatabaseWritable(t *testing.T) {
	dir := t.TempDir()
	if c := checkDBWritable(filepath.Join(dir, "data", "compute.db")); !c.OK {
		t.Fatalf("db check failed: %+v", c)
	}
}

func TestReportAggregation(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.DBPath = filepath.Join(t.TempDir(), "db", "compute.db")
	cfg.Images.ImagesDir = t.TempDir()
	cfg.Images.SSHKeyPath = filepath.Join(cfg.Images.ImagesDir, "ssh", "id_ed25519")
	report := Preflight(cfg)
	if report.OK {
		t.Fatal("expected unready report for empty images dir")
	}
	found := false
	for _, c := range report.Failures() {
		if c.Name == "rootfs" || c.Name == "kernel" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected image failure in %+v", report.Failures())
	}
}

func TestHostNetworkCheck(t *testing.T) {
	t.Setenv("COMPUTE_HOST_NETWORK", "1")
	if c := checkHostNetwork(); !c.OK {
		t.Fatalf("host network check failed: %+v", c)
	}
}

func TestMasterModeSkipsHostVirtualizationChecks(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.Mode = config.ModeMaster
	cfg.Server.DBPath = filepath.Join(t.TempDir(), "master", "state.db")
	cfg.Server.FirecrackerBin = "/does/not/exist/firecracker"
	cfg.Images.ImagesDir = filepath.Join(t.TempDir(), "missing-images")
	cfg.Images.SSHKeyPath = filepath.Join(t.TempDir(), "missing-ssh")

	report := Preflight(cfg)
	if !report.OK {
		t.Fatalf("expected master preflight to pass without KVM/images/firecracker, got failures: %+v", report.Failures())
	}
	seenMode := false
	for _, c := range report.Checks {
		if c.Name == "mode" && c.Detail == config.ModeMaster {
			seenMode = true
		}
		if c.Name == "kvm" || c.Name == "firecracker" || c.Name == "kernel" || c.Name == "rootfs" {
			t.Fatalf("unexpected local runtime check %q in master mode", c.Name)
		}
	}
	if !seenMode {
		t.Fatalf("expected mode check in report: %+v", report.Checks)
	}
}

func TestRunWorkerChecks(t *testing.T) {
	dir := t.TempDir()
	imagesDir := filepath.Join(dir, "images")
	if err := os.MkdirAll(imagesDir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFakeImages(t, imagesDir)
	notExecFC := filepath.Join(dir, "firecracker")
	if err := os.WriteFile(notExecFC, []byte("stub"), 0644); err != nil {
		t.Fatal(err)
	}

	report := PreflightWorker(WorkerCheckConfig{
		DataDir:        dir,
		ImagesDir:      imagesDir,
		DBPath:         filepath.Join(dir, "worker", "worker.db"),
		FirecrackerBin: notExecFC,
	})
	if report.OK {
		t.Fatal("expected worker preflight to fail when firecracker and ssh key are missing")
	}
	names := map[string]bool{}
	for _, c := range report.Failures() {
		names[c.Name] = true
	}
	if !names["firecracker"] || !names["ssh_key"] {
		t.Fatalf("expected firecracker and ssh_key failures, got %+v", report.Failures())
	}
}

func TestNonKVMContainerOnlyHostIsReady(t *testing.T) {
	t.Setenv("COMPUTE_HOST_NETWORK", "1")
	dir := t.TempDir()
	imagesDir := filepath.Join(dir, "images")
	if err := os.MkdirAll(imagesDir, 0755); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(imagesDir, "ssh", "id_ed25519")
	writeFakeImages(t, imagesDir)
	if _, err := image.Bootstrap(context.Background(), image.BootstrapOptions{
		Mode: image.ModePrebuilt, ImagesDir: imagesDir, SSHKeyPath: keyPath, CurrentArch: "amd64",
	}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	// Remove kernel/rootfs so Firecracker cannot be considered ready.
	_ = os.Remove(filepath.Join(imagesDir, "vmlinux"))
	_ = os.Remove(filepath.Join(imagesDir, "ubuntu-24.04.ext4"))

	probes := runtimeProbes{
		arch:     "amd64",
		openKVM:  func() error { return os.ErrNotExist },
		statFile: func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		lookPath: func(bin string) (string, error) {
			if bin == "podman" {
				return "/usr/bin/podman", nil
			}
			return "", os.ErrNotExist
		},
		execOutput: func(name string, args ...string) ([]byte, error) {
			return []byte(`{"host":{"security":{"rootless":false}}}`), nil
		},
		geteuid: func() int { return 0 },
	}

	report := runLocalRuntimeChecksWith(runtimeCheckParams{
		Mode:               config.ModeAllInOne,
		DBPath:             filepath.Join(dir, "db", "state.db"),
		ImagesDir:          imagesDir,
		DefaultKernel:      "vmlinux",
		DefaultRootfs:      "ubuntu-24.04.ext4",
		SSHKeyPath:         keyPath,
		FirecrackerBin:     "/nonexistent/firecracker",
		MinFreeDiskSpaceMB: 1,
		IncludeBridge:      false,
	}, probes)

	if !report.OK {
		t.Fatalf("expected non-KVM container-only report OK=true, got failures: %+v", report.Failures())
	}
	byName := map[string]Check{}
	for _, c := range report.Checks {
		byName[c.Name] = c
	}
	if !byName["runtimes"].OK || !strings.Contains(byName["runtimes"].Detail, "podman") {
		t.Fatalf("expected runtimes pass mentioning podman, got %+v", byName["runtimes"])
	}
	if !byName["podman"].OK {
		t.Fatalf("expected podman check OK, got %+v", byName["podman"])
	}
	for _, name := range []string{"kvm", "firecracker", "kernel", "rootfs", "qemu"} {
		c, ok := byName[name]
		if !ok {
			t.Fatalf("expected check %q in report", name)
		}
		if c.OK || c.Severity != Warning {
			t.Fatalf("expected %q downgraded to warning failure, got %+v", name, c)
		}
	}
}

func TestZeroRuntimesAvailableIsUnready(t *testing.T) {
	t.Setenv("COMPUTE_HOST_NETWORK", "1")
	dir := t.TempDir()
	imagesDir := filepath.Join(dir, "images")
	if err := os.MkdirAll(imagesDir, 0755); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(imagesDir, "ssh", "id_ed25519")
	writeFakeImages(t, imagesDir)
	if _, err := image.Bootstrap(context.Background(), image.BootstrapOptions{
		Mode: image.ModePrebuilt, ImagesDir: imagesDir, SSHKeyPath: keyPath, CurrentArch: "amd64",
	}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	probes := runtimeProbes{
		arch:     "amd64",
		openKVM:  func() error { return os.ErrNotExist },
		statFile: func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		lookPath: func(string) (string, error) { return "", os.ErrNotExist },
		execOutput: func(name string, args ...string) ([]byte, error) {
			return nil, os.ErrNotExist
		},
		geteuid: func() int { return 1000 },
	}

	report := runLocalRuntimeChecksWith(runtimeCheckParams{
		Mode:               config.ModeAllInOne,
		DBPath:             filepath.Join(dir, "db", "state.db"),
		ImagesDir:          imagesDir,
		DefaultKernel:      "vmlinux",
		DefaultRootfs:      "ubuntu-24.04.ext4",
		SSHKeyPath:         keyPath,
		FirecrackerBin:     "/nonexistent/firecracker",
		MinFreeDiskSpaceMB: 1,
		IncludeBridge:      false,
	}, probes)

	if report.OK {
		t.Fatalf("expected report OK=false when zero runtimes are available: %+v", report.Checks)
	}
	var rtCheck *Check
	for i := range report.Checks {
		if report.Checks[i].Name == "runtimes" {
			rtCheck = &report.Checks[i]
			break
		}
	}
	if rtCheck == nil || rtCheck.OK || rtCheck.Severity != Critical {
		t.Fatalf("expected critical runtimes failure, got %+v", rtCheck)
	}
	for _, want := range []string{"Firecracker", "QEMU", "Podman"} {
		if !strings.Contains(rtCheck.Remediation, want) {
			t.Fatalf("expected runtimes remediation to mention %q, got %q", want, rtCheck.Remediation)
		}
	}
}

func TestCheckFirewallConflictsWith(t *testing.T) {
	t.Run("detects stale legacy per-VM DROP and COMPUTE chain rules", func(t *testing.T) {
		probes := runtimeProbes{
			execOutput: func(name string, args ...string) ([]byte, error) {
				if name == "nft" {
					return []byte("table inet compute {}"), nil
				}
				if name == "iptables" && len(args) == 3 && args[2] == "FORWARD" {
					return []byte(strings.Join([]string{
						"-P FORWARD ACCEPT",
						"-A FORWARD -i mft3br0 ! -o mft3br0 -j COMPUTE_EGRESS",
						"-A FORWARD -s 172.16.0.2/32 ! -o mft3br0 -j DROP",
						"-A FORWARD -i docker0 ! -o docker0 -j ACCEPT",
					}, "\n")), nil
				}
				return []byte("-P INPUT ACCEPT\n-A INPUT -j ts-input\n"), nil
			},
		}

		c := checkFirewallConflictsWith("mft3br0", probes)
		if c.OK {
			t.Fatalf("expected conflict warning, got OK: %+v", c)
		}
		if c.Severity != Warning {
			t.Fatalf("expected Warning severity, got %s", c.Severity)
		}
		if !strings.Contains(c.Detail, "2 stale legacy iptables rule(s)") {
			t.Fatalf("unexpected detail: %s", c.Detail)
		}
	})

	t.Run("ignores docker passthrough ACCEPT rules and unrelated rules", func(t *testing.T) {
		probes := runtimeProbes{
			execOutput: func(name string, args ...string) ([]byte, error) {
				if name == "nft" {
					return []byte("table inet compute {}"), nil
				}
				if name == "iptables" && len(args) == 3 && args[2] == "FORWARD" {
					return []byte(strings.Join([]string{
						"-P FORWARD DROP",
						"-A FORWARD -i mft3br0 -j ACCEPT",
						"-A FORWARD -o mft3br0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT",
						"-A FORWARD -j DOCKER-USER",
						"-A FORWARD -j ts-forward",
					}, "\n")), nil
				}
				return []byte("-P INPUT ACCEPT\n-A INPUT -j ts-input\n"), nil
			},
		}

		c := checkFirewallConflictsWith("mft3br0", probes)
		if !c.OK {
			t.Fatalf("expected clean check, got failure: %+v", c)
		}
	})
}
