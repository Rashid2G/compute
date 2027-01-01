//go:build !linux

package nodeagent

import (
	"errors"

	"github.com/Rashid2G/compute/internal/agent"
)

func newQEMUGuestDialer(_ uint32) (agent.Dialer, error) {
	return nil, errors.New("qemu AF_VSOCK guest agent dialer is only supported on Linux")
}
