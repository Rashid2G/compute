package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/worker"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
)

func TestWorkerHealthHandlerStates(t *testing.T) {
	client := &worker.Client{}
	h := newWorkerHealthHandler(client)

	// Disconnected -> /healthz 200, /readyz 503 not_ready
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /healthz 200 when disconnected, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected /readyz 503 when disconnected, got %d", rec.Code)
	}

	// Simulate authenticated control plane WS handshake and worker.drain.
	triggerDrain := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		// Read worker.hello
		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}
		ack, _ := json.Marshal(api.WorkerHelloAck{
			WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.hello_ack", WorkerID: "wrk-test-1"},
			Accepted:      true,
			PoolID:        "default",
		})
		if err := conn.Write(r.Context(), websocket.MessageText, ack); err != nil {
			return
		}

		// Wait until the test has observed the healthy connected state before sending drain.
		select {
		case <-triggerDrain:
		case <-r.Context().Done():
			return
		}
		drainMsg, _ := json.Marshal(api.WorkerDrain{
			WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.drain", WorkerID: "wrk-test-1"},
			Reason:        "maintenance",
		})
		_ = conn.Write(r.Context(), websocket.MessageText, drainMsg)

		<-r.Context().Done()
	}))
	defer srv.Close()

	client = &worker.Client{
		Config: worker.Config{
			ControlPlaneURL: srv.URL,
			Name:            "test-worker",
			Token:           "tok-test",
			HealthListen:    "-",
		},
	}
	h = newWorkerHealthHandler(client)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	waitUntil := func(cond func() bool, msg string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatal(msg)
	}

	waitUntil(func() bool { return client.Connected() && !client.Draining() }, "client did not connect")

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /readyz 200 when connected, got %d (%s)", rec.Code, rec.Body.String())
	}

	close(triggerDrain)
	waitUntil(func() bool { return client.Draining() }, "client did not enter draining state")

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected /readyz 503 when draining, got %d", rec.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("invalid readyz JSON: %v", err)
	}
	if payload["status"] != "draining" {
		t.Fatalf("expected readyz status=draining, got %v", payload["status"])
	}
}

func TestWorkerCheckConfigDefaults(t *testing.T) {
	cfg := workerCheckConfig(worker.Config{
		StateDir:       "/tmp/worker-state",
		ImagesDir:      "/tmp/worker-images",
		FirecrackerBin: "/usr/local/bin/firecracker",
		JailerEnabled:  true,
		JailerBinary:   "/usr/local/bin/jailer",
	})
	if cfg.DBPath != filepath.Join("/tmp/worker-state", "worker.db") {
		t.Fatalf("unexpected DBPath: %q", cfg.DBPath)
	}
	if cfg.VMsDir != filepath.Join("/tmp/worker-state", "vms") {
		t.Fatalf("unexpected VMsDir: %q", cfg.VMsDir)
	}
	if cfg.SSHKeyPath != filepath.Join("/tmp/worker-images", "ssh", "id_ed25519") {
		t.Fatalf("unexpected SSHKeyPath: %q", cfg.SSHKeyPath)
	}
	if cfg.BridgeName != "mft3br0" {
		t.Fatalf("unexpected default BridgeName: %q", cfg.BridgeName)
	}
	if !cfg.JailerEnabled || cfg.JailerBinary != "/usr/local/bin/jailer" {
		t.Fatalf("unexpected jailer settings: %+v", cfg)
	}
}

func TestWorkerCgroupParent(t *testing.T) {
	if got := workerCgroupParent(worker.Config{Name: "phys-w1"}); got != "/sys/fs/cgroup/compute-worker-phys-w1" {
		t.Fatalf("got %q, want /sys/fs/cgroup/compute-worker-phys-w1", got)
	}
	if got := workerCgroupParent(worker.Config{Name: "bad/name space"}); got != "/sys/fs/cgroup/compute-worker-bad-name-space" {
		t.Fatalf("got %q, want /sys/fs/cgroup/compute-worker-bad-name-space", got)
	}
	if got := workerCgroupParent(worker.Config{Name: "phys-w1", CgroupParent: "/sys/fs/cgroup/custom"}); got != "/sys/fs/cgroup/custom" {
		t.Fatalf("got %q, want /sys/fs/cgroup/custom", got)
	}
}

func writeTestServerCA(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	cert := srv.Certificate()
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	var buf bytes.Buffer
	if err := pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}); err != nil {
		t.Fatalf("encode test CA cert: %v", err)
	}
	if err := os.WriteFile(caPath, buf.Bytes(), 0600); err != nil {
		t.Fatalf("write test CA cert: %v", err)
	}
	return caPath
}

func TestJoinClusterSaveLoadAndNoSecretLeak(t *testing.T) {
	const joinToken = "cmpj_super_secret_join_token_123"
	const nodeCred = "cmpn_super_secret_node_cred_456"

	var gotReq map[string]any
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/nodes/join" {
			http.Error(w, "unexpected route", http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"node_id":           "node-abc123",
			"name":              "worker-edge-1",
			"pool_id":           "containers",
			"credential":        nodeCred,
			"control_plane_url": "https://" + r.Host,
			"ws_url":            "wss://" + r.Host + "/api/v1/worker/connect",
		})
	}))
	defer srv.Close()

	caPath := writeTestServerCA(t, srv)
	credsDir := filepath.Join(t.TempDir(), "nested-creds")
	credsPath := filepath.Join(credsDir, "credentials.json")

	// Without --cacert, self-signed TLS server must be rejected (no InsecureSkipVerify).
	if _, err := worker.JoinCluster(context.Background(), worker.JoinOptions{
		ControlPlaneURL: srv.URL,
		JoinToken:       joinToken,
		Name:            "worker-edge-1",
	}); err == nil {
		t.Fatal("expected TLS verification failure without custom CA cert")
	}

	var out bytes.Buffer
	creds, err := executeJoin(context.Background(), worker.JoinOptions{
		ControlPlaneURL: srv.URL,
		JoinToken:       joinToken,
		Name:            "worker-edge-1",
		CACertPath:      caPath,
		WGPublicKey:     "wg-pub-key",
		WGEndpoint:      "10.0.0.5:51820",
		Runtimes: map[string]api.RuntimeCapability{
			"podman": {Kind: "podman", Available: true},
		},
	}, credsPath, "", &out)
	if err != nil {
		t.Fatalf("executeJoin failed: %v", err)
	}

	if gotReq["token"] != joinToken || gotReq["name"] != "worker-edge-1" {
		t.Fatalf("unexpected join request identity: %+v", gotReq)
	}
	if gotReq["wg_public_key"] != "wg-pub-key" || gotReq["wg_endpoint"] != "10.0.0.5:51820" {
		t.Fatalf("unexpected wireguard fields: %+v", gotReq)
	}
	if gotReq["arch"] == "" || gotReq["agent_version"] == "" {
		t.Fatalf("expected arch and agent_version in join request: %+v", gotReq)
	}
	if _, ok := gotReq["runtimes"]; !ok {
		t.Fatalf("expected runtimes in join request")
	}
	if _, ok := gotReq["capabilities"]; !ok {
		t.Fatalf("expected capabilities in join request")
	}

	// Stdout must never contain the raw join token or bearer credential.
	printed := out.String()
	if strings.Contains(printed, joinToken) {
		t.Fatalf("join output leaked join token: %q", printed)
	}
	if strings.Contains(printed, nodeCred) {
		t.Fatalf("join output leaked node credential: %q", printed)
	}
	if !strings.Contains(printed, "node-abc123") || !strings.Contains(printed, credsPath) {
		t.Fatalf("expected node ID and creds path in output, got %q", printed)
	}

	// Verify file permissions are 0600 and parent dir is 0700.
	dirInfo, err := os.Stat(credsDir)
	if err != nil {
		t.Fatalf("stat creds dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0700 {
		t.Fatalf("creds dir perm = %o, want 0700", perm)
	}
	fileInfo, err := os.Stat(credsPath)
	if err != nil {
		t.Fatalf("stat creds file: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0600 {
		t.Fatalf("creds file perm = %o, want 0600", perm)
	}

	// Verify join token is never persisted to disk.
	raw, err := os.ReadFile(credsPath)
	if err != nil {
		t.Fatalf("read creds file: %v", err)
	}
	if strings.Contains(string(raw), joinToken) {
		t.Fatalf("persisted credentials file must not contain join token: %s", string(raw))
	}

	loaded, err := worker.LoadCredentials(credsPath)
	if err != nil {
		t.Fatalf("LoadCredentials failed: %v", err)
	}
	if loaded.NodeID != creds.NodeID || loaded.Name != "worker-edge-1" || loaded.PoolID != "containers" || loaded.Credential != nodeCred {
		t.Fatalf("loaded credentials mismatch: %+v", loaded)
	}
	if loaded.ControlPlaneURL != srv.URL || loaded.JoinedAt.IsZero() {
		t.Fatalf("unexpected control plane URL or JoinedAt: %+v", loaded)
	}
	if loaded.CACertPath != caPath {
		t.Fatalf("loaded.CACertPath = %q, want %q", loaded.CACertPath, caPath)
	}
}

func TestApplyCredentialsToConfigCACertPrecedence(t *testing.T) {
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	if err := worker.SaveCredentials(credsPath, &worker.NodeCredentials{
		NodeID:          "nod_1",
		Name:            "edge-1",
		PoolID:          "default",
		ControlPlaneURL: "https://cp.example.test",
		Credential:      "cmpn_abc",
		CACertPath:      "/etc/compute-worker/ca.pem",
		JoinedAt:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}

	// Automatically loads persisted ca_cert_path when config has none.
	cfg := worker.Config{CredentialsFile: credsPath}
	if err := applyCredentialsToConfig(&cfg, false); err != nil {
		t.Fatalf("applyCredentialsToConfig: %v", err)
	}
	if cfg.CACertPath != "/etc/compute-worker/ca.pem" {
		t.Fatalf("cfg.CACertPath = %q, want /etc/compute-worker/ca.pem", cfg.CACertPath)
	}

	// Explicit --cacert / COMPUTE_CA_CERT overrides persisted ca_cert_path.
	cfgOverride := worker.Config{
		CredentialsFile: credsPath,
		CACertPath:      "/custom/override-ca.pem",
	}
	if err := applyCredentialsToConfig(&cfgOverride, false); err != nil {
		t.Fatalf("applyCredentialsToConfig override: %v", err)
	}
	if cfgOverride.CACertPath != "/custom/override-ca.pem" {
		t.Fatalf("cfgOverride.CACertPath = %q, want /custom/override-ca.pem", cfgOverride.CACertPath)
	}
}

func TestLoadCredentialsValidation(t *testing.T) {
	dir := t.TempDir()

	missingCred := filepath.Join(dir, "missing-cred.json")
	if err := os.WriteFile(missingCred, []byte(`{"control_plane_url":"https://cp.example"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.LoadCredentials(missingCred); err == nil {
		t.Fatal("expected error for missing credential")
	}

	missingCP := filepath.Join(dir, "missing-cp.json")
	if err := os.WriteFile(missingCP, []byte(`{"credential":"cmpn_abc"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.LoadCredentials(missingCP); err == nil {
		t.Fatal("expected error for missing control_plane_url")
	}
}

func TestReconnectLoadsPersistedCredentials(t *testing.T) {
	const nodeCred = "cmpn_persisted_reconnect_789"

	var (
		gotAuth       string
		gotWorkerName string
		gotWorkerID   string
		gotLegacyTok  string
		gotHello      api.WorkerHello
	)
	done := make(chan struct{}, 1)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotWorkerName = r.Header.Get("X-Worker-Name")
		gotWorkerID = r.Header.Get("X-Worker-ID")
		gotLegacyTok = r.Header.Get("X-Worker-Token")

		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		_, b, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = json.Unmarshal(b, &gotHello)

		ack, _ := json.Marshal(api.WorkerHelloAck{
			WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.hello_ack", WorkerID: "node-reconnect-1"},
			Accepted:      true,
			PoolID:        "podman-pool",
		})
		_ = conn.Write(r.Context(), websocket.MessageText, ack)
		select {
		case done <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	caPath := writeTestServerCA(t, srv)
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	if err := worker.SaveCredentials(credsPath, &worker.NodeCredentials{
		NodeID:          "node-reconnect-1",
		Name:            "edge-worker-9",
		PoolID:          "podman-pool",
		ControlPlaneURL: srv.URL,
		WSURL:           "wss" + strings.TrimPrefix(srv.URL, "https") + "/api/v1/worker/connect",
		Credential:      nodeCred,
		JoinedAt:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("SaveCredentials failed: %v", err)
	}

	// Verify run-command config helper hydrates persisted fields without any join token.
	cfg := worker.Config{
		CredentialsFile: credsPath,
		CACertPath:      caPath,
		Name:            "default-hostname",
	}
	if err := applyCredentialsToConfig(&cfg, false); err != nil {
		t.Fatalf("applyCredentialsToConfig failed: %v", err)
	}
	if cfg.WorkerID != "node-reconnect-1" || cfg.Name != "edge-worker-9" || cfg.PoolID != "podman-pool" || cfg.ControlPlaneURL != srv.URL || cfg.Token != nodeCred {
		t.Fatalf("unexpected hydrated config: %+v", cfg)
	}

	// Also verify worker.Client.Run loads CredentialsFile directly when ControlPlaneURL/Token are empty.
	client := &worker.Client{
		Config: worker.Config{
			CredentialsFile: credsPath,
			CACertPath:      caPath,
			HealthListen:    "-",
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not authenticate with persisted credentials")
	}

	if gotAuth != "Bearer "+nodeCred {
		t.Fatalf("Authorization header = %q, want %q", gotAuth, "Bearer "+nodeCred)
	}
	if gotLegacyTok != "" {
		t.Fatalf("expected no X-Worker-Token header when using bearer credential, got %q", gotLegacyTok)
	}
	if gotWorkerName != "edge-worker-9" {
		t.Fatalf("X-Worker-Name = %q, want edge-worker-9", gotWorkerName)
	}
	if gotWorkerID != "node-reconnect-1" {
		t.Fatalf("X-Worker-ID = %q, want node-reconnect-1", gotWorkerID)
	}
	if gotHello.WorkerID != "node-reconnect-1" || gotHello.Name != "edge-worker-9" || gotHello.PoolID != "podman-pool" {
		t.Fatalf("unexpected hello payload: %+v", gotHello)
	}
}
