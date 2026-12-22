package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/doctor"
	"github.com/Rashid2G/compute/internal/image"
	"github.com/Rashid2G/compute/pkg/api"
)

const maxSetupLogLines = 100

// SetupManager orchestrates post-startup host and base-image bootstrapping so
// `computed` can bind its API/Web UI immediately instead of blocking for
// minutes before startup.
type SetupManager struct {
	mu          sync.RWMutex
	cfg         config.GlobalConfig
	status      api.SetupStatus
	running     bool
	bootstrapFn func(context.Context, image.BootstrapOptions) (*image.Result, error)
}

// NewSetupManager creates a SetupManager configured for cfg.
func NewSetupManager(cfg config.GlobalConfig) *SetupManager {
	mode := resolveImagesMode()
	dataDir := inferDataDir(cfg)
	steps := []api.SetupStepStatus{
		{Name: "ssh_key", Status: "pending"},
		{Name: "kernel", Status: "pending"},
		{Name: "rootfs", Status: "pending"},
		{Name: "cloudimg", Status: "pending"},
	}
	state := "pending"
	if cfg.IsMasterOnly() {
		state = "skipped"
		for i := range steps {
			steps[i].Status = "skipped"
			steps[i].Detail = "master-only mode (images run on remote workers)"
		}
	} else if !shouldAutoBootstrap(cfg) {
		state = "skipped"
		detail := "auto-bootstrap disabled"
		if mode == image.ModeNone {
			detail = "COMPUTE_IMAGES_MODE=none"
		}
		for i := range steps {
			steps[i].Status = "skipped"
			steps[i].Detail = detail
		}
	}

	return &SetupManager{
		cfg: cfg,
		status: api.SetupStatus{
			State:      state,
			Mode:       mode,
			DataDir:    dataDir,
			ImagesDir:  cfg.Images.ImagesDir,
			VMsDir:     cfg.Images.VMsDir,
			DBPath:     cfg.Server.DBPath,
			SSHKeyPath: cfg.Images.SSHKeyPath,
			Steps:      steps,
		},
		bootstrapFn: image.Bootstrap,
	}
}

func resolveImagesMode() string {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("COMPUTE_IMAGES_MODE")))
	if mode != "" {
		return mode
	}
	if strings.TrimSpace(os.Getenv("COMPUTE_IMAGE_MANIFEST_URL")) != "" {
		return image.ModeDownload
	}
	return image.ModeAuto
}

func inferDataDir(cfg config.GlobalConfig) string {
	if envDir := strings.TrimSpace(os.Getenv("COMPUTE_DATA_DIR")); envDir != "" {
		return envDir
	}
	if cfg.Images.ImagesDir != "" {
		return filepath.Dir(cfg.Images.ImagesDir)
	}
	if cfg.Server.DBPath != "" {
		return filepath.Dir(filepath.Dir(cfg.Server.DBPath))
	}
	return config.DefaultDataDir()
}

// shouldAutoBootstrap reports whether computed should run background image
// bootstrapping after binding its API listener.
func shouldAutoBootstrap(cfg config.GlobalConfig) bool {
	if cfg.IsMasterOnly() {
		return false
	}
	if !cfg.Server.IsAutoBootstrapEnabled() {
		return false
	}
	mode := resolveImagesMode()
	return mode != image.ModeNone
}

// preflightBlockingFailures filters doctor preflight failures down to checks
// that cannot be resolved by post-startup auto-bootstrap.
func preflightBlockingFailures(report doctor.Report, autoBootstrap bool) []doctor.Check {
	var blocking []doctor.Check
	for _, c := range report.Failures() {
		if c.Severity != doctor.Critical {
			continue
		}
		if autoBootstrap && isBootstrappableCheck(c.Name) {
			continue
		}
		blocking = append(blocking, c)
	}
	return blocking
}

func isBootstrappableCheck(name string) bool {
	switch name {
	case "kernel", "rootfs", "ssh_key", "images_dir", "runtimes":
		return true
	default:
		return false
	}
}

// ensureDataDirectories creates the standard Compute data layout before the
// database, storage manager, and background bootstrapper use them.
func ensureDataDirectories(cfg config.GlobalConfig) error {
	dirs := []struct {
		path string
		perm os.FileMode
	}{
		{filepath.Dir(cfg.Server.DBPath), 0750},
	}
	if !cfg.IsMasterOnly() {
		dataRoot := inferDataDir(cfg)
		dirs = append(dirs,
			struct {
				path string
				perm os.FileMode
			}{cfg.Images.ImagesDir, 0755},
			struct {
				path string
				perm os.FileMode
			}{filepath.Dir(cfg.Images.SSHKeyPath), 0700},
			struct {
				path string
				perm os.FileMode
			}{cfg.Images.VMsDir, 0755},
			struct {
				path string
				perm os.FileMode
			}{filepath.Join(dataRoot, "templates"), 0755},
			struct {
				path string
				perm os.FileMode
			}{filepath.Join(dataRoot, "volumes"), 0755},
		)
	}
	for _, d := range dirs {
		if strings.TrimSpace(d.path) == "" || d.path == "." {
			continue
		}
		if err := os.MkdirAll(d.path, d.perm); err != nil {
			if errors.Is(err, os.ErrPermission) {
				var why string
				if cfg.ConfigPath != "" {
					why = fmt.Sprintf("resolved config %q configures paths under a directory that is not writable by the current user", cfg.ConfigPath)
				} else {
					why = fmt.Sprintf("%s is not writable by the current user", d.path)
				}
				return fmt.Errorf(
					"create directory %s: %w\n"+
						"  Why: %s.\n"+
						"  Fix (choose one):\n"+
						"    1. Run with root privileges:    sudo make dev (or sudo ./bin/computed ...)\n"+
						"    2. Install as a systemd unit:   sudo computed service install\n"+
						"    3. Use user-writable paths:     pass -config with local paths, or override COMPUTE_DB_PATH / COMPUTE_IMAGES_DIR / COMPUTE_VMS_DIR / COMPUTE_SSH_KEY_PATH",
					d.path, err, why,
				)
			}
			return fmt.Errorf("create directory %s: %w", d.path, err)
		}
	}
	return nil
}

// ensureHostPrerequisites applies best-effort Linux kernel module loading and
// sysctls (matching scripts/host-prepare.sh) when running as root so users do
// not have to run a separate host preparation step before starting computed.
func ensureHostPrerequisites(ctx context.Context, logf func(string, ...any)) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return
	}
	if logf == nil {
		logf = log.Printf
	}
	modules := []string{"tun", "bridge", "br_netfilter", "vhost_net", "vhost_vsock", "nf_nat"}
	if modprobePath, err := exec.LookPath("modprobe"); err == nil {
		for _, mod := range modules {
			if _, statErr := os.Stat(filepath.Join("/sys/module", mod)); statErr == nil {
				continue
			}
			mctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			cmd := exec.CommandContext(mctx, modprobePath, mod)
			if out, err := cmd.CombinedOutput(); err != nil {
				logf("[setup] optional kernel module %s not loaded (%v: %s)", mod, err, strings.TrimSpace(string(out)))
			} else {
				logf("[setup] loaded kernel module %s", mod)
			}
			cancel()
		}
	}

	applySysctl := func(key, val string) {
		procPath := filepath.Join("/proc/sys", strings.ReplaceAll(key, ".", "/"))
		if data, err := os.ReadFile(procPath); err == nil && strings.TrimSpace(string(data)) == val {
			return
		}
		if err := os.WriteFile(procPath, []byte(val+"\n"), 0644); err != nil {
			if sysctlPath, lookErr := exec.LookPath("sysctl"); lookErr == nil {
				sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				_ = exec.CommandContext(sctx, sysctlPath, "-w", key+"="+val).Run()
				cancel()
			}
		}
	}
	applySysctl("net.ipv4.ip_forward", "1")
	if _, err := os.Stat("/sys/module/br_netfilter"); err == nil {
		applySysctl("net.bridge.bridge-nf-call-iptables", "0")
		applySysctl("net.bridge.bridge-nf-call-arptables", "0")
	}
}

// Start launches the background image bootstrap if enabled and not already
// running. Returns true if a new run started.
func (m *SetupManager) Start(ctx context.Context) bool {
	if !shouldAutoBootstrap(m.cfg) {
		return false
	}
	return m.startRun(ctx)
}

// Retry triggers a new background bootstrap run (used by POST /api/v1/setup/bootstrap).
func (m *SetupManager) Retry(ctx context.Context) (api.SetupStatus, bool) {
	if m.cfg.IsMasterOnly() {
		return m.Status(), false
	}
	started := m.startRun(ctx)
	return m.Status(), started
}

func (m *SetupManager) startRun(ctx context.Context) bool {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return false
	}
	now := time.Now().UTC()
	m.running = true
	m.status.State = "running"
	m.status.Mode = resolveImagesMode()
	m.status.StartedAt = &now
	m.status.CompletedAt = nil
	m.status.Error = ""
	m.status.Steps = []api.SetupStepStatus{
		{Name: "ssh_key", Status: "pending"},
		{Name: "kernel", Status: "pending"},
		{Name: "rootfs", Status: "pending"},
		{Name: "cloudimg", Status: "pending"},
	}
	m.appendLogLocked("starting background base-image bootstrap (mode=%s, images_dir=%s)", m.status.Mode, m.cfg.Images.ImagesDir)
	m.mu.Unlock()

	go m.run(ctx)
	return true
}

func (m *SetupManager) run(ctx context.Context) {
	opts := m.buildBootstrapOptions()
	res, err := m.bootstrapFn(ctx, opts)

	doneAt := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running = false
	m.status.CompletedAt = &doneAt
	if err != nil {
		m.status.State = "failed"
		m.status.Error = err.Error()
		m.appendLogLocked("bootstrap failed: %v", err)
		log.Printf("[setup] background base-image bootstrap failed: %v", err)
		return
	}
	m.status.State = "ready"
	m.status.Error = ""
	if res != nil && res.KeyPath != "" {
		m.status.SSHKeyPath = res.KeyPath
	}
	m.appendLogLocked("base-image bootstrap complete")
	log.Printf("[setup] background base-image bootstrap complete (images_dir=%s)", m.cfg.Images.ImagesDir)
}

func (m *SetupManager) buildBootstrapOptions() image.BootstrapOptions {
	var rootfsSizeMB int
	if rawSize := strings.TrimSpace(os.Getenv("COMPUTE_ROOTFS_SIZE_MB")); rawSize != "" {
		if parsed, err := strconv.Atoi(rawSize); err == nil && parsed > 0 {
			rootfsSizeMB = parsed
		}
	}

	includeCloudImg := !envTruthy("COMPUTE_SKIP_CLOUDIMG") && hasQEMUBinary()
	if envTruthy("COMPUTE_INCLUDE_CLOUDIMG") {
		includeCloudImg = true
	}

	return image.BootstrapOptions{
		Mode:            resolveImagesMode(),
		ManifestURL:     strings.TrimSpace(os.Getenv("COMPUTE_IMAGE_MANIFEST_URL")),
		ImagesDir:       m.cfg.Images.ImagesDir,
		KernelName:      m.cfg.Images.DefaultKernel,
		RootfsName:      m.cfg.Images.DefaultRootfs,
		SSHKeyPath:      m.cfg.Images.SSHKeyPath,
		KernelSrc:       strings.TrimSpace(os.Getenv("COMPUTE_KERNEL_SRC")),
		KernelURL:       strings.TrimSpace(os.Getenv("COMPUTE_KERNEL_URL")),
		KernelSHA256:    strings.TrimSpace(os.Getenv("COMPUTE_KERNEL_SHA256")),
		RootfsSizeMB:    rootfsSizeMB,
		IncludeCloudImg: includeCloudImg,
		CloudImgSrc:     strings.TrimSpace(os.Getenv("COMPUTE_CLOUDIMG_SRC")),
		CloudImgURL:     strings.TrimSpace(os.Getenv("COMPUTE_CLOUDIMG_URL")),
		CloudImgSHA256:  strings.TrimSpace(os.Getenv("COMPUTE_CLOUDIMG_SHA256")),
		AllowPlainHTTP:  envTruthy("COMPUTE_IMAGE_ALLOW_HTTP"),
		Logf: func(format string, args ...any) {
			msg := fmt.Sprintf(format, args...)
			log.Printf("[setup] %s", msg)
			m.mu.Lock()
			m.appendLogLocked("%s", msg)
			m.mu.Unlock()
		},
		OnStep: func(u image.StepUpdate) {
			m.recordStep(u)
		},
	}
}

func hasQEMUBinary() bool {
	bin := "qemu-system-x86_64"
	if runtime.GOARCH == "arm64" {
		bin = "qemu-system-aarch64"
	}
	_, err := exec.LookPath(bin)
	return err == nil
}

func (m *SetupManager) recordStep(u image.StepUpdate) {
	now := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.status.Steps {
		if m.status.Steps[i].Name == u.Step {
			m.status.Steps[i].Status = u.Status
			m.status.Steps[i].Detail = u.Detail
			if u.Err != nil {
				m.status.Steps[i].Error = u.Err.Error()
			} else {
				m.status.Steps[i].Error = ""
			}
			switch u.Status {
			case "running":
				m.status.Steps[i].StartedAt = &now
				m.status.Steps[i].CompletedAt = nil
			case "done", "failed", "skipped":
				m.status.Steps[i].CompletedAt = &now
			}
			return
		}
	}
	step := api.SetupStepStatus{
		Name:   u.Step,
		Status: u.Status,
		Detail: u.Detail,
	}
	if u.Err != nil {
		step.Error = u.Err.Error()
	}
	if u.Status == "running" {
		step.StartedAt = &now
	} else {
		step.CompletedAt = &now
	}
	m.status.Steps = append(m.status.Steps, step)
}

func (m *SetupManager) appendLogLocked(format string, args ...any) {
	line := fmt.Sprintf("%s %s", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
	m.status.Logs = append(m.status.Logs, line)
	if len(m.status.Logs) > maxSetupLogLines {
		m.status.Logs = append([]string(nil), m.status.Logs[len(m.status.Logs)-maxSetupLogLines:]...)
	}
}

// Status returns a snapshot copy of the current setup state.
func (m *SetupManager) Status() api.SetupStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cp := m.status
	cp.Steps = append([]api.SetupStepStatus(nil), m.status.Steps...)
	cp.Logs = append([]string(nil), m.status.Logs...)
	return cp
}

// DoctorCheck converts the current bootstrap state into a readiness check.
func (m *SetupManager) DoctorCheck() doctor.Check {
	st := m.Status()
	switch st.State {
	case "running":
		active := ""
		for _, step := range st.Steps {
			if step.Status == "running" {
				active = step.Name
				if step.Detail != "" {
					active += ": " + step.Detail
				}
				break
			}
		}
		detail := "base image setup in progress"
		if active != "" {
			detail = fmt.Sprintf("base image setup in progress (%s)", active)
		}
		return doctor.Check{
			Name:        "bootstrap",
			OK:          false,
			Severity:    doctor.Critical,
			Detail:      detail,
			Remediation: "Wait for background setup to complete (monitor with `compute setup status --wait` or `GET /api/v1/setup/status`).",
		}
	case "failed":
		detail := "base image setup failed"
		if st.Error != "" {
			detail += ": " + st.Error
		}
		return doctor.Check{
			Name:        "bootstrap",
			OK:          false,
			Severity:    doctor.Critical,
			Detail:      detail,
			Remediation: "Retry setup with `compute setup retry` (or `POST /api/v1/setup/bootstrap`).",
		}
	case "pending":
		return doctor.Check{
			Name:        "bootstrap",
			OK:          false,
			Severity:    doctor.Critical,
			Detail:      "base image setup pending",
			Remediation: "Wait for background setup to begin or trigger it with `compute setup retry`.",
		}
	case "skipped":
		return doctor.Check{
			Name:     "bootstrap",
			OK:       true,
			Severity: doctor.Info,
			Detail:   "skipped (mode=" + st.Mode + ")",
		}
	default:
		return doctor.Check{
			Name:     "bootstrap",
			OK:       true,
			Severity: doctor.Info,
			Detail:   "base images ready",
		}
	}
}

// handleSetupStatus handles GET /api/v1/setup/status.
func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if s.setupMgr == nil {
		st := NewSetupManager(s.cfg).Status()
		_ = json.NewEncoder(w).Encode(st)
		return
	}
	_ = json.NewEncoder(w).Encode(s.setupMgr.Status())
}

// handleSetupBootstrap handles POST /api/v1/setup/bootstrap (admin only).
func (s *Server) handleSetupBootstrap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireAdminAccess(w, r) {
		return
	}
	if s.cfg.IsMasterOnly() {
		httpError(w, "image bootstrap is not applicable in master-only mode", http.StatusBadRequest)
		return
	}
	if s.setupMgr == nil {
		s.setupMgr = NewSetupManager(s.cfg)
	}
	st, started := s.setupMgr.Retry(context.Background())
	w.Header().Set("Content-Type", "application/json")
	if started {
		w.WriteHeader(http.StatusAccepted)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_ = json.NewEncoder(w).Encode(st)
}
