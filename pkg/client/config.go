package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// DefaultServerURL is used when no server URL is configured in a profile or environment.
const DefaultServerURL = "http://127.0.0.1:8080"

// Environment variable names consulted for CLI/client configuration overrides.
const (
	EnvConfigPath = "COMPUTE_CONFIG"
	EnvProfile    = "COMPUTE_PROFILE"
	EnvAPIURL     = "COMPUTE_API_URL"
	EnvAPIToken   = "COMPUTE_API_TOKEN"
	EnvTenant     = "COMPUTE_TENANT"
)

// Package-level hooks allow deterministic unit testing of sudo/home resolution.
var (
	geteuidFn     = os.Geteuid
	userHomeDirFn = os.UserHomeDir
	lookupUserFn  = user.Lookup
	chownFn       = os.Chown
)

// Profile stores connection and auth settings for a named Compute control plane.
type Profile struct {
	ServerURL     string `json:"server_url,omitempty"`
	Token         string `json:"token,omitempty"`
	DefaultTenant string `json:"default_tenant,omitempty"`
}

// Config is the on-disk ~/.compute/config.json schema supporting both top-level
// defaults and named profiles.
type Config struct {
	CurrentProfile string             `json:"current_profile,omitempty"`
	ServerURL      string             `json:"server_url,omitempty"`
	Token          string             `json:"token,omitempty"`
	DefaultTenant  string             `json:"default_tenant,omitempty"`
	Profiles       map[string]Profile `json:"profiles,omitempty"`
}

// ConfigLocation describes a resolved config path and optional target ownership
// (set when invoked via sudo by a non-root user).
type ConfigLocation struct {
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

// ResolveConfigForWrite returns the config file path where credentials should be
// persisted. When invoked under sudo, credentials are written to SUDO_USER's
// ~/.compute/config.json and chowned back to that user.
func ResolveConfigForWrite() (ConfigLocation, error) {
	if explicit := strings.TrimSpace(os.Getenv(EnvConfigPath)); explicit != "" {
		return ConfigLocation{Path: explicit, UID: -1, GID: -1}, nil
	}
	if u, ok := sudoInvokingUser(); ok {
		loc := ConfigLocation{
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
		return ConfigLocation{}, err
	}
	return ConfigLocation{
		Path: filepath.Join(home, ".compute", "config.json"),
		UID:  -1,
		GID:  -1,
	}, nil
}

// ResolveConfigReadPaths returns the ordered list of config file paths consulted
// when loading stored credentials.
func ResolveConfigReadPaths() []string {
	if explicit := strings.TrimSpace(os.Getenv(EnvConfigPath)); explicit != "" {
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

// DefaultConfigPath returns the primary ~/.compute/config.json path (honoring COMPUTE_CONFIG).
func DefaultConfigPath() (string, error) {
	loc, err := ResolveConfigForWrite()
	if err != nil {
		return "", err
	}
	return loc.Path, nil
}

// LoadConfig reads a Config from path (or the default resolved path if path is empty).
// If no config file exists, a zero-value Config is returned with no error.
func LoadConfig(path string) (*Config, error) {
	var candidates []string
	if strings.TrimSpace(path) != "" {
		candidates = []string{path}
	} else {
		candidates = ResolveConfigReadPaths()
	}

	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read config %s: %w", p, err)
		}
		var cfg Config
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", p, err)
		}
		return &cfg, nil
	}
	return &Config{}, nil
}

// SaveConfig atomically writes cfg to path (or the resolved writable config path
// if path is empty) with 0700 directory and 0600 file permissions.
func SaveConfig(cfg *Config, path string) (string, error) {
	if cfg == nil {
		return "", errors.New("config is nil")
	}

	var loc ConfigLocation
	var err error
	if strings.TrimSpace(path) != "" {
		loc = ConfigLocation{Path: path, UID: -1, GID: -1}
	} else {
		loc, err = ResolveConfigForWrite()
		if err != nil {
			return "", err
		}
	}

	dir := filepath.Dir(loc.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create config dir %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	tmp := loc.Path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return "", fmt.Errorf("write temp config %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, loc.Path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("rename config %s: %w", loc.Path, err)
	}
	if loc.Chown {
		_ = chownFn(dir, loc.UID, loc.GID)
		_ = chownFn(loc.Path, loc.UID, loc.GID)
	}
	return loc.Path, nil
}

// RemoveConfig removes the config file at path, or all resolved config paths if empty.
func RemoveConfig(path string) error {
	var paths []string
	if strings.TrimSpace(path) != "" {
		paths = []string{path}
	} else {
		paths = ResolveConfigReadPaths()
	}
	var firstErr error
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = fmt.Errorf("remove %s: %w", p, err)
		}
	}
	return firstErr
}

// SetProfile inserts or updates a named profile in cfg.
func (c *Config) SetProfile(name string, p Profile) {
	if c == nil {
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "default"
	}
	if c.Profiles == nil {
		c.Profiles = make(map[string]Profile)
	}
	c.Profiles[name] = p
}

// Resolve returns the effective Profile by merging top-level fields, the selected
// profile (explicit profileName, COMPUTE_PROFILE, or CurrentProfile), and
// environment variable overrides (COMPUTE_API_URL, COMPUTE_API_TOKEN, COMPUTE_TENANT).
func (c *Config) Resolve(profileName string) Profile {
	var eff Profile
	if c != nil {
		eff = Profile{
			ServerURL:     strings.TrimSpace(c.ServerURL),
			Token:         strings.TrimSpace(c.Token),
			DefaultTenant: strings.TrimSpace(c.DefaultTenant),
		}
		name := strings.TrimSpace(profileName)
		if name == "" {
			name = strings.TrimSpace(os.Getenv(EnvProfile))
		}
		if name == "" {
			name = strings.TrimSpace(c.CurrentProfile)
		}
		if name != "" && c.Profiles != nil {
			if p, ok := c.Profiles[name]; ok {
				if v := strings.TrimSpace(p.ServerURL); v != "" {
					eff.ServerURL = v
				}
				if v := strings.TrimSpace(p.Token); v != "" {
					eff.Token = v
				}
				if v := strings.TrimSpace(p.DefaultTenant); v != "" {
					eff.DefaultTenant = v
				}
			}
		}
	}

	if v := strings.TrimSpace(os.Getenv(EnvAPIURL)); v != "" {
		eff.ServerURL = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvAPIToken)); v != "" {
		eff.Token = v
	}
	if v := strings.TrimSpace(os.Getenv(EnvTenant)); v != "" {
		eff.DefaultTenant = v
	}

	if eff.ServerURL == "" {
		eff.ServerURL = DefaultServerURL
	}
	eff.ServerURL = strings.TrimRight(eff.ServerURL, "/")
	return eff
}

// NewClientFromConfig constructs a Client using cfg resolved for profileName.
// Additional opts override the resolved config values.
func NewClientFromConfig(cfg *Config, profileName string, opts ...Option) *Client {
	p := cfg.Resolve(profileName)
	baseOpts := []Option{WithToken(p.Token), WithTenant(p.DefaultTenant)}
	baseOpts = append(baseOpts, opts...)
	return New(p.ServerURL, baseOpts...)
}

// LoadClient loads config from disk (or defaults) and returns a configured Client.
func LoadClient(profileName string, opts ...Option) (*Client, error) {
	cfg, err := LoadConfig("")
	if err != nil {
		return nil, err
	}
	return NewClientFromConfig(cfg, profileName, opts...), nil
}
