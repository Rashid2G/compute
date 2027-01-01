//go:build !linux

package csi

import "errors"

func ioctlFileClone(dstFd, srcFd int) error {
	return errors.New("FICLONE not supported on this platform")
}
