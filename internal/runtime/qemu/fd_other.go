//go:build !linux

package qemu

import (
	"errors"
	"os"
	"syscall"
)

// OpenTAP is only supported on Linux.
func OpenTAP(_ string) (*os.File, error) {
	return nil, errors.New("TAP device requires Linux")
}

// OpenVhostVsock is only supported on Linux.
func OpenVhostVsock() (*os.File, error) {
	return nil, errors.New("vhost-vsock requires Linux")
}

func defaultProcessAlive(_ int) bool {
	return false
}

func defaultSignalProcess(_ int, _ syscall.Signal) error {
	return errors.New("process signaling unsupported on this platform")
}
