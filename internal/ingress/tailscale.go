package ingress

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
	"sync"
	"time"

	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// DefaultTailscaleServePort is the default HTTPS port used by `tailscale serve`.
	DefaultTailscaleServePort = 443

	tailscaleCmdTimeout = 15 * time.Second
)

var (
	// ErrTailscaleNotInstalled indicates the tailscale binary was not found on PATH.
	ErrTailscaleNotInstalled = errors.New("ingress: tailscale CLI is not installed")
	// ErrTailscaleNotRunning indicates tailscaled is not in Running state.
	ErrTailscaleNotRunning = errors.New("ingress: tailscale is not running")
	// ErrTailscalePortConflict indicates the requested serve port is bound to another target.
	ErrTailscalePortConflict = errors.New("ingress: tailscale serve port conflict")
	// ErrTailscaleInvalidPort indicates an out-of-range TCP port.
	ErrTailscaleInvalidPort = errors.New("ingress: tailscale serve port must be between 1 and 65535")
)

// CommandRunner abstracts executing the tailscale CLI for unit testing.
type CommandRunner interface {
	LookPath(file string) (string, error)
	Run(ctx context.Context, bin string, args ...string) ([]byte, error)
}

type execCommandRunner struct{}

func (execCommandRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

func (execCommandRunner) Run(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return stdout.Bytes(), fmt.Errorf("%w: %s", err, msg)
		}
		return stdout.Bytes(), err
	}
	return stdout.Bytes(), nil
}

// TailscaleState describes the synchronized Tailscale Serve state for IngressRoutes.
type TailscaleState struct {
	Available    bool      `json:"available"`
	Running      bool      `json:"running"`
	BackendState string    `json:"backend_state,omitempty"`
	DNSName      string    `json:"dns_name,omitempty"`
	Active       bool      `json:"active"`
	Port         int       `json:"port"`
	Target       string    `json:"target,omitempty"`
	URL          string    `json:"url,omitempty"`
	Conflict     string    `json:"conflict,omitempty"`
	RouteIDs     []string  `json:"route_ids,omitempty"`
	LastSynced   time.Time `json:"last_synced"`
}

// TailscaleManager reconciles optional `tailscale serve` exposure (private tailnet only,
// never `funnel`) for IngressRoutes where Spec.TailscaleServe == true.
type TailscaleManager struct {
	mu         sync.Mutex
	runner     CommandRunner
	listenAddr string
	tlsEnabled bool
	servePort  int
}

// NewTailscaleManager creates a TailscaleManager with an optional injected CommandRunner.
func NewTailscaleManager(runner CommandRunner, listenAddr string, tlsEnabled bool, servePort int) *TailscaleManager {
	if runner == nil {
		runner = execCommandRunner{}
	}
	if servePort == 0 {
		servePort = DefaultTailscaleServePort
	}
	return &TailscaleManager{
		runner:     runner,
		listenAddr: listenAddr,
		tlsEnabled: tlsEnabled,
		servePort:  servePort,
	}
}

type tsStatusJSON struct {
	BackendState string `json:"BackendState"`
	Self         *struct {
		DNSName string `json:"DNSName"`
	} `json:"Self"`
}

type tsServeConfigJSON struct {
	Web map[string]struct {
		Handlers map[string]struct {
			Proxy string `json:"Proxy"`
		} `json:"Handlers"`
	} `json:"Web"`
}

// Sync reconciles host `tailscale serve` state to match routes where Spec.TailscaleServe == true.
// It never modifies serve entries belonging to other services.
func (m *TailscaleManager) Sync(ctx context.Context, routes []model.IngressRoute) (TailscaleState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.servePort < 1 || m.servePort > 65535 {
		return TailscaleState{}, ErrTailscaleInvalidPort
	}
	target, err := LocalTargetFromListenAddr(m.listenAddr, m.tlsEnabled)
	if err != nil {
		return TailscaleState{}, err
	}

	var routeIDs []string
	for _, r := range routes {
		if r.IsDeleting() || !r.Spec.TailscaleServe {
			continue
		}
		routeIDs = append(routeIDs, r.ID)
	}
	sort.Strings(routeIDs)
	wantServe := len(routeIDs) > 0

	state := TailscaleState{
		Port:       m.servePort,
		Target:     target,
		RouteIDs:   routeIDs,
		LastSynced: time.Now().UTC(),
	}

	bin, err := m.runner.LookPath("tailscale")
	if err != nil || strings.TrimSpace(bin) == "" {
		if wantServe {
			return state, ErrTailscaleNotInstalled
		}
		return state, nil
	}
	state.Available = true

	cmdCtx, cancel := context.WithTimeout(ctx, tailscaleCmdTimeout)
	defer cancel()

	rawStatus, err := m.runner.Run(cmdCtx, bin, "status", "--json")
	if err != nil {
		return state, err
	}
	var st tsStatusJSON
	if err := json.Unmarshal(rawStatus, &st); err != nil {
		return state, fmt.Errorf("ingress: parse tailscale status: %w", err)
	}
	state.BackendState = strings.TrimSpace(st.BackendState)
	state.Running = strings.EqualFold(state.BackendState, "Running")
	if st.Self != nil {
		state.DNSName = strings.TrimSuffix(strings.TrimSpace(st.Self.DNSName), ".")
	}
	if !state.Running {
		if wantServe {
			return state, fmt.Errorf("%w (state: %s)", ErrTailscaleNotRunning, state.BackendState)
		}
		return state, nil
	}

	serveCtx, serveCancel := context.WithTimeout(ctx, tailscaleCmdTimeout)
	defer serveCancel()

	rawServe, err := m.runner.Run(serveCtx, bin, "serve", "status", "--json")
	if err != nil {
		return state, err
	}
	var cfg tsServeConfigJSON
	if len(bytes.TrimSpace(rawServe)) > 0 {
		if err := json.Unmarshal(rawServe, &cfg); err != nil {
			return state, fmt.Errorf("ingress: parse tailscale serve status: %w", err)
		}
	}

	populateServeState(&state, &cfg, m.servePort, target)

	if wantServe {
		if state.Active {
			return state, nil
		}
		if state.Conflict != "" {
			return state, fmt.Errorf("%w: %s", ErrTailscalePortConflict, state.Conflict)
		}
		if state.DNSName == "" {
			return state, errors.New("ingress: tailscale MagicDNS name unavailable")
		}
		enCtx, enCancel := context.WithTimeout(ctx, tailscaleCmdTimeout)
		defer enCancel()
		args := []string{
			"serve",
			"--bg",
			"--yes",
			fmt.Sprintf("--https=%d", m.servePort),
			target,
		}
		if _, err := m.runner.Run(enCtx, bin, args...); err != nil {
			return state, fmt.Errorf("ingress: tailscale serve enable failed: %w", err)
		}
		state.Active = true
		state.URL = BuildServeURL(state.DNSName, m.servePort)
		state.LastSynced = time.Now().UTC()
		return state, nil
	}

	// wantServe == false: disable only if currently bound to our target.
	if !state.Active {
		return state, nil
	}
	offCtx, offCancel := context.WithTimeout(ctx, tailscaleCmdTimeout)
	defer offCancel()
	args := []string{
		"serve",
		fmt.Sprintf("--https=%d", state.Port),
		"off",
	}
	if _, err := m.runner.Run(offCtx, bin, args...); err != nil {
		return state, fmt.Errorf("ingress: tailscale serve disable failed: %w", err)
	}
	state.Active = false
	state.URL = ""
	state.LastSynced = time.Now().UTC()
	return state, nil
}

// LocalTargetFromListenAddr derives the fixed local proxy target for `tailscale serve`.
func LocalTargetFromListenAddr(listenAddr string, tlsEnabled bool) (string, error) {
	addr := strings.TrimSpace(listenAddr)
	if addr == "" {
		addr = "127.0.0.1:18080"
	}
	if strings.HasPrefix(addr, "unix://") {
		sock := strings.TrimSpace(strings.TrimPrefix(addr, "unix://"))
		if sock == "" {
			return "", errors.New("ingress: empty unix socket path")
		}
		return "unix:" + sock, nil
	}
	hostPort := strings.TrimPrefix(addr, "tcp://")
	_, portStr, err := net.SplitHostPort(hostPort)
	if err != nil || strings.TrimSpace(portStr) == "" {
		return "", fmt.Errorf("ingress: invalid listen address %q", listenAddr)
	}
	portNum, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil || portNum < 1 || portNum > 65535 {
		return "", fmt.Errorf("ingress: invalid listen port %q", portStr)
	}
	if tlsEnabled {
		return fmt.Sprintf("https+insecure://127.0.0.1:%d", portNum), nil
	}
	return fmt.Sprintf("http://127.0.0.1:%d", portNum), nil
}

// BuildServeURL constructs the HTTPS tailnet URL for dnsName and port.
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

func populateServeState(st *TailscaleState, cfg *tsServeConfigJSON, preferredPort int, expectedTarget string) {
	if cfg == nil {
		return
	}
	type handlerBinding struct {
		mount string
		proxy string
	}
	portBindings := make(map[int][]handlerBinding)
	for hostPort, webCfg := range cfg.Web {
		_, pStr, err := net.SplitHostPort(hostPort)
		if err != nil {
			continue
		}
		p, err := strconv.Atoi(pStr)
		if err != nil || p < 1 || p > 65535 {
			continue
		}
		mounts := make([]string, 0, len(webCfg.Handlers))
		for mount := range webCfg.Handlers {
			mounts = append(mounts, mount)
		}
		sort.Strings(mounts)
		for _, mount := range mounts {
			proxy := strings.TrimSpace(webCfg.Handlers[mount].Proxy)
			if proxy != "" {
				portBindings[p] = append(portBindings[p], handlerBinding{mount: mount, proxy: proxy})
			}
		}
	}
	if bindings, ok := portBindings[preferredPort]; ok && len(bindings) > 0 {
		var conflict string
		matchedRoot := false
		for _, b := range bindings {
			if b.mount == "/" && targetsMatch(b.proxy, expectedTarget) {
				matchedRoot = true
				continue
			}
			if !targetsMatch(b.proxy, expectedTarget) {
				conflict = fmt.Sprintf("HTTPS port %d (%s) is already serving %s", preferredPort, b.mount, b.proxy)
			}
		}
		if matchedRoot && conflict == "" {
			st.Active = true
			st.Port = preferredPort
			st.URL = BuildServeURL(st.DNSName, preferredPort)
			return
		}
		if conflict != "" {
			st.Conflict = conflict
		}
	}
	ports := make([]int, 0, len(portBindings))
	for p := range portBindings {
		ports = append(ports, p)
	}
	sort.Ints(ports)
	for _, p := range ports {
		bindings := portBindings[p]
		matchedRoot := false
		hasForeign := false
		for _, b := range bindings {
			if b.mount == "/" && targetsMatch(b.proxy, expectedTarget) {
				matchedRoot = true
			} else if !targetsMatch(b.proxy, expectedTarget) {
				hasForeign = true
			}
		}
		if matchedRoot && !hasForeign {
			st.Active = true
			st.Port = p
			st.URL = BuildServeURL(st.DNSName, p)
			st.Conflict = ""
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
	if host == "localhost" || host == "::1" || host == "0.0.0.0" || host == "::" {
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
