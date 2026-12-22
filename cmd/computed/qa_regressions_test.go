package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
)

func TestQA01_APIKeyPrivilegeEscalationPrevented(t *testing.T) {
	env := newMultiTenantServer(t)
	ts := env.ts

	if _, err := env.authMgr.Signup(context.Background(), "qa01-admin@example.com", "qa01-admin", "QA01 Admin", "AdminSecretPass123!", "admin"); err != nil {
		t.Fatalf("signup admin: %v", err)
	}
	adminSession, _ := mtLogin(t, ts, "qa01-admin", "AdminSecretPass123!")

	// 1. Viewer role + scopes array must NOT default to admin scope
	resp, body := mtRequest(t, ts, http.MethodPost, "/api/v1/api-keys", adminSession, map[string]interface{}{
		"name":   "ro-key",
		"role":   "viewer",
		"scopes": []string{"sandboxes:read"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for viewer key, got %d: %s", resp.StatusCode, string(body))
	}
	var roKey db.AccessAPIKey
	if err := json.Unmarshal(body, &roKey); err != nil {
		t.Fatalf("unmarshal ro-key: %v", err)
	}
	if roKey.Scope != "sandboxes:read" {
		t.Fatalf("expected scope=sandboxes:read, got %q", roKey.Scope)
	}
	if roKey.Role != "viewer" {
		t.Fatalf("expected role=viewer, got %q", roKey.Role)
	}

	// Verify ro-key CANNOT create users (admin endpoint)
	userResp, userBody := mtRequest(t, ts, http.MethodPost, "/api/v1/users", roKey.Token, map[string]interface{}{
		"email":    "escalated@example.com",
		"username": "escalated",
		"password": "Password123!",
		"role":     "admin",
	})
	if userResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for viewer key on POST /api/v1/users, got %d: %s", userResp.StatusCode, string(userBody))
	}

	// 2. Omitted scope must default to least-privilege (never admin)
	respDef, bodyDef := mtRequest(t, ts, http.MethodPost, "/api/v1/api-keys", adminSession, map[string]interface{}{
		"name": "default-scope-key",
	})
	if respDef.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for default-scope key, got %d: %s", respDef.StatusCode, string(bodyDef))
	}
	var defKey db.AccessAPIKey
	_ = json.Unmarshal(bodyDef, &defKey)
	if defKey.Scope == "admin" || defKey.Role == "admin" {
		t.Fatalf("omitted scope must not default to admin: got role=%q scope=%q", defKey.Role, defKey.Scope)
	}

	// 3. Viewer role requesting admin or write scope must be rejected with 400
	respBad, _ := mtRequest(t, ts, http.MethodPost, "/api/v1/api-keys", adminSession, map[string]interface{}{
		"name":  "bad-viewer",
		"role":  "viewer",
		"scope": "admin",
	})
	if respBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for viewer+admin scope, got %d", respBad.StatusCode)
	}

	// 4. Unknown fields must be rejected with 400
	respUnk, _ := mtRequest(t, ts, http.MethodPost, "/api/v1/api-keys", adminSession, map[string]interface{}{
		"name":    "unknown-field-key",
		"unknown": "value",
	})
	if respUnk.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown JSON field, got %d", respUnk.StatusCode)
	}

	// 5. Non-admin user cannot mint an admin-scoped key
	mtSignup(t, ts, "alice@example.com", "alice", "AlicePassword123!")
	aliceSession, _ := mtLogin(t, ts, "alice", "AlicePassword123!")
	respEsc, _ := mtRequest(t, ts, http.MethodPost, "/api/v1/api-keys", aliceSession, map[string]interface{}{
		"name":  "alice-admin-attempt",
		"role":  "admin",
		"scope": "admin",
	})
	if respEsc.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when non-admin requests admin API key, got %d", respEsc.StatusCode)
	}
}

func TestQA02_DeleteAttachedVolumeReturnsConflict(t *testing.T) {
	server := newTestServer(t)

	// Create a sandbox
	vmBody, _ := json.Marshal(map[string]interface{}{
		"name":      "vol-attach-vm",
		"tier":      "1vcpu",
		"memory_mb": 1024,
	})
	respVM, err := http.Post(server.URL+"/api/v1/vms", "application/json", bytes.NewReader(vmBody))
	if err != nil {
		t.Fatalf("create vm: %v", err)
	}
	respVM.Body.Close()

	// Create a volume
	volBody, _ := json.Marshal(map[string]interface{}{
		"name":    "attached-vol",
		"size_gb": 1,
	})
	respVol, err := http.Post(server.URL+"/api/v1/volumes", "application/json", bytes.NewReader(volBody))
	if err != nil {
		t.Fatalf("create volume: %v", err)
	}
	var vol db.Volume
	_ = json.NewDecoder(respVol.Body).Decode(&vol)
	respVol.Body.Close()
	if respVol.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for volume create, got %d", respVol.StatusCode)
	}

	// Attach volume to sandbox
	attBody, _ := json.Marshal(map[string]string{"vm_id": "vol-attach-vm"})
	respAtt, err := http.Post(server.URL+"/api/v1/volumes/"+vol.ID+"/attach", "application/json", bytes.NewReader(attBody))
	if err != nil {
		t.Fatalf("attach volume: %v", err)
	}
	respAtt.Body.Close()
	if respAtt.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on attach, got %d", respAtt.StatusCode)
	}

	// Attempt to delete while attached -> MUST return 409 Conflict
	reqDel, _ := http.NewRequest(http.MethodDelete, server.URL+"/api/v1/volumes/"+vol.ID, nil)
	respDel, err := http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatalf("delete attached volume: %v", err)
	}
	respDel.Body.Close()
	if respDel.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict deleting attached volume, got %d", respDel.StatusCode)
	}

	// Detach then delete -> MUST succeed with 200
	respDet, err := http.Post(server.URL+"/api/v1/volumes/"+vol.ID+"/detach", "application/json", nil)
	if err != nil {
		t.Fatalf("detach volume: %v", err)
	}
	respDet.Body.Close()
	if respDet.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on detach, got %d", respDet.StatusCode)
	}

	reqDel2, _ := http.NewRequest(http.MethodDelete, server.URL+"/api/v1/volumes/"+vol.ID, nil)
	respDel2, err := http.DefaultClient.Do(reqDel2)
	if err != nil {
		t.Fatalf("delete detached volume: %v", err)
	}
	respDel2.Body.Close()
	if respDel2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 deleting detached volume, got %d", respDel2.StatusCode)
	}
}

func TestQA17_VolumeInvalidSizeRejected(t *testing.T) {
	server := newTestServer(t)

	for _, payload := range []map[string]interface{}{
		{"name": "zero-gb", "size_gb": 0},
		{"name": "neg-gb", "size_gb": -5},
		{"name": "zero-mb", "size_mb": 0},
		{"name": "neg-mb", "size_mb": -100},
	} {
		b, _ := json.Marshal(payload)
		resp, err := http.Post(server.URL+"/api/v1/volumes", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("POST /volumes failed: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("payload %v: expected 400 Bad Request, got %d", payload, resp.StatusCode)
		}
	}
}

func TestQA07_ResumeRequiresPausedState(t *testing.T) {
	server := newTestServer(t)

	// Create a stopped sandbox
	vmBody, _ := json.Marshal(map[string]interface{}{
		"name":      "qa07-resume-vm",
		"tier":      "1vcpu",
		"memory_mb": 1024,
	})
	respVM, err := http.Post(server.URL+"/api/v1/sandboxes", "application/json", bytes.NewReader(vmBody))
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	respVM.Body.Close()
	if respVM.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", respVM.StatusCode)
	}

	// Attempt to resume a stopped sandbox -> MUST return 409 Conflict
	respRes, err := http.Post(server.URL+"/api/v1/sandboxes/qa07-resume-vm/resume", "application/json", nil)
	if err != nil {
		t.Fatalf("resume stopped sandbox: %v", err)
	}
	respRes.Body.Close()
	if respRes.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict resuming stopped sandbox, got %d", respRes.StatusCode)
	}
}

func TestQA09_QA15_SandboxValidationBeforeDiskAndNoBadCoercion(t *testing.T) {
	server := newTestServer(t)

	for _, payload := range []map[string]interface{}{
		{"name": "qa09-zero-vcpu", "vcpus": 0, "memory_mb": 512},
		{"name": "qa09-neg-mem", "vcpus": 1, "memory_mb": -512},
		{"name": "qa15-bad-tier", "tier": "invalid-tier"},
	} {
		b, _ := json.Marshal(payload)
		resp, err := http.Post(server.URL+"/api/v1/sandboxes", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("POST /sandboxes failed: %v", err)
		}
		var errBody map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&errBody)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("payload %v: expected 400 Bad Request, got %d (%v)", payload, resp.StatusCode, errBody)
		}
	}
}

func TestQA14_QA26_StatsAuthAndSecurityHeaders(t *testing.T) {
	env := newMultiTenantServer(t)
	ts := env.ts
	if _, err := env.authMgr.Signup(context.Background(), "qa14-admin@example.com", "qa14-admin", "QA14 Admin", "AdminSecretPass123!", "admin"); err != nil {
		t.Fatalf("signup admin: %v", err)
	}
	adminSession, _ := mtLogin(t, ts, "qa14-admin", "AdminSecretPass123!")

	// Create a sandbox
	respCreate, bodyCreate := mtRequest(t, ts, http.MethodPost, "/api/v1/sandboxes", adminSession, map[string]interface{}{
		"name":      "qa14-vm",
		"tier":      "1vcpu",
		"memory_mb": 512,
	})
	if respCreate.StatusCode != http.StatusCreated {
		t.Fatalf("create sandbox failed: %d %s", respCreate.StatusCode, string(bodyCreate))
	}

	// Verify GET /api/v1/stats sees the created VM AND returns security headers
	respStats, bodyStats := mtRequest(t, ts, http.MethodGet, "/api/v1/stats", adminSession, nil)
	if respStats.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/stats failed: %d %s", respStats.StatusCode, string(bodyStats))
	}
	if respStats.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing X-Content-Type-Options: nosniff header")
	}
	if respStats.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing X-Frame-Options: DENY header")
	}
	if respStats.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing Referrer-Policy: no-referrer header")
	}
	var stats struct {
		TotalVMs int `json:"total_vms"`
	}
	if err := json.Unmarshal(bodyStats, &stats); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if stats.TotalVMs < 1 {
		t.Fatalf("expected total_vms >= 1, got %d (%s)", stats.TotalVMs, string(bodyStats))
	}
}

func TestQA16_BaseImageDeleteReturnsConflict(t *testing.T) {
	server := newTestServer(t)

	for _, target := range []string{"ubuntu-24", "img-base-ubuntu-24"} {
		req, _ := http.NewRequest(http.MethodDelete, server.URL+"/api/v1/images/"+target, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("DELETE /images/%s: %v", target, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("DELETE /images/%s: expected 409 Conflict, got %d", target, resp.StatusCode)
		}
	}
}

func TestQA21_QA22_EnvironmentsEventsAndOTelValidation(t *testing.T) {
	server := newTestServer(t)

	// QA-21: DELETE nonexistent environment returns 404
	reqDel, _ := http.NewRequest(http.MethodDelete, server.URL+"/api/v1/environments/does-not-exist", nil)
	respDel, _ := http.DefaultClient.Do(reqDel)
	respDel.Body.Close()
	if respDel.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 deleting nonexistent environment, got %d", respDel.StatusCode)
	}

	// QA-21: PUT increments version
	putBody1, _ := json.Marshal(map[string]interface{}{"secrets": "A=1"})
	reqPut1, _ := http.NewRequest(http.MethodPut, server.URL+"/api/v1/environments/qa21-env", bytes.NewReader(putBody1))
	respPut1, _ := http.DefaultClient.Do(reqPut1)
	var env1 db.EnvironmentProfile
	_ = json.NewDecoder(respPut1.Body).Decode(&env1)
	respPut1.Body.Close()

	putBody2, _ := json.Marshal(map[string]interface{}{"secrets": "A=2"})
	reqPut2, _ := http.NewRequest(http.MethodPut, server.URL+"/api/v1/environments/qa21-env", bytes.NewReader(putBody2))
	respPut2, _ := http.DefaultClient.Do(reqPut2)
	var env2 db.EnvironmentProfile
	_ = json.NewDecoder(respPut2.Body).Decode(&env2)
	respPut2.Body.Close()
	if env2.Version != env1.Version+1 {
		t.Fatalf("expected version %d -> %d, got %d", env1.Version, env1.Version+1, env2.Version)
	}

	// QA-22: GET /api/v1/events rejects invalid limit
	respEvBad, _ := http.Get(server.URL + "/api/v1/events?limit=-1")
	respEvBad.Body.Close()
	if respEvBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for limit=-1, got %d", respEvBad.StatusCode)
	}

	// QA-22: PUT /api/v1/otel rejects invalid protocol and sample_rate
	for _, bad := range []map[string]interface{}{
		{"protocol": "soap"},
		{"sample_rate": "2.5"},
		{"sample_rate": 1.5},
	} {
		b, _ := json.Marshal(bad)
		reqOtel, _ := http.NewRequest(http.MethodPut, server.URL+"/api/v1/otel", bytes.NewReader(b))
		respOtel, _ := http.DefaultClient.Do(reqOtel)
		respOtel.Body.Close()
		if respOtel.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT /otel %v: expected 400, got %d", bad, respOtel.StatusCode)
		}
	}
}
