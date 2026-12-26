package janitor

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/cni"
)

type fakeHostOps struct {
	mu           sync.Mutex
	ifaces       []string
	cgroups      []string
	sandboxDirs  []SandboxDir
	stagingFiles []StagingFile
	handles      map[string]HypervisorHandle
	alivePIDs    map[int]bool

	deletedIfaces      []string
	deletedCgroups     []string
	deletedSandboxDirs []string
	deletedFiles       []string
	killedPIDs         []int
}

func (f *fakeHostOps) ListInterfaces(_ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ifaces), nil
}

func (f *fakeHostOps) DeleteInterface(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedIfaces = append(f.deletedIfaces, name)
	return nil
}

func (f *fakeHostOps) ListCgroups(_ context.Context, _ string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cgroups), nil
}

func (f *fakeHostOps) RemoveCgroup(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedCgroups = append(f.deletedCgroups, path)
	return nil
}

func (f *fakeHostOps) ListSandboxDirs(_ context.Context, _ string) ([]SandboxDir, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sandboxDirs), nil
}

func (f *fakeHostOps) RemoveDir(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedSandboxDirs = append(f.deletedSandboxDirs, path)
	return nil
}

func (f *fakeHostOps) ListStagingFiles(_ context.Context, _ []string) ([]StagingFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.stagingFiles), nil
}

func (f *fakeHostOps) RemoveFile(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedFiles = append(f.deletedFiles, path)
	return nil
}

func (f *fakeHostOps) ReadHandle(_ context.Context, handlePath string) (HypervisorHandle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handles[handlePath], nil
}

func (f *fakeHostOps) IsProcessAlive(pid int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.alivePIDs[pid]
}

func (f *fakeHostOps) KillProcess(pid int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killedPIDs = append(f.killedPIDs, pid)
	delete(f.alivePIDs, pid)
	return nil
}

func TestHostJanitorSweep(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	sandboxesDir := "/var/lib/compute/sandboxes"
	cgroupSlice := "/sys/fs/cgroup/compute.slice"
	stagingDir := "/var/lib/compute/staging"

	ops := &fakeHostOps{
		ifaces: []string{
			// Protected / unrelated host interfaces — MUST NEVER BE TOUCHED
			"lo",
			"eth0",
			"ens3",
			"docker0",
			"br-9f8e7d6c",
			"tailscale0",
			"wg-compute",
			// Active Compute interfaces — MUST BE PRESERVED
			"cmptap-sbx-active",
			"cmpveth-sbx-active",
			"cmpbr-100",
			// Orphaned Compute interfaces — MUST BE DELETED
			"cmptap-sbx-orphan",
			"cmpveth-sbx-orphan",
			"cmpbr-999",
		},
		cgroups: []string{
			filepath.Join(cgroupSlice, "sandbox-sbx-active.scope"),
			filepath.Join(cgroupSlice, "sandbox-sbx-orphan.scope"),
			filepath.Join(cgroupSlice, "unrelated.service"),
		},
		sandboxDirs: []SandboxDir{
			{ID: "sbx-active", Path: filepath.Join(sandboxesDir, "sbx-active"), ModTime: now.Add(-1 * time.Hour)},
			{ID: "sbx-orphan", Path: filepath.Join(sandboxesDir, "sbx-orphan"), ModTime: now.Add(-10 * time.Minute)},
			{ID: "sbx-fresh-orphan", Path: filepath.Join(sandboxesDir, "sbx-fresh-orphan"), ModTime: now.Add(-1 * time.Minute)},
		},
		handles: map[string]HypervisorHandle{
			filepath.Join(sandboxesDir, "sbx-active", "handle.json"): {SandboxID: "sbx-active", PID: 1111},
			filepath.Join(sandboxesDir, "sbx-orphan", "handle.json"): {SandboxID: "sbx-orphan", PID: 2222},
		},
		alivePIDs: map[int]bool{
			1111: true,
			2222: true,
		},
		stagingFiles: []StagingFile{
			{Path: filepath.Join(stagingDir, "old.migrating"), Name: "old.migrating", ModTime: now.Add(-15 * time.Minute)},
			{Path: filepath.Join(stagingDir, "old.tmp"), Name: "old.tmp", ModTime: now.Add(-15 * time.Minute)},
			{Path: filepath.Join(stagingDir, "recent.migrating"), Name: "recent.migrating", ModTime: now.Add(-30 * time.Second)},
			{Path: filepath.Join(stagingDir, "mig-active.migrating"), Name: "mig-active.migrating", ModTime: now.Add(-30 * time.Minute)},
			{Path: filepath.Join(stagingDir, "keep.ext4"), Name: "keep.ext4", ModTime: now.Add(-30 * time.Minute)},
		},
	}

	j := NewHostJanitor(Config{
		SandboxesDir:   sandboxesDir,
		CgroupSliceDir: cgroupSlice,
		StagingDirs:    []string{stagingDir},
		GracePeriod:    5 * time.Minute,
		Now:            func() time.Time { return now },
		Ops:            ops,
	})

	active := ActiveSet{
		SandboxIDs:   map[string]struct{}{"sbx-active": {}},
		NetworkVNIs:  map[string]struct{}{"100": {}},
		MigrationIDs: map[string]struct{}{"mig-active": {}},
	}

	report := j.Sweep(context.Background(), active)
	if len(report.Errors) != 0 {
		t.Fatalf("unexpected sweep errors: %v", report.Errors)
	}

	wantIfaces := []string{"cmptap-sbx-orphan", "cmpveth-sbx-orphan", "cmpbr-999"}
	if !slices.Equal(report.DeletedInterfaces, wantIfaces) {
		t.Fatalf("DeletedInterfaces = %v, want %v", report.DeletedInterfaces, wantIfaces)
	}

	wantCgroups := []string{filepath.Join(cgroupSlice, "sandbox-sbx-orphan.scope")}
	if !slices.Equal(report.DeletedCgroups, wantCgroups) {
		t.Fatalf("DeletedCgroups = %v, want %v", report.DeletedCgroups, wantCgroups)
	}

	wantPIDs := []int{2222}
	if !slices.Equal(report.KilledPIDs, wantPIDs) {
		t.Fatalf("KilledPIDs = %v, want %v", report.KilledPIDs, wantPIDs)
	}

	wantDirs := []string{filepath.Join(sandboxesDir, "sbx-orphan")}
	if !slices.Equal(report.DeletedSandboxDirs, wantDirs) {
		t.Fatalf("DeletedSandboxDirs = %v, want %v", report.DeletedSandboxDirs, wantDirs)
	}

	wantStaging := []string{
		filepath.Join(stagingDir, "old.migrating"),
		filepath.Join(stagingDir, "old.tmp"),
	}
	if !slices.Equal(report.DeletedStaging, wantStaging) {
		t.Fatalf("DeletedStaging = %v, want %v", report.DeletedStaging, wantStaging)
	}
}

func TestHostJanitorRunCancelsCleanly(t *testing.T) {
	ops := &fakeHostOps{
		ifaces: []string{"cmptap-stale", "docker0", "tailscale0", "eth0"},
	}

	var calls int
	var mu sync.Mutex
	j := NewHostJanitor(Config{
		Ops: ops,
		ActiveProvider: func(_ context.Context) (ActiveSet, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return ActiveSet{}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	err := j.Run(ctx, 15*time.Millisecond)
	if err != context.DeadlineExceeded {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if calls == 0 {
		t.Fatalf("expected at least one periodic sweep call")
	}
}

func TestHostJanitorPreservesHashedCNIInterfaces(t *testing.T) {
	activeID := "sbx_01MASGBJ5TAE7MW3JR7SM7XPNW"
	orphanID := "sbx_01MASGBJ6XEV4NGKPA4B7NH1XV"

	activeTAP := cni.TAPName(activeID)
	activeVeth := cni.VethName(activeID)
	orphanTAP := cni.TAPName(orphanID)
	orphanVeth := cni.VethName(orphanID)

	ops := &fakeHostOps{
		ifaces: []string{
			"lo",
			"wg-compute",
			"cmpbr-100",
			activeTAP,
			activeVeth,
			orphanTAP,
			orphanVeth,
		},
	}

	j := NewHostJanitor(Config{Ops: ops})
	report := j.Sweep(context.Background(), ActiveSet{
		SandboxIDs:  map[string]struct{}{activeID: {}},
		NetworkVNIs: map[string]struct{}{"100": {}},
	})
	if len(report.Errors) != 0 {
		t.Fatalf("unexpected sweep errors: %v", report.Errors)
	}
	wantDeleted := []string{orphanTAP, orphanVeth}
	if !slices.Equal(report.DeletedInterfaces, wantDeleted) {
		t.Fatalf("DeletedInterfaces = %v, want %v (active interfaces %q/%q must be preserved)",
			report.DeletedInterfaces, wantDeleted, activeTAP, activeVeth)
	}
}
