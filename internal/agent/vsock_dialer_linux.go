//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// KernelVsockDialer connects directly to a guest VM's compute-agent using the
// Linux kernel AF_VSOCK socket family (used by QEMU vhost-vsock).
type KernelVsockDialer struct {
	CID  uint32
	Port uint32
}

// Dial opens a non-blocking AF_VSOCK stream socket and connects to CID:Port
// while honoring context cancellation and deadlines.
func (d KernelVsockDialer) Dial(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w (cid=%d port=%d): %w", ErrVsockConnect, d.CID, d.Port, err)
	}

	port := d.Port
	if port == 0 {
		port = DefaultVsockPort
	}

	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("%w (cid=%d port=%d): socket: %v", ErrVsockConnect, d.CID, port, err)
	}

	sa := &unix.SockaddrVM{
		CID:  d.CID,
		Port: port,
	}

	err = unix.Connect(fd, sa)
	if err != nil {
		if !errors.Is(err, unix.EINPROGRESS) && !errors.Is(err, unix.EALREADY) && !errors.Is(err, unix.EINTR) {
			_ = unix.Close(fd)
			return nil, fmt.Errorf("%w (cid=%d port=%d): connect: %v", ErrVsockConnect, d.CID, port, err)
		}

		if err := waitVsockConnect(ctx, fd); err != nil {
			_ = unix.Close(fd)
			return nil, fmt.Errorf("%w (cid=%d port=%d): %w", ErrVsockConnect, d.CID, port, err)
		}
	}

	f := os.NewFile(uintptr(fd), fmt.Sprintf("vsock:%d:%d", d.CID, port))
	if f == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("%w (cid=%d port=%d): failed to wrap fd", ErrVsockConnect, d.CID, port)
	}

	return newVsockConn(f, d.CID, port), nil
}

type vsockAddr struct {
	cid  uint32
	port uint32
}

func (a vsockAddr) Network() string { return "vsock" }
func (a vsockAddr) String() string  { return fmt.Sprintf("vsock(%d:%d)", a.cid, a.port) }

// vsockConn wraps a non-blocking AF_VSOCK *os.File as a net.Conn without
// calling net.FileConn (which fails with EAFNOSUPPORT in getsockname on AF_VSOCK).
type vsockConn struct {
	f      *os.File
	local  vsockAddr
	remote vsockAddr
}

func newVsockConn(f *os.File, remoteCID, remotePort uint32) net.Conn {
	return &vsockConn{
		f:      f,
		local:  vsockAddr{cid: unix.VMADDR_CID_HOST, port: 0},
		remote: vsockAddr{cid: remoteCID, port: remotePort},
	}
}

func (c *vsockConn) Read(p []byte) (int, error)         { return c.f.Read(p) }
func (c *vsockConn) Write(p []byte) (int, error)        { return c.f.Write(p) }
func (c *vsockConn) Close() error                       { return c.f.Close() }
func (c *vsockConn) LocalAddr() net.Addr                { return c.local }
func (c *vsockConn) RemoteAddr() net.Addr               { return c.remote }
func (c *vsockConn) SetDeadline(t time.Time) error      { return c.f.SetDeadline(t) }
func (c *vsockConn) SetReadDeadline(t time.Time) error  { return c.f.SetReadDeadline(t) }
func (c *vsockConn) SetWriteDeadline(t time.Time) error { return c.f.SetWriteDeadline(t) }

func waitVsockConnect(ctx context.Context, fd int) error {
	pollFds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		timeoutMS := 100
		if dl, ok := ctx.Deadline(); ok {
			rem := time.Until(dl)
			if rem <= 0 {
				return context.DeadlineExceeded
			}
			if rem < 100*time.Millisecond {
				timeoutMS = int(rem.Milliseconds())
				if timeoutMS <= 0 {
					timeoutMS = 1
				}
			}
		}

		n, err := unix.Poll(pollFds, timeoutMS)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("poll: %w", err)
		}
		if n == 0 {
			continue
		}

		soErr, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		if err != nil {
			return fmt.Errorf("getsockopt SO_ERROR: %w", err)
		}
		if soErr != 0 {
			return fmt.Errorf("connect: %w", unix.Errno(soErr))
		}
		return nil
	}
}
