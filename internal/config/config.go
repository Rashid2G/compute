// Package config provides layered configuration for the Compute control plane
// (computed) and uniform node engine (embedded all-in-one or standalone compute-worker).
//
// Precedence: built-in defaults -> JSON config file -> COMPUTE_* environment variables -> CLI flags.
package config

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// ModeAllInOne runs both the control plane and an embedded nodeagent over PipeTransport.
	ModeAllInOne = "all-in-one"
	// ModeControlPlane runs only the control plane; workloads execute on remote compute-worker nodes.
	ModeControlPlane = "control-plane"

	DefaultListenAddr = "127.0.0.1:8080"
	DefaultDataDir    = "./data"
	DefaultNodeName   = "local"
	DefaultPoolID     = "default"
	DefaultLogFormat  = "json"
	DefaultLogLevel   = "info"
)

// NormalizeMode canonicalizes a daemon mode string. Empty defaults to all-in-one.
func NormalizeMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", ModeAllInOne, "allinone", "standalone", "local":
		return ModeAllInOne, nil
	case ModeControlPlane, "controlplane", "master":
		return ModeControlPlane, nil
	default:
		return "", fmt.Errorf("invalid mode %q: expected %q or %q", mode, ModeAllInOne, ModeControlPlane)
	}
}

// ControlPlaneConfig holds configuration for computed.
type ControlPlaneConfig struct {
	Mode          string `json:"mode,omitempty"`
	ListenAddr    string `json:"listen_addr,omitempty"`
	DataDir       string `json:"data_dir,omitempty"`
	DBPath        string `json:"db_path,omitempty"`
	ArtifactsDir  string `json:"artifacts_dir,omitempty"`
	AdminUsername string `json:"admin_username,omitempty"`
	AdminPassword string `json:"admin_password,omitempty"`
	JWTSecret     string `json:"jwt_secret,omitempty"`
	TokenTTL      string `json:"token_ttl,omitempty"`
	AllowedOrigin string `json:"allowed_origin,omitempty"`

	// Rate limiting (per-tenant APF).
	RateLimitRPS   float64 `json:"rate_limit_rps,omitempty"`
	RateLimitBurst int     `json:"rate_limit_burst,omitempty"`

	// Optional Edge DNS responder.
	DNSEnabled    bool   `json:"dns_enabled,omitempty"`
	DNSListenAddr string `json:"dns_listen_addr,omitempty"`
	DNSBaseDomain string `json:"dns_base_domain,omitempty"`
	DNSIngressIP  string `json:"dns_ingress_ip,omitempty"`

	// Optional L7 ingress listener (separate from API listen addr if desired).
	IngressListenAddr string `json:"ingress_listen_addr,omitempty"`

	// Optional TLS for the API listener.
	TLSCertFile string `json:"tls_cert_file,omitempty"`
	TLSKeyFile  string `json:"tls_key_file,omitempty"`

	// Logging & telemetry.
	LogFormat string `json:"log_format,omitempty"`
	LogLevel  string `json:"log_level,omitempty"`

	// Embedded node settings used only when Mode == "all-in-one".
	NoHostNet bool       `json:"no_host_net,omitempty"`
	Node      NodeConfig `json:"node,omitempty"`
}

// NodeConfig holds configuration for a uniform Compute node (compute-worker
// or the embedded nodeagent inside computed --mode all-in-one).
type NodeConfig struct {
	ServerURL         string            `json:"server_url,omitempty"`
	Token             string            `json:"token,omitempty"`
	NodeID            string            `json:"node_id,omitempty"`
	NodeName          string            `json:"node_name,omitempty"`
	PoolID            string            `json:"pool_id,omitempty"`
	StateDir          string            `json:"state_dir,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	WireGuardEndpoint string            `json:"wireguard_endpoint,omitempty"`
	HostUplinkIface   string            `json:"host_uplink_iface,omitempty"`
	NoCNI             bool              `json:"no_cni,omitempty"`
	NoDNS             bool              `json:"no_dns,omitempty"`
	DNSUpstreams      []string          `json:"dns_upstreams,omitempty"`
	FirecrackerBin    string            `json:"firecracker_bin,omitempty"`
	QEMUBin           string            `json:"qemu_bin,omitempty"`
	PodmanBin         string            `json:"podman_bin,omitempty"`
	PodmanStorageDir  string            `json:"podman_storage_dir,omitempty"`
	CgroupRoot        string            `json:"cgroup_root,omitempty"`
	ArtifactBaseURL   string            `json:"artifact_base_url,omitempty"`
	MinFreeDiskMB     int64             `json:"min_free_disk_mb,omitempty"`
	LogFormat         string            `json:"log_format,omitempty"`
	LogLevel          string            `json:"log_level,omitempty"`
}

// DefaultControlPlaneConfig returns sensible personal-machine defaults.
func DefaultControlPlaneConfig() ControlPlaneConfig {
	cfg := baseControlPlaneConfig()
	cfg.NormalizeDerived()
	return cfg
}

// baseControlPlaneConfig returns defaults with derived path fields left empty so
// JSON and environment overrides to DataDir/StateDir propagate cleanly during Load*.
func baseControlPlaneConfig() ControlPlaneConfig {
	return ControlPlaneConfig{
		Mode:           ModeAllInOne,
		ListenAddr:     DefaultListenAddr,
		DataDir:        DefaultDataDir,
		AdminUsername:  "admin",
		TokenTTL:       "24h",
		RateLimitRPS:   100,
		RateLimitBurst: 200,
		DNSListenAddr:  "127.0.0.1:1053",
		LogFormat:      DefaultLogFormat,
		LogLevel:       DefaultLogLevel,
		Node:           baseNodeConfig(),
	}
}

// DefaultNodeConfig returns sensible defaults for a standalone compute-worker.
func DefaultNodeConfig() NodeConfig {
	cfg := baseNodeConfig()
	cfg.StateDir = filepath.Join(DefaultDataDir, "node")
	cfg.NormalizeDerived()
	return cfg
}

func baseNodeConfig() NodeConfig {
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		host = DefaultNodeName
	}
	return NodeConfig{
		NodeName:       host,
		PoolID:         DefaultPoolID,
		FirecrackerBin: "firecracker",
		PodmanBin:      "podman",
		CgroupRoot:     "/sys/fs/cgroup/compute.slice",
		MinFreeDiskMB:  512,
		LogFormat:      DefaultLogFormat,
		LogLevel:       DefaultLogLevel,
	}
}

// NormalizeDerived fills derived paths from StateDir when left unset.
func (c *NodeConfig) NormalizeDerived() {
	if c.StateDir == "" {
		c.StateDir = filepath.Join(DefaultDataDir, "node")
	}
	if c.PodmanStorageDir == "" {
		c.PodmanStorageDir = filepath.Join(c.StateDir, "podman")
	}
	if c.PoolID == "" {
		c.PoolID = DefaultPoolID
	}
	if c.NodeName == "" {
		if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
			c.NodeName = strings.TrimSpace(h)
		} else {
			c.NodeName = DefaultNodeName
		}
	}
	if c.LogFormat == "" {
		c.LogFormat = DefaultLogFormat
	}
	if c.LogLevel == "" {
		c.LogLevel = DefaultLogLevel
	}
}

// NormalizeDerived fills derived paths from DataDir when left unset.
func (c *ControlPlaneConfig) NormalizeDerived() {
	if c.DataDir == "" {
		c.DataDir = DefaultDataDir
	}
	if c.DBPath == "" {
		c.DBPath = filepath.Join(c.DataDir, "compute.db")
	}
	if c.ArtifactsDir == "" {
		c.ArtifactsDir = filepath.Join(c.DataDir, "artifacts")
	}
	if c.Node.StateDir == "" {
		c.Node.StateDir = filepath.Join(c.DataDir, "node")
	}
	if c.Node.PodmanStorageDir == "" {
		c.Node.PodmanStorageDir = filepath.Join(c.Node.StateDir, "podman")
	}
	if c.ListenAddr == "" {
		c.ListenAddr = DefaultListenAddr
	}
	if c.AdminUsername == "" {
		c.AdminUsername = "admin"
	}
	if c.Node.PoolID == "" {
		c.Node.PoolID = DefaultPoolID
	}
	if c.Node.NodeName == "" {
		if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
			c.Node.NodeName = strings.TrimSpace(h)
		} else {
			c.Node.NodeName = DefaultNodeName
		}
	}
	if c.LogFormat == "" {
		c.LogFormat = DefaultLogFormat
	}
	if c.LogLevel == "" {
		c.LogLevel = DefaultLogLevel
	}
}

// ParsedTokenTTL parses TokenTTL or returns 24h when empty.
func (c ControlPlaneConfig) ParsedTokenTTL() (time.Duration, error) {
	raw := strings.TrimSpace(c.TokenTTL)
	if raw == "" {
		return 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid token_ttl %q: expected positive duration (e.g. 24h)", c.TokenTTL)
	}
	return d, nil
}

// EffectiveMode returns the normalized operating mode.
func (c ControlPlaneConfig) EffectiveMode() (string, error) {
	return NormalizeMode(c.Mode)
}

// DNSBaseDomains parses a comma-separated DNSBaseDomain into a clean slice.
func (c ControlPlaneConfig) DNSBaseDomains() []string {
	var out []string
	for _, z := range strings.Split(c.DNSBaseDomain, ",") {
		z = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(z), "."))
		if z != "" {
			out = append(out, z)
		}
	}
	return out
}

// ParsedDNSIngressIP parses DNSIngressIP if set.
func (c ControlPlaneConfig) ParsedDNSIngressIP() net.IP {
	raw := strings.TrimSpace(c.DNSIngressIP)
	if raw == "" {
		return nil
	}
	return net.ParseIP(raw)
}

// Validate checks ControlPlaneConfig invariants.
func (c ControlPlaneConfig) Validate() error {
	if _, err := c.EffectiveMode(); err != nil {
		return err
	}
	if _, err := c.ParsedTokenTTL(); err != nil {
		return err
	}
	if c.DNSEnabled && len(c.DNSBaseDomains()) == 0 {
		return fmt.Errorf("dns_base_domain (COMPUTE_DNS_BASE_DOMAIN) is required when dns_enabled is true")
	}
	if c.DNSIngressIP != "" && c.ParsedDNSIngressIP() == nil {
		return fmt.Errorf("invalid dns_ingress_ip %q", c.DNSIngressIP)
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		return fmt.Errorf("both tls_cert_file and tls_key_file must be set together")
	}
	if math.IsNaN(c.RateLimitRPS) || math.IsInf(c.RateLimitRPS, 0) || c.RateLimitRPS < 0 {
		return fmt.Errorf("rate_limit_rps must be a finite non-negative number, got %v", c.RateLimitRPS)
	}
	if c.RateLimitBurst < 0 {
		return fmt.Errorf("rate_limit_burst must be non-negative, got %d", c.RateLimitBurst)
	}
	if c.Node.MinFreeDiskMB < 0 {
		return fmt.Errorf("node.min_free_disk_mb must be non-negative, got %d", c.Node.MinFreeDiskMB)
	}
	return nil
}

// ValidateStandalone checks NodeConfig invariants for standalone compute-worker.
func (c NodeConfig) ValidateStandalone() error {
	if strings.TrimSpace(c.ServerURL) == "" {
		return fmt.Errorf("server URL is required (--server or COMPUTE_SERVER_URL)")
	}
	if strings.TrimSpace(c.StateDir) == "" {
		return fmt.Errorf("state directory is required (--state-dir or COMPUTE_STATE_DIR)")
	}
	if c.MinFreeDiskMB < 0 {
		return fmt.Errorf("min_free_disk_mb must be non-negative, got %d", c.MinFreeDiskMB)
	}
	return nil
}

// LoadControlPlaneConfig loads defaults, merges JSON file at configPath (if non-empty),
// and applies COMPUTE_* environment variable overrides.
func LoadControlPlaneConfig(configPath string) (ControlPlaneConfig, error) {
	cfg := baseControlPlaneConfig()
	if strings.TrimSpace(configPath) != "" {
		if err := readJSONFile(configPath, &cfg); err != nil {
			return cfg, err
		}
	}
	if err := ApplyControlPlaneEnv(&cfg); err != nil {
		return cfg, err
	}
	cfg.NormalizeDerived()
	return cfg, nil
}

// LoadNodeConfig loads defaults, merges JSON file at configPath (if non-empty),
// and applies COMPUTE_* environment variable overrides.
func LoadNodeConfig(configPath string) (NodeConfig, error) {
	cfg := baseNodeConfig()
	if strings.TrimSpace(configPath) != "" {
		if err := readJSONFile(configPath, &cfg); err != nil {
			return cfg, err
		}
	}
	if err := ApplyNodeEnv(&cfg); err != nil {
		return cfg, err
	}
	cfg.NormalizeDerived()
	return cfg, nil
}

func readJSONFile(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config %s: %w", path, err)
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("parse config %s: %w", path, err)
	}
	return nil
}

// ParseLabels parses a comma-separated list of key=value pairs into a map.
func ParseLabels(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := make(map[string]string)
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		k, v, ok := strings.Cut(item, "=")
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid label %q: expected key=value", item)
		}
		out[k] = v
	}
	return out, nil
}
