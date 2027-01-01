//go:build !linux

package podman

import (
	"context"
	"errors"

	"github.com/Rashid2G/compute/internal/cri"
)

// NetNSAttacher attaches/detaches a CNI veth pair to a container's network namespace.
type NetNSAttacher interface {
	AttachToPID(ctx context.Context, sandboxID string, pid int, netCfg cri.NetworkAttachment) (hostVeth string, err error)
	Detach(ctx context.Context, hostVeth string) error
}

type noopNetNSAttacher struct{}

// NewNetNSAttacher returns a stub implementation on non-Linux hosts.
func NewNetNSAttacher() NetNSAttacher {
	return &noopNetNSAttacher{}
}

func (a *noopNetNSAttacher) AttachToPID(_ context.Context, _ string, _ int, _ cri.NetworkAttachment) (string, error) {
	return "", errors.New("podman: CNI netns attachment is only supported on Linux")
}

func (a *noopNetNSAttacher) Detach(_ context.Context, _ string) error {
	return nil
}
