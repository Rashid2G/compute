package agent

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"time"
)

// Dialer establishes a transparent byte-stream connection to compute-agent
// running inside a guest VM.
type Dialer interface {
	Dial(ctx context.Context) (net.Conn, error)
}

// FirecrackerUDSDialer connects to Firecracker's host-side virtio-vsock Unix
// Domain Socket and performs the host-to-guest "CONNECT <port>\n" handshake.
type FirecrackerUDSDialer struct {
	UDSPath string
	Port    int
}

// Dial connects to Firecracker's host vsock UDS and completes the CONNECT handshake.
func (fd FirecrackerUDSDialer) Dial(ctx context.Context) (net.Conn, error) {
	port := fd.Port
	if port <= 0 {
		port = DefaultVsockPort
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", fd.UDSPath)
	if err != nil {
		return nil, fmt.Errorf("%w (%s): %v", ErrVsockConnect, fd.UDSPath, err)
	}

	// Honor caller context deadline during the CONNECT handshake so a stalled
	// hypervisor socket cannot block ReadString indefinitely.
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	// Step 1: Host sends "CONNECT <port>\n"
	cmd := fmt.Sprintf("CONNECT %d\n", port)
	if _, err := conn.Write([]byte(cmd)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: failed to write CONNECT command: %v", ErrHandshake, err)
	}

	// Step 2: Firecracker replies "OK <local_port>\n"
	reader := bufio.NewReader(conn)
	ack, err := reader.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: failed to read CONNECT response: %v", ErrHandshake, err)
	}

	ackTrim := strings.TrimSpace(ack)
	if !strings.HasPrefix(ackTrim, "OK") {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: server rejected connection with '%s'", ErrHandshake, ackTrim)
	}

	// Clear handshake deadline; callers (roundTrip / ExecStream) manage stream deadlines.
	_ = conn.SetDeadline(time.Time{})

	// The connection is now a transparent, full-duplex byte stream to compute-agent in guest!
	return conn, nil
}
