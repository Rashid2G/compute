package csi

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

func isIdenticalFile(srcPath, dstPath string) bool {
	if filepath.Clean(srcPath) == filepath.Clean(dstPath) {
		return true
	}
	srcAbs, err1 := filepath.Abs(srcPath)
	dstAbs, err2 := filepath.Abs(dstPath)
	if err1 == nil && err2 == nil {
		if srcAbs == dstAbs {
			return true
		}
		srcReal, err3 := filepath.EvalSymlinks(srcAbs)
		dstReal, err4 := filepath.EvalSymlinks(dstAbs)
		if err3 == nil && err4 == nil && srcReal == dstReal {
			return true
		}
	}
	return false
}

// cloneFileCOW performs a copy-on-write clone of srcPath to dstPath.
// It tries Linux FICLONE reflink first, then cp --reflink=auto --sparse=always,
// and finally a sparse hole-preserving copy.
func cloneFileCOW(srcPath, dstPath string) error {
	if isIdenticalFile(srcPath, dstPath) {
		return nil
	}

	srcFile, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("csi: open source %s: %w", srcPath, err)
	}
	defer srcFile.Close()

	srcStat, err := srcFile.Stat()
	if err != nil {
		return fmt.Errorf("csi: stat source %s: %w", srcPath, err)
	}

	if dstStat, err := os.Stat(dstPath); err == nil {
		if os.SameFile(srcStat, dstStat) {
			if fileNlink(dstStat) > 1 {
				if err := os.Remove(dstPath); err != nil {
					return fmt.Errorf("csi: decouple hardlink %s: %w", dstPath, err)
				}
			} else {
				return nil
			}
		}
	}

	dstFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o640)
	if err != nil {
		return fmt.Errorf("csi: create destination %s: %w", dstPath, err)
	}

	cloneErr := ioctlFileClone(int(dstFile.Fd()), int(srcFile.Fd()))
	if cloneErr == nil {
		_ = dstFile.Sync()
	}
	_ = dstFile.Close()
	if cloneErr == nil {
		return nil
	}

	_ = os.Remove(dstPath)
	if cpBin, err := exec.LookPath("cp"); err == nil {
		cmd := exec.Command(cpBin, "--reflink=auto", "--sparse=always", "--", srcPath, dstPath)
		if err := cmd.Run(); err == nil {
			_ = os.Chmod(dstPath, 0o640)
			return nil
		}
		_ = os.Remove(dstPath)
	}

	return copySparseFileFast(srcPath, dstPath, srcStat.Size())
}

func copySparseFileFast(srcPath, dstPath string, size int64) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	defer dst.Close()

	if err := dst.Truncate(size); err != nil {
		return fmt.Errorf("csi: truncate destination: %w", err)
	}

	if err := copySparseDataHole(src, dst, size); err != nil {
		return err
	}
	return dst.Sync()
}

func fallbackChunkCopy(src, dst *os.File, size int64) error {
	const chunkSize = 256 * 1024
	buf := make([]byte, chunkSize)

	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return err
	}

	var offset int64
	for offset < size {
		n, err := src.Read(buf)
		if n > 0 {
			if !isAllZero(buf[:n]) {
				if _, seekErr := dst.Seek(offset, io.SeekStart); seekErr != nil {
					return seekErr
				}
				if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
					return writeErr
				}
			}
			offset += int64(n)
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return err
		}
	}
	return nil
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}
