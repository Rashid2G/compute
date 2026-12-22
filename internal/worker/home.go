package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// DefaultWorkerHome is the unified self-contained installation root where the
// worker binary, config, credentials, SQLite state, VMs, and base images live.
// Keeping everything under one directory makes inspection, upgrades, and
// rollback clean and predictable.
const DefaultWorkerHome = "/opt/compute-worker"

const (
	DefaultSystemdUnitPath = "/etc/systemd/system/compute-worker.service"
	DefaultBinSymlinkPath  = "/usr/local/bin/compute-worker"
)

// HomeLayout describes all standard paths inside a unified worker home.
type HomeLayout struct {
	HomeDir         string `json:"home_dir"`
	BinDir          string `json:"bin_dir"`
	BinaryPath      string `json:"binary_path"`
	PrevBinaryPath  string `json:"prev_binary_path"`
	FirecrackerBin  string `json:"firecracker_bin"`
	JailerBin       string `json:"jailer_bin"`
	ConfigDir       string `json:"config_dir"`
	CredentialsFile string `json:"credentials_file"`
	EnvFile         string `json:"env_file"`
	DataDir         string `json:"data_dir"`
	VMsDir          string `json:"vms_dir"`
	ImagesDir       string `json:"images_dir"`
	SSHKeyPath      string `json:"ssh_key_path"`
	ManifestFile    string `json:"manifest_file"`
	SystemdUnitPath string `json:"systemd_unit_path"`
	SymlinkPath     string `json:"symlink_path"`
}

// ResolveHomeLayout computes the unified directory layout rooted at homeDir.
func ResolveHomeLayout(homeDir string) HomeLayout {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		home = DefaultWorkerHome
	}
	home = filepath.Clean(home)
	binDir := filepath.Join(home, "bin")
	cfgDir := filepath.Join(home, "config")
	dataDir := filepath.Join(home, "data")
	imagesDir := filepath.Join(dataDir, "images")
	return HomeLayout{
		HomeDir:         home,
		BinDir:          binDir,
		BinaryPath:      filepath.Join(binDir, "compute-worker"),
		PrevBinaryPath:  filepath.Join(binDir, "compute-worker.prev"),
		FirecrackerBin:  filepath.Join(binDir, "firecracker"),
		JailerBin:       filepath.Join(binDir, "jailer"),
		ConfigDir:       cfgDir,
		CredentialsFile: filepath.Join(cfgDir, "credentials.json"),
		EnvFile:         filepath.Join(cfgDir, "worker.env"),
		DataDir:         dataDir,
		VMsDir:          filepath.Join(dataDir, "vms"),
		ImagesDir:       imagesDir,
		SSHKeyPath:      filepath.Join(imagesDir, "ssh", "id_ed25519"),
		ManifestFile:    filepath.Join(home, "manifest.json"),
		SystemdUnitPath: DefaultSystemdUnitPath,
		SymlinkPath:     DefaultBinSymlinkPath,
	}
}

// InstallManifest records the worker installation layout so rollback/uninstall
// knows every artifact that was created on the host.
type InstallManifest struct {
	SchemaVersion   int       `json:"schema_version"`
	HomeDir         string    `json:"home_dir"`
	BinaryPath      string    `json:"binary_path"`
	BinarySHA256    string    `json:"binary_sha256,omitempty"`
	Version         string    `json:"version,omitempty"`
	ControlPlaneURL string    `json:"control_plane_url,omitempty"`
	NodeID          string    `json:"node_id,omitempty"`
	NodeName        string    `json:"node_name,omitempty"`
	PoolID          string    `json:"pool_id,omitempty"`
	SystemdUnit     string    `json:"systemd_unit,omitempty"`
	SymlinkPath     string    `json:"symlink_path,omitempty"`
	InstalledAt     time.Time `json:"installed_at"`
}

// SaveManifest atomically writes manifest.json inside the worker home.
func SaveManifest(path string, m *InstallManifest) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("manifest path is required")
	}
	if m == nil {
		return errors.New("manifest cannot be nil")
	}
	if m.SchemaVersion == 0 {
		m.SchemaVersion = 1
	}
	if m.InstalledAt.IsZero() {
		m.InstalledAt = time.Now().UTC()
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create manifest dir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".manifest-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// LoadManifest reads manifest.json if present.
func LoadManifest(path string) (*InstallManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m InstallManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// UninstallOptions configures a clean worker rollback/uninstall.
type UninstallOptions struct {
	HomeDir         string
	KeepData        bool
	PurgeLegacy     bool
	SystemdUnitPath string
	SymlinkPath     string
	SkipSystemd     bool
	RunCmd          func(ctx context.Context, name string, args ...string) (string, error)
}

// UninstallResult summarizes every cleanup action performed during rollback.
type UninstallResult struct {
	HomeDir        string   `json:"home_dir"`
	ServiceStopped bool     `json:"service_stopped"`
	UnitRemoved    bool     `json:"unit_removed"`
	SymlinkRemoved bool     `json:"symlink_removed"`
	RemovedPaths   []string `json:"removed_paths"`
	KeptDataDir    string   `json:"kept_data_dir,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

func validateSafeUninstallHome(home string) error {
	clean := filepath.Clean(strings.TrimSpace(home))
	if clean == "" || !filepath.IsAbs(clean) {
		return fmt.Errorf("refusing to uninstall non-absolute home path %q", home)
	}
	// Protect root and top-level system directories from accidental deletion.
	forbidden := map[string]bool{
		"/": true, "/bin": true, "/boot": true, "/dev": true, "/etc": true,
		"/home": true, "/lib": true, "/lib64": true, "/opt": true, "/proc": true,
		"/root": true, "/run": true, "/sbin": true, "/srv": true, "/sys": true,
		"/tmp": true, "/usr": true, "/usr/local": true, "/usr/local/bin": true,
		"/var": true, "/var/lib": true,
	}
	if forbidden[clean] {
		return fmt.Errorf("refusing to remove protected system directory %q", clean)
	}
	return nil
}

// UninstallHome cleanly rolls back a worker installation: stops and removes the
// systemd unit, removes the /usr/local/bin symlink if it points inside HomeDir,
// and removes HomeDir (preserving data/ when KeepData is true).
func UninstallHome(ctx context.Context, opts UninstallOptions) (*UninstallResult, error) {
	layout := ResolveHomeLayout(opts.HomeDir)
	if err := validateSafeUninstallHome(layout.HomeDir); err != nil {
		return nil, err
	}

	unitPath := strings.TrimSpace(opts.SystemdUnitPath)
	symlinkPath := strings.TrimSpace(opts.SymlinkPath)

	if manifest, err := LoadManifest(layout.ManifestFile); err == nil && manifest != nil {
		if unitPath == "" && strings.TrimSpace(manifest.SystemdUnit) != "" {
			unitPath = strings.TrimSpace(manifest.SystemdUnit)
		}
		if symlinkPath == "" && strings.TrimSpace(manifest.SymlinkPath) != "" {
			symlinkPath = strings.TrimSpace(manifest.SymlinkPath)
		}
	}
	if unitPath == "" {
		unitPath = layout.SystemdUnitPath
	}
	if symlinkPath == "" {
		symlinkPath = layout.SymlinkPath
	}

	run := opts.RunCmd
	if run == nil {
		run = func(ctx context.Context, name string, args ...string) (string, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			var buf bytes.Buffer
			cmd.Stdout = &buf
			cmd.Stderr = &buf
			err := cmd.Run()
			return strings.TrimSpace(buf.String()), err
		}
	}

	res := &UninstallResult{HomeDir: layout.HomeDir}

	// 1. Stop and disable systemd service if systemd is active.
	if !opts.SkipSystemd {
		if _, err := exec.LookPath("systemctl"); err == nil {
			if _, statErr := os.Stat("/run/systemd/system"); statErr == nil {
				unitName := filepath.Base(unitPath)
				if _, err := run(ctx, "systemctl", "disable", "--now", unitName); err == nil {
					res.ServiceStopped = true
				}
			}
		}
	}

	// 2. Remove systemd unit file if present.
	if unitPath != "" {
		if _, err := os.Stat(unitPath); err == nil {
			if err := os.Remove(unitPath); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("remove unit %s: %v", unitPath, err))
			} else {
				res.UnitRemoved = true
				res.RemovedPaths = append(res.RemovedPaths, unitPath)
				if !opts.SkipSystemd {
					if _, err := exec.LookPath("systemctl"); err == nil {
						if _, statErr := os.Stat("/run/systemd/system"); statErr == nil {
							_, _ = run(ctx, "systemctl", "daemon-reload")
						}
					}
				}
			}
		}
	}

	// 3. Remove symlink only if it actually points inside layout.HomeDir.
	if symlinkPath != "" {
		if fi, err := os.Lstat(symlinkPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Readlink(symlinkPath); err == nil {
				resolved := target
				if !filepath.IsAbs(resolved) {
					resolved = filepath.Join(filepath.Dir(symlinkPath), resolved)
				}
				resolved = filepath.Clean(resolved)
				if resolved == layout.HomeDir || strings.HasPrefix(resolved, layout.HomeDir+string(os.PathSeparator)) {
					if err := os.Remove(symlinkPath); err != nil {
						res.Warnings = append(res.Warnings, fmt.Sprintf("remove symlink %s: %v", symlinkPath, err))
					} else {
						res.SymlinkRemoved = true
						res.RemovedPaths = append(res.RemovedPaths, symlinkPath)
					}
				}
			}
		}
	}

	// 4. Remove unified worker home (or everything except data/ when KeepData=true).
	if _, err := os.Stat(layout.HomeDir); err == nil {
		if opts.KeepData {
			for _, sub := range []string{layout.BinDir, layout.ConfigDir, layout.ManifestFile} {
				if _, serr := os.Stat(sub); serr == nil {
					if rerr := os.RemoveAll(sub); rerr != nil {
						res.Warnings = append(res.Warnings, fmt.Sprintf("remove %s: %v", sub, rerr))
					} else {
						res.RemovedPaths = append(res.RemovedPaths, sub)
					}
				}
			}
			res.KeptDataDir = layout.DataDir
		} else {
			if err := os.RemoveAll(layout.HomeDir); err != nil {
				return res, fmt.Errorf("remove worker home %s: %w", layout.HomeDir, err)
			}
			res.RemovedPaths = append(res.RemovedPaths, layout.HomeDir)
		}
	}

	// 5. Optional legacy cleanup (/etc/compute-worker, /var/lib/compute-worker).
	if opts.PurgeLegacy {
		legacyPaths := []string{"/etc/compute-worker"}
		if !opts.KeepData {
			legacyPaths = append(legacyPaths, "/var/lib/compute-worker")
		}
		for _, lp := range legacyPaths {
			if _, serr := os.Stat(lp); serr == nil {
				if rerr := os.RemoveAll(lp); rerr != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("remove legacy %s: %v", lp, rerr))
				} else {
					res.RemovedPaths = append(res.RemovedPaths, lp)
				}
			}
		}
	}

	return res, nil
}

// RollbackBinary restores bin/compute-worker.prev over bin/compute-worker when
// an upgrade backup exists in the unified worker home.
func RollbackBinary(homeDir string) (string, error) {
	layout := ResolveHomeLayout(homeDir)
	if _, err := os.Stat(layout.PrevBinaryPath); err != nil {
		return "", fmt.Errorf("no previous binary backup found at %s", layout.PrevBinaryPath)
	}
	if err := os.Rename(layout.PrevBinaryPath, layout.BinaryPath); err != nil {
		return "", fmt.Errorf("restore previous binary: %w", err)
	}
	return layout.BinaryPath, nil
}

// ScheduleDetachedUninstall schedules UninstallHome outside the worker's own
// process and systemd cgroup so that remote two-sided rollback survives both
// immediate credential revocation exit and `systemctl disable --now compute-worker`.
// When systemd-run is available on a systemd host, it registers a 1-second
// transient systemd timer synchronously before returning; otherwise it falls
// back to a short delayed goroutine.
func ScheduleDetachedUninstall(ctx context.Context, opts UninstallOptions) error {
	layout := ResolveHomeLayout(opts.HomeDir)
	if err := validateSafeUninstallHome(layout.HomeDir); err != nil {
		return err
	}
	if !opts.SkipSystemd {
		if systemdRun, err := exec.LookPath("systemd-run"); err == nil {
			if _, statErr := os.Stat("/run/systemd/system"); statErr == nil {
				binPath := layout.BinaryPath
				if exe, exeErr := os.Executable(); exeErr == nil && strings.TrimSpace(exe) != "" {
					binPath = exe
				}
				args := []string{
					"--on-active=1s",
					"--unit=compute-worker-uninstall",
					"--description=Compute Worker Clean Rollback",
					binPath,
					"uninstall",
					"--home", layout.HomeDir,
					"--yes",
				}
				if opts.KeepData {
					args = append(args, "--keep-data")
				}
				if opts.PurgeLegacy {
					args = append(args, "--purge-legacy")
				}
				run := opts.RunCmd
				if run == nil {
					run = func(c context.Context, name string, a ...string) (string, error) {
						cmd := exec.CommandContext(c, name, a...)
						var buf bytes.Buffer
						cmd.Stdout = &buf
						cmd.Stderr = &buf
						err := cmd.Run()
						return strings.TrimSpace(buf.String()), err
					}
				}
				// Reset any previous transient unit with the same name so re-enroll + rollback works cleanly.
				_, _ = run(ctx, "systemctl", "reset-failed", "compute-worker-uninstall.service", "compute-worker-uninstall.timer")
				if out, err := run(ctx, systemdRun, args...); err != nil {
					return fmt.Errorf("schedule detached uninstall via systemd-run: %w (%s)", err, out)
				}
				return nil
			}
		}
	}
	go func() {
		time.Sleep(350 * time.Millisecond)
		_, _ = UninstallHome(context.Background(), opts)
	}()
	return nil
}
