package doctor

import (
	"errors"
	"os"
	"testing"

	"github.com/Rashid2G/compute/internal/csi"
)

func TestRunWithAllHealthy(t *testing.T) {
	probedStateDir := ""
	p := Probes{
		GOOS:    "linux",
		GOARCH:  "amd64",
		OpenKVM: func() error { return nil },
		ReadFile: func(path string) ([]byte, error) {
			if path == "/proc/sys/net/ipv4/ip_forward" {
				return []byte("1\n"), nil
			}
			return []byte("cpu memory pids io\n"), nil
		},
		Stat: func(path string) (os.FileInfo, error) {
			return nil, nil
		},
		LookPath: func(file string) (string, error) {
			return "/usr/bin/" + file, nil
		},
		ExecOutput: func(name string, args ...string) ([]byte, error) {
			return []byte(""), nil
		},
		DiskStats: func(stateDir string) (csi.FSStats, error) {
			probedStateDir = stateDir
			return csi.FSStats{Path: stateDir, AvailableBytes: 10 * 1024 * 1024 * 1024}, nil
		},
		ProbeXFSPQuota: func(string) bool { return true },
	}

	report := RunWith(Options{StateDir: "/var/lib/compute/node", MinFreeDiskMB: 512}, p)
	if !report.OK {
		t.Fatalf("expected OK report, got failures: %+v", report.Failures())
	}
	if len(report.Failures()) != 0 {
		t.Fatalf("expected zero failures when all probes healthy, got: %+v", report.Failures())
	}
	if probedStateDir != "/var/lib/compute/node" {
		t.Fatalf("DiskStats called with %q, want /var/lib/compute/node", probedStateDir)
	}
}

func TestRunWithQEMUKVMFallbackAndQEMUImg(t *testing.T) {
	base := Probes{
		GOOS:     "linux",
		GOARCH:   "amd64",
		OpenKVM:  func() error { return nil },
		ReadFile: func(string) ([]byte, error) { return []byte("1\n"), nil },
		Stat: func(path string) (os.FileInfo, error) {
			if path == "/usr/libexec/qemu-kvm" {
				return nil, nil
			}
			return nil, os.ErrNotExist
		},
		LookPath: func(file string) (string, error) {
			if file == "qemu-img" {
				return "/usr/bin/qemu-img", nil
			}
			return "", errors.New("not found")
		},
		ExecOutput: func(string, ...string) ([]byte, error) { return nil, nil },
		DiskStats: func(stateDir string) (csi.FSStats, error) {
			return csi.FSStats{Path: stateDir, AvailableBytes: 10 * 1024 * 1024 * 1024}, nil
		},
		ProbeXFSPQuota: func(string) bool { return false },
	}

	report := RunWith(Options{StateDir: "/tmp/state", MinFreeDiskMB: 512}, base)
	find := func(r Report, name string) (Check, bool) {
		for _, c := range r.Checks {
			if c.Name == name {
				return c, true
			}
		}
		return Check{}, false
	}
	qc, ok := find(report, "qemu")
	if !ok || !qc.OK {
		t.Fatalf("expected qemu check OK via /usr/libexec/qemu-kvm, got %+v", qc)
	}

	// Missing qemu-img should fail qemu check with remediation.
	noImg := base
	noImg.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	reportNoImg := RunWith(Options{StateDir: "/tmp/state", MinFreeDiskMB: 512}, noImg)
	qc2, ok := find(reportNoImg, "qemu")
	if !ok || qc2.OK || qc2.Severity != Warning {
		t.Fatalf("expected qemu check Warning failure when qemu-img missing, got %+v", qc2)
	}
}

func TestRunWithNewCompletenessChecksFailWithRemediation(t *testing.T) {
	p := Probes{
		GOOS:     "linux",
		GOARCH:   "amd64",
		OpenKVM:  func() error { return errors.New("no device") },
		ReadFile: func(string) ([]byte, error) { return []byte("0\n"), nil },
		Stat:     func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		ExecOutput: func(string, ...string) ([]byte, error) {
			return nil, errors.New("unavailable")
		},
		DiskStats: func(stateDir string) (csi.FSStats, error) {
			return csi.FSStats{Path: stateDir, AvailableBytes: 1024 * 1024 * 1024}, nil
		},
		ProbeXFSPQuota: func(string) bool { return false },
	}

	report := RunWith(Options{StateDir: "/tmp/state", MinFreeDiskMB: 512}, p)
	wantChecks := map[string]string{
		"compute_agent": "compute-agent",
		"vm_images":     "compute cluster images",
		"vhost_vsock":   "vhost_vsock",
		"ip_forward":    "ip_forward",
	}
	byName := make(map[string]Check, len(report.Checks))
	for _, c := range report.Checks {
		byName[c.Name] = c
	}
	for name, remSubstr := range wantChecks {
		c, ok := byName[name]
		if !ok {
			t.Errorf("missing check %q", name)
			continue
		}
		if c.OK {
			t.Errorf("expected check %q to fail, got OK (%s)", name, c.Detail)
		}
		if c.Severity != Warning {
			t.Errorf("expected check %q severity=warning, got %s", name, c.Severity)
		}
		if c.Remediation == "" || !containsSubstr(c.Remediation, remSubstr) {
			t.Errorf("check %q remediation %q missing %q", name, c.Remediation, remSubstr)
		}
	}
}

func containsSubstr(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || (len(sub) > 0 && indexOf(s, sub) >= 0))
}

func indexOf(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestRunWithSurfacesLegacyIPTables(t *testing.T) {
	p := Probes{
		GOOS:    "linux",
		GOARCH:  "amd64",
		OpenKVM: func() error { return errors.New("no device") },
		ReadFile: func(string) ([]byte, error) {
			return nil, errors.New("missing")
		},
		LookPath: func(string) (string, error) {
			return "", errors.New("not found")
		},
		ExecOutput: func(name string, args ...string) ([]byte, error) {
			if name == "iptables" {
				return []byte("-A FORWARD -i mft3br0 -j COMPUTE_EGRESS\n"), nil
			}
			return nil, errors.New("unavailable")
		},
		DiskStats: func(stateDir string) (csi.FSStats, error) {
			return csi.FSStats{Path: stateDir, AvailableBytes: 1024 * 1024 * 1024}, nil
		},
		ProbeXFSPQuota: func(string) bool { return false },
	}

	report := RunWith(Options{StateDir: "/tmp/state", MinFreeDiskMB: 512}, p)
	var sawLegacy bool
	for _, c := range report.Checks {
		if c.Name == "legacy_iptables" {
			sawLegacy = true
			if c.OK {
				t.Fatalf("expected legacy_iptables failure when COMPUTE_EGRESS rule exists")
			}
		}
	}
	if !sawLegacy {
		t.Fatal("missing legacy_iptables check")
	}
}

func TestRunWithFirecrackerUsrLocalBinFallback(t *testing.T) {
	p := Probes{
		GOOS:     "linux",
		GOARCH:   "amd64",
		OpenKVM:  func() error { return nil },
		ReadFile: func(string) ([]byte, error) { return []byte("1\n"), nil },
		Stat: func(path string) (os.FileInfo, error) {
			if path == "/usr/local/bin/firecracker" {
				return nil, nil
			}
			return nil, os.ErrNotExist
		},
		LookPath: func(string) (string, error) {
			return "", errors.New("not in secure_path")
		},
		ExecOutput: func(string, ...string) ([]byte, error) { return nil, nil },
		DiskStats: func(stateDir string) (csi.FSStats, error) {
			return csi.FSStats{Path: stateDir, AvailableBytes: 10 * 1024 * 1024 * 1024}, nil
		},
		ProbeXFSPQuota: func(string) bool { return false },
	}

	report := RunWith(Options{StateDir: "/tmp/state", MinFreeDiskMB: 512}, p)
	for _, c := range report.Checks {
		if c.Name == "firecracker" {
			if !c.OK || c.Detail != "/usr/local/bin/firecracker" {
				t.Fatalf("expected firecracker check OK via /usr/local/bin/firecracker fallback, got %+v", c)
			}
			return
		}
	}
	t.Fatal("missing firecracker check in report")
}

func TestDoctorCriticalFailuresAndLegacyIPTablesCoverage(t *testing.T) {
	// Zero runtimes + low disk space must set Report.OK = false.
	p := Probes{
		GOOS:       "linux",
		GOARCH:     "amd64",
		OpenKVM:    func() error { return errors.New("no kvm") },
		ReadFile:   func(string) ([]byte, error) { return []byte("1\n"), nil },
		Stat:       func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		LookPath:   func(string) (string, error) { return "", errors.New("not found") },
		ExecOutput: func(string, ...string) ([]byte, error) { return []byte(""), nil },
		DiskStats: func(stateDir string) (csi.FSStats, error) {
			return csi.FSStats{Path: stateDir, AvailableBytes: 100 * 1024 * 1024}, nil
		},
		ProbeXFSPQuota: func(string) bool { return false },
	}
	rep := RunWith(Options{StateDir: "/tmp/state", MinFreeDiskMB: 512}, p)
	if rep.OK {
		t.Fatal("expected Report.OK == false when critical checks (runtimes, disk_space) fail")
	}

	// Empty `ip link show type wireguard` output must NOT report wireguard OK when /sys/module/wireguard is absent.
	for _, c := range rep.Checks {
		if c.Name == "wireguard" && c.OK {
			t.Fatalf("expected wireguard check to fail when module absent and ip link empty, got %+v", c)
		}
	}

	// Legacy iptables check detects OUTPUT (COMPUTE_ISO_OUT) and nat table rules,
	// and preserves findings even when ip6tables fails.
	pLegacy := p
	pLegacy.ExecOutput = func(name string, args ...string) ([]byte, error) {
		if name == "ip6tables" {
			return nil, errors.New("ip6tables unavailable")
		}
		if name == "iptables" && len(args) >= 3 && args[2] == "OUTPUT" {
			return []byte("-A OUTPUT -j COMPUTE_ISO_OUT\n"), nil
		}
		if name == "iptables" && len(args) >= 3 && args[1] == "-t" && args[2] == "nat" {
			return []byte("-N COMPUTE_NAT\n"), nil
		}
		return []byte(""), nil
	}
	repLegacy := RunWith(Options{StateDir: "/tmp/state", MinFreeDiskMB: 64}, pLegacy)
	for _, c := range repLegacy.Checks {
		if c.Name == "legacy_iptables" {
			if c.OK {
				t.Fatalf("expected legacy_iptables to detect OUTPUT/nat stale rules, got OK: %+v", c)
			}
			return
		}
	}
	t.Fatal("missing legacy_iptables check")
}
