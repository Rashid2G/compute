package network

import (
	"encoding/binary"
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
	// DefaultDNSPort is the standard DNS listening port on each network bridge gateway.
	DefaultDNSPort = 53

	defaultRecordTTL = 15
	defaultFwdTimout = 2 * time.Second
	maxUDPPacketSize = 1232
)

type netDNSZone struct {
	networkID   string
	networkName string
	gatewayIP   string
	airgapped   bool

	mu      sync.RWMutex
	records map[string]net.IP

	udpConn     net.PacketConn
	tcpListener net.Listener
	wg          sync.WaitGroup
}

func (z *netDNSZone) lookup(qname string) (net.IP, bool) {
	z.mu.RLock()
	ip, ok := z.records[qname]
	z.mu.RUnlock()
	return ip, ok
}

// PerNetworkDNS binds an independent UDP (+ optional TCP) DNS listener on each active
// network bridge's gateway IP. Network identity is strictly bound to the receiving socket,
// eliminating source-IP spoofing across networks.
type PerNetworkDNS struct {
	mu        sync.RWMutex
	port      int
	enableTCP bool
	upstreams []string
	zones     map[string]*netDNSZone
	closed    bool
}

// NewPerNetworkDNS creates a node-local per-network DNS responder listening on port 53
// with optional upstream DNS servers (e.g. "1.1.1.1:53" or "8.8.8.8").
func NewPerNetworkDNS(upstreams []string) *PerNetworkDNS {
	return &PerNetworkDNS{
		port:      DefaultDNSPort,
		upstreams: normalizeUpstreams(upstreams),
		zones:     make(map[string]*netDNSZone),
	}
}

// SetPort sets the listening port for subsequently started network listeners.
// Setting port 0 requests an OS-assigned ephemeral port (useful for unprivileged tests).
func (d *PerNetworkDNS) SetPort(port int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.port = port
}

// SetEnableTCP controls whether StartNetwork also opens a TCP DNS listener.
func (d *PerNetworkDNS) SetEnableTCP(enable bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.enableTCP = enable
}

// SetUpstreams replaces the upstream DNS server list used for external queries on
// non-airgapped networks.
func (d *PerNetworkDNS) SetUpstreams(upstreams []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.upstreams = normalizeUpstreams(upstreams)
}

func normalizeUpstreams(upstreams []string) []string {
	out := make([]string, 0, len(upstreams))
	for _, u := range upstreams {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(u); err != nil {
			u = net.JoinHostPort(u, strconv.Itoa(DefaultDNSPort))
		}
		out = append(out, u)
	}
	return out
}

func normalizeDNSName(s string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
}

// StartNetwork binds a UDP (and optionally TCP) DNS socket to <gatewayIP>:<port>
// for the given network and begins serving queries. Returns the bound address.
func (d *PerNetworkDNS) StartNetwork(networkID, networkName, gatewayIP string, airgapped bool) (string, error) {
	if strings.TrimSpace(networkID) == "" {
		return "", errors.New("dns: networkID cannot be empty")
	}
	ip := net.ParseIP(gatewayIP).To4()
	if ip == nil {
		return "", fmt.Errorf("dns: invalid IPv4 gatewayIP %q", gatewayIP)
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return "", errors.New("dns: responder is closed")
	}
	port := d.port
	enableTCP := d.enableTCP
	z, exists := d.zones[networkID]
	if !exists {
		z = &netDNSZone{
			networkID:   networkID,
			networkName: normalizeDNSName(networkName),
			gatewayIP:   ip.String(),
			airgapped:   airgapped,
			records:     make(map[string]net.IP),
		}
		d.zones[networkID] = z
	} else {
		z.mu.Lock()
		if networkName != "" {
			z.networkName = normalizeDNSName(networkName)
		}
		z.gatewayIP = ip.String()
		z.airgapped = airgapped
		z.mu.Unlock()
		if z.udpConn != nil {
			addr := z.udpConn.LocalAddr().String()
			d.mu.Unlock()
			return addr, nil
		}
	}
	d.mu.Unlock()

	bindAddr := net.JoinHostPort(ip.String(), strconv.Itoa(port))
	udpConn, err := net.ListenPacket("udp4", bindAddr)
	if err != nil {
		return "", fmt.Errorf("dns: udp listen %s for network %s: %w", bindAddr, networkID, err)
	}
	actualAddr := udpConn.LocalAddr().String()

	var tcpListener net.Listener
	if enableTCP {
		tcpListener, err = net.Listen("tcp4", actualAddr)
		if err != nil {
			_ = udpConn.Close()
			return "", fmt.Errorf("dns: tcp listen %s for network %s: %w", actualAddr, networkID, err)
		}
	}

	z.mu.Lock()
	z.udpConn = udpConn
	z.tcpListener = tcpListener
	z.mu.Unlock()

	z.wg.Add(1)
	go d.serveUDP(z, udpConn)

	if tcpListener != nil {
		z.wg.Add(1)
		go d.serveTCP(z, tcpListener)
	}

	return actualAddr, nil
}

// StopNetwork stops DNS listeners for networkID and removes its zone state.
func (d *PerNetworkDNS) StopNetwork(networkID string) error {
	d.mu.Lock()
	z, ok := d.zones[networkID]
	if ok {
		delete(d.zones, networkID)
	}
	d.mu.Unlock()
	if !ok {
		return nil
	}
	return stopZone(z)
}

func stopZone(z *netDNSZone) error {
	z.mu.Lock()
	udpConn := z.udpConn
	tcpListener := z.tcpListener
	z.udpConn = nil
	z.tcpListener = nil
	z.mu.Unlock()

	var firstErr error
	if udpConn != nil {
		if err := udpConn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			firstErr = err
		}
	}
	if tcpListener != nil {
		if err := tcpListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) && firstErr == nil {
			firstErr = err
		}
	}
	z.wg.Wait()
	return firstErr
}

// Close shuts down all active per-network DNS listeners.
func (d *PerNetworkDNS) Close() error {
	d.mu.Lock()
	d.closed = true
	zones := make([]*netDNSZone, 0, len(d.zones))
	for _, z := range d.zones {
		zones = append(zones, z)
	}
	d.zones = make(map[string]*netDNSZone)
	d.mu.Unlock()

	var firstErr error
	for _, z := range zones {
		if err := stopZone(z); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// SetAirgapped updates the airgap flag for networkID.
func (d *PerNetworkDNS) SetAirgapped(networkID string, airgapped bool) {
	d.mu.RLock()
	z, ok := d.zones[networkID]
	d.mu.RUnlock()
	if !ok {
		return
	}
	z.mu.Lock()
	z.airgapped = airgapped
	z.mu.Unlock()
}

// SyncRecords atomically replaces the A records for networkID.
// For each entry (name -> ipv4), it registers:
//   - <name>
//   - <name>.<networkName>
//   - <name>.<networkName>.internal
func (d *PerNetworkDNS) SyncRecords(networkID, networkName string, records map[string]string) {
	netName := normalizeDNSName(networkName)
	next := make(map[string]net.IP, len(records)*3)

	for rawName, rawIP := range records {
		name := normalizeDNSName(rawName)
		if name == "" {
			continue
		}
		ip := net.ParseIP(strings.TrimSpace(rawIP)).To4()
		if ip == nil {
			continue
		}
		next[name] = ip
		if netName != "" {
			next[name+"."+netName] = ip
			next[name+"."+netName+".internal"] = ip
		}
	}

	d.mu.Lock()
	z, ok := d.zones[networkID]
	if !ok {
		z = &netDNSZone{
			networkID:   networkID,
			networkName: netName,
			records:     next,
		}
		d.zones[networkID] = z
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()

	z.mu.Lock()
	if netName != "" {
		z.networkName = netName
	}
	z.records = next
	z.mu.Unlock()
}

// LocalAddr returns the bound UDP address for networkID, if running.
func (d *PerNetworkDNS) LocalAddr(networkID string) (string, bool) {
	d.mu.RLock()
	z, ok := d.zones[networkID]
	d.mu.RUnlock()
	if !ok {
		return "", false
	}
	z.mu.RLock()
	conn := z.udpConn
	z.mu.RUnlock()
	if conn == nil {
		return "", false
	}
	return conn.LocalAddr().String(), true
}

func (d *PerNetworkDNS) serveUDP(z *netDNSZone, conn net.PacketConn) {
	defer z.wg.Done()
	buf := make([]byte, maxUDPPacketSize)
	for {
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		req := make([]byte, n)
		copy(req, buf[:n])
		if resp := d.handleQuery(z, req); len(resp) > 0 {
			_, _ = conn.WriteTo(resp, addr)
		}
	}
}

func (d *PerNetworkDNS) serveTCP(z *netDNSZone, ln net.Listener) {
	defer z.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		z.wg.Add(1)
		go func(c net.Conn) {
			defer z.wg.Done()
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			var lenBuf [2]byte
			if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
				return
			}
			msgLen := int(binary.BigEndian.Uint16(lenBuf[:]))
			if msgLen <= 0 || msgLen > 4096 {
				return
			}
			req := make([]byte, msgLen)
			if _, err := io.ReadFull(c, req); err != nil {
				return
			}
			resp := d.handleQuery(z, req)
			if len(resp) == 0 || len(resp) > 65535 {
				return
			}
			binary.BigEndian.PutUint16(lenBuf[:], uint16(len(resp)))
			_, _ = c.Write(lenBuf[:])
			_, _ = c.Write(resp)
		}(conn)
	}
}

func (d *PerNetworkDNS) handleQuery(z *netDNSZone, req []byte) []byte {
	var p dnsmessage.Parser
	hdr, err := p.Start(req)
	if err != nil {
		return nil
	}
	if hdr.Response {
		return nil
	}
	q, err := p.Question()
	if err != nil {
		return buildRCodeResponse(hdr, dnsmessage.Question{}, dnsmessage.RCodeFormatError, false)
	}
	if hdr.OpCode != 0 {
		return buildRCodeResponse(hdr, q, dnsmessage.RCodeNotImplemented, false)
	}

	qname := normalizeDNSName(q.Name.String())

	z.mu.RLock()
	ip, found := z.records[qname]
	airgapped := z.airgapped
	z.mu.RUnlock()

	if found {
		if q.Type == dnsmessage.TypeA || q.Type == dnsmessage.TypeALL {
			return buildAResponse(hdr, q, ip)
		}
		// Known local name, non-A query type -> authoritative NODATA.
		return buildRCodeResponse(hdr, q, dnsmessage.RCodeSuccess, true)
	}

	// Never forward airgapped networks, single-label names, or .internal names.
	if airgapped || isLocalOnlyName(qname) {
		return buildRCodeResponse(hdr, q, dnsmessage.RCodeNameError, true)
	}

	d.mu.RLock()
	upstreams := append([]string(nil), d.upstreams...)
	d.mu.RUnlock()

	if len(upstreams) == 0 {
		return buildRCodeResponse(hdr, q, dnsmessage.RCodeNameError, true)
	}

	resp, err := forwardUDPQuery(req, upstreams, defaultFwdTimout)
	if err != nil {
		return buildRCodeResponse(hdr, q, dnsmessage.RCodeServerFailure, false)
	}
	if len(resp) >= 2 {
		// Ensure response transaction ID matches the client query.
		binary.BigEndian.PutUint16(resp[:2], hdr.ID)
	}
	return resp
}

func isLocalOnlyName(qname string) bool {
	if qname == "" {
		return true
	}
	if !strings.Contains(qname, ".") {
		return true
	}
	return qname == "internal" || strings.HasSuffix(qname, ".internal")
}

func forwardUDPQuery(req []byte, upstreams []string, timeout time.Duration) ([]byte, error) {
	var lastErr error
	buf := make([]byte, maxUDPPacketSize)
	for _, upstream := range upstreams {
		conn, err := net.DialTimeout("udp", upstream, timeout)
		if err != nil {
			lastErr = err
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(timeout))
		if _, err := conn.Write(req); err != nil {
			_ = conn.Close()
			lastErr = err
			continue
		}
		n, err := conn.Read(buf)
		_ = conn.Close()
		if err != nil {
			lastErr = err
			continue
		}
		out := make([]byte, n)
		copy(out, buf[:n])
		return out, nil
	}
	if lastErr == nil {
		lastErr = errors.New("dns: no upstream servers configured")
	}
	return nil, lastErr
}

func buildAResponse(hdr dnsmessage.Header, q dnsmessage.Question, ip net.IP) []byte {
	ip4 := ip.To4()
	if ip4 == nil {
		return buildRCodeResponse(hdr, q, dnsmessage.RCodeNameError, true)
	}
	var ipv4 [4]byte
	copy(ipv4[:], ip4)

	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 hdr.ID,
		Response:           true,
		Authoritative:      true,
		RecursionDesired:   hdr.RecursionDesired,
		RecursionAvailable: true,
		RCode:              dnsmessage.RCodeSuccess,
	})
	_ = b.StartQuestions()
	_ = b.Question(q)
	_ = b.StartAnswers()
	_ = b.AResource(
		dnsmessage.ResourceHeader{
			Name:  q.Name,
			Type:  dnsmessage.TypeA,
			Class: dnsmessage.ClassINET,
			TTL:   defaultRecordTTL,
		},
		dnsmessage.AResource{A: ipv4},
	)
	out, err := b.Finish()
	if err != nil {
		return nil
	}
	return out
}

func buildRCodeResponse(hdr dnsmessage.Header, q dnsmessage.Question, rcode dnsmessage.RCode, authoritative bool) []byte {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 hdr.ID,
		Response:           true,
		Authoritative:      authoritative,
		RecursionDesired:   hdr.RecursionDesired,
		RecursionAvailable: true,
		RCode:              rcode,
	})
	if q.Name.Length > 0 {
		_ = b.StartQuestions()
		_ = b.Question(q)
	}
	out, err := b.Finish()
	if err != nil {
		return nil
	}
	return out
}
