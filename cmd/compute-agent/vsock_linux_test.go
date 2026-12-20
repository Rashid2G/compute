//go:build linux

package main

import (
	"errors"
	"testing"
	"time"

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
