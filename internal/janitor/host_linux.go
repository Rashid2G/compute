//go:build linux

package janitor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/vishvananda/netlink"
)

// LinuxHostOps is the default Linux HostOps implementation using /sys/class/net,
// netlink (zero shell-outs), cgroup v2 directories, and POSIX process signals.
type LinuxHostOps struct {
	localFSOps
}

// RemoveDir unmounts any loop-mounted volume subdirectories under <path>/mounts/
// before removing the sandbox directory so os.RemoveAll never fails with EBUSY
// or deletes files inside an attached ext4 volume.
func (LinuxHostOps) RemoveDir(ctx context.Context, path string) error {
	mountsDir := filepath.Join(path, "mounts")
	if entries, err := os.ReadDir(mountsDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				_ = exec.CommandContext(ctx, "umount", filepath.Join(mountsDir, entry.Name())).Run()
			}
		}
	}
	return os.RemoveAll(path)
}

// DefaultHostOps returns the platform's default HostOps implementation.
func DefaultHostOps() HostOps {
	return &LinuxHostOps{}
}

func (LinuxHostOps) ListInterfaces(_ context.Context) ([]string, error) {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}

func (LinuxHostOps) DeleteInterface(_ context.Context, name string) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			return nil
		}
		return err
	}
	return netlink.LinkDel(link)
}

func (LinuxHostOps) IsProcessAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (LinuxHostOps) KillProcess(pid int) error {
	if pid <= 1 {
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
