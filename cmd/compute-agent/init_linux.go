//go:build linux

package main

import (
	"os"
	"os/exec"
	"time"
	"unsafe"

	"github.com/Rashid2G/compute/internal/agent"
	"golang.org/x/sys/unix"
)

func setupGuestEnvironment() {
	// Mount virtual filesystems
	mounts := []struct {
		target string
		fstype string
		flags  uintptr
		data   string
	}{
		{"/proc", "proc", 0, ""},
		{"/sys", "sysfs", 0, ""},
		{"/dev", "devtmpfs", 0, ""},
		{"/dev/pts", "devpts", 0, "gid=5,mode=620"},
		{"/dev/shm", "tmpfs", 0, "mode=1777"},
		{"/run", "tmpfs", 0, "mode=755"},
		{"/tmp", "tmpfs", 0, "mode=1777"},
	}

	for _, m := range mounts {
		_ = os.MkdirAll(m.target, 0755)
		_ = unix.Mount(m.fstype, m.target, m.fstype, m.flags, m.data)
	}

	// Set default hostname only if kernel/init has not already configured one.
	if cur, err := os.Hostname(); err != nil || cur == "" || cur == "(none)" || cur == "localhost" {
		_ = unix.Sethostname([]byte("compute-guest"))
	}

	// Loopback up
	_ = exec.Command("ip", "link", "set", "lo", "up").Run()

	// Default resolv.conf if missing
	if _, err := os.Stat("/etc/resolv.conf"); os.IsNotExist(err) {
		_ = os.WriteFile("/etc/resolv.conf", []byte("nameserver 1.1.1.1\nnameserver 8.8.8.8\n"), 0644)
	}
}

func siginfoPID(info *unix.Siginfo) int {
	offset := uintptr(12)
	if unsafe.Sizeof(uintptr(0)) == 8 {
		offset = 16
	}
	return int(*(*int32)(unsafe.Add(unsafe.Pointer(info), offset)))
}

// reapUntrackedZombiesOnce peeks exited children via waitid(P_ALL, WNOWAIT) and
// reaps ONLY orphaned grandchildren that are NOT tracked by os/exec cmd.Wait().
// Returns the number of orphaned processes reaped.
func reapUntrackedZombiesOnce() int {
	reaped := 0
	agent.WithReapLock(func(isTracked func(pid int) bool) {
		for {
			var info unix.Siginfo
			err := unix.Waitid(unix.P_ALL, 0, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
			if err != nil {
				return
			}
			pid := siginfoPID(&info)
			if pid <= 0 {
				return
			}
			if isTracked(pid) {
				// Leave tracked os/exec children for cmd.Wait() to reap.
				return
			}
			var status unix.WaitStatus
			wpid, wErr := unix.Wait4(pid, &status, unix.WNOHANG, nil)
			if wErr != nil || wpid <= 0 {
				return
			}
			reaped++
		}
	})
	return reaped
}

func reapZombies() {
	for {
		if reapUntrackedZombiesOnce() == 0 {
			time.Sleep(100 * time.Millisecond)
		}
	}
}
