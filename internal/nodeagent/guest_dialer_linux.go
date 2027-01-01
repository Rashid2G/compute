//go:build linux

package nodeagent

import "github.com/Rashid2G/compute/internal/agent"

func newQEMUGuestDialer(cid uint32) (agent.Dialer, error) {
	return agent.KernelVsockDialer{
		CID:  cid,
		Port: agent.DefaultVsockPort,
	}, nil
}
