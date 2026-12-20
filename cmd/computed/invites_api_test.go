package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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
		"amd64",
		"arm64",
		"sha256sum",
		"/dev/kvm",
		"compute-worker.service",
	} {
		if !strings.Contains(script, required) {
			t.Fatalf("install script missing %q", required)
		}
	}
	for _, forbidden := range []string{"curl -k", "--insecure"} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("install script contains forbidden %q", forbidden)
		}
	}

	// Verify valid POSIX shell syntax with sh -n when /bin/sh exists.
	if shPath, err := exec.LookPath("sh"); err == nil {
		tmp := filepath.Join(t.TempDir(), "install.sh")
		if err := os.WriteFile(tmp, []byte(script), 0700); err != nil {
			t.Fatalf("write temp script: %v", err)
		}
		if out, err := exec.Command(shPath, "-n", tmp).CombinedOutput(); err != nil {
			t.Fatalf("install.sh failed POSIX syntax check: %v: %s", err, string(out))
		}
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
		CredentialHash:  "secret-hash-must-not-leak",
		ProtocolVersion: 2,
	}
	raw, err := buildNodeJoinedFrame(node, map[string]api.RuntimeCapability{
		"podman": {Kind: "podman", Available: true},
	})
	if err != nil {
		t.Fatalf("buildNodeJoinedFrame: %v", err)
	}
	if strings.Contains(string(raw), "secret-hash-must-not-leak") {
		t.Fatalf("node.joined frame leaked credential hash: %s", string(raw))
	}
	if !strings.Contains(string(raw), `"type":"node.joined"`) {
		t.Fatalf("missing type node.joined: %s", string(raw))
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
