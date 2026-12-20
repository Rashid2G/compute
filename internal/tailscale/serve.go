package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultServePort is the default HTTPS port used by `tailscale serve`.
	DefaultServePort = 443

	commandTimeout = 15 * time.Second
)

// ErrNotInstalled indicates the tailscale CLI binary is not available on PATH.
var ErrNotInstalled = errors.New("tailscale CLI is not installed on this host")

// ErrNotRunning indicates tailscaled is not connected/running.
var ErrNotRunning = errors.New("tailscale is not running on this host")

// ErrServePortConflict indicates the requested Tailscale Serve port is already
// bound to a different local target.
var ErrServePortConflict = errors.New("tailscale serve port is already in use by another service")

// ErrInvalidPort indicates an out-of-range TCP port.
var ErrInvalidPort = errors.New("tailscale serve port must be between 1 and 65535")

// Runner abstracts executing the tailscale CLI for unit testing.
type Runner interface {
	LookPath(file string) (string, error)
	Run(ctx context.Context, bin string, args ...string) ([]byte, error)
}

type execRunner struct{}

func (execRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

func (execRunner) Run(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout.String())
		}
		if errMsg != "" {
			return stdout.Bytes(), fmt.Errorf("%w: %s", err, errMsg)
		}
		return stdout.Bytes(), err
	}
	return stdout.Bytes(), nil
}

// Status describes the local host's Tailscale state and Serve configuration
// relative to this Compute daemon's local listener.
type Status struct {
	Available     bool     `json:"available"`
	Running       bool     `json:"running"`
	BackendState  string   `json:"backend_state,omitempty"`
	DNSName       string   `json:"dns_name,omitempty"`
	TailscaleIP   string   `json:"tailscale_ip,omitempty"`
	TailscaleIPs  []string `json:"tailscale_ips,omitempty"`
	ServeActive   bool     `json:"serve_active"`
	ServePort     int      `json:"serve_port,omitempty"`
	ServeURL      string   `json:"serve_url,omitempty"`
	ServeTarget   string   `json:"serve_target,omitempty"`
	ServeConflict string   `json:"serve_conflict,omitempty"`
	Error         string   `json:"error,omitempty"`
}

// Manager inspects and manages Tailscale Serve entries for the local daemon.
type Manager struct {
	runner Runner
}

// NewManager creates a Manager backed by the host `tailscale` CLI.
func NewManager() *Manager {
	return &Manager{runner: execRunner{}}
}

// NewManagerWithRunner creates a Manager with a custom command runner (for tests).
func NewManagerWithRunner(r Runner) *Manager {
	if r == nil {
		r = execRunner{}
	}
	return &Manager{runner: r}
}

// ValidatePort validates a Tailscale Serve HTTPS port (0 means DefaultServePort).
func ValidatePort(port int) (int, error) {
	if port == 0 {
		return DefaultServePort, nil
	}
	if port < 1 || port > 65535 {
		return 0, ErrInvalidPort
	}
	return port, nil
}

// LocalTargetFromListenAddr derives the fixed local proxy target for
// `tailscale serve` strictly from the daemon's own ListenAddr and TLS config.
// It never incorporates user-supplied URLs or hostnames.
func LocalTargetFromListenAddr(listenAddr string, tlsEnabled bool) (string, error) {
	addr := strings.TrimSpace(listenAddr)
	if addr == "" {
		addr = "127.0.0.1:18080"
	}
	if strings.HasPrefix(addr, "unix://") {
		sock := strings.TrimSpace(strings.TrimPrefix(addr, "unix://"))
		if sock == "" {
			return "", errors.New("empty unix socket path")
		}
		return "unix:" + sock, nil
	}
	hostPort := strings.TrimPrefix(addr, "tcp://")
	_, portStr, err := net.SplitHostPort(hostPort)
	if err != nil || strings.TrimSpace(portStr) == "" {
		portStr = "18080"
	}
	portNum, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil || portNum < 1 || portNum > 65535 {
		return "", fmt.Errorf("invalid daemon listen port %q", portStr)
	}
	if tlsEnabled {
		return fmt.Sprintf("https+insecure://127.0.0.1:%d", portNum), nil
	}
	return fmt.Sprintf("http://127.0.0.1:%d", portNum), nil
}

// BuildServeURL returns the HTTPS URL served on the tailnet for dnsName and port.
func BuildServeURL(dnsName string, port int) string {
	host := strings.TrimSuffix(strings.TrimSpace(dnsName), ".")
	if host == "" {
		return ""
	}
	if port <= 0 || port == 443 {
		return "https://" + host
	}
	return fmt.Sprintf("https://%s:%d", host, port)
}

type tailscaleStatusJSON struct {
	BackendState string `json:"BackendState"`
	Self         *struct {
		DNSName      string   `json:"DNSName"`
		TailscaleIPs []string `json:"TailscaleIPs"`
	} `json:"Self"`
}

type tailscaleServeConfigJSON struct {
	TCP map[string]struct {
		HTTPS bool `json:"HTTPS"`
		HTTP  bool `json:"HTTP"`
	} `json:"TCP"`
	Web map[string]struct {
		Handlers map[string]struct {
			Proxy string `json:"Proxy"`
		} `json:"Handlers"`
	} `json:"Web"`
}

// Inspect returns the current Tailscale and Tailscale Serve status for the daemon.
func (m *Manager) Inspect(ctx context.Context, listenAddr string, tlsEnabled bool, preferredPort int) Status {
	port, err := ValidatePort(preferredPort)
	if err != nil {
		port = DefaultServePort
	}
	target, targetErr := LocalTargetFromListenAddr(listenAddr, tlsEnabled)

	st := Status{
		ServePort:   port,
		ServeTarget: target,
	}
	if targetErr != nil {
		st.Error = targetErr.Error()
	}

	bin, err := m.runner.LookPath("tailscale")
	if err != nil || strings.TrimSpace(bin) == "" {
		return st
	}
	st.Available = true

	cmdCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	rawStatus, err := m.runner.Run(cmdCtx, bin, "status", "--json")
	if err != nil {
		st.Error = sanitizeError(err)
		return st
	}

	var parsed tailscaleStatusJSON
	if err := json.Unmarshal(rawStatus, &parsed); err != nil {
		st.Error = "failed to parse tailscale status output"
		return st
	}

	st.BackendState = strings.TrimSpace(parsed.BackendState)
	st.Running = strings.EqualFold(st.BackendState, "Running")
	if parsed.Self != nil {
		st.DNSName = strings.TrimSuffix(strings.TrimSpace(parsed.Self.DNSName), ".")
		st.TailscaleIPs = orderTailscaleIPs(parsed.Self.TailscaleIPs)
		if len(st.TailscaleIPs) > 0 {
			st.TailscaleIP = st.TailscaleIPs[0]
		}
	}

	if !st.Running || target == "" {
		return st
	}

	serveCtx, serveCancel := context.WithTimeout(ctx, commandTimeout)
	defer serveCancel()

	rawServe, err := m.runner.Run(serveCtx, bin, "serve", "status", "--json")
	if err != nil {
		// Older or restricted environments may fail serve status; keep base status usable.
		st.Error = sanitizeError(err)
		return st
	}

	var serveCfg tailscaleServeConfigJSON
	if len(bytes.TrimSpace(rawServe)) > 0 {
		if err := json.Unmarshal(rawServe, &serveCfg); err != nil {
			st.Error = "failed to parse tailscale serve status output"
			return st
		}
	}

	m.populateServeState(&st, &serveCfg, port, target)
	return st
}

// EnableServe enables Tailscale Serve on the given HTTPS port (tailnet-only,
// never Funnel) forwarding to the daemon's local listener.
func (m *Manager) EnableServe(ctx context.Context, listenAddr string, tlsEnabled bool, port int) (Status, error) {
	resolvedPort, err := ValidatePort(port)
	if err != nil {
		return Status{}, err
	}
	target, err := LocalTargetFromListenAddr(listenAddr, tlsEnabled)
	if err != nil {
		return Status{}, err
	}

	cur := m.Inspect(ctx, listenAddr, tlsEnabled, resolvedPort)
	if !cur.Available {
		return cur, ErrNotInstalled
	}
	if !cur.Running {
		return cur, fmt.Errorf("%w (state: %s)", ErrNotRunning, cur.BackendState)
	}
	if cur.DNSName == "" {
		return cur, errors.New("tailscale MagicDNS name is unavailable; enable MagicDNS in your tailnet admin console")
	}
	if cur.ServeActive && cur.ServePort == resolvedPort {
		return cur, nil
	}
	if cur.ServeConflict != "" {
		return cur, fmt.Errorf("%w: %s", ErrServePortConflict, cur.ServeConflict)
	}

	bin, err := m.runner.LookPath("tailscale")
	if err != nil {
		return cur, ErrNotInstalled
	}

	cmdCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	// Strictly use `tailscale serve` (private tailnet only — never `funnel`).
	args := []string{
		"serve",
		"--bg",
		"--yes",
		fmt.Sprintf("--https=%d", resolvedPort),
		target,
	}
	if _, err := m.runner.Run(cmdCtx, bin, args...); err != nil {
		return cur, fmt.Errorf("tailscale serve failed: %s", sanitizeError(err))
	}

	updated := m.Inspect(ctx, listenAddr, tlsEnabled, resolvedPort)
	if updated.ServeURL == "" && updated.DNSName != "" {
		updated.ServeActive = true
		updated.ServePort = resolvedPort
		updated.ServeURL = BuildServeURL(updated.DNSName, resolvedPort)
	}
	return updated, nil
}

// DisableServe disables Tailscale Serve ONLY for the port currently forwarding
// to this daemon's local listener. It never resets or modifies unrelated rules.
func (m *Manager) DisableServe(ctx context.Context, listenAddr string, tlsEnabled bool, port int) (Status, error) {
	var requestedPort int
	if port != 0 {
		p, err := ValidatePort(port)
		if err != nil {
			return Status{}, err
		}
		requestedPort = p
	}

	cur := m.Inspect(ctx, listenAddr, tlsEnabled, requestedPort)
	if !cur.Available {
		return cur, ErrNotInstalled
	}
	if !cur.Running {
		return cur, fmt.Errorf("%w (state: %s)", ErrNotRunning, cur.BackendState)
	}

	// If the caller asked to disable a specific port that belongs to another
	// service, refuse to touch it.
	if requestedPort != 0 && !cur.ServeActive && cur.ServeConflict != "" {
		return cur, fmt.Errorf("%w: %s", ErrServePortConflict, cur.ServeConflict)
	}
	if !cur.ServeActive {
		return cur, nil
	}

	portToDisable := cur.ServePort
	if requestedPort != 0 && requestedPort != cur.ServePort {
		// Our daemon is served on cur.ServePort, not requestedPort.
		if cur.ServeConflict != "" {
			return cur, fmt.Errorf("%w: %s", ErrServePortConflict, cur.ServeConflict)
		}
		return cur, nil
	}

	bin, err := m.runner.LookPath("tailscale")
	if err != nil {
		return cur, ErrNotInstalled
	}

	cmdCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	args := []string{
		"serve",
		fmt.Sprintf("--https=%d", portToDisable),
		"off",
	}
	if _, err := m.runner.Run(cmdCtx, bin, args...); err != nil {
		return cur, fmt.Errorf("tailscale serve off failed: %s", sanitizeError(err))
	}

	return m.Inspect(ctx, listenAddr, tlsEnabled, portToDisable), nil
}

func (m *Manager) populateServeState(st *Status, cfg *tailscaleServeConfigJSON, preferredPort int, expectedTarget string) {
	if cfg == nil {
		return
	}

	// Collect all root proxy entries by port.
	portTargets := make(map[int]string)
	for hostPort, webCfg := range cfg.Web {
		_, pStr, err := net.SplitHostPort(hostPort)
		if err != nil {
			continue
		}
		p, err := strconv.Atoi(pStr)
		if err != nil || p < 1 || p > 65535 {
			continue
		}
		if rootHandler, ok := webCfg.Handlers["/"]; ok && strings.TrimSpace(rootHandler.Proxy) != "" {
			portTargets[p] = strings.TrimSpace(rootHandler.Proxy)
		}
	}

	// 1. Check if preferredPort matches our target.
	if proxy, ok := portTargets[preferredPort]; ok {
		if targetsMatch(proxy, expectedTarget) {
			st.ServeActive = true
			st.ServePort = preferredPort
			st.ServeURL = BuildServeURL(st.DNSName, preferredPort)
			return
		}
		st.ServeConflict = fmt.Sprintf("HTTPS port %d is already serving %s; choose another port (e.g. 8443)", preferredPort, proxy)
	}

	// 2. Otherwise check if our daemon is already served on any other port (deterministic order).
	ports := make([]int, 0, len(portTargets))
	for p := range portTargets {
		ports = append(ports, p)
	}
	sort.Ints(ports)
	for _, p := range ports {
		if targetsMatch(portTargets[p], expectedTarget) {
			st.ServeActive = true
			st.ServePort = p
			st.ServeURL = BuildServeURL(st.DNSName, p)
			st.ServeConflict = ""
			return
		}
	}
}

func targetsMatch(a, b string) bool {
	na := normalizeProxyTarget(a)
	nb := normalizeProxyTarget(b)
	return na != "" && na == nb
}

func normalizeProxyTarget(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "unix:") {
		return "unix:" + strings.TrimPrefix(strings.TrimPrefix(s, "unix://"), "unix:")
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return strings.TrimRight(strings.ToLower(s), "/")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https+insecure" {
		scheme = "https"
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		host = u.Host
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" || host == "::1" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return fmt.Sprintf("%s://%s:%s", scheme, host, port)
}

func orderTailscaleIPs(raw []string) []string {
	var v4, v6 []string
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		s := strings.TrimSpace(item)
		ip := net.ParseIP(s)
		if ip == nil {
			continue
		}
		norm := ip.String()
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		if ip.To4() != nil {
			v4 = append(v4, norm)
		} else {
			v6 = append(v6, norm)
		}
	}
	out := make([]string, 0, len(v4)+len(v6))
	out = append(out, v4...)
	out = append(out, v6...)
	return out
}

func sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	if len(msg) > 240 {
		msg = msg[:240] + "..."
	}
	return msg
}
