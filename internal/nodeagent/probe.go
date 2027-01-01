package nodeagent

import (
	"bufio"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/Rashid2G/compute/internal/csi"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	bytesPerMB          = 1024 * 1024
	fallbackTotalMemMB  = 4096
	fallbackDiskTotalMB = 10240
)

// ProbeHostCapacity probes real host CPU, memory, and disk capacity for stateDir
// (using csi.DiskStats(stateDir), NEVER "/"), and subtracts DefaultSystemReserved
// to compute allocatable capacity.
func ProbeHostCapacity(stateDir string) (capacity, allocatable, actualUsage model.ResourceVector) {
	return ProbeHostCapacityWithReserved(stateDir, DefaultSystemReserved)
}

// ProbeHostCapacityWithReserved probes real host CPU, memory, and disk capacity for
// stateDir (using csi.DiskStats(stateDir), NEVER "/"), and subtracts reserved to
// compute allocatable capacity.
func ProbeHostCapacityWithReserved(stateDir string, reserved model.ResourceVector) (capacity, allocatable, actualUsage model.ResourceVector) {
	// 1. CPU: real logical CPUs in milliVCPU, clamped by container cgroup quota if present.
	cpus := runtime.NumCPU()
	if cpus < 1 {
		cpus = 1
	}
	capacity.MilliVCPU = int64(cpus) * 1000
	if cgCPU := probeCgroupMilliVCPU(); cgCPU > 0 && cgCPU < capacity.MilliVCPU {
		capacity.MilliVCPU = cgCPU
	}

	// 2. Memory: /proc/meminfo on Linux, clamped by container cgroup memory limit if present.
	totalMemMB, usedMemMB := probeMemoryMB()
	if cgMem := probeCgroupMemoryMB(); cgMem > 0 && cgMem < totalMemMB {
		totalMemMB = cgMem
		if usedMemMB > totalMemMB {
			usedMemMB = totalMemMB
		}
	}
	capacity.MemoryMB = totalMemMB
	actualUsage.MemoryMB = usedMemMB

	// 3. Disk: strictly via csi.DiskStats(stateDir), NEVER "/".
	if strings.TrimSpace(stateDir) != "" {
		if stats, err := csi.DiskStats(stateDir); err == nil {
			capacity.DiskMB = int64(stats.TotalBytes / bytesPerMB)
			actualUsage.DiskMB = int64(stats.UsedBytes / bytesPerMB)
		} else {
			capacity.DiskMB = fallbackDiskTotalMB
		}
	} else {
		capacity.DiskMB = fallbackDiskTotalMB
	}

	allocatable = capacity.Sub(reserved).ClampNonNegative()
	return capacity, allocatable, actualUsage
}

func probeMemoryMB() (totalMB, usedMB int64) {
	if runtime.GOOS != "linux" {
		return fallbackTotalMemMB, 0
	}
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return fallbackTotalMemMB, 0
	}
	defer f.Close()

	var memTotalKB, memAvailKB, memFreeKB int64
	var hasAvail bool

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			memTotalKB = val
		case "MemAvailable:":
			memAvailKB = val
			hasAvail = true
		case "MemFree:":
			memFreeKB = val
		}
	}

	if memTotalKB <= 0 {
		return fallbackTotalMemMB, 0
	}
	totalMB = memTotalKB / 1024
	availKB := memFreeKB
	if hasAvail {
		availKB = memAvailKB
	}
	if memTotalKB > availKB {
		usedMB = (memTotalKB - availKB) / 1024
	}
	return totalMB, usedMB
}

func probeKernelVersion() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func probeCgroupMilliVCPU() int64 {
	if runtime.GOOS != "linux" {
		return 0
	}
	// cgroup v2: /sys/fs/cgroup/cpu.max -> "<quota> <period>" or "max <period>"
	if data, err := os.ReadFile("/sys/fs/cgroup/cpu.max"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) >= 2 && fields[0] != "max" {
			quota, err1 := strconv.ParseInt(fields[0], 10, 64)
			period, err2 := strconv.ParseInt(fields[1], 10, 64)
			if err1 == nil && err2 == nil && quota > 0 && period > 0 {
				return (quota * 1000) / period
			}
		}
	}
	// cgroup v1: cpu.cfs_quota_us / cpu.cfs_period_us
	qData, err1 := os.ReadFile("/sys/fs/cgroup/cpu/cpu.cfs_quota_us")
	pData, err2 := os.ReadFile("/sys/fs/cgroup/cpu/cpu.cfs_period_us")
	if err1 == nil && err2 == nil {
		quota, e1 := strconv.ParseInt(strings.TrimSpace(string(qData)), 10, 64)
		period, e2 := strconv.ParseInt(strings.TrimSpace(string(pData)), 10, 64)
		if e1 == nil && e2 == nil && quota > 0 && period > 0 {
			return (quota * 1000) / period
		}
	}
	return 0
}

func probeCgroupMemoryMB() int64 {
	if runtime.GOOS != "linux" {
		return 0
	}
	// cgroup v2: /sys/fs/cgroup/memory.max
	if data, err := os.ReadFile("/sys/fs/cgroup/memory.max"); err == nil {
		s := strings.TrimSpace(string(data))
		if s != "" && s != "max" {
			if bytesVal, err := strconv.ParseInt(s, 10, 64); err == nil && bytesVal > 0 {
				return bytesVal / bytesPerMB
			}
		}
	}
	// cgroup v1: /sys/fs/cgroup/memory/memory.limit_in_bytes
	if data, err := os.ReadFile("/sys/fs/cgroup/memory/memory.limit_in_bytes"); err == nil {
		if bytesVal, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); err == nil && bytesVal > 0 {
			// Ignore sentinel unlimited values (>= 1<<60).
			if bytesVal < (1 << 60) {
				return bytesVal / bytesPerMB
			}
		}
	}
	return 0
}
