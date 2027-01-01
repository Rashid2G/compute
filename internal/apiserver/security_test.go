package apiserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/internal/artifact"
	"github.com/Rashid2G/compute/internal/scheduler"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

func newTestEnvWithArtifacts(t *testing.T, allowedOrigin string) (*testEnv, *artifact.Service) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, _, err := BootstrapAdmin(context.Background(), st, "admin", "secret-pass"); err != nil {
		t.Fatalf("bootstrap admin: %v", err)
	}

	bs, err := artifact.NewLocalBlobStore(t.TempDir())
	if err != nil {
		t.Fatalf("blobstore: %v", err)
	}
	artSvc := artifact.NewService(st, bs, nil)
	metrics := telemetry.NewComputeMetrics(nil)
	sched := scheduler.New(st, scheduler.Options{Metrics: metrics})
	srv := New(Config{
		Store:         st,
		Scheduler:     sched,
		Artifacts:     artSvc,
		Metrics:       metrics,
		JWTSecret:     []byte("security-test-jwt-secret"),
		TokenTTL:      time.Hour,
		AllowedOrigin: allowedOrigin,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	env := &testEnv{
		st:      st,
		sched:   sched,
		metrics: metrics,
		srv:     srv,
		ts:      ts,
	}
	env.token = env.login(t, "admin", "secret-pass")
	return env, artSvc
}

func (e *testEnv) createTenantAndUser(t *testing.T, tntName, username, role string, spec model.TenantSpec) (model.Tenant, model.User, string) {
	t.Helper()
	tnt := decodeBody[model.Tenant](t, e.doJSON(t, http.MethodPost, "/api/v1/tenants", e.token, api.CreateTenantRequest{
		Name: tntName,
		Spec: spec,
	}), http.StatusCreated)
	user := decodeBody[model.User](t, e.doJSON(t, http.MethodPost, "/api/v1/users", e.token, api.CreateUserRequest{
		Username: username,
		Email:    username + "@example.test",
		Password: username + "-pass123",
		Role:     role,
		TenantID: tnt.ID,
	}), http.StatusCreated)
	tok := e.login(t, username, username+"-pass123")
	return tnt, user, tok
}

func TestArtifactBlobsAuthTenantIsolationAndDigest(t *testing.T) {
	env, _ := newTestEnvWithArtifacts(t, "")
	tntA, _, aliceTok := env.createTenantAndUser(t, "team-art-a", "alice-art", RoleMember, model.TenantSpec{})
	_, _, bobTok := env.createTenantAndUser(t, "team-art-b", "bob-art", RoleMember, model.TenantSpec{})
	_, _, viewerTok := env.createTenantAndUser(t, "team-art-v", "viewer-art", RoleViewer, model.TenantSpec{})

	// Mint a worker node token.
	ntResp := decodeBody[api.CreateNodeTokenResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/node-tokens", env.token, api.CreateNodeTokenRequest{
		Name: "worker-art",
	}), http.StatusCreated)

	c1 := []byte("chunk-alpha-bytes-")
	c2 := []byte("chunk-beta-bytes")
	sum1 := sha256.Sum256(c1)
	h1 := hex.EncodeToString(sum1[:])
	sum2 := sha256.Sum256(c2)
	h2 := hex.EncodeToString(sum2[:])
	concat := append(append([]byte(nil), c1...), c2...)
	sumAll := sha256.Sum256(concat)
	wantDigest := hex.EncodeToString(sumAll[:])

	doRaw := func(method, path, tok string, body []byte) *http.Response {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, _ := http.NewRequest(method, env.ts.URL+path, r)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}

	// 1. Unauthenticated access MUST be rejected (401).
	for _, tc := range []struct{ m, p string }{
		{http.MethodPut, "/api/v1/artifacts/blobs/chunks/" + h1},
		{http.MethodGet, "/api/v1/artifacts/blobs/chunks/" + h1},
		{http.MethodHead, "/api/v1/artifacts/blobs/chunks/" + h1},
		{http.MethodPost, "/api/v1/artifacts/blobs/manifests"},
	} {
		resp := doRaw(tc.m, tc.p, "", c1)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s: got %d want 401", tc.m, tc.p, resp.StatusCode)
		}
	}

	// 2. Viewer and worker node token MUST be denied writes (403).
	for _, tok := range []string{viewerTok, ntResp.Secret} {
		resp := doRaw(http.MethodPut, "/api/v1/artifacts/blobs/chunks/"+h1, tok, c1)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("write with read-only token: got %d want 403", resp.StatusCode)
		}
	}

	// 3. Alice uploads chunks (201).
	for _, ch := range []struct {
		h string
		b []byte
	}{{h1, c1}, {h2, c2}} {
		resp := doRaw(http.MethodPut, "/api/v1/artifacts/blobs/chunks/"+ch.h, aliceTok, ch.b)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("alice PUT chunk %s: got %d want 201", ch.h, resp.StatusCode)
		}
	}

	// 4. Worker node token CAN GET and HEAD chunks (200).
	resp := doRaw(http.MethodHead, "/api/v1/artifacts/blobs/chunks/"+h1, ntResp.Secret, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("worker HEAD chunk: got %d want 200", resp.StatusCode)
	}
	resp = doRaw(http.MethodGet, "/api/v1/artifacts/blobs/chunks/"+h1, ntResp.Secret, nil)
	gotB, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotB, c1) {
		t.Fatalf("worker GET chunk: status=%d body=%q", resp.StatusCode, string(gotB))
	}

	// 5. Alice cannot publish visibility: "public" (403).
	pubPayload, _ := json.Marshal(model.Artifact{
		ObjectMeta: model.ObjectMeta{Name: "spoof-pub", TenantID: "tnt_other"},
		Spec:       model.ArtifactSpec{Kind: model.ArtifactKindRootFSExt4, Visibility: "public", ChunkHashes: []string{h1, h2}},
	})
	resp = doRaw(http.MethodPost, "/api/v1/artifacts/blobs/manifests", aliceTok, pubPayload)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin public manifest: got %d want 403", resp.StatusCode)
	}

	// 6. Alice commits private manifest trying to spoof TenantID -> forced to alice's TenantID + raw concat digest!
	privPayload, _ := json.Marshal(model.Artifact{
		ObjectMeta: model.ObjectMeta{ID: "art_spoofed", Name: "alice-img", TenantID: "tnt_default"},
		Spec:       model.ArtifactSpec{Kind: model.ArtifactKindRootFSExt4, ChunkHashes: []string{h1, h2}},
	})
	resp = doRaw(http.MethodPost, "/api/v1/artifacts/blobs/manifests", aliceTok, privPayload)
	committed := decodeBody[model.Artifact](t, resp, http.StatusCreated)
	if committed.TenantID != tntA.ID {
		t.Fatalf("manifest TenantID not forced: got %q want %q", committed.TenantID, tntA.ID)
	}
	if committed.ID == "art_spoofed" {
		t.Fatal("caller-supplied artifact ID was not cleared")
	}
	if committed.Spec.Digest != wantDigest {
		t.Fatalf("manifest digest = %s, want raw-concat %s", committed.Spec.Digest, wantDigest)
	}

	// 7. Bob cannot read Alice's private manifest (403); worker node token CAN read it (200).
	resp = doRaw(http.MethodGet, "/api/v1/artifacts/blobs/manifests/"+committed.ID, bobTok, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-tenant GET manifest: got %d want 403", resp.StatusCode)
	}
	resp = doRaw(http.MethodGet, "/api/v1/artifacts/blobs/manifests/"+committed.ID, ntResp.Secret, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("worker GET manifest: got %d want 200", resp.StatusCode)
	}

	// 8. Non-admin cannot DELETE chunks (403); admin can (204).
	resp = doRaw(http.MethodDelete, "/api/v1/artifacts/blobs/chunks/"+h2, aliceTok, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin DELETE chunk: got %d want 403", resp.StatusCode)
	}

	// 9. Admin creates a public artifact; non-admin Bob sees it in GET /api/v1/artifacts.
	pubArt := decodeBody[model.Artifact](t, env.doJSON(t, http.MethodPost, "/api/v1/artifacts", env.token, api.CreateArtifactRequest{
		Name: "public-ubuntu",
		Spec: model.ArtifactSpec{Kind: model.ArtifactKindRootFSExt4, Visibility: "public", Digest: wantDigest},
	}), http.StatusCreated)
	bobArts := decodeBody[api.ArtifactList](t, env.doJSON(t, http.MethodGet, "/api/v1/artifacts", bobTok, nil), http.StatusOK)
	foundPub := false
	for _, a := range bobArts.Items {
		if a.ID == pubArt.ID {
			foundPub = true
		}
		if a.ID == committed.ID {
			t.Fatal("bob saw alice's private artifact in ListArtifacts")
		}
	}
	if !foundPub {
		t.Fatal("bob did not see visibility: public artifact in ListArtifacts")
	}

	// 10. DeleteArtifact respects FinalizerArtifactCleanup (returns action=terminating, not hard delete).
	delResp := decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodDelete, "/api/v1/artifacts/"+committed.ID, aliceTok, nil), http.StatusOK)
	if delResp.Action != "terminating" {
		t.Fatalf("expected DeleteArtifact with finalizer to return terminating, got %q", delResp.Action)
	}
}

func TestWatchWebSocketSecurityAndSanitization(t *testing.T) {
	env, _ := newTestEnvWithArtifacts(t, "https://allowed.example")
	_, _, aliceTok := env.createTenantAndUser(t, "watch-tnt", "alice-watch", RoleMember, model.TenantSpec{})

	// 1. Non-admin requesting admin-only kinds -> 403.
	for _, kind := range []model.ObjectKind{model.KindUser, model.KindNode, model.KindNodeToken, model.KindNodeLease} {
		resp := env.doJSON(t, http.MethodGet, "/api/v1/watch?kind="+string(kind), aliceTok, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("non-admin watch kind=%s: got %d want 403", kind, resp.StatusCode)
		}
	}
	// 2. Non-admin requesting cross-tenant watch -> 403.
	resp := env.doJSON(t, http.MethodGet, "/api/v1/watch?tenant_id=tnt_default", aliceTok, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin cross-tenant watch: got %d want 403", resp.StatusCode)
	}

	// 3. Disallowed Origin header rejected on WebSocket upgrade.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/api/v1/watch?since_rv=0&token=" + env.token
	badHdr := http.Header{"Origin": []string{"https://evil.example"}}
	if _, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: badHdr}); err == nil {
		t.Fatal("expected WebSocket dial with disallowed Origin to fail")
	}

	// 4. Admin wildcard watch MUST strip password_hash, key_hash, and token_hash from all frames!
	sinceRV, _ := env.st.LatestResourceVersion(ctx)
	goodHdr := http.Header{"Origin": []string{"https://allowed.example"}}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(env.ts.URL, "http")+"/api/v1/watch?since_rv="+strconv.FormatInt(sinceRV, 10)+"&token="+env.token, &websocket.DialOptions{HTTPHeader: goodHdr})
	if err != nil {
		t.Fatalf("admin watch dial: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	// Trigger User, APIKey, and NodeToken creation events.
	_ = decodeBody[api.CreateAPIKeyResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/api-keys", env.token, api.CreateAPIKeyRequest{Name: "k1"}), http.StatusCreated)
	_ = decodeBody[api.CreateNodeTokenResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/node-tokens", env.token, api.CreateNodeTokenRequest{Name: "nt1"}), http.StatusCreated)

	for i := 0; i < 2; i++ {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read frame %d: %v", i, err)
		}
		raw := string(data)
		if strings.Contains(raw, "password_hash") || strings.Contains(raw, "key_hash") || strings.Contains(raw, "token_hash") {
			t.Fatalf("watch frame leaked credential hash: %s", raw)
		}
	}
}

func TestRBACViewerScopedKeysHorizontalIsolationAndIDOR(t *testing.T) {
	env, _ := newTestEnvWithArtifacts(t, "")
	tntA, _, aliceTok := env.createTenantAndUser(t, "rbac-a", "alice-rbac", RoleMember, model.TenantSpec{})
	// Second user in the SAME tenant (tntA) to test horizontal API key isolation.
	_ = decodeBody[model.User](t, env.doJSON(t, http.MethodPost, "/api/v1/users", env.token, api.CreateUserRequest{
		Username: "carol-rbac",
		Email:    "carol@example.test",
		Password: "carol-pass123",
		Role:     RoleMember,
		TenantID: tntA.ID,
	}), http.StatusCreated)
	carolTok := env.login(t, "carol-rbac", "carol-pass123")

	// Viewer in tntA.
	_ = decodeBody[model.User](t, env.doJSON(t, http.MethodPost, "/api/v1/users", env.token, api.CreateUserRequest{
		Username: "view-rbac",
		Email:    "view@example.test",
		Password: "view-pass123",
		Role:     RoleViewer,
		TenantID: tntA.ID,
	}), http.StatusCreated)
	viewerTok := env.login(t, "view-rbac", "view-pass123")

	// Second tenant B.
	_, _, bobTok := env.createTenantAndUser(t, "rbac-b", "bob-rbac", RoleMember, model.TenantSpec{})

	// 1. Viewer can read, MUST get 403 on all mutating routes + exec + console.
	decodeBody[api.SandboxList](t, env.doJSON(t, http.MethodGet, "/api/v1/sandboxes", viewerTok, nil), http.StatusOK)
	for _, tc := range []struct {
		m, p string
		body any
	}{
		{http.MethodPost, "/api/v1/sandboxes", api.CreateSandboxRequest{Name: "nope"}},
		{http.MethodPost, "/api/v1/volumes", api.CreateVolumeRequest{Name: "nope", Spec: model.VolumeSpec{SizeMB: 10}}},
		{http.MethodPost, "/api/v1/sandboxes/sbx_1/exec", api.ExecRequest{Command: []string{"id"}}},
		{http.MethodGet, "/api/v1/sandboxes/sbx_1/console", nil},
	} {
		resp := env.doJSON(t, tc.m, tc.p, viewerTok, tc.body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("viewer %s %s: got %d want 403", tc.m, tc.p, resp.StatusCode)
		}
	}

	// 2. Scoped API key ("sandboxes:read"): GET /sandboxes -> 200; POST /sandboxes -> 403; GET /volumes -> 403.
	scopedKey := decodeBody[api.CreateAPIKeyResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/api-keys", aliceTok, api.CreateAPIKeyRequest{
		Name:   "ro-sbx-key",
		Scopes: []string{"sandboxes:read"},
	}), http.StatusCreated)
	decodeBody[api.SandboxList](t, env.doJSON(t, http.MethodGet, "/api/v1/sandboxes", scopedKey.Secret, nil), http.StatusOK)
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", scopedKey.Secret, api.CreateSandboxRequest{Name: "blocked"}), http.StatusForbidden)
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodGet, "/api/v1/volumes", scopedKey.Secret, nil), http.StatusForbidden)

	// 3. Horizontal API key isolation: Carol (same tenant as Alice) cannot list or delete Alice's API key!
	carolKeys := decodeBody[api.APIKeyList](t, env.doJSON(t, http.MethodGet, "/api/v1/api-keys", carolTok, nil), http.StatusOK)
	for _, k := range carolKeys.Items {
		if k.ID == scopedKey.APIKey.ID {
			t.Fatal("carol listed alice's API key in same tenant")
		}
	}
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodDelete, "/api/v1/api-keys/"+scopedKey.APIKey.ID, carolTok, nil), http.StatusForbidden)

	// 4. Cross-tenant IDORs: Alice creates Volume, Network, Sandbox, Snapshot, Ingress; Bob cannot reference any of them!
	aliceVol := decodeBody[model.Volume](t, env.doJSON(t, http.MethodPost, "/api/v1/volumes", aliceTok, api.CreateVolumeRequest{
		Name: "alice-vol", Spec: model.VolumeSpec{SizeMB: 100},
	}), http.StatusCreated)
	aliceNet := decodeBody[model.Network](t, env.doJSON(t, http.MethodPost, "/api/v1/networks", aliceTok, api.CreateNetworkRequest{
		Name: "alice-net", Spec: model.NetworkSpec{CIDR: "10.90.1.0/24"},
	}), http.StatusCreated)
	aliceSbx := decodeBody[model.Sandbox](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", aliceTok, api.CreateSandboxRequest{
		Name: "alice-sbx", Spec: model.SandboxSpec{Runtime: model.RuntimeFirecracker},
	}), http.StatusCreated)
	aliceSnap := decodeBody[model.VolumeSnapshot](t, env.doJSON(t, http.MethodPost, "/api/v1/volumes/"+aliceVol.ID+"/snapshots", aliceTok, api.CreateVolumeSnapshotRequest{
		Name: "alice-snap",
	}), http.StatusCreated)
	_ = decodeBody[model.IngressRoute](t, env.doJSON(t, http.MethodPost, "/api/v1/ingress", aliceTok, api.CreateIngressRouteRequest{
		Name: "alice-ing", Spec: model.IngressRouteSpec{SandboxID: aliceSbx.ID, Hostname: "alice.app.test", TargetPort: 8080},
	}), http.StatusCreated)

	// Bob tries to steal Alice's volume via CreateSandbox -> 403.
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", bobTok, api.CreateSandboxRequest{
		Name: "steal-vol", Spec: model.SandboxSpec{Volumes: []model.SandboxVolumeRef{{VolumeID: aliceVol.ID, MountPath: "/mnt"}}},
	}), http.StatusForbidden)
	// Bob tries to attach to Alice's network via CreateSandbox -> 403.
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", bobTok, api.CreateSandboxRequest{
		Name: "steal-net", Spec: model.SandboxSpec{Networks: []model.SandboxNetworkRef{{NetworkID: aliceNet.ID}}},
	}), http.StatusForbidden)
	// Bob tries to steal Alice's volume via CreateJob -> 403.
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/jobs", bobTok, api.CreateJobRequest{
		Name: "steal-job", Spec: model.JobSpec{Template: model.SandboxSpec{Volumes: []model.SandboxVolumeRef{{VolumeID: aliceVol.ID, MountPath: "/mnt"}}}},
	}), http.StatusForbidden)
	// Bob tries to clone Alice's snapshot -> 403.
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/volumes", bobTok, api.CreateVolumeRequest{
		Name: "steal-snap", Spec: model.VolumeSpec{SizeMB: 100, SourceSnapshotID: aliceSnap.ID},
	}), http.StatusForbidden)
	// Bob tries to expose Alice's sandbox via Ingress or PortForward -> 403.
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/ingress", bobTok, api.CreateIngressRouteRequest{
		Name: "steal-ing", Spec: model.IngressRouteSpec{SandboxID: aliceSbx.ID, Hostname: "evil.app.test", TargetPort: 8080},
	}), http.StatusForbidden)
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/port-forwards", bobTok, api.CreatePortForwardRequest{
		Name: "steal-pf", Spec: model.PortForwardSpec{SandboxID: aliceSbx.ID, ListenPort: 9091, TargetPort: 8080},
	}), http.StatusForbidden)

	// Bob creates his own sandbox, then tries to hijack Alice's hostname -> 409.
	bobSbx := decodeBody[model.Sandbox](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", bobTok, api.CreateSandboxRequest{
		Name: "bob-sbx", Spec: model.SandboxSpec{Runtime: model.RuntimeFirecracker},
	}), http.StatusCreated)
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/ingress", bobTok, api.CreateIngressRouteRequest{
		Name: "hijack-host", Spec: model.IngressRouteSpec{SandboxID: bobSbx.ID, Hostname: "alice.app.test", TargetPort: 8080},
	}), http.StatusConflict)

	// Non-admin network egress escalation -> 403.
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/networks", bobTok, api.CreateNetworkRequest{
		Name: "bad-imds", Spec: model.NetworkSpec{CIDR: "10.90.2.0/24", EgressPolicy: model.EgressPolicy{AllowIMDS: true}},
	}), http.StatusForbidden)
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/networks", bobTok, api.CreateNetworkRequest{
		Name: "bad-cidr", Spec: model.NetworkSpec{CIDR: "10.90.2.0/24", EgressPolicy: model.EgressPolicy{AllowedCIDRs: []string{"169.254.0.0/16"}}},
	}), http.StatusForbidden)
	// Overlapping network CIDR -> 409.
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/networks", bobTok, api.CreateNetworkRequest{
		Name: "overlap-net", Spec: model.NetworkSpec{CIDR: "10.90.1.0/24"},
	}), http.StatusConflict)
}

func TestQuotaHardeningConcurrencyAndJWTEdgeCases(t *testing.T) {
	env, _ := newTestEnvWithArtifacts(t, "https://ui.example")
	tntQ, userQ, qTok := env.createTenantAndUser(t, "quota-strict", "quota-user", RoleMember, model.TenantSpec{
		MaxSandboxes: 1,
		MaxVolumes:   1,
		Quota: model.ResourceVector{
			MilliVCPU: 1000,
			MemoryMB:  1024,
			DiskMB:    2048,
		},
	})

	// 1. Negative resources rejected (400).
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", qTok, api.CreateSandboxRequest{
		Name: "neg", Spec: model.SandboxSpec{Resources: model.ResourceRequirements{Requests: model.ResourceVector{MemoryMB: -512}}},
	}), http.StatusBadRequest)

	// 2. Overflow (MaxInt64) rejected (403 quota_exceeded, not wrapped).
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", qTok, api.CreateSandboxRequest{
		Name: "ovf", Spec: model.SandboxSpec{Resources: model.ResourceRequirements{Requests: model.ResourceVector{MemoryMB: math.MaxInt64}}},
	}), http.StatusForbidden)

	// 3. Zero-request + high-limit rejected (403 quota_exceeded).
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", qTok, api.CreateSandboxRequest{
		Name: "lim", Spec: model.SandboxSpec{Resources: model.ResourceRequirements{Limits: model.ResourceVector{MemoryMB: 4096}}},
	}), http.StatusForbidden)

	// 4. Parallel concurrent creates with MaxSandboxes=1 -> exactly 1 succeeds under -race!
	var wg sync.WaitGroup
	var mu sync.Mutex
	createdIDs := make([]string, 0)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp := env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", qTok, api.CreateSandboxRequest{
				Name: "race-" + strconv.Itoa(idx),
				Spec: model.SandboxSpec{Resources: model.ResourceRequirements{Requests: model.ResourceVector{MilliVCPU: 500, MemoryMB: 512, DiskMB: 512}}},
			})
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusCreated {
				var s model.Sandbox
				_ = json.NewDecoder(resp.Body).Decode(&s)
				mu.Lock()
				createdIDs = append(createdIDs, s.ID)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if len(createdIDs) != 1 {
		t.Fatalf("expected exactly 1 sandbox created under MaxSandboxes=1 concurrency, got %d", len(createdIDs))
	}

	// 5. PATCH /sandboxes/{id} exceeding MemoryMB quota -> 403.
	bigSpec := model.SandboxSpec{
		Runtime:   model.RuntimeFirecracker,
		Resources: model.ResourceRequirements{Requests: model.ResourceVector{MilliVCPU: 500, MemoryMB: 2048, DiskMB: 512}},
	}
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodPatch, "/api/v1/sandboxes/"+createdIDs[0], qTok, api.UpdateSandboxRequest{
		Spec: &bigSpec,
	}), http.StatusForbidden)

	// 6. ResizeVolume at MaxVolumes=1 succeeds when within DiskMB (does not falsely fail on MaxVolumes).
	vol := decodeBody[model.Volume](t, env.doJSON(t, http.MethodPost, "/api/v1/volumes", qTok, api.CreateVolumeRequest{
		Name: "v1", Spec: model.VolumeSpec{SizeMB: 512},
	}), http.StatusCreated)
	resized := decodeBody[model.Volume](t, env.doJSON(t, http.MethodPatch, "/api/v1/volumes/"+vol.ID+"/resize", qTok, api.ResizeVolumeRequest{
		SizeMB: 1024,
	}), http.StatusOK)
	if resized.Spec.SizeMB != 1024 {
		t.Fatalf("expected resized 1024, got %d", resized.Spec.SizeMB)
	}
	// DetachVolume malformed JSON -> 400 (never silently detaches all).
	badDetachReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/volumes/"+vol.ID+"/detach", strings.NewReader("{bad json"))
	badDetachReq.Header.Set("Authorization", "Bearer "+qTok)
	badDetachResp, err := http.DefaultClient.Do(badDetachReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badDetachResp.Body.Close()
	if badDetachResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("DetachVolume malformed JSON: got %d want 400", badDetachResp.StatusCode)
	}

	// 7. X-Compute-Tenant: non-admin spoof -> 403; admin impersonate -> 200.
	spoofReq, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/sandboxes", nil)
	spoofReq.Header.Set("Authorization", "Bearer "+qTok)
	spoofReq.Header.Set("X-Compute-Tenant", DefaultTenantID)
	spoofResp, _ := http.DefaultClient.Do(spoofReq)
	_ = spoofResp.Body.Close()
	if spoofResp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin X-Compute-Tenant spoof: got %d want 403", spoofResp.StatusCode)
	}
	adminImpersonateReq, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/sandboxes", nil)
	adminImpersonateReq.Header.Set("Authorization", "Bearer "+env.token)
	adminImpersonateReq.Header.Set("X-Compute-Tenant", tntQ.ID)
	adminImpersonateResp, _ := http.DefaultClient.Do(adminImpersonateReq)
	_ = adminImpersonateResp.Body.Close()
	if adminImpersonateResp.StatusCode != http.StatusOK {
		t.Fatalf("admin X-Compute-Tenant override: got %d want 200", adminImpersonateResp.StatusCode)
	}

	// 8. Overview hides node counts/capacity from non-admin; system handlers conform to pkg/api structs.
	ov := decodeBody[api.ClusterOverview](t, env.doJSON(t, http.MethodGet, "/api/v1/overview", qTok, nil), http.StatusOK)
	if ov.NodesTotal != 0 || !ov.Capacity.IsZero() {
		t.Fatalf("non-admin overview leaked node capacity: %+v", ov)
	}
	health := decodeBody[api.HealthResponse](t, env.doJSON(t, http.MethodGet, "/api/v1/health", "", nil), http.StatusOK)
	if health.Status != "ok" || health.Timestamp.IsZero() {
		t.Fatalf("unexpected health response: %+v", health)
	}
	ver := decodeBody[api.VersionInfo](t, env.doJSON(t, http.MethodGet, "/api/v1/version", "", nil), http.StatusOK)
	if ver.APIVersion != api.APIVersion || ver.Platform == "" {
		t.Fatalf("unexpected version response: %+v", ver)
	}
	caps := decodeBody[api.ClusterCapabilitiesResponse](t, env.doJSON(t, http.MethodGet, "/api/v1/capabilities", qTok, nil), http.StatusOK)
	if len(caps.Features) == 0 {
		t.Fatalf("expected non-empty capabilities features: %+v", caps)
	}

	// 9. Oversized JSON body (>1 MiB) -> 413; CORS disallowed origin not reflected; 404 metrics normalized.
	bigReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/sandboxes", bytes.NewReader(bytes.Repeat([]byte(" "), (1<<20)+100)))
	bigReq.Header.Set("Authorization", "Bearer "+env.token)
	bigResp, _ := http.DefaultClient.Do(bigReq)
	_ = bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized JSON body: got %d want 413", bigResp.StatusCode)
	}

	corsReq, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/health", nil)
	corsReq.Header.Set("Origin", "https://evil.example")
	corsResp, _ := http.DefaultClient.Do(corsReq)
	_ = corsResp.Body.Close()
	if got := corsResp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed CORS origin reflected: %q", got)
	}

	notFoundResp := env.doJSON(t, http.MethodGet, "/nonexistent-unique-card-12345", "", nil)
	_ = notFoundResp.Body.Close()
	mResp := env.doJSON(t, http.MethodGet, "/metrics", "", nil)
	mBody, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if strings.Contains(string(mBody), "nonexistent-unique-card-12345") {
		t.Fatal("unmatched 404 path leaked into Prometheus metrics labels")
	}

	// 10. JWT edge cases: alg:none, missing exp, and deleted user rejected with 401.
	noneHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	nonePayload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + userQ.ID + `","role":"admin","exp":9999999999}`))
	noneTok := noneHdr + "." + nonePayload + "."
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodGet, "/api/v1/auth/me", noneTok, nil), http.StatusUnauthorized)

	noExpTok, err := SignToken([]byte("security-test-jwt-secret"), JWTClaims{Sub: userQ.ID, Role: RoleMember})
	if err != nil {
		t.Fatal(err)
	}
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodGet, "/api/v1/auth/me", noExpTok, nil), http.StatusUnauthorized)

	// Delete userQ -> existing valid JWT MUST immediately fail with 401!
	decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodDelete, "/api/v1/users/"+userQ.ID, env.token, nil), http.StatusOK)
	decodeBody[api.APIError](t, env.doJSON(t, http.MethodGet, "/api/v1/auth/me", qTok, nil), http.StatusUnauthorized)
}
