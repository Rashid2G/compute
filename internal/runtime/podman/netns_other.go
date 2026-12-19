//go:build !linux

package podman

import (
	"context"

	"github.com/Rashid2G/compute/internal/runtime"
)

type stubNetNSManager struct{}

// NewNetNSManager returns a stub NetNSManager for non-Linux platforms.
func NewNetNSManager() NetNSManager {
	return &stubNetNSManager{}
}

func (s *stubNetNSManager) CreateAndAttach(_ context.Context, _ string, _ runtime.NetAttachment) (string, string, error) {
	return "", "", errNetNSUnsupported
}

func (s *stubNetNSManager) Cleanup(_ context.Context, _ string, _ string) error {
	return nil
}
