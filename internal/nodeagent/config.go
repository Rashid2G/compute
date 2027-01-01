// Package nodeagent implements the uniform kubelet-like node engine used identically
// by both --mode all-in-one (via nodelink.PipeTransport) and standalone compute-worker
// (via outbound yamux-over-WebSocket).
package nodeagent

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/csi"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	defaultLeaseInterval       = 5 * time.Second
	defaultHealthCheckInterval = 5 * time.Second
	defaultJanitorInterval     = 60 * time.Second
	defaultMinLeaseSec         = 15
)

// DefaultSystemReserved defines conservative host headroom subtracted from total
// host capacity when computing NodeStatus.Allocatable if no override is provided.
var DefaultSystemReserved = model.ResourceVector{
	MilliVCPU: 500,
	MemoryMB:  512,
	DiskMB:    1024,
}

// Config configures a nodeagent Agent.
type Config struct {
	NodeID              string
	NodeName            string
	PoolID              string
	Labels              map[string]string
	StateDir            string
	ControlPlaneURL     string // WebSocket URL for standalone compute-worker mode
	Token               string
	TLSConfig           *tls.Config
	PipeConn            net.Conn // In-process pipe for --mode all-in-one
	LeaseInterval       time.Duration
	HealthCheckInterval time.Duration
	JanitorInterval     time.Duration
	SystemReserved      model.ResourceVector
	ArtifactBaseURL     string

	// Optional host/networking metadata reported on Node registration.
	HostUplinkIface   string
	WireGuardPubKey   string
	WireGuardEndpoint string
	IPAddress         string
	AgentVersion      string
	LeaseDurationSec  int

	// Optional overrides for testing or custom artifact fetching.
	ChunkFetcher         csi.ChunkFetcher
	HTTPClient           *http.Client
	GuestVolumeMounter   func(ctx context.Context, sbx model.Sandbox, device, mountPath, fstype string, readOnly bool) error
	GuestVolumeUnmounter func(ctx context.Context, sbx model.Sandbox, mountPath string) error
}

// DeriveArtifactBaseURL converts a control-plane WebSocket or HTTP URL into
// the base HTTP(S) origin used for artifact chunk pulls.
func DeriveArtifactBaseURL(controlPlaneURL string) string {
	raw := strings.TrimSpace(controlPlaneURL)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "ws":
		scheme = "http"
	case "wss":
		scheme = "https"
	case "http", "https":
	default:
		return ""
	}
	return scheme + "://" + u.Host
}

func (c Config) withDefaults() Config {
	if c.LeaseInterval <= 0 {
		c.LeaseInterval = defaultLeaseInterval
	}
	if c.HealthCheckInterval <= 0 {
		c.HealthCheckInterval = defaultHealthCheckInterval
	}
	if c.JanitorInterval <= 0 {
		c.JanitorInterval = defaultJanitorInterval
	}
	if c.LeaseDurationSec <= 0 {
		dur := int(c.LeaseInterval.Seconds()) * 3
		if dur < defaultMinLeaseSec {
			dur = defaultMinLeaseSec
		}
		c.LeaseDurationSec = dur
	}
	if c.NodeName == "" {
		if hn, err := os.Hostname(); err == nil && hn != "" {
			c.NodeName = hn
		} else {
			c.NodeName = c.NodeID
		}
	}
	if strings.TrimSpace(c.ArtifactBaseURL) == "" && strings.TrimSpace(c.ControlPlaneURL) != "" {
		c.ArtifactBaseURL = DeriveArtifactBaseURL(c.ControlPlaneURL)
	}
	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{
			Timeout: 5 * time.Minute,
			Transport: &http.Transport{
				TLSClientConfig: c.TLSConfig,
			},
		}
	}
	return c
}
