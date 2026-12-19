package network

import (
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func queryUDP(t *testing.T, serverAddr, qname string, qtype dnsmessage.Type) (dnsmessage.RCode, []net.IP) {
	t.Helper()
	if qname != "" && qname[len(qname)-1] != '.' {
		qname += "."
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:               0x1234,
		RecursionDesired: true,
	})
	if err := b.StartQuestions(); err != nil {
		t.Fatalf("StartQuestions: %v", err)
	}
	if err := b.Question(dnsmessage.Question{
		Name:  dnsmessage.MustNewName(qname),
		Type:  qtype,
		Class: dnsmessage.ClassINET,
	}); err != nil {
		t.Fatalf("Question: %v", err)
	}
	req, err := b.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}

	conn, err := net.DialTimeout("udp4", serverAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("Dial UDP %s: %v", serverAddr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	if _, err := conn.Write(req); err != nil {
		t.Fatalf("Write query: %v", err)
	}
	buf := make([]byte, 1232)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("Read response from %s for %s: %v", serverAddr, qname, err)
	}

	return parseDNSResponse(t, buf[:n])
}

func queryTCP(t *testing.T, serverAddr, qname string) (dnsmessage.RCode, []net.IP) {
	t.Helper()
	if qname != "" && qname[len(qname)-1] != '.' {
		qname += "."
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 0x5678, RecursionDesired: true})
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{
		Name:  dnsmessage.MustNewName(qname),
		Type:  dnsmessage.TypeA,
		Class: dnsmessage.ClassINET,
	})
	req, err := b.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}

	conn, err := net.DialTimeout("tcp4", serverAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("Dial TCP %s: %v", serverAddr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], uint16(len(req)))
	if _, err := conn.Write(append(lenBuf[:], req...)); err != nil {
		t.Fatalf("Write TCP query: %v", err)
	}
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		t.Fatalf("Read TCP length: %v", err)
	}
	resp := make([]byte, binary.BigEndian.Uint16(lenBuf[:]))
	if _, err := io.ReadFull(conn, resp); err != nil {
		t.Fatalf("Read TCP payload: %v", err)
	}
	return parseDNSResponse(t, resp)
}

func parseDNSResponse(t *testing.T, raw []byte) (dnsmessage.RCode, []net.IP) {
	t.Helper()
	var p dnsmessage.Parser
	hdr, err := p.Start(raw)
	if err != nil {
		t.Fatalf("Parser.Start: %v", err)
	}
	if err := p.SkipAllQuestions(); err != nil {
		t.Fatalf("SkipAllQuestions: %v", err)
	}
	var ips []net.IP
	for {
		ah, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err != nil {
			t.Fatalf("AnswerHeader: %v", err)
		}
		if ah.Type == dnsmessage.TypeA {
			ar, err := p.AResource()
			if err != nil {
				t.Fatalf("AResource: %v", err)
			}
			ips = append(ips, net.IP(ar.A[:]))
		} else {
			if err := p.SkipAnswer(); err != nil {
				t.Fatalf("SkipAnswer: %v", err)
			}
		}
	}
	return hdr.RCode, ips
}

func startMockUpstream(t *testing.T, answerIP net.IP) (addr string, hits *atomic.Int64, stop func()) {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mock upstream listen: %v", err)
	}
	var count atomic.Int64
	go func() {
		buf := make([]byte, 1232)
		for {
			n, raddr, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			count.Add(1)
			var p dnsmessage.Parser
			hdr, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			resp := buildAResponse(hdr, q, answerIP)
			_, _ = conn.WriteTo(resp, raddr)
		}
	}()
	return conn.LocalAddr().String(), &count, func() { _ = conn.Close() }
}

func TestPerNetworkDNS_ResolutionIsolationLiveUpdateAndAirgap(t *testing.T) {
	upstreamAddr, upstreamHits, stopUpstream := startMockUpstream(t, net.ParseIP("93.184.216.34"))
	defer stopUpstream()

	dns := NewPerNetworkDNS([]string{upstreamAddr})
	dns.SetPort(0)
	dns.SetEnableTCP(true)
	defer dns.Close()

	addrA, err := dns.StartNetwork("net-a", "app-net", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("StartNetwork net-a: %v", err)
	}
	addrB, err := dns.StartNetwork("net-b", "other-net", "127.0.0.1", true) // airgapped
	if err != nil {
		t.Fatalf("StartNetwork net-b: %v", err)
	}

	dns.SyncRecords("net-a", "app-net", map[string]string{
		"db": "10.64.1.10",
	})
	dns.SyncRecords("net-b", "other-net", map[string]string{
		"cache": "10.64.2.20",
	})

	// (a) Resolve db, db.app-net, db.app-net.internal on net-a
	for _, name := range []string{"db", "db.app-net", "db.app-net.internal"} {
		rcode, ips := queryUDP(t, addrA, name, dnsmessage.TypeA)
		if rcode != dnsmessage.RCodeSuccess || len(ips) != 1 || !ips[0].Equal(net.ParseIP("10.64.1.10")) {
			t.Errorf("net-a query %q: got rcode=%v ips=%v, want NOERROR [10.64.1.10]", name, rcode, ips)
		}
	}

	// Verify TCP listener works too.
	rcode, ips := queryTCP(t, addrA, "db.app-net.internal")
	if rcode != dnsmessage.RCodeSuccess || len(ips) != 1 || !ips[0].Equal(net.ParseIP("10.64.1.10")) {
		t.Errorf("net-a TCP query: got rcode=%v ips=%v, want NOERROR [10.64.1.10]", rcode, ips)
	}

	// (b) Network isolation: net-b cannot resolve net-a's names -> NXDOMAIN
	for _, name := range []string{"db", "db.app-net", "db.app-net.internal"} {
		rcode, _ := queryUDP(t, addrB, name, dnsmessage.TypeA)
		if rcode != dnsmessage.RCodeNameError {
			t.Errorf("net-b isolation query %q: got rcode=%v, want NXDOMAIN", name, rcode)
		}
	}
	// And net-a cannot resolve net-b's names (and must not forward local-only names upstream).
	for _, name := range []string{"cache", "cache.other-net.internal"} {
		rcode, _ := queryUDP(t, addrA, name, dnsmessage.TypeA)
		if rcode != dnsmessage.RCodeNameError {
			t.Errorf("net-a isolation query %q: got rcode=%v, want NXDOMAIN", name, rcode)
		}
	}
	if got := upstreamHits.Load(); got != 0 {
		t.Errorf("local/internal queries leaked to upstream %d times", got)
	}

	// (c) Live updates via SyncRecords
	dns.SyncRecords("net-a", "app-net", map[string]string{
		"db":  "10.64.1.99",
		"api": "10.64.1.50",
	})
	rcode, ips = queryUDP(t, addrA, "db.app-net", dnsmessage.TypeA)
	if rcode != dnsmessage.RCodeSuccess || len(ips) != 1 || !ips[0].Equal(net.ParseIP("10.64.1.99")) {
		t.Errorf("updated db.app-net: got rcode=%v ips=%v, want NOERROR [10.64.1.99]", rcode, ips)
	}
	rcode, ips = queryUDP(t, addrA, "api", dnsmessage.TypeA)
	if rcode != dnsmessage.RCodeSuccess || len(ips) != 1 || !ips[0].Equal(net.ParseIP("10.64.1.50")) {
		t.Errorf("new api record: got rcode=%v ips=%v, want NOERROR [10.64.1.50]", rcode, ips)
	}

	// Remove db via SyncRecords -> NXDOMAIN
	dns.SyncRecords("net-a", "app-net", map[string]string{
		"api": "10.64.1.50",
	})
	rcode, _ = queryUDP(t, addrA, "db", dnsmessage.TypeA)
	if rcode != dnsmessage.RCodeNameError {
		t.Errorf("removed db record: got rcode=%v, want NXDOMAIN", rcode)
	}

	// (d) Airgapped mode returns NXDOMAIN for external FQDNs without calling upstream.
	rcode, _ = queryUDP(t, addrB, "example.com", dnsmessage.TypeA)
	if rcode != dnsmessage.RCodeNameError {
		t.Errorf("airgapped external query: got rcode=%v, want NXDOMAIN", rcode)
	}
	if got := upstreamHits.Load(); got != 0 {
		t.Errorf("airgapped query hit upstream %d times, want 0", got)
	}

	// Non-airgapped network forwards external FQDNs to upstream.
	rcode, ips = queryUDP(t, addrA, "example.com", dnsmessage.TypeA)
	if rcode != dnsmessage.RCodeSuccess || len(ips) != 1 || !ips[0].Equal(net.ParseIP("93.184.216.34")) {
		t.Errorf("forwarded external query: got rcode=%v ips=%v, want NOERROR [93.184.216.34]", rcode, ips)
	}
	if got := upstreamHits.Load(); got != 1 {
		t.Errorf("expected 1 upstream hit, got %d", got)
	}
}
