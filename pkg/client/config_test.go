package client

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"testing"
)

func TestLoadDefaultAPIKey_SudoUserFallback(t *testing.T) {
	rootHome := t.TempDir()
	userHome := t.TempDir()

	// Save credentials in the invoking non-root user's home directory.
	userCfgDir := filepath.Join(userHome, ".compute")
	if err := os.MkdirAll(userCfgDir, 0o700); err != nil {
		t.Fatalf("mkdir user config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(userCfgDir, "config.json"), []byte(`{"api_key":"cmp_from_sudo_user"}`), 0o600); err != nil {
		t.Fatalf("write user config: %v", err)
	}

	t.Setenv("COMPUTE_API_KEY", "")
	t.Setenv("COMPUTE_CONFIG", "")
	t.Setenv("SUDO_USER", "alice")

	origEuid := geteuidFn
	origHome := userHomeDirFn
	origLookup := lookupUserFn
	t.Cleanup(func() {
		geteuidFn = origEuid
		userHomeDirFn = origHome
		lookupUserFn = origLookup
	})

	geteuidFn = func() int { return 0 }
	userHomeDirFn = func() (string, error) { return rootHome, nil }
	lookupUserFn = func(username string) (*user.User, error) {
		if username != "alice" {
			return nil, user.UnknownUserError(username)
		}
		return &user.User{
			Username: "alice",
			Uid:      "1000",
			Gid:      "1000",
			HomeDir:  userHome,
		}, nil
	}

	// Root has no config -> falls back to SUDO_USER's ~/.compute/config.json.
	if got := loadDefaultAPIKey(); got != "cmp_from_sudo_user" {
		t.Fatalf("loadDefaultAPIKey() under sudo = %q, want %q", got, "cmp_from_sudo_user")
	}

	// Explicit COMPUTE_API_KEY still takes precedence.
	t.Setenv("COMPUTE_API_KEY", "cmp_env_override")
	if got := loadDefaultAPIKey(); got != "cmp_env_override" {
		t.Fatalf("loadDefaultAPIKey() with env = %q, want %q", got, "cmp_env_override")
	}

	// Explicit COMPUTE_CONFIG overrides both root and SUDO_USER homes.
	t.Setenv("COMPUTE_API_KEY", "")
	explicitPath := filepath.Join(t.TempDir(), "custom.json")
	if err := os.WriteFile(explicitPath, []byte(`{"api_key":"cmp_explicit_file"}`), 0o600); err != nil {
		t.Fatalf("write explicit config: %v", err)
	}
	t.Setenv("COMPUTE_CONFIG", explicitPath)
	if got := loadDefaultAPIKey(); got != "cmp_explicit_file" {
		t.Fatalf("loadDefaultAPIKey() with COMPUTE_CONFIG = %q, want %q", got, "cmp_explicit_file")
	}
}

func TestSaveAndRemoveCLIConfig_UnderSudo(t *testing.T) {
	rootHome := t.TempDir()
	userHome := t.TempDir()

	t.Setenv("COMPUTE_API_KEY", "")
	t.Setenv("COMPUTE_CONFIG", "")
	t.Setenv("SUDO_USER", "bob")

	origEuid := geteuidFn
	origHome := userHomeDirFn
	origLookup := lookupUserFn
	origChown := chownFn
	t.Cleanup(func() {
		geteuidFn = origEuid
		userHomeDirFn = origHome
		lookupUserFn = origLookup
		chownFn = origChown
	})

	var chowned []string
	geteuidFn = func() int { return 0 }
	userHomeDirFn = func() (string, error) { return rootHome, nil }
	lookupUserFn = func(username string) (*user.User, error) {
		return &user.User{
			Username: username,
			Uid:      "1001",
			Gid:      "1002",
			HomeDir:  userHome,
		}, nil
	}
	chownFn = func(path string, uid, gid int) error {
		if uid != 1001 || gid != 1002 {
			t.Errorf("unexpected chown ids (%d, %d) for %s", uid, gid, path)
		}
		chowned = append(chowned, path)
		return nil
	}

	savedPath, err := SaveCLIConfigFile(map[string]string{"api_key": "cmp_sudo_saved"})
	if err != nil {
		t.Fatalf("SaveCLIConfigFile failed: %v", err)
	}
	wantPath := filepath.Join(userHome, ".compute", "config.json")
	if savedPath != wantPath {
		t.Fatalf("savedPath = %q, want %q", savedPath, wantPath)
	}
	if len(chowned) != 2 {
		t.Fatalf("expected dir and config file chowned to SUDO_USER, got %v", chowned)
	}
	raw, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	var parsed map[string]string
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed["api_key"] != "cmp_sudo_saved" {
		t.Fatalf("unexpected saved config: %s (err=%v)", string(raw), err)
	}

	// RemoveCLIConfigFiles cleans up SUDO_USER's config too.
	if err := RemoveCLIConfigFiles(); err != nil {
		t.Fatalf("RemoveCLIConfigFiles failed: %v", err)
	}
	if _, err := os.Stat(wantPath); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed, stat err = %v", wantPath, err)
	}
}
