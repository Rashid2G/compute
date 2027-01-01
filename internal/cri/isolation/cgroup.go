// Package isolation provides shared host-level resource isolation primitives
// (cgroups v2, Firecracker rate limiters, portable CPU templates, and XFS pquota probing).
package isolation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultCgroupRoot is the default cgroup v2 slice for Compute sandboxes.
	DefaultCgroupRoot = "/sys/fs/cgroup/compute.slice"
	// DefaultCPUPeriodUS is the standard 100ms cgroup v2 CPU period in microseconds.
	DefaultCPUPeriodUS = 100000
	// DefaultMemorySafetyBufferMB adds hypervisor overhead headroom to memory.max.
	DefaultMemorySafetyBufferMB = 64
	// DefaultPidsMax bounds process/thread fork bombs inside a sandbox scope.
	DefaultPidsMax = 512
)

// CgroupLimits defines cgroup v2 resource limits for a sandbox scope.
type CgroupLimits struct {
	MilliVCPU            int64  // 1000 = 1 vCPU
	CPUWeight            int    // 1..10000, default 100
	MemoryMB             int64  // Guest/container memory in MiB
	MemorySafetyBufferMB int64  // Overhead buffer in MiB (default 64 if <= 0)
	PidsMax              int    // Max processes/threads (default 512 if <= 0)
	IOMax                string // Optional cgroup v2 io.max line (e.g. "8:0 rbps=10485760 wbps=10485760")
}

// CgroupStats contains resource accounting metrics read from cgroup v2 files.
type CgroupStats struct {
	CPUTimeUsec   int64
	MemoryCurrent int64
	PidsCurrent   int
}

// CgroupManager manages per-sandbox cgroup v2 scopes under a configurable root path.
type CgroupManager struct {
	rootPath string
}

// NewCgroupManager initializes a CgroupManager rooted at rootPath.
// When rootPath is empty, DefaultCgroupRoot (/sys/fs/cgroup/compute.slice) is used.
func NewCgroupManager(rootPath string) *CgroupManager {
	if strings.TrimSpace(rootPath) == "" {
		rootPath = DefaultCgroupRoot
	}
	return &CgroupManager{
		rootPath: filepath.Clean(rootPath),
	}
}

// RootPath returns the configured cgroup v2 root directory.
func (cm *CgroupManager) RootPath() string {
	return cm.rootPath
}

// ScopePath returns <rootPath>/sandbox-<sandboxID>.scope after validating against traversal/symlinks.
func (cm *CgroupManager) ScopePath(sandboxID string) (string, error) {
	if strings.TrimSpace(sandboxID) == "" {
		return "", errors.New("isolation: sandboxID cannot be empty")
	}
	if strings.ContainsAny(sandboxID, "/\\") || strings.Contains(sandboxID, "..") {
		return "", fmt.Errorf("isolation: invalid sandboxID with path traversal: %q", sandboxID)
	}
	cleanID := filepath.Clean(sandboxID)
	if cleanID == "." || cleanID == ".." {
		return "", fmt.Errorf("isolation: invalid sandboxID: %q", sandboxID)
	}

	scopeName := "sandbox-" + cleanID + ".scope"
	target := filepath.Clean(filepath.Join(cm.rootPath, scopeName))
	rel, err := filepath.Rel(cm.rootPath, target)
	if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		return "", fmt.Errorf("isolation: sandboxID escapes cgroup root: %q", sandboxID)
	}

	if fi, err := os.Lstat(target); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("isolation: cgroup scope %s is a symlink", target)
	}
	return target, nil
}

// FormatCPUMax formats cgroup v2 cpu.max ("<quota> <period>") from MilliVCPU.
// 1000 MilliVCPU = 100000 100000 (1 full CPU). Values <= 0 return "max 100000".
func FormatCPUMax(milliVCPU int64) string {
	if milliVCPU <= 0 {
		return fmt.Sprintf("max %d", DefaultCPUPeriodUS)
	}
	quota := (milliVCPU * DefaultCPUPeriodUS) / 1000
	if quota < 1000 {
		quota = 1000 // minimum 1ms quota so processes can make forward progress
	}
	return fmt.Sprintf("%d %d", quota, DefaultCPUPeriodUS)
}

// FormatCPUWeight normalizes a cgroup v2 cpu.weight value into [1, 10000] (default 100).
func FormatCPUWeight(weight int) string {
	if weight <= 0 {
		weight = 100
	}
	if weight < 1 {
		weight = 1
	}
	if weight > 10000 {
		weight = 10000
	}
	return fmt.Sprintf("%d", weight)
}

// FormatMemoryMax formats cgroup v2 memory.max in bytes: (memoryMB + safetyBufferMB) * 1024 * 1024.
func FormatMemoryMax(memoryMB, safetyBufferMB int64) string {
	if memoryMB <= 0 {
		return "max"
	}
	if safetyBufferMB < 0 {
		safetyBufferMB = DefaultMemorySafetyBufferMB
	}
	bytes := (memoryMB + safetyBufferMB) * 1024 * 1024
	return fmt.Sprintf("%d", bytes)
}

// FormatPidsMax formats cgroup v2 pids.max (default 512).
func FormatPidsMax(pids int) string {
	if pids <= 0 {
		pids = DefaultPidsMax
	}
	return fmt.Sprintf("%d", pids)
}
