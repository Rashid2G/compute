//go:build linux

package qemu

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	tunDevicePath = "/dev/net/tun"
	vhostVsockDev = "/dev/vhost-vsock"
)

// OpenTAP opens /dev/net/tun and attaches to the named TAP interface (IFF_TAP|IFF_NO_PI)
// so the resulting file descriptor can be passed to QEMU via cmd.ExtraFiles before
// dropping privileges with -runas.
func OpenTAP(name string) (*os.File, error) {
	if len(name) == 0 || len(name) >= unix.IFNAMSIZ {
		return nil, fmt.Errorf("invalid TAP interface name %q", name)
	}

	f, err := os.OpenFile(tunDevicePath, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", tunDevicePath, err)
	}

	var req [unix.IFNAMSIZ + 24]byte
	copy(req[:unix.IFNAMSIZ], name)
	// uint16 flags right after ifr_name in struct ifreq (host byte order, little-endian on amd64/arm64).
	flags := uint16(unix.IFF_TAP | unix.IFF_NO_PI)
	*(*uint16)(unsafe.Pointer(&req[unix.IFNAMSIZ])) = flags

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(unix.TUNSETIFF), uintptr(unsafe.Pointer(&req[0])))
	if errno != 0 {
		_ = f.Close()
		return nil, fmt.Errorf("TUNSETIFF %q: %w", name, errno)
	}

	return f, nil
}

// OpenVhostVsock opens /dev/vhost-vsock so the resulting file descriptor can be
// passed to QEMU via cmd.ExtraFiles (-device vhost-vsock-pci,...,vhostfd=N).
func OpenVhostVsock() (*os.File, error) {
	f, err := os.OpenFile(vhostVsockDev, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", vhostVsockDev, err)
	}
	return f, nil
}

func defaultProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func defaultSignalProcess(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	return syscall.Kill(pid, sig)
}
