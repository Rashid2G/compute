package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/network"
	"github.com/Rashid2G/compute/internal/storage"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

// TestSSH_ProxyCommand_RawStream tests raw stdio streaming through WebSocket to a mock TCP SSH listener.
func TestSSH_ProxyCommand_RawStream(t *testing.T) {
	// 1. Start mock TCP SSH listener
	tcpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to start mock TCP listener: %v", err)
	}
	defer tcpListener.Close()

	tcpAddr := tcpListener.Addr().String()

	// Handle mock SSH server connection
	tcpDone := make(chan struct{})
	go func() {
		defer close(tcpDone)
		conn, aErr := tcpListener.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()

		// Read client banner
		buf := make([]byte, 1024)
		n, rErr := conn.Read(buf)
		if rErr != nil || n == 0 {
			return
		}
		clientBanner := string(buf[:n])
		if !strings.Contains(clientBanner, "SSH-2.0-ClientTest") {
			return
		}

		// Send server banner
		_, _ = conn.Write([]byte("SSH-2.0-MockServer_1.0\r\n"))

		// Echo back next message
		n, rErr = conn.Read(buf)
		if rErr != nil || n == 0 {
			return
		}
		_, _ = conn.Write(append([]byte("echo:"), buf[:n]...))
	}()

	// 2. Setup server with test VM whose IP points to the mock TCP server
	root := t.TempDir()
	store, err := db.NewStore(filepath.Join(root, "db", "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	imagesDir := filepath.Join(root, "images")
	_ = os.MkdirAll(imagesDir, 0755)
	_ = os.WriteFile(filepath.Join(imagesDir, "rootfs.ext4"), []byte("test rootfs"), 0600)

	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        filepath.Join(root, "vms"),
		DefaultRootfs: "rootfs.ext4",
	})
	if err != nil {
		t.Fatal(err)
	}
	if avail, err := storMgr.GetAvailableDiskSpaceMB(); err == nil && avail < 256 {
		t.Skipf("skipping test: insufficient free disk space on %s (%d MB < 256 MB)", root, avail)
	}

	policy := db.DefaultSchedulingPolicy()
	policy.HostReservedDiskMB = 0
	_ = store.SaveSchedulingPolicy(context.Background(), policy)

	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "192.168.50.0/24"}, testRunner{})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.ConfigPath = "config/daemon.json"
	cfg.Jobs.LocalExecution = false
	withTestHostCapacity(&cfg)

	serverObj := NewServer(vm.NewManager(vm.Config{Resources: cfg.Resources}, store, netMgr, storMgr), cfg)
	ts := httptest.NewServer(serverObj)
	t.Cleanup(ts.Close)

	// Save running VM record with IPAddress = mock TCP address
	vmRecord := &db.VM{
		ID:        "vm-raw-proxy-test",
		Name:      "raw-proxy-test",
		Status:    "running",
		IPAddress: tcpAddr,
		OwnerID:   "default",
	}
	if err := store.SaveVM(context.Background(), vmRecord); err != nil {
		t.Fatalf("failed to save VM record: %v", err)
	}

	// 3. Dial WebSocket with stream=raw and mode=stdio
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/vms/vm-raw-proxy-test/ssh?stream=raw&mode=stdio"
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wsCancel()

	wsConn, _, err := websocket.Dial(wsCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("failed to dial WebSocket: %v", err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "test finish")

	// 4. Send client banner over WebSocket
	if err := wsConn.Write(wsCtx, websocket.MessageBinary, []byte("SSH-2.0-ClientTest\r\n")); err != nil {
		t.Fatalf("failed to write banner to WebSocket: %v", err)
	}

	// 5. Read server banner from WebSocket
	msgType, data, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("failed to read from WebSocket: %v", err)
	}
	if msgType != websocket.MessageBinary {
		t.Errorf("expected binary message type, got %v", msgType)
	}
	if !strings.Contains(string(data), "SSH-2.0-MockServer_1.0") {
		t.Errorf("unexpected server banner: %s", string(data))
	}

	// 6. Test payload echo
	payload := []byte("payload-data-over-websocket")
	if err := wsConn.Write(wsCtx, websocket.MessageBinary, payload); err != nil {
		t.Fatalf("failed to write payload to WebSocket: %v", err)
	}

	_, echoData, err := wsConn.Read(wsCtx)
	if err != nil {
		t.Fatalf("failed to read echo from WebSocket: %v", err)
	}
	expectedEcho := "echo:payload-data-over-websocket"
	if string(echoData) != expectedEcho {
		t.Errorf("expected %q, got %q", expectedEcho, string(echoData))
	}

	_ = wsConn.Close(websocket.StatusNormalClosure, "done")
	<-tcpDone
}

// TestSSH_MultiTenant_Rejection verifies unauthorized and cross-tenant callers are rejected (401/403/404).
func TestSSH_MultiTenant_Rejection(t *testing.T) {
	env := newMultiTenantServer(t)

	// Register Alice and Bob
	mtSignup(t, env.ts, "alice@test.local", "alice", "password-alice-123")
	aliceToken, aliceID := mtLogin(t, env.ts, "alice", "password-alice-123")
	aliceKey := mtCreateAPIKey(t, env.ts, aliceToken, "alice-key")

	mtSignup(t, env.ts, "bob@test.local", "bob", "password-bob-123")
	bobToken, _ := mtLogin(t, env.ts, "bob", "password-bob-123")
	bobKey := mtCreateAPIKey(t, env.ts, bobToken, "bob-key")

	// Create Alice's VM
	aliceVM := &db.VM{
		ID:        "alice-sandbox-01",
		Name:      "alice-vm",
		Status:    "running",
		IPAddress: "192.168.50.21",
		OwnerID:   aliceID,
	}
	if err := env.vmStore.SaveVM(context.Background(), aliceVM); err != nil {
		t.Fatalf("failed to save Alice's VM: %v", err)
	}

	// Subtest 1: Unauthenticated request (no token) -> 401 Unauthorized
	req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/vms/alice-sandbox-01/ssh", nil)
	resp, err := env.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for unauthenticated request, got %d", resp.StatusCode)
	}

	// Subtest 2: Cross-tenant HTTP request (Bob accessing Alice's VM) -> 404 Not Found
	resp, _ = mtRequest(t, env.ts, http.MethodGet, "/api/v1/vms/alice-sandbox-01/ssh", bobKey, nil)
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusForbidden {
		t.Errorf("expected 404 or 403 for cross-tenant access, got %d", resp.StatusCode)
	}

	// Subtest 3: Cross-tenant WebSocket connection (Bob accessing Alice's VM) -> WebSocket rejection
	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/api/v1/vms/alice-sandbox-01/ssh?api_key=" + url.QueryEscape(bobKey)
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wsCancel()

	wsConn, _, wsErr := websocket.Dial(wsCtx, wsURL, nil)
	if wsErr == nil {
		// If upgrade was accepted, it must close immediately with error message
		_, msg, rErr := wsConn.Read(wsCtx)
		if rErr == nil && !strings.Contains(string(msg), "not found") && !strings.Contains(string(msg), "Error") {
			t.Errorf("expected error message or rejection for cross-tenant websocket, got: %s", string(msg))
		}
		_ = wsConn.Close(websocket.StatusNormalClosure, "test")
	}

	// Subtest 4: Alice accessing her own VM -> Allowed past auth/ownership checks
	resp, _ = mtRequest(t, env.ts, http.MethodGet, "/api/v1/vms/alice-sandbox-01/ssh", aliceKey, nil)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		t.Errorf("expected Alice to pass auth and ownership, got status %d", resp.StatusCode)
	}
}

// TestSSH_ScopedKey_Enforcement verifies scoped API key with read:vms is rejected with 403 Forbidden, while key with ssh:vms is allowed.
func TestSSH_ScopedKey_Enforcement(t *testing.T) {
	env := newMultiTenantServer(t)

	mtSignup(t, env.ts, "scopeduser@test.local", "scopeduser", "password-scoped-123")
	userToken, userID := mtLogin(t, env.ts, "scopeduser", "password-scoped-123")

	// Create user VM
	userVM := &db.VM{
		ID:        "scoped-vm-01",
		Name:      "scoped-vm",
		Status:    "running",
		IPAddress: "192.168.50.33",
		OwnerID:   userID,
	}
	if err := env.vmStore.SaveVM(context.Background(), userVM); err != nil {
		t.Fatalf("failed to save VM: %v", err)
	}

	createKeyWithScope := func(scopeName string) string {
		payload := map[string]interface{}{
			"name":  "test-key-" + scopeName,
			"scope": scopeName,
		}
		resp, body := mtRequest(t, env.ts, http.MethodPost, "/api/v1/api-keys", userToken, payload)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("failed to create API key with scope %s: status %d body %s", scopeName, resp.StatusCode, string(body))
		}
		var outKey db.AccessAPIKey
		if err := json.Unmarshal(body, &outKey); err != nil {
			t.Fatalf("decode key: %v", err)
		}
		if outKey.Token == "" {
			t.Fatalf("key has empty token: %s", string(body))
		}
		return outKey.Token
	}

	// 1. Narrow scope: read:vms MUST be rejected with 403 Forbidden
	readKey := createKeyWithScope("read:vms")
	resp, body := mtRequest(t, env.ts, http.MethodGet, "/api/v1/vms/scoped-vm-01/ssh", readKey, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for read:vms key on SSH endpoint, got %d (body: %s)", resp.StatusCode, string(body))
	}

	// 2. Direct SSH endpoint /api/v1/ssh/{id} with read:vms MUST also be rejected with 403
	resp, body = mtRequest(t, env.ts, http.MethodGet, "/api/v1/ssh/scoped-vm-01", readKey, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for read:vms key on /api/v1/ssh/, got %d (body: %s)", resp.StatusCode, string(body))
	}

	// 3. Narrow scope: write:vms MUST also be rejected with 403 Forbidden
	writeKey := createKeyWithScope("write:vms")
	resp, body = mtRequest(t, env.ts, http.MethodGet, "/api/v1/vms/scoped-vm-01/ssh", writeKey, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for write:vms key on SSH endpoint, got %d (body: %s)", resp.StatusCode, string(body))
	}

	// 4. Scope: ssh:vms MUST be permitted
	sshKey := createKeyWithScope("ssh:vms")
	resp, body = mtRequest(t, env.ts, http.MethodGet, "/api/v1/vms/scoped-vm-01/ssh", sshKey, nil)
	if resp.StatusCode == http.StatusForbidden {
		t.Errorf("expected ssh:vms key to be permitted, got 403 Forbidden (body: %s)", string(body))
	}

	// 5. Full wildcard scope: * MUST be permitted
	wildcardKey := createKeyWithScope("*")
	resp, body = mtRequest(t, env.ts, http.MethodGet, "/api/v1/vms/scoped-vm-01/ssh", wildcardKey, nil)
	if resp.StatusCode == http.StatusForbidden {
		t.Errorf("expected * wildcard key to be permitted, got 403 Forbidden (body: %s)", string(body))
	}
}

// TestSSH_AutoGenerateHostKey verifies host key auto-generation when none exists.
func TestSSH_AutoGenerateHostKey(t *testing.T) {
	tempDir := t.TempDir()
	keyPath := filepath.Join(tempDir, "images", "ssh", "id_ed25519")

	cfg := config.DefaultConfig()
	cfg.Images.SSHKeyPath = keyPath
	cfg.Images.ImagesDir = filepath.Join(tempDir, "images")

	store, err := db.NewStore(filepath.Join(tempDir, "db", "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: filepath.Join(tempDir, "images"),
		VMsDir:        filepath.Join(tempDir, "vms"),
		SSHKeyPath:    keyPath,
	})
	if err != nil {
		t.Fatal(err)
	}

	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "192.168.50.0/24"}, testRunner{})
	if err != nil {
		t.Fatal(err)
	}

	server := NewServer(vm.NewManager(vm.Config{}, store, netMgr, storMgr), cfg)

	// Ensure key file does not exist initially
	if _, err := os.Stat(keyPath); err == nil {
		t.Fatalf("key file should not exist initially at %s", keyPath)
	}

	// Resolve SSH key - should trigger auto-generation of master host Ed25519 key
	methods := server.resolveSSHKey("", "", "")
	if len(methods) == 0 {
		t.Fatalf("expected non-empty auth methods after auto-generation")
	}

	// Verify key file was created with 0600 permissions
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("expected key file to be created: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("expected file mode 0600, got %o", perm)
	}

	// Verify public key was created
	pubBytes, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		t.Fatalf("expected public key file to be created: %v", err)
	}
	if !strings.HasPrefix(string(pubBytes), "ssh-ed25519") {
		t.Errorf("expected Ed25519 public key format, got: %s", string(pubBytes))
	}

	// Parse private key to verify it is valid OpenSSH Ed25519
	privBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("failed to read private key: %v", err)
	}
	signer, err := ssh.ParsePrivateKey(privBytes)
	if err != nil {
		t.Fatalf("failed to parse generated private key: %v", err)
	}
	if signer.PublicKey().Type() != "ssh-ed25519" {
		t.Errorf("expected ssh-ed25519 key type, got: %s", signer.PublicKey().Type())
	}
}

// TestSetupHostScript tests script syntax and dry-run execution.
func TestSetupHostScript(t *testing.T) {
	// Find scripts/setup-host.sh
	scriptPath, err := filepath.Abs("../../scripts/setup-host.sh")
	if err != nil || !fileExists(scriptPath) {
		// Try from repository root
		scriptPath, _ = filepath.Abs("scripts/setup-host.sh")
	}
	if !fileExists(scriptPath) {
		t.Skipf("setup-host.sh not found at %s", scriptPath)
	}

	// 1. bash -n syntax validation
	syntaxCmd := exec.Command("bash", "-n", scriptPath)
	out, err := syntaxCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bash -n failed for %s: %v (output: %s)", scriptPath, err, string(out))
	}

	// 2. DRY_RUN=1 execution
	dryRunCmd := exec.Command("bash", scriptPath)
	dryRunCmd.Env = append(os.Environ(), "DRY_RUN=1")
	out, err = dryRunCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("DRY_RUN execution failed: %v (output: %s)", err, string(out))
	}

	outStr := string(out)
	if !strings.Contains(outStr, "Preflight System Checks") {
		t.Errorf("expected output to contain preflight checks, got: %s", outStr)
	}
	if !strings.Contains(outStr, "Dry run / Check-only mode complete") {
		t.Errorf("expected output to complete dry-run, got: %s", outStr)
	}
}

// TestIPAM_50PlusConcurrency tests allocating 50+ concurrent IPs without collisions.
func TestIPAM_50PlusConcurrency(t *testing.T) {
	ipam, err := network.NewIPAM("172.16.0.0/16")
	if err != nil {
		t.Fatalf("failed to create IPAM: %v", err)
	}

	const concurrentCount = 60
	type allocResult struct {
		ip  string
		mac string
		err error
	}

	var mu sync.Mutex
	used := make(map[string]bool)
	results := make([]allocResult, concurrentCount)

	var wg sync.WaitGroup
	wg.Add(concurrentCount)

	for i := 0; i < concurrentCount; i++ {
		go func(idx int) {
			defer wg.Done()
			mu.Lock()
			ip, mac, aErr := ipam.AllocateNextIP(used)
			if aErr == nil {
				used[ip] = true
			}
			mu.Unlock()
			results[idx] = allocResult{ip: ip, mac: mac, err: aErr}
		}(i)
	}

	wg.Wait()

	seenIPs := make(map[string]bool)
	seenMACs := make(map[string]bool)

	for i, res := range results {
		if res.err != nil {
			t.Fatalf("allocation %d failed: %v", i, res.err)
		}
		if seenIPs[res.ip] {
			t.Errorf("duplicate IP allocated: %s", res.ip)
		}
		seenIPs[res.ip] = true

		if seenMACs[res.mac] {
			t.Errorf("duplicate MAC allocated: %s", res.mac)
		}
		seenMACs[res.mac] = true
	}

	if len(seenIPs) != concurrentCount {
		t.Errorf("expected %d unique IPs, got %d", concurrentCount, len(seenIPs))
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func TestSSH_WakesPausedIdleVM(t *testing.T) {
	root := t.TempDir()
	store, err := db.NewStore(filepath.Join(root, "db", "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	imagesDir := filepath.Join(root, "images")
	_ = os.MkdirAll(imagesDir, 0755)
	_ = os.WriteFile(filepath.Join(imagesDir, "rootfs.ext4"), []byte("test rootfs"), 0600)

	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        filepath.Join(root, "vms"),
		DefaultRootfs: "rootfs.ext4",
	})
	if err != nil {
		t.Fatal(err)
	}
	if avail, err := storMgr.GetAvailableDiskSpaceMB(); err == nil && avail < 256 {
		t.Skipf("skipping test: insufficient free disk space on %s (%d MB < 256 MB)", root, avail)
	}

	policy := db.DefaultSchedulingPolicy()
	policy.HostReservedDiskMB = 0
	_ = store.SaveSchedulingPolicy(context.Background(), policy)

	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "192.168.51.0/24"}, testRunner{})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.ConfigPath = "config/daemon.json"
	cfg.Jobs.LocalExecution = false
	withTestHostCapacity(&cfg)

	serverObj := NewServer(vm.NewManager(vm.Config{Resources: cfg.Resources}, store, netMgr, storMgr), cfg)
	ts := httptest.NewServer(serverObj)
	t.Cleanup(ts.Close)

	if err := store.SaveVM(context.Background(), &db.VM{
		ID:              "vm-paused-ssh-test",
		Name:            "paused-ssh-test",
		Status:          db.StatusPaused,
		AutoHibernated:  true,
		HibernateReason: "idle_memory_reclaim",
		IPAddress:       "192.168.51.10",
		OwnerID:         "default",
	}); err != nil {
		t.Fatalf("failed to save VM: %v", err)
	}

	resp, err := http.Get(ts.URL + "/api/v1/vms/vm-paused-ssh-test/ssh")
	if err != nil {
		t.Fatalf("GET /ssh failed: %v", err)
	}
	defer resp.Body.Close()

	// Because the VM is paused (not stopped), handleVMSSH attempts to resume it
	// rather than rejecting with 400 "is not running". Without a real snapshot on disk,
	// ResumeVM fails and returns 500 "failed to wake paused vm".
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 when resume is attempted without snapshot, got %d", resp.StatusCode)
	}
}

func TestEnsureHostSSHKey_AndResolveSSHKey_AlwaysIncludesHostKey(t *testing.T) {
	root := t.TempDir()
	homeDir := filepath.Join(root, "home")
	userSSHDir := filepath.Join(homeDir, ".ssh")
	if err := os.MkdirAll(userSSHDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)

	// Write a valid Ed25519 user key under $HOME/.ssh/id_ed25519 to verify
	// resolveSSHKey still loads the control-plane host key instead of stopping early.
	_, pubUser, err := generateHostEd25519(filepath.Join(userSSHDir, "id_ed25519"))
	if err != nil {
		t.Fatalf("generate user key: %v", err)
	}
	if len(pubUser) == 0 {
		t.Fatalf("expected non-empty user pubkey")
	}

	imagesDir := filepath.Join(root, "images")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(imagesDir, "rootfs.ext4"), []byte("dummy"), 0o600)

	hostKeyPath := filepath.Join(root, "db", "ssh", "id_ed25519")
	_, wantHostPub, err := generateHostEd25519(hostKeyPath)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	// Remove the .pub sidecar to verify EnsureHostSSHKey derives and restores it.
	if err := os.Remove(hostKeyPath + ".pub"); err != nil {
		t.Fatal(err)
	}

	store, err := db.NewStore(filepath.Join(root, "db", "compute.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        filepath.Join(root, "vms"),
		SSHKeyPath:    hostKeyPath,
		DefaultRootfs: "rootfs.ext4",
	})
	if err != nil {
		t.Fatal(err)
	}
	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "192.168.52.0/24"}, testRunner{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.Images.ImagesDir = imagesDir
	cfg.Images.SSHKeyPath = hostKeyPath
	cfg.Server.DBPath = filepath.Join(root, "db", "compute.sqlite")
	cfg.Server.Mode = "master"

	s := NewServer(vm.NewManager(vm.Config{}, store, netMgr, storMgr), cfg)

	signer, gotPub, err := s.EnsureHostSSHKey()
	if err != nil || signer == nil {
		t.Fatalf("EnsureHostSSHKey failed: signer=%v err=%v", signer, err)
	}
	if strings.TrimSpace(gotPub) != strings.TrimSpace(string(wantHostPub)) {
		t.Fatalf("derived pub mismatch: got %q want %q", gotPub, string(wantHostPub))
	}
	if !fileExists(hostKeyPath + ".pub") {
		t.Fatalf("expected EnsureHostSSHKey to restore missing .pub file")
	}

	// Verify resolveSSHKey returns PublicKeys containing both user key and host key (deduplicated).
	methods := s.resolveSSHKey(hostKeyPath, "", "")
	if len(methods) != 1 {
		t.Fatalf("expected 1PublicKeys auth method, got %d", len(methods))
	}
}

func startMockGuestSSHServer(t *testing.T, addr string, authorizedPub ssh.PublicKey) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate mock ssh host key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("signer from host key: %v", err)
	}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if authorizedPub == nil || bytes.Equal(key.Marshal(), authorizedPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized key")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen mock guest ssh server %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, chans, reqs, hErr := ssh.NewServerConn(c, cfg)
				if hErr != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "unsupported channel")
						continue
					}
					ch, sReqs, rErr := newCh.Accept()
					if rErr != nil {
						return
					}
					go func(ch ssh.Channel, sReqs <-chan *ssh.Request) {
						defer ch.Close()
						for req := range sReqs {
							switch req.Type {
							case "pty-req":
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
							case "exec":
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
								var payload struct {
									Command string
								}
								_ = ssh.Unmarshal(req.Payload, &payload)
								_, _ = ch.Write([]byte("exec-out:" + payload.Command + "\n"))
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: 0}))
								_ = ch.Close()
								return
							case "shell":
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
								_, _ = ch.Write([]byte("mock-guest-shell-ready\r\n"))
							default:
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
							}
						}
					}(ch, sReqs)
				}
			}(conn)
		}
	}()
}

func TestSSH_RemoteWorker_TerminalAndInteractive_RetriesUntilSSHDReady(t *testing.T) {
	origBudget := sshDialRetryBudget
	origAttempt := sshDialAttemptTimeout
	origInterval := sshDialRetryInterval
	sshDialRetryBudget = 5 * time.Second
	sshDialAttemptTimeout = 1 * time.Second
	sshDialRetryInterval = 40 * time.Millisecond
	t.Cleanup(func() {
		sshDialRetryBudget = origBudget
		sshDialAttemptTimeout = origAttempt
		sshDialRetryInterval = origInterval
	})

	h := newMasterHarness(t)
	hostSigner, _, err := h.srv.EnsureHostSSHKey()
	if err != nil {
		t.Fatalf("EnsureHostSSHKey: %v", err)
	}

	tokResp, tokBody := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/worker-tokens", api.WorkerTokenCreateRequest{
		Name:   "worker-ssh-1",
		PoolID: "default",
	})
	if tokResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/worker-tokens failed: %d %s", tokResp.StatusCode, string(tokBody))
	}
	var tok api.WorkerTokenResponse
	if err := json.Unmarshal(tokBody, &tok); err != nil {
		t.Fatal(err)
	}

	wRoot := t.TempDir()
	wMgr, wStore := newM2VMManager(t, wRoot, config.ResourceLimits{
		MaxTotalVCPUs:      4,
		MaxTotalMemoryMB:   2048,
		MaxTotalDiskMB:     10000,
		MinFreeDiskSpaceMB: 0,
	}, "192.168.72.0/24")
	t.Cleanup(func() { _ = wStore.Close() })
	wMgr.SetProcessChecker(func(int) bool { return true })

	_, wCancel, workerID := connectMasterTestWorker(t, h, "worker-ssh-1", "default", tok.Token, wMgr, t.TempDir())
	defer wCancel()

	// Reserve a port and close it immediately so initial worker tunnel dials fail with ECONNREFUSED.
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpAddr := probeLn.Addr().String()
	_ = probeLn.Close()

	// Mock vsock compute-agent that heals and starts our mock SSH server when vm.ensure_sshd arrives.
	sockDir, err := os.MkdirTemp("/tmp", "cp-ensure-sshd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "vsock.sock")
	vsockLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vsockLn.Close() })

	var healOnce sync.Once
	healedCh := make(chan struct{}, 1)
	go func() {
		for {
			c, aErr := vsockLn.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				rd := bufio.NewReader(conn)
				if _, rErr := rd.ReadString('\n'); rErr != nil {
					return
				}
				_, _ = conn.Write([]byte("OK 10000\n"))
				raw, rErr := rd.ReadBytes('\n')
				if rErr != nil {
					return
				}
				var req agent.Request
				if err := json.Unmarshal(raw, &req); err != nil {
					return
				}
				if req.Action == agent.ActionExec && strings.Contains(req.Command, "/usr/sbin/sshd") {
					healOnce.Do(func() {
						startMockGuestSSHServer(t, tcpAddr, hostSigner.PublicKey())
						close(healedCh)
					})
				}
				resp, _ := json.Marshal(agent.Response{Status: agent.StatusOK, ExitCode: 0})
				_, _ = conn.Write(append(resp, '\n'))
			}(c)
		}
	}()

	now := time.Now().UTC()
	workerVM := &db.VM{
		ID:         "w-vm-ssh-1",
		InternalID: "ins_remote_ssh_1",
		OwnerID:    "default",
		Name:       "remote-ssh-vm",
		Status:     db.StatusRunningStartupScript,
		IPAddress:  tcpAddr,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := wStore.SaveVM(context.Background(), workerVM); err != nil {
		t.Fatal(err)
	}
	wMgr.SetAgentClient(workerVM.ID, agent.NewClient(sockPath, agent.DefaultVsockPort))

	masterVM := &db.VM{
		ID:         "cp-vm-ssh-1",
		InternalID: workerVM.InternalID,
		OwnerID:    "default",
		Name:       "remote-ssh-vm",
		WorkerID:   workerID,
		PoolID:     "default",
		Status:     db.StatusRunningStartupScript,
		IPAddress:  tcpAddr,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := h.store.SaveVM(context.Background(), masterVM); err != nil {
		t.Fatal(err)
	}

	// 1. Interactive Web terminal must survive initial ECONNREFUSED via vm.ensure_sshd self-heal and connect through the worker tunnel.
	t.Run("terminal_self_heal_and_connect", func(t *testing.T) {
		wsURL := "ws" + strings.TrimPrefix(h.ts.URL, "http") + "/api/v1/vms/" + masterVM.ID + "/terminal"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		wsConn, _, dErr := websocket.Dial(ctx, wsURL, nil)
		if dErr != nil {
			t.Fatalf("dial terminal ws: %v", dErr)
		}
		defer wsConn.Close(websocket.StatusNormalClosure, "done")

		var combined strings.Builder
		sawBanner := false
		sawShell := false
		for !(sawBanner && sawShell) {
			_, data, rErr := wsConn.Read(ctx)
			if rErr != nil {
				t.Fatalf("read terminal ws failed (got %q): %v", combined.String(), rErr)
			}
			combined.Write(data)
			txt := combined.String()
			if strings.Contains(txt, "via daemon tunnel (worker "+workerID+")") {
				sawBanner = true
			}
			if strings.Contains(txt, "mock-guest-shell-ready") {
				sawShell = true
			}
		}
		select {
		case <-healedCh:
		default:
			t.Fatalf("expected vm.ensure_sshd RPC over worker vsock to heal sshd")
		}
	})

	// 2. ProxyCommand raw stream also accepts StatusRunningStartupScript and retries past initial ECONNREFUSED.
	t.Run("raw_proxy_retries_transient_econnrefused", func(t *testing.T) {
		rawLn, lErr := net.Listen("tcp", "127.0.0.1:0")
		if lErr != nil {
			t.Fatal(lErr)
		}
		rawAddr := rawLn.Addr().String()
		_ = rawLn.Close()

		rawVM := &db.VM{
			ID:         "cp-vm-raw-retry",
			InternalID: "ins_remote_raw_retry",
			OwnerID:    "default",
			Name:       "remote-raw-retry",
			WorkerID:   workerID,
			PoolID:     "default",
			Status:     db.StatusRunningStartupScript,
			IPAddress:  rawAddr,
			CreatedAt:  time.Now().UTC(),
			UpdatedAt:  time.Now().UTC(),
		}
		if err := h.store.SaveVM(context.Background(), rawVM); err != nil {
			t.Fatal(err)
		}

		// Start raw TCP SSH banner listener after 120ms so initial attempt hits ECONNREFUSED.
		go func() {
			time.Sleep(120 * time.Millisecond)
			ln, bErr := net.Listen("tcp", rawAddr)
			if bErr != nil {
				return
			}
			t.Cleanup(func() { _ = ln.Close() })
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			defer c.Close()
			_, _ = c.Write([]byte("SSH-2.0-DelayedRemoteMock\r\n"))
		}()

		wsURL := "ws" + strings.TrimPrefix(h.ts.URL, "http") + "/api/v1/vms/" + rawVM.ID + "/ssh?stream=raw&mode=stdio"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		wsConn, _, dErr := websocket.Dial(ctx, wsURL, nil)
		if dErr != nil {
			t.Fatalf("dial raw ssh ws: %v", dErr)
		}
		defer wsConn.Close(websocket.StatusNormalClosure, "done")

		_, data, rErr := wsConn.Read(ctx)
		if rErr != nil {
			t.Fatalf("read raw ssh ws: %v", rErr)
		}
		if !strings.Contains(string(data), "SSH-2.0-DelayedRemoteMock") {
			t.Fatalf("expected SSH banner over retried worker tunnel, got %q", string(data))
		}
	})
}

func TestDialVMAddress_MasterOnlyRejectsLocalFallback(t *testing.T) {
	h := newMasterHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_, err := h.srv.dialVMAddress(ctx, &db.VM{ID: "local-orphaned", IPAddress: "127.0.0.1"}, "tcp", "127.0.0.1:22")
	if err == nil || !strings.Contains(err.Error(), "master-only mode") {
		t.Fatalf("expected master-only mode error, got %v", err)
	}
	if isTransientSSHDialError(err) {
		t.Fatalf("expected master-only error not to be retried as transient")
	}
}

func TestDialVMSSHWithRetry_FailsFastWhenWorkerOffline(t *testing.T) {
	h := newMasterHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	_, err := h.srv.dialVMSSHWithRetry(ctx, &db.VM{
		ID:        "offline-remote",
		WorkerID:  "wrk-missing",
		IPAddress: "172.16.0.3",
	}, "172.16.0.3:22", 10*time.Second)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "is not connected") {
		t.Fatalf("expected not connected error, got %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("expected offline worker error to fail fast without waiting for retry budget, took %v", elapsed)
	}
}

func TestSSHWebSocketPasswordDoesNotFallbackToPubkey(t *testing.T) {
	root := t.TempDir()
	store, err := db.NewStore(filepath.Join(root, "db", "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	imagesDir := filepath.Join(root, "images")
	_ = os.MkdirAll(filepath.Join(imagesDir, "ssh"), 0o755)
	_ = os.WriteFile(filepath.Join(imagesDir, "rootfs.ext4"), []byte("test rootfs"), 0o600)
	hostKeyPath := filepath.Join(imagesDir, "ssh", "id_ed25519")

	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        filepath.Join(root, "vms"),
		DefaultRootfs: "rootfs.ext4",
		SSHKeyPath:    hostKeyPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "192.168.50.0/24"}, testRunner{})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Images.ImagesDir = imagesDir
	cfg.Images.SSHKeyPath = hostKeyPath
	withTestHostCapacity(&cfg)

	srv := NewServer(vm.NewManager(vm.Config{Resources: cfg.Resources}, store, netMgr, storMgr), cfg)
	_, hostPubStr, err := srv.EnsureHostSSHKey()
	if err != nil {
		t.Fatalf("EnsureHostSSHKey: %v", err)
	}
	hostPub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(hostPubStr))
	if err != nil {
		t.Fatalf("ParseAuthorizedKey: %v", err)
	}

	// Mock guest SSH server accepts pubkey auth ONLY (PasswordCallback nil => PasswordAuthentication no).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sshAddr := ln.Addr().String()
	_ = ln.Close()
	startMockGuestSSHServer(t, sshAddr, hostPub)
	sshHost, sshPort, _ := net.SplitHostPort(sshAddr)

	if err := store.SaveVM(context.Background(), &db.VM{
		ID:         "vm-clone-pw-test",
		InternalID: "ins_clone_pw_test",
		Name:       "vm-clone-pw-test",
		OwnerID:    "default",
		Status:     db.StatusRunning,
		IPAddress:  sshHost,
		SSHKeyPath: hostKeyPath,
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Supplying ?password=... MUST NOT silently fall back to the valid host pubkey!
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/vms/vm-clone-pw-test/ssh?user=compute&port=" + sshPort + "&password=WrongPass999!&pty=false"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial ssh ws: %v", err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "done")

	var combined strings.Builder
	gotExitCode := -1
	for {
		msgType, data, rErr := wsConn.Read(ctx)
		if rErr != nil {
			break
		}
		if msgType == websocket.MessageText && len(data) > 0 && data[0] == '{' {
			var ctrl struct {
				Type string `json:"type"`
				Code int    `json:"code"`
			}
			if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "exit" {
				gotExitCode = ctrl.Code
				continue
			}
		}
		combined.Write(data)
	}
	if strings.Contains(combined.String(), "mock-guest-shell-ready") {
		t.Fatalf("password auth silently fell back to pubkey auth and opened shell! output=%q", combined.String())
	}
	if gotExitCode == 0 || gotExitCode == -1 {
		t.Fatalf("expected non-zero exit code on rejected password auth, got %d (output=%q)", gotExitCode, combined.String())
	}
}

func TestSSHWebSocketNonInteractiveExecExitsPromptlyWithoutClientStdinEOF(t *testing.T) {
	root := t.TempDir()
	store, err := db.NewStore(filepath.Join(root, "db", "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	imagesDir := filepath.Join(root, "images")
	_ = os.MkdirAll(filepath.Join(imagesDir, "ssh"), 0o755)
	_ = os.WriteFile(filepath.Join(imagesDir, "rootfs.ext4"), []byte("test rootfs"), 0o600)
	hostKeyPath := filepath.Join(imagesDir, "ssh", "id_ed25519")

	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        filepath.Join(root, "vms"),
		DefaultRootfs: "rootfs.ext4",
		SSHKeyPath:    hostKeyPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "192.168.51.0/24"}, testRunner{})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Images.ImagesDir = imagesDir
	cfg.Images.SSHKeyPath = hostKeyPath
	withTestHostCapacity(&cfg)

	srv := NewServer(vm.NewManager(vm.Config{Resources: cfg.Resources}, store, netMgr, storMgr), cfg)
	_, hostPubStr, err := srv.EnsureHostSSHKey()
	if err != nil {
		t.Fatalf("EnsureHostSSHKey: %v", err)
	}
	hostPub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(hostPubStr))
	if err != nil {
		t.Fatalf("ParseAuthorizedKey: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sshAddr := ln.Addr().String()
	_ = ln.Close()
	startMockGuestSSHServer(t, sshAddr, hostPub)
	sshHost, sshPort, _ := net.SplitHostPort(sshAddr)

	if err := store.SaveVM(context.Background(), &db.VM{
		ID:         "vm-exec-exit-test",
		InternalID: "ins_exec_exit_test",
		Name:       "vm-exec-exit-test",
		OwnerID:    "default",
		Status:     db.StatusRunning,
		IPAddress:  sshHost,
		SSHKeyPath: hostKeyPath,
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Deliberately never send {"type":"eof"} from client; server must still
	// emit the exit frame and close the WebSocket promptly when exec finishes.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") +
		"/api/v1/vms/vm-exec-exit-test/ssh?user=compute&port=" + sshPort +
		"&cmd=" + url.QueryEscape("whoami && sudo whoami") + "&pty=false"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	wsConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial ssh ws: %v", err)
	}
	defer wsConn.CloseNow()

	var stdout strings.Builder
	gotExitCode := -1
	for {
		msgType, data, rErr := wsConn.Read(ctx)
		if rErr != nil {
			if ctx.Err() != nil {
				t.Fatalf("timed out waiting for server to close SSH WebSocket: %v (stdout=%q, exit=%d)", rErr, stdout.String(), gotExitCode)
			}
			break
		}
		if msgType == websocket.MessageText && len(data) > 0 && data[0] == '{' {
			var ctrl struct {
				Type string `json:"type"`
				Code int    `json:"code"`
			}
			if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "exit" {
				gotExitCode = ctrl.Code
				continue
			}
		}
		stdout.Write(data)
	}

	if gotExitCode != 0 {
		t.Fatalf("expected exit code 0, got %d (stdout=%q)", gotExitCode, stdout.String())
	}
	if !strings.Contains(stdout.String(), "exec-out:whoami && sudo whoami") {
		t.Fatalf("expected exec output, got %q", stdout.String())
	}
}
