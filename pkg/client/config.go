package client

import (
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// Package-level hooks allow deterministic unit testing of sudo/home resolution.
var (
	geteuidFn     = os.Geteuid
	userHomeDirFn = os.UserHomeDir
	lookupUserFn  = user.Lookup
	chownFn       = os.Chown
)

// CLIConfigLocation describes the resolved on-disk CLI configuration path and
// optional target ownership (set when invoked via sudo by a non-root user).
type CLIConfigLocation struct {
	Path  string
	UID   int
	GID   int
	Chown bool
}

func sudoInvokingUser() (*user.User, bool) {
	if geteuidFn() != 0 {
		return nil, false
	}
	sudoUser := strings.TrimSpace(os.Getenv("SUDO_USER"))
	if sudoUser == "" || sudoUser == "root" || strings.ContainsAny(sudoUser, "/\\ \t\n\r") {
		return nil, false
	}
	u, err := lookupUserFn(sudoUser)
	if err != nil || u == nil || strings.TrimSpace(u.HomeDir) == "" {
		return nil, false
	}
	return u, true
}

func parseUserOwnership(u *user.User) (uid, gid int, ok bool) {
	if u == nil {
		return -1, -1, false
	}
	parsedUID, err1 := strconv.Atoi(strings.TrimSpace(u.Uid))
	parsedGID, err2 := strconv.Atoi(strings.TrimSpace(u.Gid))
	if err1 != nil || err2 != nil || parsedUID < 0 || parsedGID < 0 {
		return -1, -1, false
	}
	return parsedUID, parsedGID, true
}

// ResolveCLIConfigForWrite returns the config file path where `compute auth login`
// should persist credentials. When invoked under `sudo`, credentials are written
// to the invoking SUDO_USER's ~/.compute/config.json and chowned back to that
// user so both `compute` and `sudo compute` share the same credentials.
func ResolveCLIConfigForWrite() (CLIConfigLocation, error) {
	if explicit := strings.TrimSpace(os.Getenv("COMPUTE_CONFIG")); explicit != "" {
		return CLIConfigLocation{Path: explicit, UID: -1, GID: -1}, nil
	}
	if u, ok := sudoInvokingUser(); ok {
		loc := CLIConfigLocation{
			Path: filepath.Join(u.HomeDir, ".compute", "config.json"),
			UID:  -1,
			GID:  -1,
		}
		if uid, gid, hasIDs := parseUserOwnership(u); hasIDs {
			loc.UID = uid
			loc.GID = gid
			loc.Chown = true
		}
		return loc, nil
	}
	home, err := userHomeDirFn()
	if err != nil {
		return CLIConfigLocation{}, err
	}
	return CLIConfigLocation{
		Path: filepath.Join(home, ".compute", "config.json"),
		UID:  -1,
		GID:  -1,
	}, nil
}

// ResolveCLIConfigReadPaths returns the ordered list of CLI config file paths
// consulted when loading stored credentials.
func ResolveCLIConfigReadPaths() []string {
	if explicit := strings.TrimSpace(os.Getenv("COMPUTE_CONFIG")); explicit != "" {
		return []string{explicit}
	}
	var paths []string
	seen := make(map[string]struct{}, 2)
	add := func(p string) {
		p = filepath.Clean(p)
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	if home, err := userHomeDirFn(); err == nil && strings.TrimSpace(home) != "" {
		add(filepath.Join(home, ".compute", "config.json"))
	}
	if u, ok := sudoInvokingUser(); ok {
		add(filepath.Join(u.HomeDir, ".compute", "config.json"))
	}
	return paths
}

// SaveCLIConfigFile writes a JSON-encoded CLI config payload to the resolved
// writable config path with 0700 directory and 0600 file permissions. When run
// under sudo, ownership is preserved for SUDO_USER.
func SaveCLIConfigFile(conf any) (string, error) {
	loc, err := ResolveCLIConfigForWrite()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(loc.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(loc.Path, data, 0o600); err != nil {
		return "", err
	}
	if loc.Chown {
		_ = chownFn(dir, loc.UID, loc.GID)
		_ = chownFn(loc.Path, loc.UID, loc.GID)
	}
	return loc.Path, nil
}

// RemoveCLIConfigFiles removes stored CLI credentials from all resolved config
// locations (including SUDO_USER's config when run under sudo).
func RemoveCLIConfigFiles() error {
	var firstErr error
	for _, p := range ResolveCLIConfigReadPaths() {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = fmt.Errorf("remove %s: %w", p, err)
		}
	}
	return firstErr
}

func readAPIKeyFromFile(cfgFile string) string {
	data, err := os.ReadFile(cfgFile)
	if err != nil {
		return ""
	}
	var conf struct {
		APIKey string `json:"api_key"`
	}
	if json.Unmarshal(data, &conf) == nil {
		return strings.TrimSpace(conf.APIKey)
	}
	return ""
}
