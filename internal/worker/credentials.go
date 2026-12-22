package worker

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/version"
)

// DefaultCredentialsFile is the default path where joined worker credentials are persisted.
const DefaultCredentialsFile = "/etc/compute-worker/credentials.json"

// NodeCredentials stores the persistent per-node identity and bearer credential
// issued by the control plane after a successful join. It intentionally never
// stores the one-time join token.
type NodeCredentials struct {
	NodeID          string    `json:"node_id"`
	Name            string    `json:"name"`
	PoolID          string    `json:"pool_id,omitempty"`
	ControlPlaneURL string    `json:"control_plane_url"`
	WSURL           string    `json:"ws_url,omitempty"`
	Credential      string    `json:"credential"`
	CACertPath      string    `json:"ca_cert_path,omitempty"`
	JoinedAt        time.Time `json:"joined_at"`
}

// JoinOptions configures a one-time worker join request against the control plane.
type JoinOptions struct {
	ControlPlaneURL string
	JoinToken       string
	Name            string
	Runtimes        map[string]api.RuntimeCapability
	CACertPath      string
	WGPublicKey     string
	WGEndpoint      string
	FirecrackerBin  string
	JailerEnabled   bool
}

type nodeJoinRequest struct {
	Token        string                           `json:"token"`
	Name         string                           `json:"name"`
	Arch         string                           `json:"arch"`
	AgentVersion string                           `json:"agent_version"`
	Runtimes     map[string]api.RuntimeCapability `json:"runtimes,omitempty"`
	Capabilities map[string]interface{}           `json:"capabilities,omitempty"`
	WGPublicKey  string                           `json:"wg_public_key,omitempty"`
	WGEndpoint   string                           `json:"wg_endpoint,omitempty"`
}

type nodeJoinResponse struct {
	NodeID          string `json:"node_id"`
	Name            string `json:"name"`
	PoolID          string `json:"pool_id"`
	Credential      string `json:"credential"`
	ControlPlaneURL string `json:"control_plane_url"`
	WSURL           string `json:"ws_url"`
}

// SaveCredentials persists node credentials atomically with 0700 parent directory
// and 0600 file permissions (write temp file, fsync, atomic rename).
func SaveCredentials(path string, creds *NodeCredentials) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("credentials file path is required")
	}
	if creds == nil {
		return errors.New("credentials cannot be nil")
	}
	if strings.TrimSpace(creds.Credential) == "" {
		return errors.New("credential value is required")
	}
	if strings.TrimSpace(creds.ControlPlaneURL) == "" {
		return errors.New("control plane URL is required")
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create credentials directory %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary credentials file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set credentials file permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write credentials file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync credentials file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close credentials file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("commit credentials file %s: %w", path, err)
	}
	cleanup = false

	// Best-effort directory fsync for crash durability.
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

// LoadCredentials reads and validates persisted node credentials from path.
func LoadCredentials(path string) (*NodeCredentials, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("credentials file path is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read credentials file %s: %w", path, err)
	}
	var creds NodeCredentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, fmt.Errorf("parse credentials file %s: %w", path, err)
	}
	creds.Credential = strings.TrimSpace(creds.Credential)
	creds.ControlPlaneURL = strings.TrimSpace(creds.ControlPlaneURL)
	creds.CACertPath = strings.TrimSpace(creds.CACertPath)
	if creds.Credential == "" {
		return nil, fmt.Errorf("credentials file %s is missing credential", path)
	}
	if creds.ControlPlaneURL == "" {
		return nil, fmt.Errorf("credentials file %s is missing control_plane_url", path)
	}
	return &creds, nil
}

// buildTLSConfig constructs a TLS config trusting caCertPath in addition to the
// system CA pool when caCertPath is set. InsecureSkipVerify is never enabled.
func buildTLSConfig(caCertPath string) (*tls.Config, error) {
	caCertPath = strings.TrimSpace(caCertPath)
	if caCertPath == "" {
		return nil, nil
	}
	pemData, err := os.ReadFile(caCertPath)
	if err != nil {
		return nil, fmt.Errorf("read CA certificate %s: %w", caCertPath, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("no valid PEM certificates found in %s", caCertPath)
	}
	return &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}, nil
}

func newHTTPClientWithCA(caCertPath string, timeout time.Duration) (*http.Client, error) {
	tlsCfg, err := buildTLSConfig(caCertPath)
	if err != nil {
		return nil, err
	}
	var transport http.RoundTripper
	if tlsCfg != nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if ok {
			cloned := base.Clone()
			cloned.TLSClientConfig = tlsCfg
			transport = cloned
		} else {
			transport = &http.Transport{TLSClientConfig: tlsCfg}
		}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}, nil
}

// JoinCluster exchanges a one-time join token with the control plane for
// persistent per-node credentials.
func JoinCluster(ctx context.Context, opts JoinOptions) (*NodeCredentials, error) {
	cpRaw := strings.TrimSpace(opts.ControlPlaneURL)
	if cpRaw == "" {
		return nil, errors.New("control plane URL is required")
	}
	u, err := url.Parse(cpRaw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid control plane URL %q: expected http:// or https:// URL", cpRaw)
	}
	token := strings.TrimSpace(opts.JoinToken)
	if token == "" {
		return nil, errors.New("join token is required")
	}

	name := strings.TrimSpace(opts.Name)
	if name == "" {
		if hn, err := os.Hostname(); err == nil && strings.TrimSpace(hn) != "" {
			name = strings.TrimSpace(hn)
		} else {
			name = "compute-worker"
		}
	}

	runtimes := opts.Runtimes
	if len(runtimes) == 0 {
		runtimes = DetectRuntimes(opts.FirecrackerBin, opts.JailerEnabled)
	}

	caps := DetectCapabilities()
	if ip := DetectUnderlayIP(opts.ControlPlaneURL); ip != "" {
		caps["underlay_ip"] = ip
	}
	caps["protocol_version"] = ProtocolVersion
	caps["features"] = append([]string(nil), DefaultWorkerFeatures...)
	caps["jailer_enabled"] = opts.JailerEnabled
	caps["runtimes"] = runtimes
	if fcVer := runtimes["firecracker"].Version; fcVer != "" {
		caps["firecracker_version"] = fcVer
	}

	payload := nodeJoinRequest{
		Token:        token,
		Name:         name,
		Arch:         runtime.GOARCH,
		AgentVersion: version.Version,
		Runtimes:     runtimes,
		Capabilities: caps,
		WGPublicKey:  strings.TrimSpace(opts.WGPublicKey),
		WGEndpoint:   strings.TrimSpace(opts.WGEndpoint),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal join request: %w", err)
	}

	u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/nodes/join"
	u.RawQuery = ""
	u.Fragment = ""

	httpClient, err := newHTTPClientWithCA(opts.CACertPath, 30*time.Second)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build join request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("join request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read join response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBody))
		if len(msg) > 512 {
			msg = msg[:512]
		}
		// Never echo the join token back in error messages.
		msg = strings.ReplaceAll(msg, token, "[redacted]")
		if msg == "" {
			return nil, fmt.Errorf("join rejected with HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("join rejected with HTTP %d: %s", resp.StatusCode, msg)
	}

	var parsed nodeJoinResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode join response: %w", err)
	}
	if strings.TrimSpace(parsed.Credential) == "" {
		return nil, errors.New("join response missing credential")
	}

	resolvedCP := strings.TrimSpace(parsed.ControlPlaneURL)
	if resolvedCP == "" {
		resolvedCP = strings.TrimRight(cpRaw, "/")
	}
	resolvedName := strings.TrimSpace(parsed.Name)
	if resolvedName == "" {
		resolvedName = name
	}

	return &NodeCredentials{
		NodeID:          strings.TrimSpace(parsed.NodeID),
		Name:            resolvedName,
		PoolID:          strings.TrimSpace(parsed.PoolID),
		ControlPlaneURL: resolvedCP,
		WSURL:           strings.TrimSpace(parsed.WSURL),
		Credential:      strings.TrimSpace(parsed.Credential),
		CACertPath:      strings.TrimSpace(opts.CACertPath),
		JoinedAt:        time.Now().UTC(),
	}, nil
}
