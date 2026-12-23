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
	if probedStateDir != "/var/lib/compute/node" {
		t.Fatalf("DiskStats called with %q, want /var/lib/compute/node", probedStateDir)
	}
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
