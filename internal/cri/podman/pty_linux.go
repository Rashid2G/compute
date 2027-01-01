//go:build linux

package podman

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// PTYStream is an interactive PTY stream supporting terminal resize.
type PTYStream interface {
	io.ReadWriteCloser
	Resize(rows, cols uint16) error
}

func startInteractivePTY(ctx context.Context, bin string, args []string, rows, cols uint16) (PTYStream, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("podman: open /dev/ptmx: %w", err)
	}

	rawConn, err := master.SyscallConn()
	if err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("podman: pty syscall conn: %w", err)
	}

	var ptn int
	var ctlErr error
	if err := rawConn.Control(func(fd uintptr) {
		if e := unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0); e != nil {
			ctlErr = fmt.Errorf("podman: unlock pty: %w", e)
			return
		}
		n, e := unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
		if e != nil {
			ctlErr = fmt.Errorf("podman: get pty number: %w", e)
			return
		}
		ptn = n
		if rows > 0 && cols > 0 {
			_ = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
		}
	}); err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("podman: pty control: %w", err)
	}
	if ctlErr != nil {
		_ = master.Close()
		return nil, ctlErr
	}

	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", ptn), os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("podman: open pty slave: %w", err)
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = defaultWaitDelay

	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = master.Close()
		return nil, err
	}
	_ = slave.Close()

	done := make(chan struct{})
	s := &ptyStream{cmd: cmd, master: master, done: done}
	go func() {
		defer close(done)
		s.waitErr = cmd.Wait()
	}()

	return s, nil
}

type ptyStream struct {
	cmd     *exec.Cmd
	master  *os.File
	done    <-chan struct{}
	waitErr error
	once    sync.Once
}

func (s *ptyStream) Read(p []byte) (int, error) {
	n, err := s.master.Read(p)
	if err != nil {
		if errors.Is(err, syscall.EIO) {
			return n, io.EOF
		}
	}
	return n, err
}

func (s *ptyStream) Write(p []byte) (int, error) {
	return s.master.Write(p)
}

func (s *ptyStream) Resize(rows, cols uint16) error {
	if rows == 0 || cols == 0 {
		return nil
	}
	rawConn, err := s.master.SyscallConn()
	if err != nil {
		return err
	}
	var ioctlErr error
	if err := rawConn.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
	}); err != nil {
		return err
	}
	return ioctlErr
}

func (s *ptyStream) Close() error {
	var err error
	s.once.Do(func() {
		err = s.master.Close()
		if s.cmd.Process != nil {
			_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
		}
		<-s.done
	})
	return err
}
