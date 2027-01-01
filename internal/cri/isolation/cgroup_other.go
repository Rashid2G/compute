//go:build !linux

package isolation

import "errors"

// ErrCgroupUnsupported is returned on non-Linux hosts where cgroups v2 are unavailable.
var ErrCgroupUnsupported = errors.New("isolation: cgroups v2 are only supported on Linux")

// IsCgroupV2Supported always returns false on non-Linux platforms.
func IsCgroupV2Supported() bool {
	return false
}

// Setup is a no-op returning ErrCgroupUnsupported on non-Linux platforms.
func (cm *CgroupManager) Setup(_ string, _ CgroupLimits) (string, error) {
	return "", ErrCgroupUnsupported
}

// Assign is a no-op returning ErrCgroupUnsupported on non-Linux platforms.
func (cm *CgroupManager) Assign(_ string, _ int) error {
	return ErrCgroupUnsupported
}

// Teardown is a no-op returning nil on non-Linux platforms.
func (cm *CgroupManager) Teardown(_ string) error {
	return nil
}

// Stats returns ErrCgroupUnsupported on non-Linux platforms.
func (cm *CgroupManager) Stats(_ string) (*CgroupStats, error) {
	return nil, ErrCgroupUnsupported
}
