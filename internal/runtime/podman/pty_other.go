//go:build !linux

package podman

import (
	"context"
	"io"
)

func startInteractivePTY(_ context.Context, _ CommandSpec) (io.ReadWriteCloser, error) {
	return nil, io.ErrClosedPipe
}
