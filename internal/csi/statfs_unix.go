//go:build unix

package csi

import (
	"fmt"
	"path/filepath"
	"syscall"
)

// FSStats reports filesystem capacity and utilization for a state directory.
type FSStats struct {
	Path           string  `json:"path"`
	TotalBytes     uint64  `json:"total_bytes"`
	FreeBytes      uint64  `json:"free_bytes"`
	AvailableBytes uint64  `json:"available_bytes"`
	UsedBytes      uint64  `json:"used_bytes"`
	UsedPercent    float64 `json:"used_percent"`
}

// DiskStats probes filesystem statistics for stateDir using syscall.Statfs.
// If stateDir does not exist yet, it walks up to the nearest existing parent.
// It never hardcodes "/".
func DiskStats(stateDir string) (FSStats, error) {
	if stateDir == "" {
		return FSStats{}, fmt.Errorf("csi: stateDir is required for DiskStats")
	}

	probe := filepath.Clean(stateDir)
	var stat syscall.Statfs_t
	var lastErr error
	for {
		if err := syscall.Statfs(probe, &stat); err == nil {
			bsize := uint64(stat.Bsize)
			total := stat.Blocks * bsize
			free := stat.Bfree * bsize
			avail := stat.Bavail * bsize
			var used uint64
			if total >= free {
				used = total - free
			}
			var usedPct float64
			if total > 0 {
				usedPct = (float64(used) / float64(total)) * 100
			}
			return FSStats{
				Path:           probe,
				TotalBytes:     total,
				FreeBytes:      free,
				AvailableBytes: avail,
				UsedBytes:      used,
				UsedPercent:    usedPct,
			}, nil
		} else {
			lastErr = err
		}

		parent := filepath.Dir(probe)
		if parent == probe {
			return FSStats{}, fmt.Errorf("csi: statfs %s: %w", stateDir, lastErr)
		}
		probe = parent
	}
}
