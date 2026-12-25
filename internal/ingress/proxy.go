package ingress

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// AnnotationServeToken stores an optional per-route shared token enforced when AuthMode == "token".
	AnnotationServeToken = "compute.io/serve-token"

	// HeaderServeToken is the HTTP header carrying a per-route serve token.
	HeaderServeToken = "X-Compute-Serve-Token"

	defaultDialTimeout = 5 * time.Second
)

// DialContextFunc dials a backend target address (for example, over a nodelink Tunnel stream
// or directly to a sandbox's OverlayIP:TargetPort).
type DialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// TokenValidator verifies whether r is authorized for route when route.Spec.AuthMode == "token".
type TokenValidator func(ctx context.Context, route *model.IngressRoute, r *http.Request) bool

// ProxyConfig configures the watch-driven L7 HTTP/WebSocket reverse proxy.
type ProxyConfig struct {
	Store          *store.Store
	DialContext    DialContextFunc
	DialTimeout    time.Duration
	TokenValidator TokenValidator
	Logger         *slog.Logger
}

// Proxy is a watch-driven L7 HTTP/WebSocket reverse proxy that watches IngressRoute
// and Sandbox objects in store.Store and routes requests by Host header and PathPrefix.
type Proxy struct {
	store          *store.Store
	dialContext    DialContextFunc
	tokenValidator TokenValidator
	logger         *slog.Logger
	transport      *http.Transport

	mu        sync.RWMutex
	routes    map[string]model.IngressRoute
	sandboxes map[string]model.Sandbox
	started   bool
}

// NewProxy constructs a Proxy from cfg.
func NewProxy(cfg ProxyConfig) *Proxy {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	dialFn := cfg.DialContext
	if dialFn == nil {
		dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
		dialFn = dialer.DialContext
	}
	validator := cfg.TokenValidator
	if validator == nil {
		validator = defaultTokenValidator
	}
	tr := &http.Transport{
		DialContext:           dialFn,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &Proxy{
		store:          cfg.Store,
		dialContext:    dialFn,
		tokenValidator: validator,
		logger:         logger,
		transport:      tr,
		routes:         make(map[string]model.IngressRoute),
		sandboxes:      make(map[string]model.Sandbox),
	}
}

// Start loads the initial IngressRoute and Sandbox snapshots from store.Store
// and launches background watch loops that keep the routing table in sync until ctx is canceled.
func (p *Proxy) Start(ctx context.Context) error {
	if p.store == nil {
		return errors.New("ingress: proxy store is nil")
	}
	routeRV, err := p.syncRoutesSnapshot(ctx)
	if err != nil {
		return err
	}
	sbxRV, err := p.syncSandboxesSnapshot(ctx)
	if err != nil {
		return err
	}

	routeCh, err := p.store.Watch(ctx, store.WatchFilter{Kind: model.KindIngressRoute}, routeRV)
	if err != nil {
		return err
	}
	sbxCh, err := p.store.Watch(ctx, store.WatchFilter{Kind: model.KindSandbox}, sbxRV)
	if err != nil {
		return err
	}

	p.mu.Lock()
	p.started = true
	p.mu.Unlock()

	go p.watchRoutes(ctx, routeCh)
	go p.watchSandboxes(ctx, sbxCh)
	return nil
}

func (p *Proxy) syncRoutesSnapshot(ctx context.Context) (int64, error) {
	items, rv, err := store.ListTyped[model.IngressRoute](ctx, p.store, model.KindIngressRoute, store.ListFilter{IncludeDeleting: false})
	if err != nil {
		return 0, err
	}
	next := make(map[string]model.IngressRoute, len(items))
	for _, r := range items {
		next[r.ID] = r
	}
	p.mu.Lock()
	p.routes = next
	p.mu.Unlock()
	return rv, nil
}

func (p *Proxy) syncSandboxesSnapshot(ctx context.Context) (int64, error) {
	items, rv, err := store.ListTyped[model.Sandbox](ctx, p.store, model.KindSandbox, store.ListFilter{IncludeDeleting: false})
	if err != nil {
		return 0, err
	}
	next := make(map[string]model.Sandbox, len(items))
	for _, s := range items {
		next[s.ID] = s
	}
	p.mu.Lock()
	p.sandboxes = next
	p.mu.Unlock()
	return rv, nil
}

func (p *Proxy) watchRoutes(ctx context.Context, ch <-chan model.WatchEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok || ev.Type == store.WatchEventClosed {
				if ctx.Err() != nil {
					return
				}
				rv, err := p.syncRoutesSnapshot(ctx)
				if err != nil {
					p.logger.Warn("ingress proxy route resync failed", slog.String("error", err.Error()))
					if !sleepCtx(ctx, 250*time.Millisecond) {
						return
					}
					continue
				}
				nextCh, err := p.store.Watch(ctx, store.WatchFilter{Kind: model.KindIngressRoute}, rv)
				if err != nil {
					p.logger.Warn("ingress proxy route rewatch failed", slog.String("error", err.Error()))
					if !sleepCtx(ctx, 250*time.Millisecond) {
						return
					}
					continue
				}
				ch = nextCh
				continue
			}
			p.applyRouteEvent(ev)
		}
	}
}

func (p *Proxy) applyRouteEvent(ev model.WatchEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch ev.Type {
	case model.WatchEventDeleted:
		delete(p.routes, ev.ObjectID)
	case model.WatchEventAdded, model.WatchEventModified:
		var r model.IngressRoute
		if err := json.Unmarshal(ev.Object, &r); err != nil {
			p.logger.Warn("ingress proxy invalid route event", slog.String("object_id", ev.ObjectID), slog.String("error", err.Error()))
			return
		}
		if r.IsDeleting() {
			delete(p.routes, r.ID)
			return
		}
		p.routes[r.ID] = r
	}
}

func (p *Proxy) watchSandboxes(ctx context.Context, ch <-chan model.WatchEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok || ev.Type == store.WatchEventClosed {
				if ctx.Err() != nil {
					return
				}
				rv, err := p.syncSandboxesSnapshot(ctx)
				if err != nil {
					p.logger.Warn("ingress proxy sandbox resync failed", slog.String("error", err.Error()))
					if !sleepCtx(ctx, 250*time.Millisecond) {
						return
					}
					continue
				}
				nextCh, err := p.store.Watch(ctx, store.WatchFilter{Kind: model.KindSandbox}, rv)
				if err != nil {
					p.logger.Warn("ingress proxy sandbox rewatch failed", slog.String("error", err.Error()))
					if !sleepCtx(ctx, 250*time.Millisecond) {
						return
					}
					continue
				}
				ch = nextCh
				continue
			}
			p.applySandboxEvent(ev)
		}
	}
}

func (p *Proxy) applySandboxEvent(ev model.WatchEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch ev.Type {
	case model.WatchEventDeleted:
		delete(p.sandboxes, ev.ObjectID)
	case model.WatchEventAdded, model.WatchEventModified:
		var s model.Sandbox
		if err := json.Unmarshal(ev.Object, &s); err != nil {
			p.logger.Warn("ingress proxy invalid sandbox event", slog.String("object_id", ev.ObjectID), slog.String("error", err.Error()))
			return
		}
		if s.IsDeleting() {
			delete(p.sandboxes, s.ID)
			return
		}
		p.sandboxes[s.ID] = s
	}
}

// RouteCount returns the number of active IngressRoutes in the proxy table.
func (p *Proxy) RouteCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.routes)
}

// Resolve matches host and path against active IngressRoutes (longest PathPrefix wins)
// and resolves the target Sandbox OverlayIP:TargetPort address.
func (p *Proxy) Resolve(host, path string) (route model.IngressRoute, targetAddr string, routeFound bool) {
	normHost := normalizeHost(host)
	if normHost == "" {
		return model.IngressRoute{}, "", false
	}

	p.mu.RLock()
	defer p.mu.RUnlock()

	var best model.IngressRoute
	bestPrefixLen := -1
	for _, r := range p.routes {
		if r.IsDeleting() {
			continue
		}
		if normalizeHost(r.Spec.Hostname) != normHost {
			continue
		}
		prefix := r.Spec.PathPrefix
		if prefix != "" && !strings.HasPrefix(path, prefix) {
			continue
		}
		plen := len(prefix)
		if plen > bestPrefixLen || (plen == bestPrefixLen && r.ID < best.ID) {
			best = r
			bestPrefixLen = plen
			routeFound = true
		}
	}
	if !routeFound {
		return model.IngressRoute{}, "", false
	}

	sbx, ok := p.sandboxes[best.Spec.SandboxID]
	if !ok || sbx.IsDeleting() {
		return best, "", true
	}
	ip := strings.TrimSpace(sbx.Status.Endpoints.OverlayIP)
	if ip == "" || best.Spec.TargetPort <= 0 || best.Spec.TargetPort > 65535 {
		return best, "", true
	}
	return best, net.JoinHostPort(ip, strconv.Itoa(best.Spec.TargetPort)), true
}

// ServeHTTP handles incoming HTTP and WebSocket upgrade requests.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route, targetAddr, found := p.Resolve(r.Host, r.URL.Path)
	if !found {
		http.Error(w, "ingress route not found", http.StatusNotFound)
		return
	}

	if strings.EqualFold(strings.TrimSpace(route.Spec.AuthMode), "token") {
		if !p.tokenValidator(r.Context(), &route, r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	if targetAddr == "" {
		http.Error(w, "upstream sandbox unavailable", http.StatusBadGateway)
		return
	}

	if isWebSocketUpgrade(r) {
		p.serveWebSocket(w, r, targetAddr)
		return
	}

	targetURL := &url.URL{
		Scheme: "http",
		Host:   targetAddr,
	}
	rp := &httputil.ReverseProxy{
		Transport: p.transport,
		Director: func(req *http.Request) {
			origHost := req.Host
			req.URL.Scheme = targetURL.Scheme
			req.URL.Host = targetURL.Host
			req.Header.Set("X-Forwarded-Host", origHost)
			if req.Header.Get("X-Forwarded-Proto") == "" {
				if req.TLS != nil {
					req.Header.Set("X-Forwarded-Proto", "https")
				} else {
					req.Header.Set("X-Forwarded-Proto", "http")
				}
			}
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, err error) {
			p.logger.Warn("ingress upstream error",
				slog.String("route_id", route.ID),
				slog.String("target", targetAddr),
				slog.String("error", err.Error()),
			)
			http.Error(rw, "bad gateway", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

func (p *Proxy) serveWebSocket(w http.ResponseWriter, r *http.Request, targetAddr string) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket hijack unsupported", http.StatusInternalServerError)
		return
	}

	upstream, err := p.dialContext(r.Context(), "tcp", targetAddr)
	if err != nil {
		p.logger.Warn("ingress websocket dial failed", slog.String("target", targetAddr), slog.String("error", err.Error()))
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	defer func() { _ = upstream.Close() }()

	clientConn, clientRW, err := hj.Hijack()
	if err != nil {
		p.logger.Warn("ingress websocket hijack failed", slog.String("error", err.Error()))
		http.Error(w, "hijack failed", http.StatusInternalServerError)
		return
	}
	defer func() { _ = clientConn.Close() }()

	if err := r.Write(upstream); err != nil {
		return
	}

	errCh := make(chan error, 2)
	go func() {
		_, cpErr := io.Copy(upstream, clientRW)
		errCh <- cpErr
	}()
	go func() {
		_, cpErr := io.Copy(clientConn, upstream)
		errCh <- cpErr
	}()
	<-errCh
}

func isWebSocketUpgrade(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, token := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			return true
		}
	}
	return false
}

func defaultTokenValidator(_ context.Context, route *model.IngressRoute, r *http.Request) bool {
	expected := ""
	if route.Annotations != nil {
		expected = strings.TrimSpace(route.Annotations[AnnotationServeToken])
	}
	if expected == "" {
		return false
	}

	var presented string
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		presented = strings.TrimSpace(auth[7:])
	} else if hdr := strings.TrimSpace(r.Header.Get(HeaderServeToken)); hdr != "" {
		presented = hdr
	} else if q := strings.TrimSpace(r.URL.Query().Get("token")); q != "" {
		presented = q
	}
	if presented == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1
}

func normalizeHost(host string) string {
	h := strings.TrimSpace(host)
	if h == "" {
		return ""
	}
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		h = parsedHost
	}
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	return h
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
