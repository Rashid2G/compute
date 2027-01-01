package ingress

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestProxyWatchDynamicRoutingAuthAndWebSocket(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Spin up two mock upstream HTTP servers representing two sandbox ports.
	backendA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isWebSocketUpgrade(r) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = rw.Flush()
			line, _ := rw.ReadString('\n')
			_, _ = rw.WriteString("echo:" + line)
			_ = rw.Flush()
			return
		}
		_, _ = fmt.Fprintf(w, "backend-a:%s", r.URL.Path)
	}))
	defer backendA.Close()

	backendB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "backend-b:%s", r.URL.Path)
	}))
	defer backendB.Close()

	addrMap := map[string]string{
		"10.10.0.2:8080": strings.TrimPrefix(backendA.URL, "http://"),
		"10.10.0.2:9090": strings.TrimPrefix(backendB.URL, "http://"),
	}
	var addrMu sync.RWMutex
	proxy := NewProxy(ProxyConfig{
		Store: st,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			addrMu.RLock()
			mapped, ok := addrMap[addr]
			addrMu.RUnlock()
			if !ok {
				return nil, fmt.Errorf("no backend for %s", addr)
			}
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, mapped)
		},
	})
	if err := proxy.Start(ctx); err != nil {
		t.Fatalf("proxy.Start: %v", err)
	}

	edge := httptest.NewServer(proxy)
	defer edge.Close()

	doReq := func(host, path string, headers map[string]string) (int, string) {
		req, _ := http.NewRequest(http.MethodGet, edge.URL+path, nil)
		req.Host = host
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %s%s: %v", host, path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b)
	}

	// No routes yet -> 404.
	if code, _ := doReq("app.example.test", "/", nil); code != http.StatusNotFound {
		t.Fatalf("expected 404 with no routes, got %d", code)
	}

	// Create sandbox WITHOUT OverlayIP yet.
	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "web", TenantID: "tnt_1"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu:24.04",
		},
	}
	if err := st.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	// Create IngressRoute targeting sbx port 8080.
	route := &model.IngressRoute{
		ObjectMeta: model.ObjectMeta{Name: "web-root", TenantID: "tnt_1"},
		Spec: model.IngressRouteSpec{
			SandboxID:  sbx.ID,
			Hostname:   "app.example.test",
			PathPrefix: "/",
			TargetPort: 8080,
		},
		Status: model.IngressRouteStatus{Phase: "Active"},
	}
	if err := st.Create(ctx, model.KindIngressRoute, route); err != nil {
		t.Fatalf("create route: %v", err)
	}

	waitUntil(t, 2*time.Second, func() bool {
		_, _, ok := proxy.Resolve("app.example.test", "/")
		return ok
	}, "route added to proxy")

	// Missing OverlayIP -> 502.
	if code, _ := doReq("app.example.test", "/hello", nil); code != http.StatusBadGateway {
		t.Fatalf("expected 502 without OverlayIP, got %d", code)
	}

	// Update sandbox status with OverlayIP.
	sbx.Status.Endpoints.OverlayIP = "10.10.0.2"
	if _, err := st.UpdateStatus(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, sbx.Status, "Running"); err != nil {
		t.Fatalf("update sandbox status: %v", err)
	}

	waitUntil(t, 2*time.Second, func() bool {
		_, addr, ok := proxy.Resolve("app.example.test", "/hello")
		return ok && addr == "10.10.0.2:8080"
	}, "sandbox overlay IP observed by proxy")

	if code, body := doReq("app.example.test", "/hello", nil); code != http.StatusOK || body != "backend-a:/hello" {
		t.Fatalf("expected 200 backend-a:/hello, got %d %q", code, body)
	}

	// Add more specific PathPrefix route to backend B with token auth.
	apiRoute := &model.IngressRoute{
		ObjectMeta: model.ObjectMeta{
			Name:        "web-api",
			TenantID:    "tnt_1",
			Annotations: map[string]string{AnnotationServeToken: "secret-tok-123"},
		},
		Spec: model.IngressRouteSpec{
			SandboxID:  sbx.ID,
			Hostname:   "app.example.test",
			PathPrefix: "/api",
			TargetPort: 9090,
			AuthMode:   "token",
		},
		Status: model.IngressRouteStatus{Phase: "Active"},
	}
	if err := st.Create(ctx, model.KindIngressRoute, apiRoute); err != nil {
		t.Fatalf("create api route: %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		_, addr, ok := proxy.Resolve("app.example.test", "/api/v1")
		return ok && addr == "10.10.0.2:9090"
	}, "api route observed by proxy")

	// Unauthorized without token.
	if code, _ := doReq("app.example.test", "/api/v1", nil); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", code)
	}
	// Authorized with Bearer token.
	if code, body := doReq("app.example.test", "/api/v1", map[string]string{"Authorization": "Bearer secret-tok-123"}); code != http.StatusOK || body != "backend-b:/api/v1" {
		t.Fatalf("expected 200 backend-b:/api/v1, got %d %q", code, body)
	}

	// WebSocket upgrade proxying through injectable DialContext.
	edgeAddr := strings.TrimPrefix(edge.URL, "http://")
	conn, err := net.DialTimeout("tcp", edgeAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial edge for ws: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: app.example.test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 websocket upgrade, got %q err=%v", statusLine, err)
	}
	// Drain headers until blank line.
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" {
			break
		}
	}
	_, _ = io.WriteString(conn, "ping\n")
	echo, err := br.ReadString('\n')
	if err != nil || echo != "echo:ping\n" {
		t.Fatalf("expected websocket echo:ping, got %q err=%v", echo, err)
	}

	// Delete root route -> 404 dynamically.
	if _, err := st.Delete(ctx, model.KindIngressRoute, route.ID); err != nil {
		t.Fatalf("delete route: %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		_, _, ok := proxy.Resolve("app.example.test", "/hello")
		return !ok
	}, "deleted route removed from proxy")
	if code, _ := doReq("app.example.test", "/hello", nil); code != http.StatusNotFound {
		t.Fatalf("expected 404 after route delete, got %d", code)
	}
}

func TestEdgeDNSResolutionUDPAndTCP(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dnsSrv := NewEdgeDNS(EdgeDNSConfig{
		Store:       st,
		BaseDomains: []string{"compute.local"},
		IngressIP:   net.ParseIP("192.0.2.10"),
		TTL:         10,
	})
	if err := dnsSrv.Start(ctx); err != nil {
		t.Fatalf("dnsSrv.Start: %v", err)
	}

	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	go func() { _ = dnsSrv.ServeUDP(udpConn) }()

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	go func() { _ = dnsSrv.ServeTCP(tcpLn) }()
	defer dnsSrv.Shutdown()

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "my-box", TenantID: "alice"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimePodman,
			ImageRef:     "alpine:latest",
		},
		Status: model.SandboxStatus{
			Endpoints: model.SandboxEndpoints{OverlayIP: "10.20.0.5"},
		},
	}
	if err := st.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		ips, ok := dnsSrv.ResolveA("my-box.alice.compute.local")
		return ok && len(ips) == 1 && ips[0].String() == "10.20.0.5"
	}, "sandbox A record visible in EdgeDNS")

	// UDP query for apex & api -> 192.0.2.10.
	for _, qname := range []string{"compute.local.", "api.compute.local.", "gui.compute.local.", "www.compute.local."} {
		resp := queryUDP(t, udpConn.LocalAddr().String(), qname, dnsmessage.TypeA)
		assertARecord(t, resp, "192.0.2.10")
	}

	// UDP query for sandbox -> 10.20.0.5.
	resp := queryUDP(t, udpConn.LocalAddr().String(), "my-box.alice.compute.local.", dnsmessage.TypeA)
	assertARecord(t, resp, "10.20.0.5")

	// TCP query for sandbox -> 10.20.0.5.
	respTCP := queryTCP(t, tcpLn.Addr().String(), "my-box.alice.compute.local.", dnsmessage.TypeA)
	assertARecord(t, respTCP, "10.20.0.5")

	// AAAA query returns NODATA (RCodeSuccess, 0 answers).
	respAAAA := queryUDP(t, udpConn.LocalAddr().String(), "my-box.alice.compute.local.", dnsmessage.TypeAAAA)
	if respAAAA.RCode != dnsmessage.RCodeSuccess || len(respAAAA.Answers) != 0 {
		t.Fatalf("expected NODATA for AAAA, got rcode=%v answers=%d", respAAAA.RCode, len(respAAAA.Answers))
	}

	// Unknown name inside zone returns NXDOMAIN.
	respNX := queryUDP(t, udpConn.LocalAddr().String(), "missing.alice.compute.local.", dnsmessage.TypeA)
	if respNX.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("expected NXDOMAIN, got %v", respNX.RCode)
	}
}

func buildDNSQuery(t *testing.T, name string, qtype dnsmessage.Type) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 42, RecursionDesired: true})
	_ = b.StartQuestions()
	n, err := dnsmessage.NewName(name)
	if err != nil {
		t.Fatalf("NewName(%s): %v", name, err)
	}
	_ = b.Question(dnsmessage.Question{Name: n, Type: qtype, Class: dnsmessage.ClassINET})
	raw, err := b.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return raw
}

func queryUDP(t *testing.T, addr, name string, qtype dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	c, err := net.DialTimeout("udp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write(buildDNSQuery(t, name, qtype)); err != nil {
		t.Fatalf("write udp: %v", err)
	}
	buf := make([]byte, 512)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("read udp: %v", err)
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(buf[:n]); err != nil {
		t.Fatalf("unpack udp: %v", err)
	}
	return msg
}

func queryTCP(t *testing.T, addr, name string, qtype dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	q := buildDNSQuery(t, name, qtype)
	pkt := append([]byte{byte(len(q) >> 8), byte(len(q))}, q...)
	if _, err := c.Write(pkt); err != nil {
		t.Fatalf("write tcp: %v", err)
	}
	var lenBuf [2]byte
	if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
		t.Fatalf("read tcp len: %v", err)
	}
	rlen := int(lenBuf[0])<<8 | int(lenBuf[1])
	buf := make([]byte, rlen)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatalf("read tcp body: %v", err)
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(buf); err != nil {
		t.Fatalf("unpack tcp: %v", err)
	}
	return msg
}

func assertARecord(t *testing.T, msg dnsmessage.Message, wantIP string) {
	t.Helper()
	if msg.RCode != dnsmessage.RCodeSuccess {
		t.Fatalf("expected NOERROR, got %v", msg.RCode)
	}
	if len(msg.Answers) != 1 {
		t.Fatalf("expected 1 answer, got %d", len(msg.Answers))
	}
	a, ok := msg.Answers[0].Body.(*dnsmessage.AResource)
	if !ok {
		t.Fatalf("expected AResource, got %T", msg.Answers[0].Body)
	}
	got := net.IP(a.A[:]).String()
	if got != wantIP {
		t.Fatalf("expected IP %s, got %s", wantIP, got)
	}
}

type fakeTSRunner struct {
	mu           sync.Mutex
	serveJSON    string
	statusJSON   string
	commands     [][]string
	lookPathErr  error
	runCustomErr error
}

func (f *fakeTSRunner) LookPath(string) (string, error) {
	if f.lookPathErr != nil {
		return "", f.lookPathErr
	}
	return "/usr/bin/tailscale", nil
}

func (f *fakeTSRunner) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]string(nil), args...)
	f.commands = append(f.commands, cp)
	if f.runCustomErr != nil {
		return nil, f.runCustomErr
	}
	joined := strings.Join(args, " ")
	switch joined {
	case "status --json":
		return []byte(f.statusJSON), nil
	case "serve status --json":
		return []byte(f.serveJSON), nil
	default:
		if strings.HasPrefix(joined, "serve --bg") {
			f.serveJSON = `{"Web":{"box.tail.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:18080"}}}}}`
		} else if strings.Contains(joined, "off") {
			f.serveJSON = `{}`
		}
		return []byte("{}"), nil
	}
}

func TestTailscaleManagerSyncEnableIdempotentDisableAndConflict(t *testing.T) {
	runner := &fakeTSRunner{
		statusJSON: `{"BackendState":"Running","Self":{"DNSName":"box.tail.ts.net."}}`,
		serveJSON:  `{}`,
	}
	mgr := NewTailscaleManager(runner, "127.0.0.1:18080", false, 443)
	ctx := context.Background()

	route := model.IngressRoute{
		ObjectMeta: model.ObjectMeta{ID: "ing_1", Name: "ts-route"},
		Spec:       model.IngressRouteSpec{SandboxID: "sbx_1", Hostname: "a.test", TargetPort: 8080, TailscaleServe: true},
	}

	// Enable serve when a route requests TailscaleServe.
	st, err := mgr.Sync(ctx, []model.IngressRoute{route})
	if err != nil {
		t.Fatalf("Sync enable: %v", err)
	}
	if !st.Active || st.URL != "https://box.tail.ts.net" {
		t.Fatalf("unexpected enabled state: %+v", st)
	}

	// Idempotent second sync should not invoke serve --bg again.
	before := len(runner.commands)
	st, err = mgr.Sync(ctx, []model.IngressRoute{route})
	if err != nil || !st.Active {
		t.Fatalf("Sync idempotent: st=%+v err=%v", st, err)
	}
	for _, cmd := range runner.commands[before:] {
		if strings.HasPrefix(strings.Join(cmd, " "), "serve --bg") {
			t.Fatalf("unexpected redundant serve enable: %v", cmd)
		}
	}

	// Disable serve when no routes request TailscaleServe.
	st, err = mgr.Sync(ctx, nil)
	if err != nil {
		t.Fatalf("Sync disable: %v", err)
	}
	if st.Active || st.URL != "" {
		t.Fatalf("expected disabled state, got %+v", st)
	}

	// Conflict on port 443 must not overwrite another service.
	runner.serveJSON = `{"Web":{"box.tail.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:9999"}}}}}`
	_, err = mgr.Sync(ctx, []model.IngressRoute{route})
	if !errors.Is(err, ErrTailscalePortConflict) {
		t.Fatalf("expected ErrTailscalePortConflict, got %v", err)
	}

	// Sanity check json import stays referenced cleanly.
	var raw map[string]any
	if err := json.Unmarshal([]byte(runner.serveJSON), &raw); err != nil {
		t.Fatalf("unmarshal serveJSON: %v", err)
	}

	// Non-root handler conflict on port 443 must also be detected.
	runner.serveJSON = `{"Web":{"box.tail.ts.net:443":{"Handlers":{"/app":{"Proxy":"http://127.0.0.1:7777"}}}}}`
	_, err = mgr.Sync(ctx, []model.IngressRoute{route})
	if !errors.Is(err, ErrTailscalePortConflict) {
		t.Fatalf("expected ErrTailscalePortConflict for /app handler, got %v", err)
	}

	// Malformed listen address must return an error instead of falling back to 18080.
	if _, err := LocalTargetFromListenAddr("not-a-host-port", false); err == nil {
		t.Fatal("expected error for malformed listenAddr")
	}

	// Concurrent Sync() calls under -race must be synchronized safely.
	runner.serveJSON = `{}`
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = mgr.Sync(ctx, []model.IngressRoute{route})
		}()
	}
	wg.Wait()
}

func TestProxySecurityHardening(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var lastHeaders http.Header
	var hdrMu sync.Mutex
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdrMu.Lock()
		lastHeaders = r.Header.Clone()
		hdrMu.Unlock()
		if r.URL.Path == "/ws-deny" {
			// Upstream refuses WebSocket upgrade with 403 (non-101).
			http.Error(w, "upgrade denied", http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprintf(w, "ok:%s", r.URL.Path)
	}))
	defer backend.Close()

	proxy := NewProxy(ProxyConfig{
		Store: st,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, strings.TrimPrefix(backend.URL, "http://"))
		},
	})
	if err := proxy.Start(ctx); err != nil {
		t.Fatal(err)
	}
	edge := httptest.NewServer(proxy)
	defer edge.Close()

	sbxA := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "sbx-a", TenantID: "tnt_a"},
		Spec:       model.SandboxSpec{Runtime: model.RuntimeFirecracker},
		Status:     model.SandboxStatus{Endpoints: model.SandboxEndpoints{OverlayIP: "10.10.0.10"}},
	}
	if err := st.Create(ctx, model.KindSandbox, sbxA); err != nil {
		t.Fatal(err)
	}

	// 1. Pending / Invalid / cross-tenant routes must NOT resolve.
	for _, r := range []*model.IngressRoute{
		{ObjectMeta: model.ObjectMeta{Name: "r-pending", TenantID: "tnt_a"}, Spec: model.IngressRouteSpec{SandboxID: sbxA.ID, Hostname: "pending.test", TargetPort: 8080}, Status: model.IngressRouteStatus{Phase: "Pending"}},
		{ObjectMeta: model.ObjectMeta{Name: "r-invalid", TenantID: "tnt_a"}, Spec: model.IngressRouteSpec{SandboxID: sbxA.ID, Hostname: "invalid.test", TargetPort: 8080}, Status: model.IngressRouteStatus{Phase: "Invalid"}},
		{ObjectMeta: model.ObjectMeta{Name: "r-xtenant", TenantID: "tnt_b"}, Spec: model.IngressRouteSpec{SandboxID: sbxA.ID, Hostname: "xtenant.test", TargetPort: 8080}, Status: model.IngressRouteStatus{Phase: "Active"}},
	} {
		if err := st.Create(ctx, model.KindIngressRoute, r); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Active routes: /api (token auth), / (no auth), /unknown-auth (unsupported auth_mode).
	apiRoute := &model.IngressRoute{
		ObjectMeta: model.ObjectMeta{Name: "r-api", TenantID: "tnt_a", Annotations: map[string]string{AnnotationServeToken: "topsecret"}},
		Spec:       model.IngressRouteSpec{SandboxID: sbxA.ID, Hostname: "sec.test", PathPrefix: "/api", TargetPort: 8080, AuthMode: "token"},
		Status:     model.IngressRouteStatus{Phase: "Active"},
	}
	rootRoute := &model.IngressRoute{
		ObjectMeta: model.ObjectMeta{Name: "r-root", TenantID: "tnt_a"},
		Spec:       model.IngressRouteSpec{SandboxID: sbxA.ID, Hostname: "sec.test", PathPrefix: "/", TargetPort: 8080},
		Status:     model.IngressRouteStatus{Phase: "Active"},
	}
	badAuthRoute := &model.IngressRoute{
		ObjectMeta: model.ObjectMeta{Name: "r-badauth", TenantID: "tnt_a"},
		Spec:       model.IngressRouteSpec{SandboxID: sbxA.ID, Hostname: "badauth.test", PathPrefix: "/", TargetPort: 8080, AuthMode: "kerberos"},
		Status:     model.IngressRouteStatus{Phase: "Active"},
	}
	for _, r := range []*model.IngressRoute{apiRoute, rootRoute, badAuthRoute} {
		if err := st.Create(ctx, model.KindIngressRoute, r); err != nil {
			t.Fatal(err)
		}
	}

	waitUntil(t, 2*time.Second, func() bool {
		_, _, ok := proxy.Resolve("badauth.test", "/")
		return ok
	}, "active routes loaded")

	if _, _, ok := proxy.Resolve("pending.test", "/"); ok {
		t.Fatal("Pending route must not resolve")
	}
	if _, _, ok := proxy.Resolve("invalid.test", "/"); ok {
		t.Fatal("Invalid route must not resolve")
	}
	if _, _, ok := proxy.Resolve("xtenant.test", "/"); ok {
		t.Fatal("cross-tenant route must not resolve")
	}

	// Segment boundary: /api-public must match rootRoute ("/"), NOT apiRoute ("/api").
	matched, _, ok := proxy.Resolve("sec.test", "/api-public")
	if !ok || matched.ID != rootRoute.ID {
		t.Fatalf("expected /api-public to match root route, got %q (ok=%v)", matched.ID, ok)
	}
	// Path traversal / double slash must normalize to /api/v1 and hit apiRoute (enforcing token auth).
	for _, sneaky := range []string{"//api/v1", "/x/../api/v1"} {
		matched, _, ok := proxy.Resolve("sec.test", sneaky)
		if !ok || matched.ID != apiRoute.ID {
			t.Fatalf("expected %q to match apiRoute, got %q (ok=%v)", sneaky, matched.ID, ok)
		}
	}

	// Unrecognized AuthMode fails closed with 403.
	req, _ := http.NewRequest(http.MethodGet, edge.URL+"/", nil)
	req.Host = "badauth.test"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on unknown auth_mode, got %d", resp.StatusCode)
	}

	// Spoofed X-Forwarded-* and X-Compute-Serve-Token must be stripped before reaching upstream.
	req, _ = http.NewRequest(http.MethodGet, edge.URL+"/api/hello", nil)
	req.Host = "sec.test"
	req.Header.Set(HeaderServeToken, "topsecret")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Real-IP", "5.6.7.8")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid serve token, got %d", resp.StatusCode)
	}
	hdrMu.Lock()
	if got := lastHeaders.Get(HeaderServeToken); got != "" {
		t.Errorf("X-Compute-Serve-Token leaked upstream: %q", got)
	}
	if got := lastHeaders.Get("X-Forwarded-Proto"); got != "http" {
		t.Errorf("spoofed X-Forwarded-Proto not overwritten: got %q want http", got)
	}
	if got := lastHeaders.Get("X-Real-IP"); got != "" {
		t.Errorf("spoofed X-Real-IP not stripped: got %q", got)
	}
	if strings.Contains(lastHeaders.Get("X-Forwarded-For"), "1.2.3.4") {
		t.Errorf("spoofed X-Forwarded-For preserved: %q", lastHeaders.Get("X-Forwarded-For"))
	}
	hdrMu.Unlock()

	// WebSocket upgrade rejected with 403 by upstream must return 403 (NOT hijack into a raw tunnel).
	wsReq, _ := http.NewRequest(http.MethodGet, edge.URL+"/ws-deny", nil)
	wsReq.Host = "sec.test"
	wsReq.Header.Set("Upgrade", "websocket")
	wsReq.Header.Set("Connection", "Upgrade")
	wsResp, err := http.DefaultClient.Do(wsReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = wsResp.Body.Close()
	if wsResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 relayed for non-101 websocket upstream, got %d", wsResp.StatusCode)
	}
}

func TestEdgeDNSSecurityProtocolAndShutdownRace(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dnsSrv := NewEdgeDNS(EdgeDNSConfig{
		Store:       st,
		BaseDomains: []string{"compute.local"},
		IngressIP:   net.ParseIP("192.0.2.10"),
	})
	if err := dnsSrv.Start(ctx); err != nil {
		t.Fatal(err)
	}

	sbxA := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "app", TenantID: "tnt-a"},
		Spec:       model.SandboxSpec{Runtime: model.RuntimeFirecracker},
		Status:     model.SandboxStatus{Endpoints: model.SandboxEndpoints{OverlayIP: "10.20.0.11"}},
	}
	if err := st.Create(ctx, model.KindSandbox, sbxA); err != nil {
		t.Fatal(err)
	}
	// Inactive and cross-tenant routes must be ignored by EdgeDNS.
	for _, r := range []*model.IngressRoute{
		{ObjectMeta: model.ObjectMeta{Name: "r-pending", TenantID: "tnt-a"}, Spec: model.IngressRouteSpec{SandboxID: sbxA.ID, Hostname: "pend.compute.local", TargetPort: 80}, Status: model.IngressRouteStatus{Phase: "Pending"}},
		{ObjectMeta: model.ObjectMeta{Name: "r-xtenant", TenantID: "tnt-b"}, Spec: model.IngressRouteSpec{SandboxID: sbxA.ID, Hostname: "hijack.compute.local", TargetPort: 80}, Status: model.IngressRouteStatus{Phase: "Active"}},
	} {
		if err := st.Create(ctx, model.KindIngressRoute, r); err != nil {
			t.Fatal(err)
		}
	}

	waitUntil(t, 2*time.Second, func() bool {
		ips, ok := dnsSrv.ResolveA("app.tnt-a.compute.local")
		return ok && len(ips) == 1 && ips[0].String() == "10.20.0.11"
	}, "sbxA visible")

	if _, ok := dnsSrv.ResolveA("pend.compute.local"); ok {
		t.Fatal("Pending route must not resolve in EdgeDNS")
	}
	if _, ok := dnsSrv.ResolveA("hijack.compute.local"); ok {
		t.Fatal("cross-tenant route must not resolve in EdgeDNS")
	}
	if _, ok := SplitZoneLabels(".compute.local", "compute.local"); ok {
		t.Fatal("leading empty label .compute.local must not match zone")
	}

	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = dnsSrv.ServeUDP(udpConn) }()
	defer dnsSrv.Shutdown()

	// Out-of-zone TXT query must return REFUSED (not NOERROR).
	refused := queryUDP(t, udpConn.LocalAddr().String(), "outside.example.com.", dnsmessage.TypeTXT)
	if refused.RCode != dnsmessage.RCodeRefused {
		t.Fatalf("out-of-zone TXT expected REFUSED, got %v", refused.RCode)
	}

	// In-zone nonexistent query must return authoritative NXDOMAIN (AA=true).
	nx := queryUDP(t, udpConn.LocalAddr().String(), "NoSuCh.tnt-a.compute.local.", dnsmessage.TypeA)
	if nx.RCode != dnsmessage.RCodeNameError || !nx.Header.Authoritative {
		t.Fatalf("expected authoritative NXDOMAIN, got rcode=%v aa=%v", nx.RCode, nx.Header.Authoritative)
	}
	// 0x20 case preservation in question name.
	if nx.Questions[0].Name.String() != "NoSuCh.tnt-a.compute.local." {
		t.Fatalf("question name case not preserved: got %q", nx.Questions[0].Name.String())
	}

	// Shutdown-before-ServeUDP/ServeTCP race must return cleanly without hanging.
	dns2 := NewEdgeDNS(EdgeDNSConfig{Store: st, BaseDomains: []string{"compute.local"}})
	dns2.Shutdown()
	c2, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := dns2.ServeUDP(c2); err != nil {
		t.Fatalf("ServeUDP after Shutdown returned error: %v", err)
	}
	l2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := dns2.ServeTCP(l2); err != nil {
		t.Fatalf("ServeTCP after Shutdown returned error: %v", err)
	}
}
