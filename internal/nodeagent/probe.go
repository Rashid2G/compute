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
	// 1. CPU: real logical CPUs in milliVCPU.
	cpus := runtime.NumCPU()
	if cpus < 1 {
		cpus = 1
	}
	capacity.MilliVCPU = int64(cpus) * 1000

	// 2. Memory: /proc/meminfo on Linux, safe fallback on other platforms.
	totalMemMB, usedMemMB := probeMemoryMB()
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
