package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecuteExpose_ConfiguresListenPublicURLAndPassword(t *testing.T) {
	origDetect := hostReachableIPsFunc
	hostReachableIPsFunc = func() []string { return []string{"100.64.10.5", "192.168.1.42"} }
	t.Cleanup(func() { hostReachableIPsFunc = origDetect })

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "daemon.json")
	envPath := filepath.Join(dir, "compute.env")

	initial := `{
  "server": {
    "listen": "127.0.0.1:18080",
    "auth_enabled": true
  },
  "network": {
    "mode": "nat",
    "bridge_name": "mft3br0"
  }
}`
	if err := os.WriteFile(cfgPath, []byte(initial), 0644); err != nil {
		t.Fatalf("write initial daemon.json: %v", err)
	}

	res, err := executeExpose(exposeOptions{
		ConfigPath:  cfgPath,
		EnvFilePath: envPath,
	})
	if err != nil {
		t.Fatalf("executeExpose: %v", err)
	}

	if res.ListenAddr != "0.0.0.0:18080" {
		t.Fatalf("expected listen 0.0.0.0:18080, got %q", res.ListenAddr)
	}
	if res.PublicURL != "http://100.64.10.5:18080" {
		t.Fatalf("expected public_url http://100.64.10.5:18080, got %q", res.PublicURL)
	}
	if res.GeneratedPassword == "" || res.GeneratedPassword == "admin" {
		t.Fatalf("expected strong generated password, got %q", res.GeneratedPassword)
	}

	// Verify daemon.json preserved unrelated keys and updated listen/public_url.
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read updated daemon.json: %v", err)
	}
	var parsed map[string]map[string]any
	if err := json.Unmarshal(rawCfg, &parsed); err != nil {
		t.Fatalf("unmarshal daemon.json: %v", err)
	}
	if parsed["server"]["listen"] != "0.0.0.0:18080" {
		t.Fatalf("daemon.json listen = %v, want 0.0.0.0:18080", parsed["server"]["listen"])
	}
	if parsed["server"]["public_url"] != "http://100.64.10.5:18080" {
		t.Fatalf("daemon.json public_url = %v, want http://100.64.10.5:18080", parsed["server"]["public_url"])
	}
	if parsed["network"]["bridge_name"] != "mft3br0" {
		t.Fatalf("daemon.json lost network.bridge_name: %+v", parsed["network"])
	}

	// Verify compute.env has 0600 permissions and contains the generated password.
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatalf("stat compute.env: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("compute.env mode = %o, want 0600", info.Mode().Perm())
	}
	envBytes, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read compute.env: %v", err)
	}
	if !strings.Contains(string(envBytes), "COMPUTE_ADMIN_PASSWORD="+res.GeneratedPassword) {
		t.Fatalf("compute.env missing generated password: %s", string(envBytes))
	}

	// Re-running executeExpose should preserve the existing strong password.
	res2, err := executeExpose(exposeOptions{
		ConfigPath:  cfgPath,
		EnvFilePath: envPath,
	})
	if err != nil {
		t.Fatalf("second executeExpose: %v", err)
	}
	if res2.GeneratedPassword != "" {
		t.Fatalf("expected existing strong password to be preserved, got newly generated %q", res2.GeneratedPassword)
	}
	if res2.PasswordSource != "env-file" {
		t.Fatalf("expected PasswordSource=env-file, got %q", res2.PasswordSource)
	}
}

func TestExecuteExpose_RejectsDefaultAdminPasswordAndSupportsDryRun(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "daemon.json")
	envPath := filepath.Join(dir, "compute.env")

	if _, err := executeExpose(exposeOptions{
		ConfigPath:    cfgPath,
		EnvFilePath:   envPath,
		AdminPassword: "admin",
	}); err == nil {
		t.Fatal("expected error when exposing with default password 'admin'")
	}

	res, err := executeExpose(exposeOptions{
		ConfigPath:  cfgPath,
		EnvFilePath: envPath,
		PublicURL:   "https://compute.example.com",
		DryRun:      true,
	})
	if err != nil {
		t.Fatalf("dry-run executeExpose: %v", err)
	}
	if res.PublicURL != "https://compute.example.com" {
		t.Fatalf("unexpected public_url: %q", res.PublicURL)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not write daemon.json")
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not write compute.env")
	}
}
