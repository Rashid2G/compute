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

func openPTY(rows, cols uint16) (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}

	unlock := 0
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, unlock); err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("ioctl TIOCSPTLCK: %w", err)
	}

	ptn, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("ioctl TIOCGPTN: %w", err)
	}

	slavePath := fmt.Sprintf("/dev/pts/%d", ptn)
	slave, err := os.OpenFile(slavePath, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("open %s: %w", slavePath, err)
	}

	if rows > 0 && cols > 0 {
		ws := &unix.Winsize{Row: rows, Col: cols}
		_ = unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, ws)
	}

	return master, slave, nil
}

func startInteractivePTY(ctx context.Context, spec CommandSpec) (io.ReadWriteCloser, error) {
	master, slave, err := openPTY(spec.Rows, spec.Cols)
	if err != nil {
		return nil, err
	}

	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	cmd.Env = spec.Env
	cmd.Dir = spec.Dir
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
	// Close the slave descriptor in the parent so EOF propagates when the child exits.
	_ = slave.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()

	return &ptyStream{
		cmd:    cmd,
		master: master,
		done:   done,
	}, nil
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
		// Linux PTY master returns EIO once the slave side closes; normalize to io.EOF.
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
	ws := &unix.Winsize{Row: rows, Col: cols}
	return unix.IoctlSetWinsize(int(s.master.Fd()), unix.TIOCSWINSZ, ws)
}

func (s *ptyStream) Close() error {
	var closeErr error
	s.once.Do(func() {
		closeErr = s.master.Close()
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		<-s.done
	})
	return closeErr
}
