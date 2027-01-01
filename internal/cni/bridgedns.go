package cni

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	// DefaultBridgeDNSPort is the standard DNS port bound strictly to each bridge gateway IP.
	DefaultBridgeDNSPort = 53
	// DefaultBridgeDNSTTL is the TTL in seconds for internal sandbox DNS answers.
	DefaultBridgeDNSTTL uint32 = 15
	// maxBridgeDNSConcurrency bounds concurrent UDP/TCP query handlers per bridge.
	maxBridgeDNSConcurrency = 128
)

// DNSRecord represents a sandbox DNS A record (local or remote cross-node peer over WireGuard).
type DNSRecord struct {
	SandboxName string
	IP          string
}

// BridgeDNSConfig configures a single scoped per-bridge UDP+TCP DNS responder.
type BridgeDNSConfig struct {
	GatewayIP      string
	Port           int // defaults to 53; use 0 with AllowEphemeralPort for tests
	AllowEphemeral bool
	NetworkName    string
	DNSZone        string // optional custom zone in addition to <network>.internal and local
	AllowInternet  bool
	Upstreams      []string // e.g. ["1.1.1.1:53", "8.8.8.8:53"]
	TTL            uint32
}

// BridgeDNSServer is a scoped per-bridge UDP+TCP DNS responder bound strictly to
// <gateway-ip>:<port> (NEVER wildcard :53).
type BridgeDNSServer struct {
	mu            sync.RWMutex
	gatewayIP     net.IP
	networkName   string
	dnsZone       string
	allowInternet bool
	upstreams     []string
	ttl           uint32
	records       map[string]net.IP // lowercase FQDN (no trailing dot) -> IPv4

	udpConn     net.PacketConn
	tcpLn       net.Listener
	udpAddr     string
	tcpAddr     string
	closed      bool
	ctx         context.Context
	cancel      context.CancelFunc
	sem         chan struct{}
	activeConns map[net.Conn]struct{}
	wg          sync.WaitGroup
}

// NewBridgeDNSServer validates cfg (rejecting wildcard bind addresses) and returns
// an unstarted BridgeDNSServer.
func NewBridgeDNSServer(cfg BridgeDNSConfig) (*BridgeDNSServer, error) {
	gwIP, err := validateBridgeDNSBindIP(cfg.GatewayIP)
	if err != nil {
		return nil, err
	}
	ttl := cfg.TTL
	if ttl == 0 {
		ttl = DefaultBridgeDNSTTL
	}
	upstreams := make([]string, 0, len(cfg.Upstreams))
	for _, u := range cfg.Upstreams {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if _, _, splitErr := net.SplitHostPort(u); splitErr != nil {
			u = net.JoinHostPort(u, "53")
		}
		upstreams = append(upstreams, u)
	}
	if len(upstreams) == 0 {
		upstreams = []string{"1.1.1.1:53", "8.8.8.8:53"}
	}
	return &BridgeDNSServer{
		gatewayIP:     gwIP,
		networkName:   normalizeDNSLabel(cfg.NetworkName),
		dnsZone:       strings.ToLower(strings.Trim(strings.TrimSpace(cfg.DNSZone), ".")),
		allowInternet: cfg.AllowInternet,
		upstreams:     upstreams,
		ttl:           ttl,
		records:       make(map[string]net.IP),
		sem:           make(chan struct{}, maxBridgeDNSConcurrency),
		activeConns:   make(map[net.Conn]struct{}),
	}, nil
}

func validateBridgeDNSBindIP(raw string) (net.IP, error) {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil {
		return nil, fmt.Errorf("cni: bridge dns requires a valid gateway IP, got %q", raw)
	}
	if ip.IsUnspecified() {
		return nil, fmt.Errorf("cni: bridge dns refuses wildcard bind address %q", raw)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("cni: bridge dns requires an IPv4 gateway address, got %q", raw)
	}
	return ip4, nil
}

// Start binds UDP and TCP sockets strictly to <gateway-ip>:<port> and begins serving.
func (s *BridgeDNSServer) Start(port int, allowEphemeral bool) error {
	if port < 0 || port > 65535 {
		return fmt.Errorf("cni: invalid bridge dns port %d", port)
	}
	if port == 0 && !allowEphemeral {
		port = DefaultBridgeDNSPort
	}

	bindAddr := net.JoinHostPort(s.gatewayIP.String(), strconv.Itoa(port))
	udpConn, err := net.ListenPacket("udp4", bindAddr)
	if err != nil {
		return fmt.Errorf("cni: bridge dns udp listen %s: %w", bindAddr, err)
	}

	// Bind TCP on the exact same port (important when port == 0 ephemeral).
	actualUDPAddr := udpConn.LocalAddr().(*net.UDPAddr)
	tcpBindAddr := net.JoinHostPort(s.gatewayIP.String(), strconv.Itoa(actualUDPAddr.Port))
	tcpLn, err := net.Listen("tcp4", tcpBindAddr)
	if err != nil {
		_ = udpConn.Close()
		return fmt.Errorf("cni: bridge dns tcp listen %s: %w", tcpBindAddr, err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	s.mu.Lock()
	s.udpConn = udpConn
	s.tcpLn = tcpLn
	s.udpAddr = udpConn.LocalAddr().String()
	s.tcpAddr = tcpLn.Addr().String()
	s.closed = false
	s.ctx = ctx
	s.cancel = cancel
	s.mu.Unlock()

	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		s.serveUDP(udpConn)
	}()
	go func() {
		defer s.wg.Done()
		s.serveTCP(tcpLn)
	}()

	return nil
}

// UDPAddr returns the bound UDP host:port address.
func (s *BridgeDNSServer) UDPAddr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.udpAddr
}

// TCPAddr returns the bound TCP host:port address.
func (s *BridgeDNSServer) TCPAddr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tcpAddr
}

// UpdateRecords atomically replaces the internal DNS table for this bridge
// (covering both local sandboxes and remote cross-node peers over WireGuard).
func (s *BridgeDNSServer) UpdateRecords(networkName, dnsZone string, records []DNSRecord, allowInternet bool) {
	netLabel := normalizeDNSLabel(networkName)
	zone := strings.ToLower(strings.Trim(strings.TrimSpace(dnsZone), "."))

	next := make(map[string]net.IP, len(records)*3)
	for _, rec := range records {
		sbLabel := normalizeDNSLabel(rec.SandboxName)
		ip4 := net.ParseIP(strings.TrimSpace(rec.IP)).To4()
		if sbLabel == "" || ip4 == nil {
			continue
		}
		next[sbLabel+".local"] = ip4
		if netLabel != "" {
			next[sbLabel+"."+netLabel+".internal"] = ip4
		}
		if zone != "" {
			next[sbLabel+"."+zone] = ip4
		}
	}

	s.mu.Lock()
	if netLabel != "" {
		s.networkName = netLabel
	}
	s.dnsZone = zone
	s.allowInternet = allowInternet
	s.records = next
	s.mu.Unlock()
}

// Close stops both UDP and TCP listeners, aborts active TCP connections, and waits for goroutines to exit.
func (s *BridgeDNSServer) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	udpConn := s.udpConn
	tcpLn := s.tcpLn
	cancel := s.cancel
	conns := make([]net.Conn, 0, len(s.activeConns))
	for c := range s.activeConns {
		conns = append(conns, c)
	}
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	var firstErr error
	if udpConn != nil {
		if err := udpConn.Close(); err != nil {
			firstErr = err
		}
	}
	if tcpLn != nil {
		if err := tcpLn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
	return firstErr
}

func (s *BridgeDNSServer) isClosed() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.closed
}

func (s *BridgeDNSServer) serveUDP(conn net.PacketConn) {
	buf := make([]byte, 4096)
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			if s.isClosed() || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		query := make([]byte, n)
		copy(query, buf[:n])
		select {
		case s.sem <- struct{}{}:
			s.wg.Add(1)
			go func(a net.Addr, q []byte) {
				defer s.wg.Done()
				defer func() { <-s.sem }()
				resp, err := s.handleQuery(q, false)
				if err != nil || len(resp) == 0 {
					return
				}
				_, _ = conn.WriteTo(resp, a)
			}(addr, query)
		default:
			// Drop packet when concurrency cap is reached to protect host FDs/CPU.
		}
	}
}

func (s *BridgeDNSServer) serveTCP(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if s.isClosed() || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		select {
		case s.sem <- struct{}{}:
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				<-s.sem
				_ = c.Close()
				return
			}
			s.activeConns[c] = struct{}{}
			s.mu.Unlock()
			s.wg.Add(1)
			go func(conn net.Conn) {
				defer s.wg.Done()
				defer func() { <-s.sem }()
				defer func() {
					s.mu.Lock()
					delete(s.activeConns, conn)
					s.mu.Unlock()
				}()
				s.serveTCPConn(conn)
			}(c)
		default:
			_ = c.Close()
		}
	}
}

func (s *BridgeDNSServer) serveTCPConn(c net.Conn) {
	defer c.Close()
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
		resp, err := s.handleQuery(query, true)
		if err != nil || len(resp) == 0 || len(resp) > 65535 {
			return
		}
		frame := make([]byte, 2+len(resp))
		frame[0] = byte(len(resp) >> 8)
		frame[1] = byte(len(resp))
		copy(frame[2:], resp)
		if _, err := c.Write(frame); err != nil {
			return
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	}
}

func (s *BridgeDNSServer) handleQuery(raw []byte, isTCP bool) ([]byte, error) {
	var msg dnsmessage.Message
	if err := msg.Unpack(raw); err != nil {
		return nil, err
	}
	if msg.Response || len(msg.Questions) != 1 {
		return nil, errors.New("cni: unsupported dns query")
	}
	q := msg.Questions[0]
	qname := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))

	s.mu.RLock()
	ip, found := s.records[qname]
	isInternal := s.isInternalNameLocked(qname)
	allowInternet := s.allowInternet
	upstreams := append([]string(nil), s.upstreams...)
	ttl := s.ttl
	parentCtx := s.ctx
	s.mu.RUnlock()
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	if isInternal {
		if !found {
			return buildDNSResponse(msg, q, qname, nil, ttl, true, dnsmessage.RCodeNameError)
		}
		if q.Type != dnsmessage.TypeA {
			// Authoritative NODATA for AAAA / other record types on internal IPv4 names.
			return buildDNSResponse(msg, q, qname, nil, ttl, true, dnsmessage.RCodeSuccess)
		}
		return buildDNSResponse(msg, q, qname, []net.IP{ip}, ttl, true, dnsmessage.RCodeSuccess)
	}

	if !allowInternet {
		return buildDNSResponse(msg, q, qname, nil, ttl, false, dnsmessage.RCodeRefused)
	}

	return forwardRawDNS(parentCtx, raw, upstreams, isTCP)
}

func (s *BridgeDNSServer) isInternalNameLocked(qname string) bool {
	if strings.HasSuffix(qname, ".local") || qname == "local" {
		return true
	}
	if s.networkName != "" {
		suffix := "." + s.networkName + ".internal"
		if strings.HasSuffix(qname, suffix) || qname == s.networkName+".internal" {
			return true
		}
	}
	if s.dnsZone != "" {
		if qname == s.dnsZone || strings.HasSuffix(qname, "."+s.dnsZone) {
			return true
		}
	}
	return false
}

func forwardRawDNS(parentCtx context.Context, query []byte, upstreams []string, isTCP bool) ([]byte, error) {
	var lastErr error
	for _, upstream := range upstreams {
		ctx, cancel := context.WithTimeout(parentCtx, 3*time.Second)
		d := net.Dialer{Timeout: 2 * time.Second}
		network := "udp"
		if isTCP {
			network = "tcp"
		}
		conn, err := d.DialContext(ctx, network, upstream)
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if isTCP {
			frame := make([]byte, 2+len(query))
			frame[0] = byte(len(query) >> 8)
			frame[1] = byte(len(query))
			copy(frame[2:], query)
			if _, err := conn.Write(frame); err != nil {
				_ = conn.Close()
				lastErr = err
				continue
			}
			var lenBuf [2]byte
			if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
				_ = conn.Close()
				lastErr = err
				continue
			}
			rlen := int(lenBuf[0])<<8 | int(lenBuf[1])
			if rlen == 0 || rlen > 65535 {
				_ = conn.Close()
				lastErr = errors.New("cni: invalid upstream TCP DNS response length")
				continue
			}
			resp := make([]byte, rlen)
			if _, err := io.ReadFull(conn, resp); err != nil {
				_ = conn.Close()
				lastErr = err
				continue
			}
			_ = conn.Close()
			return resp, nil
		}
		if _, err := conn.Write(query); err != nil {
			_ = conn.Close()
			lastErr = err
			continue
		}
		buf := make([]byte, 4096)
		n, err := conn.Read(buf)
		_ = conn.Close()
		if err != nil {
			lastErr = err
			continue
		}
		return buf[:n], nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("cni: no upstream DNS servers configured")
}

func buildDNSResponse(msg dnsmessage.Message, q dnsmessage.Question, qname string, ips []net.IP, ttl uint32, authoritative bool, rcode dnsmessage.RCode) ([]byte, error) {
	hdr := dnsmessage.Header{
		ID:                 msg.Header.ID,
		Response:           true,
		OpCode:             msg.Header.OpCode,
		Authoritative:      authoritative,
		RecursionDesired:   msg.Header.RecursionDesired,
		RecursionAvailable: !authoritative,
		RCode:              rcode,
	}
	b := dnsmessage.NewBuilder(nil, hdr)
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(q); err != nil {
		return nil, err
	}
	if err := b.StartAnswers(); err != nil {
		return nil, err
	}
	if rcode == dnsmessage.RCodeSuccess && q.Type == dnsmessage.TypeA && len(ips) > 0 {
		name, err := dnsmessage.NewName(qname + ".")
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			ip4 := ip.To4()
			if ip4 == nil {
				continue
			}
			var a [4]byte
			copy(a[:], ip4)
			if err := b.AResource(dnsmessage.ResourceHeader{
				Name:  name,
				Type:  dnsmessage.TypeA,
				Class: dnsmessage.ClassINET,
				TTL:   ttl,
			}, dnsmessage.AResource{A: a}); err != nil {
				return nil, err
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

func normalizeDNSLabel(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
		} else if c == '_' || c == ' ' {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// BridgeDNSDesired describes the desired BridgeDNS responder state for one bridge.
type BridgeDNSDesired struct {
	BridgeName    string
	NetworkName   string
	GatewayIP     string
	DNSZone       string
	AllowInternet bool
	Records       []DNSRecord
}

// BridgeDNSManager manages the lifecycle of per-bridge DNS servers.
type BridgeDNSManager struct {
	mu        sync.Mutex
	port      int
	ephemeral bool
	upstreams []string
	servers   map[string]*BridgeDNSServer // bridgeName -> server
}

// NewBridgeDNSManager creates a BridgeDNSManager. When port == 0 and ephemeral is false,
// it defaults to port 53.
func NewBridgeDNSManager(port int, ephemeral bool, upstreams []string) *BridgeDNSManager {
	if port == 0 && !ephemeral {
		port = DefaultBridgeDNSPort
	}
	return &BridgeDNSManager{
		port:      port,
		ephemeral: ephemeral,
		upstreams: append([]string(nil), upstreams...),
		servers:   make(map[string]*BridgeDNSServer),
	}
}

// Reconcile starts, updates, and stops per-bridge DNS responders to match desired.
func (m *BridgeDNSManager) Reconcile(desired []BridgeDNSDesired) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	want := make(map[string]BridgeDNSDesired, len(desired))
	for _, d := range desired {
		if strings.TrimSpace(d.BridgeName) == "" || strings.TrimSpace(d.GatewayIP) == "" {
			continue
		}
		want[d.BridgeName] = d
	}

	// Stop removed bridge DNS servers.
	for br, srv := range m.servers {
		if _, ok := want[br]; !ok {
			_ = srv.Close()
			delete(m.servers, br)
		}
	}

	// Start or update desired bridge DNS servers.
	for br, d := range want {
		srv, exists := m.servers[br]
		if exists && srv.gatewayIP.String() != strings.TrimSpace(d.GatewayIP) {
			_ = srv.Close()
			delete(m.servers, br)
			exists = false
		}
		if !exists {
			newSrv, err := NewBridgeDNSServer(BridgeDNSConfig{
				GatewayIP:      d.GatewayIP,
				Port:           m.port,
				AllowEphemeral: m.ephemeral,
				NetworkName:    d.NetworkName,
				DNSZone:        d.DNSZone,
				AllowInternet:  d.AllowInternet,
				Upstreams:      m.upstreams,
			})
			if err != nil {
				return fmt.Errorf("cni: init bridge dns for %s: %w", br, err)
			}
			newSrv.UpdateRecords(d.NetworkName, d.DNSZone, d.Records, d.AllowInternet)
			if err := newSrv.Start(m.port, m.ephemeral); err != nil {
				return fmt.Errorf("cni: start bridge dns for %s: %w", br, err)
			}
			m.servers[br] = newSrv
			continue
		}
		srv.UpdateRecords(d.NetworkName, d.DNSZone, d.Records, d.AllowInternet)
	}

	return nil
}

// Server returns the active BridgeDNSServer for bridgeName, if any.
func (m *BridgeDNSManager) Server(bridgeName string) *BridgeDNSServer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.servers[bridgeName]
}

// Close stops all active BridgeDNS servers.
func (m *BridgeDNSManager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var firstErr error
	for br, srv := range m.servers {
		if err := srv.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(m.servers, br)
	}
	return firstErr
}
