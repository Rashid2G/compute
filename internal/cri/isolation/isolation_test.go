package isolation_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Rashid2G/compute/internal/cri/isolation"
)

func TestCgroupV2SetupAssignAndTeardown(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cgroup v2 filesystem tests run on Linux")
	}

	root := filepath.Join(t.TempDir(), "compute.slice")
	mgr := isolation.NewCgroupManager(root)

	scopePath, err := mgr.Setup("sb-test-1", isolation.CgroupLimits{
		MilliVCPU:            1500,
		CPUWeight:            250,
		MemoryMB:             512,
		MemorySafetyBufferMB: 64,
		PidsMax:              256,
		IOMax:                "8:0 rbps=10485760 wbps=10485760",
	})
	if err != nil {
		t.Fatalf("Setup failed: %v", err)
	}

	expectedScope := filepath.Join(root, "sandbox-sb-test-1.scope")
	if scopePath != expectedScope {
		t.Fatalf("scopePath = %q, want %q", scopePath, expectedScope)
	}

	checks := map[string]string{
		"cpu.max":    "150000 100000",
		"cpu.weight": "250",
		"memory.max": "603979776", // (512 + 64) * 1024 * 1024
		"pids.max":   "256",
		"io.max":     "8:0 rbps=10485760 wbps=10485760",
	}
	for file, want := range checks {
		gotBytes, err := os.ReadFile(filepath.Join(scopePath, file))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		got := strings.TrimSpace(string(gotBytes))
		if got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}

	if err := mgr.Assign("sb-test-1", 4242); err != nil {
		t.Fatalf("Assign failed: %v", err)
	}
	procsBytes, err := os.ReadFile(filepath.Join(scopePath, "cgroup.procs"))
	if err != nil {
		t.Fatalf("read cgroup.procs: %v", err)
	}
	if strings.TrimSpace(string(procsBytes)) != "4242" {
		t.Errorf("cgroup.procs = %q, want %q", strings.TrimSpace(string(procsBytes)), "4242")
	}

	if err := mgr.Teardown("sb-test-1"); err != nil {
		t.Fatalf("Teardown failed: %v", err)
	}
	if _, err := os.Stat(scopePath); !os.IsNotExist(err) {
		t.Fatalf("expected scope dir %s to be removed, stat err = %v", scopePath, err)
	}
}

func TestCgroupScopePathRejectsTraversal(t *testing.T) {
	mgr := isolation.NewCgroupManager(t.TempDir())
	for _, bad := range []string{"", "../escape", "a/b", "a\\b", ".."} {
		if _, err := mgr.ScopePath(bad); err == nil {
			t.Errorf("expected error for invalid sandboxID %q, got nil", bad)
		}
	}
}

func TestRateLimitersAndCPUTemplate(t *testing.T) {
	if got := isolation.DriveRateLimiter(0, 0); got != nil {
		t.Fatalf("expected nil drive rate limiter for 0/0, got %+v", got)
	}

	dl := isolation.DriveRateLimiter(1500, 100)
	if dl == nil || dl.Ops == nil || dl.Bandwidth == nil {
		t.Fatalf("expected both Ops and Bandwidth buckets, got %+v", dl)
	}
	if dl.Ops.Size != 1500 || dl.Ops.RefillTime != 1000 {
		t.Errorf("unexpected Ops bucket: %+v", dl.Ops)
	}
	wantBW := int64(100) * 1024 * 1024
	if dl.Bandwidth.Size != wantBW || dl.Bandwidth.RefillTime != 1000 {
		t.Errorf("unexpected Bandwidth bucket: %+v, want size %d", dl.Bandwidth, wantBW)
	}

	if got := isolation.NICRateLimiter(0); got != nil {
		t.Fatalf("expected nil NIC rate limiter for 0 Mbps, got %+v", got)
	}
	nl := isolation.NICRateLimiter(200) // 200 Mbps = 25,000,000 bytes/sec
	if nl == nil || nl.Bandwidth == nil {
		t.Fatalf("expected NIC bandwidth bucket, got %+v", nl)
	}
	if nl.Bandwidth.Size != 25_000_000 {
		t.Errorf("NIC bandwidth size = %d, want 25000000", nl.Bandwidth.Size)
	}

	if tpl := isolation.SelectCPUTemplate("arm64", "ARM", "T2"); tpl != isolation.CPUTemplateNone {
		t.Errorf("arm64 template = %q, want %q", tpl, isolation.CPUTemplateNone)
	}
	if tpl := isolation.SelectCPUTemplate("amd64", "GenuineIntel", "C3"); tpl != isolation.CPUTemplateC3 {
		t.Errorf("amd64 Intel C3 template = %q, want %q", tpl, isolation.CPUTemplateC3)
	}
	if tpl := isolation.SelectCPUTemplate("amd64", "AuthenticAMD", "C3"); tpl != isolation.CPUTemplateT2 {
		t.Errorf("amd64 AMD C3 fallback = %q, want %q", tpl, isolation.CPUTemplateT2)
	}
	if tpl := isolation.SelectCPUTemplate("amd64", "GenuineIntel", ""); tpl != isolation.CPUTemplateT2 {
		t.Errorf("amd64 default template = %q, want %q", tpl, isolation.CPUTemplateT2)
	}
}

func TestParseXFSPQuotaFromMounts(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("pquota mount parsing runs on Linux")
	}

	mounts := strings.Join([]string{
		"/dev/sda1 / ext4 rw,relatime 0 0",
		"/dev/sdb1 /var/lib/containers xfs rw,relatime,attr2,inode64,pquota 0 0",
		"/dev/sdc1 /var/lib/noquota xfs rw,noquota 0 0",
	}, "\n")

	if !isolation.ParseXFSPQuotaFromMounts(mounts, "/var/lib/containers/storage") {
		t.Errorf("expected pquota=true for /var/lib/containers/storage")
	}
	if isolation.ParseXFSPQuotaFromMounts(mounts, "/var/lib/noquota/storage") {
		t.Errorf("expected pquota=false for noquota mount")
	}
	if isolation.ParseXFSPQuotaFromMounts(mounts, "/tmp/other") {
		t.Errorf("expected pquota=false for ext4 root mount")
	}

	// Over-mounted root: rootfs / followed by real XFS pquota / must select the later mount.
	overMount := strings.Join([]string{
		"rootfs / rootfs rw 0 0",
		"/dev/nvme0n1p1 / xfs rw,relatime,attr2,inode64,pquota 0 0",
	}, "\n")
	if !isolation.ParseXFSPQuotaFromMounts(overMount, "/var/lib/containers/storage") {
		t.Errorf("expected pquota=true when XFS pquota over-mounts rootfs /")
	}
}

func TestCgroupStatsMissingScopeReturnsError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	mgr := isolation.NewCgroupManager(filepath.Join(t.TempDir(), "compute.slice"))
	if _, err := mgr.Stats("sb-nonexistent"); err == nil {
		t.Fatalf("expected error for Stats on nonexistent scope, got nil")
	}
}

func TestCgroupTeardownProcsFallback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	root := filepath.Join(t.TempDir(), "compute.slice")
	mgr := isolation.NewCgroupManager(root)
	scopePath, err := mgr.Setup("sb-procs-fb", isolation.CgroupLimits{MilliVCPU: 1000, MemoryMB: 256})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	// Write self PID and PID 1 to cgroup.procs (must be skipped safely) with no cgroup.kill file.
	if err := os.WriteFile(filepath.Join(scopePath, "cgroup.procs"), []byte("1\n"), 0o644); err != nil {
		t.Fatalf("write cgroup.procs: %v", err)
	}
	if err := mgr.Teardown("sb-procs-fb"); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if _, err := os.Stat(scopePath); !os.IsNotExist(err) {
		t.Fatalf("expected scope dir removed, stat err=%v", err)
	}
}
