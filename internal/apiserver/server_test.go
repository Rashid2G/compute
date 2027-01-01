package apiserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/internal/scheduler"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
	"github.com/Rashid2G/compute/scripts"
)

type testEnv struct {
	st      *store.Store
	sched   *scheduler.Scheduler
	metrics *telemetry.ComputeMetrics
	srv     *Server
	ts      *httptest.Server
	token   string
}

func newTestEnv(t *testing.T, rps float64, burst int) *testEnv {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	if _, _, err := BootstrapAdmin(ctx, st, "admin", "secret-pass"); err != nil {
		t.Fatalf("bootstrap admin: %v", err)
	}
	// Idempotent second call.
	if _, _, err := BootstrapAdmin(ctx, st, "admin", "secret-pass"); err != nil {
		t.Fatalf("bootstrap admin second call: %v", err)
	}

	metrics := telemetry.NewComputeMetrics(nil)
	sched := scheduler.New(st, scheduler.Options{Metrics: metrics})
	srv := New(Config{
		Store:        st,
		Scheduler:    sched,
		Metrics:      metrics,
		JWTSecret:    []byte("test-jwt-secret-key-for-unit-tests"),
		TokenTTL:     time.Hour,
		RateLimitRPS: rps,
		RateLimitBst: burst,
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
	return env
}

func (e *testEnv) login(t *testing.T, username, password string) string {
	t.Helper()
	resp := e.doJSON(t, http.MethodPost, "/api/v1/auth/login", "", api.LoginRequest{
		Username: username,
		Password: password,
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("login failed: status=%d body=%s", resp.StatusCode, string(b))
	}
	var lr api.LoginResponse
	if err := json.NewDecoder(resp.Body).Decode(&lr); err != nil {
		t.Fatalf("decode login response: %v", err)
	}
	if lr.Token == "" {
		t.Fatal("empty jwt token")
	}
	if lr.User.PasswordHash != "" {
		t.Fatal("password_hash leaked in login response")
	}
	return lr.Token
}

func (e *testEnv) doJSON(t *testing.T, method, path, token string, body any) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, path, err)
	}
	return resp
}

func decodeBody[T any](t *testing.T, resp *http.Response, wantStatus int) T {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("unexpected status: got %d want %d body=%s", resp.StatusCode, wantStatus, string(raw))
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %T: %v body=%s", out, err, string(raw))
	}
	return out
}

func TestAuthJWTAPIKeyAndRBAC(t *testing.T) {
	env := newTestEnv(t, 0, 0)

	// Unauthenticated request rejected.
	resp := env.doJSON(t, http.MethodGet, "/api/v1/sandboxes", "", nil)
	decodeBody[api.APIError](t, resp, http.StatusUnauthorized)

	// AuthMe succeeds with JWT.
	me := decodeBody[model.User](t, env.doJSON(t, http.MethodGet, "/api/v1/auth/me", env.token, nil), http.StatusOK)
	if me.Username != "admin" || me.PasswordHash != "" {
		t.Fatalf("unexpected me user: %+v", me)
	}

	// Create API key and authenticate with cmp_ Bearer token.
	keyResp := decodeBody[api.CreateAPIKeyResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/api-keys", env.token, api.CreateAPIKeyRequest{
		Name:   "ci-key",
		Scopes: []string{"*"},
	}), http.StatusCreated)
	if !strings.HasPrefix(keyResp.Secret, APIKeyPrefix) {
		t.Fatalf("expected api key prefix %q, got %q", APIKeyPrefix, keyResp.Secret)
	}
	if keyResp.APIKey.KeyHash != "" {
		t.Fatal("key_hash leaked in api key response")
	}

	// API key works on /api/v1/auth/me via Authorization: Bearer and via X-API-Key header.
	me2 := decodeBody[model.User](t, env.doJSON(t, http.MethodGet, "/api/v1/auth/me", keyResp.Secret, nil), http.StatusOK)
	if me2.ID != me.ID {
		t.Fatalf("api key auth user mismatch: got %s want %s", me2.ID, me.ID)
	}
	reqXAPI, err := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/auth/me", nil)
	if err != nil {
		t.Fatalf("new X-API-Key request: %v", err)
	}
	reqXAPI.Header.Set("X-API-Key", keyResp.Secret)
	respXAPI, err := http.DefaultClient.Do(reqXAPI)
	if err != nil {
		t.Fatalf("do X-API-Key request: %v", err)
	}
	me3 := decodeBody[model.User](t, respXAPI, http.StatusOK)
	if me3.ID != me.ID {
		t.Fatalf("X-API-Key auth user mismatch: got %s want %s", me3.ID, me.ID)
	}

	// Create a second tenant + member user to verify RBAC & tenant isolation.
	tnt := decodeBody[model.Tenant](t, env.doJSON(t, http.MethodPost, "/api/v1/tenants", env.token, api.CreateTenantRequest{
		Name: "team-a",
		Spec: model.TenantSpec{
			MaxSandboxes: 1,
			MaxVolumes:   1,
			MaxNetworks:  1,
			Quota: model.ResourceVector{
				MilliVCPU: 2000,
				MemoryMB:  2048,
				DiskMB:    10240,
			},
		},
	}), http.StatusCreated)

	_ = decodeBody[model.User](t, env.doJSON(t, http.MethodPost, "/api/v1/users", env.token, api.CreateUserRequest{
		Username: "alice",
		Email:    "alice@example.com",
		Password: "alice-password",
		Role:     RoleMember,
		TenantID: tnt.ID,
	}), http.StatusCreated)

	aliceToken := env.login(t, "alice", "alice-password")

	// Non-admin cannot create tenants or list/get nodes or users.
	resp = env.doJSON(t, http.MethodPost, "/api/v1/tenants", aliceToken, api.CreateTenantRequest{Name: "forbidden"})
	decodeBody[api.APIError](t, resp, http.StatusForbidden)
	resp = env.doJSON(t, http.MethodGet, "/api/v1/nodes", aliceToken, nil)
	decodeBody[api.APIError](t, resp, http.StatusForbidden)
	resp = env.doJSON(t, http.MethodGet, "/api/v1/nodes/nod_nonexistent", aliceToken, nil)
	decodeBody[api.APIError](t, resp, http.StatusForbidden)
	resp = env.doJSON(t, http.MethodGet, "/api/v1/users", aliceToken, nil)
	decodeBody[api.APIError](t, resp, http.StatusForbidden)
	resp = env.doJSON(t, http.MethodGet, "/api/v1/users/"+me.ID, aliceToken, nil)
	decodeBody[api.APIError](t, resp, http.StatusForbidden)

	// Revoke API key and verify it no longer works.
	decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodDelete, "/api/v1/api-keys/"+keyResp.APIKey.ID, env.token, nil), http.StatusOK)
	resp = env.doJSON(t, http.MethodGet, "/api/v1/auth/me", keyResp.Secret, nil)
	decodeBody[api.APIError](t, resp, http.StatusUnauthorized)
}

func TestQuotaAdmissionAndRateLimiting(t *testing.T) {
	// Burst=2, RPS=0.1 so the 3rd request from the same tenant triggers 429 immediately.
	env := newTestEnv(t, 0.1, 2)

	// Give default tenant burst headroom via a fresh test env for quota testing.
	qenv := newTestEnv(t, 0, 0)
	tnt := decodeBody[model.Tenant](t, qenv.doJSON(t, http.MethodPost, "/api/v1/tenants", qenv.token, api.CreateTenantRequest{
		Name: "quota-tnt",
		Spec: model.TenantSpec{
			MaxSandboxes: 1,
			MaxVolumes:   1,
			MaxNetworks:  1,
			Quota: model.ResourceVector{
				MilliVCPU: 1000,
				MemoryMB:  1024,
				DiskMB:    2048,
			},
		},
	}), http.StatusCreated)

	_ = decodeBody[model.User](t, qenv.doJSON(t, http.MethodPost, "/api/v1/users", qenv.token, api.CreateUserRequest{
		Username: "bob",
		Email:    "bob@example.com",
		Password: "bob-password",
		Role:     RoleMember,
		TenantID: tnt.ID,
	}), http.StatusCreated)
	bobToken := qenv.login(t, "bob", "bob-password")

	// First sandbox fits.
	_ = decodeBody[model.Sandbox](t, qenv.doJSON(t, http.MethodPost, "/api/v1/sandboxes", bobToken, api.CreateSandboxRequest{
		Name: "sbx-1",
		Spec: model.SandboxSpec{
			Runtime: model.RuntimeFirecracker,
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 500, MemoryMB: 512, DiskMB: 1024},
			},
		},
	}), http.StatusCreated)

	// Second sandbox rejected by MaxSandboxes quota (403).
	resp := qenv.doJSON(t, http.MethodPost, "/api/v1/sandboxes", bobToken, api.CreateSandboxRequest{
		Name: "sbx-2",
		Spec: model.SandboxSpec{
			Runtime: model.RuntimeFirecracker,
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 250, MemoryMB: 256, DiskMB: 512},
			},
		},
	})
	errBody := decodeBody[api.APIError](t, resp, http.StatusForbidden)
	if errBody.Code != api.ErrCodeQuotaExceeded {
		t.Fatalf("expected quota_exceeded, got %s", errBody.Code)
	}

	// Per-tenant APF: env allows 2 requests for default tenant, 3rd returns 429.
	if resp := env.doJSON(t, http.MethodGet, "/api/v1/nodes", env.token, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("req 1 expected 200, got %d", resp.StatusCode)
	} else {
		_ = resp.Body.Close()
	}
	if resp := env.doJSON(t, http.MethodGet, "/api/v1/nodes", env.token, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("req 2 expected 200, got %d", resp.StatusCode)
	} else {
		_ = resp.Body.Close()
	}
	resp3 := env.doJSON(t, http.MethodGet, "/api/v1/nodes", env.token, nil)
	err3 := decodeBody[api.APIError](t, resp3, http.StatusTooManyRequests)
	if err3.Code != api.ErrCodeRateLimited {
		t.Fatalf("expected rate_limited, got %s", err3.Code)
	}

	// Another tenant is NOT affected by default tenant's rate limit.
	if !env.srv.Limiter().Allow("tnt_other") {
		t.Fatal("other tenant should not be throttled")
	}
}

func TestFullDomainCRUDAndZeroGetMutations(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	ctx := context.Background()

	// Seed a Ready node so ReserveStart works on sandbox start.
	node := model.Node{
		ObjectMeta: model.ObjectMeta{ID: store.NewNodeID(), Name: "node-1", TenantID: DefaultTenantID},
		Spec:       model.NodeSpec{PoolID: "default"},
		Status: model.NodeStatus{
			Phase:       "Ready",
			Capacity:    model.ResourceVector{MilliVCPU: 4000, MemoryMB: 8192, DiskMB: 100000},
			Allocatable: model.ResourceVector{MilliVCPU: 4000, MemoryMB: 8192, DiskMB: 100000},
		},
	}
	if err := env.st.Create(ctx, model.KindNode, &node); err != nil {
		t.Fatalf("seed node: %v", err)
	}

	// Node GET / PATCH / NodeTokens CRUD.
	_ = decodeBody[api.NodeList](t, env.doJSON(t, http.MethodGet, "/api/v1/nodes", env.token, nil), http.StatusOK)
	_ = decodeBody[model.Node](t, env.doJSON(t, http.MethodPatch, "/api/v1/nodes/"+node.ID, env.token, api.UpdateNodeRequest{
		Labels: map[string]string{"env": "lab"},
	}), http.StatusOK)
	nt := decodeBody[api.CreateNodeTokenResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/node-tokens", env.token, api.CreateNodeTokenRequest{
		Name:      "worker-tok",
		SingleUse: true,
	}), http.StatusCreated)
	if !strings.HasPrefix(nt.Secret, NodeTokenPrefix) {
		t.Fatalf("expected node token prefix, got %q", nt.Secret)
	}
	decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodDelete, "/api/v1/node-tokens/"+nt.Token.ID, env.token, nil), http.StatusOK)

	// Sandbox CRUD + start (via ReserveStart) / stop / pause / resume / hibernate.
	sbx := decodeBody[model.Sandbox](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", env.token, api.CreateSandboxRequest{
		Name: "dev-box",
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateStopped,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu-24.04",
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 4096},
			},
		},
	}), http.StatusCreated)
	if !sbx.HasFinalizer(model.FinalizerSandboxCleanup) {
		t.Fatal("sandbox missing cleanup finalizer")
	}
	// Bind sandbox to node-1 so StartSandbox calls scheduler.Ledger().ReserveStart.
	if _, err := env.st.UpdateBinding(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, model.SandboxBinding{
		NodeID: node.ID, BoundAt: time.Now().UTC(), Epoch: 1,
	}); err != nil {
		t.Fatalf("bind sandbox: %v", err)
	}
	decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/"+sbx.ID+"/start", env.token, nil), http.StatusOK)
	decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/"+sbx.ID+"/pause", env.token, nil), http.StatusOK)
	decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/"+sbx.ID+"/resume", env.token, nil), http.StatusOK)
	decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/"+sbx.ID+"/hibernate", env.token, nil), http.StatusOK)
	decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/"+sbx.ID+"/stop", env.token, nil), http.StatusOK)

	// Podman sandbox rejects hibernate with 400 Bad Request without mutating DesiredState.
	podSbx := decodeBody[model.Sandbox](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", env.token, api.CreateSandboxRequest{
		Name: "pod-box",
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimePodman,
			ImageRef:     "alpine:latest",
		},
	}), http.StatusCreated)
	hibErr := decodeBody[api.APIError](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/"+podSbx.ID+"/hibernate", env.token, nil), http.StatusBadRequest)
	if hibErr.Code != api.ErrCodeBadRequest || !strings.Contains(hibErr.Message, "podman") {
		t.Fatalf("unexpected podman hibernate error: %+v", hibErr)
	}
	podAfter := decodeBody[model.Sandbox](t, env.doJSON(t, http.MethodGet, "/api/v1/sandboxes/"+podSbx.ID, env.token, nil), http.StatusOK)
	if podAfter.Spec.DesiredState != model.DesiredStateRunning {
		t.Fatalf("podman DesiredState mutated on rejected hibernate: got %q", podAfter.Spec.DesiredState)
	}

	// Networks CRUD + endpoints.
	netObj := decodeBody[model.Network](t, env.doJSON(t, http.MethodPost, "/api/v1/networks", env.token, api.CreateNetworkRequest{
		Name: "lan-1",
		Spec: model.NetworkSpec{CIDR: "10.42.0.0/24", VNI: 100, Mode: model.NetworkModeIsolated},
	}), http.StatusCreated)
	_ = decodeBody[api.NetworkEndpointList](t, env.doJSON(t, http.MethodGet, "/api/v1/networks/"+netObj.ID+"/endpoints", env.token, nil), http.StatusOK)

	// Volumes CRUD + resize + snapshot + attach + detach.
	vol := decodeBody[model.Volume](t, env.doJSON(t, http.MethodPost, "/api/v1/volumes", env.token, api.CreateVolumeRequest{
		Name: "data-1",
		Spec: model.VolumeSpec{SizeMB: 1024},
	}), http.StatusCreated)
	vol = decodeBody[model.Volume](t, env.doJSON(t, http.MethodPatch, "/api/v1/volumes/"+vol.ID+"/resize", env.token, api.ResizeVolumeRequest{
		SizeMB: 2048,
	}), http.StatusOK)
	if vol.Spec.SizeMB != 2048 {
		t.Fatalf("expected resized volume 2048, got %d", vol.Spec.SizeMB)
	}
	_ = decodeBody[model.VolumeSnapshot](t, env.doJSON(t, http.MethodPost, "/api/v1/volumes/"+vol.ID+"/snapshots", env.token, api.CreateVolumeSnapshotRequest{
		Name: "snap-1",
	}), http.StatusCreated)
	_ = decodeBody[api.VolumeSnapshotList](t, env.doJSON(t, http.MethodGet, "/api/v1/volumes/"+vol.ID+"/snapshots", env.token, nil), http.StatusOK)
	_ = decodeBody[model.VolumeAttachment](t, env.doJSON(t, http.MethodPost, "/api/v1/volumes/"+vol.ID+"/attach", env.token, api.AttachVolumeRequest{
		SandboxID: sbx.ID, MountPath: "/data",
	}), http.StatusCreated)
	decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/volumes/"+vol.ID+"/detach", env.token, map[string]string{"sandbox_id": sbx.ID}), http.StatusOK)

	// Jobs, Artifacts, Migrations, Ingress, PortForwards CRUD.
	job := decodeBody[model.Job](t, env.doJSON(t, http.MethodPost, "/api/v1/jobs", env.token, api.CreateJobRequest{
		Name: "build-job",
		Spec: model.JobSpec{Command: []string{"echo", "ok"}},
	}), http.StatusCreated)
	art := decodeBody[model.Artifact](t, env.doJSON(t, http.MethodPost, "/api/v1/artifacts", env.token, api.CreateArtifactRequest{
		Name: "base-img",
		Spec: model.ArtifactSpec{Digest: "deadbeef", Kind: model.ArtifactKindRootFSExt4},
	}), http.StatusCreated)
	mig := decodeBody[model.Migration](t, env.doJSON(t, http.MethodPost, "/api/v1/migrations", env.token, api.CreateMigrationRequest{
		Spec: model.MigrationSpec{SandboxID: sbx.ID, Strategy: model.MigrationStrategyCold},
	}), http.StatusCreated)
	ing := decodeBody[model.IngressRoute](t, env.doJSON(t, http.MethodPost, "/api/v1/ingress", env.token, api.CreateIngressRouteRequest{
		Name: "web",
		Spec: model.IngressRouteSpec{SandboxID: sbx.ID, Hostname: "dev.local", TargetPort: 8080},
	}), http.StatusCreated)
	pf := decodeBody[model.PortForward](t, env.doJSON(t, http.MethodPost, "/api/v1/port-forwards", env.token, api.CreatePortForwardRequest{
		Name: "ssh-pf",
		Spec: model.PortForwardSpec{SandboxID: sbx.ID, ListenPort: 2222, TargetPort: 22},
	}), http.StatusCreated)

	// Verify /api/v1/ready reports ready=true alongside status="ready".
	readyResp := decodeBody[api.ReadyResponse](t, env.doJSON(t, http.MethodGet, "/api/v1/ready", "", nil), http.StatusOK)
	if !readyResp.Ready || readyResp.Status != "ready" {
		t.Fatalf("unexpected /api/v1/ready response: %+v", readyResp)
	}

	// Verify ZERO DB mutations across all GET endpoints.
	rvBefore, err := env.st.LatestResourceVersion(ctx)
	if err != nil {
		t.Fatalf("rv before: %v", err)
	}
	getPaths := []string{
		"/api/v1/health",
		"/api/v1/ready",
		"/api/v1/version",
		"/api/v1/capabilities",
		"/api/v1/overview",
		"/api/v1/auth/me",
		"/api/v1/users",
		"/api/v1/tenants",
		"/api/v1/api-keys",
		"/api/v1/audit",
		"/api/v1/nodes",
		"/api/v1/nodes/" + node.ID,
		"/api/v1/node-tokens",
		"/api/v1/sandboxes",
		"/api/v1/sandboxes/" + sbx.ID,
		"/api/v1/networks",
		"/api/v1/networks/" + netObj.ID,
		"/api/v1/networks/" + netObj.ID + "/endpoints",
		"/api/v1/volumes",
		"/api/v1/volumes/" + vol.ID,
		"/api/v1/volumes/" + vol.ID + "/snapshots",
		"/api/v1/jobs",
		"/api/v1/jobs/" + job.ID,
		"/api/v1/artifacts",
		"/api/v1/artifacts/" + art.ID,
		"/api/v1/migrations",
		"/api/v1/migrations/" + mig.ID,
		"/api/v1/ingress",
		"/api/v1/port-forwards",
	}
	for _, p := range getPaths {
		resp := env.doJSON(t, http.MethodGet, p, env.token, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s returned %d", p, resp.StatusCode)
		}
		if resp.Header.Get("X-Request-ID") == "" {
			t.Fatalf("GET %s missing X-Request-ID header", p)
		}
	}
	rvAfter, err := env.st.LatestResourceVersion(ctx)
	if err != nil {
		t.Fatalf("rv after: %v", err)
	}
	if rvAfter != rvBefore {
		t.Fatalf("GET endpoints mutated store resource_version: before=%d after=%d", rvBefore, rvAfter)
	}

	// Verify GET /metrics Prometheus output.
	metricsResp := env.doJSON(t, http.MethodGet, "/metrics", "", nil)
	defer metricsResp.Body.Close()
	metricsBody, _ := io.ReadAll(metricsResp.Body)
	if metricsResp.StatusCode != http.StatusOK {
		t.Fatalf("/metrics status=%d", metricsResp.StatusCode)
	}
	ms := string(metricsBody)
	if !strings.Contains(ms, "compute_http_requests_total") || !strings.Contains(ms, "compute_http_request_duration_seconds") {
		t.Fatalf("metrics output missing expected HTTP metrics:\n%s", ms)
	}

	// Delete remaining resources cleanly.
	for _, path := range []string{
		"/api/v1/port-forwards/" + pf.ID,
		"/api/v1/ingress/" + ing.ID,
		"/api/v1/migrations/" + mig.ID,
		"/api/v1/artifacts/" + art.ID,
		"/api/v1/jobs/" + job.ID,
		"/api/v1/volumes/" + vol.ID,
		"/api/v1/networks/" + netObj.ID,
		"/api/v1/sandboxes/" + sbx.ID,
		"/api/v1/nodes/" + node.ID,
	} {
		decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodDelete, path, env.token, nil), http.StatusOK)
	}
}

func TestWatchWebSocketStreamsLiveEvents(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sinceRV, err := env.st.LatestResourceVersion(ctx)
	if err != nil {
		t.Fatalf("latest rv: %v", err)
	}

	wsURL := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/api/v1/watch?kind=Sandbox&since_rv=" + strconv.FormatInt(sinceRV, 10) + "&token=" + env.token

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial watch ws: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	// Trigger a live Sandbox creation after connecting.
	sbx := decodeBody[model.Sandbox](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", env.token, api.CreateSandboxRequest{
		Name: "watch-box",
		Spec: model.SandboxSpec{Runtime: model.RuntimeFirecracker},
	}), http.StatusCreated)

	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read watch frame: %v", err)
	}
	var frame api.WatchFrame
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatalf("unmarshal watch frame: %v", err)
	}
	if frame.Type != model.WatchEventAdded || frame.Kind != model.KindSandbox || frame.ObjectID != sbx.ID {
		t.Fatalf("unexpected watch frame: %+v", frame)
	}
}

func TestBulkCreateAndBulkActionSandboxes(t *testing.T) {
	env := newTestEnv(t, 0, 0)
	ctx := context.Background()

	// Seed a Ready node so ReserveStart works on bulk start/resume.
	node := model.Node{
		ObjectMeta: model.ObjectMeta{ID: store.NewNodeID(), Name: "bulk-node-1", TenantID: DefaultTenantID},
		Spec:       model.NodeSpec{PoolID: "default"},
		Status: model.NodeStatus{
			Phase:       "Ready",
			Capacity:    model.ResourceVector{MilliVCPU: 8000, MemoryMB: 16384, DiskMB: 200000},
			Allocatable: model.ResourceVector{MilliVCPU: 8000, MemoryMB: 16384, DiskMB: 200000},
		},
	}
	if err := env.st.Create(ctx, model.KindNode, &node); err != nil {
		t.Fatalf("seed node: %v", err)
	}

	// Bulk create count=3.
	bulkResp := decodeBody[api.BulkCreateSandboxesResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/bulk", env.token, api.BulkCreateSandboxesRequest{
		NamePrefix: "dev",
		Count:      3,
		Labels:     map[string]string{"batch": "test"},
		Spec: model.SandboxSpec{
			Runtime:  model.RuntimeFirecracker,
			ImageRef: "ubuntu-24.04",
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 4096},
			},
		},
	}), http.StatusCreated)
	if len(bulkResp.Created) != 3 {
		t.Fatalf("expected 3 created sandboxes, got %d (errors=%+v)", len(bulkResp.Created), bulkResp.Errors)
	}
	if len(bulkResp.Errors) != 0 {
		t.Fatalf("unexpected bulk create errors: %+v", bulkResp.Errors)
	}
	ids := make([]string, 0, len(bulkResp.Created))
	for i, sbx := range bulkResp.Created {
		wantName := "dev-" + strconv.Itoa(i+1)
		if sbx.Name != wantName {
			t.Fatalf("expected name %q, got %q", wantName, sbx.Name)
		}
		ids = append(ids, sbx.ID)
	}

	// Validation: count out of range rejected.
	respBad := env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/bulk", env.token, api.BulkCreateSandboxesRequest{
		NamePrefix: "too-many",
		Count:      51,
		Spec:       model.SandboxSpec{Runtime: model.RuntimeFirecracker},
	})
	decodeBody[api.APIError](t, respBad, http.StatusBadRequest)

	// Bulk stop all 3.
	stopResp := decodeBody[api.BulkSandboxActionResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/bulk-action", env.token, api.BulkSandboxActionRequest{
		Action:     "stop",
		SandboxIDs: ids,
	}), http.StatusOK)
	if stopResp.Action != "stop" || len(stopResp.Succeeded) != 3 || len(stopResp.Errors) != 0 {
		t.Fatalf("unexpected bulk stop response: %+v", stopResp)
	}
	for _, id := range ids {
		sbx := decodeBody[model.Sandbox](t, env.doJSON(t, http.MethodGet, "/api/v1/sandboxes/"+id, env.token, nil), http.StatusOK)
		if sbx.Spec.DesiredState != model.DesiredStateStopped {
			t.Fatalf("expected sandbox %s desired_state=Stopped, got %s", id, sbx.Spec.DesiredState)
		}
	}

	// Bind first sandbox to node-1 to exercise ReserveStart path during bulk start.
	sbx0 := decodeBody[model.Sandbox](t, env.doJSON(t, http.MethodGet, "/api/v1/sandboxes/"+ids[0], env.token, nil), http.StatusOK)
	if _, err := env.st.UpdateBinding(ctx, model.KindSandbox, sbx0.ID, sbx0.ResourceVersion, model.SandboxBinding{
		NodeID: node.ID, BoundAt: time.Now().UTC(), Epoch: 1,
	}); err != nil {
		t.Fatalf("bind sandbox: %v", err)
	}

	startResp := decodeBody[api.BulkSandboxActionResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/bulk-action", env.token, api.BulkSandboxActionRequest{
		Action:     "start",
		SandboxIDs: ids,
	}), http.StatusOK)
	if startResp.Action != "start" || len(startResp.Succeeded) != 3 || len(startResp.Errors) != 0 {
		t.Fatalf("unexpected bulk start response: %+v", startResp)
	}

	// Bulk delete all 3.
	delResp := decodeBody[api.BulkSandboxActionResponse](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/bulk-action", env.token, api.BulkSandboxActionRequest{
		Action:     "delete",
		SandboxIDs: ids,
	}), http.StatusOK)
	if delResp.Action != "delete" || len(delResp.Succeeded) != 3 || len(delResp.Errors) != 0 {
		t.Fatalf("unexpected bulk delete response: %+v", delResp)
	}

	// Validation: unknown action rejected.
	respBadAction := env.doJSON(t, http.MethodPost, "/api/v1/sandboxes/bulk-action", env.token, api.BulkSandboxActionRequest{
		Action:     "explode",
		SandboxIDs: ids,
	})
	decodeBody[api.APIError](t, respBadAction, http.StatusBadRequest)
}

func TestPublicJoinInstallScriptAndDownloadsMirror(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	dataDir := t.TempDir()
	downloadsDir := filepath.Join(dataDir, "downloads")
	legacyDownloadsDir := filepath.Join(dataDir, "data", "downloads")
	if err := os.MkdirAll(downloadsDir, 0o755); err != nil {
		t.Fatalf("mkdir downloads: %v", err)
	}
	if err := os.MkdirAll(legacyDownloadsDir, 0o755); err != nil {
		t.Fatalf("mkdir legacy downloads: %v", err)
	}

	otherArch := "arm64"
	if runtime.GOARCH == "arm64" {
		otherArch = "amd64"
	}

	// 1. Seed a binary + explicit .sha256 in DownloadsDir for otherArch.
	workerFile := "compute-worker-linux-" + otherArch
	workerBytes := []byte("ELF-fake-worker-binary-payload")
	workerSum := sha256.Sum256(workerBytes)
	workerSHALine := hex.EncodeToString(workerSum[:]) + "  " + workerFile + "\n"
	if err := os.WriteFile(filepath.Join(downloadsDir, workerFile), workerBytes, 0o755); err != nil {
		t.Fatalf("write worker binary: %v", err)
	}
	if err := os.WriteFile(filepath.Join(downloadsDir, workerFile+".sha256"), []byte(workerSHALine), 0o644); err != nil {
		t.Fatalf("write worker sha256: %v", err)
	}

	// 2. Seed a binary only in <DataDir>/data/downloads (no .sha256 file on disk) to test legacy fallback + on-the-fly checksum.
	cliFile := "compute-linux-" + otherArch
	cliBytes := []byte("ELF-fake-cli-binary-payload")
	cliSum := sha256.Sum256(cliBytes)
	cliExpectedSHA := hex.EncodeToString(cliSum[:]) + "  " + cliFile + "\n"
	if err := os.WriteFile(filepath.Join(legacyDownloadsDir, cliFile), cliBytes, 0o755); err != nil {
		t.Fatalf("write legacy cli binary: %v", err)
	}

	// 3. Seed a fake compute-agent in PATH (and NOT in DownloadsDir) to test runtime.GOARCH local binary + on-the-fly .sha256 fallback.
	fakePathDir := t.TempDir()
	agentBytes := []byte("ELF-fake-local-agent-binary")
	agentSum := sha256.Sum256(agentBytes)
	if err := os.WriteFile(filepath.Join(fakePathDir, "compute-agent"), agentBytes, 0o755); err != nil {
		t.Fatalf("write fake compute-agent: %v", err)
	}
	t.Setenv("PATH", fakePathDir)

	srv := New(Config{
		Store:         st,
		Scheduler:     scheduler.New(st, scheduler.Options{}),
		Metrics:       telemetry.NewComputeMetrics(nil),
		JWTSecret:     []byte("test-jwt-secret"),
		TokenTTL:      time.Hour,
		DownloadsDir:  downloadsDir,
		InstallScript: scripts.InstallSH,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Public GET /api/v1/join/install.sh (no auth token).
	resp, err := noRedirectClient.Get(ts.URL + "/api/v1/join/install.sh")
	if err != nil {
		t.Fatalf("GET install.sh: %v", err)
	}
	scriptBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("install.sh status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/x-shellscript") {
		t.Fatalf("install.sh Content-Type = %q, want text/x-shellscript", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("install.sh Cache-Control = %q, want no-store", cc)
	}
	if len(scriptBody) == 0 || !bytes.Equal(scriptBody, scripts.InstallSH) {
		t.Fatalf("install.sh body mismatch (len=%d)", len(scriptBody))
	}

	// Valid binary & .sha256 from DownloadsDir (unauthenticated).
	resp, err = noRedirectClient.Get(ts.URL + "/api/v1/downloads/" + workerFile)
	if err != nil {
		t.Fatalf("GET %s: %v", workerFile, err)
	}
	gotWorker, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotWorker, workerBytes) {
		t.Fatalf("GET %s: status=%d len=%d", workerFile, resp.StatusCode, len(gotWorker))
	}

	resp, err = noRedirectClient.Get(ts.URL + "/api/v1/downloads/" + workerFile + ".sha256")
	if err != nil {
		t.Fatalf("GET %s.sha256: %v", workerFile, err)
	}
	gotWorkerSHA, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(gotWorkerSHA) != workerSHALine {
		t.Fatalf("GET %s.sha256: status=%d body=%q want %q", workerFile, resp.StatusCode, string(gotWorkerSHA), workerSHALine)
	}

	// Legacy <DataDir>/data/downloads fallback + computed .sha256.
	resp, err = noRedirectClient.Get(ts.URL + "/api/v1/downloads/" + cliFile)
	if err != nil {
		t.Fatalf("GET %s: %v", cliFile, err)
	}
	gotCLI, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotCLI, cliBytes) {
		t.Fatalf("GET %s: status=%d", cliFile, resp.StatusCode)
	}

	resp, err = noRedirectClient.Get(ts.URL + "/api/v1/downloads/" + cliFile + ".sha256")
	if err != nil {
		t.Fatalf("GET %s.sha256: %v", cliFile, err)
	}
	gotCLISHA, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(gotCLISHA) != cliExpectedSHA {
		t.Fatalf("GET %s.sha256: status=%d body=%q want %q", cliFile, resp.StatusCode, string(gotCLISHA), cliExpectedSHA)
	}

	// runtime.GOARCH fallback to PATH binary + on-the-fly .sha256.
	hostAgentFile := "compute-agent-linux-" + runtime.GOARCH
	hostAgentExpectedSHA := hex.EncodeToString(agentSum[:]) + "  " + hostAgentFile + "\n"
	resp, err = noRedirectClient.Get(ts.URL + "/api/v1/downloads/" + hostAgentFile)
	if err != nil {
		t.Fatalf("GET %s: %v", hostAgentFile, err)
	}
	gotAgent, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(gotAgent, agentBytes) {
		t.Fatalf("GET %s: status=%d", hostAgentFile, resp.StatusCode)
	}

	resp, err = noRedirectClient.Get(ts.URL + "/api/v1/downloads/" + hostAgentFile + ".sha256")
	if err != nil {
		t.Fatalf("GET %s.sha256: %v", hostAgentFile, err)
	}
	gotAgentSHA, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(gotAgentSHA) != hostAgentExpectedSHA {
		t.Fatalf("GET %s.sha256: status=%d body=%q want %q", hostAgentFile, resp.StatusCode, string(gotAgentSHA), hostAgentExpectedSHA)
	}

	// Missing foreign architecture (not in DownloadsDir, arch != runtime.GOARCH) -> 404.
	missingArchFile := "compute-agent-linux-" + otherArch
	resp, err = noRedirectClient.Get(ts.URL + "/api/v1/downloads/" + missingArchFile)
	if err != nil {
		t.Fatalf("GET %s: %v", missingArchFile, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET %s expected 404, got %d", missingArchFile, resp.StatusCode)
	}

	// Disallowed filenames and path traversal attempts -> 400 or 404 (never 200).
	badPaths := []string{
		"/api/v1/downloads/computed-linux-amd64",
		"/api/v1/downloads/compute.db",
		"/api/v1/downloads/compute-worker-darwin-arm64",
		"/api/v1/downloads/compute-worker-linux-386",
		"/api/v1/downloads/compute-worker-linux-amd64.tar.gz",
		"/api/v1/downloads/..%2fcompute.db",
		"/api/v1/downloads/..%2f..%2fetc%2fpasswd",
		"/api/v1/downloads/%2e%2e%2fsecret",
		"/api/v1/downloads/..",
	}
	for _, p := range badPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s expected 400 or 404, got %d body=%s", p, rec.Code, rec.Body.String())
		}
	}
}

func TestDeleteNodeProtectedWhenSandboxesBound(t *testing.T) {
	env := newTestEnv(t, 100, 100)
	ctx := context.Background()

	node := &model.Node{
		ObjectMeta: model.ObjectMeta{ID: "nod_del_guard", Name: "guard-node", TenantID: "tnt_default"},
		Status:     model.NodeStatus{Phase: "Ready"},
	}
	if err := env.st.Create(ctx, model.KindNode, node); err != nil {
		t.Fatalf("create node: %v", err)
	}

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_del_guard", Name: "bound-sbx", TenantID: "tnt_default"},
		Spec: model.SandboxSpec{
			Runtime:      model.RuntimePodman,
			DesiredState: model.DesiredStateRunning,
		},
		Binding: &model.SandboxBinding{NodeID: node.ID, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := env.st.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	doDelete := func(path string) *http.Response {
		req, err := http.NewRequest(http.MethodDelete, env.ts.URL+path, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+env.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("DELETE %s: %v", path, err)
		}
		return resp
	}

	// 1. Missing node -> 404.
	resp := doDelete("/api/v1/nodes/nod_missing")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing node, got %d", resp.StatusCode)
	}

	// 2. Bound sandbox present -> 409 Conflict.
	resp = doDelete("/api/v1/nodes/" + node.ID)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for node with bound sandbox, got %d body=%s", resp.StatusCode, string(body))
	}

	// 3. Delete sandbox, then DELETE node -> 200 OK.
	if _, err := env.st.Delete(ctx, model.KindSandbox, sbx.ID); err != nil {
		t.Fatalf("delete sandbox: %v", err)
	}
	resp = doDelete("/api/v1/nodes/" + node.ID)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after sandbox removed, got %d", resp.StatusCode)
	}

	// 4. Recreate node + bound sandbox, DELETE with ?force=true -> 200 OK.
	node2 := &model.Node{
		ObjectMeta: model.ObjectMeta{ID: "nod_del_force", Name: "force-node", TenantID: "tnt_default"},
		Status:     model.NodeStatus{Phase: "Ready"},
	}
	if err := env.st.Create(ctx, model.KindNode, node2); err != nil {
		t.Fatalf("create node2: %v", err)
	}
	sbx2 := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_del_force", Name: "bound-sbx-2", TenantID: "tnt_default"},
		Spec:       model.SandboxSpec{Runtime: model.RuntimePodman, DesiredState: model.DesiredStateRunning},
		Binding:    &model.SandboxBinding{NodeID: node2.ID, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := env.st.Create(ctx, model.KindSandbox, sbx2); err != nil {
		t.Fatalf("create sbx2: %v", err)
	}
	resp = doDelete("/api/v1/nodes/" + node2.ID + "?force=true")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with ?force=true, got %d", resp.StatusCode)
	}
}

func TestDeleteUnboundPendingSandboxHardDeletesImmediately(t *testing.T) {
	env := newTestEnv(t, 0, 0)

	// Create an unbound Pending sandbox (no nodes exist, so Binding == nil and FinalizerSandboxCleanup is set).
	created := decodeBody[model.Sandbox](t, env.doJSON(t, http.MethodPost, "/api/v1/sandboxes", env.token, api.CreateSandboxRequest{
		Name: "unbound-pending-sbx",
		Spec: model.SandboxSpec{
			Runtime:      model.RuntimeFirecracker,
			DesiredState: model.DesiredStateRunning,
		},
	}), http.StatusCreated)
	if created.Binding != nil {
		t.Fatalf("expected unbound sandbox, got binding=%+v", created.Binding)
	}
	if !created.HasFinalizer(model.FinalizerSandboxCleanup) {
		t.Fatalf("expected %s finalizer on newly created sandbox", model.FinalizerSandboxCleanup)
	}

	// DELETE should strip FinalizerSandboxCleanup and hard-delete immediately.
	delResp := decodeBody[api.ActionResponse](t, env.doJSON(t, http.MethodDelete, "/api/v1/sandboxes/"+created.ID, env.token, nil), http.StatusOK)
	if delResp.Action != "delete" {
		t.Fatalf("expected immediate hard-delete action=%q, got %q", "delete", delResp.Action)
	}

	// Subsequent GET must return 404 Not Found (not stuck in Terminating).
	getResp := env.doJSON(t, http.MethodGet, "/api/v1/sandboxes/"+created.ID, env.token, nil)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after deleting unbound Pending sandbox, got %d", getResp.StatusCode)
	}
}
