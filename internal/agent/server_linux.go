//go:build linux

package agent

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func openPTY(rows, cols uint16) (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}

	rawConn, err := master.SyscallConn()
	if err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("pty syscall conn: %w", err)
	}

	var ptn int
	var ctlErr error
	if err := rawConn.Control(func(fd uintptr) {
		if e := unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0); e != nil {
			ctlErr = fmt.Errorf("ioctl TIOCSPTLCK: %w", e)
			return
		}
		n, e := unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
		if e != nil {
			ctlErr = fmt.Errorf("ioctl TIOCGPTN: %w", e)
			return
		}
		ptn = n
		if rows > 0 && cols > 0 {
			ws := &unix.Winsize{Row: rows, Col: cols}
			_ = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, ws)
		}
	}); err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("pty control: %w", err)
	}
	if ctlErr != nil {
		_ = master.Close()
		return nil, nil, ctlErr
	}

	slavePath := fmt.Sprintf("/dev/pts/%d", ptn)
	slave, err := os.OpenFile(slavePath, os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("open %s: %w", slavePath, err)
	}

	return master, slave, nil
}

func chownPTYSlave(slave *os.File, cred *syscall.Credential) {
	if slave == nil || cred == nil {
		return
	}
	rawConn, err := slave.SyscallConn()
	if err != nil {
		return
	}
	_ = rawConn.Control(func(fd uintptr) {
		_ = unix.Fchown(int(fd), int(cred.Uid), int(cred.Gid))
	})
}

func setPTYSize(fd int, rows, cols uint16) error {
	ws := &unix.Winsize{Row: rows, Col: cols}
	return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, ws)
}

func getPTYSize(fd int) (rows, cols uint16, err error) {
	ws, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil {
		return 0, 0, err
	}
	return ws.Row, ws.Col, nil
}

// ResizePTY updates the window size of a PTY master file descriptor safely via
// SyscallConn().Control so concurrent Close() cannot trigger FD-reuse races.
func ResizePTY(f *os.File, rows, cols uint16) error {
	if f == nil {
		return fmt.Errorf("nil pty file")
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ioctlErr error
	if err := rawConn.Control(func(fd uintptr) {
		ioctlErr = setPTYSize(int(fd), rows, cols)
	}); err != nil {
		return err
	}
	return ioctlErr
}

func setClock(unixNano int64) error {
	sec := unixNano / 1e9
	nsec := unixNano % 1e9
	ts := &unix.Timespec{
		Sec:  sec,
		Nsec: nsec,
	}
	return unix.ClockSettime(unix.CLOCK_REALTIME, ts)
}

func mountDev(dev, target, fstype string, readOnly bool) error {
	requestedFS := strings.TrimSpace(fstype)
	if requestedFS == "" {
		requestedFS = "ext4"
	}
	// Never format when readOnly is requested, when a non-ext4 filesystem is
	// requested, or when the device already contains non-zero data / another
	// filesystem signature (prevents destroying xfs/btrfs/vfat/read-only data).
	if shouldAutoFormatExt4(dev, requestedFS, readOnly) {
		out, err := exec.Command("mkfs.ext4", "-F", dev).CombinedOutput()
		if err != nil {
			return fmt.Errorf("mkfs.ext4 %s failed: %w (out: %s)", dev, err, string(out))
		}
	}
	var flags uintptr = 0
	if readOnly {
		flags |= unix.MS_RDONLY
	}
	return unix.Mount(dev, target, requestedFS, flags, "")
}

// shouldAutoFormatExt4 returns true ONLY when readOnly is false, fstype is ext4
// (or unspecified), the device does not already have an ext superblock, AND the
// leading 128 KiB of the device is provably all zero bytes (blank volume).
func shouldAutoFormatExt4(dev, fstype string, readOnly bool) bool {
	if readOnly {
		return false
	}
	if fstype != "" && !strings.EqualFold(fstype, "ext4") {
		return false
	}
	if isDeviceFormatted(dev) {
		return false
	}
	return isDeviceBlank(dev)
}

func unmountDev(target string) error {
	return unix.Unmount(target, 0)
}

func isDeviceFormatted(dev string) bool {
	f, err := os.Open(dev)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 2048)
	n, err := io.ReadFull(f, buf)
	if err != nil && n < 1082 {
		return false
	}
	// ext superblock magic 0xEF53 at offset 1080 (little-endian)
	return buf[1080] == 0x53 && buf[1081] == 0xEF
}

// isDeviceBlank checks whether the first 128 KiB of dev (covering MBR, GPT,
// XFS, ext2/3/4, swap, ISO9660, btrfs at 64 KiB, LUKS, FAT, NTFS, etc.) are
// entirely zero bytes. Returns false on any non-zero byte or I/O error.
func isDeviceBlank(dev string) bool {
	f, err := os.Open(dev)
	if err != nil {
		return false
	}
	defer f.Close()
	const probeSize = 128 * 1024
	buf := make([]byte, probeSize)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false
	}
	if n < 4096 {
		return false
	}
	for _, b := range buf[:n] {
		if b != 0 {
			return false
		}
	}
	return true
}

func syncAndReboot() error {
	unix.Sync()
	return unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
}

func readPlatformStats() (*GuestStats, error) {
	stats := &GuestStats{}

	// 1. Meminfo
	if f, err := os.Open("/proc/meminfo"); err == nil {
		scanner := bufio.NewScanner(f)
		var totalKB, availKB, freeKB int64
		for scanner.Scan() {
			line := scanner.Text()
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				key := strings.TrimSuffix(fields[0], ":")
				val, _ := strconv.ParseInt(fields[1], 10, 64)
				switch key {
				case "MemTotal":
					totalKB = val
				case "MemAvailable":
					availKB = val
				case "MemFree":
					freeKB = val
				}
			}
		}
		f.Close()
		stats.MemTotalMB = totalKB / 1024
		if availKB > 0 {
			stats.MemUsedMB = (totalKB - availKB) / 1024
		} else {
			stats.MemUsedMB = (totalKB - freeKB) / 1024
		}
	}

	// 2. Uptime
	if data, err := os.ReadFile("/proc/uptime"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) > 0 {
			if upSec, err := strconv.ParseFloat(fields[0], 64); err == nil {
				stats.UptimeSec = int64(upSec)
			}
		}
	}

	// 3. Loadavg
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) >= 3 {
			stats.LoadAvg1, _ = strconv.ParseFloat(fields[0], 64)
			stats.LoadAvg5, _ = strconv.ParseFloat(fields[1], 64)
			stats.LoadAvg15, _ = strconv.ParseFloat(fields[2], 64)
		}
	}

	// 4. Disk stats from /
	var stat unix.Statfs_t
	if err := unix.Statfs("/", &stat); err == nil {
		totalBytes := stat.Blocks * uint64(stat.Bsize)
		freeBytes := stat.Bfree * uint64(stat.Bsize)
		stats.DiskTotalMB = int64(totalBytes / (1024 * 1024))
		stats.DiskUsedMB = int64((totalBytes - freeBytes) / (1024 * 1024))
	}

	// 5. CPU usage estimate from /proc/stat
	if data, err := os.ReadFile("/proc/stat"); err == nil {
		lines := strings.Split(string(data), "\n")
		for _, l := range lines {
			if strings.HasPrefix(l, "cpu ") {
				fields := strings.Fields(l)
				if len(fields) >= 5 {
					user, _ := strconv.ParseFloat(fields[1], 64)
					nice, _ := strconv.ParseFloat(fields[2], 64)
					system, _ := strconv.ParseFloat(fields[3], 64)
					idle, _ := strconv.ParseFloat(fields[4], 64)
					total := user + nice + system + idle
					if total > 0 {
						stats.CPUPercent = ((total - idle) / total) * 100.0
					}
				}
				break
			}
		}
	}

	return stats, nil
}
