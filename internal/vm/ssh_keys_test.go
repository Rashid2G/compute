package vm

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/db"
)

func TestGlobalSSHKeysAndStoppedSandboxSync(t *testing.T) {
	for _, tool := range []string{"truncate", "mkfs.ext4", "debugfs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available: %v", tool, err)
		}
	}

	m, store, stor, _ := testManager(t)
	ctx := context.Background()

	// Deterministic internal automation key.
	sshDir := filepath.Join(stor.GetConfig().BaseImagesDir, "ssh")
	if err := os.MkdirAll(sshDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), []byte("ssh-ed25519 INTERNAL internal@daemon\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	disk := filepath.Join(dir, "guest.ext4")
	if out, err := exec.Command("truncate", "-s", "32M", disk).CombinedOutput(); err != nil {
		t.Fatalf("truncate: %v: %s", err, out)
	}
	if out, err := exec.Command("mkfs.ext4", "-F", "-q", disk).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v: %s", err, out)
	}
	writeGuestFileForTest(t, disk, "/etc/shadow", "root:$2a$10$existing:19000:0:99999:7:::\ncompute:$2a$10$existing:19000:0:99999:7:::\n")
	writeGuestFileForTest(t, disk, "/etc/ssh/sshd_config", "PasswordAuthentication yes\n")

	vm := &db.VM{
		ID:           "stopped-vm",
		InternalID:   "ins_stopped",
		OwnerID:      "default",
		Name:         "stopped-vm",
		Status:       db.StatusStopped,
		VCPUs:        1,
		MemoryMB:     512,
		DiskMB:       32,
		DiskPath:     disk,
		SSHPublicKey: "ssh-ed25519 PERSANDBOX per@example",
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if err := store.SaveVM(ctx, vm); err != nil {
		t.Fatal(err)
	}

	if err := store.SaveSSHKey(ctx, &db.SSHKey{
		ID: "ssh_global", OwnerID: "default", Name: "global",
		PublicKey: "ssh-ed25519 GLOBAL global@example", Fingerprint: "SHA256:global", AllSandboxes: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSSHKey(ctx, &db.SSHKey{
		ID: "ssh_other", OwnerID: "default", Name: "other",
		PublicKey: "ssh-ed25519 OTHER other@example", Fingerprint: "SHA256:other",
	}); err != nil {
		t.Fatal(err)
	}

	globals, err := m.GlobalSSHKeys(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(globals) != 1 || !strings.Contains(globals[0], "GLOBAL") {
		t.Fatalf("GlobalSSHKeys = %v, want only the account-wide key", globals)
	}

	if err := m.SyncSSHKeysForVM(ctx, vm.ID); err != nil {
		t.Fatalf("SyncSSHKeysForVM: %v", err)
	}

	for _, path := range []string{"/root/.ssh/authorized_keys", "/home/compute/.ssh/authorized_keys"} {
		keys := readGuestFileForTest(t, disk, path)
		for _, want := range []string{"INTERNAL", "GLOBAL", "PERSANDBOX"} {
			if !strings.Contains(keys, want) {
				t.Fatalf("%s missing %s:\n%s", path, want, keys)
			}
		}
		if strings.Contains(keys, "OTHER") {
			t.Fatalf("%s includes a key that is not account-wide:\n%s", path, keys)
		}
	}
	shadow := readGuestFileForTest(t, disk, "/etc/shadow")
	if !strings.Contains(shadow, "root:$2a$10$existing") {
		t.Fatalf("password policy changed during key sync:\n%s", shadow)
	}

	// Disabling the account-wide key removes it from the sandbox on the next
	// reconciliation pass.
	key, _ := store.GetSSHKey(ctx, "ssh_global")
	key.AllSandboxes = false
	if err := store.SaveSSHKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := m.SyncSSHKeysForVM(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	keys := readGuestFileForTest(t, disk, "/root/.ssh/authorized_keys")
	if strings.Contains(keys, "GLOBAL") {
		t.Fatalf("disabled account-wide key was not removed:\n%s", keys)
	}
	if !strings.Contains(keys, "PERSANDBOX") || !strings.Contains(keys, "INTERNAL") {
		t.Fatalf("per-sandbox or internal key was removed:\n%s", keys)
	}
}

func writeGuestFileForTest(t *testing.T, disk, path, content string) {
	t.Helper()
	tmp := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(path)
	var mkdir strings.Builder
	current := ""
	for _, part := range strings.Split(strings.Trim(parent, "/"), "/") {
		if part == "" {
			continue
		}
		current += "/" + part
		mkdir.WriteString("mkdir " + current + "\n")
	}
	script := mkdir.String() + "rm " + path + "\nwrite " + tmp + " " + path + "\n"
	scriptFile := filepath.Join(t.TempDir(), "script")
	if err := os.WriteFile(scriptFile, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("debugfs", "-w", "-f", scriptFile, disk).CombinedOutput(); err != nil {
		t.Fatalf("debugfs write %s: %v: %s", path, err, out)
	}
}

func readGuestFileForTest(t *testing.T, disk, path string) string {
	t.Helper()
	out, err := exec.Command("debugfs", "-R", "cat "+path, disk).CombinedOutput()
	if err != nil {
		t.Fatalf("debugfs read %s: %v: %s", path, err, out)
	}
	return string(out)
}

func TestManagedByControlPlane_SkipsMaybeSyncSSHKeys(t *testing.T) {
	for _, tool := range []string{"truncate", "mkfs.ext4", "debugfs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available: %v", tool, err)
		}
	}

	m, store, stor, _ := testManager(t)
	m.cfg.ManagedByControlPlane = true
	ctx := context.Background()

	// Populate worker's internal SSH pubkey (simulating worker's local disk/key,
	// without master/user keys in worker's DB).
	sshDir := filepath.Join(stor.GetConfig().BaseImagesDir, "ssh")
	if err := os.MkdirAll(sshDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), []byte("ssh-ed25519 WORKERONLY worker@node\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	extDisk := filepath.Join(t.TempDir(), "worker-guest.ext4")
	if out, err := exec.Command("truncate", "-s", "8M", extDisk).CombinedOutput(); err != nil {
		t.Fatalf("truncate: %v: %s", err, out)
	}
	if out, err := exec.Command("mkfs.ext4", "-F", extDisk).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v: %s", err, out)
	}
	writeGuestFileForTest(t, extDisk, "/root/.ssh/authorized_keys", "ssh-ed25519 KEEP_MASTER master@cp\n")

	v := &db.VM{
		ID:         "vm-managed-worker",
		InternalID: "ins_managed_worker",
		Name:       "worker-vm",
		OwnerID:    "usr_a",
		Status:     db.StatusStopped,
		DiskPath:   extDisk,
		IPAddress:  "10.0.0.2",
	}
	if err := store.SaveVM(ctx, v); err != nil {
		t.Fatal(err)
	}

	m.maybeSyncSSHKeys(v)
	time.Sleep(150 * time.Millisecond)

	keys := readGuestFileForTest(t, extDisk, "/root/.ssh/authorized_keys")
	if !strings.Contains(keys, "KEEP_MASTER") {
		t.Fatalf("expected maybeSyncSSHKeys to preserve master/user keys when ManagedByControlPlane is true, got:\n%s", keys)
	}
}

func TestSyncOfflineSSHKeysIfExt4_Behavior(t *testing.T) {
	for _, tool := range []string{"truncate", "mkfs.ext4", "debugfs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available: %v", tool, err)
		}
	}

	m, store, _, _ := testManager(t)
	ctx := context.Background()

	dir := t.TempDir()
	extDisk := filepath.Join(dir, "stopped.ext4")
	if out, err := exec.Command("truncate", "-s", "8M", extDisk).CombinedOutput(); err != nil {
		t.Fatalf("truncate: %v: %s", err, out)
	}
	if out, err := exec.Command("mkfs.ext4", "-F", extDisk).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v: %s", err, out)
	}

	nonExtDisk := filepath.Join(dir, "placeholder.ext4")
	if err := os.WriteFile(nonExtDisk, []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}

	stoppedVM := &db.VM{ID: "vm-off-stopped", InternalID: "ins_off_stopped", Status: db.StatusStopped, DiskPath: extDisk}
	runningVM := &db.VM{ID: "vm-off-running", InternalID: "ins_off_running", Status: db.StatusRunning, DiskPath: extDisk}
	pausedVM := &db.VM{ID: "vm-off-paused", InternalID: "ins_off_paused", Status: db.StatusPaused, DiskPath: extDisk}
	nonExtVM := &db.VM{ID: "vm-off-placeholder", InternalID: "ins_off_placeholder", Status: db.StatusStopped, DiskPath: nonExtDisk}

	for _, v := range []*db.VM{stoppedVM, runningVM, pausedVM, nonExtVM} {
		if err := store.SaveVM(ctx, v); err != nil {
			t.Fatal(err)
		}
	}

	// Running, paused, and non-ext disks must return nil without mutating disk.
	if err := m.SyncOfflineSSHKeysIfExt4(ctx, runningVM.ID, []string{"ssh-ed25519 RUNKEY run@host"}); err != nil {
		t.Fatalf("running skip err: %v", err)
	}
	if err := m.SyncOfflineSSHKeysIfExt4(ctx, pausedVM.ID, []string{"ssh-ed25519 PAUSEKEY pause@host"}); err != nil {
		t.Fatalf("paused skip err: %v", err)
	}
	if err := m.SyncOfflineSSHKeysIfExt4(ctx, nonExtVM.ID, []string{"ssh-ed25519 NOEXT no@host"}); err != nil {
		t.Fatalf("non-ext skip err: %v", err)
	}

	// Stopped ext4 disk receives explicit keys offline.
	if err := m.SyncOfflineSSHKeysIfExt4(ctx, stoppedVM.ID, []string{"ssh-ed25519 MASTERKEY master@cp"}); err != nil {
		t.Fatalf("stopped ext4 offline sync failed: %v", err)
	}
	keys := readGuestFileForTest(t, extDisk, "/root/.ssh/authorized_keys")
	if !strings.Contains(keys, "MASTERKEY") {
		t.Fatalf("expected MASTERKEY in offline synced authorized_keys, got:\n%s", keys)
	}
	if strings.Contains(keys, "RUNKEY") || strings.Contains(keys, "PAUSEKEY") {
		t.Fatalf("running/paused sync calls should not have modified ext4 disk, got:\n%s", keys)
	}
}

func TestEnsureGuestSSHD_ViaVsockAgent(t *testing.T) {
	m, store, _, _ := testManager(t)
	ctx := context.Background()

	dir, err := os.MkdirTemp("/tmp", "ensure-sshd-vsock-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "vsock.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	reqCh := make(chan agent.Request, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				rd := bufio.NewReader(conn)
				line, err := rd.ReadString('\n')
				if err != nil || !strings.HasPrefix(line, "CONNECT ") {
					return
				}
				_, _ = conn.Write([]byte("OK 10000\n"))
				payload, err := rd.ReadBytes('\n')
				if err != nil {
					return
				}
				var req agent.Request
				if err := json.Unmarshal(payload, &req); err != nil {
					return
				}
				select {
				case reqCh <- req:
				default:
				}
				respBytes, _ := json.Marshal(agent.Response{
					Status:   agent.StatusOK,
					ExitCode: 0,
				})
				_, _ = conn.Write(append(respBytes, '\n'))
			}(c)
		}
	}()

	vm := &db.VM{
		ID:         "vm-ensure-sshd",
		InternalID: "ins_ensure_sshd",
		OwnerID:    "default",
		Status:     db.StatusRunning,
		IPAddress:  "172.16.0.9",
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	}
	if err := store.SaveVM(ctx, vm); err != nil {
		t.Fatalf("SaveVM: %v", err)
	}
	m.SetAgentClient(vm.ID, agent.NewClient(sockPath, agent.DefaultVsockPort))

	if err := m.EnsureGuestSSHD(ctx, vm.InternalID); err != nil {
		t.Fatalf("EnsureGuestSSHD failed: %v", err)
	}

	select {
	case req := <-reqCh:
		if req.Action != agent.ActionExec || req.User != "root" {
			t.Fatalf("unexpected agent request: %+v", req)
		}
		if !strings.Contains(req.Command, "/run/sshd") || !strings.Contains(req.Command, "/usr/sbin/sshd </dev/null >/dev/null 2>&1") {
			t.Fatalf("unexpected EnsureGuestSSHD script:\n%s", req.Command)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for vsock agent exec request")
	}
}
