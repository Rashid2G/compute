//go:build linux

package main

import (
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type vsockAddr struct {
	cid  uint32
	port uint32
}

func (a vsockAddr) Network() string { return "vsock" }
func (a vsockAddr) String() string  { return fmt.Sprintf("vsock(%d:%d)", a.cid, a.port) }

type vsockListener struct {
	file *os.File
	addr vsockAddr
	once sync.Once
}

func listenVsock(port uint32) (net.Listener, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("socket(AF_VSOCK) failed: %w", err)
	}

	sa := &unix.SockaddrVM{
		CID:  unix.VMADDR_CID_ANY,
		Port: port,
	}

	if err := unix.Bind(fd, sa); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("bind vsock failed: %w", err)
	}

	if err := unix.Listen(fd, 128); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("listen vsock failed: %w", err)
	}

	file := os.NewFile(uintptr(fd), fmt.Sprintf("vsock-listener:%d", port))
	return &vsockListener{
		file: file,
		addr: vsockAddr{cid: unix.VMADDR_CID_ANY, port: port},
	}, nil
}

func (l *vsockListener) Accept() (net.Conn, error) {
	rc, err := l.file.SyscallConn()
	if err != nil {
		return nil, err
	}

	var (
		nfd       int
		rsa       unix.Sockaddr
		acceptErr error
	)
	if err := rc.Read(func(fd uintptr) bool {
		for {
			nfd, rsa, acceptErr = unix.Accept4(int(fd), unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
			if acceptErr == unix.EINTR {
				continue
			}
			if acceptErr == unix.EAGAIN || acceptErr == unix.EWOULDBLOCK {
				return false
			}
			return true
		}
	}); err != nil {
		return nil, err
	}
	if acceptErr != nil {
		return nil, &net.OpError{Op: "accept", Net: "vsock", Addr: l.addr, Err: acceptErr}
	}

	var remoteAddr vsockAddr
	if vmAddr, ok := rsa.(*unix.SockaddrVM); ok {
		remoteAddr = vsockAddr{cid: vmAddr.CID, port: vmAddr.Port}
	}

	connFile := os.NewFile(uintptr(nfd), fmt.Sprintf("vsock-conn:%d:%d", remoteAddr.cid, remoteAddr.port))
	return &vsockConn{
		file:   connFile,
		local:  l.addr,
		remote: remoteAddr,
	}, nil
}

func (l *vsockListener) Close() error {
	var err error
	l.once.Do(func() {
		err = l.file.Close()
	})
	return err
}

func (l *vsockListener) Addr() net.Addr {
	return l.addr
}

type vsockConn struct {
	file   *os.File
	local  net.Addr
	remote net.Addr
}

func (c *vsockConn) Read(b []byte) (int, error)         { return c.file.Read(b) }
func (c *vsockConn) Write(b []byte) (int, error)        { return c.file.Write(b) }
func (c *vsockConn) Close() error                       { return c.file.Close() }
func (c *vsockConn) LocalAddr() net.Addr                { return c.local }
func (c *vsockConn) RemoteAddr() net.Addr               { return c.remote }
func (c *vsockConn) SetDeadline(t time.Time) error      { return c.file.SetDeadline(t) }
func (c *vsockConn) SetReadDeadline(t time.Time) error  { return c.file.SetReadDeadline(t) }
func (c *vsockConn) SetWriteDeadline(t time.Time) error { return c.file.SetWriteDeadline(t) }
