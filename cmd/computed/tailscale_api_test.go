package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/tailscale"
	"github.com/Rashid2G/compute/pkg/api"
)

type stubTailscaleRunner struct {
	serveJSON string
	calls     [][]string
}

func (r *stubTailscaleRunner) LookPath(_ string) (string, error) {
	return "/usr/bin/tailscale", nil
}

func (r *stubTailscaleRunner) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string(nil), args...))
	if len(args) >= 2 && args[0] == "status" {
		return []byte(`{
			"BackendState": "Running",
			"Self": {
				"DNSName": "compute-box.tail1234.ts.net.",
				"TailscaleIPs": ["100.64.2.15"]
			}
		}`), nil
	}
	if len(args) >= 3 && args[0] == "serve" && args[1] == "status" {
		if r.serveJSON == "" {
			return []byte(`{}`), nil
		}
		return []byte(r.serveJSON), nil
	}
	if len(args) == 5 && args[0] == "serve" && args[1] == "--bg" && args[2] == "--yes" {
		port := strings.TrimPrefix(args[3], "--https=")
		r.serveJSON = `{"Web":{"compute-box.tail1234.ts.net:` + port + `":{"Handlers":{"/":{"Proxy":"` + args[4] + `"}}}}}`
		return nil, nil
	}
	if len(args) == 3 && args[0] == "serve" && args[2] == "off" {
		r.serveJSON = `{}`
		return nil, nil
	}
	return nil, errors.New("unexpected args")
}

func TestValidateStartupConfig_TailscaleServeSecurity(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.ListenAddr = "127.0.0.1:18080"
	cfg.Server.TailscaleServe = true

	// Default password "admin" must be rejected even on loopback when TailscaleServe is enabled.
	cfg.Server.AuthEnabled = true
	cfg.Server.AdminPassword = "admin"
	if err := validateStartupConfig(cfg); err == nil {
		t.Fatalf("expected startup rejection for tailscale_serve with default password")
	}

	// Auth disabled must be rejected.
	cfg.Server.AuthEnabled = false
	cfg.Server.AdminPassword = ""
	if err := validateStartupConfig(cfg); err == nil {
		t.Fatalf("expected startup rejection for tailscale_serve with auth disabled")
	}

	// Strong password is accepted.
	cfg.Server.AuthEnabled = true
	cfg.Server.AdminPassword = "super-strong-random-password-123"
	if err := validateStartupConfig(cfg); err != nil {
		t.Fatalf("expected strong password to pass validateStartupConfig, got %v", err)
	}
}

func TestTailscaleServeAPI_SecurityAndReachability(t *testing.T) {
	origDetect := hostReachableIPsFunc
	hostReachableIPsFunc = func() []string { return []string{"100.64.2.15"} }
	t.Cleanup(func() { hostReachableIPsFunc = origDetect })

	// 1. Refuse toggle when auth is disabled.
	noAuthSrv, _ := newInvitesTestServer(t)
	noAuthSrv.tailscaleMgr = tailscale.NewManagerWithRunner(&stubTailscaleRunner{})
	noAuthSrv.cfg.Server.AuthEnabled = false
	req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/tailscale/serve", strings.NewReader(`{"enabled":true}`))
	rec := httptest.NewRecorder()
	noAuthSrv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when auth disabled, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Authenticated server tests (RBAC + default password + enable/disable + conflict).
	dbStore, err := db.NewStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = dbStore.Close() })

	cfg := config.DefaultConfig()
	cfg.Server.Mode = config.ModeMaster
	cfg.Server.ListenAddr = "127.0.0.1:18080"
	cfg.Server.PublicURL = ""
	cfg.Server.AuthEnabled = true
	cfg.Server.AdminSecret = "test-admin-secret-token-xyz"
	cfg.Server.AdminPassword = "admin"

	srv := NewMasterServer(dbStore, cfg)
	runner := &stubTailscaleRunner{}
	srv.tailscaleMgr = tailscale.NewManagerWithRunner(runner)

	// 2a. Unauthenticated requests must be rejected with 401.
	unauthReq := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/tailscale/serve", strings.NewReader(`{"enabled":true}`))
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated toggle, got %d body=%s", unauthRec.Code, unauthRec.Body.String())
	}

	// 2b. Default "admin" password must be rejected even when authenticated.
	defPWReq := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/tailscale/serve", strings.NewReader(`{"enabled":true}`))
	defPWReq.Header.Set("Authorization", "Bearer test-admin-secret-token-xyz")
	defPWRec := httptest.NewRecorder()
	srv.ServeHTTP(defPWRec, defPWReq)
	if defPWRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 with default admin password, got %d body=%s", defPWRec.Code, defPWRec.Body.String())
	}

	// 3. Configure strong password and enable Tailscale Serve.
	srv.cfg.Server.AdminPassword = "very-strong-password-456"
	enableReq := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/tailscale/serve", strings.NewReader(`{"enabled":true,"port":443}`))
	enableReq.Header.Set("Authorization", "Bearer test-admin-secret-token-xyz")
	enableRec := httptest.NewRecorder()
	srv.ServeHTTP(enableRec, enableReq)
	if enableRec.Code != http.StatusOK {
		t.Fatalf("expected 200 enabling tailscale serve, got %d body=%s", enableRec.Code, enableRec.Body.String())
	}
	var status api.TailscaleStatusResponse
	if err := json.Unmarshal(enableRec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode tailscale status: %v", err)
	}
	if !status.ServeActive || status.ServeURL != "https://compute-box.tail1234.ts.net" {
		t.Fatalf("unexpected enabled status: %+v", status)
	}

	// 4. Node reachability now recommends the Tailscale Serve HTTPS URL and clears loopback warning!
	reachReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18080/api/v1/nodes/reachability", nil)
	reachReq.Header.Set("Authorization", "Bearer test-admin-secret-token-xyz")
	reachRec := httptest.NewRecorder()
	srv.ServeHTTP(reachRec, reachReq)
	if reachRec.Code != http.StatusOK {
		t.Fatalf("GET reachability status=%d body=%s", reachRec.Code, reachRec.Body.String())
	}
	var reach api.NodeReachabilityResponse
	if err := json.Unmarshal(reachRec.Body.Bytes(), &reach); err != nil {
		t.Fatalf("decode reachability: %v", err)
	}
	if reach.RecommendedURL != "https://compute-box.tail1234.ts.net" {
		t.Fatalf("expected recommended_url https://compute-box.tail1234.ts.net, got %q", reach.RecommendedURL)
	}
	if reach.Warning != "" {
		t.Fatalf("expected loopback warning cleared when tailscale serve active, got %q", reach.Warning)
	}
	if reach.Tailscale == nil || !reach.Tailscale.ServeActive {
		t.Fatalf("expected tailscale status in reachability response: %+v", reach.Tailscale)
	}

	// 5. Disable Tailscale Serve.
	offReq := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/tailscale/serve", strings.NewReader(`{"enabled":false,"port":443}`))
	offReq.Header.Set("Authorization", "Bearer test-admin-secret-token-xyz")
	offRec := httptest.NewRecorder()
	srv.ServeHTTP(offRec, offReq)
	if offRec.Code != http.StatusOK {
		t.Fatalf("expected 200 disabling tailscale serve, got %d body=%s", offRec.Code, offRec.Body.String())
	}
	var offStatus api.TailscaleStatusResponse
	if err := json.Unmarshal(offRec.Body.Bytes(), &offStatus); err != nil {
		t.Fatalf("decode off status: %v", err)
	}
	if offStatus.ServeActive {
		t.Fatalf("expected serve_active=false after disable, got %+v", offStatus)
	}

	// 6. Port conflict returns 409 Conflict without modifying unrelated service.
	runner.serveJSON = `{"Web":{"compute-box.tail1234.ts.net:443":{"Handlers":{"/":{"Proxy":"http://localhost:3773"}}}}}`
	conflictReq := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/tailscale/serve", strings.NewReader(`{"enabled":true,"port":443}`))
	conflictReq.Header.Set("Authorization", "Bearer test-admin-secret-token-xyz")
	conflictRec := httptest.NewRecorder()
	srv.ServeHTTP(conflictRec, conflictReq)
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on occupied port, got %d body=%s", conflictRec.Code, conflictRec.Body.String())
	}
}
