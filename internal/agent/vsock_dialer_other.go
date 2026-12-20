//go:build !linux

package agent

import (
	"context"
	"errors"
	"net"
)

// KernelVsockDialer connects directly to a guest VM's compute-agent using the
// Linux kernel AF_VSOCK socket family.
type KernelVsockDialer struct {
	CID  uint32
	Port uint32
}

// Dial returns an error on non-Linux platforms where AF_VSOCK is unavailable.
func (d KernelVsockDialer) Dial(_ context.Context) (net.Conn, error) {
	return nil, errors.New("AF_VSOCK requires Linux")
}
