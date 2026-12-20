package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/client"
)

func TestPollSetupStatusWaitsUntilReady(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/setup/status" {
			http.NotFound(w, r)
			return
		}
		n := calls.Add(1)
		state := "running"
		kernelStatus := "running"
		if n >= 2 {
			state = "ready"
			kernelStatus = "done"
		}
		_ = json.NewEncoder(w).Encode(api.SetupStatus{
			State:     state,
			Mode:      "auto",
			DataDir:   "/var/lib/compute",
			ImagesDir: "/var/lib/compute/images",
			VMsDir:    "/var/lib/compute/vms",
			DBPath:    "/var/lib/compute/data/state.db",
			Steps: []api.SetupStepStatus{
				{Name: "ssh_key", Status: "done", Detail: "/var/lib/compute/images/ssh/id_ed25519"},
				{Name: "kernel", Status: kernelStatus, Detail: "vmlinux"},
			},
		})
	}))
	defer srv.Close()

	c := client.NewDaemonClient(srv.URL)
	var out bytes.Buffer
	st, err := pollSetupStatus(context.Background(), c, true, 5*time.Millisecond, false, &out)
	if err != nil {
		t.Fatalf("pollSetupStatus: %v", err)
	}
	if st.State != "ready" {
		t.Fatalf("state = %q, want ready", st.State)
	}
	if calls.Load() < 2 {
		t.Fatalf("expected at least 2 poll calls, got %d", calls.Load())
	}

	var rendered bytes.Buffer
	printSetupStatus(&rendered, st)
	text := rendered.String()
	for _, want := range []string{"Setup State:  ready", "/var/lib/compute", "kernel"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output missing %q:\n%s", want, text)
		}
	}
}

func TestTriggerSetupBootstrapClient(t *testing.T) {
	var hitPost bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/setup/bootstrap" {
			hitPost = true
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(api.SetupStatus{
				State: "running",
				Mode:  "auto",
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := client.NewDaemonClient(srv.URL)
	st, err := c.TriggerSetupBootstrap(context.Background())
	if err != nil {
		t.Fatalf("TriggerSetupBootstrap: %v", err)
	}
	if !hitPost || st.State != "running" {
		t.Fatalf("hitPost=%v state=%q", hitPost, st.State)
	}
}
