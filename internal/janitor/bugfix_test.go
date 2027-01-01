//go:build linux

package janitor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLinuxHostOpsRemoveDirAbortsWhenUmountFails(t *testing.T) {
	dir := t.TempDir()
	sbxDir := filepath.Join(dir, "sbx-1")
	mntDir := filepath.Join(sbxDir, "mounts", "vol-1")
	if err := os.MkdirAll(mntDir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sentinel := filepath.Join(mntDir, "user-data.txt")
	if err := os.WriteFile(sentinel, []byte("precious-volume-data"), 0o640); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	// Fake mountinfo reporting mntDir as actively mounted.
	mountinfoFile := filepath.Join(dir, "mountinfo")
	line := fmt.Sprintf("100 50 7:0 / %s rw,relatime - ext4 /dev/loop0 rw\n", mntDir)
	if err := os.WriteFile(mountinfoFile, []byte(line), 0o600); err != nil {
		t.Fatalf("write mountinfo: %v", err)
	}

	ops := LinuxHostOps{
		mountinfoPath: mountinfoFile,
		umountFn: func(_ context.Context, target string) error {
			return errors.New("device or resource busy")
		},
	}

	err := ops.RemoveDir(context.Background(), sbxDir)
	if err == nil {
		t.Fatal("expected RemoveDir to fail when umount fails")
	}

	// Verify user data inside the mounted volume was NOT wiped.
	got, rErr := os.ReadFile(sentinel)
	if rErr != nil {
		t.Fatalf("sentinel file was deleted despite umount failure: %v", rErr)
	}
	if string(got) != "precious-volume-data" {
		t.Fatalf("unexpected sentinel content: %q", string(got))
	}
}

func TestHostJanitorGracePeriodProtectsFreshSandboxPIDAndInterface(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	sandboxesDir := "/var/lib/compute/sandboxes"
	cgroupSlice := "/sys/fs/cgroup/compute.slice"

	ops := &fakeHostOps{
		ifaces: []string{"cmptap-sbx-fresh"},
		cgroups: []string{
			filepath.Join(cgroupSlice, "sandbox-sbx-fresh.scope"),
		},
		sandboxDirs: []SandboxDir{
			{ID: "sbx-fresh", Path: filepath.Join(sandboxesDir, "sbx-fresh"), ModTime: now.Add(-30 * time.Second)},
		},
		handles: map[string]HypervisorHandle{
			filepath.Join(sandboxesDir, "sbx-fresh", "handle.json"): {SandboxID: "sbx-fresh", PID: 4444},
		},
		alivePIDs: map[int]bool{4444: true},
	}

	j := NewHostJanitor(Config{
		SandboxesDir:   sandboxesDir,
		CgroupSliceDir: cgroupSlice,
		GracePeriod:    5 * time.Minute,
		Now:            func() time.Time { return now },
		Ops:            ops,
	})

	report := j.Sweep(context.Background(), ActiveSet{})
	if len(report.KilledPIDs) != 0 {
		t.Fatalf("fresh sandbox PID must not be killed within grace period, got %v", report.KilledPIDs)
	}
	if len(report.DeletedInterfaces) != 0 {
		t.Fatalf("fresh sandbox interface must not be deleted within grace period, got %v", report.DeletedInterfaces)
	}
	if len(report.DeletedCgroups) != 0 {
		t.Fatalf("fresh sandbox cgroup must not be deleted within grace period, got %v", report.DeletedCgroups)
	}
}
