package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/pkg/model"
)

func TestAllInOneStartupAndPipeRegistration(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultControlPlaneConfig()
	cfg.Mode = config.ModeAllInOne
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DataDir = tmp
	cfg.DBPath = filepath.Join(tmp, "compute.db")
	cfg.ArtifactsDir = filepath.Join(tmp, "artifacts")
	cfg.Node.StateDir = filepath.Join(tmp, "node")
	cfg.Node.PodmanStorageDir = filepath.Join(tmp, "node", "podman")
	cfg.Node.NodeName = "test-local"
	cfg.AdminPassword = "test-admin-password"
	cfg.JWTSecret = "test-jwt-secret-key"
	cfg.NoHostNet = true
	cfg.LogLevel = "error"
	cfg.NormalizeDerived()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addrCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx, cfg, func(addr string) {
			addrCh <- addr
		})
	}()

	var baseURL string
	select {
	case addr := <-addrCh:
		baseURL = "http://" + addr
	case err := <-errCh:
		t.Fatalf("computed exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for computed listener")
	}

	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()

	// /api/v1/health
	resp, err := client.Get(baseURL + "/api/v1/health")
	if err != nil {
		t.Fatalf("GET /api/v1/health: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/health status = %d, want 200", resp.StatusCode)
	}

	// /api/v1/ready
	resp, err = client.Get(baseURL + "/api/v1/ready")
	if err != nil {
		t.Fatalf("GET /api/v1/ready: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/ready status = %d, want 200", resp.StatusCode)
	}

	// /metrics
	resp, err = client.Get(baseURL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	metricsBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(metricsBody) == 0 {
		t.Fatalf("GET /metrics status=%d len=%d", resp.StatusCode, len(metricsBody))
	}

	// Login and verify the embedded nodeagent auto-registered over PipeTransport.
	loginResp, err := client.Post(
		baseURL+"/api/v1/auth/login",
		"application/json",
		strings.NewReader(`{"username":"admin","password":"test-admin-password"}`),
	)
	if err != nil {
		t.Fatalf("POST /api/v1/auth/login: %v", err)
	}
	var loginPayload struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginPayload)
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK || loginPayload.Token == "" {
		t.Fatalf("login failed: status=%d", loginResp.StatusCode)
	}

	deadline := time.Now().Add(5 * time.Second)
	var registered bool
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/nodes", nil)
		req.Header.Set("Authorization", "Bearer "+loginPayload.Token)
		r, err := client.Do(req)
		if err == nil && r.StatusCode == http.StatusOK {
			var list struct {
				Items []model.Node `json:"items"`
			}
			_ = json.NewDecoder(r.Body).Decode(&list)
			_ = r.Body.Close()
			for _, n := range list.Items {
				if n.ID == "nod_local" || n.Name == "test-local" {
					registered = true
					break
				}
			}
			if registered {
				break
			}
		} else if r != nil {
			_ = r.Body.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !registered {
		t.Fatal("embedded nodeagent did not auto-register over PipeTransport within 5s")
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil && err != context.Canceled {
			t.Fatalf("shutdown returned unexpected error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for computed graceful shutdown")
	}
}

func TestParseFlagsRejectsUnknownSubcommand(t *testing.T) {
	if _, err := parseFlags([]string{"service", "--help"}); err == nil {
		t.Fatal("expected parseFlags to reject unknown subcommand \"service\"")
	}
}
