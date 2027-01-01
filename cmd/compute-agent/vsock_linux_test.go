//go:build linux

package main

import (
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"golang.org/x/sys/unix"
)

func TestListenVsock_BindAndCloseUnblocksAccept(t *testing.T) {
	ln, err := listenVsock(unix.VMADDR_PORT_ANY)
	if err != nil {
		if errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EPROTONOSUPPORT) {
			t.Skipf("kernel lacks AF_VSOCK support: %v", err)
		}
		t.Fatalf("listenVsock failed: %v", err)
	}
	if ln.Addr().Network() != "vsock" {
		t.Fatalf("Addr().Network() = %q, want vsock", ln.Addr().Network())
	}

	acceptErrCh := make(chan error, 1)
	go func() {
		conn, aerr := ln.Accept()
		if conn != nil {
			_ = conn.Close()
		}
		acceptErrCh <- aerr
	}()

	time.Sleep(50 * time.Millisecond)
	if err := ln.Close(); err != nil {
		t.Fatalf("ln.Close() failed: %v", err)
	}

	select {
	case aerr := <-acceptErrCh:
		if aerr == nil {
			t.Fatalf("expected Accept to return error after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Accept to unblock after Close")
	}
}

func TestOpenAgentListenerDisablesTCPFallbackWhenZero(t *testing.T) {
	failVsock := func(uint32) (net.Listener, error) {
		return nil, errors.New("vsock unsupported")
	}
	// P1 #31: -tcp-port=0 must NOT bind a TCP listener.
	ln, _, err := openAgentListener(1024, 0, failVsock)
	if err == nil {
		_ = ln.Close()
		t.Fatalf("expected error when vsock fails and tcpFallback=0, got active listener")
	}
}

func TestReapZombiesDoesNotRaceWithAgentExec(t *testing.T) {
	// P0 #10: Concurrent PID-1 zombie reaping must never steal tracked os/exec
	// children from cmd.Wait() (which previously caused ECHILD / exitCode=1).
	stop := make(chan struct{})
	var reaperWG sync.WaitGroup
	reaperWG.Add(1)
	go func() {
		defer reaperWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
				reapUntrackedZombiesOnce()
				time.Sleep(1 * time.Millisecond)
			}
		}
	}()

	srv := agent.NewServer()
	for i := 0; i < 30; i++ {
		res := srv.Dispatch(agent.Request{
			Action: agent.ActionExec,
			Cmd:    []string{"/bin/true"},
		})
		if res.Status != agent.StatusOK || res.ExitCode != 0 {
			close(stop)
			reaperWG.Wait()
			t.Fatalf("iteration %d: exec /bin/true failed (reaper race!): status=%s exit=%d stderr=%q",
				i, res.Status, res.ExitCode, res.Stderr)
		}
	}

	close(stop)
	reaperWG.Wait()
}
