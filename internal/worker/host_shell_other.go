//go:build !linux

package worker

import (
	"context"
	"runtime"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/google/uuid"
)

type clientShell struct{}

func (c *Client) closeAllShells() {}

func (c *Client) handleShellOpen(ctx context.Context, open api.WorkerShellOpen) {
	if open.SessionID == "" {
		return
	}
	_ = c.send(ctx, api.WorkerShellClose{
		WorkerMessage: api.WorkerMessage{
			Version:  ProtocolVersion,
			Type:     "worker.shell.close",
			ID:       uuid.NewString(),
			WorkerID: c.WorkerID(),
		},
		SessionID: open.SessionID,
		ExitCode:  1,
		Error:     "host PTY shell is only supported on Linux workers (current OS: " + runtime.GOOS + ")",
	})
}

func (c *Client) handleShellData(api.WorkerShellData)     {}
func (c *Client) handleShellResize(api.WorkerShellResize) {}
func (c *Client) handleShellClose(api.WorkerShellClose)   {}
