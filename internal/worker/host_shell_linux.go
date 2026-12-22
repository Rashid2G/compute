//go:build linux

package worker

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

type clientShell struct {
	id               string
	master           *os.File
	stdin            *os.File
	reader           *os.File
	closeWriterOnEOF bool
	cmd              *exec.Cmd
	cancel           context.CancelFunc

	writeMu   sync.Mutex
	writeCh   chan []byte
	writeDone bool

	closeOnce sync.Once
	closedCh  chan struct{}
}

func openHostPTY(rows, cols uint16) (master *os.File, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	if err = unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("ioctl TIOCSPTLCK: %w", err)
	}
	ptn, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("ioctl TIOCGPTN: %w", err)
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", ptn)
	slave, err = os.OpenFile(slavePath, os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("open %s: %w", slavePath, err)
	}
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}
	_ = unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{
		Row: rows,
		Col: cols,
	})
	return master, slave, nil
}

func resolveHostShell(requested string) string {
	req := strings.TrimSpace(requested)
	if req != "" {
		// Only allow clean absolute shell paths or bare shell names from PATH.
		if filepath.IsAbs(req) {
			if st, err := os.Stat(req); err == nil && !st.IsDir() {
				return req
			}
		} else if !strings.ContainsAny(req, "/ \t\r\n") {
			if p, err := exec.LookPath(req); err == nil {
				return p
			}
		}
	}
	for _, candidate := range []string{"/bin/bash", "/usr/bin/bash", "/bin/sh"} {
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate
		}
	}
	return "/bin/sh"
}

func newClientShell(id string, master *os.File, cmd *exec.Cmd) *clientShell {
	cs := &clientShell{
		id:       id,
		master:   master,
		cmd:      cmd,
		writeCh:  make(chan []byte, 128),
		closedCh: make(chan struct{}),
	}
	go cs.writeLoop()
	return cs
}

func (cs *clientShell) enqueueWrite(data []byte) {
	if len(data) == 0 {
		return
	}
	cs.writeMu.Lock()
	if cs.writeDone {
		cs.writeMu.Unlock()
		return
	}
	ch := cs.writeCh
	cs.writeMu.Unlock()

	select {
	case ch <- data:
	case <-cs.closedCh:
	}
}

func (cs *clientShell) markRemoteEOF() {
	cs.writeMu.Lock()
	if !cs.writeDone {
		cs.writeDone = true
		close(cs.writeCh)
	}
	cs.writeMu.Unlock()
}

func (cs *clientShell) writeTarget() *os.File {
	if cs.stdin != nil {
		return cs.stdin
	}
	return cs.master
}

func (cs *clientShell) writeLoop() {
	target := cs.writeTarget()
	for data := range cs.writeCh {
		if len(data) == 0 {
			continue
		}
		if target == nil {
			cs.close()
			return
		}
		if _, err := target.Write(data); err != nil {
			cs.close()
			return
		}
	}
	if cs.closeWriterOnEOF && cs.stdin != nil {
		_ = cs.stdin.Close()
	}
}

func (cs *clientShell) resize(rows, cols uint16) {
	if rows == 0 || cols == 0 || cs.master == nil {
		return
	}
	_ = unix.IoctlSetWinsize(int(cs.master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{
		Row: rows,
		Col: cols,
	})
}

func (cs *clientShell) close() {
	cs.closeOnce.Do(func() {
		close(cs.closedCh)
		cs.markRemoteEOF()
		if cs.cancel != nil {
			cs.cancel()
		}
		if cs.cmd != nil && cs.cmd.Process != nil {
			sig := syscall.SIGHUP
			if cs.master == nil {
				sig = syscall.SIGTERM
			}
			_ = syscall.Kill(-cs.cmd.Process.Pid, sig)
			go func(p *os.Process) {
				time.Sleep(250 * time.Millisecond)
				_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
			}(cs.cmd.Process)
		}
		if cs.stdin != nil {
			_ = cs.stdin.Close()
		}
		if cs.reader != nil {
			_ = cs.reader.Close()
		}
		if cs.master != nil {
			_ = cs.master.Close()
		}
	})
}

func (c *Client) closeAllShells() {
	c.shellMu.Lock()
	defer c.shellMu.Unlock()
	for id, cs := range c.shells {
		cs.close()
		delete(c.shells, id)
	}
}

func (c *Client) handleShellOpen(ctx context.Context, open api.WorkerShellOpen) {
	if strings.TrimSpace(open.SessionID) == "" {
		return
	}
	sendClose := func(exitCode int, errMsg string) {
		_ = c.send(ctx, api.WorkerShellClose{
			WorkerMessage: api.WorkerMessage{
				Version:  ProtocolVersion,
				Type:     "worker.shell.close",
				ID:       uuid.NewString(),
				WorkerID: c.WorkerID(),
			},
			SessionID: open.SessionID,
			ExitCode:  exitCode,
			Error:     errMsg,
		})
	}

	if !c.Config.AllowsHostShell() {
		sendClose(1, fmt.Sprintf("host shell disabled by worker policy (host_control=%s)", c.Config.EffectiveHostControlMode()))
		return
	}

	if open.Command != "" {
		c.handleShellCommand(ctx, open, sendClose)
		return
	}

	master, slave, err := openHostPTY(open.Rows, open.Cols)
	if err != nil {
		sendClose(1, err.Error())
		return
	}

	shellPath := resolveHostShell(open.Shell)
	cmd := exec.CommandContext(ctx, shellPath)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}
	cmd.Env = buildHostShellEnv(open.Env)

	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = master.Close()
		sendClose(1, fmt.Sprintf("start shell %s: %v", shellPath, err))
		return
	}
	_ = slave.Close()

	cs := newClientShell(open.SessionID, master, cmd)
	c.shellMu.Lock()
	if c.shells == nil {
		c.shells = make(map[string]*clientShell)
	}
	c.shells[open.SessionID] = cs
	c.shellMu.Unlock()

	// Signal readiness with an empty data frame (matches tunnel protocol).
	if err := c.send(ctx, api.WorkerShellData{
		WorkerMessage: api.WorkerMessage{
			Version:  ProtocolVersion,
			Type:     "worker.shell.data",
			ID:       uuid.NewString(),
			WorkerID: c.WorkerID(),
		},
		SessionID: open.SessionID,
	}); err != nil {
		c.removeShell(open.SessionID)
		cs.close()
		_ = cmd.Wait()
		return
	}

	// Read PTY output until EOF, then reap the process and send worker.shell.close.
	go func() {
		defer func() {
			c.removeShell(open.SessionID)
			cs.close()
		}()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := master.Read(buf)
			if n > 0 {
				frame := api.WorkerShellData{
					WorkerMessage: api.WorkerMessage{
						Version:  ProtocolVersion,
						Type:     "worker.shell.data",
						ID:       uuid.NewString(),
						WorkerID: c.WorkerID(),
					},
					SessionID: open.SessionID,
					Data:      base64.StdEncoding.EncodeToString(buf[:n]),
				}
				if sendErr := c.send(ctx, frame); sendErr != nil {
					break
				}
			}
			if rErr != nil {
				break
			}
		}

		exitCode := 0
		if waitErr := cmd.Wait(); waitErr != nil {
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				exitCode = ee.ExitCode()
			} else if !errors.Is(waitErr, io.EOF) {
				exitCode = 1
			}
		}
		sendClose(exitCode, "")
	}()
}

func buildHostShellEnv(overrides map[string]string) []string {
	env := os.Environ()
	hasTerm := false
	for _, e := range env {
		if strings.HasPrefix(e, "TERM=") {
			hasTerm = true
			break
		}
	}
	if !hasTerm {
		env = append(env, "TERM=xterm-256color")
	}
	for k, v := range overrides {
		k = strings.TrimSpace(k)
		if k == "" || strings.Contains(k, "=") {
			continue
		}
		// Only allow safe terminal metadata env overrides.
		switch k {
		case "TERM", "LANG", "LC_ALL", "COLORTERM":
			env = append(env, k+"="+v)
		}
	}
	return env
}

// handleShellCommand executes a non-interactive command directly with
// `shell -c <command>` without allocating a PTY or injecting shell markers.
func (c *Client) handleShellCommand(ctx context.Context, open api.WorkerShellOpen, sendClose func(int, string)) {
	shellPath := resolveHostShell(open.Shell)
	cmdCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(cmdCtx, shellPath, "-c", open.Command)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
	cmd.Env = buildHostShellEnv(open.Env)

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		cancel()
		sendClose(1, fmt.Sprintf("create stdin pipe: %v", err))
		return
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		cancel()
		sendClose(1, fmt.Sprintf("create output pipe: %v", err))
		return
	}
	cmd.Stdin = stdinR
	cmd.Stdout = outW
	cmd.Stderr = outW

	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = outR.Close()
		_ = outW.Close()
		cancel()
		sendClose(1, fmt.Sprintf("start command %s: %v", shellPath, err))
		return
	}
	_ = stdinR.Close()
	_ = outW.Close()

	cs := &clientShell{
		id:               open.SessionID,
		stdin:            stdinW,
		reader:           outR,
		closeWriterOnEOF: true,
		cmd:              cmd,
		cancel:           cancel,
		writeCh:          make(chan []byte, 128),
		closedCh:         make(chan struct{}),
	}
	go cs.writeLoop()

	c.shellMu.Lock()
	if c.shells == nil {
		c.shells = make(map[string]*clientShell)
	}
	c.shells[open.SessionID] = cs
	c.shellMu.Unlock()

	// Signal readiness with an empty data frame (matches tunnel protocol).
	if err := c.send(ctx, api.WorkerShellData{
		WorkerMessage: api.WorkerMessage{
			Version:  ProtocolVersion,
			Type:     "worker.shell.data",
			ID:       uuid.NewString(),
			WorkerID: c.WorkerID(),
		},
		SessionID: open.SessionID,
	}); err != nil {
		c.removeShell(open.SessionID)
		cs.close()
		_ = cmd.Wait()
		return
	}

	// Stream combined stdout+stderr until EOF, then reap and send worker.shell.close.
	go func() {
		defer func() {
			c.removeShell(open.SessionID)
			cs.close()
		}()
		buf := make([]byte, 32*1024)
		for {
			n, rErr := outR.Read(buf)
			if n > 0 {
				frame := api.WorkerShellData{
					WorkerMessage: api.WorkerMessage{
						Version:  ProtocolVersion,
						Type:     "worker.shell.data",
						ID:       uuid.NewString(),
						WorkerID: c.WorkerID(),
					},
					SessionID: open.SessionID,
					Data:      base64.StdEncoding.EncodeToString(buf[:n]),
				}
				if sendErr := c.send(ctx, frame); sendErr != nil {
					break
				}
			}
			if rErr != nil {
				break
			}
		}

		exitCode := 0
		if waitErr := cmd.Wait(); waitErr != nil {
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				exitCode = ee.ExitCode()
			} else if !errors.Is(waitErr, io.EOF) {
				exitCode = 1
			}
		}
		sendClose(exitCode, "")
	}()
}

func (c *Client) removeShell(sessionID string) *clientShell {
	c.shellMu.Lock()
	defer c.shellMu.Unlock()
	cs := c.shells[sessionID]
	delete(c.shells, sessionID)
	return cs
}

func (c *Client) handleShellData(frame api.WorkerShellData) {
	if frame.SessionID == "" {
		return
	}
	c.shellMu.Lock()
	cs := c.shells[frame.SessionID]
	c.shellMu.Unlock()
	if cs == nil {
		return
	}
	if frame.Data != "" {
		if data, err := base64.StdEncoding.DecodeString(frame.Data); err == nil && len(data) > 0 {
			cs.enqueueWrite(data)
		}
	}
	if frame.EOF {
		cs.markRemoteEOF()
	}
}

func (c *Client) handleShellResize(frame api.WorkerShellResize) {
	if frame.SessionID == "" {
		return
	}
	c.shellMu.Lock()
	cs := c.shells[frame.SessionID]
	c.shellMu.Unlock()
	if cs == nil {
		return
	}
	cs.resize(frame.Rows, frame.Cols)
}

func (c *Client) handleShellClose(frame api.WorkerShellClose) {
	if frame.SessionID == "" {
		return
	}
	if cs := c.removeShell(frame.SessionID); cs != nil {
		cs.close()
	}
}
