// Package project implements declarative compute.json discovery, validation,
// environment hashing, workspace delta synchronization, safe artifact
// extraction, per-project leasing, and in-memory secret helpers.
package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Rashid2G/compute/internal/runtime"
)

const (
	// ConfigFileName is the declarative project configuration filename.
	ConfigFileName = "compute.json"
	// DefaultSchemaURL is the default JSON schema identifier written into starter configs.
	DefaultSchemaURL = "https://compute.dev/schemas/compute.v2.json"
	// DefaultRuntime is the default sandbox execution backend.
	DefaultRuntime = string(runtime.KindFirecracker)
	// DefaultImage is the default base image for starter configs.
	DefaultImage = "ubuntu-24"
	// DefaultWorkdir is the default working directory inside the sandbox.
	DefaultWorkdir = "/workspace"
	// DefaultNetworkMode is the default sandbox network mode.
	DefaultNetworkMode = "isolated"
	// DefaultEgressDuringRun is the default egress policy during command execution.
	DefaultEgressDuringRun = "nat"
	// DefaultLifecycle is the default sandbox lifecycle mode.
	DefaultLifecycle = "warm"
)

// ErrNotFound is returned by Discover when no compute.json is found in the
// starting directory or any of its parents.
var ErrNotFound = errors.New("compute.json not found")

var (
	secretNameRe = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	envKeyRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Config represents the declarative v2 compute.json project specification.
type Config struct {
	Schema       string            `json:"$schema,omitempty"`
	Name         string            `json:"name"`
	Runtime      string            `json:"runtime,omitempty"`
	Image        string            `json:"image,omitempty"`
	Resources    ResourceSpec      `json:"resources,omitempty"`
	Network      NetworkSpec       `json:"network,omitempty"`
	Dependencies DependencySpec    `json:"dependencies,omitempty"`
	Workspace    WorkspaceSpec     `json:"workspace,omitempty"`
	Lifecycle    string            `json:"lifecycle,omitempty"`
	Scripts      map[string]string `json:"scripts,omitempty"`
}

// ResourceSpec defines requested compute resources for a project sandbox.
type ResourceSpec struct {
	VCPUs    int `json:"vcpus,omitempty"`
	MemoryMB int `json:"memory_mb,omitempty"`
	DiskGB   int `json:"disk_gb,omitempty"`
}

// NetworkSpec defines sandbox networking and egress policy.
type NetworkSpec struct {
	Mode            string `json:"mode,omitempty"`
	EgressDuringRun string `json:"egress_during_run,omitempty"`
}

// DependencySpec defines packages, setup commands, non-secret env vars,
// secret names (never values), and dependency cache key files.
type DependencySpec struct {
	Apt       []string          `json:"apt,omitempty"`
	Apk       []string          `json:"apk,omitempty"`
	Dnf       []string          `json:"dnf,omitempty"`
	Setup     []string          `json:"setup,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Secrets   []string          `json:"secrets,omitempty"`
	CacheKeys []string          `json:"cache_keys,omitempty"`
}

// WorkspaceSpec defines workspace directory, ignore behavior, and pullable outputs.
type WorkspaceSpec struct {
	Workdir          string   `json:"workdir,omitempty"`
	RespectGitignore *bool    `json:"respect_gitignore,omitempty"`
	Ignore           []string `json:"ignore,omitempty"`
	Outputs          []string `json:"outputs,omitempty"`
}

// ShouldRespectGitignore reports whether workspace sync should honor .gitignore rules.
func (w WorkspaceSpec) ShouldRespectGitignore() bool {
	if w.RespectGitignore == nil {
		return true
	}
	return *w.RespectGitignore
}

// ApplyDefaults populates omitted optional fields with safe v2 defaults and
// normalizes known enum fields. Invalid values are left intact for Validate.
func (c *Config) ApplyDefaults() {
	if c == nil {
		return
	}
	if strings.TrimSpace(c.Runtime) == "" {
		c.Runtime = DefaultRuntime
	} else if kind, err := runtime.NormalizeKind(c.Runtime); err == nil {
		c.Runtime = string(kind)
	}
	if strings.TrimSpace(c.Network.Mode) == "" {
		c.Network.Mode = DefaultNetworkMode
	} else {
		c.Network.Mode = strings.ToLower(strings.TrimSpace(c.Network.Mode))
	}
	if strings.TrimSpace(c.Network.EgressDuringRun) == "" {
		c.Network.EgressDuringRun = DefaultEgressDuringRun
	} else {
		c.Network.EgressDuringRun = strings.ToLower(strings.TrimSpace(c.Network.EgressDuringRun))
	}
	if strings.TrimSpace(c.Workspace.Workdir) == "" {
		c.Workspace.Workdir = DefaultWorkdir
	} else {
		c.Workspace.Workdir = strings.TrimSpace(c.Workspace.Workdir)
	}
	if c.Workspace.RespectGitignore == nil {
		t := true
		c.Workspace.RespectGitignore = &t
	}
	if strings.TrimSpace(c.Lifecycle) == "" {
		c.Lifecycle = DefaultLifecycle
	} else {
		c.Lifecycle = strings.ToLower(strings.TrimSpace(c.Lifecycle))
	}
}

// Discover walks parent directories starting at startDir until compute.json
// is found. It returns the absolute config path and its containing directory.
func Discover(startDir string) (configPath, projectRoot string, err error) {
	if strings.TrimSpace(startDir) == "" {
		startDir = "."
	}
	abs, err := filepath.Abs(startDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve start directory %q: %w", startDir, err)
	}
	if info, statErr := os.Stat(abs); statErr == nil && !info.IsDir() {
		abs = filepath.Dir(abs)
	}

	dir := abs
	for {
		candidate := filepath.Join(dir, ConfigFileName)
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			return candidate, dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", ErrNotFound
		}
		dir = parent
	}
}

// Load reads, defaults, and validates a compute.json file from path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var cfg Config
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", path, err)
	}
	return &cfg, nil
}

// Validate verifies schema constraints and security invariants on cfg.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is nil")
	}
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("name is required")
	}

	if _, err := runtime.NormalizeKind(c.Runtime); err != nil {
		return fmt.Errorf("runtime: %w", err)
	}

	if c.Resources.VCPUs < 0 {
		return fmt.Errorf("resources.vcpus must be >= 0, got %d", c.Resources.VCPUs)
	}
	if c.Resources.MemoryMB < 0 {
		return fmt.Errorf("resources.memory_mb must be >= 0, got %d", c.Resources.MemoryMB)
	}
	if c.Resources.DiskGB < 0 {
		return fmt.Errorf("resources.disk_gb must be >= 0, got %d", c.Resources.DiskGB)
	}

	netMode := strings.ToLower(strings.TrimSpace(c.Network.Mode))
	switch netMode {
	case "", "isolated", "nat", "bridge", "none":
	default:
		return fmt.Errorf("network.mode %q must be one of isolated, nat, bridge, none", c.Network.Mode)
	}

	egress := strings.ToLower(strings.TrimSpace(c.Network.EgressDuringRun))
	switch egress {
	case "", "nat", "none":
	default:
		return fmt.Errorf("network.egress_during_run %q must be one of nat, none", c.Network.EgressDuringRun)
	}

	lifecycle := strings.ToLower(strings.TrimSpace(c.Lifecycle))
	switch lifecycle {
	case "", "warm", "ephemeral":
	default:
		return fmt.Errorf("lifecycle %q must be one of warm, ephemeral", c.Lifecycle)
	}

	if wd := strings.TrimSpace(c.Workspace.Workdir); wd != "" {
		if strings.ContainsRune(wd, '\x00') || !strings.HasPrefix(wd, "/") {
			return fmt.Errorf("workspace.workdir %q must be an absolute path", c.Workspace.Workdir)
		}
		for _, seg := range strings.Split(wd, "/") {
			if seg == ".." {
				return fmt.Errorf("workspace.workdir %q must not contain '..'", c.Workspace.Workdir)
			}
		}
	}

	for key := range c.Dependencies.Env {
		if !envKeyRe.MatchString(key) {
			return fmt.Errorf("dependencies.env contains invalid variable name %q", key)
		}
	}

	for _, name := range c.Dependencies.Secrets {
		if !secretNameRe.MatchString(name) {
			return fmt.Errorf("dependencies.secrets entry %q must be an env var name matching ^[A-Z_][A-Z0-9_]*$ (never include secret values)", name)
		}
	}

	for _, key := range c.Dependencies.CacheKeys {
		if err := validateRelativeProjectPath(key); err != nil {
			return fmt.Errorf("dependencies.cache_keys entry %q: %w", key, err)
		}
	}

	for _, out := range c.Workspace.Outputs {
		if err := validateRelativeProjectPath(out); err != nil {
			return fmt.Errorf("workspace.outputs entry %q: %w", out, err)
		}
	}

	return nil
}

// validateRelativeProjectPath ensures a declared relative project path cannot
// escape the project root or target protected metadata files (.git, compute.json).
func validateRelativeProjectPath(raw string) error {
	if raw == "" || strings.TrimSpace(raw) == "" {
		return errors.New("path must not be empty")
	}
	if strings.ContainsRune(raw, '\x00') {
		return errors.New("path must not contain NUL bytes")
	}
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, `\`) {
		return errors.New("absolute paths are not allowed")
	}
	if strings.ContainsRune(raw, '\\') {
		return errors.New("backslashes are not allowed")
	}
	if len(raw) >= 2 && raw[1] == ':' && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z')) {
		return errors.New("drive-prefixed paths are not allowed")
	}

	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return errors.New("path traversal ('..') is not allowed")
		}
		if seg == ".git" {
			return errors.New("accessing .git is forbidden")
		}
	}

	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return errors.New("path must stay within project root")
	}
	if cleaned == ".git" || strings.HasPrefix(cleaned, ".git/") {
		return errors.New("accessing .git is forbidden")
	}
	if cleaned == ConfigFileName {
		return fmt.Errorf("accessing %s is forbidden", ConfigFileName)
	}
	return nil
}

// GenerateStarter inspects projectDir for common project manifests and returns
// a ready-to-use default compute.json Config.
func GenerateStarter(projectDir string) (*Config, error) {
	if strings.TrimSpace(projectDir) == "" {
		projectDir = "."
	}
	absDir, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, fmt.Errorf("resolve project directory %q: %w", projectDir, err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("stat project directory %q: %w", projectDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("project path %q is not a directory", projectDir)
	}

	name := strings.TrimSpace(filepath.Base(absDir))
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = "project"
	}

	respectGitignore := true
	cfg := &Config{
		Schema:  DefaultSchemaURL,
		Name:    name,
		Runtime: DefaultRuntime,
		Image:   DefaultImage,
		Resources: ResourceSpec{
			VCPUs:    2,
			MemoryMB: 2048,
			DiskGB:   10,
		},
		Network: NetworkSpec{
			Mode:            DefaultNetworkMode,
			EgressDuringRun: DefaultEgressDuringRun,
		},
		Workspace: WorkspaceSpec{
			Workdir:          DefaultWorkdir,
			RespectGitignore: &respectGitignore,
		},
		Lifecycle: DefaultLifecycle,
		Scripts:   map[string]string{},
	}

	hasFile := func(rel string) bool {
		fi, statErr := os.Stat(filepath.Join(absDir, rel))
		return statErr == nil && !fi.IsDir()
	}

	switch {
	case hasFile("go.mod"):
		cfg.Dependencies.Apt = []string{"golang", "git", "build-essential"}
		cfg.Dependencies.CacheKeys = []string{"go.mod"}
		if hasFile("go.sum") {
			cfg.Dependencies.CacheKeys = append(cfg.Dependencies.CacheKeys, "go.sum")
		}
		cfg.Scripts = map[string]string{
			"build": "go build ./...",
			"test":  "go test ./...",
		}
	case hasFile("Cargo.toml"):
		cfg.Dependencies.Apt = []string{"build-essential", "pkg-config", "libssl-dev", "curl", "git"}
		cfg.Dependencies.CacheKeys = []string{"Cargo.toml"}
		if hasFile("Cargo.lock") {
			cfg.Dependencies.CacheKeys = append(cfg.Dependencies.CacheKeys, "Cargo.lock")
		}
		cfg.Scripts = map[string]string{
			"build": "cargo build",
			"test":  "cargo test",
		}
	case hasFile("package.json"):
		cfg.Dependencies.Apt = []string{"nodejs", "npm", "git"}
		cfg.Dependencies.CacheKeys = []string{"package.json"}
		switch {
		case hasFile("package-lock.json"):
			cfg.Dependencies.CacheKeys = append(cfg.Dependencies.CacheKeys, "package-lock.json")
			cfg.Dependencies.Setup = []string{"npm ci"}
		case hasFile("pnpm-lock.yaml"):
			cfg.Dependencies.CacheKeys = append(cfg.Dependencies.CacheKeys, "pnpm-lock.yaml")
			cfg.Dependencies.Setup = []string{"pnpm install --frozen-lockfile"}
		case hasFile("yarn.lock"):
			cfg.Dependencies.CacheKeys = append(cfg.Dependencies.CacheKeys, "yarn.lock")
			cfg.Dependencies.Setup = []string{"yarn install --frozen-lockfile"}
		case hasFile("bun.lockb"):
			cfg.Dependencies.CacheKeys = append(cfg.Dependencies.CacheKeys, "bun.lockb")
			cfg.Dependencies.Setup = []string{"bun install --frozen-lockfile"}
		case hasFile("bun.lock"):
			cfg.Dependencies.CacheKeys = append(cfg.Dependencies.CacheKeys, "bun.lock")
			cfg.Dependencies.Setup = []string{"bun install --frozen-lockfile"}
		default:
			cfg.Dependencies.Setup = []string{"npm install"}
		}
		cfg.Scripts = map[string]string{
			"build": "npm run build",
			"test":  "npm test",
		}
	case hasFile("pyproject.toml"):
		cfg.Dependencies.Apt = []string{"python3", "python3-venv", "python3-pip", "git"}
		cfg.Dependencies.CacheKeys = []string{"pyproject.toml"}
		if hasFile("uv.lock") {
			cfg.Dependencies.CacheKeys = append(cfg.Dependencies.CacheKeys, "uv.lock")
		} else if hasFile("poetry.lock") {
			cfg.Dependencies.CacheKeys = append(cfg.Dependencies.CacheKeys, "poetry.lock")
		}
		cfg.Dependencies.Setup = []string{"pip install -e ."}
		cfg.Scripts = map[string]string{
			"test": "pytest",
		}
	case hasFile("Makefile"):
		cfg.Dependencies.Apt = []string{"make", "build-essential", "git"}
		cfg.Dependencies.CacheKeys = []string{"Makefile"}
		cfg.Scripts = map[string]string{
			"build": "make",
			"test":  "make test",
		}
	default:
		cfg.Dependencies.Apt = []string{"git", "curl"}
		cfg.Scripts = map[string]string{
			"test": "echo 'Configure scripts in compute.json'",
		}
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}
