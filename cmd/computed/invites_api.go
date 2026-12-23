package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/google/uuid"
)

const (
	nodeInviteTokenPrefix   = "cmpj_"
	nodeCredentialPrefix    = "cmpn_"
	nodeSecretRandomBytes   = 32
	defaultInviteExpirySecs = 3600
	minInviteExpirySecs     = 60
	maxInviteExpirySecs     = 30 * 24 * 3600
	maxInviteBodyBytes      = 1 << 20
	maxInviteLabels         = 64
	nodeJoinRateBurst       = 10
	nodeJoinRatePerSec      = 1.0 / 10.0 // 1 refill every 10s
)

var (
	validDownloadFileRE   = regexp.MustCompile(`^compute-(worker|agent)-(linux|darwin)-(amd64|arm64)(\.sha256)?$`)
	validPoolIDRE         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	validRuntimeNameRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	joinLimiters          sync.Map // *Server -> *joinRateLimiter
	hostReachableIPsFunc  = detectHostReachableIPs
	localWorkerBinaryPath = "/usr/local/bin/compute-worker"
	currentExecutablePath = os.Executable

	saveWorkerNodeForJoin = func(ctx context.Context, st *db.Store, node *db.WorkerNode) error {
		return st.SaveWorkerNode(ctx, node)
	}
	setWorkerCredHashForJoin = func(ctx context.Context, st *db.Store, nodeID, credHash string) error {
		return st.SetWorkerCredentialHash(ctx, nodeID, credHash)
	}
)

type joinRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	rate    float64
	burst   int
}

func newJoinRateLimiter(rate float64, burst int) *joinRateLimiter {
	return &joinRateLimiter{
		buckets: make(map[string]*tokenBucket),
		rate:    rate,
		burst:   burst,
	}
}

func (l *joinRateLimiter) allow(ip string, now time.Time) (bool, float64) {
	l.mu.Lock()
	defer l.mu.Unlock()

	const (
		maxIdle    = 15 * time.Minute
		maxEntries = 50000
	)
	if len(l.buckets) > maxEntries {
		for k, b := range l.buckets {
			if now.Sub(b.lastUpdate) > maxIdle {
				delete(l.buckets, k)
			}
		}
		if len(l.buckets) > maxEntries {
			l.buckets = make(map[string]*tokenBucket)
		}
	}

	b, ok := l.buckets[ip]
	if !ok {
		b = &tokenBucket{}
		l.buckets[ip] = b
	}
	return b.allow(l.rate, l.burst, now)
}

func (s *Server) getJoinRateLimiter() *joinRateLimiter {
	if v, ok := joinLimiters.Load(s); ok {
		return v.(*joinRateLimiter)
	}
	l := newJoinRateLimiter(nodeJoinRatePerSec, nodeJoinRateBurst)
	actual, _ := joinLimiters.LoadOrStore(s, l)
	return actual.(*joinRateLimiter)
}

func (s *Server) allowNodeJoin(r *http.Request) (bool, float64) {
	var clientIP string
	if s.rateLimiter != nil {
		clientIP = s.rateLimiter.ExtractClientIP(r)
	} else {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = strings.TrimSpace(r.RemoteAddr)
		}
		clientIP = host
	}
	if clientIP == "" {
		clientIP = "unknown"
	}
	return s.getJoinRateLimiter().allow(clientIP, time.Now())
}

func generateNodeSecret(prefix string) (string, error) {
	buf := make([]byte, nodeSecretRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random secret: %w", err)
	}
	return prefix + hex.EncodeToString(buf), nil
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func isLoopbackHostString(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" {
		return true
	}
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		h = parsedHost
	}
	h = strings.Trim(strings.TrimSpace(h), "[]")
	if strings.EqualFold(h, "localhost") || strings.HasSuffix(strings.ToLower(h), ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return isLoopbackHostString(rawURL)
	}
	return isLoopbackHostString(u.Host)
}

func isVirtualInterfaceName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{
		"lo", "docker", "br-", "mft3br", "veth", "virbr",
		"cni", "flannel", "podman", "cali", "kube", "tunl",
	} {
		if n == prefix || strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return false
}

func isTailscaleIP(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	// 100.64.0.0/10 (RFC 6598 CGNAT, used by Tailscale)
	return ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}

func detectHostReachableIPs() []string {
	var tailscaleIPs []string
	var primaryIPs []string
	var otherIPs []string
	seen := make(map[string]struct{})

	addIP := func(ip net.IP, bucket *[]string) {
		if ip == nil {
			return
		}
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsLinkLocalMulticast() || ip4.IsUnspecified() {
			return
		}
		s := ip4.String()
		if _, exists := seen[s]; exists {
			return
		}
		seen[s] = struct{}{}
		*bucket = append(*bucket, s)
	}

	// Primary outbound IP via kernel routing table (UDP dial sends no packets).
	if conn, err := net.DialTimeout("udp4", "8.8.8.8:80", 200*time.Millisecond); err == nil {
		if udpAddr, ok := conn.LocalAddr().(*net.UDPAddr); ok && udpAddr != nil {
			if isTailscaleIP(udpAddr.IP) {
				addIP(udpAddr.IP, &tailscaleIPs)
			} else {
				addIP(udpAddr.IP, &primaryIPs)
			}
		}
		_ = conn.Close()
	}

	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			if isVirtualInterfaceName(iface.Name) {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, addr := range addrs {
				var ip net.IP
				switch v := addr.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				if ip == nil {
					continue
				}
				if isTailscaleIP(ip) {
					addIP(ip, &tailscaleIPs)
				} else {
					addIP(ip, &otherIPs)
				}
			}
		}
	}

	out := make([]string, 0, len(tailscaleIPs)+len(primaryIPs)+len(otherIPs))
	out = append(out, tailscaleIPs...)
	out = append(out, primaryIPs...)
	out = append(out, otherIPs...)
	return out
}

func (s *Server) listenPortString() string {
	addr := strings.TrimSpace(s.cfg.Server.ListenAddr)
	if addr != "" && !strings.HasPrefix(addr, "unix://") {
		if _, port, err := net.SplitHostPort(strings.TrimPrefix(addr, "tcp://")); err == nil && port != "" {
			return port
		}
	}
	return "18080"
}

func (s *Server) normalizeControlPlaneURLOverride(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if hasControlChars(trimmed) || strings.ContainsAny(trimmed, " \t\n\r") {
		return "", errors.New("invalid control_plane_url: must not contain whitespace or control characters")
	}
	if !strings.Contains(trimmed, "://") {
		scheme := "http"
		if s.cfg.Server.TLSCertFile != "" {
			scheme = "https"
		}
		trimmed = scheme + "://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid control_plane_url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("invalid control_plane_url: scheme must be http or https")
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", errors.New("invalid control_plane_url: host is required")
	}
	if u.User != nil {
		return "", errors.New("invalid control_plane_url: credentials in URL are not allowed")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid control_plane_url: query and fragment are not allowed")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func (s *Server) requestSchemeAndHost(r *http.Request) (string, string) {
	scheme := "http"
	if s.cfg.Server.TLSCertFile != "" {
		scheme = "https"
	}
	if r != nil && r.TLS != nil {
		scheme = "https"
	}
	if r != nil && s.rateLimiter != nil && s.rateLimiter.IsTrustedProxy(r.RemoteAddr) {
		if xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); xfp != "" {
			if strings.EqualFold(xfp, "https") || strings.EqualFold(xfp, "http") {
				scheme = strings.ToLower(xfp)
			}
		}
	}
	host := ""
	if r != nil {
		if s.rateLimiter != nil && s.rateLimiter.IsTrustedProxy(r.RemoteAddr) {
			if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
				host = xfh
			}
		}
		if host == "" {
			host = strings.TrimSpace(r.Host)
		}
	}
	return scheme, host
}

func (s *Server) nodeReachability(r *http.Request) api.NodeReachabilityResponse {
	listenAddr := strings.TrimSpace(s.cfg.Server.ListenAddr)
	if listenAddr == "" {
		listenAddr = "127.0.0.1:18080"
	}
	loopbackOnly := isLoopbackListen(listenAddr)
	publicURL := strings.TrimRight(s.cfg.Server.NormalizedPublicURL(), "/")
	scheme, reqHost := s.requestSchemeAndHost(r)
	port := s.listenPortString()

	candidates := make([]string, 0, 4)
	seen := make(map[string]struct{})
	addCandidate := func(u string) {
		u = strings.TrimRight(strings.TrimSpace(u), "/")
		if u == "" {
			return
		}
		if _, ok := seen[u]; ok {
			return
		}
		seen[u] = struct{}{}
		candidates = append(candidates, u)
	}

	reqCtx := context.Background()
	if r != nil {
		reqCtx = r.Context()
	}
	tsStatus := s.tailscaleStatus(reqCtx)
	var tsPtr *api.TailscaleStatusResponse
	if tsStatus.Available || tsStatus.Error != "" || tsStatus.SecurityBlockReason != "" {
		tsCopy := tsStatus
		tsPtr = &tsCopy
	}

	if publicURL != "" {
		addCandidate(publicURL)
	}
	if tsStatus.ServeActive && tsStatus.ServeURL != "" {
		addCandidate(tsStatus.ServeURL)
	}
	if reqHost != "" && !isLoopbackHostString(reqHost) {
		addCandidate(scheme + "://" + reqHost)
	}
	if tsStatus.DNSName != "" && !loopbackOnly {
		addCandidate(fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(tsStatus.DNSName, port)))
	}
	if tsStatus.TailscaleIP != "" {
		addCandidate(fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(tsStatus.TailscaleIP, port)))
	}
	for _, ip := range hostReachableIPsFunc() {
		addCandidate(fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(ip, port)))
	}

	recommended := ""
	switch {
	case publicURL != "":
		recommended = publicURL
	case tsStatus.ServeActive && tsStatus.ServeURL != "":
		recommended = tsStatus.ServeURL
	case reqHost != "" && !isLoopbackHostString(reqHost):
		recommended = scheme + "://" + reqHost
	case !loopbackOnly && len(candidates) > 0:
		recommended = candidates[0]
	case reqHost != "":
		recommended = scheme + "://" + reqHost
	default:
		recommended = fmt.Sprintf("%s://127.0.0.1:%s", scheme, port)
	}

	resp := api.NodeReachabilityResponse{
		ListenAddr:     listenAddr,
		LoopbackOnly:   loopbackOnly,
		PublicURL:      publicURL,
		RecommendedURL: strings.TrimRight(recommended, "/"),
		CandidateURLs:  candidates,
		Tailscale:      tsPtr,
	}

	if loopbackOnly && publicURL == "" && !(tsStatus.ServeActive && tsStatus.ServeURL != "") {
		resp.Warning = fmt.Sprintf(
			"Control plane is listening on loopback only (%s). Remote nodes cannot connect until Compute listens on a LAN or Tailscale address or enables Tailscale Serve.",
			listenAddr,
		)
		resp.Remediation = "sudo computed expose --restart"
	}
	return resp
}

// handleNodeReachability serves GET /api/v1/nodes/reachability (admin-only).
func (s *Server) handleNodeReachability(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.nodeReachability(r))
}

func (s *Server) resolveControlPlaneBaseURL(r *http.Request) string {
	return s.nodeReachability(r).RecommendedURL
}

func wsURLFromBase(baseURL string) string {
	trimmed := strings.TrimRight(baseURL, "/")
	switch {
	case strings.HasPrefix(trimmed, "https://"):
		return "wss://" + strings.TrimPrefix(trimmed, "https://") + "/api/v1/worker/connect"
	case strings.HasPrefix(trimmed, "http://"):
		return "ws://" + strings.TrimPrefix(trimmed, "http://") + "/api/v1/worker/connect"
	default:
		return trimmed + "/api/v1/worker/connect"
	}
}

func normalizeInviteRuntimes(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		rt := strings.ToLower(strings.TrimSpace(raw))
		if rt == "" {
			continue
		}
		if !validRuntimeNameRE.MatchString(rt) {
			return nil, fmt.Errorf("invalid runtime name %q", raw)
		}
		if _, exists := seen[rt]; exists {
			continue
		}
		seen[rt] = struct{}{}
		out = append(out, rt)
	}
	return out, nil
}

func sanitizeInviteLabels(in map[string]string) (map[string]string, error) {
	if len(in) == 0 {
		return map[string]string{}, nil
	}
	if len(in) > maxInviteLabels {
		return nil, fmt.Errorf("too many labels (max %d)", maxInviteLabels)
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		key := strings.TrimSpace(k)
		if key == "" || len(key) > 128 || hasControlChars(key) {
			return nil, fmt.Errorf("invalid label key %q", k)
		}
		val := strings.TrimSpace(v)
		if len(val) > 256 || hasControlChars(val) {
			return nil, fmt.Errorf("invalid label value for %q", key)
		}
		out[key] = val
	}
	return out, nil
}

func buildJoinInstallCommand(baseURL, rawToken, poolID, name string, runtimes []string, workerHome ...string) string {
	var args []string
	args = append(args, "--control-plane", shellQuote(baseURL))
	if poolID != "" {
		args = append(args, "--pool", shellQuote(poolID))
	}
	if name != "" {
		args = append(args, "--name", shellQuote(name))
	}
	rtCSV := "auto"
	if len(runtimes) > 0 {
		rtCSV = strings.Join(runtimes, ",")
	}
	args = append(args, "--runtimes", shellQuote(rtCSV))
	if len(workerHome) > 0 && strings.TrimSpace(workerHome[0]) != "" {
		args = append(args, "--home", shellQuote(strings.TrimSpace(workerHome[0])))
	}

	return fmt.Sprintf(
		`curl -fsSL %s/join/install.sh | sudo COMPUTE_JOIN_TOKEN="%s" sh -s -- %s`,
		baseURL,
		rawToken,
		strings.Join(args, " "),
	)
}

func buildJoinUninstallCommand(baseURL string, workerHome ...string) string {
	home := ""
	if len(workerHome) > 0 {
		home = strings.TrimSpace(workerHome[0])
	}
	if home != "" {
		return fmt.Sprintf(`curl -fsSL %s/join/uninstall.sh | sudo sh -s -- --home %s --yes`, baseURL, shellQuote(home))
	}
	return fmt.Sprintf(`curl -fsSL %s/join/uninstall.sh | sudo sh -s -- --yes`, baseURL)
}

func buildJoinComposeCommand(baseURL, rawToken, poolID, name string, runtimes []string) string {
	parts := []string{
		fmt.Sprintf(`COMPUTE_JOIN_TOKEN="%s"`, rawToken),
		fmt.Sprintf(`COMPUTE_CONTROL_PLANE=%s`, shellQuote(baseURL)),
		fmt.Sprintf(`COMPUTE_POOL_ID=%s`, shellQuote(poolID)),
	}
	if strings.TrimSpace(name) != "" {
		parts = append(parts, fmt.Sprintf(`COMPUTE_WORKER_NAME=%s`, shellQuote(strings.TrimSpace(name))))
	}
	if len(runtimes) > 0 {
		parts = append(parts, fmt.Sprintf(`COMPUTE_RUNTIMES=%s`, shellQuote(strings.Join(runtimes, ","))))
	}
	parts = append(parts, "docker compose -f docker-compose.worker.yml up -d")
	return strings.Join(parts, " ")
}

func nodeInviteToResponse(inv *db.NodeInvite) api.NodeInviteResponse {
	labels := map[string]string{}
	if strings.TrimSpace(inv.LabelsJSON) != "" {
		_ = json.Unmarshal([]byte(inv.LabelsJSON), &labels)
	}
	var runtimes []string
	if strings.TrimSpace(inv.RuntimesJSON) != "" {
		_ = json.Unmarshal([]byte(inv.RuntimesJSON), &runtimes)
	}
	var revokedAt *int64
	if inv.RevokedAt != nil {
		ts := inv.RevokedAt.UTC().Unix()
		revokedAt = &ts
	}
	return api.NodeInviteResponse{
		ID:            inv.ID,
		TokenPrefix:   inv.TokenPrefix,
		Name:          inv.Name,
		PoolID:        inv.PoolID,
		Labels:        labels,
		Runtimes:      runtimes,
		AutoProvision: inv.AutoProvision,
		Reusable:      inv.Reusable,
		MaxUses:       inv.MaxUses,
		UseCount:      inv.UseCount,
		CreatedBy:     inv.CreatedBy,
		ExpiresAt:     inv.ExpiresAt.UTC().Unix(),
		RevokedAt:     revokedAt,
		CreatedAt:     inv.CreatedAt.UTC().Unix(),
	}
}

// handleNodeInvites serves GET/POST /api/v1/nodes/invites (admin-only).
func (s *Server) handleNodeInvites(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	ctx := r.Context()

	switch r.Method {
	case http.MethodGet:
		invites, err := st.ListNodeInvites(ctx)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out := make([]api.NodeInviteResponse, 0, len(invites))
		for _, inv := range invites {
			if inv == nil {
				continue
			}
			resp := nodeInviteToResponse(inv)
			// Never expose raw token or install command on GET.
			resp.Token = ""
			resp.InstallCommand = ""
			resp.DockerComposeCommand = ""
			out = append(out, resp)
		}
		_ = json.NewEncoder(w).Encode(out)

	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxInviteBodyBytes)
		var req api.NodeInviteCreateRequest
		if r.Body != nil {
			dec := json.NewDecoder(r.Body)
			if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				var maxBytesErr *http.MaxBytesError
				if errors.As(err, &maxBytesErr) {
					httpError(w, "request entity too large", http.StatusRequestEntityTooLarge)
					return
				}
				httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
				return
			}
		}

		name := strings.TrimSpace(req.Name)
		if len(name) > 128 || hasControlChars(name) {
			httpError(w, "invalid invite name", http.StatusBadRequest)
			return
		}

		poolID := strings.TrimSpace(req.PoolID)
		if poolID == "" {
			poolID = "default"
		}
		if !validPoolIDRE.MatchString(poolID) {
			httpError(w, "invalid pool_id", http.StatusBadRequest)
			return
		}

		labels, err := sanitizeInviteLabels(req.Labels)
		if err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		runtimes, err := normalizeInviteRuntimes(req.Runtimes)
		if err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}

		expiresIn := req.ExpiresInSeconds
		if expiresIn == 0 {
			expiresIn = defaultInviteExpirySecs
		}
		if expiresIn < minInviteExpirySecs || expiresIn > maxInviteExpirySecs {
			httpError(w, fmt.Sprintf("expires_in_seconds must be between %d and %d", minInviteExpirySecs, maxInviteExpirySecs), http.StatusBadRequest)
			return
		}

		maxUses := req.MaxUses
		if maxUses < 0 {
			httpError(w, "max_uses must be >= 0", http.StatusBadRequest)
			return
		}
		if !req.Reusable {
			if maxUses > 1 {
				httpError(w, "max_uses > 1 requires reusable=true", http.StatusBadRequest)
				return
			}
			maxUses = 1
		}

		overrideURL, err := s.normalizeControlPlaneURLOverride(req.ControlPlaneURL)
		if err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}

		rawToken, err := generateNodeSecret(nodeInviteTokenPrefix)
		if err != nil {
			httpError(w, "failed to generate invite token", http.StatusInternalServerError)
			return
		}
		tokenHash := db.HashNodeSecret(rawToken)
		tokenPrefix := rawToken[:13] + "..."

		labelsBytes, _ := json.Marshal(labels)
		if runtimes == nil {
			runtimes = []string{}
		}
		runtimesBytes, _ := json.Marshal(runtimes)

		now := time.Now().UTC()
		expiresAt := now.Add(time.Duration(expiresIn) * time.Second)
		actor := getActor(r)
		inv := &db.NodeInvite{
			ID:            "inv_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16],
			TokenHash:     tokenHash,
			TokenPrefix:   tokenPrefix,
			Name:          name,
			PoolID:        poolID,
			LabelsJSON:    string(labelsBytes),
			RuntimesJSON:  string(runtimesBytes),
			AutoProvision: req.AutoProvision,
			Reusable:      req.Reusable,
			MaxUses:       maxUses,
			UseCount:      0,
			CreatedBy:     actor,
			ExpiresAt:     expiresAt,
			CreatedAt:     now,
		}
		if err := st.CreateNodeInvite(ctx, inv); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}

		reach := s.nodeReachability(r)
		baseURL := reach.RecommendedURL
		if overrideURL != "" {
			baseURL = overrideURL
		}
		if hasControlChars(baseURL) || strings.ContainsAny(baseURL, " \t\n\r") {
			baseURL = "http://127.0.0.1:18080"
		}

		workerHome := strings.TrimSpace(req.WorkerHome)
		if workerHome != "" && (hasControlChars(workerHome) || !strings.HasPrefix(workerHome, "/")) {
			httpError(w, "invalid worker_home: must be an absolute path", http.StatusBadRequest)
			return
		}

		resp := nodeInviteToResponse(inv)
		resp.Token = rawToken
		resp.ControlPlaneURL = baseURL
		if reach.LoopbackOnly && overrideURL == "" && reach.PublicURL == "" && reach.Warning != "" {
			resp.ReachabilityWarning = reach.Warning + " Run `sudo computed expose --restart` or enable Tailscale Serve."
		} else if isLoopbackURL(baseURL) {
			resp.ReachabilityWarning = fmt.Sprintf(
				"The invite command points to a loopback address (%s), which only works on this same machine. Specify a reachable LAN, Tailscale, or public control-plane URL for remote nodes.",
				baseURL,
			)
		}
		resp.InstallCommand = buildJoinInstallCommand(baseURL, rawToken, poolID, name, runtimes, workerHome)
		resp.UninstallCommand = buildJoinUninstallCommand(baseURL, workerHome)
		resp.DockerComposeCommand = buildJoinComposeCommand(baseURL, rawToken, poolID, name, runtimes)

		s.recordEvent("node.invite.created", actor, inv.ID, "delivered", 10, map[string]interface{}{
			"invite_id":    inv.ID,
			"token_prefix": tokenPrefix,
			"pool_id":      poolID,
			"reusable":     inv.Reusable,
			"max_uses":     inv.MaxUses,
			"expires_at":   expiresAt.Unix(),
		})

		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(resp)

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleNodeInviteActions serves DELETE /api/v1/nodes/invites/<id> (admin-only).
func (s *Server) handleNodeInviteActions(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodDelete {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/v1/nodes/invites/"):
		path = strings.TrimPrefix(path, "/api/v1/nodes/invites/")
	case strings.HasPrefix(path, "/api/v1/workers/invites/"):
		path = strings.TrimPrefix(path, "/api/v1/workers/invites/")
	default:
		httpError(w, "invalid invite path", http.StatusBadRequest)
		return
	}
	id := strings.TrimSpace(strings.TrimSuffix(path, "/"))
	if id == "" || strings.Contains(id, "/") {
		httpError(w, "invalid invite id", http.StatusBadRequest)
		return
	}

	if err := st.RevokeNodeInvite(r.Context(), id); err != nil {
		if errors.Is(err, db.ErrInviteNotFound) || errors.Is(err, sql.ErrNoRows) {
			httpError(w, "invite not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, db.ErrInviteRevoked) {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "revoked", "id": id})
			return
		}
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	s.recordEvent("node.invite.revoked", getActor(r), id, "delivered", 10, map[string]interface{}{
		"invite_id": id,
	})
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "revoked", "id": id})
}

func refundNodeInviteConsumption(ctx context.Context, st *db.Store, inv *db.NodeInvite) {
	if st == nil || inv == nil || strings.TrimSpace(inv.ID) == "" {
		return
	}
	err := st.WithTx(ctx, func(tx *sql.Tx) error {
		if !inv.Reusable {
			_, err := tx.ExecContext(ctx, `
				UPDATE node_invites
				SET use_count = CASE WHEN use_count > 0 THEN use_count - 1 ELSE 0 END,
				    revoked_at = NULL
				WHERE id = ?
			`, inv.ID)
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE node_invites
			SET use_count = CASE WHEN use_count > 0 THEN use_count - 1 ELSE 0 END
			WHERE id = ?
		`, inv.ID)
		return err
	})
	if err != nil {
		log.Printf("[computed] warning: failed to refund invite %s after join error: %v", inv.ID, err)
	}
}

func (s *Server) resolveJoinControlPlaneURL(r *http.Request) string {
	publicURL := strings.TrimRight(s.cfg.Server.NormalizedPublicURL(), "/")
	if publicURL != "" && !isLoopbackURL(publicURL) {
		return publicURL
	}
	if r != nil {
		scheme := "http"
		if s.cfg.Server.TLSCertFile != "" || r.TLS != nil {
			scheme = "https"
		}
		isProxy := s.rateLimiter != nil && s.rateLimiter.IsTrustedProxy(r.RemoteAddr)
		if !isProxy {
			if remoteHost, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr)); err == nil {
				isProxy = isLoopbackHostString(remoteHost)
			}
		}
		if isProxy {
			if xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); xfp != "" {
				if strings.EqualFold(xfp, "https") || strings.EqualFold(xfp, "http") {
					scheme = strings.ToLower(xfp)
				}
			}
			if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" && !isLoopbackHostString(xfh) {
				if normalized, err := s.normalizeControlPlaneURLOverride(scheme + "://" + xfh); err == nil && normalized != "" {
					return normalized
				}
			}
		}
		if reqHost := strings.TrimSpace(r.Host); reqHost != "" && !isLoopbackHostString(reqHost) {
			if normalized, err := s.normalizeControlPlaneURLOverride(scheme + "://" + reqHost); err == nil && normalized != "" {
				return normalized
			}
		}
	}
	return s.resolveControlPlaneBaseURL(r)
}

// handleNodeJoin serves the unauthenticated POST /api/v1/nodes/join endpoint
// protected by a strict per-IP brute-force rate limiter.
func (s *Server) handleNodeJoin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	allowed, retryAfter := s.allowNodeJoin(r)
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter)))
		httpError(w, "too many join attempts; please retry later", http.StatusTooManyRequests)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxInviteBodyBytes)
	var req api.NodeJoinRequest
	if err := readJSON(w, r, &req); err != nil {
		return
	}

	rawToken := strings.TrimSpace(req.Token)
	if rawToken == "" {
		httpError(w, "missing join token", http.StatusUnauthorized)
		return
	}

	st := s.getStore()
	if st == nil {
		httpError(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()

	nodeID := "nod_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	rawCred, err := generateNodeSecret(nodeCredentialPrefix)
	if err != nil {
		httpError(w, "failed to generate node credential", http.StatusInternalServerError)
		return
	}
	credHash := db.HashNodeSecret(rawCred)

	inv, err := st.ConsumeNodeInviteByToken(ctx, rawToken)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrInviteNotFound):
			httpError(w, "invalid join token", http.StatusUnauthorized)
		case errors.Is(err, db.ErrInviteExpired):
			httpError(w, "join invite expired", http.StatusUnauthorized)
		case errors.Is(err, db.ErrInviteRevoked):
			httpError(w, "join invite revoked", http.StatusUnauthorized)
		case errors.Is(err, db.ErrInviteExhausted):
			httpError(w, "join invite exhausted", http.StatusUnauthorized)
		default:
			httpError(w, "failed to verify join token", http.StatusInternalServerError)
		}
		return
	}

	// When the invite explicitly pins a node name, prefer inv.Name over client defaults.
	nodeName := strings.TrimSpace(inv.Name)
	if nodeName == "" {
		nodeName = strings.TrimSpace(req.Name)
	}
	if nodeName == "" {
		nodeName = nodeID
	}
	if len(nodeName) > 128 || hasControlChars(nodeName) {
		nodeName = nodeID
	}

	poolID := strings.TrimSpace(inv.PoolID)
	if poolID == "" {
		poolID = "default"
	}

	labelsJSON := strings.TrimSpace(inv.LabelsJSON)
	if labelsJSON == "" {
		labelsJSON = "{}"
	}

	runtimeSet := make(map[string]struct{})
	var invRuntimes []string
	if strings.TrimSpace(inv.RuntimesJSON) != "" {
		_ = json.Unmarshal([]byte(inv.RuntimesJSON), &invRuntimes)
		for _, rt := range invRuntimes {
			if rt = strings.ToLower(strings.TrimSpace(rt)); rt != "" {
				runtimeSet[rt] = struct{}{}
			}
		}
	}
	for k, rc := range req.Runtimes {
		name := strings.ToLower(strings.TrimSpace(k))
		if name == "" {
			name = strings.ToLower(strings.TrimSpace(rc.Kind))
		}
		if name != "" {
			runtimeSet[name] = struct{}{}
		}
	}
	runtimeList := make([]string, 0, len(runtimeSet))
	for rt := range runtimeSet {
		runtimeList = append(runtimeList, rt)
	}
	sort.Strings(runtimeList)

	runtimesJSON := "{}"
	if len(req.Runtimes) > 0 {
		if b, err := json.Marshal(req.Runtimes); err == nil {
			runtimesJSON = string(b)
		}
	} else if strings.TrimSpace(inv.RuntimesJSON) != "" {
		runtimesJSON = inv.RuntimesJSON
	}

	caps := make(map[string]interface{}, len(req.Capabilities)+2)
	for k, v := range req.Capabilities {
		caps[k] = v
	}
	caps["protocol_version"] = 2
	if len(req.Runtimes) > 0 {
		caps["runtimes"] = req.Runtimes
	}
	capsBytes, _ := json.Marshal(caps)

	featuresJSON := "[]"
	if rawFeat, ok := caps["features"]; ok && rawFeat != nil {
		if fb, err := json.Marshal(rawFeat); err == nil {
			featuresJSON = string(fb)
		}
	}

	now := time.Now().UTC()
	vcpus := capabilityInt(caps, "vcpus", "cpus")
	memMB := capabilityInt(caps, "memory_mb")
	diskMB := capabilityInt(caps, "disk_mb")

	desiredRuntimesJSON := "[]"
	if parsedDesired := parseDesiredRuntimesList(inv.RuntimesJSON); len(parsedDesired) > 0 {
		if dbBytes, err := json.Marshal(parsedDesired); err == nil {
			desiredRuntimesJSON = string(dbBytes)
		}
	}

	node := &db.WorkerNode{
		ID:                  nodeID,
		Name:                nodeName,
		PoolID:              poolID,
		Role:                "worker",
		Status:              "joining",
		UnderlayIP:          workerUnderlayIPFromRequest(caps, r),
		Arch:                strings.TrimSpace(req.Arch),
		TotalVCPUs:          vcpus,
		TotalMemMB:          memMB,
		TotalDiskMB:         diskMB,
		PhysicalVCPUs:       vcpus,
		PhysicalMemMB:       memMB,
		PhysicalDiskMB:      diskMB,
		LabelsJSON:          labelsJSON,
		CapabilitiesJSON:    string(capsBytes),
		RuntimesJSON:        runtimesJSON,
		DesiredRuntimesJSON: desiredRuntimesJSON,
		AutoProvision:       inv.AutoProvision,
		ProtocolVersion:     2,
		FeaturesJSON:        featuresJSON,
		CredentialHash:      credHash,
		WGPublicKey:         strings.TrimSpace(req.WGPublicKey),
		WGEndpoint:          strings.TrimSpace(req.WGEndpoint),
		AgentVersion:        strings.TrimSpace(req.AgentVersion),
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	if err := saveWorkerNodeForJoin(ctx, st, node); err != nil {
		refundNodeInviteConsumption(ctx, st, inv)
		httpError(w, "failed to persist worker node", http.StatusInternalServerError)
		return
	}
	if err := setWorkerCredHashForJoin(ctx, st, nodeID, credHash); err != nil {
		_ = st.DeleteWorkerNode(ctx, nodeID)
		refundNodeInviteConsumption(ctx, st, inv)
		httpError(w, "failed to persist worker credential", http.StatusInternalServerError)
		return
	}

	baseURL := s.resolveJoinControlPlaneURL(r)
	s.recordEvent("node.joined", "node:"+nodeID, nodeID, "delivered", 15, map[string]interface{}{
		"node_id":   nodeID,
		"name":      nodeName,
		"pool_id":   poolID,
		"invite_id": inv.ID,
		"arch":      node.Arch,
		"runtimes":  runtimeList,
	})
	s.broadcastNodeJoined(node, req.Runtimes, inv.ID)

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(api.NodeJoinResponse{
		NodeID:          nodeID,
		Name:            nodeName,
		PoolID:          poolID,
		Credential:      rawCred,
		ControlPlaneURL: baseURL,
		WSURL:           wsURLFromBase(baseURL),
		Runtimes:        runtimeList,
	})
}

// handleNodeRevoke serves POST /api/v1/nodes/<id>/revoke (admin-only).
func (s *Server) handleNodeRevoke(w http.ResponseWriter, r *http.Request, nodeID string) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		httpError(w, "missing node id", http.StatusBadRequest)
		return
	}

	st := s.getStore()
	if st == nil {
		httpError(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()

	if err := st.RevokeWorkerNode(ctx, nodeID); err != nil {
		if errors.Is(err, sql.ErrNoRows) || strings.Contains(strings.ToLower(err.Error()), "not found") {
			httpError(w, "worker not found", http.StatusNotFound)
			return
		}
		if !errors.Is(err, db.ErrNodeRevoked) {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	if s.workers != nil {
		if rw, ok := s.workers.Get(nodeID); ok && rw != nil {
			rw.WithStatusLock(func() {
				rw.SetStatus("revoked")
			})
			sendCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_ = s.workers.Send(sendCtx, nodeID, api.WorkerMessage{
				Version:  2,
				Type:     "worker.revoked",
				ID:       uuid.NewString(),
				WorkerID: nodeID,
			})
			cancel()
		}
		if disc, ok := any(s.workers).(interface{ Disconnect(id, reason string) bool }); ok {
			disc.Disconnect(nodeID, "worker revoked")
		} else {
			log.Printf("[computed] worker %s marked revoked; registry does not export Disconnect(id, reason)", nodeID)
		}
	}

	s.recordEvent("node.revoked", getActor(r), nodeID, "delivered", 15, map[string]interface{}{
		"node_id": nodeID,
	})
	s.broadcastClusterUpdate()
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "revoked", "node_id": nodeID})
}

func buildNodeJoinedFrame(node *db.WorkerNode, runtimes map[string]api.RuntimeCapability, inviteID ...string) ([]byte, error) {
	if node == nil {
		return nil, errors.New("node cannot be nil")
	}
	invID := ""
	if len(inviteID) > 0 {
		invID = strings.TrimSpace(inviteID[0])
	}
	safeNode := map[string]interface{}{
		"id":               node.ID,
		"name":             node.Name,
		"pool_id":          node.PoolID,
		"role":             node.Role,
		"status":           node.Status,
		"arch":             node.Arch,
		"total_vcpus":      node.TotalVCPUs,
		"total_mem_mb":     node.TotalMemMB,
		"total_disk_mb":    node.TotalDiskMB,
		"agent_version":    node.AgentVersion,
		"protocol_version": node.ProtocolVersion,
		"wg_public_key":    node.WGPublicKey,
		"wg_endpoint":      node.WGEndpoint,
		"wg_mesh_ip":       node.WGMeshIP,
	}
	payload := map[string]interface{}{
		"type":          "node.joined",
		"total_vcpus":   node.TotalVCPUs,
		"total_mem_mb":  node.TotalMemMB,
		"total_disk_mb": node.TotalDiskMB,
		"node":          safeNode,
		"runtimes":      runtimes,
	}
	if invID != "" {
		payload["invite_id"] = invID
	}
	return json.Marshal(payload)
}

// broadcastNodeJoined wakes connected WebSocket clients so they immediately
// emit a fresh cluster snapshot containing the newly joined node.
// When wsClient supports direct raw event frames, buildNodeJoinedFrame produces
// the sanitized {"type":"node.joined","invite_id":...,"total_vcpus":...,"node":{...},"runtimes":{...}} payload.
func (s *Server) broadcastNodeJoined(node *db.WorkerNode, runtimes map[string]api.RuntimeCapability, inviteID ...string) {
	frame, err := buildNodeJoinedFrame(node, runtimes, inviteID...)
	if err != nil {
		return
	}
	s.wsMu.RLock()
	for c := range s.wsClients {
		if c.eventCh != nil {
			select {
			case c.eventCh <- frame:
			default:
			}
		}
		select {
		case c.notifyCh <- struct{}{}:
		default:
		}
	}
	s.wsMu.RUnlock()
}

// handleJoinInstallScript serves GET /join/install.sh with a POSIX-compliant
// installer script that reads COMPUTE_JOIN_TOKEN strictly from the environment.
func (s *Server) handleJoinInstallScript(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	q := r.URL.Query()
	if q.Get("token") != "" || q.Get("join_token") != "" {
		w.Header().Set("Content-Type", "application/json")
		httpError(w, "do not pass join tokens in the URL; set COMPUTE_JOIN_TOKEN in the environment", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = io.WriteString(w, joinInstallScript)
}

// handleJoinUninstallScript serves GET /join/uninstall.sh with a POSIX-compliant
// rollback script that cleanly removes the unified worker home and systemd unit.
func (s *Server) handleJoinUninstallScript(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = io.WriteString(w, joinUninstallScript)
}

func (s *Server) downloadsDir() string {
	if envDir := strings.TrimSpace(os.Getenv("COMPUTE_DOWNLOADS_DIR")); envDir != "" {
		return envDir
	}
	if strings.TrimSpace(s.cfg.Server.DBPath) != "" {
		return filepath.Join(filepath.Dir(s.cfg.Server.DBPath), "downloads")
	}
	return filepath.Join(config.DefaultDataDir(), "downloads")
}

func (s *Server) candidateDownloadsDirs() []string {
	var dirs []string
	seen := make(map[string]struct{})
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		clean := filepath.Clean(d)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		dirs = append(dirs, clean)
	}
	add(s.downloadsDir())
	if dbPath := strings.TrimSpace(s.cfg.Server.DBPath); dbPath != "" {
		// When DBPath is <data_dir>/data/state.db, also check <data_dir>/downloads.
		add(filepath.Join(filepath.Dir(filepath.Dir(dbPath)), "downloads"))
	}
	add(filepath.Join(config.DefaultDataDir(), "downloads"))
	add("/opt/compute/downloads")
	return dirs
}

const (
	workerBinaryScanChunkSize   = 1 << 20 // 1 MiB
	workerBinaryScanOverlapSize = 256
)

var (
	legacyWorkerUsageMarker = []byte("usage: compute-worker run --control-plane URL")
	modernWorkerJoinMarker  = []byte("compute-worker join")
	modernWorkerAgentMarker = []byte("Compute Worker Agent")
)

func isExecutableBinaryHeader(hdr []byte) bool {
	if len(hdr) < 4 {
		return false
	}
	// ELF magic.
	if hdr[0] == 0x7f && hdr[1] == 'E' && hdr[2] == 'L' && hdr[3] == 'F' {
		return true
	}
	// Mach-O 32/64 (big- and little-endian) and universal/fat magic.
	switch [4]byte{hdr[0], hdr[1], hdr[2], hdr[3]} {
	case [4]byte{0xfe, 0xed, 0xfa, 0xce},
		[4]byte{0xce, 0xfa, 0xed, 0xfe},
		[4]byte{0xfe, 0xed, 0xfa, 0xcf},
		[4]byte{0xcf, 0xfa, 0xed, 0xfe},
		[4]byte{0xca, 0xfe, 0xba, 0xbe}:
		return true
	}
	return false
}

// isWorkerBinaryCompatibleWithJoin inspects a candidate compute-worker file
// without executing it and returns false for known-legacy ELF/Mach-O binaries
// that predate the `join` subcommand. Non-executable payloads (e.g. unit test
// fixtures) return true so callers keep existing fallback behavior.
func isWorkerBinaryCompatibleWithJoin(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	var hdr [4]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		// Files shorter than 4 bytes cannot be ELF/Mach-O binaries.
		return err == io.EOF || err == io.ErrUnexpectedEOF
	}
	if !isExecutableBinaryHeader(hdr[:]) {
		return true
	}

	buf := make([]byte, workerBinaryScanChunkSize)
	copy(buf[:4], hdr[:])
	overlap := 4
	sawLegacyUsage := false

	for {
		n, readErr := f.Read(buf[overlap:])
		total := overlap + n
		chunk := buf[:total]

		if bytes.Contains(chunk, modernWorkerJoinMarker) || bytes.Contains(chunk, modernWorkerAgentMarker) {
			return true
		}
		if bytes.Contains(chunk, legacyWorkerUsageMarker) {
			sawLegacyUsage = true
		}

		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return false
		}

		if total > workerBinaryScanOverlapSize {
			copy(buf[:workerBinaryScanOverlapSize], buf[total-workerBinaryScanOverlapSize:total])
			overlap = workerBinaryScanOverlapSize
		} else {
			overlap = total
		}
	}

	return !sawLegacyUsage
}

func findLocalWorkerBinaryFrom(exePath, legacyPath string) string {
	var candidates []string
	seen := make(map[string]struct{}, 2)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		candidates = append(candidates, clean)
	}
	// Prefer sibling compute-worker next to the running computed binary.
	if strings.TrimSpace(exePath) != "" {
		add(filepath.Join(filepath.Dir(exePath), "compute-worker"))
	}
	add(legacyPath)

	for _, p := range candidates {
		info, err := os.Stat(p)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if !isWorkerBinaryCompatibleWithJoin(p) {
			log.Printf("[computed] skipping incompatible local compute-worker binary %s (missing 'join' subcommand; rebuild or update compute-worker)", p)
			continue
		}
		return p
	}
	return ""
}

func findLocalWorkerBinary() string {
	exe, err := currentExecutablePath()
	if err != nil {
		exe = ""
	}
	return findLocalWorkerBinaryFrom(exe, localWorkerBinaryPath)
}

func resolveDownloadFileInDir(baseDir, name string) (string, bool, bool) {
	fullPath := filepath.Clean(filepath.Join(baseDir, name))
	if !strings.HasPrefix(fullPath, baseDir+string(os.PathSeparator)) {
		return "", false, false
	}
	if resolvedBase, err := filepath.EvalSymlinks(baseDir); err == nil {
		if resolvedFile, err := filepath.EvalSymlinks(fullPath); err == nil {
			if !strings.HasPrefix(resolvedFile, resolvedBase+string(os.PathSeparator)) {
				return "", true, false
			}
			fullPath = resolvedFile
		}
	}
	return fullPath, false, true
}

// handleWorkerDownloads serves GET /downloads/<filename> strictly matching the
// binary/checksum allowlist with zero path traversal.
func (s *Server) handleWorkerDownloads(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")

	rawPath := r.URL.RawPath
	if rawPath == "" {
		rawPath = r.URL.Path
	}
	if strings.Contains(rawPath, "..") || strings.Contains(rawPath, `\`) {
		httpError(w, "invalid download path", http.StatusBadRequest)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/downloads/")
	if !validDownloadFileRE.MatchString(name) {
		httpError(w, "file not allowed", http.StatusNotFound)
		return
	}

	isWorkerSum := strings.HasPrefix(name, "compute-worker-") && strings.HasSuffix(name, ".sha256")
	isWorkerBin := strings.HasPrefix(name, "compute-worker-") && !isWorkerSum

	for _, baseDir := range s.candidateDownloadsDirs() {
		fullPath, badPath, ok := resolveDownloadFileInDir(baseDir, name)
		if badPath {
			httpError(w, "invalid download path", http.StatusBadRequest)
			return
		}
		if !ok {
			continue
		}
		f, err := os.Open(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			httpError(w, "failed to read file", http.StatusInternalServerError)
			return
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			continue
		}
		if isWorkerBin && !isWorkerBinaryCompatibleWithJoin(fullPath) {
			log.Printf("[computed] skipping incompatible local compute-worker binary %s (missing 'join' subcommand; rebuild or update compute-worker)", fullPath)
			_ = f.Close()
			continue
		}
		if isWorkerSum {
			binName := strings.TrimSuffix(name, ".sha256")
			if binPath, _, binOK := resolveDownloadFileInDir(baseDir, binName); binOK {
				if binInfo, statErr := os.Stat(binPath); statErr == nil && binInfo.Mode().IsRegular() {
					if !isWorkerBinaryCompatibleWithJoin(binPath) {
						log.Printf("[computed] skipping orphaned checksum %s for incompatible compute-worker binary %s (missing 'join' subcommand; rebuild or update compute-worker)", fullPath, binPath)
						_ = f.Close()
						continue
					}
				}
			}
		}
		defer f.Close()
		if isWorkerBin || isWorkerSum {
			w.Header().Set("X-Compute-Worker-Compat", "join")
		}
		if strings.HasSuffix(name, ".sha256") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		http.ServeContent(w, r, name, info.ModTime(), f)
		return
	}

	// Fallback for native systemd control planes: serve the local installed
	// compute-worker binary (and its on-the-fly SHA-256) when OS/arch matches.
	nativeBinName := fmt.Sprintf("compute-worker-%s-%s", runtime.GOOS, runtime.GOARCH)
	if name == nativeBinName || name == nativeBinName+".sha256" {
		if binPath := findLocalWorkerBinary(); binPath != "" {
			f, err := os.Open(binPath)
			if err == nil {
				defer f.Close()
				info, statErr := f.Stat()
				if statErr == nil && info.Mode().IsRegular() {
					w.Header().Set("X-Compute-Worker-Compat", "join")
					if name == nativeBinName {
						w.Header().Set("Content-Type", "application/octet-stream")
						http.ServeContent(w, r, name, info.ModTime(), f)
						return
					}
					h := sha256.New()
					if _, copyErr := io.Copy(h, f); copyErr == nil {
						sumLine := fmt.Sprintf("%s  %s\n", hex.EncodeToString(h.Sum(nil)), nativeBinName)
						w.Header().Set("Content-Type", "text/plain; charset=utf-8")
						http.ServeContent(w, r, name, info.ModTime(), strings.NewReader(sumLine))
						return
					}
				}
			}
		}
	}

	httpError(w, "file not found", http.StatusNotFound)
}

const joinInstallScript = `#!/bin/sh
set -eu

# Compute worker connect-first installer.
# 1. Installs binary, credentials, config, and data into ONE unified directory
#    (default: /opt/compute-worker, override with --home).
# 2. Enrolls and connects securely to the control plane FIRST with zero
#    distro package-manager mutations.
# 3. Dependencies (Firecracker, QEMU, Podman, network deps, base images) are
#    installed cleanly afterwards via the control plane provisioning pipeline.
# Reads COMPUTE_JOIN_TOKEN strictly from the environment (never from URL or argv).

if [ -z "${COMPUTE_JOIN_TOKEN:-}" ]; then
  echo "error: COMPUTE_JOIN_TOKEN environment variable is required" >&2
  exit 1
fi

CONTROL_PLANE=""
POOL="default"
NODE_NAME=""
RUNTIMES="auto"
CACERT=""
PIN_SHA256=""
VERSION="latest"
GITHUB_REPO="Rashid2G/compute"
WORKER_HOME="${COMPUTE_WORKER_HOME:-/opt/compute-worker}"
HOST_CONTROL="full"
SYMLINK_BIN="/usr/local/bin/compute-worker"
SYSTEMD_UNIT="/etc/systemd/system/compute-worker.service"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --control-plane)
      CONTROL_PLANE="${2:-}"
      shift 2
      ;;
    --pool)
      POOL="${2:-}"
      shift 2
      ;;
    --name)
      NODE_NAME="${2:-}"
      shift 2
      ;;
    --runtimes)
      RUNTIMES="${2:-}"
      shift 2
      ;;
    --home)
      WORKER_HOME="${2:-}"
      shift 2
      ;;
    --host-control)
      HOST_CONTROL="${2:-}"
      shift 2
      ;;
    --cacert)
      CACERT="${2:-}"
      shift 2
      ;;
    --pin-sha256)
      PIN_SHA256="${2:-}"
      shift 2
      ;;
    --version)
      VERSION="${2:-}"
      shift 2
      ;;
    -h|--help)
      echo "Usage: COMPUTE_JOIN_TOKEN=... sh install.sh --control-plane <url> [--pool <pool>] [--name <name>] [--runtimes <csv>] [--home <dir>] [--host-control full|provision-only|off] [--cacert <path>] [--pin-sha256 <hex>] [--version <tag>]"
      exit 0
      ;;
    *)
      echo "error: unknown argument: $1" >&2
      exit 1
      ;;
  esac
done

if [ -z "$CONTROL_PLANE" ]; then
  echo "error: --control-plane is required" >&2
  exit 1
fi

CONTROL_PLANE="${CONTROL_PLANE%/}"
WORKER_HOME="${WORKER_HOME%/}"
case "$WORKER_HOME" in
  /*) ;;
  *)
    echo "error: --home must be an absolute path (got: $WORKER_HOME)" >&2
    exit 1
    ;;
esac

BIN_DIR="${WORKER_HOME}/bin"
CONFIG_DIR="${WORKER_HOME}/config"
DATA_DIR="${WORKER_HOME}/data"
INSTALL_BIN="${BIN_DIR}/compute-worker"
PREV_BIN="${BIN_DIR}/compute-worker.prev"
CREDS_FILE="${CONFIG_DIR}/credentials.json"
ENV_FILE="${CONFIG_DIR}/worker.env"
MANIFEST_FILE="${WORKER_HOME}/manifest.json"

# Detect OS and architecture.
RAW_OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$RAW_OS" in
  linux) OS="linux" ;;
  darwin) OS="darwin" ;;
  *)
    echo "error: unsupported operating system: $RAW_OS" >&2
    exit 1
    ;;
esac

RAW_ARCH="$(uname -m)"
case "$RAW_ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)
    echo "error: unsupported architecture: $RAW_ARCH" >&2
    exit 1
    ;;
esac

# Build curl CA option (strict TLS; optional custom CA bundle).
if [ -n "$CACERT" ] && [ ! -f "$CACERT" ]; then
  echo "error: CA certificate file not found: $CACERT" >&2
  exit 1
fi

case "$CONTROL_PLANE" in
  https://*|http://*) ;;
  *)
    echo "error: --control-plane must start with https:// or http://" >&2
    exit 1
    ;;
esac

compute_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    echo "error: neither sha256sum nor shasum is installed" >&2
    exit 1
  fi
}

download_file() {
  _url="$1"
  _out="$2"
  if [ -n "$CACERT" ]; then
    curl -fsSL --cacert "$CACERT" -o "$_out" "$_url"
  else
    curl -fsSL -o "$_out" "$_url"
  fi
}

download_github_file() {
  _url="$1"
  _out="$2"
  curl -fsSL -o "$_out" "$_url"
}

extract_tag_name() {
  sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1
}

resolve_github_tag() {
  if [ -n "$VERSION" ] && [ "$VERSION" != "latest" ] && [ "$VERSION" != "dev" ]; then
    case "$VERSION" in
      v*) printf '%s\n' "$VERSION" ;;
      *) printf 'v%s\n' "$VERSION" ;;
    esac
    return 0
  fi

  _tag=""
  _api_latest="https://api.github.com/repos/${GITHUB_REPO}/releases/latest"
  _api_list="https://api.github.com/repos/${GITHUB_REPO}/releases?per_page=1"
  _tag="$(curl -fsSL -H 'Accept: application/vnd.github+json' "$_api_latest" 2>/dev/null | extract_tag_name || true)"
  if [ -z "$_tag" ]; then
    _tag="$(curl -fsSL -H 'Accept: application/vnd.github+json' "$_api_list" 2>/dev/null | extract_tag_name || true)"
  fi
  printf '%s\n' "$_tag"
}

TMPDIR_JOIN="$(mktemp -d)"
trap 'rm -rf "$TMPDIR_JOIN"' EXIT INT TERM

BIN_NAME="compute-worker-${OS}-${ARCH}"
BIN_TMP="${TMPDIR_JOIN}/${BIN_NAME}"
SUM_TMP="${TMPDIR_JOIN}/${BIN_NAME}.sha256"
MIRROR_URL="${CONTROL_PLANE}/downloads/${BIN_NAME}"
HAVE_CHECKSUM=0

echo "Downloading ${BIN_NAME}..."
if download_file "$MIRROR_URL" "$BIN_TMP" 2>/dev/null; then
  if download_file "${MIRROR_URL}.sha256" "$SUM_TMP" 2>/dev/null; then
    HAVE_CHECKSUM=1
  fi
  echo "Downloaded ${BIN_NAME} from control-plane mirror."
else
  GH_TAG="$(resolve_github_tag)"
  if [ -z "$GH_TAG" ]; then
    echo "error: failed to download ${BIN_NAME} from control-plane mirror and could not resolve a GitHub release tag" >&2
    exit 1
  fi
  GH_URL="https://github.com/${GITHUB_REPO}/releases/download/${GH_TAG}/${BIN_NAME}"
  echo "Control-plane mirror unavailable; falling back to GitHub release ${GH_TAG}..."
  if ! download_github_file "$GH_URL" "$BIN_TMP"; then
    echo "error: failed to download ${BIN_NAME} from ${GH_URL}" >&2
    exit 1
  fi
  if download_github_file "${GH_URL}.sha256" "$SUM_TMP" 2>/dev/null; then
    HAVE_CHECKSUM=1
  else
    echo "warning: SHA-256 checksum file not published for ${GH_TAG}/${BIN_NAME}; skipping release checksum check." >&2
  fi
  echo "Downloaded ${BIN_NAME} from GitHub Releases (${GH_TAG})."
fi

ACTUAL_SHA="$(compute_sha256 "$BIN_TMP" | tr '[:upper:]' '[:lower:]')"
if [ "$HAVE_CHECKSUM" -eq 1 ]; then
  EXPECTED_SHA="$(awk 'NR==1 {print $1}' "$SUM_TMP" | tr '[:upper:]' '[:lower:]')"
  if [ -z "$EXPECTED_SHA" ] || [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
    echo "error: SHA-256 checksum verification failed (expected ${EXPECTED_SHA}, got ${ACTUAL_SHA})" >&2
    exit 1
  fi
fi

if [ -n "$PIN_SHA256" ]; then
  NORM_PIN="$(printf '%s' "$PIN_SHA256" | tr '[:upper:]' '[:lower:]')"
  if [ "$ACTUAL_SHA" != "$NORM_PIN" ]; then
    echo "error: SHA-256 does not match --pin-sha256 (expected ${NORM_PIN}, got ${ACTUAL_SHA})" >&2
    exit 1
  fi
fi

# Prepare unified worker home directory.
FRESH_HOME=0
if [ ! -d "$WORKER_HOME" ]; then
  FRESH_HOME=1
fi
mkdir -p "$BIN_DIR" "$CONFIG_DIR" "$DATA_DIR"
chmod 0700 "$CONFIG_DIR"

# Preserve previous binary for instant binary rollback if upgrading.
HAD_PREV_BIN=0
if [ -f "$INSTALL_BIN" ]; then
  cp -f "$INSTALL_BIN" "$PREV_BIN" || true
  if [ -f "$PREV_BIN" ]; then
    HAD_PREV_BIN=1
  fi
fi
install -m 0755 "$BIN_TMP" "$INSTALL_BIN"
mkdir -p "$(dirname "$SYMLINK_BIN")"
ln -sfn "$INSTALL_BIN" "$SYMLINK_BIN"
echo "Installed ${INSTALL_BIN} (sha256 ${ACTUAL_SHA}) into unified home ${WORKER_HOME}."

# Best-effort install of compute-agent alongside compute-worker so QEMU guests
# receive the vsock guest agent automatically via cloud-init seed ISO.
AGENT_BIN_NAME="compute-agent-${OS}-${ARCH}"
AGENT_TMP="${TMPDIR_JOIN}/${AGENT_BIN_NAME}"
AGENT_MIRROR_URL="${CONTROL_PLANE}/downloads/${AGENT_BIN_NAME}"
if download_file "$AGENT_MIRROR_URL" "$AGENT_TMP" 2>/dev/null; then
  install -m 0755 "$AGENT_TMP" "${BIN_DIR}/compute-agent"
  echo "Installed ${BIN_DIR}/compute-agent from control-plane mirror."
else
  AGENT_GH_TAG="${GH_TAG:-$(resolve_github_tag)}"
  if [ -n "$AGENT_GH_TAG" ]; then
    AGENT_GH_URL="https://github.com/${GITHUB_REPO}/releases/download/${AGENT_GH_TAG}/${AGENT_BIN_NAME}"
    if download_github_file "$AGENT_GH_URL" "$AGENT_TMP" 2>/dev/null; then
      install -m 0755 "$AGENT_TMP" "${BIN_DIR}/compute-agent"
      echo "Installed ${BIN_DIR}/compute-agent from GitHub Releases (${AGENT_GH_TAG})."
    fi
  fi
fi

rollback_install() {
  if [ "$FRESH_HOME" -eq 1 ]; then
    if [ -n "$WORKER_HOME" ] && [ "$WORKER_HOME" != "/" ]; then
      rm -rf "$WORKER_HOME"
    fi
    rm -f "$SYMLINK_BIN"
  elif [ "$HAD_PREV_BIN" -eq 1 ] && [ -f "$PREV_BIN" ]; then
    mv -f "$PREV_BIN" "$INSTALL_BIN"
    ln -sfn "$INSTALL_BIN" "$SYMLINK_BIN"
  fi
}

# Verify the downloaded binary supports the 'join' subcommand before enrolling.
HELP_OUT="$("$INSTALL_BIN" help 2>&1 || true)"
case "$HELP_OUT" in
  *"usage: compute-worker run"*)
    echo "error: downloaded compute-worker binary (from control-plane mirror or GitHub release) is outdated and lacks the 'join' subcommand." >&2
    echo "error: update compute-worker on the control plane or pass --version <tag>." >&2
    rollback_install
    exit 1
    ;;
  *join*)
    ;;
  *)
    echo "error: downloaded compute-worker binary (from control-plane mirror or GitHub release) does not support the 'join' subcommand." >&2
    echo "error: update compute-worker on the control plane or pass --version <tag>." >&2
    rollback_install
    exit 1
    ;;
esac

# Register node with control plane using COMPUTE_JOIN_TOKEN from environment.
set -- join --home "$WORKER_HOME" --control-plane "$CONTROL_PLANE" --pool "$POOL" --creds-file "$CREDS_FILE"
if [ -n "$NODE_NAME" ]; then
  set -- "$@" --name "$NODE_NAME"
fi
if [ -n "$RUNTIMES" ]; then
  set -- "$@" --runtimes "$RUNTIMES"
fi
if [ -n "$CACERT" ]; then
  set -- "$@" --cacert "$CACERT"
fi

if ! COMPUTE_JOIN_TOKEN="$COMPUTE_JOIN_TOKEN" "$INSTALL_BIN" "$@"; then
  rollback_install
  exit 1
fi

# Write unified worker environment file (mode 0600).
(
  umask 077
  : >"$ENV_FILE"
  printf '# Managed by compute worker installer (home: %s).\n' "$WORKER_HOME" >>"$ENV_FILE"
  printf 'COMPUTE_WORKER_HOME=%s\n' "$WORKER_HOME" >>"$ENV_FILE"
  printf 'COMPUTE_WORKER_HOST_CONTROL=%s\n' "$HOST_CONTROL" >>"$ENV_FILE"
  if [ -n "$CACERT" ]; then
    printf 'COMPUTE_CA_CERT=%s\n' "$CACERT" >>"$ENV_FILE"
  fi
  if [ -n "$RUNTIMES" ] && [ "$RUNTIMES" != "auto" ]; then
    printf 'COMPUTE_RUNTIMES=%s\n' "$RUNTIMES" >>"$ENV_FILE"
  fi
)
chmod 0600 "$ENV_FILE"

# Record install manifest for clean inspection and rollback.
cat >"$MANIFEST_FILE" <<EOF
{
  "schema_version": 1,
  "home_dir": "${WORKER_HOME}",
  "binary_path": "${INSTALL_BIN}",
  "binary_sha256": "${ACTUAL_SHA}",
  "control_plane_url": "${CONTROL_PLANE}",
  "pool_id": "${POOL}",
  "systemd_unit": "${SYSTEMD_UNIT}",
  "symlink_path": "${SYMLINK_BIN}"
}
EOF

EXEC_ARGS="run --home ${WORKER_HOME} --creds-file ${CREDS_FILE}"

# Install and enable systemd unit when systemd is available.
if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  cat >"$SYSTEMD_UNIT" <<EOF
[Unit]
Description=Compute Worker Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${DATA_DIR}
EnvironmentFile=-${ENV_FILE}
ExecStart=${INSTALL_BIN} ${EXEC_ARGS}
Restart=always
RestartSec=5
KillMode=process
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable --now compute-worker.service
  sleep 1
  if systemctl is-active --quiet compute-worker.service; then
    echo "compute-worker is connected and running from ${WORKER_HOME}."
    echo "Install host runtimes/dependencies anytime from the control plane UI or CLI: compute node setup <node> --runtimes firecracker,qemu,podman --base-images --wait"
    echo "Roll back anytime with: sudo ${INSTALL_BIN} uninstall --yes"
  else
    echo "warning: compute-worker service failed to become active." >&2
    echo "Inspect logs with: journalctl -u compute-worker -n 40 --no-pager" >&2
    systemctl status compute-worker.service --no-pager >&2 || true
    exit 1
  fi
else
  echo "note: systemd not detected; start agent manually with: ${INSTALL_BIN} ${EXEC_ARGS}"
fi
`

const joinUninstallScript = `#!/bin/sh
set -eu

# Compute worker clean rollback / uninstall script.
WORKER_HOME="${COMPUTE_WORKER_HOME:-/opt/compute-worker}"
KEEP_DATA=0
PURGE_LEGACY=0
YES=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --home)
      WORKER_HOME="${2:-}"
      shift 2
      ;;
    --keep-data)
      KEEP_DATA=1
      shift
      ;;
    --purge-legacy)
      PURGE_LEGACY=1
      shift
      ;;
    --yes|-y)
      YES=1
      shift
      ;;
    -h|--help)
      echo "Usage: sh uninstall.sh [--home /opt/compute-worker] [--keep-data] [--purge-legacy] [--yes]"
      exit 0
      ;;
    *)
      echo "error: unknown argument: $1" >&2
      exit 1
      ;;
  esac
done

WORKER_HOME="${WORKER_HOME%/}"
if [ -x "${WORKER_HOME}/bin/compute-worker" ]; then
  set -- uninstall --home "$WORKER_HOME"
  [ "$KEEP_DATA" -eq 1 ] && set -- "$@" --keep-data
  [ "$PURGE_LEGACY" -eq 1 ] && set -- "$@" --purge-legacy
  [ "$YES" -eq 1 ] && set -- "$@" --yes
  exec "${WORKER_HOME}/bin/compute-worker" "$@"
fi

if [ "$YES" -ne 1 ]; then
  echo "Refusing to uninstall without --yes (target home: ${WORKER_HOME})." >&2
  exit 2
fi

if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  systemctl disable --now compute-worker.service >/dev/null 2>&1 || true
fi
if [ -f /etc/systemd/system/compute-worker.service ]; then
  rm -f /etc/systemd/system/compute-worker.service
  if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
    systemctl daemon-reload || true
  fi
fi
if [ -L /usr/local/bin/compute-worker ]; then
  rm -f /usr/local/bin/compute-worker
fi
if [ -d "$WORKER_HOME" ]; then
  if [ "$KEEP_DATA" -eq 1 ]; then
    rm -rf "${WORKER_HOME}/bin" "${WORKER_HOME}/config" "${WORKER_HOME}/manifest.json"
  else
    rm -rf "$WORKER_HOME"
  fi
fi
if [ "$PURGE_LEGACY" -eq 1 ]; then
  rm -rf /etc/compute-worker
  [ "$KEEP_DATA" -eq 1 ] || rm -rf /var/lib/compute-worker
fi
echo "Uninstalled Compute Worker from ${WORKER_HOME}."
`
