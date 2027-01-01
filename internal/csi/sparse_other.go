//go:build !unix

package csi

import "os"

func fileNlink(fi os.FileInfo) uint64 {
	return 1
}

func copySparseDataHole(src, dst *os.File, size int64) error {
	return fallbackChunkCopy(src, dst, size)
}
