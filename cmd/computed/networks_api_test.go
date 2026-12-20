package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/pkg/api"
)

func TestNetworksAPI_CRUDAndClusterWideCIDROverlapRejection(t *testing.T) {
	store, err := db.NewStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	cfg := config.DefaultConfig()
	cfg.Server.Mode = config.ModeMaster
	srv := NewMasterServer(store, cfg)

	// 1. Auto-carve /24 network
	body1, _ := json.Marshal(api.NetworkCreateRequest{Name: "app-net"})
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/networks", bytes.NewReader(body1))
	rec1 := httptest.NewRecorder()
	srv.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/networks status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var net1 api.NetworkResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &net1); err != nil {
		t.Fatalf("decode net1: %v", err)
	}
	if net1.Name != "app-net" || net1.CIDR == "" || net1.GatewayIP == "" || net1.VNI <= 0 {
		t.Fatalf("unexpected auto-carved network: %+v", net1)
	}

	// 2. Custom CIDR network
	body2, _ := json.Marshal(api.NetworkCreateRequest{Name: "lab-net", CIDR: "10.70.1.0/24", EgressMode: "none"})
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/networks", bytes.NewReader(body2))
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("POST lab-net status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	// 3. Overlapping custom CIDR MUST be rejected with 409 Conflict
	bodyOverlap, _ := json.Marshal(api.NetworkCreateRequest{Name: "overlap-net", CIDR: "10.70.1.128/25"})
	reqOverlap := httptest.NewRequest(http.MethodPost, "/api/v1/networks", bytes.NewReader(bodyOverlap))
	recOverlap := httptest.NewRecorder()
	srv.ServeHTTP(recOverlap, reqOverlap)
	if recOverlap.Code != http.StatusConflict {
		t.Fatalf("expected 409 for overlapping CIDR, got %d body=%s", recOverlap.Code, recOverlap.Body.String())
	}

	// 4. List networks
	reqList := httptest.NewRequest(http.MethodGet, "/api/v1/networks", nil)
	recList := httptest.NewRecorder()
	srv.ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/networks status=%d body=%s", recList.Code, recList.Body.String())
	}
	var listed []api.NetworkResponse
	if err := json.Unmarshal(recList.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 networks, got %d", len(listed))
	}

	// 5. Inspect by name
	reqGet := httptest.NewRequest(http.MethodGet, "/api/v1/networks/app-net", nil)
	recGet := httptest.NewRecorder()
	srv.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/networks/app-net status=%d body=%s", recGet.Code, recGet.Body.String())
	}

	// 6. Delete by name
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v1/networks/lab-net", nil)
	recDel := httptest.NewRecorder()
	srv.ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/networks/lab-net status=%d body=%s", recDel.Code, recDel.Body.String())
	}

	// 7. Unknown network ID must return 404 Not Found (never nil-pointer panic)
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/networks/does-not-exist"},
		{http.MethodGet, "/api/v1/networks/does-not-exist/allocations"},
		{http.MethodGet, "/api/v1/networks/does-not-exist/dns"},
		{http.MethodDelete, "/api/v1/networks/does-not-exist"},
	} {
		reqMissing := httptest.NewRequest(tc.method, tc.path, nil)
		recMissing := httptest.NewRecorder()
		srv.ServeHTTP(recMissing, reqMissing)
		if recMissing.Code != http.StatusNotFound {
			t.Fatalf("%s %s expected 404, got %d body=%s", tc.method, tc.path, recMissing.Code, recMissing.Body.String())
		}
	}
}
