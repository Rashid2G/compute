//go:build linux

package isolation

import (
	"os"
	"path/filepath"
	"strings"
)

const defaultPodmanStorageDir = "/var/lib/containers/storage"

// ProbeXFSPQuota inspects /proc/mounts to determine whether storageDir resides
// on an XFS filesystem mounted with the pquota (or prjquota) option.
func ProbeXFSPQuota(storageDir string) bool {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	resolved := resolvePathForMountCheck(storageDir)
	return ParseXFSPQuotaFromMounts(string(data), resolved)
}

func resolvePathForMountCheck(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if clean == "" || clean == "." {
		clean = defaultPodmanStorageDir
	}
	if eval, err := filepath.EvalSymlinks(clean); err == nil {
		return eval
	}
	// Walk up to nearest existing ancestor so symlinked parent directories still resolve.
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{eval}, tail...)
			return filepath.Join(parts...)
		}
	}
}

// ParseXFSPQuotaFromMounts parses /proc/mounts content and checks the deepest
// matching mount point for targetPath.
func ParseXFSPQuotaFromMounts(mountsContent, targetPath string) bool {
	cleanTarget := filepath.Clean(strings.TrimSpace(targetPath))
	if cleanTarget == "" || cleanTarget == "." {
		cleanTarget = defaultPodmanStorageDir
	}

	var (
		bestLen    = -1
		bestFSType string
		bestOpts   string
	)
	for _, line := range strings.Split(mountsContent, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		mountPoint := filepath.Clean(unescapeMountPath(fields[1]))
		if !pathMatchesMount(cleanTarget, mountPoint) {
			continue
		}
		if len(mountPoint) >= bestLen {
			bestLen = len(mountPoint)
			bestFSType = fields[2]
			bestOpts = fields[3]
		}
	}
	if bestLen < 0 || !strings.EqualFold(bestFSType, "xfs") {
		return false
	}
	hasPQuota := false
	for _, opt := range strings.Split(bestOpts, ",") {
		switch strings.TrimSpace(opt) {
		case "pquota", "prjquota":
			hasPQuota = true
		case "noquota":
			return false
		}
	}
	return hasPQuota
}

func unescapeMountPath(s string) string {
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}

func pathMatchesMount(target, mountPoint string) bool {
	if mountPoint == "/" {
		return strings.HasPrefix(target, "/")
	}
	return target == mountPoint || strings.HasPrefix(target, mountPoint+"/")
}
