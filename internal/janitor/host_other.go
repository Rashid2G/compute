//go:build !linux

package janitor

import (
	"context"
	"errors"
)

// StubHostOps is a no-op network/process HostOps for non-Linux development hosts.
type StubHostOps struct {
	localFSOps
}

// DefaultHostOps returns the platform's default HostOps implementation.
func DefaultHostOps() HostOps {
	return &StubHostOps{}
}

func (StubHostOps) ListInterfaces(_ context.Context) ([]string, error) {
	return nil, nil
}

func (StubHostOps) DeleteInterface(_ context.Context, _ string) error {
	return errors.New("janitor: interface deletion not supported on this platform")
}

func (StubHostOps) IsProcessAlive(_ int) bool {
	return false
}

func (StubHostOps) KillProcess(_ int) error {
	return nil
}
