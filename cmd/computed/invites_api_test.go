package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/worker"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
)

func newInvitesTestServer(t *testing.T) (*Server, *db.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := db.NewStore(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.DefaultConfig()
	cfg.Server.Mode = config.ModeMaster
	cfg.Server.DBPath = filepath.Join(dir, "state.db")
	cfg.Server.PublicURL = "https://compute.example.test"
	return NewMasterServer(st, cfg), st
}

func TestNodeInvites_CreateOnceAndNeverLeakOnGet(t *testing.T) {
	srv, st := newInvitesTestServer(t)

	body, _ := json.Marshal(api.NodeInviteCreateRequest{
		Name:             "edge-01",
		PoolID:           "default",
		Labels:           map[string]string{"region": "us-east"},
		Runtimes:         []string{"podman", "qemu"},
		ExpiresInSeconds: 600,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/invites", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.handleNodeInvites(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/nodes/invites status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", cc)
	}

	var created api.NodeInviteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created invite: %v", err)
	}
	if !strings.HasPrefix(created.Token, "cmpj_") {
		t.Fatalf("expected cmpj_ token prefix, got %q", created.Token)
	}
	if created.TokenPrefix != created.Token[:13]+"..." {
		t.Fatalf("unexpected token_prefix: got %q want %q", created.TokenPrefix, created.Token[:13]+"...")
	}
	if !strings.Contains(created.InstallCommand, `COMPUTE_JOIN_TOKEN="`+created.Token+`"`) {
		t.Fatalf("install command must pass token via COMPUTE_JOIN_TOKEN env var: %s", created.InstallCommand)
	}
	if strings.Contains(created.InstallCommand, "install.sh?") || strings.Contains(created.InstallCommand, "-k") || strings.Contains(created.InstallCommand, "--insecure") {
		t.Fatalf("install command contains forbidden URL token or insecure curl flag: %s", created.InstallCommand)
	}
	if !strings.Contains(created.InstallCommand, "--pool 'default'") || !strings.Contains(created.InstallCommand, "--runtimes 'podman,qemu'") {
		t.Fatalf("install command missing expected flags: %s", created.InstallCommand)
	}

	// Verify DB stores ONLY the hash, never raw token.
	stored, err := st.GetNodeInvite(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("GetNodeInvite: %v", err)
	}
	if stored.TokenHash == created.Token || stored.TokenHash != db.HashNodeSecret(created.Token) {
		t.Fatalf("expected hashed token in DB, got %q", stored.TokenHash)
	}

	// GET must NEVER return raw token, hash, or install command.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/nodes/invites", nil)
	getRec := httptest.NewRecorder()
	srv.handleNodeInvites(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/nodes/invites status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	if cc := getRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on GET, got %q", cc)
	}
	rawGet := getRec.Body.String()
	if strings.Contains(rawGet, created.Token) || strings.Contains(rawGet, stored.TokenHash) {
		t.Fatalf("GET /api/v1/nodes/invites leaked raw token or hash: %s", rawGet)
	}
	var listed []api.NodeInviteResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed) != 1 || listed[0].Token != "" || listed[0].InstallCommand != "" {
		t.Fatalf("unexpected listed invites: %+v", listed)
	}
}

func TestNodeInvites_ValidationBounds(t *testing.T) {
	srv, _ := newInvitesTestServer(t)

	cases := []struct {
		name string
		req  api.NodeInviteCreateRequest
	}{
		{"too_short_expiry", api.NodeInviteCreateRequest{ExpiresInSeconds: 30}},
		{"too_long_expiry", api.NodeInviteCreateRequest{ExpiresInSeconds: 31 * 24 * 3600}},
		{"negative_max_uses", api.NodeInviteCreateRequest{MaxUses: -1}},
		{"non_reusable_multi_use", api.NodeInviteCreateRequest{Reusable: false, MaxUses: 5}},
		{"bad_pool_id", api.NodeInviteCreateRequest{PoolID: "bad;rm -rf /"}},
		{"bad_runtime", api.NodeInviteCreateRequest{Runtimes: []string{"bad runtime!"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := json.Marshal(tc.req)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/invites", bytes.NewReader(b))
			rec := httptest.NewRecorder()
			srv.handleNodeInvites(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d body=%s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestNodeJoin_SingleUseReusableExpiryRevokedAndRateLimit(t *testing.T) {
	srv, st := newInvitesTestServer(t)
	ctx := context.Background()

	createInvite := func(reqBody api.NodeInviteCreateRequest) api.NodeInviteResponse {
		t.Helper()
		b, _ := json.Marshal(reqBody)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/invites", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		srv.handleNodeInvites(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create invite failed: %d %s", rec.Code, rec.Body.String())
		}
		var out api.NodeInviteResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode invite: %v", err)
		}
		return out
	}

	doJoin := func(remoteAddr string, reqBody api.NodeJoinRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(reqBody)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", bytes.NewReader(b))
		req.RemoteAddr = remoteAddr
		rec := httptest.NewRecorder()
		srv.handleNodeJoin(rec, req)
		return rec
	}

	// 1. Single-use invite succeeds once, fails on second use.
	single := createInvite(api.NodeInviteCreateRequest{Name: "worker-1", PoolID: "default", Runtimes: []string{"podman"}})
	rec1 := doJoin("203.0.113.10:12345", api.NodeJoinRequest{
		Token:        single.Token,
		Name:         "worker-1",
		Arch:         "amd64",
		AgentVersion: "2.0.0",
		Runtimes: map[string]api.RuntimeCapability{
			"podman": {Kind: "podman", Available: true, Version: "5.0.0"},
		},
		WGPublicKey: "wgpub-test-key",
		WGEndpoint:  "203.0.113.10:51820",
	})
	if rec1.Code != http.StatusCreated {
		t.Fatalf("first join failed: status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if cc := rec1.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on join, got %q", cc)
	}
	var joined api.NodeJoinResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &joined); err != nil {
		t.Fatalf("decode join response: %v", err)
	}
	if !strings.HasPrefix(joined.Credential, "cmpn_") {
		t.Fatalf("expected cmpn_ credential, got %q", joined.Credential)
	}
	if joined.WSURL != "wss://compute.example.test/api/v1/worker/connect" {
		t.Fatalf("unexpected ws_url: %q", joined.WSURL)
	}
	// Stored hashed only.
	verifiedNode, err := st.VerifyNodeCredential(ctx, joined.Credential)
	if err != nil || verifiedNode == nil || verifiedNode.ID != joined.NodeID {
		t.Fatalf("VerifyNodeCredential failed: node=%v err=%v", verifiedNode, err)
	}
	if verifiedNode.CredentialHash == joined.Credential || verifiedNode.CredentialHash != db.HashNodeSecret(joined.Credential) {
		t.Fatalf("credential must be stored hashed only")
	}

	// Second attempt on single-use invite -> 401.
	rec2 := doJoin("203.0.113.11:12345", api.NodeJoinRequest{Token: single.Token, Name: "worker-dup"})
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on reused single-use invite, got %d body=%s", rec2.Code, rec2.Body.String())
	}

	// 2. Reusable invite with max_uses=2.
	reusable := createInvite(api.NodeInviteCreateRequest{PoolID: "default", Reusable: true, MaxUses: 2})
	if r := doJoin("203.0.113.20:1000", api.NodeJoinRequest{Token: reusable.Token, Name: "r-1"}); r.Code != http.StatusCreated {
		t.Fatalf("reusable use 1 expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := doJoin("203.0.113.21:1000", api.NodeJoinRequest{Token: reusable.Token, Name: "r-2"}); r.Code != http.StatusCreated {
		t.Fatalf("reusable use 2 expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := doJoin("203.0.113.22:1000", api.NodeJoinRequest{Token: reusable.Token, Name: "r-3"}); r.Code != http.StatusUnauthorized {
		t.Fatalf("reusable use 3 expected 401, got %d %s", r.Code, r.Body.String())
	}

	// 3. Revoked invite rejected with 401.
	revokedInv := createInvite(api.NodeInviteCreateRequest{PoolID: "default"})
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/nodes/invites/"+revokedInv.ID, nil)
	delRec := httptest.NewRecorder()
	srv.handleNodeInviteActions(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE invite failed: %d %s", delRec.Code, delRec.Body.String())
	}
	if r := doJoin("203.0.113.30:1000", api.NodeJoinRequest{Token: revokedInv.Token}); r.Code != http.StatusUnauthorized {
		t.Fatalf("revoked invite expected 401, got %d %s", r.Code, r.Body.String())
	}

	// 4. Expired invite rejected with 401.
	expToken, err := generateNodeSecret(nodeInviteTokenPrefix)
	if err != nil {
		t.Fatalf("generateNodeSecret: %v", err)
	}
	now := time.Now().UTC()
	if err := st.CreateNodeInvite(ctx, &db.NodeInvite{
		ID:          "inv_expired_test",
		TokenHash:   db.HashNodeSecret(expToken),
		TokenPrefix: expToken[:13] + "...",
		PoolID:      "default",
		LabelsJSON:  "{}",
		MaxUses:     1,
		ExpiresAt:   now.Add(-5 * time.Minute),
		CreatedAt:   now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateNodeInvite expired: %v", err)
	}
	if r := doJoin("203.0.113.40:1000", api.NodeJoinRequest{Token: expToken}); r.Code != http.StatusUnauthorized {
		t.Fatalf("expired invite expected 401, got %d %s", r.Code, r.Body.String())
	}

	// 5. Revoking a joined worker rejects future credential verification.
	revNodeReq := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/"+joined.NodeID+"/revoke", nil)
	revNodeRec := httptest.NewRecorder()
	srv.handleNodeRevoke(revNodeRec, revNodeReq, joined.NodeID)
	if revNodeRec.Code != http.StatusOK {
		t.Fatalf("revoke node failed: %d %s", revNodeRec.Code, revNodeRec.Body.String())
	}
	if _, err := st.VerifyNodeCredential(ctx, joined.Credential); err == nil {
		t.Fatalf("expected revoked node credential verification to fail")
	}

	// 6. Per-IP brute-force rate limiting returns 429 with Retry-After.
	attackerIP := "198.51.100.77:5555"
	got429 := false
	for i := 0; i < nodeJoinRateBurst+3; i++ {
		r := doJoin(attackerIP, api.NodeJoinRequest{Token: "cmpj_invalid"})
		if r.Code == http.StatusTooManyRequests {
			if r.Header().Get("Retry-After") == "" {
				t.Fatalf("expected Retry-After header on 429")
			}
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatalf("expected per-IP brute-force rate limiter to return 429")
	}
}

func TestJoinInstallScript_HardeningAndPOSIXSyntax(t *testing.T) {
	srv, _ := newInvitesTestServer(t)

	// Reject token in query string.
	badReq := httptest.NewRequest(http.MethodGet, "/join/install.sh?token=cmpj_secret", nil)
	badRec := httptest.NewRecorder()
	srv.handleJoinInstallScript(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when token is passed in URL, got %d", badRec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/join/install.sh", nil)
	rec := httptest.NewRecorder()
	srv.handleJoinInstallScript(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /join/install.sh status=%d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", cc)
	}
	script := rec.Body.String()
	for _, required := range []string{
		"#!/bin/sh",
		"COMPUTE_JOIN_TOKEN",
		"--cacert",
		"--pin-sha256",
		"--home",
		"/opt/compute-worker",
		"manifest.json",
		"compute-worker.prev",
		"amd64",
		"arm64",
		"sha256sum",
		"compute-worker.service",
		"WorkingDirectory=",
		"EnvironmentFile=-",
		"KillMode=process",
		"--runtimes",
		"journalctl -u compute-worker",
		"/releases?per_page=1",
	} {
		if !strings.Contains(script, required) {
			t.Fatalf("install script missing %q", required)
		}
	}
	for _, forbidden := range []string{"curl -k", "--insecure", "apt-get install", "dnf install", "pacman -Sy"} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("install script contains forbidden %q", forbidden)
		}
	}

	// Verify GET /join/uninstall.sh serves a valid POSIX rollback script.
	uReq := httptest.NewRequest(http.MethodGet, "/join/uninstall.sh", nil)
	uRec := httptest.NewRecorder()
	srv.handleJoinUninstallScript(uRec, uReq)
	if uRec.Code != http.StatusOK {
		t.Fatalf("GET /join/uninstall.sh status=%d", uRec.Code)
	}
	uScript := uRec.Body.String()
	for _, required := range []string{"#!/bin/sh", "/opt/compute-worker", "uninstall", "--keep-data", "--yes"} {
		if !strings.Contains(uScript, required) {
			t.Fatalf("uninstall script missing %q", required)
		}
	}
	uTmp := filepath.Join(t.TempDir(), "uninstall.sh")
	if err := os.WriteFile(uTmp, []byte(uScript), 0700); err != nil {
		t.Fatalf("write temp uninstall script: %v", err)
	}
	if shPath, err := exec.LookPath("sh"); err == nil {
		if out, err := exec.Command(shPath, "-n", uTmp).CombinedOutput(); err != nil {
			t.Fatalf("uninstall.sh failed POSIX sh -n check: %v: %s", err, string(out))
		}
	}

	// Verify valid POSIX shell syntax with sh -n and bash -n when available.
	tmp := filepath.Join(t.TempDir(), "install.sh")
	if err := os.WriteFile(tmp, []byte(script), 0700); err != nil {
		t.Fatalf("write temp script: %v", err)
	}
	if shPath, err := exec.LookPath("sh"); err == nil {
		if out, err := exec.Command(shPath, "-n", tmp).CombinedOutput(); err != nil {
			t.Fatalf("install.sh failed POSIX sh -n check: %v: %s", err, string(out))
		}
	}
	if bashPath, err := exec.LookPath("bash"); err == nil {
		if out, err := exec.Command(bashPath, "-n", tmp).CombinedOutput(); err != nil {
			t.Fatalf("install.sh failed bash -n check: %v: %s", err, string(out))
		}
	}
}

func TestJoinInstallScript_RollbackOnJoinFailure(t *testing.T) {
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}

	srv, _ := newInvitesTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/join/install.sh", nil)
	rec := httptest.NewRecorder()
	srv.handleJoinInstallScript(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /join/install.sh status=%d", rec.Code)
	}

	tmpDir := t.TempDir()
	symlinkBin := filepath.Join(tmpDir, "bin", "compute-worker")
	script := strings.ReplaceAll(rec.Body.String(), `SYMLINK_BIN="/usr/local/bin/compute-worker"`, `SYMLINK_BIN="`+symlinkBin+`"`)
	scriptPath := filepath.Join(tmpDir, "install.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0700); err != nil {
		t.Fatalf("write install script: %v", err)
	}

	// Serve a stub compute-worker binary that fails during `join`.
	fakeBin := []byte("#!/bin/sh\necho 'error: invalid join token' >&2\nexit 1\n")
	sum := sha256.Sum256(fakeBin)
	sumLine := hex.EncodeToString(sum[:]) + "  compute-worker\n"
	binName := fmt.Sprintf("compute-worker-%s-%s", runtime.GOOS, runtime.GOARCH)
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/" + binName:
			_, _ = w.Write(fakeBin)
		case "/downloads/" + binName + ".sha256":
			_, _ = w.Write([]byte(sumLine))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mirror.Close()

	// Case 1: Fresh WORKER_HOME -> must be cleaned up along with SYMLINK_BIN on join failure.
	freshHome := filepath.Join(tmpDir, "fresh-worker")
	cmd := exec.Command(shPath, scriptPath, "--control-plane", mirror.URL, "--home", freshHome, "--name", "bogus")
	cmd.Env = append(os.Environ(), "COMPUTE_JOIN_TOKEN=bogus")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected install.sh to fail when join fails, output:\n%s", string(out))
	}
	if _, statErr := os.Stat(freshHome); !os.IsNotExist(statErr) {
		t.Fatalf("expected fresh WORKER_HOME %s to be removed on failed join, statErr=%v output:\n%s", freshHome, statErr, string(out))
	}
	if _, statErr := os.Lstat(symlinkBin); !os.IsNotExist(statErr) {
		t.Fatalf("expected symlink %s to be removed on failed join, statErr=%v output:\n%s", symlinkBin, statErr, string(out))
	}

	// Case 2: Pre-existing WORKER_HOME -> must NOT be deleted on failed join.
	existingHome := filepath.Join(tmpDir, "existing-worker")
	if err := os.MkdirAll(existingHome, 0755); err != nil {
		t.Fatalf("mkdir existing home: %v", err)
	}
	sentinel := filepath.Join(existingHome, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	cmd2 := exec.Command(shPath, scriptPath, "--control-plane", mirror.URL, "--home", existingHome, "--name", "bogus")
	cmd2.Env = append(os.Environ(), "COMPUTE_JOIN_TOKEN=bogus")
	out2, err2 := cmd2.CombinedOutput()
	if err2 == nil {
		t.Fatalf("expected install.sh to fail on existing home when join fails, output:\n%s", string(out2))
	}
	if _, statErr := os.Stat(sentinel); statErr != nil {
		t.Fatalf("expected pre-existing WORKER_HOME sentinel to be preserved, statErr=%v output:\n%s", statErr, string(out2))
	}
}

func TestWorkerDownloads_AllowlistAndNoTraversal(t *testing.T) {
	srv, _ := newInvitesTestServer(t)
	dlDir := srv.downloadsDir()
	if err := os.MkdirAll(dlDir, 0755); err != nil {
		t.Fatalf("mkdir downloads: %v", err)
	}
	validBin := "compute-worker-linux-amd64"
	if err := os.WriteFile(filepath.Join(dlDir, validBin), []byte("fake-binary"), 0755); err != nil {
		t.Fatalf("write valid binary: %v", err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(dlDir), "secret.txt"), []byte("top-secret"), 0600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}

	// Valid allowlisted file.
	okReq := httptest.NewRequest(http.MethodGet, "/downloads/"+validBin, nil)
	okRec := httptest.NewRecorder()
	srv.handleWorkerDownloads(okRec, okReq)
	if okRec.Code != http.StatusOK || okRec.Body.String() != "fake-binary" {
		t.Fatalf("valid download failed: status=%d body=%q", okRec.Code, okRec.Body.String())
	}

	// Path traversal and non-allowlisted filenames rejected.
	for _, path := range []string{
		"/downloads/../secret.txt",
		"/downloads/..%2fsecret.txt",
		"/downloads/compute-worker-windows-amd64.exe",
		"/downloads/not-allowed.bin",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.handleWorkerDownloads(rec, req)
		if rec.Code == http.StatusOK {
			t.Fatalf("expected non-200 for %q, got 200 body=%q", path, rec.Body.String())
		}
	}
}

func TestBuildNodeJoinedFrame_ExcludesCredentialHash(t *testing.T) {
	node := &db.WorkerNode{
		ID:              "nod_abc",
		Name:            "edge-node",
		PoolID:          "default",
		Status:          "joining",
		TotalVCPUs:      8,
		TotalMemMB:      16384,
		TotalDiskMB:     102400,
		CredentialHash:  "secret-hash-must-not-leak",
		ProtocolVersion: 2,
	}
	raw, err := buildNodeJoinedFrame(node, map[string]api.RuntimeCapability{
		"podman": {Kind: "podman", Available: true},
	}, "inv_frame_123")
	if err != nil {
		t.Fatalf("buildNodeJoinedFrame: %v", err)
	}
	if strings.Contains(string(raw), "secret-hash-must-not-leak") {
		t.Fatalf("node.joined frame leaked credential hash: %s", string(raw))
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal frame: %v", err)
	}
	if parsed["type"] != "node.joined" || parsed["invite_id"] != "inv_frame_123" {
		t.Fatalf("unexpected frame envelope: %+v", parsed)
	}
	if parsed["total_vcpus"] != float64(8) || parsed["total_mem_mb"] != float64(16384) || parsed["total_disk_mb"] != float64(102400) {
		t.Fatalf("missing top-level hardware specs: %+v", parsed)
	}
	nodeObj, _ := parsed["node"].(map[string]any)
	if nodeObj["total_vcpus"] != float64(8) || nodeObj["total_mem_mb"] != float64(16384) || nodeObj["total_disk_mb"] != float64(102400) {
		t.Fatalf("missing nested node hardware specs: %+v", nodeObj)
	}
}

func TestEndToEndNodeInviteJoinConnectAndRevoke(t *testing.T) {
	srv, _ := newInvitesTestServer(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Create invite via HTTP route
	invBody, _ := json.Marshal(api.NodeInviteCreateRequest{
		Name:     "vps-podman-01",
		PoolID:   "default",
		Runtimes: []string{"podman"},
	})
	resp, err := http.Post(ts.URL+"/api/v1/nodes/invites", "application/json", bytes.NewReader(invBody))
	if err != nil {
		t.Fatalf("POST /api/v1/nodes/invites: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.StatusCode)
	}
	var inv api.NodeInviteResponse
	if err := json.NewDecoder(resp.Body).Decode(&inv); err != nil {
		t.Fatalf("decode invite: %v", err)
	}
	if inv.Token == "" {
		t.Fatalf("expected one-time raw token on create")
	}

	// 2. Open /api/v1/ws subscriber to verify live node.joined event
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	subCtx, subCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer subCancel()
	wsConn, _, err := websocket.Dial(subCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial /api/v1/ws: %v", err)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "")
	// Drain initial snapshot frame
	if _, _, err := wsConn.Read(subCtx); err != nil {
		t.Fatalf("read initial snapshot: %v", err)
	}

	// 3. Join using worker.JoinCluster (exchanges join token for per-node bearer credential)
	creds, err := worker.JoinCluster(subCtx, worker.JoinOptions{
		ControlPlaneURL: ts.URL,
		JoinToken:       inv.Token,
		Name:            "vps-podman-01",
	})
	if err != nil {
		t.Fatalf("JoinCluster: %v", err)
	}
	if !strings.HasPrefix(creds.Credential, "cmpn_") {
		t.Fatalf("expected cmpn_ bearer credential, got %q", creds.Credential)
	}

	// Verify live node.joined frame arrives on /api/v1/ws
	gotJoined := false
	for i := 0; i < 6 && !gotJoined; i++ {
		_, msg, rErr := wsConn.Read(subCtx)
		if rErr != nil {
			t.Fatalf("read ws event: %v", rErr)
		}
		var env map[string]any
		if json.Unmarshal(msg, &env) == nil && env["type"] == "node.joined" {
			gotJoined = true
		}
	}
	if !gotJoined {
		t.Fatalf("expected live node.joined WS frame")
	}

	// 4. Connect worker over /api/v1/worker/connect using ONLY the persisted bearer credential (no join token!)
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	if err := worker.SaveCredentials(credsPath, creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	wCtx, wCancel := context.WithCancel(context.Background())
	defer wCancel()
	wc := &worker.Client{
		Config: worker.Config{
			ControlPlaneURL: ts.URL,
			Name:            creds.Name,
			WorkerID:        creds.NodeID,
			CredentialsFile: credsPath,
		},
	}
	go func() { _ = wc.Run(wCtx) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := srv.workers.Get(creds.NodeID); ok {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, ok := srv.workers.Get(creds.NodeID); !ok {
		t.Fatalf("expected worker %s to connect with per-node bearer credential", creds.NodeID)
	}

	// 5. Revoke node -> immediately disconnects live WS and blocks reconnect with 401
	revResp, err := http.Post(ts.URL+"/api/v1/nodes/"+creds.NodeID+"/revoke", "application/json", nil)
	if err != nil {
		t.Fatalf("POST revoke: %v", err)
	}
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on revoke, got %d", revResp.StatusCode)
	}
	if _, ok := srv.workers.Get(creds.NodeID); ok {
		t.Fatalf("expected revoked worker %s to be immediately disconnected", creds.NodeID)
	}

	// Attempting to dial /api/v1/worker/connect with revoked credential must fail with 401
	wCancel()
	dialHdr := http.Header{"Authorization": []string{"Bearer " + creds.Credential}}
	_, dialResp, dialErr := websocket.Dial(subCtx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/worker/connect", &websocket.DialOptions{HTTPHeader: dialHdr})
	if dialErr == nil {
		t.Fatalf("expected revoked credential to be rejected")
	}
	if dialResp != nil && dialResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked credential, got %d", dialResp.StatusCode)
	}
}

func TestNodeReachability_LoopbackWarningAndAutoDetectedIP(t *testing.T) {
	origDetect := hostReachableIPsFunc
	hostReachableIPsFunc = func() []string { return []string{"100.64.2.15", "192.168.1.50"} }
	t.Cleanup(func() { hostReachableIPsFunc = origDetect })

	srv, _ := newInvitesTestServer(t)
	srv.cfg.Server.PublicURL = ""
	srv.cfg.Server.ListenAddr = "127.0.0.1:18080"

	// 1. Loopback-only daemon reports warning + remediation + candidate IPs.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/api/v1/nodes/reachability", nil)
	rec := httptest.NewRecorder()
	srv.handleNodeReachability(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/nodes/reachability status=%d body=%s", rec.Code, rec.Body.String())
	}
	var reach api.NodeReachabilityResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &reach); err != nil {
		t.Fatalf("decode reachability: %v", err)
	}
	if !reach.LoopbackOnly {
		t.Fatalf("expected loopback_only=true")
	}
	if reach.Warning == "" || reach.Remediation == "" {
		t.Fatalf("expected non-empty warning and remediation for loopback-only daemon: %+v", reach)
	}
	if len(reach.CandidateURLs) < 2 || reach.CandidateURLs[0] != "http://100.64.2.15:18080" {
		t.Fatalf("unexpected candidate_urls: %+v", reach.CandidateURLs)
	}

	// Creating an invite on a loopback-only daemon surfaces reachability_warning.
	invReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18080/api/v1/nodes/invites", strings.NewReader(`{"pool_id":"default"}`))
	invRec := httptest.NewRecorder()
	srv.handleNodeInvites(invRec, invReq)
	if invRec.Code != http.StatusCreated {
		t.Fatalf("POST invite status=%d body=%s", invRec.Code, invRec.Body.String())
	}
	var inv api.NodeInviteResponse
	if err := json.Unmarshal(invRec.Body.Bytes(), &inv); err != nil {
		t.Fatalf("decode invite: %v", err)
	}
	if inv.ReachabilityWarning == "" {
		t.Fatalf("expected reachability_warning on loopback-only daemon")
	}

	// 2. Exposed daemon (0.0.0.0:18080) auto-substitutes detected IP even when accessed via localhost.
	srv.cfg.Server.ListenAddr = "0.0.0.0:18080"
	invReq2 := httptest.NewRequest(http.MethodPost, "http://localhost:18080/api/v1/nodes/invites", strings.NewReader(`{"pool_id":"default"}`))
	invRec2 := httptest.NewRecorder()
	srv.handleNodeInvites(invRec2, invReq2)
	if invRec2.Code != http.StatusCreated {
		t.Fatalf("POST invite on exposed daemon status=%d body=%s", invRec2.Code, invRec2.Body.String())
	}
	var inv2 api.NodeInviteResponse
	if err := json.Unmarshal(invRec2.Body.Bytes(), &inv2); err != nil {
		t.Fatalf("decode invite2: %v", err)
	}
	if inv2.ControlPlaneURL != "http://100.64.2.15:18080" {
		t.Fatalf("expected auto-detected control_plane_url http://100.64.2.15:18080, got %q", inv2.ControlPlaneURL)
	}
	if inv2.ReachabilityWarning != "" {
		t.Fatalf("expected no reachability_warning on exposed daemon, got %q", inv2.ReachabilityWarning)
	}
	if !strings.Contains(inv2.InstallCommand, "http://100.64.2.15:18080/join/install.sh") {
		t.Fatalf("install command should use detected IP: %s", inv2.InstallCommand)
	}
	if !strings.Contains(inv2.DockerComposeCommand, "COMPUTE_POOL_ID='default'") {
		t.Fatalf("compose command should use COMPUTE_POOL_ID: %s", inv2.DockerComposeCommand)
	}

	// 3. Explicit control_plane_url override is honored and invalid URLs are rejected.
	overrideReq := httptest.NewRequest(http.MethodPost, "http://localhost:18080/api/v1/nodes/invites", strings.NewReader(`{"pool_id":"gpu","control_plane_url":"https://compute.tailnet.ts.net"}`))
	overrideRec := httptest.NewRecorder()
	srv.handleNodeInvites(overrideRec, overrideReq)
	if overrideRec.Code != http.StatusCreated {
		t.Fatalf("POST invite with override status=%d body=%s", overrideRec.Code, overrideRec.Body.String())
	}
	var inv3 api.NodeInviteResponse
	if err := json.Unmarshal(overrideRec.Body.Bytes(), &inv3); err != nil {
		t.Fatalf("decode invite3: %v", err)
	}
	if inv3.ControlPlaneURL != "https://compute.tailnet.ts.net" {
		t.Fatalf("expected override control_plane_url, got %q", inv3.ControlPlaneURL)
	}

	badReq := httptest.NewRequest(http.MethodPost, "http://localhost:18080/api/v1/nodes/invites", strings.NewReader(`{"control_plane_url":"https://user:pass@bad.example"}`))
	badRec := httptest.NewRecorder()
	srv.handleNodeInvites(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for control_plane_url with credentials, got %d", badRec.Code)
	}
}

func TestNodeJoin_PinnedNamePrecedenceAndComposeCommand(t *testing.T) {
	srv, _ := newInvitesTestServer(t)

	invBody, _ := json.Marshal(api.NodeInviteCreateRequest{
		Name:   "gpu-pinned-01",
		PoolID: "gpu",
	})
	invReq := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/invites", bytes.NewReader(invBody))
	invRec := httptest.NewRecorder()
	srv.handleNodeInvites(invRec, invReq)
	if invRec.Code != http.StatusCreated {
		t.Fatalf("create invite status=%d body=%s", invRec.Code, invRec.Body.String())
	}
	var inv api.NodeInviteResponse
	if err := json.Unmarshal(invRec.Body.Bytes(), &inv); err != nil {
		t.Fatalf("decode invite: %v", err)
	}
	if !strings.Contains(inv.DockerComposeCommand, "COMPUTE_WORKER_NAME='gpu-pinned-01'") {
		t.Fatalf("compose command should include pinned COMPUTE_WORKER_NAME: %s", inv.DockerComposeCommand)
	}
	if strings.Contains(inv.DockerComposeCommand, "docker-worker") {
		t.Fatalf("compose command must not contain hardcoded docker-worker: %s", inv.DockerComposeCommand)
	}

	// Client sends generic name "docker-worker", but pinned inv.Name must win.
	joinBody, _ := json.Marshal(api.NodeJoinRequest{
		Token: inv.Token,
		Name:  "docker-worker",
	})
	joinReq := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", bytes.NewReader(joinBody))
	joinReq.RemoteAddr = "203.0.113.55:1234"
	joinRec := httptest.NewRecorder()
	srv.handleNodeJoin(joinRec, joinReq)
	if joinRec.Code != http.StatusCreated {
		t.Fatalf("join status=%d body=%s", joinRec.Code, joinRec.Body.String())
	}
	var joined api.NodeJoinResponse
	if err := json.Unmarshal(joinRec.Body.Bytes(), &joined); err != nil {
		t.Fatalf("decode join: %v", err)
	}
	if joined.Name != "gpu-pinned-01" {
		t.Fatalf("joined.Name = %q, want gpu-pinned-01", joined.Name)
	}
}

func TestNodeJoin_PreservesJoinedControlPlaneURL(t *testing.T) {
	srv, _ := newInvitesTestServer(t)
	srv.cfg.Server.PublicURL = ""
	srv.cfg.Server.ListenAddr = "127.0.0.1:18080"

	createTok := func() string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18080/api/v1/nodes/invites", strings.NewReader(`{"pool_id":"default"}`))
		rec := httptest.NewRecorder()
		srv.handleNodeInvites(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create invite: %d %s", rec.Code, rec.Body.String())
		}
		var inv api.NodeInviteResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &inv)
		return inv.Token
	}

	// 1. Direct join via LAN IP Host header preserves http://192.168.1.42:18080.
	tok1 := createTok()
	b1, _ := json.Marshal(api.NodeJoinRequest{Token: tok1, Name: "lan-node"})
	req1 := httptest.NewRequest(http.MethodPost, "http://192.168.1.42:18080/api/v1/nodes/join", bytes.NewReader(b1))
	req1.Host = "192.168.1.42:18080"
	req1.RemoteAddr = "192.168.1.99:5555"
	rec1 := httptest.NewRecorder()
	srv.handleNodeJoin(rec1, req1)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("join1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var j1 api.NodeJoinResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &j1)
	if j1.ControlPlaneURL != "http://192.168.1.42:18080" || j1.WSURL != "ws://192.168.1.42:18080/api/v1/worker/connect" {
		t.Fatalf("unexpected join1 URLs: cp=%q ws=%q", j1.ControlPlaneURL, j1.WSURL)
	}

	// 2. Proxied join via Tailscale Serve / reverse proxy headers preserves https://compute.tailnet.ts.net.
	tok2 := createTok()
	b2, _ := json.Marshal(api.NodeJoinRequest{Token: tok2, Name: "ts-node"})
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18080/api/v1/nodes/join", bytes.NewReader(b2))
	req2.Host = "127.0.0.1:18080"
	req2.RemoteAddr = "127.0.0.1:54321"
	req2.Header.Set("X-Forwarded-Proto", "https")
	req2.Header.Set("X-Forwarded-Host", "compute.tailnet.ts.net")
	rec2 := httptest.NewRecorder()
	srv.handleNodeJoin(rec2, req2)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("join2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var j2 api.NodeJoinResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &j2)
	if j2.ControlPlaneURL != "https://compute.tailnet.ts.net" || j2.WSURL != "wss://compute.tailnet.ts.net/api/v1/worker/connect" {
		t.Fatalf("unexpected join2 URLs: cp=%q ws=%q", j2.ControlPlaneURL, j2.WSURL)
	}
}

func TestNodeJoin_TokenRollbackOnPersistenceFailure(t *testing.T) {
	srv, _ := newInvitesTestServer(t)

	createSingleInvite := func() string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/invites", strings.NewReader(`{"pool_id":"default"}`))
		rec := httptest.NewRecorder()
		srv.handleNodeInvites(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create invite: %d %s", rec.Code, rec.Body.String())
		}
		var inv api.NodeInviteResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &inv)
		return inv.Token
	}

	// 1. Failure in SaveWorkerNode must refund the one-time token so retry succeeds.
	tok1 := createSingleInvite()
	origSave := saveWorkerNodeForJoin
	saveWorkerNodeForJoin = func(ctx context.Context, st *db.Store, node *db.WorkerNode) error {
		return errors.New("simulated transient db error")
	}
	b1, _ := json.Marshal(api.NodeJoinRequest{Token: tok1, Name: "retry-1"})
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", bytes.NewReader(b1))
	req1.RemoteAddr = "203.0.113.80:1000"
	rec1 := httptest.NewRecorder()
	srv.handleNodeJoin(rec1, req1)
	saveWorkerNodeForJoin = origSave
	if rec1.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on SaveWorkerNode error, got %d", rec1.Code)
	}

	// Retry with same one-time token must succeed!
	req1Retry := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", bytes.NewReader(b1))
	req1Retry.RemoteAddr = "203.0.113.81:1000"
	rec1Retry := httptest.NewRecorder()
	srv.handleNodeJoin(rec1Retry, req1Retry)
	if rec1Retry.Code != http.StatusCreated {
		t.Fatalf("expected retry after SaveWorkerNode rollback to return 201, got %d body=%s", rec1Retry.Code, rec1Retry.Body.String())
	}

	// 2. Failure in SetWorkerCredentialHash must refund token and allow retry.
	tok2 := createSingleInvite()
	origCred := setWorkerCredHashForJoin
	setWorkerCredHashForJoin = func(ctx context.Context, st *db.Store, nodeID, credHash string) error {
		return errors.New("simulated cred hash error")
	}
	b2, _ := json.Marshal(api.NodeJoinRequest{Token: tok2, Name: "retry-2"})
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", bytes.NewReader(b2))
	req2.RemoteAddr = "203.0.113.82:1000"
	rec2 := httptest.NewRecorder()
	srv.handleNodeJoin(rec2, req2)
	setWorkerCredHashForJoin = origCred
	if rec2.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on SetWorkerCredentialHash error, got %d", rec2.Code)
	}

	req2Retry := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", bytes.NewReader(b2))
	req2Retry.RemoteAddr = "203.0.113.83:1000"
	rec2Retry := httptest.NewRecorder()
	srv.handleNodeJoin(rec2Retry, req2Retry)
	if rec2Retry.Code != http.StatusCreated {
		t.Fatalf("expected retry after SetWorkerCredentialHash rollback to return 201, got %d body=%s", rec2Retry.Code, rec2Retry.Body.String())
	}
}

func TestWorkerDownloads_DataDirAndLocalBinaryFallback(t *testing.T) {
	srv, _ := newInvitesTestServer(t)

	// 1. Test <data_dir>/downloads when DBPath is <data_dir>/data/state.db.
	dataRoot := t.TempDir()
	srv.cfg.Server.DBPath = filepath.Join(dataRoot, "data", "state.db")
	dataDownloads := filepath.Join(dataRoot, "downloads")
	if err := os.MkdirAll(dataDownloads, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDownloads, "compute-agent-linux-arm64"), []byte("agent-arm64"), 0755); err != nil {
		t.Fatal(err)
	}
	req1 := httptest.NewRequest(http.MethodGet, "/downloads/compute-agent-linux-arm64", nil)
	rec1 := httptest.NewRecorder()
	srv.handleWorkerDownloads(rec1, req1)
	if rec1.Code != http.StatusOK || rec1.Body.String() != "agent-arm64" {
		t.Fatalf("data_dir/downloads lookup failed: status=%d body=%q", rec1.Code, rec1.Body.String())
	}

	// 2. Test fallback to localWorkerBinaryPath for native GOOS/GOARCH and on-the-fly .sha256.
	fakeBin := filepath.Join(t.TempDir(), "compute-worker")
	payload := []byte("native-worker-binary-bytes")
	if err := os.WriteFile(fakeBin, payload, 0755); err != nil {
		t.Fatal(err)
	}
	origLocal := localWorkerBinaryPath
	localWorkerBinaryPath = fakeBin
	t.Cleanup(func() { localWorkerBinaryPath = origLocal })

	nativeName := fmt.Sprintf("compute-worker-%s-%s", runtime.GOOS, runtime.GOARCH)
	reqBin := httptest.NewRequest(http.MethodGet, "/downloads/"+nativeName, nil)
	recBin := httptest.NewRecorder()
	srv.handleWorkerDownloads(recBin, reqBin)
	if recBin.Code != http.StatusOK || recBin.Body.String() != string(payload) {
		t.Fatalf("local binary fallback failed: status=%d body=%q", recBin.Code, recBin.Body.String())
	}

	reqSum := httptest.NewRequest(http.MethodGet, "/downloads/"+nativeName+".sha256", nil)
	recSum := httptest.NewRecorder()
	srv.handleWorkerDownloads(recSum, reqSum)
	sum := sha256.Sum256(payload)
	wantSum := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), nativeName)
	if recSum.Code != http.StatusOK || recSum.Body.String() != wantSum {
		t.Fatalf("local binary .sha256 fallback failed: status=%d got=%q want=%q", recSum.Code, recSum.Body.String(), wantSum)
	}
}

func TestLocalWorkerBinary_CompatibilityScan(t *testing.T) {
	dir := t.TempDir()
	elfMagic := []byte{0x7f, 'E', 'L', 'F', 0x02, 0x01, 0x01, 0x00}
	machOMagic := []byte{0xcf, 0xfa, 0xed, 0xfe}
	legacyUsage := []byte("usage: compute-worker run --control-plane URL --token TOKEN --name NAME --pool POOL")
	modernJoin := []byte("compute-worker join [flags]")
	modernAgent := []byte("Compute Worker Agent — Firecracker microVM and job executor")

	writeFile := func(name string, content []byte) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, content, 0755); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}

	legacyELF := writeFile("legacy-elf", append(append([]byte{}, elfMagic...), legacyUsage...))
	if isWorkerBinaryCompatibleWithJoin(legacyELF) {
		t.Fatalf("expected legacy ELF to be incompatible")
	}

	legacyMachO := writeFile("legacy-macho", append(append([]byte{}, machOMagic...), legacyUsage...))
	if isWorkerBinaryCompatibleWithJoin(legacyMachO) {
		t.Fatalf("expected legacy Mach-O to be incompatible")
	}

	// Marker straddling the 1 MiB scan chunk boundary must still be detected.
	padding := bytes.Repeat([]byte{'A'}, workerBinaryScanChunkSize-len(elfMagic)-10)
	splitBuf := append([]byte{}, elfMagic...)
	splitBuf = append(splitBuf, padding...)
	splitBuf = append(splitBuf, legacyUsage...)
	splitLegacyELF := writeFile("legacy-elf-split", splitBuf)
	if isWorkerBinaryCompatibleWithJoin(splitLegacyELF) {
		t.Fatalf("expected legacy ELF with chunk-boundary-spanning marker to be incompatible")
	}

	modernJoinELF := writeFile("modern-join-elf", append(append([]byte{}, elfMagic...), modernJoin...))
	if !isWorkerBinaryCompatibleWithJoin(modernJoinELF) {
		t.Fatalf("expected modern ELF containing 'compute-worker join' to be compatible")
	}

	modernAgentELF := writeFile("modern-agent-elf", append(append([]byte{}, elfMagic...), modernAgent...))
	if !isWorkerBinaryCompatibleWithJoin(modernAgentELF) {
		t.Fatalf("expected modern ELF containing 'Compute Worker Agent' to be compatible")
	}

	modernWithLegacyELF := writeFile("modern-with-legacy-elf", append(append(append([]byte{}, elfMagic...), legacyUsage...), modernJoin...))
	if !isWorkerBinaryCompatibleWithJoin(modernWithLegacyELF) {
		t.Fatalf("expected ELF containing both legacy usage and 'compute-worker join' to be compatible")
	}

	// Non-executable test fixtures and short files stay compatible.
	dummyPayload := writeFile("dummy", []byte("native-worker-binary-bytes"))
	if !isWorkerBinaryCompatibleWithJoin(dummyPayload) {
		t.Fatalf("expected non-ELF dummy payload to be compatible")
	}
	shortFile := writeFile("short", []byte("hi"))
	if !isWorkerBinaryCompatibleWithJoin(shortFile) {
		t.Fatalf("expected short file to be compatible")
	}
}

func TestLocalWorkerBinary_PrefersSiblingAndSkipsLegacy(t *testing.T) {
	dir := t.TempDir()
	elfMagic := []byte{0x7f, 'E', 'L', 'F', 0x02, 0x01, 0x01, 0x00}
	legacyBytes := append(append([]byte{}, elfMagic...), []byte("usage: compute-worker run --control-plane URL --token TOKEN --name NAME --pool POOL")...)
	modernBytes := append(append([]byte{}, elfMagic...), []byte("compute-worker join [flags]")...)

	exeDir := filepath.Join(dir, "release")
	legacyDir := filepath.Join(dir, "usr-local-bin")
	if err := os.MkdirAll(exeDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatal(err)
	}

	exePath := filepath.Join(exeDir, "computed")
	siblingWorker := filepath.Join(exeDir, "compute-worker")
	legacyWorker := filepath.Join(legacyDir, "compute-worker")

	if err := os.WriteFile(siblingWorker, modernBytes, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyWorker, legacyBytes, 0755); err != nil {
		t.Fatal(err)
	}

	// Sibling preferred over legacy path.
	if got := findLocalWorkerBinaryFrom(exePath, legacyWorker); got != siblingWorker {
		t.Fatalf("findLocalWorkerBinaryFrom = %q, want sibling %q", got, siblingWorker)
	}

	// Even when legacy is also modern, sibling still wins.
	if err := os.WriteFile(legacyWorker, modernBytes, 0755); err != nil {
		t.Fatal(err)
	}
	if got := findLocalWorkerBinaryFrom(exePath, legacyWorker); got != siblingWorker {
		t.Fatalf("findLocalWorkerBinaryFrom with two compatible binaries = %q, want sibling %q", got, siblingWorker)
	}

	// Incompatible sibling is skipped in favor of compatible legacy fallback.
	if err := os.WriteFile(siblingWorker, legacyBytes, 0755); err != nil {
		t.Fatal(err)
	}
	if got := findLocalWorkerBinaryFrom(exePath, legacyWorker); got != legacyWorker {
		t.Fatalf("findLocalWorkerBinaryFrom with legacy sibling = %q, want compatible legacy %q", got, legacyWorker)
	}

	// Both incompatible -> returns empty string.
	if err := os.WriteFile(legacyWorker, legacyBytes, 0755); err != nil {
		t.Fatal(err)
	}
	if got := findLocalWorkerBinaryFrom(exePath, legacyWorker); got != "" {
		t.Fatalf("findLocalWorkerBinaryFrom with only legacy binaries = %q, want empty", got)
	}
}

func TestWorkerDownloads_SkipsIncompatibleELFAndOrphanedChecksum(t *testing.T) {
	srv, _ := newInvitesTestServer(t)
	dlDir := srv.downloadsDir()
	if err := os.MkdirAll(dlDir, 0755); err != nil {
		t.Fatal(err)
	}

	elfMagic := []byte{0x7f, 'E', 'L', 'F', 0x02, 0x01, 0x01, 0x00}
	legacyBytes := append(append([]byte{}, elfMagic...), []byte("usage: compute-worker run --control-plane URL --token TOKEN --name NAME --pool POOL")...)
	modernBytes := append(append([]byte{}, elfMagic...), []byte("compute-worker join [flags]")...)

	nativeName := fmt.Sprintf("compute-worker-%s-%s", runtime.GOOS, runtime.GOARCH)
	legacySum := sha256.Sum256(legacyBytes)
	if err := os.WriteFile(filepath.Join(dlDir, nativeName), legacyBytes, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dlDir, nativeName+".sha256"), []byte(hex.EncodeToString(legacySum[:])+"  "+nativeName+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	origExe := currentExecutablePath
	origLocal := localWorkerBinaryPath
	t.Cleanup(func() {
		currentExecutablePath = origExe
		localWorkerBinaryPath = origLocal
	})

	// Case 1: With a compatible sibling binary, both binary and .sha256 skip downloadsDir and serve sibling.
	exeDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(exeDir, 0755); err != nil {
		t.Fatal(err)
	}
	siblingWorker := filepath.Join(exeDir, "compute-worker")
	if err := os.WriteFile(siblingWorker, modernBytes, 0755); err != nil {
		t.Fatal(err)
	}
	legacyFallback := filepath.Join(t.TempDir(), "legacy-worker")
	if err := os.WriteFile(legacyFallback, legacyBytes, 0755); err != nil {
		t.Fatal(err)
	}
	currentExecutablePath = func() (string, error) { return filepath.Join(exeDir, "computed"), nil }
	localWorkerBinaryPath = legacyFallback

	recBin := httptest.NewRecorder()
	srv.handleWorkerDownloads(recBin, httptest.NewRequest(http.MethodGet, "/downloads/"+nativeName, nil))
	if recBin.Code != http.StatusOK || !bytes.Equal(recBin.Body.Bytes(), modernBytes) {
		t.Fatalf("expected compatible sibling binary fallback, got status=%d len=%d", recBin.Code, recBin.Body.Len())
	}
	if got := recBin.Header().Get("X-Compute-Worker-Compat"); got != "join" {
		t.Fatalf("expected X-Compute-Worker-Compat=join, got %q", got)
	}

	recSum := httptest.NewRecorder()
	srv.handleWorkerDownloads(recSum, httptest.NewRequest(http.MethodGet, "/downloads/"+nativeName+".sha256", nil))
	modernSum := sha256.Sum256(modernBytes)
	wantSum := fmt.Sprintf("%s  %s\n", hex.EncodeToString(modernSum[:]), nativeName)
	if recSum.Code != http.StatusOK || recSum.Body.String() != wantSum {
		t.Fatalf("expected compatible sibling checksum, got status=%d body=%q want=%q", recSum.Code, recSum.Body.String(), wantSum)
	}
	if got := recSum.Header().Get("X-Compute-Worker-Compat"); got != "join" {
		t.Fatalf("expected X-Compute-Worker-Compat=join on checksum, got %q", got)
	}

	// Case 2: Without any compatible fallback, return 404 for both binary and orphaned .sha256.
	currentExecutablePath = func() (string, error) { return filepath.Join(t.TempDir(), "computed"), nil }
	localWorkerBinaryPath = legacyFallback

	rec404Bin := httptest.NewRecorder()
	srv.handleWorkerDownloads(rec404Bin, httptest.NewRequest(http.MethodGet, "/downloads/"+nativeName, nil))
	if rec404Bin.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when only incompatible binary exists, got %d", rec404Bin.Code)
	}

	rec404Sum := httptest.NewRecorder()
	srv.handleWorkerDownloads(rec404Sum, httptest.NewRequest(http.MethodGet, "/downloads/"+nativeName+".sha256", nil))
	if rec404Sum.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for orphaned checksum of incompatible binary, got %d", rec404Sum.Code)
	}
}

func TestJoinInstallScript_RejectsLegacyBinaryWithoutJoin(t *testing.T) {
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}

	srv, _ := newInvitesTestServer(t)
	rec := httptest.NewRecorder()
	srv.handleJoinInstallScript(rec, httptest.NewRequest(http.MethodGet, "/join/install.sh", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /join/install.sh status=%d", rec.Code)
	}

	tmpDir := t.TempDir()
	symlinkBin := filepath.Join(tmpDir, "bin", "compute-worker")
	script := strings.ReplaceAll(rec.Body.String(), `SYMLINK_BIN="/usr/local/bin/compute-worker"`, `SYMLINK_BIN="`+symlinkBin+`"`)
	scriptPath := filepath.Join(tmpDir, "install.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0700); err != nil {
		t.Fatalf("write install script: %v", err)
	}

	// Verify POSIX syntax of the updated script.
	if out, err := exec.Command(shPath, "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("install.sh failed POSIX sh -n check: %v: %s", err, string(out))
	}

	// Mock legacy compute-worker that prints old usage string without 'join'.
	legacyBin := []byte("#!/bin/sh\necho 'usage: compute-worker run --control-plane URL --token TOKEN --name NAME --pool POOL' >&2\nexit 1\n")
	sum := sha256.Sum256(legacyBin)
	sumLine := hex.EncodeToString(sum[:]) + "  compute-worker\n"
	binName := fmt.Sprintf("compute-worker-%s-%s", runtime.GOOS, runtime.GOARCH)
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/" + binName:
			_, _ = w.Write(legacyBin)
		case "/downloads/" + binName + ".sha256":
			_, _ = w.Write([]byte(sumLine))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mirror.Close()

	freshHome := filepath.Join(tmpDir, "fresh-worker")
	cmd := exec.Command(shPath, scriptPath, "--control-plane", mirror.URL, "--home", freshHome, "--name", "legacy-test")
	cmd.Env = append(os.Environ(), "COMPUTE_JOIN_TOKEN=cmpj_test")
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		t.Fatalf("expected install.sh to reject legacy binary without join subcommand, output:\n%s", string(out))
	}
	outStr := string(out)
	for _, want := range []string{"outdated", "join", "--version"} {
		if !strings.Contains(outStr, want) {
			t.Fatalf("expected actionable error containing %q, got:\n%s", want, outStr)
		}
	}
	if _, statErr := os.Stat(freshHome); !os.IsNotExist(statErr) {
		t.Fatalf("expected fresh WORKER_HOME %s to be rolled back, statErr=%v output:\n%s", freshHome, statErr, outStr)
	}
	if _, statErr := os.Lstat(symlinkBin); !os.IsNotExist(statErr) {
		t.Fatalf("expected symlink %s to be rolled back, statErr=%v output:\n%s", symlinkBin, statErr, outStr)
	}

	// Also verify a binary whose help output simply lacks "join" is rejected.
	noJoinBin := []byte("#!/bin/sh\necho 'usage: compute-worker serve' >&2\nexit 0\n")
	sum2 := sha256.Sum256(noJoinBin)
	sumLine2 := hex.EncodeToString(sum2[:]) + "  compute-worker\n"
	mirror2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/" + binName:
			_, _ = w.Write(noJoinBin)
		case "/downloads/" + binName + ".sha256":
			_, _ = w.Write([]byte(sumLine2))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mirror2.Close()

	freshHome2 := filepath.Join(tmpDir, "fresh-worker-2")
	cmd2 := exec.Command(shPath, scriptPath, "--control-plane", mirror2.URL, "--home", freshHome2)
	cmd2.Env = append(os.Environ(), "COMPUTE_JOIN_TOKEN=cmpj_test")
	out2, runErr2 := cmd2.CombinedOutput()
	if runErr2 == nil {
		t.Fatalf("expected install.sh to reject binary whose help omits 'join', output:\n%s", string(out2))
	}
	if !strings.Contains(string(out2), "join") {
		t.Fatalf("expected actionable error mentioning 'join', got:\n%s", string(out2))
	}
	if _, statErr := os.Stat(freshHome2); !os.IsNotExist(statErr) {
		t.Fatalf("expected fresh WORKER_HOME %s to be rolled back, statErr=%v", freshHome2, statErr)
	}

	// Upgrading an existing home (FRESH_HOME=0) must restore the previous binary if the new one lacks 'join'.
	existingHome := filepath.Join(tmpDir, "existing-worker")
	existingBinDir := filepath.Join(existingHome, "bin")
	if err := os.MkdirAll(existingBinDir, 0755); err != nil {
		t.Fatal(err)
	}
	existingBin := filepath.Join(existingBinDir, "compute-worker")
	prevMarker := []byte("#!/bin/sh\necho 'compute-worker join ok'\n")
	if err := os.WriteFile(existingBin, prevMarker, 0755); err != nil {
		t.Fatal(err)
	}
	cmd3 := exec.Command(shPath, scriptPath, "--control-plane", mirror.URL, "--home", existingHome)
	cmd3.Env = append(os.Environ(), "COMPUTE_JOIN_TOKEN=cmpj_test")
	out3, runErr3 := cmd3.CombinedOutput()
	if runErr3 == nil {
		t.Fatalf("expected install.sh upgrade to reject legacy binary, output:\n%s", string(out3))
	}
	gotBin, readErr := os.ReadFile(existingBin)
	if readErr != nil {
		t.Fatalf("expected previous binary restored at %s: %v", existingBin, readErr)
	}
	if !bytes.Equal(gotBin, prevMarker) {
		t.Fatalf("expected previous binary content restored, got %q", string(gotBin))
	}
}
