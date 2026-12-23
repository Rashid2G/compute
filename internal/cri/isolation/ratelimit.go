package isolation

import (
	"runtime"
	"strings"

	fcclient "github.com/Rashid2G/compute/internal/firecracker"
)

const (
	// CPUTemplateT2 is Firecracker's portable x86_64 T2 CPU template (Intel/AMD compatible).
	CPUTemplateT2 = "T2"
	// CPUTemplateC3 is Firecracker's x86_64 C3 CPU template (Intel Skylake+ / Cascade Lake).
	CPUTemplateC3 = "C3"
	// CPUTemplateNone disables CPU template masking (required on arm64 or when host passthrough is desired).
	CPUTemplateNone = "None"

	defaultRefillTimeMS = 1000 // 1 second refill window
)

// DriveRateLimiter builds a Firecracker drive RateLimiter from IOPS and bandwidth (MB/s).
// Returns nil when both iops <= 0 and bandwidthMBs <= 0.
func DriveRateLimiter(iops, bandwidthMBs int64) *fcclient.RateLimiter {
	if iops <= 0 && bandwidthMBs <= 0 {
		return nil
	}
	rl := &fcclient.RateLimiter{}
	if iops > 0 {
		rl.Ops = &fcclient.TokenBucket{
			Size:         iops,
			OneTimeBurst: iops,
			RefillTime:   defaultRefillTimeMS,
		}
	}
	if bandwidthMBs > 0 {
		bytesPerSec := bandwidthMBs * 1024 * 1024
		rl.Bandwidth = &fcclient.TokenBucket{
			Size:         bytesPerSec,
			OneTimeBurst: bytesPerSec,
			RefillTime:   defaultRefillTimeMS,
		}
	}
	return rl
}

// NICRateLimiter builds a Firecracker network interface RateLimiter from Mbps.
// Returns nil when netMbps <= 0.
func NICRateLimiter(netMbps int64) *fcclient.RateLimiter {
	if netMbps <= 0 {
		return nil
	}
	// Convert megabits/sec to bytes/sec: (Mbps * 1_000_000) / 8 = Mbps * 125_000
	bytesPerSec := netMbps * 125_000
	return &fcclient.RateLimiter{
		Bandwidth: &fcclient.TokenBucket{
			Size:         bytesPerSec,
			OneTimeBurst: bytesPerSec,
			RefillTime:   defaultRefillTimeMS,
		},
	}
}

// SelectCPUTemplate picks a portable Firecracker CPU template for the host arch/CPU vendor.
// If preferred is explicitly specified ("T2", "C3", "None", "T2S", "T2CL", "T2A", "V1N1"),
// it is validated against arch compatibility and returned.
// Otherwise:
//   - arm64 -> "None" (Firecracker T2/C3 are x86_64-only)
//   - amd64 + Intel -> "C3" if preferred is "C3", else "T2" (widest snapshot portability across Intel/AMD)
//   - amd64 + AMD -> "T2"
func SelectCPUTemplate(arch, cpuVendor, preferred string) string {
	a := strings.ToLower(strings.TrimSpace(arch))
	if a == "" {
		a = runtime.GOARCH
	}
	pref := strings.TrimSpace(preferred)

	// ARM64 only supports "None" or "V1N1" in Firecracker.
	if a == "arm64" || a == "aarch64" {
		if strings.EqualFold(pref, "V1N1") {
			return "V1N1"
		}
		return CPUTemplateNone
	}

	// Non-x86_64 architectures do not support T2/C3 templates.
	if a != "amd64" && a != "x86_64" {
		return CPUTemplateNone
	}

	if pref != "" {
		switch strings.ToUpper(pref) {
		case CPUTemplateT2:
			return CPUTemplateT2
		case CPUTemplateC3:
			if strings.Contains(strings.ToLower(cpuVendor), "amd") {
				return CPUTemplateT2
			}
			return CPUTemplateC3
		case "NONE":
			return CPUTemplateNone
		case "T2S", "T2CL", "T2A":
			return strings.ToUpper(pref)
		}
	}

	// Default portable x86_64 template: T2 works cleanly across Intel and AMD hosts
	// for cross-host snapshot restore; C3 is available when explicitly requested on Intel.
	if strings.Contains(strings.ToLower(cpuVendor), "intel") {
		return CPUTemplateT2
	}
	return CPUTemplateT2
}
