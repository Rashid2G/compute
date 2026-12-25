//go:build !unix

package agent

import (
	"errors"
	"os/exec"
	"strings"
)

// ResolvedUser holds user metadata resolved from a Request.User specification.
type ResolvedUser struct {
	Uid      uint32
	Gid      uint32
	Groups   []uint32
	Username string
	HomeDir  string
}

func ResolveUserCredential(spec string) (*ResolvedUser, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, nil
	}
	return nil, errors.New("user credential switching not supported on this platform")
}

func applyUserCredential(cmd *exec.Cmd, req Request) error {
	if strings.TrimSpace(req.User) == "" {
		return nil
	}
	return errors.New("user credential switching not supported on this platform")
}
