//go:build !linux

package vm

import "os"

func seekFileData(_ *os.File, offset int64) (dataOffset int64, eof bool, err error) {
	return offset, false, nil
}

func punchFileHole(f *os.File, offset, length int64) error {
	return writeZeroRange(f, offset, length)
}
