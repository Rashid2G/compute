//go:build linux

package podman

import (
	"context"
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
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("podman: open /dev/ptmx: %w", err)
	}

	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("podman: unlock pty: %w", err)
	}
	ptn, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("podman: get pty number: %w", err)
	}

	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", ptn), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		return nil, fmt.Errorf("podman: open pty slave: %w", err)
	}
	if rows > 0 && cols > 0 {
		_ = unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
	}

	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = master.Close()
		return nil, err
	}
	_ = slave.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()

	return &ptyStream{cmd: cmd, master: master, done: done}, nil
}

type ptyStream struct {
	cmd    *exec.Cmd
	master *os.File
	done   <-chan struct{}
	once   sync.Once
}

func (s *ptyStream) Read(p []byte) (int, error) {
	n, err := s.master.Read(p)
	if err != nil {
		if pathErr, ok := err.(*os.PathError); ok && pathErr.Err == syscall.EIO {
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
	return unix.IoctlSetWinsize(int(s.master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
}

func (s *ptyStream) Close() error {
	var err error
	s.once.Do(func() {
		err = s.master.Close()
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		<-s.done
	})
	return err
}
