package worker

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

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
)

func TestResolveHomeLayoutAndApplyHomeDefaults(t *testing.T) {
	home := filepath.Join(t.TempDir(), "compute-worker")
	layout := ResolveHomeLayout(home)

	if layout.BinaryPath != filepath.Join(home, "bin", "compute-worker") {
		t.Fatalf("unexpected BinaryPath: %s", layout.BinaryPath)
	}
	if layout.CredentialsFile != filepath.Join(home, "config", "credentials.json") {
		t.Fatalf("unexpected CredentialsFile: %s", layout.CredentialsFile)
	}
	if layout.DataDir != filepath.Join(home, "data") {
		t.Fatalf("unexpected DataDir: %s", layout.DataDir)
	}
	if layout.ImagesDir != filepath.Join(home, "data", "images") {
		t.Fatalf("unexpected ImagesDir: %s", layout.ImagesDir)
	}

	// Create credentials inside unified home so ApplyHomeDefaults picks it up.
	if err := os.MkdirAll(layout.ConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.CredentialsFile, []byte(`{"credential":"cmpn_test","control_plane_url":"http://127.0.0.1:18080"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := Config{HomeDir: home}
	cfg.ApplyHomeDefaults()
	if cfg.StateDir != layout.DataDir {
		t.Fatalf("expected StateDir=%s, got %s", layout.DataDir, cfg.StateDir)
	}
	if cfg.VMsDir != layout.VMsDir {
		t.Fatalf("expected VMsDir=%s, got %s", layout.VMsDir, cfg.VMsDir)
	}
	if cfg.ImagesDir != layout.ImagesDir {
		t.Fatalf("expected ImagesDir=%s, got %s", layout.ImagesDir, cfg.ImagesDir)
	}
	if cfg.CredentialsFile != layout.CredentialsFile {
		t.Fatalf("expected CredentialsFile=%s, got %s", layout.CredentialsFile, cfg.CredentialsFile)
	}
}

func TestUninstallHome_FullAndKeepDataAndSafeGuards(t *testing.T) {
	// Refuse protected directories.
	for _, bad := range []string{"/", "/etc", "/usr/local/bin", "relative/path"} {
		if _, err := UninstallHome(context.Background(), UninstallOptions{
			HomeDir:     bad,
			SkipSystemd: true,
		}); err == nil {
			t.Fatalf("expected error uninstalling protected/invalid path %q", bad)
		}
	}

	// 1. KeepData=true preserves data/ while removing bin/, config/, manifest, unit, symlink.
	tmp := t.TempDir()
	home := filepath.Join(tmp, "worker-home")
	layout := ResolveHomeLayout(home)
	for _, d := range []string{layout.BinDir, layout.ConfigDir, layout.DataDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(layout.BinaryPath, []byte("bin"), 0o755)
	_ = os.WriteFile(layout.CredentialsFile, []byte("creds"), 0o600)
	_ = os.WriteFile(filepath.Join(layout.DataDir, "worker.db"), []byte("db"), 0o600)
	unitPath := filepath.Join(tmp, "compute-worker.service")
	_ = os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644)
	symlinkPath := filepath.Join(tmp, "compute-worker-link")
	if err := os.Symlink(layout.BinaryPath, symlinkPath); err != nil {
		t.Fatal(err)
	}
	if err := SaveManifest(layout.ManifestFile, &InstallManifest{
		HomeDir:     home,
		BinaryPath:  layout.BinaryPath,
		SystemdUnit: unitPath,
		SymlinkPath: symlinkPath,
	}); err != nil {
		t.Fatal(err)
	}

	res, err := UninstallHome(context.Background(), UninstallOptions{
		HomeDir:     home,
		KeepData:    true,
		SkipSystemd: true,
	})
	if err != nil {
		t.Fatalf("UninstallHome(KeepData=true) failed: %v", err)
	}
	if !res.UnitRemoved || !res.SymlinkRemoved {
		t.Fatalf("expected unit and symlink removed, got %+v", res)
	}
	if _, err := os.Stat(layout.BinDir); !os.IsNotExist(err) {
		t.Fatalf("expected bin dir removed")
	}
	if _, err := os.Stat(filepath.Join(layout.DataDir, "worker.db")); err != nil {
		t.Fatalf("expected data/worker.db preserved when KeepData=true: %v", err)
	}

	// 2. KeepData=false removes the entire unified home.
	res2, err := UninstallHome(context.Background(), UninstallOptions{
		HomeDir:     home,
		KeepData:    false,
		SkipSystemd: true,
	})
	if err != nil {
		t.Fatalf("UninstallHome(KeepData=false) failed: %v", err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("expected entire worker home removed, still exists: %+v", res2)
	}
}

func TestRollbackBinary(t *testing.T) {
	home := filepath.Join(t.TempDir(), "worker-home")
	layout := ResolveHomeLayout(home)
	if err := os.MkdirAll(layout.BinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(layout.BinaryPath, []byte("new-version"), 0o755)
	_ = os.WriteFile(layout.PrevBinaryPath, []byte("old-version"), 0o755)

	restored, err := RollbackBinary(home)
	if err != nil {
		t.Fatalf("RollbackBinary failed: %v", err)
	}
	if restored != layout.BinaryPath {
		t.Fatalf("expected %s, got %s", layout.BinaryPath, restored)
	}
	got, _ := os.ReadFile(layout.BinaryPath)
	if string(got) != "old-version" {
		t.Fatalf("expected restored binary content 'old-version', got %q", string(got))
	}
}

func TestWorkerRevokedExitsRunCleanly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ctx := r.Context()
		_, _, err = conn.Read(ctx)
		if err != nil {
			return
		}
		ack, _ := json.Marshal(api.WorkerHelloAck{
			WorkerMessage: api.WorkerMessage{Version: 2, Type: "worker.hello_ack", WorkerID: "nod_rev"},
			Accepted:      true,
			WorkerID:      "nod_rev",
			PoolID:        "default",
		})
		_ = conn.Write(ctx, websocket.MessageText, ack)

		rev, _ := json.Marshal(api.WorkerMessage{
			Version:  2,
			Type:     "worker.revoked",
			WorkerID: "nod_rev",
		})
		_ = conn.Write(ctx, websocket.MessageText, rev)
		time.Sleep(100 * time.Millisecond)
	}))
	defer srv.Close()

	c := &Client{
		Config: Config{
			ControlPlaneURL: srv.URL,
			Name:            "rev-worker",
			Token:           "tok",
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err := c.Run(ctx)
	if !errors.Is(err, ErrWorkerRevoked) {
		t.Fatalf("expected ErrWorkerRevoked, got %v", err)
	}
}

func TestHostProvisionTriggersReinitRuntimeAndUninstallRPC(t *testing.T) {
	var reinitCalled atomic.Bool
	var uninstallCalled atomic.Bool

	c := &Client{
		Config: Config{
			HomeDir:         filepath.Join(t.TempDir(), "worker-home"),
			HostControlMode: HostControlFull,
		},
		Provisioner: &HostProvisioner{
			LookPath: func(file string) (string, error) {
				if file == "podman" {
					return "/usr/bin/podman", nil
				}
				return "", os.ErrNotExist
			},
			ReadOSRelease: func() (string, error) { return "ID=ubuntu\n", nil },
		},
		ReinitRuntime: func(ctx context.Context) error {
			reinitCalled.Store(true)
			return nil
		},
		OnUninstall: func(ctx context.Context, req api.WorkerHostUninstallRequest) error {
			uninstallCalled.Store(true)
			return nil
		},
	}

	res, err := c.handleHostProvisionRPC(context.Background(), api.WorkerProvisionRequest{
		Components: []string{"podman"},
	})
	if err != nil {
		t.Fatalf("handleHostProvisionRPC failed: %v", err)
	}
	if !reinitCalled.Load() {
		t.Fatalf("expected ReinitRuntime callback to be invoked after provisioning")
	}
	if !strings.Contains(strings.Join(res.Logs, "\n"), "microVM supervisor active") {
		t.Fatalf("expected runtime activation log, got %v", res.Logs)
	}

	uRes, err := c.handleHostUninstallRPC(context.Background(), api.WorkerHostUninstallRequest{KeepData: true})
	if err != nil {
		t.Fatalf("handleHostUninstallRPC failed: %v", err)
	}
	if !uRes.Accepted {
		t.Fatalf("expected uninstall accepted, got %+v", uRes)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !uninstallCalled.Load() {
		time.Sleep(25 * time.Millisecond)
	}
	if !uninstallCalled.Load() {
		t.Fatalf("expected OnUninstall callback to execute asynchronously")
	}
}

func TestScheduleDetachedUninstallValidatesHomeAndRuns(t *testing.T) {
	if err := ScheduleDetachedUninstall(context.Background(), UninstallOptions{
		HomeDir:     "/",
		SkipSystemd: true,
	}); err == nil {
		t.Fatalf("expected ScheduleDetachedUninstall to reject root directory /")
	}

	tmp := t.TempDir()
	home := filepath.Join(tmp, "compute-worker")
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := ScheduleDetachedUninstall(context.Background(), UninstallOptions{
		HomeDir:     home,
		SkipSystemd: true,
	}); err != nil {
		t.Fatalf("ScheduleDetachedUninstall failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(home); os.IsNotExist(err) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("expected ScheduleDetachedUninstall to remove %s", home)
}
