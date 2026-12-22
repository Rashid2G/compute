package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
)

func TestNodeSSH_CommandAndExitCode(t *testing.T) {
	var gotCmd string
	var gotExitEvent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCmd = r.URL.Query().Get("cmd")
		gotExitEvent = r.URL.Query().Get("exit_event")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		ctx := r.Context()
		_ = conn.Write(ctx, websocket.MessageBinary, []byte("HOST_OK\n"))
		payload, _ := json.Marshal(map[string]interface{}{"type": "exit", "exit_code": 42})
		_ = conn.Write(ctx, websocket.MessageText, payload)
	}))
	defer srv.Close()

	client := NewDaemonClient(strings.TrimPrefix(srv.URL, "http://"))
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	code, err := runWorkerShellSession(ctx, client, "nod_1", "", "printf 'HOST_OK\\n'; exit 42", strings.NewReader(""), &out, 24, 80, false, -1)
	if err != nil {
		t.Fatalf("runWorkerShellSession: %v", err)
	}
	if gotCmd != "printf 'HOST_OK\\n'; exit 42" {
		t.Fatalf("expected cmd query param, got %q", gotCmd)
	}
	if gotExitEvent != "1" {
		t.Fatalf("expected exit_event=1, got %q", gotExitEvent)
	}
	if out.String() != "HOST_OK\n" {
		t.Fatalf("expected output HOST_OK\\n, got %q", out.String())
	}
	if code != 42 {
		t.Fatalf("expected exit code 42, got %d", code)
	}
}

func TestNodeSSH_PipedStdinDoesNotCloseOnEOF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		ctx := r.Context()
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		// Simulate the remote shell taking time after stdin EOF before producing output.
		time.Sleep(100 * time.Millisecond)
		_ = conn.Write(ctx, websocket.MessageBinary, []byte("RECEIVED:"+string(data)))
		payload, _ := json.Marshal(map[string]interface{}{"type": "exit", "exit_code": 0})
		_ = conn.Write(ctx, websocket.MessageText, payload)
	}))
	defer srv.Close()

	client := NewDaemonClient(strings.TrimPrefix(srv.URL, "http://"))
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	code, err := runWorkerShellSession(ctx, client, "nod_1", "", "", strings.NewReader("echo hi\nexit 0\n"), &out, 24, 80, false, -1)
	if err != nil {
		t.Fatalf("runWorkerShellSession: %v", err)
	}
	if code != 0 {
		t.Fatalf("expected exit code 0, got %d", code)
	}
	if !strings.Contains(out.String(), "RECEIVED:echo hi\nexit 0\n") {
		t.Fatalf("expected full piped output after stdin EOF, got %q", out.String())
	}
}

func TestNodeProfile_ReadOnlyWithoutFlags(t *testing.T) {
	mutated := false
	worker := &db.WorkerNode{
		ID:                  "nod_prof_1",
		Name:                "worker-e2e-1",
		Status:              "ready",
		DesiredRuntimesJSON: `["firecracker","podman"]`,
		AutoProvision:       true,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]*db.WorkerNode{worker})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workers/nod_prof_1":
			_ = json.NewEncoder(w).Encode(worker)
		case (r.Method == http.MethodPut || r.Method == http.MethodPatch) && strings.HasSuffix(r.URL.Path, "/profile"):
			mutated = true
			http.Error(w, "should not mutate in read-only mode", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewDaemonClient(strings.TrimPrefix(srv.URL, "http://"))
	globalJSON = false

	textOut := captureStdout(t, func() {
		handleWorkerProfileCommand(context.Background(), client, []string{"worker-e2e-1"})
	})
	if mutated {
		t.Fatal("expected read-only node profile (no flags) not to mutate worker profile")
	}
	if !strings.Contains(textOut, `desired_runtimes=["firecracker","podman"]`) || !strings.Contains(textOut, "auto_provision=true") {
		t.Fatalf("unexpected text output: %q", textOut)
	}

	jsonOut := captureStdout(t, func() {
		handleWorkerProfileCommand(context.Background(), client, []string{"worker-e2e-1", "--json"})
	})
	if mutated {
		t.Fatal("expected read-only node profile --json not to mutate worker profile")
	}
	var parsed struct {
		Worker *db.WorkerNode `json:"worker"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("expected valid JSON output, got %v\noutput:\n%s", err, jsonOut)
	}
	if parsed.Worker == nil || parsed.Worker.ID != "nod_prof_1" || !parsed.Worker.AutoProvision {
		t.Fatalf("unexpected parsed JSON worker: %+v", parsed.Worker)
	}
}

func TestNodeProfile_PreservesRuntimesWhenOnlyAutoProvisionSet(t *testing.T) {
	var gotReq api.WorkerProfileUpdateRequest
	worker := &db.WorkerNode{
		ID:                  "nod_prof_2",
		Name:                "worker-e2e-2",
		Status:              "ready",
		DesiredRuntimesJSON: `["firecracker","podman"]`,
		AutoProvision:       false,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]*db.WorkerNode{worker})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workers/nod_prof_2":
			_ = json.NewEncoder(w).Encode(worker)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/workers/nod_prof_2/profile":
			if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			updated := *worker
			if gotReq.AutoProvision != nil {
				updated.AutoProvision = *gotReq.AutoProvision
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"worker": &updated,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewDaemonClient(strings.TrimPrefix(srv.URL, "http://"))
	globalJSON = false

	_ = captureStdout(t, func() {
		handleWorkerProfileCommand(context.Background(), client, []string{"worker-e2e-2", "--auto-provision=true"})
	})
	if gotReq.AutoProvision == nil || !*gotReq.AutoProvision {
		t.Fatalf("expected auto_provision=true, got %+v", gotReq.AutoProvision)
	}
	if len(gotReq.DesiredRuntimes) != 2 || gotReq.DesiredRuntimes[0] != "firecracker" || gotReq.DesiredRuntimes[1] != "podman" {
		t.Fatalf("expected desired_runtimes to be preserved, got %+v", gotReq.DesiredRuntimes)
	}
}
