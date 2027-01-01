package ingress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

// MaxLabelLength is the maximum length of a single DNS label.
const MaxLabelLength = 63

const (
	maxEdgeDNSConcurrency = 128
	maxUDPResponseBytes   = 512
)

// ReservedServiceLabels are zone-root labels that belong to the control plane
// itself (API, GUI, www) and never resolve to a sandbox.
var ReservedServiceLabels = map[string]bool{
	"api": true,
	"gui": true,
	"www": true,
}

// EdgeDNSConfig configures the authoritative EdgeDNS server.
type EdgeDNSConfig struct {
	Store       *store.Store
	BaseDomains []string
	IngressIP   net.IP
	TTL         uint32
	Forward     *net.Resolver
	Logger      *slog.Logger
}

// EdgeDNS is an authoritative UDP+TCP DNS server watching Sandbox and IngressRoute
// objects in store.Store. It resolves:
//
//   - <baseDomain> (apex), api.<baseDomain>, gui.<baseDomain>, www.<baseDomain> -> IngressIP
//   - <IngressRoute.Spec.Hostname> -> IngressIP
//   - <sandbox>.<tenant>.<baseDomain> -> Sandbox OverlayIP (falling back to IngressIP)
//
// It binds only to the address explicitly passed to ListenAndServeUDP/TCP so it never
// collides with node-local scoped bridge DNS.
type EdgeDNS struct {
	store     *store.Store
	zones     []string // lowercase, no trailing dot, longest first
	ingressIP net.IP
	ttl       uint32
	forward   *net.Resolver
	logger    *slog.Logger

	mu          sync.RWMutex
	sandboxes   map[string]model.Sandbox
	routes      map[string]model.IngressRoute
	udp         net.PacketConn
	tcp         net.Listener
	closed      bool
	sem         chan struct{}
	activeConns map[net.Conn]struct{}
	wg          sync.WaitGroup
}

// NewEdgeDNS constructs an EdgeDNS server from cfg.
func NewEdgeDNS(cfg EdgeDNSConfig) *EdgeDNS {
	cleaned := make([]string, 0, len(cfg.BaseDomains))
	for _, z := range cfg.BaseDomains {
		z = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(z), "."))
		if z == "" {
			continue
		}
		cleaned = append(cleaned, z)
	}
	// Longest suffix first so nested zones match before parent zones.
	for i := 1; i < len(cleaned); i++ {
		for j := i; j > 0 && len(cleaned[j]) > len(cleaned[j-1]); j-- {
			cleaned[j], cleaned[j-1] = cleaned[j-1], cleaned[j]
		}
	}
	ttl := cfg.TTL
	if ttl == 0 {
		ttl = 15
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	var ip4 net.IP
	if cfg.IngressIP != nil {
		if a := cfg.IngressIP.To4(); a != nil {
			ip4 = make(net.IP, len(a))
			copy(ip4, a)
		}
	}
	return &EdgeDNS{
		store:       cfg.Store,
		zones:       cleaned,
		ingressIP:   ip4,
		ttl:         ttl,
		forward:     cfg.Forward,
		logger:      logger,
		sandboxes:   make(map[string]model.Sandbox),
		routes:      make(map[string]model.IngressRoute),
		sem:         make(chan struct{}, maxEdgeDNSConcurrency),
		activeConns: make(map[net.Conn]struct{}),
	}
}

// Zones returns the configured base domains sorted longest-first.
func (d *EdgeDNS) Zones() []string {
	out := make([]string, len(d.zones))
	copy(out, d.zones)
	return out
}

// Start loads initial Sandbox and IngressRoute snapshots and launches watch loops.
func (d *EdgeDNS) Start(ctx context.Context) error {
	if d.store == nil {
		return errors.New("ingress: dns store is nil")
	}
	sbxRV, err := d.syncSandboxesSnapshot(ctx)
	if err != nil {
		return err
	}
	routeRV, err := d.syncRoutesSnapshot(ctx)
	if err != nil {
		return err
	}
	sbxCh, err := d.store.Watch(ctx, store.WatchFilter{Kind: model.KindSandbox}, sbxRV)
	if err != nil {
		return err
	}
	routeCh, err := d.store.Watch(ctx, store.WatchFilter{Kind: model.KindIngressRoute}, routeRV)
	if err != nil {
		return err
	}

	go d.watchSandboxes(ctx, sbxCh)
	go d.watchRoutes(ctx, routeCh)
	return nil
}

func (d *EdgeDNS) syncSandboxesSnapshot(ctx context.Context) (int64, error) {
	items, rv, err := store.ListTyped[model.Sandbox](ctx, d.store, model.KindSandbox, store.ListFilter{IncludeDeleting: false})
	if err != nil {
		return 0, err
	}
	next := make(map[string]model.Sandbox, len(items))
	for _, s := range items {
		next[s.ID] = s
	}
	d.mu.Lock()
	d.sandboxes = next
	d.mu.Unlock()
	return rv, nil
}

func (d *EdgeDNS) syncRoutesSnapshot(ctx context.Context) (int64, error) {
	items, rv, err := store.ListTyped[model.IngressRoute](ctx, d.store, model.KindIngressRoute, store.ListFilter{IncludeDeleting: false})
	if err != nil {
		return 0, err
	}
	next := make(map[string]model.IngressRoute, len(items))
	for _, r := range items {
		next[r.ID] = r
	}
	d.mu.Lock()
	d.routes = next
	d.mu.Unlock()
	return rv, nil
}

func (d *EdgeDNS) watchSandboxes(ctx context.Context, ch <-chan model.WatchEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok || ev.Type == store.WatchEventClosed {
				if ctx.Err() != nil {
					return
				}
				rv, err := d.syncSandboxesSnapshot(ctx)
				if err != nil {
					d.logger.Warn("edge dns sandbox resync failed", slog.String("error", err.Error()))
					if !sleepCtx(ctx, 250*time.Millisecond) {
						return
					}
					continue
				}
				nextCh, err := d.store.Watch(ctx, store.WatchFilter{Kind: model.KindSandbox}, rv)
				if err != nil {
					d.logger.Warn("edge dns sandbox rewatch failed", slog.String("error", err.Error()))
					if !sleepCtx(ctx, 250*time.Millisecond) {
						return
					}
					continue
				}
				ch = nextCh
				continue
			}
			d.applySandboxEvent(ev)
		}
	}
}

func (d *EdgeDNS) applySandboxEvent(ev model.WatchEvent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch ev.Type {
	case model.WatchEventDeleted:
		delete(d.sandboxes, ev.ObjectID)
	case model.WatchEventAdded, model.WatchEventModified:
		var s model.Sandbox
		if err := json.Unmarshal(ev.Object, &s); err != nil {
			return
		}
		if s.IsDeleting() {
			delete(d.sandboxes, s.ID)
			return
		}
		d.sandboxes[s.ID] = s
	}
}

func (d *EdgeDNS) watchRoutes(ctx context.Context, ch <-chan model.WatchEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok || ev.Type == store.WatchEventClosed {
				if ctx.Err() != nil {
					return
				}
				rv, err := d.syncRoutesSnapshot(ctx)
				if err != nil {
					d.logger.Warn("edge dns route resync failed", slog.String("error", err.Error()))
					if !sleepCtx(ctx, 250*time.Millisecond) {
						return
					}
					continue
				}
				nextCh, err := d.store.Watch(ctx, store.WatchFilter{Kind: model.KindIngressRoute}, rv)
				if err != nil {
					d.logger.Warn("edge dns route rewatch failed", slog.String("error", err.Error()))
					if !sleepCtx(ctx, 250*time.Millisecond) {
						return
					}
					continue
				}
				ch = nextCh
				continue
			}
			d.applyRouteEvent(ev)
		}
	}
}

func (d *EdgeDNS) applyRouteEvent(ev model.WatchEvent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch ev.Type {
	case model.WatchEventDeleted:
		delete(d.routes, ev.ObjectID)
	case model.WatchEventAdded, model.WatchEventModified:
		var r model.IngressRoute
		if err := json.Unmarshal(ev.Object, &r); err != nil {
			return
		}
		if r.IsDeleting() {
			delete(d.routes, r.ID)
			return
		}
		d.routes[r.ID] = r
	}
}

// ListenAndServeUDP binds UDP on addr and serves DNS queries until Shutdown.
func (d *EdgeDNS) ListenAndServeUDP(addr string) error {
	conn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return fmt.Errorf("edge dns: udp listen %s: %w", addr, err)
	}
	return d.ServeUDP(conn)
}

// ServeUDP serves DNS queries over an existing UDP packet connection.
func (d *EdgeDNS) ServeUDP(conn net.PacketConn) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = conn.Close()
		return nil
	}
	d.udp = conn
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		if d.udp == conn {
			d.udp = nil
		}
		d.mu.Unlock()
		_ = conn.Close()
	}()

	buf := make([]byte, 4096)
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			if d.isClosed() || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("edge dns: udp read: %w", err)
		}
		query := make([]byte, n)
		copy(query, buf[:n])
		select {
		case d.sem <- struct{}{}:
			d.wg.Add(1)
			go func(a net.Addr, q []byte) {
				defer d.wg.Done()
				defer func() { <-d.sem }()
				resp, err := d.handleQuery(q, false)
				if err != nil {
					d.logger.Debug("edge dns query error", slog.String("remote", a.String()), slog.String("error", err.Error()))
					return
				}
				if _, err := conn.WriteTo(resp, a); err != nil {
					d.logger.Debug("edge dns udp write error", slog.String("remote", a.String()), slog.String("error", err.Error()))
				}
			}(addr, query)
		default:
			// Drop packet when concurrency cap is reached.
		}
	}
}

// ListenAndServeTCP binds TCP on addr and serves DNS queries until Shutdown.
func (d *EdgeDNS) ListenAndServeTCP(addr string) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("edge dns: tcp listen %s: %w", addr, err)
	}
	return d.ServeTCP(l)
}

// ServeTCP serves DNS queries over an existing TCP listener.
func (d *EdgeDNS) ServeTCP(l net.Listener) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = l.Close()
		return nil
	}
	d.tcp = l
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		if d.tcp == l {
			d.tcp = nil
		}
		d.mu.Unlock()
		_ = l.Close()
	}()

	for {
		c, err := l.Accept()
		if err != nil {
			if d.isClosed() || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("edge dns: tcp accept: %w", err)
		}
		select {
		case d.sem <- struct{}{}:
			d.mu.Lock()
			if d.closed {
				d.mu.Unlock()
				<-d.sem
				_ = c.Close()
				return nil
			}
			d.activeConns[c] = struct{}{}
			d.mu.Unlock()
			d.wg.Add(1)
			go func(conn net.Conn) {
				defer d.wg.Done()
				defer func() { <-d.sem }()
				defer func() {
					d.mu.Lock()
					delete(d.activeConns, conn)
					d.mu.Unlock()
				}()
				d.serveTCPConn(conn)
			}(c)
		default:
			_ = c.Close()
		}
	}
}

func (d *EdgeDNS) serveTCPConn(c net.Conn) {
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	var lenBuf [2]byte
	for {
		if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
			return
		}
		qlen := int(lenBuf[0])<<8 | int(lenBuf[1])
		if qlen == 0 || qlen > 65535 {
			return
		}
		query := make([]byte, qlen)
		if _, err := io.ReadFull(c, query); err != nil {
			return
		}
		resp, err := d.handleQuery(query, true)
		if err != nil || len(resp) > 65535 {
			return
		}
		out := make([]byte, 2+len(resp))
		out[0] = byte(len(resp) >> 8)
		out[1] = byte(len(resp))
		copy(out[2:], resp)
		if _, err := c.Write(out); err != nil {
			return
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	}
}

func (d *EdgeDNS) isClosed() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.closed
}

// Shutdown stops both UDP and TCP listeners, closes active TCP connections, and waits for in-flight handlers.
func (d *EdgeDNS) Shutdown() {
	d.mu.Lock()
	d.closed = true
	udp := d.udp
	tcp := d.tcp
	conns := make([]net.Conn, 0, len(d.activeConns))
	for c := range d.activeConns {
		conns = append(conns, c)
	}
	d.mu.Unlock()

	if udp != nil {
		_ = udp.Close()
	}
	if tcp != nil {
		_ = tcp.Close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	d.wg.Wait()
}

// ResolveA resolves an IPv4 answer for qname within the configured zones.
func (d *EdgeDNS) ResolveA(qname string) ([]net.IP, bool) {
	name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(qname), "."))
	zone := d.zoneFor(name)
	if zone == "" {
		return nil, false
	}
	labels, ok := SplitZoneLabels(name, zone)
	if !ok {
		return nil, false
	}

	// Apex: <baseDomain>
	if len(labels) == 0 {
		if d.ingressIP != nil {
			return []net.IP{d.ingressIP}, true
		}
		return nil, false
	}

	// Reserved control-plane labels: api/gui/www.<baseDomain>
	if len(labels) == 1 && IsReservedServiceLabel(labels[0]) {
		if d.ingressIP != nil {
			return []net.IP{d.ingressIP}, true
		}
		return nil, false
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	sbxLabel, tenantLabel, isSandboxName := ParseSandboxName(labels)

	// Exact match against Active, same-tenant IngressRoute hostnames.
	// Routes matching <sandbox>.<tenant>.<zone> must belong to that tenant so a
	// different tenant cannot hijack another tenant's sandbox DNS record.
	if d.ingressIP != nil {
		for _, r := range d.routes {
			if r.IsDeleting() || r.Status.Phase != "Active" {
				continue
			}
			if normalizeHost(r.Spec.Hostname) != name {
				continue
			}
			sbx, exists := d.sandboxes[r.Spec.SandboxID]
			if !exists || sbx.IsDeleting() || sbx.TenantID != r.TenantID {
				continue
			}
			if isSandboxName && SanitizeLabel(r.TenantID, MaxLabelLength) != tenantLabel && strings.ToLower(r.TenantID) != tenantLabel {
				continue
			}
			return []net.IP{d.ingressIP}, true
		}
	}

	// Sandbox hostname: <sandbox>.<tenant>.<baseDomain>
	if !isSandboxName {
		return nil, false
	}
	var matched *model.Sandbox
	for _, s := range d.sandboxes {
		if s.IsDeleting() {
			continue
		}
		if SanitizeLabel(s.Name, MaxLabelLength) != sbxLabel {
			continue
		}
		if SanitizeLabel(s.TenantID, MaxLabelLength) != tenantLabel && strings.ToLower(s.TenantID) != tenantLabel {
			continue
		}
		// Deterministic tie-breaking by lowest sandbox ID.
		if matched == nil || s.ID < matched.ID {
			cp := s
			matched = &cp
		}
	}
	if matched == nil {
		return nil, false
	}
	if ip := net.ParseIP(strings.TrimSpace(matched.Status.Endpoints.OverlayIP)); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			return []net.IP{v4}, true
		}
	}
	if d.ingressIP != nil {
		return []net.IP{d.ingressIP}, true
	}
	return nil, false
}

func (d *EdgeDNS) handleQuery(query []byte, isTCP bool) ([]byte, error) {
	var msg dnsmessage.Message
	if err := msg.Unpack(query); err != nil {
		return nil, fmt.Errorf("unpack: %w", err)
	}
	if msg.Response || len(msg.Questions) != 1 {
		return nil, errors.New("edge dns: unsupported query shape")
	}

	q := msg.Questions[0]
	if q.Class != dnsmessage.ClassINET && q.Class != dnsmessage.ClassANY {
		return d.respond(msg, q, nil, false, dnsmessage.RCodeRefused, isTCP)
	}
	qname := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))

	// Evaluate authoritative zone BEFORE filtering q.Type so out-of-zone non-A queries
	// return REFUSED and nonexistent in-zone names return authoritative NXDOMAIN.
	if d.zoneFor(qname) != "" {
		ips, ok := d.ResolveA(qname)
		if !ok {
			return d.respond(msg, q, nil, true, dnsmessage.RCodeNameError, isTCP)
		}
		if q.Type != dnsmessage.TypeA {
			// Authoritative NODATA for AAAA / TXT / other types on existing IPv4 name.
			return d.respond(msg, q, nil, true, dnsmessage.RCodeSuccess, isTCP)
		}
		return d.respond(msg, q, ips, true, dnsmessage.RCodeSuccess, isTCP)
	}

	// Out-of-zone: only forward when a forwarder is configured AND client requested recursion (RD=1).
	if d.forward != nil && msg.Header.RecursionDesired {
		if q.Type == dnsmessage.TypeA {
			ips, ok := d.forwardLookup(qname, "ip4")
			if !ok {
				return d.respond(msg, q, nil, false, dnsmessage.RCodeNameError, isTCP)
			}
			return d.respond(msg, q, ips, false, dnsmessage.RCodeSuccess, isTCP)
		}
		if q.Type == dnsmessage.TypeAAAA {
			ips, ok := d.forwardLookup(qname, "ip6")
			if !ok {
				return d.respond(msg, q, nil, false, dnsmessage.RCodeNameError, isTCP)
			}
			return d.respond(msg, q, ips, false, dnsmessage.RCodeSuccess, isTCP)
		}
		return d.respond(msg, q, nil, false, dnsmessage.RCodeNotImplemented, isTCP)
	}

	return d.respond(msg, q, nil, false, dnsmessage.RCodeRefused, isTCP)
}

func (d *EdgeDNS) zoneFor(qname string) string {
	for _, z := range d.zones {
		if qname == z || strings.HasSuffix(qname, "."+z) {
			return z
		}
	}
	return ""
}

func (d *EdgeDNS) forwardLookup(qname, network string) ([]net.IP, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	ips, err := d.forward.LookupNetIP(ctx, network, qname)
	if err != nil || len(ips) == 0 {
		return nil, false
	}
	out := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if network == "ip4" && ip.Is4() {
			a := ip.As4()
			out = append(out, net.IPv4(a[0], a[1], a[2], a[3]))
		} else if network == "ip6" && ip.Is6() {
			a := ip.As16()
			cp := make(net.IP, 16)
			copy(cp, a[:])
			out = append(out, cp)
		}
	}
	return out, len(out) > 0
}

func (d *EdgeDNS) respond(msg dnsmessage.Message, q dnsmessage.Question, ips []net.IP, authoritative bool, rcode dnsmessage.RCode, isTCP bool) ([]byte, error) {
	raw, err := d.buildResponsePacket(msg, q, ips, authoritative, rcode, false)
	if err != nil {
		return nil, err
	}
	if !isTCP && len(raw) > maxUDPResponseBytes {
		return d.buildResponsePacket(msg, q, nil, authoritative, rcode, true)
	}
	return raw, nil
}

func (d *EdgeDNS) buildResponsePacket(msg dnsmessage.Message, q dnsmessage.Question, ips []net.IP, authoritative bool, rcode dnsmessage.RCode, truncated bool) ([]byte, error) {
	header := dnsmessage.Header{
		ID:                 msg.Header.ID,
		Response:           true,
		OpCode:             msg.Header.OpCode,
		Authoritative:      authoritative,
		Truncated:          truncated,
		RecursionDesired:   msg.Header.RecursionDesired,
		RecursionAvailable: d.forward != nil && !authoritative,
		RCode:              rcode,
	}
	b := dnsmessage.NewBuilder(nil, header)
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(q); err != nil {
		return nil, err
	}
	if rcode == dnsmessage.RCodeSuccess && !truncated {
		if err := b.StartAnswers(); err != nil {
			return nil, err
		}
		for _, ip := range ips {
			switch q.Type {
			case dnsmessage.TypeA:
				v4 := ip.To4()
				if v4 == nil {
					continue
				}
				var a [4]byte
				copy(a[:], v4)
				if err := b.AResource(dnsmessage.ResourceHeader{
					Name:  q.Name,
					Type:  dnsmessage.TypeA,
					Class: dnsmessage.ClassINET,
					TTL:   d.ttl,
				}, dnsmessage.AResource{A: a}); err != nil {
					return nil, err
				}
			case dnsmessage.TypeAAAA:
				v16 := ip.To16()
				if v16 == nil || ip.To4() != nil {
					continue
				}
				var aaaa [16]byte
				copy(aaaa[:], v16)
				if err := b.AAAAResource(dnsmessage.ResourceHeader{
					Name:  q.Name,
					Type:  dnsmessage.TypeAAAA,
					Class: dnsmessage.ClassINET,
					TTL:   d.ttl,
				}, dnsmessage.AAAAResource{AAAA: aaaa}); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := b.StartAuthorities(); err != nil {
		return nil, err
	}
	if err := b.StartAdditionals(); err != nil {
		return nil, err
	}
	return b.Finish()
}

// SplitZoneLabels splits qname into the labels preceding zone.
func SplitZoneLabels(qname, zone string) ([]string, bool) {
	qname = strings.ToLower(strings.TrimSuffix(qname, "."))
	zone = strings.ToLower(strings.TrimSuffix(zone, "."))
	if qname == zone {
		return nil, true
	}
	if !strings.HasSuffix(qname, "."+zone) {
		return nil, false
	}
	prefix := strings.TrimSuffix(qname, "."+zone)
	if prefix == "" {
		return nil, false
	}
	labels := strings.Split(prefix, ".")
	for _, lbl := range labels {
		if lbl == "" {
			return nil, false
		}
	}
	return labels, true
}

// ParseSandboxName parses "<sandbox>.<tenant>" prefix labels.
func ParseSandboxName(labels []string) (sandbox, tenant string, ok bool) {
	if len(labels) == 2 && labels[0] != "" && labels[1] != "" {
		return labels[0], labels[1], true
	}
	return "", "", false
}

// IsReservedServiceLabel reports whether label is a reserved control-plane label.
func IsReservedServiceLabel(label string) bool {
	return ReservedServiceLabels[strings.ToLower(label)]
}

// SanitizeLabel converts s into a lowercase ASCII DNS label capped at maxLen.
func SanitizeLabel(s string, maxLen int) string {
	if maxLen <= 0 || maxLen > MaxLabelLength {
		maxLen = MaxLabelLength
	}
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	raw := b.String()
	var collapsed strings.Builder
	prevDash := false
	for i := 0; i < len(raw); i++ {
		d := raw[i] == '-'
		if d && prevDash {
			continue
		}
		collapsed.WriteByte(raw[i])
		prevDash = d
	}
	out := strings.Trim(collapsed.String(), "-")
	if !isASCII(out) {
		var clean strings.Builder
		for _, r := range out {
			if r < unicode.MaxASCII {
				clean.WriteRune(r)
			}
		}
		out = clean.String()
	}
	if len(out) > maxLen {
		out = strings.TrimRight(out[:maxLen], "-")
	}
	return out
}

// ValidLabel reports whether s is a valid DNS label.
func ValidLabel(s string) bool {
	if s == "" || len(s) > MaxLabelLength {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '-':
			if i == 0 || i == len(s)-1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 0x7f {
			return false
		}
	}
	return true
}
