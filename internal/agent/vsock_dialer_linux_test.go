//go:build linux

package agent

import (
	"bytes"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestQA05_VsockConnWrapDoesNotUseFileConn(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("Socketpair failed: %v", err)
	}
	f0 := os.NewFile(uintptr(fds[0]), "vsock-test-0")
	f1 := os.NewFile(uintptr(fds[1]), "vsock-test-1")
	c0 := newVsockConn(f0, 3, 1024)
	c1 := newVsockConn(f1, 2, 1024)
	defer c0.Close()
	defer c1.Close()

	if c0.LocalAddr().Network() != "vsock" || c0.RemoteAddr().String() != "vsock(3:1024)" {
		t.Fatalf("unexpected addresses: local=%v remote=%v", c0.LocalAddr(), c0.RemoteAddr())
	}

	if err := c0.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("SetDeadline failed: %v", err)
	}

	want := []byte("hello-qemu-vsock")
	if _, err := c0.Write(want); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	buf := make([]byte, len(want))
	if _, err := c1.Read(buf); err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if !bytes.Equal(buf, want) {
		t.Fatalf("got %q, want %q", buf, want)
	}
}
