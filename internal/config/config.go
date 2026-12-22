package config

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Rashid2G/compute/internal/network"
)

var (
	geteuidFunc     = os.Geteuid
	userHomeDirFunc = os.UserHomeDir
)

// SystemDataDir is the canonical data directory when running as root (systemd,
// Docker, or system-wide installs).
const SystemDataDir = "/var/lib/compute"

// DefaultDataDir returns the default root directory for Compute daemon state,
// base images, VM disks, and keys:
//   - COMPUTE_DATA_DIR if explicitly set in the environment,
//   - /var/lib/compute when running as root (euid == 0),
//   - ~/.compute when running as a non-root user.
func DefaultDataDir() string {
	if envDir := strings.TrimSpace(os.Getenv("COMPUTE_DATA_DIR")); envDir != "" {
		return envDir
	}
	if geteuidFunc() == 0 {
		return SystemDataDir
	}
	if home, err := userHomeDirFunc(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".compute")
	}
	return SystemDataDir
}

// Supported fixed VM tiers and limits
const (
	Tier1VCPU  = "1vcpu"
	Tier2VCPU  = "2vcpu"
	Tier4VCPU  = "4vcpu"
	Tier8VCPU  = "8vcpu"
	Tier16VCPU = "16vcpu"

	MaxVCPUsPerVM = 16

	DiskSize10GB      = 10240  // 10 GB in MB
	DiskSize50GB      = 51200  // 50 GB in MB
	DiskSize100GB     = 102400 // 100 GB in MB
	DefaultDiskSizeMB = DiskSize10GB

	DefaultImageName       = "ubuntu-24"
	DefaultRootfsName      = "ubuntu-24.04.ext4"
	DefaultQEMUImageName   = "ubuntu-24.04-cloudimg"
	DefaultPodmanImageName = "localhost/compute-base:ubuntu-24.04"

	// ModeAllInOne runs both the control plane and the local Firecracker runtime.
	ModeAllInOne = "all-in-one"
	// ModeMaster runs the control plane only; all microVMs run on remote workers.
	ModeMaster = "master"
)

// NormalizeMode canonicalizes a daemon mode string. Empty defaults to all-in-one.
func NormalizeMode(mode string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", ModeAllInOne, "allinone", "standalone", "local":
		return ModeAllInOne, nil
	case ModeMaster, "control-plane", "controlplane":
		return ModeMaster, nil
	default:
		return "", fmt.Errorf("invalid mode %q: expected %q or %q", mode, ModeAllInOne, ModeMaster)
	}
}

// VMTier defines a fixed specification tier for VMs
type VMTier struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	VCPUs       int    `json:"vcpus"`
	DefaultRAM  int    `json:"default_ram_mb"`
	DisksMB     []int  `json:"disks_mb"`
	Description string `json:"description"`
}

// GetSupportedTiers returns the fixed list of supported VM tiers
func GetSupportedTiers() []VMTier {
	return []VMTier{
		{
			ID:          "1vcpu",
			Name:        "1 vCPU (Micro)",
			VCPUs:       1,
			DefaultRAM:  2048,
			DisksMB:     []int{DiskSize50GB, DiskSize100GB},
			Description: "1 vCPU · 2 GiB RAM · 50 GB / 100 GB Disk",
		},
		{
			ID:          "2vcpu",
			Name:        "2 vCPU (Small)",
			VCPUs:       2,
			DefaultRAM:  4096,
			DisksMB:     []int{DiskSize50GB, DiskSize100GB},
			Description: "2 vCPU · 4 GiB RAM · 50 GB / 100 GB Disk",
		},
		{
			ID:          "4vcpu",
			Name:        "4 vCPU (Medium)",
			VCPUs:       4,
			DefaultRAM:  8192,
			DisksMB:     []int{DiskSize50GB, DiskSize100GB},
			Description: "4 vCPU · 8 GiB RAM · 50 GB / 100 GB Disk",
		},
	}
}

// ValidateAndNormalizeSpecs validates that vCPUs is in supported tiers {1, 2, 4, 8, 16}
// (up to MaxVCPUsPerVM), sets default RAM if omitted, and normalizes disk size.
func ValidateAndNormalizeSpecs(vcpus, memoryMB, diskMB int) (int, int, int, error) {
	// vCPUs check (supported tiers 1, 2, 4, 8, 16 up to MaxVCPUsPerVM)
	if vcpus <= 0 {
		vcpus = 1
	}
	if vcpus > MaxVCPUsPerVM || (vcpus != 1 && vcpus != 2 && vcpus != 4 && vcpus != 8 && vcpus != 16) {
		return 0, 0, 0, fmt.Errorf("invalid vcpus '%d': compute supports 1, 2, 4, 8, or 16 vcpus (max %d)", vcpus, MaxVCPUsPerVM)
	}

	// RAM is optional: if omitted or 0, default according to tier
	if memoryMB <= 0 {
		switch vcpus {
		case 1:
			memoryMB = 2048
		case 2:
			memoryMB = 4096
		case 4:
			memoryMB = 8192
		case 8:
			memoryMB = 16384
		case 16:
			memoryMB = 32768
		}
	} else if memoryMB < 128 {
		return 0, 0, 0, fmt.Errorf("invalid memory '%d MB': minimum memory is 128 MB", memoryMB)
	}

	// Disk size is customizable (defaults to DefaultDiskSizeMB if omitted, supports values in GB or MB)
	if diskMB <= 0 {
		diskMB = DefaultDiskSizeMB
	} else if diskMB < 512 {
		// Value was provided in GB (e.g. 10, 20, 50, 100)
		diskMB = diskMB * 1024
	}
	if diskMB < 512 {
		return 0, 0, 0, fmt.Errorf("invalid disk size '%d MB': minimum disk size is 512 MB", diskMB)
	}

	return vcpus, memoryMB, diskMB, nil
}

// ValidateImage validates that only Ubuntu 24 is accepted as a base image
func ValidateImage(image string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(image))
	if clean == "" || clean == "default" || clean == "ubuntu" || clean == "ubuntu-24" || clean == "ubuntu-24.04" || clean == "ubuntu-2404" {
		return DefaultImageName, nil
	}
	return "", fmt.Errorf("unsupported image '%s': only 'ubuntu-24' (Ubuntu 24.04 LTS) is supported; users can clone disks to run other VMs from their existing images", image)
}

var (
	reFirecrackerImage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$`)
	reQEMUImageName    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,255}$`)
	reQEMUImagePath    = regexp.MustCompile(`^/?[a-zA-Z0-9._/-]+\.(qcow2|img|iso)$`)
	reOCIRegistryHost  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*(:[0-9]{1,5})?$`)
	reOCIRepoSegment   = regexp.MustCompile(`^[a-z0-9]+([._-]{1,2}[a-z0-9]+)*$`)
	reOCITag           = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	reOCIDigest        = regexp.MustCompile(`^sha256:[0-9a-fA-F]{64}$`)
)

func normalizeRuntimeKind(runtimeKind string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(runtimeKind)) {
	case "", "firecracker", "microvm":
		return "firecracker", nil
	case "qemu", "full-vm", "fullvm":
		return "qemu", nil
	case "podman", "container", "oci":
		return "podman", nil
	default:
		return "", fmt.Errorf("unsupported runtime %q: expected firecracker, qemu, or podman", runtimeKind)
	}
}

func hasUnsafeImageChars(s string) bool {
	if strings.Contains(s, "..") {
		return true
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return true
		}
		switch r {
		case ';', '|', '&', '$', '`', '(', ')', '<', '>', '\\', '\'', '"', '!', '{', '}', '[', ']', '*', '?', '~':
			return true
		}
	}
	return false
}

// ValidateAndNormalizeSpecsForRuntime validates and normalizes vCPU, memory,
// and disk specifications according to the target sandbox runtime backend.
func ValidateAndNormalizeSpecsForRuntime(runtimeKind string, vcpus, memoryMB, diskMB int) (int, int, int, error) {
	kind, err := normalizeRuntimeKind(runtimeKind)
	if err != nil {
		return 0, 0, 0, err
	}

	switch kind {
	case "firecracker":
		return ValidateAndNormalizeSpecs(vcpus, memoryMB, diskMB)
	case "qemu":
		if vcpus <= 0 {
			vcpus = 2
		}
		if vcpus > MaxVCPUsPerVM {
			return 0, 0, 0, fmt.Errorf("invalid vcpus '%d': qemu supports 1 to %d vcpus", vcpus, MaxVCPUsPerVM)
		}
		if memoryMB <= 0 {
			memoryMB = vcpus * 1024
			if memoryMB < 2048 {
				memoryMB = 2048
			}
		} else if memoryMB < 256 {
			return 0, 0, 0, fmt.Errorf("invalid memory '%d MB': minimum memory for qemu is 256 MB", memoryMB)
		}
		if diskMB <= 0 {
			diskMB = 20480
		} else if diskMB < 512 {
			diskMB = diskMB * 1024
		}
		if diskMB < 1024 {
			return 0, 0, 0, fmt.Errorf("invalid disk size '%d MB': minimum disk size for qemu is 1024 MB", diskMB)
		}
		return vcpus, memoryMB, diskMB, nil
	case "podman":
		if vcpus <= 0 {
			vcpus = 1
		}
		if vcpus > MaxVCPUsPerVM {
			return 0, 0, 0, fmt.Errorf("invalid vcpus '%d': podman supports 1 to %d vcpus", vcpus, MaxVCPUsPerVM)
		}
		if memoryMB <= 0 {
			memoryMB = 512
		} else if memoryMB < 64 {
			return 0, 0, 0, fmt.Errorf("invalid memory '%d MB': minimum memory for podman is 64 MB", memoryMB)
		}
		if diskMB <= 0 {
			diskMB = 0
		} else if diskMB < 512 {
			diskMB = diskMB * 1024
		}
		return vcpus, memoryMB, diskMB, nil
	default:
		return 0, 0, 0, fmt.Errorf("unsupported runtime %q", runtimeKind)
	}
}

// ValidateImageForRuntime validates and normalizes an image reference for the
// specified sandbox runtime backend.
func ValidateImageForRuntime(runtimeKind, image string) (string, error) {
	kind, err := normalizeRuntimeKind(runtimeKind)
	if err != nil {
		return "", err
	}

	trimmed := strings.TrimSpace(image)
	if trimmed != "" && hasUnsafeImageChars(trimmed) {
		return "", fmt.Errorf("invalid image reference %q: contains disallowed characters or path traversal", image)
	}

	switch kind {
	case "firecracker":
		lower := strings.ToLower(trimmed)
		if lower == "" || lower == "default" || lower == "ubuntu" || lower == "ubuntu-24" || lower == "ubuntu-24.04" || lower == "ubuntu-2404" {
			return DefaultImageName, nil
		}
		if len(trimmed) > 128 || !reFirecrackerImage.MatchString(trimmed) {
			return "", fmt.Errorf("invalid firecracker image %q: must be alphanumeric (allowing ., _, -, :, /) and at most 128 characters", image)
		}
		return trimmed, nil
	case "qemu":
		if trimmed == "" {
			return DefaultQEMUImageName, nil
		}
		if strings.Contains(trimmed, "://") {
			u, parseErr := url.Parse(trimmed)
			if parseErr != nil {
				return "", fmt.Errorf("invalid qemu image URI %q: %w", image, parseErr)
			}
			scheme := strings.ToLower(u.Scheme)
			switch scheme {
			case "http", "https":
				if u.Host == "" || u.Path == "" || u.Path == "/" {
					return "", fmt.Errorf("invalid qemu image URI %q: missing host or path", image)
				}
				return trimmed, nil
			case "file":
				if u.Path == "" {
					return "", fmt.Errorf("invalid qemu image URI %q: missing file path", image)
				}
				lowerPath := strings.ToLower(u.Path)
				if !strings.HasSuffix(lowerPath, ".qcow2") && !strings.HasSuffix(lowerPath, ".img") && !strings.HasSuffix(lowerPath, ".iso") {
					return "", fmt.Errorf("invalid qemu image URI %q: file path must end with .qcow2, .img, or .iso", image)
				}
				return trimmed, nil
			default:
				return "", fmt.Errorf("invalid qemu image URI %q: unsupported scheme %q", image, u.Scheme)
			}
		}
		if reQEMUImagePath.MatchString(strings.ToLower(trimmed)) {
			return trimmed, nil
		}
		if reQEMUImageName.MatchString(trimmed) {
			return trimmed, nil
		}
		return "", fmt.Errorf("invalid qemu image %q: expected image name, URI (http/https/file), or .qcow2/.img/.iso path", image)
	case "podman":
		if trimmed == "" {
			return DefaultPodmanImageName, nil
		}
		if len(trimmed) > 512 {
			return "", fmt.Errorf("invalid OCI image reference %q: exceeds maximum length", image)
		}
		if err := validateOCIImageRef(trimmed); err != nil {
			return "", fmt.Errorf("invalid OCI image reference %q: %w", image, err)
		}
		return trimmed, nil
	default:
		return "", fmt.Errorf("unsupported runtime %q", runtimeKind)
	}
}

func validateOCIImageRef(ref string) error {
	namePart := ref
	if atIdx := strings.IndexByte(ref, '@'); atIdx >= 0 {
		if strings.Count(ref, "@") > 1 {
			return fmt.Errorf("multiple '@' digest separators")
		}
		digest := ref[atIdx+1:]
		if !reOCIDigest.MatchString(digest) {
			return fmt.Errorf("invalid digest %q (expected sha256:<64 hex chars>)", digest)
		}
		namePart = ref[:atIdx]
		if namePart == "" {
			return fmt.Errorf("missing repository name before digest")
		}
	}

	lastSlash := strings.LastIndexByte(namePart, '/')
	if colonIdx := strings.LastIndexByte(namePart, ':'); colonIdx > lastSlash {
		tag := namePart[colonIdx+1:]
		if !reOCITag.MatchString(tag) {
			return fmt.Errorf("invalid tag %q", tag)
		}
		namePart = namePart[:colonIdx]
	}

	if namePart == "" || strings.HasPrefix(namePart, "/") || strings.HasSuffix(namePart, "/") {
		return fmt.Errorf("invalid repository path")
	}
	parts := strings.Split(namePart, "/")
	startIdx := 0
	if len(parts) > 1 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		if !reOCIRegistryHost.MatchString(parts[0]) {
			return fmt.Errorf("invalid registry %q", parts[0])
		}
		startIdx = 1
	}
	for i := startIdx; i < len(parts); i++ {
		if !reOCIRepoSegment.MatchString(parts[i]) {
			return fmt.Errorf("invalid repository segment %q", parts[i])
		}
	}
	return nil
}

// DNSConfig configures the built-in authoritative DNS responder that gives
// every sandbox a stable hostname of the form
//
//	<sandbox>.<username>.<base-domain>
//
// SSH connections carry no hostname, so the wildcard dispatch for SSH happens
// at the DNS layer: each sandbox name resolves to the sandbox's own address
// (tailnet IP first, guest IP second) and the network does the routing. The
// zone works for any base domain — Tailscale split DNS, any DNS provider's
// delegation, or a LAN resolver — as long as queries for the zone reach the
// daemon. Queries outside the zone are forwarded upstream.
type DNSConfig struct {
	// Enabled turns the responder on.
	Enabled bool `json:"enabled,omitempty"`
	// Listen is the UDP/TCP listen address (default ":53").
	Listen string `json:"listen,omitempty"`
	// BaseDomain is the primary zone, e.g. "compute.example.internal".
	// Empty falls back to network.base_domain.
	BaseDomain string `json:"base_domain,omitempty"`
	// ExtraBaseDomains optionally serves additional zones.
	ExtraBaseDomains []string `json:"extra_base_domains,omitempty"`
	// HostAddresses overrides the addresses the zone apex and reserved
	// service labels (api/gui/www) resolve to — the host running the GUI/API.
	// Useful when the daemon runs in a container where auto-detection (the
	// outbound route, or the host's tailnet IP) yields a non-routable address.
	// Empty falls back to the host's tailnet IP, else the primary outbound IP.
	HostAddresses []string `json:"host_addresses,omitempty"`
}

// ServerConfig holds daemon server settings
type ServerConfig struct {
	Mode           string `json:"mode,omitempty"`
	ListenAddr     string `json:"listen"`
	DBPath         string `json:"db_path"`
	FirecrackerBin string `json:"firecracker_bin"`
	AuthEnabled    bool   `json:"auth_enabled"`
	SignupEnabled  bool   `json:"signup_enabled"`
	AuthDBPath     string `json:"auth_db_path,omitempty"`
	AdminSecret    string `json:"admin_secret,omitempty"`
	AdminUsername  string `json:"admin_username,omitempty"`
	AdminEmail     string `json:"admin_email,omitempty"`
	AdminPassword  string `json:"admin_password,omitempty"`
	JailerEnabled  bool   `json:"jailer_enabled,omitempty"`
	JailerBinary   string `json:"jailer_binary,omitempty"`
	JailerBaseDir  string `json:"jailer_base_dir,omitempty"`
	CgroupEnforce  bool   `json:"cgroup_enforce,omitempty"`
	// PublicURL is the externally reachable base URL of this daemon, for
	// example "https://compute-lab.tailb1be99.ts.net". Clients use it to print
	// absolute serve links instead of the address they connected through
	// (which may be a loopback or container-internal endpoint). Empty means
	// "resolve links against the daemon address the client used".
	PublicURL string `json:"public_url,omitempty"`
	// ServeDomain selects hostname-based serving: every exposure gets its own
	// origin at "<slug>.<serve_domain>". Requires a wildcard DNS record and a
	// wildcard certificate for the domain. When empty, the daemon uses
	// "localhost" for loopback binds and port-based serving otherwise.
	ServeDomain string `json:"serve_domain,omitempty"`
	// ServeBind is the listen address for port-based serving (one listener per
	// exposure). Defaults to 127.0.0.1; set 0.0.0.0 to accept public traffic.
	ServeBind string `json:"serve_bind,omitempty"`
	// ServePortStart/ServePortEnd bound the port-based serve range.
	ServePortStart int `json:"serve_port_start,omitempty"`
	ServePortEnd   int `json:"serve_port_end,omitempty"`
	// ServeTLSCertFile/ServeTLSKeyFile enable HTTPS on port-based serve
	// listeners. Empty falls back to the API listener's TLS files.
	ServeTLSCertFile string `json:"serve_tls_cert_file,omitempty"`
	ServeTLSKeyFile  string `json:"serve_tls_key_file,omitempty"`
	// ServeTokenKey signs short-lived tokens for private serve access. When
	// empty it is derived from AdminSecret, else generated per process.
	ServeTokenKey string `json:"serve_token_key,omitempty"`
	// EdgeListen optionally starts an HTTP edge listener (default ":80" when
	// DNS is enabled) that dispatches by Host header: the reserved "api" and
	// apex/gui/www subdomains of the base domain are served by the daemon
	// itself, every other subdomain goes to the sandbox ingress wildcard.
	// Set to "" (or "-") to disable.
	EdgeListen string `json:"edge_listen,omitempty"`
	// TLSCertFile and TLSKeyFile optionally enable native HTTPS on the API
	// listener. Leave empty to terminate TLS in a reverse proxy or Tailscale.
	TLSCertFile string `json:"tls_cert_file,omitempty"`
	TLSKeyFile  string `json:"tls_key_file,omitempty"`
	// TrustedProxies is a comma-separated list of CIDRs from which proxy headers
	// (X-Forwarded-For, X-Real-IP, X-Forwarded-Host) are trusted.
	TrustedProxies string `json:"trusted_proxies,omitempty"`
	// Rate limiting configuration.
	RateLimitEnabled   *bool   `json:"rate_limit_enabled,omitempty"`
	RateLimitAuthRate  float64 `json:"rate_limit_auth_rate,omitempty"`
	RateLimitAuthBurst int     `json:"rate_limit_auth_burst,omitempty"`
	RateLimitAPIRate   float64 `json:"rate_limit_api_rate,omitempty"`
	RateLimitAPIBurst  int     `json:"rate_limit_api_burst,omitempty"`
	// AutoBootstrap controls whether the daemon automatically bootstraps base
	// images, kernel, and internal SSH keys in the background after startup.
	// Defaults to true when nil.
	AutoBootstrap *bool `json:"auto_bootstrap,omitempty"`
	// TailscaleServe automatically exposes the control plane on the host's
	// private Tailscale tailnet via `tailscale serve` (never public Funnel).
	TailscaleServe bool `json:"tailscale_serve,omitempty"`
	// TailscaleServePort is the HTTPS port used by `tailscale serve` (default 443).
	TailscaleServePort int `json:"tailscale_serve_port,omitempty"`
}

// IsAutoBootstrapEnabled reports whether post-startup background image
// bootstrapping is enabled (defaults to true).
func (c ServerConfig) IsAutoBootstrapEnabled() bool {
	if c.AutoBootstrap != nil {
		return *c.AutoBootstrap
	}
	return true
}

// IsRateLimitEnabled reports whether token-bucket rate limiting is active.
func (c ServerConfig) IsRateLimitEnabled() bool {
	if c.RateLimitEnabled != nil {
		return *c.RateLimitEnabled
	}
	return true
}

// NormalizedPublicURL returns the configured externally reachable base URL
// without a trailing slash. Values without a scheme are assumed to be HTTPS
// (the common case for a reverse proxy or tailnet name).
func (c ServerConfig) NormalizedPublicURL() string {
	u := strings.TrimSpace(c.PublicURL)
	if u == "" {
		return ""
	}
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	return strings.TrimRight(u, "/")
}

// PublicURLHost returns the host (no scheme or path) of the configured public
// URL, or "" when it is unset.
func (c ServerConfig) PublicURLHost() string {
	u := c.NormalizedPublicURL()
	if u == "" {
		return ""
	}
	rest := u
	if i := strings.Index(rest, "://"); i >= 0 {
		rest = rest[i+3:]
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	if h, _, err := net.SplitHostPort(rest); err == nil {
		return h
	}
	return rest
}

// ListenHost returns the host part of the API listen address.
func (c ServerConfig) ListenHost() string {
	addr := strings.TrimPrefix(strings.TrimSpace(c.ListenAddr), "tcp://")
	if strings.HasPrefix(addr, "unix://") || addr == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// ServeMode reports how sandbox exposures are addressed: "subdomain" when a
// serve domain (explicit or localhost) is available, otherwise "port".
func (c GlobalConfig) ServeMode() string {
	if strings.TrimSpace(c.Server.ServeDomain) != "" {
		return "subdomain"
	}
	if host := c.Server.PublicURLHost(); host != "" && !isLoopbackHost(host) {
		return "port"
	}
	if isLoopbackHost(c.Server.ListenHost()) {
		return "subdomain"
	}
	return "port"
}

// ServeDomainResolved returns the subdomain suffix used in subdomain mode.
// Explicit configuration wins; loopback binds default to "localhost".
func (c GlobalConfig) ServeDomainResolved() string {
	if d := strings.Trim(strings.TrimSpace(c.Server.ServeDomain), "."); d != "" {
		return strings.ToLower(d)
	}
	if c.ServeMode() == "subdomain" {
		return "localhost"
	}
	return ""
}

// ServePortRange returns the inclusive port range for port-based serving.
func (c GlobalConfig) ServePortRange() (int, int) {
	start := c.Server.ServePortStart
	if start <= 0 {
		start = 18400
	}
	end := c.Server.ServePortEnd
	if end <= 0 {
		end = start + 100
	}
	if end < start {
		end = start
	}
	if start > 65535 {
		start = 65535
	}
	if end > 65535 {
		end = 65535
	}
	return start, end
}

// ServeScheme returns the scheme used for generated serve URLs. Port-mode
// listeners speak plain HTTP unless serve TLS is configured; subdomain mode
// assumes TLS in front (wildcard certificate or reverse proxy).
func (c GlobalConfig) ServeScheme() string {
	if strings.TrimSpace(c.Server.ServeTLSCertFile) != "" || strings.TrimSpace(c.Server.ServeTLSKeyFile) != "" {
		return "https"
	}
	if c.ServeMode() == "subdomain" {
		if strings.HasPrefix(c.Server.NormalizedPublicURL(), "https://") {
			return "https"
		}
		if domain := c.ServeDomainResolved(); domain != "" && !isLoopbackHost(domain) {
			return "https"
		}
	}
	return "http"
}

func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// DefaultsConfig holds default microVM specifications
type DefaultsConfig struct {
	VCPUs      int    `json:"vcpus"`
	MemoryMB   int    `json:"memory_mb"`
	DiskSizeMB int    `json:"disk_size_mb"`
	Image      string `json:"image"`
}

// AvailableImage defines a bootable base image
type AvailableImage struct {
	Name        string `json:"name"`
	Kernel      string `json:"kernel"`
	Rootfs      string `json:"rootfs"`
	Description string `json:"description,omitempty"`
}

// ImagesConfig holds storage and base image settings
type ImagesConfig struct {
	ImagesDir     string           `json:"images_dir"`
	VMsDir        string           `json:"vms_dir"`
	DefaultKernel string           `json:"default_kernel"`
	DefaultRootfs string           `json:"default_rootfs"`
	SSHKeyPath    string           `json:"ssh_key_path,omitempty"`
	Available     []AvailableImage `json:"available,omitempty"`
}

// JobsConfig controls local job execution on the control-plane host.
type JobsConfig struct {
	// LocalExecution runs queued jobs in local microVMs when no worker node is
	// connected, so jobs submitted from the CLI do not wait forever.
	LocalExecution bool `json:"local_execution"`
	// MaxConcurrent limits how many local job sandboxes may run at once.
	MaxConcurrent int `json:"max_concurrent,omitempty"`
	// BootTimeoutSeconds is how long to wait for a job sandbox to accept SSH.
	BootTimeoutSeconds int `json:"boot_timeout_seconds,omitempty"`
}

// ResourceLimits defines maximum capacity constraints for the host
type ResourceLimits struct {
	MaxRunningVMs      int   `json:"max_running_vms"`        // Max concurrent running VMs (0 = unlimited)
	MaxTotalVCPUs      int   `json:"max_total_vcpus"`        // Max total vCPUs across running VMs (0 = unlimited)
	MaxTotalMemoryMB   int   `json:"max_total_memory_mb"`    // Max total RAM (MB) across running VMs (0 = unlimited)
	MaxTotalDiskMB     int64 `json:"max_total_disk_mb"`      // Max total disk allocation for all VMs (0 = unlimited)
	MinFreeDiskSpaceMB int64 `json:"min_free_disk_space_mb"` // Minimum free disk required on host (MB) on creation
}

// GlobalConfig is the master configuration for the Compute daemon
type GlobalConfig struct {
	ConfigPath string         `json:"config_path,omitempty"`
	Server     ServerConfig   `json:"server"`
	Network    network.Config `json:"network"`
	Defaults   DefaultsConfig `json:"defaults"`
	Images     ImagesConfig   `json:"images"`
	Resources  ResourceLimits `json:"resources"`
	Jobs       JobsConfig     `json:"jobs"`
	DNS        DNSConfig      `json:"dns,omitempty"`
}

// Config is an alias for GlobalConfig for backward compatibility and package consistency.
type Config = GlobalConfig

// EffectiveMode returns the normalized daemon operating mode ("all-in-one" or "master").
func (c GlobalConfig) EffectiveMode() string {
	if mode, err := NormalizeMode(c.Server.Mode); err == nil {
		return mode
	}
	return ModeAllInOne
}

// IsMasterOnly reports whether the daemon runs as a control-plane-only master without a local Firecracker runtime.
func (c GlobalConfig) IsMasterOnly() bool {
	return c.EffectiveMode() == ModeMaster
}

// DNSBaseDomains returns the effective DNS zones in priority order (primary
// first, longest-suffix matching is applied by the DNS server). An empty
// result means DNS naming is not configured.
func (c GlobalConfig) DNSBaseDomains() []string {
	var zones []string
	primary := c.DNS.BaseDomain
	if primary == "" {
		primary = c.Network.BaseDomain
	}
	if primary = strings.ToLower(strings.TrimSpace(primary)); primary != "" {
		zones = append(zones, primary)
	}
	for _, z := range c.DNS.ExtraBaseDomains {
		if z = strings.ToLower(strings.TrimSpace(z)); z != "" && z != primary {
			zones = append(zones, z)
		}
	}
	return zones
}

// PrimaryDNSBaseDomain returns the first configured DNS zone ("" when none).
func (c GlobalConfig) PrimaryDNSBaseDomain() string {
	zones := c.DNSBaseDomains()
	if len(zones) == 0 {
		return ""
	}
	return zones[0]
}

// EdgeListenResolved returns the edge listener address, or "" when the edge
// should not start. Default ":80" while DNS is enabled; "-" explicitly
// disables.
func (c GlobalConfig) EdgeListenResolved() string {
	v := strings.TrimSpace(c.Server.EdgeListen)
	if v == "-" {
		return ""
	}
	if v != "" {
		return v
	}
	if c.DNS.Enabled && c.PrimaryDNSBaseDomain() != "" {
		return ":80"
	}
	return ""
}

// DefaultConfig returns standard out-of-the-box configuration
func DefaultConfig() GlobalConfig {
	dataDir := DefaultDataDir()
	return GlobalConfig{
		Server: ServerConfig{
			Mode: ModeAllInOne,
			// Bind loopback by default: a fresh install must not expose the
			// API/GUI to the network until the operator sets COMPUTE_BIND_ADDRESS.
			ListenAddr:     "127.0.0.1:18080",
			DBPath:         filepath.Join(dataDir, "data", "state.db"),
			FirecrackerBin: "/usr/local/bin/firecracker",
			SignupEnabled:  false,
			AdminUsername:  "admin",
			AdminEmail:     "admin@compute.local",
			JailerEnabled:  false,
			JailerBinary:   "/usr/local/bin/jailer",
			JailerBaseDir:  "/srv/jailer",
			CgroupEnforce:  true,
		},
		Network: network.DefaultNATConfig(),
		Defaults: DefaultsConfig{
			VCPUs:      1,
			MemoryMB:   2048,
			DiskSizeMB: DefaultDiskSizeMB,
			Image:      DefaultImageName,
		},
		Images: ImagesConfig{
			ImagesDir:     filepath.Join(dataDir, "images"),
			VMsDir:        filepath.Join(dataDir, "vms"),
			DefaultKernel: "vmlinux",
			DefaultRootfs: DefaultRootfsName,
			SSHKeyPath:    filepath.Join(dataDir, "images", "ssh", "id_ed25519"),
			Available: []AvailableImage{
				{
					Name:        DefaultImageName,
					Kernel:      "vmlinux",
					Rootfs:      DefaultRootfsName,
					Description: "Standard Ubuntu 24.04 LTS (Noble Numbat) with Node.js, Python 3, and SSH",
				},
			},
		},
		Resources: ResourceLimits{
			MaxRunningVMs:      0,
			MaxTotalVCPUs:      0,
			MaxTotalMemoryMB:   0,
			MaxTotalDiskMB:     0,
			MinFreeDiskSpaceMB: 512,
		},
		Jobs: JobsConfig{
			LocalExecution:     true,
			MaxConcurrent:      2,
			BootTimeoutSeconds: 90,
		},
	}
}

// LoadConfigFile loads and parses a JSON config file.
// It handles full GlobalConfig JSON, as well as legacy network-only JSON gracefully.
func LoadConfigFile(path string) (GlobalConfig, error) {
	cfg := DefaultConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}

	// First try unmarshaling as full GlobalConfig
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return cfg, fmt.Errorf("invalid json in config %s: %w", path, err)
	}

	// Check if this is a legacy network config (contains "bridge_name" or "subnet" directly at top level)
	_, hasBridge := raw["bridge_name"]
	_, hasSubnet := raw["subnet"]
	_, hasMode := raw["mode"]
	_, hasNetworkObj := raw["network"]

	if (hasBridge || hasSubnet || hasMode) && !hasNetworkObj {
		// Legacy network-only JSON
		var netCfg network.Config
		if err := json.Unmarshal(data, &netCfg); err != nil {
			return cfg, fmt.Errorf("invalid legacy network config %s: %w", path, err)
		}
		cfg.Network = netCfg
		cfg.ConfigPath = path
		if err := ApplyEnvOverrides(&cfg); err != nil {
			return cfg, err
		}
		return cfg, nil
	}

	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("failed to parse global config %s: %w", path, err)
	}

	// Set resolved config path
	cfg.ConfigPath = path

	// Normalize defaults if omitted in custom config
	if normMode, err := NormalizeMode(cfg.Server.Mode); err != nil {
		return cfg, fmt.Errorf("invalid server.mode in config %s: %w", path, err)
	} else {
		cfg.Server.Mode = normMode
	}
	if cfg.Server.ListenAddr == "" {
		cfg.Server.ListenAddr = DefaultConfig().Server.ListenAddr
	}
	defaultDataDir := DefaultDataDir()
	if cfg.Server.DBPath == "" {
		cfg.Server.DBPath = filepath.Join(defaultDataDir, "data", "state.db")
	}
	if cfg.Server.FirecrackerBin == "" {
		cfg.Server.FirecrackerBin = "/usr/local/bin/firecracker"
	}
	if strings.TrimSpace(cfg.Server.AdminUsername) == "" {
		cfg.Server.AdminUsername = "admin"
	}
	if strings.TrimSpace(cfg.Server.AdminEmail) == "" {
		cfg.Server.AdminEmail = "admin@compute.local"
	}
	if cfg.Defaults.VCPUs <= 0 {
		cfg.Defaults.VCPUs = 1
	}
	if cfg.Defaults.MemoryMB <= 0 {
		cfg.Defaults.MemoryMB = 2048
	}
	if cfg.Defaults.DiskSizeMB <= 0 {
		cfg.Defaults.DiskSizeMB = DefaultDiskSizeMB
	}
	if cfg.Defaults.Image == "" {
		cfg.Defaults.Image = DefaultImageName
	}
	if cfg.Images.ImagesDir == "" {
		cfg.Images.ImagesDir = filepath.Join(defaultDataDir, "images")
	}
	if cfg.Images.VMsDir == "" {
		cfg.Images.VMsDir = filepath.Join(defaultDataDir, "vms")
	}
	if cfg.Images.SSHKeyPath == "" {
		cfg.Images.SSHKeyPath = filepath.Join(cfg.Images.ImagesDir, "ssh", "id_ed25519")
	}
	if cfg.Images.DefaultKernel == "" {
		cfg.Images.DefaultKernel = "vmlinux"
	}
	if cfg.Images.DefaultRootfs == "" {
		cfg.Images.DefaultRootfs = DefaultRootfsName
	}

	// Environment overrides are applied for every resolve path, including the
	// no-config-file fallback, so `docker compose` can configure the daemon
	// entirely from .env variables.
	if err := ApplyEnvOverrides(&cfg); err != nil {
		return cfg, err
	}

	for _, cidr := range cfg.Network.EgressDenyCIDRs {
		cidr = strings.TrimSpace(cidr)
		if cidr != "" {
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				return cfg, fmt.Errorf("invalid network.egress_deny_cidrs %q in config %s: %w", cidr, path, err)
			}
		}
	}
	for _, cidr := range cfg.Network.EgressAllowCIDRs {
		cidr = strings.TrimSpace(cidr)
		if cidr != "" {
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				return cfg, fmt.Errorf("invalid network.egress_allow_cidrs %q in config %s: %w", cidr, path, err)
			}
		}
	}

	// Auto-locate Firecracker and Jailer if configured path doesn't exist (only needed when running local microVMs).
	if !cfg.IsMasterOnly() {
		if _, err := os.Stat(cfg.Server.FirecrackerBin); err != nil {
			if path, err := exec.LookPath("firecracker"); err == nil {
				cfg.Server.FirecrackerBin = path
			}
		}
		if cfg.Server.JailerBinary != "" {
			if _, err := os.Stat(cfg.Server.JailerBinary); err != nil {
				if path, err := exec.LookPath("jailer"); err == nil {
					cfg.Server.JailerBinary = path
				}
			}
		}
	}

	return cfg, nil
}

// ResolveConfig finds and loads the configuration file according to standard precedence:
// 1. Explicit path passed via flag
// 2. ./config/daemon.json
// 3. ./config/daemon.nat.json
// 4. ./config/network.json (legacy)
// 5. /etc/compute/config.json
// 6. Default fallback
func ResolveConfig(explicitPath string) (GlobalConfig, string, error) {
	if explicitPath != "" {
		cfg, err := LoadConfigFile(explicitPath)
		if err == nil {
			cfg.ConfigPath = explicitPath
		}
		return cfg, explicitPath, err
	}

	candidatePaths := []string{
		"config/daemon.json",
		"config/daemon.nat.json",
		"config/compute.json",
		"config/network.json",
	}
	if geteuidFunc() != 0 {
		if home, err := userHomeDirFunc(); err == nil && strings.TrimSpace(home) != "" {
			// Note: ~/.compute/config.json is reserved for the CLI client config,
			// so the daemon only auto-discovers ~/.compute/daemon.json.
			candidatePaths = append(candidatePaths,
				filepath.Join(home, ".compute", "daemon.json"),
			)
		}
	}
	candidatePaths = append(candidatePaths,
		"/etc/compute/config.json",
		"/etc/compute/daemon.json",
	)

	for _, p := range candidatePaths {
		if _, err := os.Stat(p); err == nil {
			cfg, err := LoadConfigFile(p)
			if err != nil {
				return cfg, p, err
			}
			cfg.ConfigPath = p
			return cfg, p, nil
		}
	}

	cfg := DefaultConfig()
	if err := ApplyEnvOverrides(&cfg); err != nil {
		return cfg, "", err
	}
	return cfg, "", nil
}
