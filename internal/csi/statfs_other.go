//go:build !unix

package csi

import "errors"

// FSStats reports filesystem capacity and utilization for a state directory.
type FSStats struct {
	Path           string  `json:"path"`
	TotalBytes     uint64  `json:"total_bytes"`
	FreeBytes      uint64  `json:"free_bytes"`
	AvailableBytes uint64  `json:"available_bytes"`
	UsedBytes      uint64  `json:"used_bytes"`
	UsedPercent    float64 `json:"used_percent"`
}

// DiskStats is unsupported on non-Unix platforms.
func DiskStats(stateDir string) (FSStats, error) {
	return FSStats{}, errors.New("csi: DiskStats is not supported on this platform")
}
