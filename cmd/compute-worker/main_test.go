package main

import (
	"testing"

	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

func TestParseFlagsAndBuildAgent(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := parseFlags([]string{
		"--server", "ws://127.0.0.1:8080/api/v1/nodelink",
		"--token", "ntok_test",
		"--node-name", "worker-1",
		"--pool", "homelab",
		"--state-dir", tmp,
		"--labels", "gpu=none,zone=home",
		"--wireguard-endpoint", "192.168.1.50:51820",
		"--no-cni",
	}, true)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if cfg.ServerURL != "ws://127.0.0.1:8080/api/v1/nodelink" {
		t.Fatalf("server = %q", cfg.ServerURL)
	}
	if cfg.NodeName != "worker-1" || cfg.PoolID != "homelab" || !cfg.NoCNI {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
	if cfg.Labels["zone"] != "home" {
		t.Fatalf("unexpected labels: %+v", cfg.Labels)
	}

	logger := telemetry.NewLogger(telemetry.LogConfig{Level: "error"})
	metrics := telemetry.NewComputeMetrics(telemetry.NewRegistry())
	agent, err := buildAgent(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("buildAgent: %v", err)
	}
	if agent.CRI == nil || agent.Artifacts == nil || agent.Volumes == nil || agent.Janitor == nil {
		t.Fatal("expected CRI, Artifacts, Volumes, and Janitor to be wired")
	}
	if _, ok := agent.CRI.Get(model.RuntimeFirecracker); !ok {
		t.Fatal("expected firecracker runtime registered")
	}
	if _, ok := agent.CRI.Get(model.RuntimeQEMU); !ok {
		t.Fatal("expected qemu runtime registered")
	}
	if _, ok := agent.CRI.Get(model.RuntimePodman); !ok {
		t.Fatal("expected podman runtime registered")
	}
}

func TestParseFlagsRequiresServer(t *testing.T) {
	t.Setenv("COMPUTE_SERVER_URL", "")
	if _, err := parseFlags([]string{"--state-dir", t.TempDir()}, true); err == nil {
		t.Fatal("expected error when --server is missing")
	}
}

func TestNormalizeServerURLAndPersistentNodeID(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := parseFlags([]string{
		"--server", "https://cp.example.com:8443",
		"--token", "ntk_test",
		"--state-dir", tmp,
	}, true)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if cfg.ServerURL != "wss://cp.example.com:8443/api/v1/nodelink" {
		t.Fatalf("normalized ServerURL = %q, want wss://cp.example.com:8443/api/v1/nodelink", cfg.ServerURL)
	}

	// Reject unexpected positional arguments.
	if _, err := parseFlags([]string{"unexpected-arg", "--server", "http://127.0.0.1:8080"}, true); err == nil {
		t.Fatal("expected parseFlags to reject unexpected positional argument")
	}

	logger := telemetry.NewLogger(telemetry.LogConfig{Level: "error"})
	metrics := telemetry.NewComputeMetrics(telemetry.NewRegistry())
	ag1, err := buildAgent(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("buildAgent 1: %v", err)
	}
	if ag1.Config.ArtifactBaseURL != "https://cp.example.com:8443" {
		t.Fatalf("ArtifactBaseURL = %q, want https://cp.example.com:8443", ag1.Config.ArtifactBaseURL)
	}
	// Second buildAgent must reload the exact same persisted node_id.
	ag2, err := buildAgent(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("buildAgent 2: %v", err)
	}
	if ag1.Config.NodeID == "" || ag1.Config.NodeID != ag2.Config.NodeID {
		t.Fatalf("node_id not persisted across restarts: %q vs %q", ag1.Config.NodeID, ag2.Config.NodeID)
	}
}
