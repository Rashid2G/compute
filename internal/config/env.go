package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ApplyControlPlaneEnv applies COMPUTE_* environment variable overrides to cfg.
func ApplyControlPlaneEnv(cfg *ControlPlaneConfig) error {
	if cfg == nil {
		return errors.New("nil control-plane config")
	}
	r := envReader{}

	if dataDir := r.str("COMPUTE_DATA_DIR"); dataDir != "" {
		oldDataDir := cfg.DataDir
		if oldDataDir == "" {
			oldDataDir = DefaultDataDir
		}
		oldNodeState := filepath.Join(oldDataDir, "node")
		cfg.DataDir = dataDir
		if cfg.DBPath == "" || cfg.DBPath == filepath.Join(oldDataDir, "compute.db") {
			cfg.DBPath = filepath.Join(dataDir, "compute.db")
		}
		if cfg.ArtifactsDir == "" || cfg.ArtifactsDir == filepath.Join(oldDataDir, "artifacts") {
			cfg.ArtifactsDir = filepath.Join(dataDir, "artifacts")
		}
		if cfg.Node.StateDir == "" || cfg.Node.StateDir == oldNodeState {
			cfg.Node.StateDir = filepath.Join(dataDir, "node")
		}
		if cfg.Node.PodmanStorageDir == "" || cfg.Node.PodmanStorageDir == filepath.Join(oldNodeState, "podman") {
			cfg.Node.PodmanStorageDir = filepath.Join(cfg.Node.StateDir, "podman")
		}
	}

	if rawMode := r.str("COMPUTE_MODE"); rawMode != "" {
		m, err := NormalizeMode(rawMode)
		if err != nil {
			r.fail("COMPUTE_MODE", `one of "all-in-one" or "control-plane"`, rawMode)
		} else {
			cfg.Mode = m
		}
	}

	r.strInto("COMPUTE_LISTEN", &cfg.ListenAddr)
	r.strInto("COMPUTE_DB_PATH", &cfg.DBPath)
	r.strInto("COMPUTE_ARTIFACTS_DIR", &cfg.ArtifactsDir)
	r.strInto("COMPUTE_ADMIN_USERNAME", &cfg.AdminUsername)
	r.strInto("COMPUTE_ADMIN_PASSWORD", &cfg.AdminPassword)
	r.strInto("COMPUTE_JWT_SECRET", &cfg.JWTSecret)
	r.strInto("COMPUTE_TOKEN_TTL", &cfg.TokenTTL)
	r.strInto("COMPUTE_ALLOWED_ORIGIN", &cfg.AllowedOrigin)
	r.floatInto("COMPUTE_RATE_LIMIT_RPS", &cfg.RateLimitRPS)
	r.intInto("COMPUTE_RATE_LIMIT_BURST", &cfg.RateLimitBurst)

	r.boolInto("COMPUTE_DNS_ENABLED", &cfg.DNSEnabled)
	r.strInto("COMPUTE_DNS_LISTEN", &cfg.DNSListenAddr)
	r.strInto("COMPUTE_DNS_BASE_DOMAIN", &cfg.DNSBaseDomain)
	r.strInto("COMPUTE_DNS_INGRESS_IP", &cfg.DNSIngressIP)

	r.strInto("COMPUTE_INGRESS_LISTEN", &cfg.IngressListenAddr)
	r.strInto("COMPUTE_TLS_CERT_FILE", &cfg.TLSCertFile)
	r.strInto("COMPUTE_TLS_KEY_FILE", &cfg.TLSKeyFile)
	r.strInto("COMPUTE_LOG_FORMAT", &cfg.LogFormat)
	r.strInto("COMPUTE_LOG_LEVEL", &cfg.LogLevel)
	r.boolInto("COMPUTE_NO_HOST_NET", &cfg.NoHostNet)

	if err := ApplyNodeEnv(&cfg.Node); err != nil {
		r.errs = append(r.errs, err)
	}
	return r.err()
}

// ApplyNodeEnv applies COMPUTE_* environment variable overrides to cfg.
func ApplyNodeEnv(cfg *NodeConfig) error {
	if cfg == nil {
		return errors.New("nil node config")
	}
	r := envReader{}

	r.strInto("COMPUTE_SERVER_URL", &cfg.ServerURL)
	r.strInto("COMPUTE_NODE_TOKEN", &cfg.Token)
	r.strInto("COMPUTE_NODE_ID", &cfg.NodeID)
	r.strInto("COMPUTE_NODE_NAME", &cfg.NodeName)
	r.strInto("COMPUTE_NODE_POOL", &cfg.PoolID)
	if stateDir := r.str("COMPUTE_STATE_DIR"); stateDir != "" {
		oldStateDir := cfg.StateDir
		if oldStateDir == "" {
			oldStateDir = filepath.Join(DefaultDataDir, "node")
		}
		cfg.StateDir = stateDir
		if cfg.PodmanStorageDir == "" || cfg.PodmanStorageDir == filepath.Join(oldStateDir, "podman") {
			cfg.PodmanStorageDir = filepath.Join(stateDir, "podman")
		}
	}
	r.strInto("COMPUTE_WIREGUARD_ENDPOINT", &cfg.WireGuardEndpoint)
	r.strInto("COMPUTE_HOST_UPLINK_IFACE", &cfg.HostUplinkIface)
	r.boolInto("COMPUTE_NO_CNI", &cfg.NoCNI)
	r.boolInto("COMPUTE_NO_DNS", &cfg.NoDNS)
	r.csvInto("COMPUTE_DNS_UPSTREAMS", &cfg.DNSUpstreams)
	r.strInto("COMPUTE_FIRECRACKER_BIN", &cfg.FirecrackerBin)
	r.strInto("COMPUTE_QEMU_BIN", &cfg.QEMUBin)
	r.strInto("COMPUTE_PODMAN_BIN", &cfg.PodmanBin)
	r.strInto("COMPUTE_PODMAN_STORAGE_DIR", &cfg.PodmanStorageDir)
	r.strInto("COMPUTE_CGROUP_ROOT", &cfg.CgroupRoot)
	r.strInto("COMPUTE_ARTIFACT_BASE_URL", &cfg.ArtifactBaseURL)
	r.int64Into("COMPUTE_MIN_FREE_DISK_MB", &cfg.MinFreeDiskMB)
	r.strInto("COMPUTE_LOG_FORMAT", &cfg.LogFormat)
	r.strInto("COMPUTE_LOG_LEVEL", &cfg.LogLevel)

	if rawLabels := r.str("COMPUTE_NODE_LABELS"); rawLabels != "" {
		labels, err := ParseLabels(rawLabels)
		if err != nil {
			r.errs = append(r.errs, fmt.Errorf("invalid COMPUTE_NODE_LABELS: %w", err))
		} else {
			cfg.Labels = labels
		}
	}

	return r.err()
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

func (e *envReader) str(name string) string {
	return strings.TrimSpace(os.Getenv(name))
}

func (e *envReader) strInto(name string, dst *string) {
	if v, ok := os.LookupEnv(name); ok {
		if v = strings.TrimSpace(v); v != "" {
			*dst = v
		}
	}
}

func (e *envReader) boolInto(name string, dst *bool) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	switch strings.ToLower(raw) {
	case "1", "true", "yes", "on":
		*dst = true
	case "0", "false", "no", "off":
		*dst = false
	default:
		e.fail(name, "a boolean (true/false, 1/0, yes/no, on/off)", raw)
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
	if err != nil || v < 0 {
		e.fail(name, "a non-negative integer", raw)
		return
	}
	*dst = v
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
	if err != nil || v < 0 {
		e.fail(name, "a non-negative integer", raw)
		return
	}
	*dst = v
}

func (e *envReader) floatInto(name string, dst *float64) {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		e.fail(name, "a finite non-negative number", raw)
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
