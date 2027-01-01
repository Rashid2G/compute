package janitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/cni"
)

const (
	// DefaultCgroupSliceDir is the systemd/cgroup v2 slice containing sandbox scopes.
	DefaultCgroupSliceDir = "/sys/fs/cgroup/compute.slice"
	// DefaultGracePeriod is the minimum age before stale staging files or sandbox dirs are removed.
	DefaultGracePeriod = 5 * time.Minute
)

// managedInterfacePrefixes enumerates the ONLY network interface prefixes HostJanitor may delete.
var managedInterfacePrefixes = []string{
	"cmptap-",
	"cmpveth-",
	"cmpbr-",
}

// protectedInterfacePrefixes are explicitly never touched (defense in depth).
var protectedInterfacePrefixes = []string{
	"docker",
	"br-",
	"tailscale",
	"eth",
	"ens",
	"enp",
	"wg-compute",
	"lo",
}

// ActiveSet describes the resources currently owned by the nodeagent.
// HostJanitor strictly preserves anything present in ActiveSet.
type ActiveSet struct {
	SandboxIDs   map[string]struct{}
	NetworkVNIs  map[string]struct{}
	MigrationIDs map[string]struct{}
}

// HasSandbox reports whether sandboxID is active.
func (a ActiveSet) HasSandbox(sandboxID string) bool {
	if len(a.SandboxIDs) == 0 {
		return false
	}
	_, ok := a.SandboxIDs[sandboxID]
	return ok
}

// HasSandboxInterface reports whether a Compute-managed sandbox interface
// (cmptap-* or cmpveth-*) belongs to an active sandbox. It matches both the
// deterministic hashed interface names produced by internal/cni (TAPName /
// VethName) and the direct-suffix form (cmptap-<sandboxID> / cmpveth-<sandboxID>).
func (a ActiveSet) HasSandboxInterface(ifName string) bool {
	if len(a.SandboxIDs) == 0 {
		return false
	}
	switch {
	case strings.HasPrefix(ifName, cni.TAPPrefix):
		suffix := strings.TrimPrefix(ifName, cni.TAPPrefix)
		if suffix == "" {
			return false
		}
		if a.HasSandbox(suffix) {
			return true
		}
		for sbxID := range a.SandboxIDs {
			if cni.TAPName(sbxID) == ifName {
				return true
			}
		}
	case strings.HasPrefix(ifName, cni.VethPrefix):
		suffix := strings.TrimPrefix(ifName, cni.VethPrefix)
		if suffix == "" {
			return false
		}
		if a.HasSandbox(suffix) {
			return true
		}
		for sbxID := range a.SandboxIDs {
			if cni.VethName(sbxID) == ifName {
				return true
			}
		}
	}
	return false
}

// HasVNI reports whether vni is active.
func (a ActiveSet) HasVNI(vni string) bool {
	if len(a.NetworkVNIs) == 0 {
		return false
	}
	_, ok := a.NetworkVNIs[vni]
	return ok
}

// HasMigration reports whether migrationID is active.
func (a ActiveSet) HasMigration(migrationID string) bool {
	if len(a.MigrationIDs) == 0 {
		return false
	}
	_, ok := a.MigrationIDs[migrationID]
	return ok
}

// SandboxDir describes a sandbox directory on disk.
type SandboxDir struct {
	ID      string
	Path    string
	ModTime time.Time
}

// StagingFile describes a stale staging file (*.migrating or *.tmp).
type StagingFile struct {
	Path    string
	Name    string
	ModTime time.Time
}

// HypervisorHandle represents the node-local handle.json written for a running hypervisor.
type HypervisorHandle struct {
	SandboxID string `json:"sandbox_id"`
	PID       int    `json:"pid"`
}

// HostOps abstracts host inspection and cleanup so HostJanitor is 100% unit-testable
// while running safely on real Linux hosts via DefaultHostOps().
type HostOps interface {
	ListInterfaces(ctx context.Context) ([]string, error)
	DeleteInterface(ctx context.Context, name string) error
	ListCgroups(ctx context.Context, sliceDir string) ([]string, error)
	RemoveCgroup(ctx context.Context, path string) error
	ListSandboxDirs(ctx context.Context, sandboxesDir string) ([]SandboxDir, error)
	RemoveDir(ctx context.Context, path string) error
	ListStagingFiles(ctx context.Context, dirs []string) ([]StagingFile, error)
	RemoveFile(ctx context.Context, path string) error
	ReadHandle(ctx context.Context, handlePath string) (HypervisorHandle, error)
	IsProcessAlive(pid int) bool
	KillProcess(pid int) error
}

// ActiveProvider supplies the current ActiveSet for periodic sweeps.
type ActiveProvider func(ctx context.Context) (ActiveSet, error)

// Config configures a HostJanitor.
type Config struct {
	SandboxesDir   string
	CgroupSliceDir string
	StagingDirs    []string
	GracePeriod    time.Duration
	Logger         *slog.Logger
	Now            func() time.Time
	Ops            HostOps
	ActiveProvider ActiveProvider
}

// SweepReport summarizes the actions taken during a single HostJanitor sweep.
type SweepReport struct {
	StartedAt          time.Time `json:"started_at"`
	CompletedAt        time.Time `json:"completed_at"`
	DeletedInterfaces  []string  `json:"deleted_interfaces,omitempty"`
	DeletedCgroups     []string  `json:"deleted_cgroups,omitempty"`
	DeletedSandboxDirs []string  `json:"deleted_sandbox_dirs,omitempty"`
	DeletedStaging     []string  `json:"deleted_staging,omitempty"`
	KilledPIDs         []int     `json:"killed_pids,omitempty"`
	Errors             []string  `json:"errors,omitempty"`
}

// HostJanitor deterministically prunes orphaned Compute host artifacts without
// touching active sandboxes or unrelated host networking (Docker, Tailscale, etc.).
type HostJanitor struct {
	cfg Config
}

// NewHostJanitor creates a HostJanitor with sensible defaults.
func NewHostJanitor(cfg Config) *HostJanitor {
	if cfg.CgroupSliceDir == "" {
		cfg.CgroupSliceDir = DefaultCgroupSliceDir
	}
	if cfg.GracePeriod <= 0 {
		cfg.GracePeriod = DefaultGracePeriod
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Ops == nil {
		cfg.Ops = DefaultHostOps()
	}
	return &HostJanitor{cfg: cfg}
}

// Run executes periodic sweeps every interval until ctx is canceled.
func (j *HostJanitor) Run(ctx context.Context, interval time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		return errors.New("janitor: sweep interval must be > 0")
	}
	if j.cfg.ActiveProvider == nil {
		return errors.New("janitor: ActiveProvider is required for Run")
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			active, err := j.cfg.ActiveProvider(ctx)
			if err != nil {
				j.cfg.Logger.Warn("janitor failed to fetch active set", "error", err)
				continue
			}
			_ = j.Sweep(ctx, active)
		}
	}
}

// SandboxProcessKiller is an optional HostOps extension that verifies process ownership
// against sandboxID before killing a PID to protect against PID reuse.
type SandboxProcessKiller interface {
	KillSandboxProcess(pid int, sandboxID string) error
}

// Sweep executes a single deterministic garbage-collection pass using active.
func (j *HostJanitor) Sweep(ctx context.Context, active ActiveSet) SweepReport {
	if ctx == nil {
		ctx = context.Background()
	}
	report := SweepReport{StartedAt: j.cfg.Now().UTC()}
	now := report.StartedAt

	// Sweep sandboxes first so orphaned hypervisor PIDs are reaped BEFORE
	// attempting to remove cgroup directories (which fails with EBUSY while live),
	// and collect freshly-created sandbox dirs within GracePeriod so their
	// interfaces/cgroups are not prematurely deleted during startup races.
	graceProtected := j.sweepSandboxes(ctx, active, now, &report)
	effectiveActive := active
	if len(graceProtected) > 0 {
		merged := make(map[string]struct{}, len(active.SandboxIDs)+len(graceProtected))
		for id := range active.SandboxIDs {
			merged[id] = struct{}{}
		}
		for id := range graceProtected {
			merged[id] = struct{}{}
		}
		effectiveActive.SandboxIDs = merged
	}

	j.sweepInterfaces(ctx, effectiveActive, &report)
	j.sweepCgroups(ctx, effectiveActive, &report)
	j.sweepStaging(ctx, effectiveActive, now, &report)

	report.CompletedAt = j.cfg.Now().UTC()
	j.cfg.Logger.Info("host janitor sweep complete",
		"deleted_interfaces", len(report.DeletedInterfaces),
		"deleted_cgroups", len(report.DeletedCgroups),
		"deleted_sandbox_dirs", len(report.DeletedSandboxDirs),
		"deleted_staging", len(report.DeletedStaging),
		"killed_pids", len(report.KilledPIDs),
		"errors", len(report.Errors),
		"duration_ms", report.CompletedAt.Sub(report.StartedAt).Milliseconds(),
	)
	return report
}

func (j *HostJanitor) sweepInterfaces(ctx context.Context, active ActiveSet, report *SweepReport) {
	ifaces, err := j.cfg.Ops.ListInterfaces(ctx)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("list interfaces: %v", err))
		return
	}

	for _, name := range ifaces {
		if ctx.Err() != nil {
			return
		}
		if !isOrphanManagedInterface(name, active) {
			continue
		}
		if err := j.cfg.Ops.DeleteInterface(ctx, name); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("delete interface %s: %v", name, err))
			continue
		}
		report.DeletedInterfaces = append(report.DeletedInterfaces, name)
	}
}

// isProtectedInterface returns true for host interfaces that must NEVER be touched.
func isProtectedInterface(name string) bool {
	if name == "lo" {
		return true
	}
	for _, prefix := range protectedInterfacePrefixes {
		if prefix == "lo" {
			continue
		}
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// isOrphanManagedInterface returns true ONLY for Compute-managed interfaces
// (cmptap-*, cmpveth-*, cmpbr-*) that are not referenced by active.
func isOrphanManagedInterface(name string, active ActiveSet) bool {
	if isProtectedInterface(name) {
		return false
	}
	switch {
	case strings.HasPrefix(name, "cmptap-"):
		id := strings.TrimPrefix(name, "cmptap-")
		return id != "" && !active.HasSandboxInterface(name)
	case strings.HasPrefix(name, "cmpveth-"):
		id := strings.TrimPrefix(name, "cmpveth-")
		return id != "" && !active.HasSandboxInterface(name)
	case strings.HasPrefix(name, "cmpbr-"):
		vni := strings.TrimPrefix(name, "cmpbr-")
		return vni != "" && !active.HasVNI(vni)
	default:
		return false
	}
}

func (j *HostJanitor) sweepCgroups(ctx context.Context, active ActiveSet, report *SweepReport) {
	cgroups, err := j.cfg.Ops.ListCgroups(ctx, j.cfg.CgroupSliceDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			report.Errors = append(report.Errors, fmt.Sprintf("list cgroups: %v", err))
		}
		return
	}

	for _, cgPath := range cgroups {
		if ctx.Err() != nil {
			return
		}
		base := filepath.Base(cgPath)
		if !strings.HasPrefix(base, "sandbox-") || !strings.HasSuffix(base, ".scope") {
			continue
		}
		sandboxID := strings.TrimSuffix(strings.TrimPrefix(base, "sandbox-"), ".scope")
		if sandboxID == "" || active.HasSandbox(sandboxID) {
			continue
		}
		if err := j.cfg.Ops.RemoveCgroup(ctx, cgPath); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("remove cgroup %s: %v", cgPath, err))
			continue
		}
		report.DeletedCgroups = append(report.DeletedCgroups, cgPath)
	}
}

func (j *HostJanitor) sweepSandboxes(ctx context.Context, active ActiveSet, now time.Time, report *SweepReport) map[string]struct{} {
	if j.cfg.SandboxesDir == "" {
		return nil
	}
	dirs, err := j.cfg.Ops.ListSandboxDirs(ctx, j.cfg.SandboxesDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			report.Errors = append(report.Errors, fmt.Sprintf("list sandbox dirs: %v", err))
		}
		return nil
	}

	var graceProtected map[string]struct{}
	for _, sd := range dirs {
		if ctx.Err() != nil {
			return graceProtected
		}
		if sd.ID == "" || active.HasSandbox(sd.ID) {
			continue
		}

		// Enforce GracePeriod BEFORE killing any process or removing directories so
		// freshly-starting sandboxes not yet reflected in ActiveSet are never killed.
		if now.Sub(sd.ModTime) < j.cfg.GracePeriod {
			if graceProtected == nil {
				graceProtected = make(map[string]struct{})
			}
			graceProtected[sd.ID] = struct{}{}
			continue
		}

		// Reap any orphaned hypervisor PID recorded in handle.json.
		handlePath := filepath.Join(sd.Path, "handle.json")
		if handle, err := j.cfg.Ops.ReadHandle(ctx, handlePath); err == nil {
			if handle.PID > 1 && (handle.SandboxID == "" || handle.SandboxID == sd.ID) {
				if j.cfg.Ops.IsProcessAlive(handle.PID) {
					var killErr error
					if verifier, ok := j.cfg.Ops.(SandboxProcessKiller); ok {
						killErr = verifier.KillSandboxProcess(handle.PID, sd.ID)
					} else {
						killErr = j.cfg.Ops.KillProcess(handle.PID)
					}
					if killErr != nil {
						report.Errors = append(report.Errors, fmt.Sprintf("kill orphan pid %d (%s): %v", handle.PID, sd.ID, killErr))
					} else {
						report.KilledPIDs = append(report.KilledPIDs, handle.PID)
					}
				}
			}
		}

		if err := j.cfg.Ops.RemoveDir(ctx, sd.Path); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("remove sandbox dir %s: %v", sd.Path, err))
			continue
		}
		report.DeletedSandboxDirs = append(report.DeletedSandboxDirs, sd.Path)
	}
	return graceProtected
}

func (j *HostJanitor) sweepStaging(ctx context.Context, active ActiveSet, now time.Time, report *SweepReport) {
	dirs := make([]string, 0, len(j.cfg.StagingDirs)+1)
	seen := make(map[string]struct{})
	addDir := func(d string) {
		if d == "" {
			return
		}
		clean := filepath.Clean(d)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		dirs = append(dirs, clean)
	}
	for _, d := range j.cfg.StagingDirs {
		addDir(d)
	}
	addDir(j.cfg.SandboxesDir)
	if len(dirs) == 0 {
		return
	}

	files, err := j.cfg.Ops.ListStagingFiles(ctx, dirs)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			report.Errors = append(report.Errors, fmt.Sprintf("list staging files: %v", err))
		}
		return
	}

	for _, f := range files {
		if ctx.Err() != nil {
			return
		}
		if !isStagingFilename(f.Name) {
			continue
		}
		if isActiveMigrationFile(f.Name, active) {
			continue
		}
		if now.Sub(f.ModTime) < j.cfg.GracePeriod {
			continue
		}
		if err := j.cfg.Ops.RemoveFile(ctx, f.Path); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("remove staging file %s: %v", f.Path, err))
			continue
		}
		report.DeletedStaging = append(report.DeletedStaging, f.Path)
	}
}

func isStagingFilename(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".migrating") || strings.HasSuffix(lower, ".tmp")
}

func isActiveMigrationFile(name string, active ActiveSet) bool {
	for migID := range active.MigrationIDs {
		if migID != "" && strings.Contains(name, migID) {
			return true
		}
	}
	for sbxID := range active.SandboxIDs {
		if sbxID != "" && strings.Contains(name, sbxID) {
			return true
		}
	}
	return false
}

// localFSOps implements the filesystem portions of HostOps shared across platforms.
type localFSOps struct{}

func (localFSOps) ListCgroups(_ context.Context, sliceDir string) ([]string, error) {
	entries, err := os.ReadDir(sliceDir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, filepath.Join(sliceDir, e.Name()))
		}
	}
	return out, nil
}

func (localFSOps) RemoveCgroup(_ context.Context, path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (localFSOps) ListSandboxDirs(_ context.Context, sandboxesDir string) ([]SandboxDir, error) {
	entries, err := os.ReadDir(sandboxesDir)
	if err != nil {
		return nil, err
	}
	var out []SandboxDir
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, SandboxDir{
			ID:      e.Name(),
			Path:    filepath.Join(sandboxesDir, e.Name()),
			ModTime: info.ModTime(),
		})
	}
	return out, nil
}

func (localFSOps) RemoveDir(_ context.Context, path string) error {
	return os.RemoveAll(path)
}

func (localFSOps) ListStagingFiles(_ context.Context, dirs []string) ([]StagingFile, error) {
	var out []StagingFile
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !isStagingFilename(d.Name()) {
				return nil
			}
			info, infoErr := d.Info()
			if infoErr != nil {
				return nil
			}
			out = append(out, StagingFile{
				Path:    path,
				Name:    d.Name(),
				ModTime: info.ModTime(),
			})
			return nil
		})
	}
	return out, nil
}

func (localFSOps) RemoveFile(_ context.Context, path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (localFSOps) ReadHandle(_ context.Context, handlePath string) (HypervisorHandle, error) {
	raw, err := os.ReadFile(handlePath)
	if err != nil {
		return HypervisorHandle{}, err
	}
	var h HypervisorHandle
	if err := json.Unmarshal(raw, &h); err != nil {
		return HypervisorHandle{}, err
	}
	return h, nil
}
