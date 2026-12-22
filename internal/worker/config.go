package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Rashid2G/compute/pkg/api"
)

type Config struct {
	HomeDir         string   `json:"home_dir,omitempty"`
	ControlPlaneURL string   `json:"control_plane"`
	WorkerID        string   `json:"worker_id,omitempty"`
	Name            string   `json:"name"`
	PoolID          string   `json:"pool_id,omitempty"`
	Token           string   `json:"token,omitempty"`
	CredentialsFile string   `json:"credentials_file,omitempty"`
	CACertPath      string   `json:"ca_cert_path,omitempty"`
	StateDir        string   `json:"state_dir,omitempty"`
	MaxVCPUs        int      `json:"max_vcpus,omitempty"`
	MaxMemoryMB     int      `json:"max_memory_mb,omitempty"`
	MaxDiskMB       int      `json:"max_disk_mb,omitempty"`
	Runtimes        []string `json:"runtimes,omitempty"`

	// Host runtime. A worker executes jobs inside its own Firecracker VMs, so
	// it needs the same image, network and cgroup configuration as a daemon.
	FirecrackerBin        string   `json:"firecracker_bin,omitempty"`
	JailerEnabled         bool     `json:"jailer_enabled,omitempty"`
	JailerBinary          string   `json:"jailer_binary,omitempty"`
	JailerBaseDir         string   `json:"jailer_base_dir,omitempty"`
	HealthListen          string   `json:"health_listen,omitempty"`
	AutoInitImages        bool     `json:"auto_init_images,omitempty"`
	CgroupParent          string   `json:"cgroup_parent,omitempty"`
	CgroupEnforce         bool     `json:"cgroup_enforce,omitempty"`
	ImagesDir             string   `json:"images_dir,omitempty"`
	VMsDir                string   `json:"vms_dir,omitempty"`
	SSHKeyPath            string   `json:"ssh_key_path,omitempty"`
	DefaultKernel         string   `json:"default_kernel,omitempty"`
	DefaultRootfs         string   `json:"default_rootfs,omitempty"`
	NetworkMode           string   `json:"network_mode,omitempty"`
	BridgeName            string   `json:"bridge_name,omitempty"`
	BridgeIP              string   `json:"bridge_ip,omitempty"`
	SubnetCIDR            string   `json:"subnet,omitempty"`
	GatewayIP             string   `json:"gateway_ip,omitempty"`
	EgressFirewallEnabled *bool    `json:"egress_firewall_enabled,omitempty"`
	EgressDenyCIDRs       []string `json:"egress_deny_cidrs,omitempty"`
	EgressAllowCIDRs      []string `json:"egress_allow_cidrs,omitempty"`
	BlockHostBridgePorts  *bool    `json:"block_host_bridge_ports,omitempty"`
	BootTimeout           int      `json:"boot_timeout_seconds,omitempty"`
	// AllowLocalExec runs assignments with the host shell instead of a microVM.
	// This is a development-only escape hatch and must never be used on a
	// shared or production worker.
	AllowLocalExec bool `json:"allow_local_exec,omitempty"`
	// HostControlMode governs post-enrollment host management from the control
	// plane: "full" (default: interactive shell + provisioning + probe),
	// "provision-only" (provisioning + probe, no interactive shell), or "off"
	// (read-only probe only).
	HostControlMode string `json:"host_control,omitempty"`
}

const (
	HostControlFull          = "full"
	HostControlProvisionOnly = "provision-only"
	HostControlOff           = "off"
)

// NormalizeHostControlMode validates and normalizes a worker host control mode.
func NormalizeHostControlMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", HostControlFull:
		return HostControlFull, nil
	case HostControlProvisionOnly, "provision":
		return HostControlProvisionOnly, nil
	case HostControlOff, "none", "disabled":
		return HostControlOff, nil
	default:
		return "", fmt.Errorf("invalid host_control mode %q (expected full, provision-only, or off)", raw)
	}
}

// EffectiveHostControlMode returns the normalized host control mode (defaults to "full").
func (c Config) EffectiveHostControlMode() string {
	mode, err := NormalizeHostControlMode(c.HostControlMode)
	if err != nil {
		return HostControlOff
	}
	return mode
}

// AllowsHostShell reports whether the control plane may open interactive host shells.
func (c Config) AllowsHostShell() bool {
	return c.EffectiveHostControlMode() == HostControlFull
}

// AllowsHostProvision reports whether the control plane may run host provisioning recipes.
func (c Config) AllowsHostProvision() bool {
	m := c.EffectiveHostControlMode()
	return m == HostControlFull || m == HostControlProvisionOnly
}

// AdvertisedFeatures returns the full list of worker features advertised during handshake.
func (c Config) AdvertisedFeatures() []string {
	feats := append([]string(nil), DefaultWorkerFeatures...)
	feats = append(feats, "host_probe")
	if c.AllowsHostProvision() {
		feats = append(feats, "host_provision", "host_uninstall")
	}
	if c.AllowsHostShell() {
		feats = append(feats, "host_shell")
	}
	return feats
}

// ApplyHomeDefaults derives StateDir, VMsDir, ImagesDir, SSHKeyPath,
// FirecrackerBin, JailerBinary, and CredentialsFile from HomeDir when HomeDir
// is set and individual paths were not explicitly customized.
func (c *Config) ApplyHomeDefaults() {
	home := strings.TrimSpace(c.HomeDir)
	if home == "" {
		return
	}
	layout := ResolveHomeLayout(home)
	c.HomeDir = layout.HomeDir
	if c.StateDir == "" || c.StateDir == "/var/lib/compute-worker" {
		c.StateDir = layout.DataDir
	}
	if c.VMsDir == "" || c.VMsDir == "/var/lib/compute-worker/vms" {
		c.VMsDir = layout.VMsDir
	}
	if c.ImagesDir == "" || c.ImagesDir == "/var/lib/compute/images" {
		c.ImagesDir = layout.ImagesDir
	}
	if c.SSHKeyPath == "" || c.SSHKeyPath == "/var/lib/compute/images/ssh/id_ed25519" {
		c.SSHKeyPath = layout.SSHKeyPath
	}
	if c.FirecrackerBin == "" || c.FirecrackerBin == "/usr/local/bin/firecracker" {
		if _, err := os.Stat(layout.FirecrackerBin); err == nil {
			c.FirecrackerBin = layout.FirecrackerBin
		} else if _, err := os.Stat("/usr/local/bin/firecracker"); err != nil {
			c.FirecrackerBin = layout.FirecrackerBin
		}
	}
	if c.JailerBinary == "" || c.JailerBinary == "/usr/local/bin/jailer" {
		if _, err := os.Stat(layout.JailerBin); err == nil {
			c.JailerBinary = layout.JailerBin
		} else if _, err := os.Stat("/usr/local/bin/jailer"); err != nil {
			c.JailerBinary = layout.JailerBin
		}
	}
	if c.CredentialsFile == "" {
		if _, err := os.Stat(layout.CredentialsFile); err == nil {
			c.CredentialsFile = layout.CredentialsFile
		}
	}
}

func LoadConfig(path string) (Config, error) {
	var c Config
	if path != "" {
		b, e := os.ReadFile(path)
		if e != nil {
			return c, e
		}
		if strings.EqualFold(strings.TrimPrefix(strings.ToLower(path), "."), "toml") || strings.HasSuffix(strings.ToLower(path), ".toml") {
			parseTOML(b, &c)
		} else if e = json.Unmarshal(b, &c); e != nil {
			return c, e
		}
	}
	env := func(key string, dst *string) {
		if v := os.Getenv(key); v != "" {
			*dst = v
		}
	}
	env("COMPUTE_WORKER_HOME", &c.HomeDir)
	env("COMPUTE_CONTROL_PLANE", &c.ControlPlaneURL)
	env("COMPUTE_WORKER_ID", &c.WorkerID)
	env("COMPUTE_WORKER_NAME", &c.Name)
	env("COMPUTE_POOL_ID", &c.PoolID)
	env("COMPUTE_WORKER_TOKEN", &c.Token)
	env("COMPUTE_CREDENTIALS_FILE", &c.CredentialsFile)
	env("COMPUTE_CA_CERT", &c.CACertPath)
	env("COMPUTE_WORKER_STATE_DIR", &c.StateDir)
	env("COMPUTE_FIRECRACKER_BIN", &c.FirecrackerBin)
	env("COMPUTE_IMAGES_DIR", &c.ImagesDir)
	env("COMPUTE_VMS_DIR", &c.VMsDir)
	env("COMPUTE_SSH_KEY_PATH", &c.SSHKeyPath)
	env("COMPUTE_DEFAULT_KERNEL", &c.DefaultKernel)
	env("COMPUTE_DEFAULT_ROOTFS", &c.DefaultRootfs)
	env("COMPUTE_NETWORK_MODE", &c.NetworkMode)
	env("COMPUTE_BRIDGE_NAME", &c.BridgeName)
	env("COMPUTE_BRIDGE_IP", &c.BridgeIP)
	env("COMPUTE_SUBNET", &c.SubnetCIDR)
	env("COMPUTE_GATEWAY_IP", &c.GatewayIP)
	if v := strings.TrimSpace(os.Getenv("COMPUTE_NETWORK_EGRESS_FIREWALL")); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			val := true
			c.EgressFirewallEnabled = &val
		case "0", "false", "no", "off":
			val := false
			c.EgressFirewallEnabled = &val
		}
	}
	if v := strings.TrimSpace(os.Getenv("COMPUTE_NETWORK_BLOCK_HOST_BRIDGE_PORTS")); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			val := true
			c.BlockHostBridgePorts = &val
		case "0", "false", "no", "off":
			val := false
			c.BlockHostBridgePorts = &val
		}
	}
	if v := strings.TrimSpace(os.Getenv("COMPUTE_NETWORK_EGRESS_DENY_CIDRS")); v != "" {
		var out []string
		for _, item := range strings.Split(v, ",") {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
		c.EgressDenyCIDRs = out
	}
	if v := strings.TrimSpace(os.Getenv("COMPUTE_NETWORK_EGRESS_ALLOW_CIDRS")); v != "" {
		var out []string
		for _, item := range strings.Split(v, ",") {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
		c.EgressAllowCIDRs = out
	}
	if v := strings.TrimSpace(os.Getenv("COMPUTE_WORKER_BOOT_TIMEOUT_SECONDS")); v != "" {
		var secs int
		if _, err := fmt.Sscanf(v, "%d", &secs); err != nil {
			return c, fmt.Errorf("invalid COMPUTE_WORKER_BOOT_TIMEOUT_SECONDS=%q: expected an integer", v)
		}
		c.BootTimeout = secs
	}
	if v := strings.TrimSpace(os.Getenv("COMPUTE_WORKER_MAX_VCPUS")); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
			return c, fmt.Errorf("invalid COMPUTE_WORKER_MAX_VCPUS=%q: expected an integer", v)
		}
		c.MaxVCPUs = n
	}
	if v := strings.TrimSpace(os.Getenv("COMPUTE_WORKER_MAX_MEMORY_MB")); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
			return c, fmt.Errorf("invalid COMPUTE_WORKER_MAX_MEMORY_MB=%q: expected an integer", v)
		}
		c.MaxMemoryMB = n
	}
	if v := strings.TrimSpace(os.Getenv("COMPUTE_WORKER_MAX_DISK_MB")); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
			return c, fmt.Errorf("invalid COMPUTE_WORKER_MAX_DISK_MB=%q: expected an integer", v)
		}
		c.MaxDiskMB = n
	}
	if v := strings.TrimSpace(os.Getenv("COMPUTE_WORKER_ALLOW_LOCAL_EXEC")); v != "" {
		c.AllowLocalExec = envBool(v)
	}
	env("COMPUTE_CGROUP_PARENT", &c.CgroupParent)
	if v := strings.TrimSpace(os.Getenv("COMPUTE_CGROUP_ENFORCE")); v != "" {
		c.CgroupEnforce = envBool(v)
	}
	if v := strings.TrimSpace(os.Getenv("COMPUTE_JAILER_ENABLED")); v != "" {
		c.JailerEnabled = envBool(v)
	}
	env("COMPUTE_JAILER_BIN", &c.JailerBinary)
	env("COMPUTE_JAILER_DIR", &c.JailerBaseDir)
	env("COMPUTE_WORKER_HEALTH_LISTEN", &c.HealthListen)
	if v := strings.TrimSpace(os.Getenv("COMPUTE_WORKER_AUTO_INIT_IMAGES")); v != "" {
		c.AutoInitImages = envBool(v)
	}
	env("COMPUTE_WORKER_HOST_CONTROL", &c.HostControlMode)
	if v := strings.TrimSpace(os.Getenv("COMPUTE_RUNTIMES")); v != "" {
		rts, err := ParseRuntimes(v)
		if err != nil {
			return c, fmt.Errorf("invalid COMPUTE_RUNTIMES=%q: %w", v, err)
		}
		c.Runtimes = rts
	} else if len(c.Runtimes) > 0 {
		rts, err := ParseRuntimes(strings.Join(c.Runtimes, ","))
		if err != nil {
			return c, fmt.Errorf("invalid runtimes config: %w", err)
		}
		c.Runtimes = rts
	}
	if strings.TrimSpace(c.HostControlMode) != "" {
		norm, err := NormalizeHostControlMode(c.HostControlMode)
		if err != nil {
			return c, err
		}
		c.HostControlMode = norm
	} else {
		c.HostControlMode = HostControlFull
	}
	if c.Name == "" {
		if hn, err := os.Hostname(); err == nil && strings.TrimSpace(hn) != "" {
			c.Name = strings.TrimSpace(hn)
		} else {
			c.Name = "compute-worker"
		}
	}
	if c.HomeDir != "" {
		c.ApplyHomeDefaults()
	}
	if c.StateDir == "" {
		c.StateDir = "/var/lib/compute-worker"
	}
	if c.ImagesDir == "" {
		c.ImagesDir = "/var/lib/compute/images"
	}
	if c.VMsDir == "" {
		c.VMsDir = filepath.Join(c.StateDir, "vms")
	}
	if c.SSHKeyPath == "" {
		c.SSHKeyPath = filepath.Join(c.ImagesDir, "ssh", "id_ed25519")
	}
	if c.DefaultKernel == "" {
		c.DefaultKernel = "vmlinux"
	}
	if c.DefaultRootfs == "" {
		c.DefaultRootfs = "ubuntu-24.04.ext4"
	}
	if c.FirecrackerBin == "" {
		c.FirecrackerBin = "/usr/local/bin/firecracker"
	}
	if c.JailerBinary == "" {
		c.JailerBinary = "/usr/local/bin/jailer"
	}
	if c.JailerBaseDir == "" {
		c.JailerBaseDir = "/srv/jailer"
	}
	if c.HealthListen == "" {
		c.HealthListen = "127.0.0.1:18081"
	}
	if c.BootTimeout <= 0 {
		c.BootTimeout = 90
	}
	if c.ControlPlaneURL == "" && c.CredentialsFile == "" {
		return c, errors.New("control plane URL is required")
	}
	return c, nil
}

// ParseRuntimes parses and validates a comma-separated runtime list (e.g. "firecracker,podman").
// Empty, "auto", or "all" returns nil (meaning advertise all auto-detected host runtimes).
func ParseRuntimes(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, ",")
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		rt := strings.ToLower(strings.TrimSpace(p))
		if rt == "" {
			continue
		}
		if rt == "fc" {
			rt = "firecracker"
		}
		switch rt {
		case "auto", "all":
			return nil, nil
		case "firecracker", "qemu", "podman":
		default:
			return nil, fmt.Errorf("invalid runtime %q (expected auto, firecracker, qemu, or podman)", rt)
		}
		if !seen[rt] {
			seen[rt] = true
			out = append(out, rt)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// FilterRuntimes restricts detected runtime capabilities to the requested allowlist.
// When allowed is empty, all detected runtimes are returned unchanged.
func FilterRuntimes(detected map[string]api.RuntimeCapability, allowed []string) map[string]api.RuntimeCapability {
	if len(allowed) == 0 {
		return detected
	}
	filtered := make(map[string]api.RuntimeCapability, len(allowed))
	for _, rt := range allowed {
		rt = strings.ToLower(strings.TrimSpace(rt))
		if rt == "fc" {
			rt = "firecracker"
		}
		if cap, ok := detected[rt]; ok {
			filtered[rt] = cap
		} else if rt != "" {
			filtered[rt] = api.RuntimeCapability{
				Kind:              rt,
				Available:         false,
				ReasonUnavailable: "not detected on host",
			}
		}
	}
	return filtered
}

func envBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
func parseTOML(b []byte, c *Config) {
	for _, line := range strings.Split(string(b), "\n") {
		p := strings.SplitN(strings.TrimSpace(strings.SplitN(line, "#", 2)[0]), "=", 2)
		if len(p) != 2 {
			continue
		}
		k, v := strings.TrimSpace(p[0]), strings.Trim(strings.TrimSpace(p[1]), "\"'")
		switch k {
		case "home_dir", "worker_home":
			c.HomeDir = v
		case "control_plane", "control_plane_url":
			c.ControlPlaneURL = v
		case "worker_id":
			c.WorkerID = v
		case "name":
			c.Name = v
		case "pool_id":
			c.PoolID = v
		case "token":
			c.Token = v
		case "credentials_file":
			c.CredentialsFile = v
		case "ca_cert_path":
			c.CACertPath = v
		case "state_dir":
			c.StateDir = v
		case "host_control", "host_control_mode":
			c.HostControlMode = v
		case "runtimes":
			if rts, err := ParseRuntimes(v); err == nil {
				c.Runtimes = rts
			}
		case "max_vcpus":
			var n int
			if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
				c.MaxVCPUs = n
			}
		case "max_memory_mb":
			var n int
			if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
				c.MaxMemoryMB = n
			}
		case "max_disk_mb":
			var n int
			if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
				c.MaxDiskMB = n
			}
		}
	}
}
