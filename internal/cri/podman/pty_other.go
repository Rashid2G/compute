//go:build !linux

package podman

import (
	"context"
	"errors"
	"io"
)

// PTYStream is an interactive PTY stream supporting terminal resize.
type PTYStream interface {
	io.ReadWriteCloser
	Resize(rows, cols uint16) error
}

func startInteractivePTY(_ context.Context, _ string, _ []string, _, _ uint16) (PTYStream, error) {
	return nil, errors.New("podman: interactive PTY is only supported on Linux")
}
