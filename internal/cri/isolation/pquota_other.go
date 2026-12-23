//go:build !linux

package isolation

// ProbeXFSPQuota always returns false on non-Linux hosts.
func ProbeXFSPQuota(_ string) bool {
	return false
}

// ParseXFSPQuotaFromMounts always returns false on non-Linux hosts.
func ParseXFSPQuotaFromMounts(_, _ string) bool {
	return false
}
