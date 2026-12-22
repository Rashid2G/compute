package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/pkg/api"
)

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	fn()

	_ = w.Close()
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String()
}

func TestSandboxCreate_JSONBeforeAndAfter(t *testing.T) {
	var createdName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/vms":
			var req map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&req)
			createdName, _ = req["name"].(string)
			_ = json.NewEncoder(w).Encode(db.VM{
				ID:        "vm_test_1",
				Name:      createdName,
				Runtime:   "firecracker",
				Status:    db.StatusCreated,
				IPAddress: "10.0.0.5",
				VCPUs:     2,
				MemoryMB:  1024,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewDaemonClient(strings.TrimPrefix(srv.URL, "http://"))

	// Case 1: `compute sandbox create my-vm --json` (positional name + trailing --json)
	globalJSON = false
	out := captureStdout(t, func() {
		handleSandboxCommand(context.Background(), client, []string{"create", "my-vm", "--json"})
	})
	var got db.VM
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("expected valid JSON for 'sandbox create my-vm --json', got error %v\noutput:\n%s", err, out)
	}
	if got.ID != "vm_test_1" || got.Name != "my-vm" {
		t.Fatalf("unexpected VM JSON: %+v", got)
	}

	// Case 2: `compute --json sandbox create --name my-vm-2` (globalJSON set before subcommand)
	globalJSON = true
	defer func() { globalJSON = false }()
	out = captureStdout(t, func() {
		handleSandboxCommand(context.Background(), client, []string{"create", "--name", "my-vm-2"})
	})
	got = db.VM{}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("expected valid JSON for '--json sandbox create --name my-vm-2', got error %v\noutput:\n%s", err, out)
	}
	if got.ID != "vm_test_1" || got.Name != "my-vm-2" {
		t.Fatalf("unexpected VM JSON: %+v", got)
	}
}

func TestSandboxInfoAndDelete_TrailingJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
			_ = json.NewEncoder(w).Encode([]*db.VM{
				{ID: "vm_1", Name: "my-vm", Status: db.StatusRunning},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/vm_1":
			_ = json.NewEncoder(w).Encode(&db.VM{ID: "vm_1", Name: "my-vm", Status: db.StatusRunning})
		case r.Method == http.MethodDelete && (r.URL.Path == "/api/v1/vms/vm_1" || r.URL.Path == "/api/v1/vms/my-vm"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"deleted"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewDaemonClient(strings.TrimPrefix(srv.URL, "http://"))
	globalJSON = false

	infoOut := captureStdout(t, func() {
		handleSandboxCommand(context.Background(), client, []string{"info", "my-vm", "--json"})
	})
	var gotVM db.VM
	if err := json.Unmarshal([]byte(infoOut), &gotVM); err != nil {
		t.Fatalf("expected valid JSON for 'sandbox info my-vm --json', got %v\noutput:\n%s", err, infoOut)
	}
	if gotVM.ID != "vm_1" {
		t.Fatalf("got VM ID %q, want vm_1", gotVM.ID)
	}

	delOut := captureStdout(t, func() {
		handleSandboxCommand(context.Background(), client, []string{"delete", "my-vm", "--json"})
	})
	var gotDel map[string]string
	if err := json.Unmarshal([]byte(delOut), &gotDel); err != nil {
		t.Fatalf("expected valid JSON for 'sandbox delete my-vm --json', got %v\noutput:\n%s", err, delOut)
	}
	if gotDel["status"] != "deleted" || gotDel["id"] != "my-vm" {
		t.Fatalf("unexpected delete JSON: %+v", gotDel)
	}
}

func TestNodeRollback_AcceptsYesAndShortY(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]*db.WorkerNode{
				{ID: "nod_1", Name: "worker-1", Status: "ready"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/workers/nod_1/decommission":
			calls++
			_ = json.NewEncoder(w).Encode(api.WorkerDecommissionResponse{
				WorkerID:        "nod_1",
				Status:          "decommissioned",
				HostUninstalled: true,
				RecordRemoved:   true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewDaemonClient(strings.TrimPrefix(srv.URL, "http://"))
	globalJSON = false

	for _, flagArg := range []string{"--yes", "-y"} {
		out := captureStdout(t, func() {
			handleWorkerRollbackCommand(context.Background(), client, []string{"nod_1", flagArg, "--json"})
		})
		var res api.WorkerDecommissionResponse
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("flag %s: expected valid JSON, got %v\noutput:\n%s", flagArg, err, out)
		}
		if res.WorkerID != "nod_1" || !res.RecordRemoved {
			t.Fatalf("flag %s: unexpected response: %+v", flagArg, res)
		}
	}
	if calls != 2 {
		t.Fatalf("expected 2 decommission calls, got %d", calls)
	}
}

func TestNodeRevokeAndDelete_AcceptYesAndJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/nodes/nod_1/revoke":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"revoked"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/workers/nod_1":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"deleted"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewDaemonClient(strings.TrimPrefix(srv.URL, "http://"))
	globalJSON = false

	revOut := captureStdout(t, func() {
		handleWorkerCommand(context.Background(), client, []string{"revoke", "nod_1", "--yes", "--json"})
	})
	var revRes map[string]string
	if err := json.Unmarshal([]byte(revOut), &revRes); err != nil {
		t.Fatalf("node revoke: expected valid JSON, got %v\noutput:\n%s", err, revOut)
	}
	if revRes["status"] != "revoked" {
		t.Fatalf("unexpected revoke JSON: %+v", revRes)
	}

	delOut := captureStdout(t, func() {
		handleWorkerCommand(context.Background(), client, []string{"delete", "nod_1", "-y", "--json"})
	})
	var delRes map[string]string
	if err := json.Unmarshal([]byte(delOut), &delRes); err != nil {
		t.Fatalf("node delete: expected valid JSON, got %v\noutput:\n%s", err, delOut)
	}
	if delRes["status"] != "deleted" {
		t.Fatalf("unexpected delete JSON: %+v", delRes)
	}
}
