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
		if !errors.Is(err, unix.EINPROGRESS) && !errors.Is(err, unix.EALREADY) {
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
	defer f.Close()

	conn, err := net.FileConn(f)
	if err != nil {
		return nil, fmt.Errorf("%w (cid=%d port=%d): FileConn: %v", ErrVsockConnect, d.CID, port, err)
	}
	return conn, nil
}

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
