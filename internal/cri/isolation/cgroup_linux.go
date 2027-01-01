//go:build linux

package isolation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const cgroup2SuperMagic = 0x63677270

func isCgroupFS(path string) bool {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return false
	}
	return st.Type == cgroup2SuperMagic
}

// IsCgroupV2Supported reports whether the host has unified cgroups v2 mounted.
func IsCgroupV2Supported() bool {
	_, err := os.Stat("/sys/fs/cgroup/cgroup.controllers")
	return err == nil
}

func (cm *CgroupManager) ensureControllers(limits CgroupLimits) error {
	required := []string{"cpu", "memory", "pids"}
	if strings.TrimSpace(limits.IOMax) != "" {
		required = append(required, "io")
	}

	// Build ancestry chain from cgroup mount root down to cm.rootPath so parent
	// slices delegate controllers before child subtree_control is written.
	cleanRoot := filepath.Clean(cm.rootPath)
	dirs := []string{cleanRoot}
	const cgroupMount = "/sys/fs/cgroup"
	if strings.HasPrefix(cleanRoot, cgroupMount+"/") {
		rel := strings.TrimPrefix(cleanRoot, cgroupMount+"/")
		parts := strings.Split(rel, string(filepath.Separator))
		dirs = make([]string, 0, len(parts)+1)
		cur := cgroupMount
		dirs = append(dirs, cur)
		for _, p := range parts {
			if p == "" {
				continue
			}
			cur = filepath.Join(cur, p)
			dirs = append(dirs, cur)
		}
	}

	for _, dir := range dirs {
		data, err := os.ReadFile(filepath.Join(dir, "cgroup.controllers"))
		if err != nil {
			// Non-cgroupfs temp directories used in unit tests won't have cgroup.controllers.
			continue
		}
		avail := make(map[string]bool)
		for _, c := range strings.Fields(string(data)) {
			avail[c] = true
		}

		var enable []string
		for _, c := range required {
			if avail[c] {
				enable = append(enable, "+"+c)
			}
		}
		if len(enable) == 0 {
			continue
		}

		subtreeControl := filepath.Join(dir, "cgroup.subtree_control")
		if err := os.WriteFile(subtreeControl, []byte(strings.Join(enable, " ")+"\n"), 0o644); err != nil {
			return fmt.Errorf("isolation: enable cgroup controllers (%s) in %s: %w", strings.Join(enable, " "), dir, err)
		}
	}
	return nil
}

// Setup creates <rootPath>/sandbox-<sandboxID>.scope and writes cpu.max, cpu.weight,
// memory.max, pids.max, and (if set) io.max.
func (cm *CgroupManager) Setup(sandboxID string, limits CgroupLimits) (string, error) {
	scopePath, err := cm.ScopePath(sandboxID)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(cm.rootPath, 0o755); err != nil {
		return "", fmt.Errorf("isolation: create cgroup root %s: %w", cm.rootPath, err)
	}
	if err := cm.ensureControllers(limits); err != nil {
		return "", err
	}
	if err := os.MkdirAll(scopePath, 0o755); err != nil {
		return "", fmt.Errorf("isolation: create cgroup scope %s: %w", scopePath, err)
	}
	if fi, err := os.Lstat(scopePath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("isolation: cgroup scope %s is a symlink", scopePath)
	}

	cleanupScope := true
	defer func() {
		if cleanupScope {
			if isCgroupFS(scopePath) {
				_ = os.Remove(scopePath)
			} else {
				_ = os.RemoveAll(scopePath)
			}
		}
	}()

	safetyBuf := limits.MemorySafetyBufferMB
	if safetyBuf <= 0 {
		safetyBuf = DefaultMemorySafetyBufferMB
	}
	pidsMax := limits.PidsMax
	if pidsMax <= 0 {
		pidsMax = DefaultPidsMax
	}

	writeLimit := func(name, val string) error {
		return os.WriteFile(filepath.Join(scopePath, name), []byte(val+"\n"), 0o644)
	}

	if err := writeLimit("cpu.max", FormatCPUMax(limits.MilliVCPU)); err != nil {
		return "", fmt.Errorf("isolation: write cpu.max: %w", err)
	}
	if err := writeLimit("cpu.weight", FormatCPUWeight(limits.CPUWeight)); err != nil {
		return "", fmt.Errorf("isolation: write cpu.weight: %w", err)
	}
	if err := writeLimit("memory.max", FormatMemoryMax(limits.MemoryMB, safetyBuf)); err != nil {
		return "", fmt.Errorf("isolation: write memory.max: %w", err)
	}
	if err := writeLimit("pids.max", FormatPidsMax(pidsMax)); err != nil {
		return "", fmt.Errorf("isolation: write pids.max: %w", err)
	}
	if strings.TrimSpace(limits.IOMax) != "" {
		if err := writeLimit("io.max", strings.TrimSpace(limits.IOMax)); err != nil {
			return "", fmt.Errorf("isolation: write io.max: %w", err)
		}
	}

	cleanupScope = false
	return scopePath, nil
}

// Assign moves pid into the sandbox's cgroup.procs file.
func (cm *CgroupManager) Assign(sandboxID string, pid int) error {
	if pid <= 0 {
		return fmt.Errorf("isolation: invalid pid %d", pid)
	}
	scopePath, err := cm.ScopePath(sandboxID)
	if err != nil {
		return err
	}
	procsFile := filepath.Join(scopePath, "cgroup.procs")
	if err := os.WriteFile(procsFile, []byte(fmt.Sprintf("%d\n", pid)), 0o644); err != nil {
		return fmt.Errorf("isolation: write cgroup.procs: %w", err)
	}
	return nil
}

// Teardown kills any remaining processes in the scope (via cgroup.kill if present,
// falling back to signaling PIDs in cgroup.procs on kernels < 5.14) and removes
// the scope directory.
func (cm *CgroupManager) Teardown(sandboxID string) error {
	scopePath, err := cm.ScopePath(sandboxID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(scopePath); os.IsNotExist(err) {
		return nil
	}

	onCgroupFS := isCgroupFS(scopePath)

	killScopeProcs := func() {
		killFile := filepath.Join(scopePath, "cgroup.kill")
		if _, err := os.Stat(killFile); err == nil {
			_ = os.WriteFile(killFile, []byte("1\n"), 0o644)
			return
		}
		// Fallback for kernels < 5.14 without cgroup.kill: signal PIDs in cgroup.procs.
		data, err := os.ReadFile(filepath.Join(scopePath, "cgroup.procs"))
		if err != nil {
			return
		}
		selfPID := os.Getpid()
		for _, field := range strings.Fields(string(data)) {
			pid, pErr := strconv.Atoi(field)
			if pErr != nil || pid <= 1 || pid == selfPID {
				continue
			}
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}

	killScopeProcs()
	time.Sleep(20 * time.Millisecond)

	var removeErr error
	for i := 0; i < 5; i++ {
		if onCgroupFS {
			// On cgroupfs, control files cannot be unlinked (EPERM); use rmdir directly.
			removeErr = os.Remove(scopePath)
		} else {
			removeErr = os.RemoveAll(scopePath)
		}
		if removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
			return nil
		}
		killScopeProcs()
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("isolation: remove cgroup scope %s: %w", scopePath, removeErr)
}

// Stats reads basic CPU, memory, and PID accounting metrics from the sandbox cgroup.
func (cm *CgroupManager) Stats(sandboxID string) (*CgroupStats, error) {
	scopePath, err := cm.ScopePath(sandboxID)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(scopePath); err != nil {
		return nil, err
	}
	stats := &CgroupStats{}
	if data, err := os.ReadFile(filepath.Join(scopePath, "memory.current")); err == nil {
		if v, pErr := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); pErr == nil {
			stats.MemoryCurrent = v
		}
	}
	if data, err := os.ReadFile(filepath.Join(scopePath, "pids.current")); err == nil {
		if v, pErr := strconv.Atoi(strings.TrimSpace(string(data))); pErr == nil {
			stats.PidsCurrent = v
		}
	}
	if data, err := os.ReadFile(filepath.Join(scopePath, "cpu.stat")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "usage_usec ") {
				parts := strings.Fields(line)
				if len(parts) == 2 {
					if v, pErr := strconv.ParseInt(parts[1], 10, 64); pErr == nil {
						stats.CPUTimeUsec = v
					}
				}
			}
		}
	}
	return stats, nil
}
