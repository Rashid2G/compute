//go:build linux

package janitor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/vishvananda/netlink"
)

// LinuxHostOps is the default Linux HostOps implementation using /sys/class/net,
// netlink (zero shell-outs), cgroup v2 directories, and POSIX process signals.
type LinuxHostOps struct {
	localFSOps

	// umountFn and mountinfoPath allow deterministic testing of unmount-failure safety.
	umountFn      func(ctx context.Context, target string) error
	mountinfoPath string
}

// RemoveDir unmounts any mounted subdirectories under path (including <path>/mounts/*)
// before removing the sandbox directory. If umount fails or any mountpoint remains
// active under path, RemoveDir aborts and returns an error so os.RemoveAll NEVER
// traverses into a still-mounted persistent ext4 volume and destroys user data.
func (o LinuxHostOps) RemoveDir(ctx context.Context, path string) error {
	cleanPath, err := filepath.Abs(path)
	if err != nil {
		cleanPath = filepath.Clean(path)
	}
	umount := o.umountFn
	if umount == nil {
		umount = func(ctx context.Context, target string) error {
			out, err := exec.CommandContext(ctx, "umount", target).CombinedOutput()
			if err != nil {
				return fmt.Errorf("umount %s: %w: %s", target, err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	mountinfo := o.mountinfoPath
	if mountinfo == "" {
		mountinfo = "/proc/self/mountinfo"
	}

	// Discover all active mounts at or beneath cleanPath (deepest first).
	mountedTargets, err := activeMountsUnder(mountinfo, cleanPath)
	if err != nil {
		// Fall back to checking <path>/mounts/* directly if mountinfo is unreadable.
		mountsDir := filepath.Join(cleanPath, "mounts")
		if entries, rErr := os.ReadDir(mountsDir); rErr == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					target := filepath.Join(mountsDir, entry.Name())
					if uErr := umount(ctx, target); uErr != nil {
						return fmt.Errorf("janitor: refusing to remove %s: %w", cleanPath, uErr)
					}
				}
			}
		}
	} else {
		for _, target := range mountedTargets {
			if uErr := umount(ctx, target); uErr != nil {
				return fmt.Errorf("janitor: refusing to remove %s (mountpoint %s still mounted): %w", cleanPath, target, uErr)
			}
		}
		// Re-verify /proc/self/mountinfo confirms no active mountpoints remain under cleanPath.
		if remaining, rErr := activeMountsUnder(mountinfo, cleanPath); rErr == nil && len(remaining) > 0 {
			return fmt.Errorf("janitor: refusing to remove %s: mountpoints still active: %v", cleanPath, remaining)
		}
	}

	return os.RemoveAll(cleanPath)
}

// activeMountsUnder parses mountinfo and returns all mountpoints equal to or beneath root,
// ordered deepest-path-first so nested mounts are unmounted before parents.
func activeMountsUnder(mountinfoPath, root string) ([]string, error) {
	f, err := os.Open(mountinfoPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cleanRoot := filepath.Clean(root)
	prefix := cleanRoot + string(filepath.Separator)

	var matches []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 {
			continue
		}
		// Field 5 (0-indexed 4) is the mountpoint with octal escapes (e.g. \040 for space).
		mp := unescapeMountinfoPath(fields[4])
		mp = filepath.Clean(mp)
		if mp == cleanRoot || strings.HasPrefix(mp, prefix) {
			matches = append(matches, mp)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	// Deepest first.
	for i := 0; i < len(matches); i++ {
		for j := i + 1; j < len(matches); j++ {
			if len(matches[j]) > len(matches[i]) {
				matches[i], matches[j] = matches[j], matches[i]
			}
		}
	}
	return matches, nil
}

func unescapeMountinfoPath(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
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
	return (LinuxHostOps{}).KillSandboxProcess(pid, "")
}

// KillSandboxProcess verifies via /proc/<pid>/cgroup and /proc/<pid>/cmdline that pid
// belongs to a Compute sandbox hypervisor/runtime process (and matches sandboxID when
// supplied) before sending SIGKILL, preventing PID-reuse from killing unrelated daemons.
func (LinuxHostOps) KillSandboxProcess(pid int, sandboxID string) error {
	if pid <= 1 {
		return nil
	}
	if !verifyProcessOwnedByCompute(pid, sandboxID) {
		return fmt.Errorf("janitor: refusing to kill pid %d (not verified as compute sandbox %q)", pid, sandboxID)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func verifyProcessOwnedByCompute(pid int, sandboxID string) bool {
	cgroupRaw, cgErr := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	cmdRaw, cmdErr := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if cgErr != nil && cmdErr != nil {
		// Process likely already exited.
		return false
	}
	cgStr := string(cgroupRaw)
	cmdStr := strings.ReplaceAll(string(cmdRaw), "\x00", " ")

	if sandboxID != "" {
		if strings.Contains(cgStr, "sandbox-"+sandboxID+".scope") || strings.Contains(cmdStr, sandboxID) {
			return true
		}
		return false
	}
	if strings.Contains(cgStr, "compute.slice") || strings.Contains(cgStr, "sandbox-") {
		return true
	}
	lowerCmd := strings.ToLower(cmdStr)
	for _, token := range []string{"firecracker", "qemu-system", "conmon"} {
		if strings.Contains(lowerCmd, token) {
			return true
		}
	}
	return false
}
