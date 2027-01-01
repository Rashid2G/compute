//go:build linux

package csi

import "golang.org/x/sys/unix"

func ioctlFileClone(dstFd, srcFd int) error {
	return unix.IoctlFileClone(dstFd, srcFd)
}
