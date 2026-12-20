//go:build linux

package vm

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// seekFileData finds the next non-hole offset >= offset using SEEK_DATA.
// Returns eof=true when only sparse holes remain until the end of the file.
func seekFileData(f *os.File, offset int64) (dataOffset int64, eof bool, err error) {
	pos, seekErr := unix.Seek(int(f.Fd()), offset, unix.SEEK_DATA)
	if seekErr != nil {
		if errors.Is(seekErr, unix.ENXIO) {
			return 0, true, nil
		}
		if errors.Is(seekErr, unix.EINVAL) || errors.Is(seekErr, unix.ENOTSUP) || errors.Is(seekErr, unix.EOPNOTSUPP) {
			return offset, false, nil
		}
		return offset, false, seekErr
	}
	return pos, false, nil
}

// punchFileHole deallocates a zeroed range on sparse-capable filesystems, falling back to writing zeros.
func punchFileHole(f *os.File, offset, length int64) error {
	if length <= 0 {
		return nil
	}
	err := unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, offset, length)
	if err == nil {
		return nil
	}
	return writeZeroRange(f, offset, length)
}
