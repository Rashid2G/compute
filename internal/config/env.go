package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/network"
)

// ApplyEnvOverrides applies COMPUTE_* environment variables to cfg.
//
// Precedence is: built-in defaults -> JSON config file -> environment ->
// command-line flags. Callers apply CLI flags after this function. Environment
// overrides are applied even when no config file exists, so `computed` can be
// configured entirely from a `.env`-style environment.
//
// COMPUTE_DATA_DIR is kept as a compatibility root: it relocates the default
// database, image, VM and SSH-key paths. Explicit path variables always win.
// Malformed values fail fast and name the offending variable.
func ApplyEnvOverrides(cfg *GlobalConfig) error {
	if cfg == nil {
		return errors.New("nil config")
	}
	env := envReader{}

	// Compatibility root first, so explicit path variables below can win.
	if dataDir := strings.TrimSpace(os.Getenv("COMPUTE_DATA_DIR")); dataDir != "" {
		isDefaultRoot := func(p, suffix string) bool {
			if p == "" || p == filepath.Join(SystemDataDir, suffix) || strings.HasPrefix(p, "/home/") {
				return true
			}
			if home, err := userHomeDirFunc(); err == nil && strings.TrimSpace(home) != "" {
				if p == filepath.Join(home, ".compute", suffix) {
					return true
				}
			}
			return false
		}
		if isDefaultRoot(cfg.Server.DBPath, filepath.Join("data", "state.db")) || cfg.Server.DBPath == filepath.Join(SystemDataDir, "data", "compute.db") {
			cfg.Server.DBPath = filepath.Join(dataDir, "data", "state.db")
		}
		if isDefaultRoot(cfg.Images.ImagesDir, "images") {
			cfg.Images.ImagesDir = filepath.Join(dataDir, "images")
		}
		if isDefaultRoot(cfg.Images.VMsDir, "vms") {
			cfg.Images.VMsDir = filepath.Join(dataDir, "vms")
		}
		if isDefaultRoot(cfg.Images.SSHKeyPath, filepath.Join("images", "ssh", "id_ed25519")) {
			cfg.Images.SSHKeyPath = filepath.Join(dataDir, "images", "ssh", "id_ed25519")
		}
	}

	// Server / API.
	if rawMode := env.str("COMPUTE_MODE"); rawMode != "" {
		mode, err := NormalizeMode(rawMode)
		if err != nil {
			env.fail("COMPUTE_MODE", `one of "all-in-one" or "master"`, rawMode)
		} else {
			cfg.Server.Mode = mode
		}
	}
	listen := env.str("COMPUTE_LISTEN")
	bind := env.str("COMPUTE_BIND_ADDRESS")
	port := env.intValue("COMPUTE_API_PORT")
	if listen != "" {
		cfg.Server.ListenAddr = listen
	} else if bind != "" || port != 0 {
		host := bind
		if host == "" {
			host = cfg.Server.ListenHost()
		}
		if host == "" {
			host = "127.0.0.1"
		}
		if port == 0 {
			if _, pStr, err := net.SplitHostPort(strings.TrimPrefix(strings.TrimSpace(cfg.Server.ListenAddr), "tcp://")); err == nil {
				if p, err := strconv.Atoi(pStr); err == nil && p > 0 {
					port = p
				}
			}
			if port == 0 {
				port = 18080
			}
		}
		cfg.Server.ListenAddr = net.JoinHostPort(host, strconv.Itoa(port))
	}
	env.strInto("COMPUTE_DB_PATH", &cfg.Server.DBPath)
	env.strInto("COMPUTE_FIRECRACKER_BIN", &cfg.Server.FirecrackerBin)
	env.boolInto("COMPUTE_AUTH_ENABLED", &cfg.Server.AuthEnabled)
	env.boolInto("COMPUTE_SIGNUP_ENABLED", &cfg.Server.SignupEnabled)
	env.strInto("COMPUTE_ADMIN_SECRET", &cfg.Server.AdminSecret)
	env.strInto("COMPUTE_ADMIN_USERNAME", &cfg.Server.AdminUsername)
	env.strInto("COMPUTE_ADMIN_EMAIL", &cfg.Server.AdminEmail)
	env.strInto("COMPUTE_ADMIN_PASSWORD", &cfg.Server.AdminPassword)
	env.strInto("COMPUTE_PUBLIC_URL", &cfg.Server.PublicURL)
	env.strInto("COMPUTE_EDGE_LISTEN", &cfg.Server.EdgeListen)
	env.boolInto("COMPUTE_CGROUP_ENFORCE", &cfg.Server.CgroupEnforce)
	env.boolInto("COMPUTE_JAILER_ENABLED", &cfg.Server.JailerEnabled)
	env.strInto("COMPUTE_JAILER_BIN", &cfg.Server.JailerBinary)
	env.strInto("COMPUTE_JAILER_DIR", &cfg.Server.JailerBaseDir)
	env.strInto("COMPUTE_TLS_CERT_FILE", &cfg.Server.TLSCertFile)
	env.strInto("COMPUTE_TLS_KEY_FILE", &cfg.Server.TLSKeyFile)
	env.strInto("COMPUTE_SERVE_DOMAIN", &cfg.Server.ServeDomain)
	env.strInto("COMPUTE_SERVE_BIND", &cfg.Server.ServeBind)
	env.intInto("COMPUTE_SERVE_PORT_START", &cfg.Server.ServePortStart)
	env.intInto("COMPUTE_SERVE_PORT_END", &cfg.Server.ServePortEnd)
	env.strInto("COMPUTE_SERVE_TLS_CERT_FILE", &cfg.Server.ServeTLSCertFile)
	env.strInto("COMPUTE_SERVE_TLS_KEY_FILE", &cfg.Server.ServeTLSKeyFile)
	env.strInto("COMPUTE_SERVE_TOKEN_KEY", &cfg.Server.ServeTokenKey)
	env.strInto("COMPUTE_TRUSTED_PROXIES", &cfg.Server.TrustedProxies)
	if v := env.str("COMPUTE_RATE_LIMIT_ENABLED"); v != "" {
		b := strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
		cfg.Server.RateLimitEnabled = &b
	}
	if v := env.boolValue("COMPUTE_AUTO_BOOTSTRAP"); v != nil {
		cfg.Server.AutoBootstrap = v
	}
	env.boolInto("COMPUTE_TAILSCALE_SERVE", &cfg.Server.TailscaleServe)
	env.intInto("COMPUTE_TAILSCALE_SERVE_PORT", &cfg.Server.TailscaleServePort)

	// Network.
	if v := env.str("COMPUTE_NETWORK_MODE"); v != "" {
		cfg.Network.Mode = network.Mode(strings.ToLower(v))
	}
	env.strInto("COMPUTE_BRIDGE_NAME", &cfg.Network.BridgeName)
	env.strInto("COMPUTE_BRIDGE_IP", &cfg.Network.BridgeIP)
	env.strInto("COMPUTE_SUBNET", &cfg.Network.SubnetCIDR)
	env.strInto("COMPUTE_GATEWAY_IP", &cfg.Network.GatewayIP)
	env.strInto("COMPUTE_PHYSICAL_NIC", &cfg.Network.PhysicalNIC)
	env.strInto("COMPUTE_NETWORK_BASE_DOMAIN", &cfg.Network.BaseDomain)
	env.boolInto("COMPUTE_LINK_OTHER_BRIDGES", &cfg.Network.LinkAllBridges)
	env.csvInto("COMPUTE_LINKED_BRIDGES", &cfg.Network.LinkedBridges)
	if v := env.boolValue("COMPUTE_NETWORK_EGRESS_FIREWALL"); v != nil {
		cfg.Network.EgressFirewallEnabled = v
	}
	if v := env.boolValue("COMPUTE_NETWORK_BLOCK_HOST_BRIDGE_PORTS"); v != nil {
		cfg.Network.BlockHostBridgePorts = v
	}
	env.cidrListInto("COMPUTE_NETWORK_EGRESS_DENY_CIDRS", &cfg.Network.EgressDenyCIDRs)
	env.cidrListInto("COMPUTE_NETWORK_EGRESS_ALLOW_CIDRS", &cfg.Network.EgressAllowCIDRs)

	// Default VM specs.
	env.intInto("COMPUTE_DEFAULT_VCPUS", &cfg.Defaults.VCPUs)
	env.intInto("COMPUTE_DEFAULT_MEMORY_MB", &cfg.Defaults.MemoryMB)
	env.intInto("COMPUTE_DEFAULT_DISK_MB", &cfg.Defaults.DiskSizeMB)
	env.strInto("COMPUTE_DEFAULT_IMAGE", &cfg.Defaults.Image)

	// Images.
	env.strInto("COMPUTE_IMAGES_DIR", &cfg.Images.ImagesDir)
	env.strInto("COMPUTE_VMS_DIR", &cfg.Images.VMsDir)
	env.strInto("COMPUTE_DEFAULT_KERNEL", &cfg.Images.DefaultKernel)
	env.strInto("COMPUTE_DEFAULT_ROOTFS", &cfg.Images.DefaultRootfs)
	env.strInto("COMPUTE_SSH_KEY_PATH", &cfg.Images.SSHKeyPath)

	// Capacity.
	env.intInto("COMPUTE_MAX_RUNNING_VMS", &cfg.Resources.MaxRunningVMs)
	env.intInto("COMPUTE_MAX_TOTAL_VCPUS", &cfg.Resources.MaxTotalVCPUs)
	env.intInto("COMPUTE_MAX_TOTAL_MEMORY_MB", &cfg.Resources.MaxTotalMemoryMB)
	env.int64Into("COMPUTE_MAX_TOTAL_DISK_MB", &cfg.Resources.MaxTotalDiskMB)
	env.int64Into("COMPUTE_MIN_FREE_DISK_MB", &cfg.Resources.MinFreeDiskSpaceMB)

	// Jobs.
	env.boolInto("COMPUTE_JOBS_LOCAL_EXECUTION", &cfg.Jobs.LocalExecution)
	env.intInto("COMPUTE_JOBS_MAX_CONCURRENT", &cfg.Jobs.MaxConcurrent)
	env.durationSecondsInto("COMPUTE_JOBS_BOOT_TIMEOUT_SECONDS", &cfg.Jobs.BootTimeoutSeconds)

	// DNS.
	env.boolInto("COMPUTE_DNS_ENABLED", &cfg.DNS.Enabled)
	env.strInto("COMPUTE_DNS_LISTEN", &cfg.DNS.Listen)
	env.strInto("COMPUTE_DNS_BASE_DOMAIN", &cfg.DNS.BaseDomain)
	env.csvInto("COMPUTE_DNS_EXTRA_BASE_DOMAINS", &cfg.DNS.ExtraBaseDomains)
	env.csvInto("COMPUTE_DNS_HOST_ADDRESSES", &cfg.DNS.HostAddresses)

	return env.err()
}

type envReader struct {
	errs []error
}

func (e *envReader) err() error {
	return errors.Join(e.errs...)
}

func (e *envReader) fail(name, expected, value string) {
	e.errs = append(e.errs, fmt.Errorf("invalid %s=%q: expected %s", name, value, expected))
}

// str returns a trimmed non-empty value, or "" when unset/empty.
func (e *envReader) str(name string) string {
	return strings.TrimSpace(os.Getenv(name))
}

func (e *envReader) strInto(name string, dst *string) {
	if v, ok := os.LookupEnv(name); ok {
		v = strings.TrimSpace(v)
		if v != "" {
			*dst = v
		}
	}
}

func (e *envReader) boolInto(name string, dst *bool) {
	if v := e.boolValue(name); v != nil {
		*dst = *v
	}
}

func (e *envReader) boolValue(name string) *bool {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return nil
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	switch strings.ToLower(raw) {
	case "1", "true", "yes", "on":
		v := true
		return &v
	case "0", "false", "no", "off":
		v := false
		return &v
	default:
		e.fail(name, "a boolean (true/false, 1/0, yes/no, on/off)", raw)
		return nil
	}
}

func (e *envReader) intInto(name string, dst *int) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		e.fail(name, "an integer", raw)
		return
	}
	if v >= 0 {
		*dst = v
	}
}

func (e *envReader) intValue(name string) int {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return 0
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		e.fail(name, "an integer", raw)
		return 0
	}
	return v
}

func (e *envReader) int64Into(name string, dst *int64) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		e.fail(name, "an integer", raw)
		return
	}
	*dst = v
}

func (e *envReader) durationSecondsInto(name string, dst *int) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		e.fail(name, "a non-negative number of seconds", raw)
		return
	}
	*dst = v
}

func (e *envReader) csvInto(name string, dst *[]string) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		*dst = nil
		return
	}
	var out []string
	for _, item := range strings.Split(raw, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	*dst = out
}

func (e *envReader) cidrListInto(name string, dst *[]string) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		*dst = nil
		return
	}
	var out []string
	for _, item := range strings.Split(raw, ",") {
		if item = strings.TrimSpace(item); item != "" {
			if _, _, err := net.ParseCIDR(item); err != nil {
				e.fail(name, "a comma-separated list of valid CIDRs", raw)
				return
			}
			out = append(out, item)
		}
	}
	*dst = out
}

// ParseDurationEnv parses a duration environment variable, returning def when
// unset. It is exported for callers outside config that need consistent errors.
func ParseDurationEnv(name string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def, nil
	}
	v, err := time.ParseDuration(raw)
	if err != nil {
		return def, fmt.Errorf("invalid %s=%q: expected a duration such as 30s or 2m", name, raw)
	}
	return v, nil
}
