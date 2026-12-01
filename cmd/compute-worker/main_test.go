package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

	// Simulate authenticated control plane WS handshake and worker.drain/undrain.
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

		// Trigger drain, hold briefly, then undrain until context closes.
		time.Sleep(150 * time.Millisecond)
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
		deadline := time.Now().Add(3 * time.Second)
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
