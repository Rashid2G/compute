package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/doctor"
	"github.com/Rashid2G/compute/internal/image"
	"github.com/Rashid2G/compute/pkg/api"
)

func waitForSetupState(t *testing.T, mgr *SetupManager, want string) api.SetupStatus {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := mgr.Status()
		if st.State == want {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for setup state %q, got %+v", want, mgr.Status())
	return api.SetupStatus{}
}

func TestSetupManagerLifecycleAndRetry(t *testing.T) {
	t.Setenv("COMPUTE_IMAGES_MODE", "auto")
	root := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Server.DBPath = filepath.Join(root, "data", "state.db")
	cfg.Images.ImagesDir = filepath.Join(root, "images")
	cfg.Images.VMsDir = filepath.Join(root, "vms")
	cfg.Images.SSHKeyPath = filepath.Join(root, "images", "ssh", "id_ed25519")

	mgr := NewSetupManager(cfg)
	var attempts atomic.Int32
	gate := make(chan struct{})

	mgr.bootstrapFn = func(ctx context.Context, opts image.BootstrapOptions) (*image.Result, error) {
		n := attempts.Add(1)
		if opts.OnStep != nil {
			opts.OnStep(image.StepUpdate{Step: "ssh_key", Status: "running", Detail: "generating"})
		}
		if n == 1 {
			<-gate
			if opts.OnStep != nil {
				opts.OnStep(image.StepUpdate{Step: "kernel", Status: "failed", Detail: "network error", Err: errors.New("network error")})
			}
			return nil, errors.New("network error")
		}
		if opts.OnStep != nil {
			opts.OnStep(image.StepUpdate{Step: "ssh_key", Status: "done", Detail: opts.SSHKeyPath})
			opts.OnStep(image.StepUpdate{Step: "kernel", Status: "done", Detail: "vmlinux"})
			opts.OnStep(image.StepUpdate{Step: "rootfs", Status: "done", Detail: "ubuntu-24.04.ext4"})
			opts.OnStep(image.StepUpdate{Step: "cloudimg", Status: "skipped", Detail: "not requested"})
		}
		return &image.Result{KeyPath: opts.SSHKeyPath}, nil
	}

	if !mgr.Start(context.Background()) {
		t.Fatal("expected Start to launch bootstrap")
	}
	// Duplicate Start while running is a no-op.
	if mgr.Start(context.Background()) {
		t.Fatal("expected second Start while running to return false")
	}
	if st := mgr.Status(); st.State != "running" {
		t.Fatalf("expected running state, got %q", st.State)
	}
	if check := mgr.DoctorCheck(); check.OK || check.Name != "bootstrap" {
		t.Fatalf("expected failing bootstrap check while running, got %+v", check)
	}

	close(gate)
	failed := waitForSetupState(t, mgr, "failed")
	if failed.Error != "network error" {
		t.Fatalf("expected error 'network error', got %q", failed.Error)
	}
	if check := mgr.DoctorCheck(); check.OK || check.Severity != doctor.Critical {
		t.Fatalf("expected critical failing bootstrap check, got %+v", check)
	}

	// Retry should succeed.
	_, started := mgr.Retry(context.Background())
	if !started {
		t.Fatal("expected Retry to start a new run")
	}
	ready := waitForSetupState(t, mgr, "ready")
	if ready.Error != "" {
		t.Fatalf("expected empty error after retry, got %q", ready.Error)
	}
	if check := mgr.DoctorCheck(); !check.OK || check.Name != "bootstrap" {
		t.Fatalf("expected OK bootstrap check when ready, got %+v", check)
	}
}

func TestSetupEndpointsAndReadinessIntegration(t *testing.T) {
	t.Setenv("COMPUTE_IMAGES_MODE", "auto")
	root := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Server.DBPath = filepath.Join(root, "data", "state.db")
	cfg.Images.ImagesDir = filepath.Join(root, "images")
	cfg.Images.VMsDir = filepath.Join(root, "vms")
	cfg.Images.SSHKeyPath = filepath.Join(root, "images", "ssh", "id_ed25519")
	cfg.Server.AuthEnabled = false

	mgr := NewSetupManager(cfg)
	release := make(chan struct{})
	mgr.bootstrapFn = func(ctx context.Context, opts image.BootstrapOptions) (*image.Result, error) {
		<-release
		return &image.Result{KeyPath: opts.SSHKeyPath}, nil
	}

	s := &Server{cfg: cfg, setupMgr: mgr}
	mgr.Start(context.Background())

	// 1. GET /api/v1/setup/status reports running
	req := httptest.NewRequest(http.MethodGet, "/api/v1/setup/status", nil)
	rec := httptest.NewRecorder()
	s.handleSetupStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("setup status code = %d, want 200", rec.Code)
	}
	var st api.SetupStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode setup status: %v", err)
	}
	if st.State != "running" {
		t.Fatalf("state = %q, want running", st.State)
	}

	// 2. GET /api/v1/health includes setup_status
	hReq := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	hRec := httptest.NewRecorder()
	s.handleHealth(hRec, hReq)
	var health map[string]string
	if err := json.Unmarshal(hRec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if health["setup_status"] != "running" {
		t.Fatalf("health setup_status = %q, want running", health["setup_status"])
	}

	// 3. GET /api/v1/ready includes bootstrap check and returns 503 while running
	rReq := httptest.NewRequest(http.MethodGet, "/api/v1/ready", nil)
	rRec := httptest.NewRecorder()
	s.handleReady(rRec, rReq)
	if rRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("ready status = %d, want 503", rRec.Code)
	}
	var report doctor.Report
	if err := json.Unmarshal(rRec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	foundBootstrap := false
	for _, c := range report.Checks {
		if c.Name == "bootstrap" && !c.OK {
			foundBootstrap = true
		}
	}
	if !foundBootstrap {
		t.Fatalf("expected failing bootstrap check in ready report: %+v", report.Checks)
	}

	close(release)
	waitForSetupState(t, mgr, "ready")

	// 4. POST /api/v1/setup/bootstrap triggers a new run
	pReq := httptest.NewRequest(http.MethodPost, "/api/v1/setup/bootstrap", nil)
	pRec := httptest.NewRecorder()
	s.handleSetupBootstrap(pRec, pReq)
	if pRec.Code != http.StatusAccepted {
		t.Fatalf("POST bootstrap status = %d, want 202; body=%s", pRec.Code, pRec.Body.String())
	}
	waitForSetupState(t, mgr, "ready")
}

func TestPreflightBlockingFailuresWithAutoBootstrap(t *testing.T) {
	report := doctor.Report{
		OK: false,
		Checks: []doctor.Check{
			{Name: "kernel", OK: false, Severity: doctor.Critical},
			{Name: "rootfs", OK: false, Severity: doctor.Critical},
			{Name: "ssh_key", OK: false, Severity: doctor.Critical},
			{Name: "images_dir", OK: false, Severity: doctor.Critical},
			{Name: "runtimes", OK: false, Severity: doctor.Critical},
			{Name: "disk_space", OK: false, Severity: doctor.Warning},
		},
	}

	if got := preflightBlockingFailures(report, true); len(got) != 0 {
		t.Fatalf("expected 0 blocking failures with autoBootstrap=true, got %+v", got)
	}
	if got := preflightBlockingFailures(report, false); len(got) != 5 {
		t.Fatalf("expected 5 blocking failures with autoBootstrap=false, got %d", len(got))
	}

	// Unrecoverable checks (database, os, host_network) must still block.
	report.Checks = append(report.Checks, doctor.Check{Name: "database", OK: false, Severity: doctor.Critical})
	got := preflightBlockingFailures(report, true)
	if len(got) != 1 || got[0].Name != "database" {
		t.Fatalf("expected database to block startup even with autoBootstrap=true, got %+v", got)
	}
}

func TestEnsureDataDirectories(t *testing.T) {
	root := filepath.Join(t.TempDir(), "compute")
	cfg := config.DefaultConfig()
	cfg.Server.DBPath = filepath.Join(root, "data", "state.db")
	cfg.Images.ImagesDir = filepath.Join(root, "images")
	cfg.Images.VMsDir = filepath.Join(root, "vms")
	cfg.Images.SSHKeyPath = filepath.Join(root, "images", "ssh", "id_ed25519")

	if err := ensureDataDirectories(cfg); err != nil {
		t.Fatalf("ensureDataDirectories: %v", err)
	}
	for _, sub := range []string{"data", "images", filepath.Join("images", "ssh"), "vms", "templates", "volumes"} {
		info, err := os.Stat(filepath.Join(root, sub))
		if err != nil || !info.IsDir() {
			t.Fatalf("expected directory %s to exist: err=%v", sub, err)
		}
	}
}

func TestEnsureDataDirectoriesPermissionHint(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	roDir := filepath.Join(t.TempDir(), "readonly")
	if err := os.MkdirAll(roDir, 0555); err != nil {
		t.Fatalf("mkdir readonly dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0755) })

	cfg := config.DefaultConfig()
	cfg.ConfigPath = "config/daemon.json"
	cfg.Server.DBPath = filepath.Join(roDir, "data", "state.db")
	cfg.Images.ImagesDir = filepath.Join(roDir, "images")
	cfg.Images.VMsDir = filepath.Join(roDir, "vms")
	cfg.Images.SSHKeyPath = filepath.Join(roDir, "images", "ssh", "id_ed25519")

	err := ensureDataDirectories(cfg)
	if err == nil {
		t.Fatal("expected permission error, got nil")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected errors.Is(err, os.ErrPermission) to be true, got %v", err)
	}
	msg := err.Error()
	for _, want := range []string{`resolved config "config/daemon.json"`, "sudo make dev", "COMPUTE_DB_PATH"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected error message to contain %q, got:\n%s", want, msg)
		}
	}
}
