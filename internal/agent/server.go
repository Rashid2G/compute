package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Server coordinates dispatching requests and handling client vsock connections.
type Server struct {
	// Optional hook for graceful poweroff
	OnShutdown func()
}

// NewServer creates a new agent Server.
func NewServer() *Server {
	return &Server{}
}

const (
	// maxExecOutputBytes caps captured stdout/stderr per non-streaming Exec so a
	// noisy command cannot OOM PID 1 (and panic the microVM).
	maxExecOutputBytes = 16 * 1024 * 1024
	// maxFileTransferBytes caps FileRead and FileWrite payloads at 50 MiB.
	maxFileTransferBytes = 50 * 1024 * 1024
	execWaitDelay        = 500 * time.Millisecond
)

var (
	childReapMu   sync.RWMutex
	trackedPIDsMu sync.Mutex
	trackedPIDs   = make(map[int]struct{})
)

// StartTrackedCmd starts cmd while holding the shared reaper read-lock and
// registers cmd.Process.Pid so a PID-1 zombie reaper will never reap it before
// cmd.Wait() finishes. Callers MUST invoke the returned untrack callback AFTER
// cmd.Wait() returns.
func StartTrackedCmd(cmd *exec.Cmd) (func(), error) {
	childReapMu.RLock()
	err := cmd.Start()
	var pid int
	if err == nil && cmd.Process != nil {
		pid = cmd.Process.Pid
		trackedPIDsMu.Lock()
		trackedPIDs[pid] = struct{}{}
		trackedPIDsMu.Unlock()
	}
	childReapMu.RUnlock()
	if err != nil {
		return func() {}, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if pid > 0 {
				trackedPIDsMu.Lock()
				delete(trackedPIDs, pid)
				trackedPIDsMu.Unlock()
			}
		})
	}, nil
}

// IsTrackedChildPID reports whether pid is currently owned by an active os/exec command.
func IsTrackedChildPID(pid int) bool {
	trackedPIDsMu.Lock()
	_, ok := trackedPIDs[pid]
	trackedPIDsMu.Unlock()
	return ok
}

// WithReapLock runs fn exclusively against StartTrackedCmd so no child process
// can be spawned and missed between cmd.Start() and PID registration.
func WithReapLock(fn func(isTracked func(pid int) bool)) {
	childReapMu.Lock()
	defer childReapMu.Unlock()
	fn(IsTrackedChildPID)
}

type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		return c.buf.Write(p)
	}
	rem := c.limit - c.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = c.buf.Write(p)
		} else {
			_, _ = c.buf.Write(p[:rem])
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte {
	return c.buf.Bytes()
}

func (c *cappedBuffer) String() string {
	if c.truncated {
		return c.buf.String() + "\n... [output truncated]"
	}
	return c.buf.String()
}

type callbackWriter struct {
	fn func([]byte)
}

func (w callbackWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		cp := make([]byte, len(p))
		copy(cp, p)
		w.fn(cp)
	}
	return len(p), nil
}

func configureProcessGroupKill(cmd *exec.Cmd, pty bool) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if pty {
		cmd.SysProcAttr.Setsid = true
		cmd.SysProcAttr.Setctty = true
	} else {
		cmd.SysProcAttr.Setpgid = true
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = execWaitDelay
}

func signalProcessGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 1 {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
		_ = cmd.Process.Signal(sig)
	}
}

// HandleConn manages the lifecycle of a single incoming connection.
func (s *Server) HandleConn(conn net.Conn) {
	defer conn.Close()

	reader := bufio.NewReader(conn)
	line, err := readBoundedLine(reader, maxControlLineBytes)
	if err != nil {
		return
	}

	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		s.writeResponse(conn, Response{Status: StatusError, Error: "malformed JSON: " + err.Error()})
		return
	}

	if req.Action == ActionExecStream {
		s.handleExecStream(conn, reader, req)
		return
	}

	res := s.Dispatch(req)
	s.writeResponse(conn, res)

	if req.Action == ActionShutdown {
		if s.OnShutdown != nil {
			s.OnShutdown()
		} else {
			go func() {
				time.Sleep(100 * time.Millisecond)
				_ = syncAndReboot()
			}()
		}
	}
}

func (s *Server) writeResponse(w io.Writer, res Response) {
	data, _ := json.Marshal(res)
	data = append(data, '\n')
	_, _ = w.Write(data)
}

// Dispatch executes a non-streaming action and returns the Response.
func (s *Server) Dispatch(req Request) Response {
	switch req.Action {
	case ActionPing:
		return Response{Status: StatusOK, Stdout: "pong", Version: "1.0"}
	case ActionReady:
		return Response{Status: StatusOK, Version: "1.0"}
	case ActionExec:
		return s.handleExec(req)
	case ActionFileRead:
		return s.handleFileRead(req)
	case ActionFileWrite:
		return s.handleFileWrite(req)
	case ActionFileList:
		return s.handleFileList(req)
	case ActionFileMkdir:
		return s.handleFileMkdir(req)
	case ActionFileRemove:
		return s.handleFileRemove(req)
	case ActionFileStat:
		return s.handleFileStat(req)
	case ActionProcList:
		return s.handleProcList(req)
	case ActionProcStart:
		return s.handleProcStart(req)
	case ActionProcKill:
		return s.handleProcKill(req)
	case ActionVolumeMount:
		return s.handleVolumeMount(req)
	case ActionVolumeUnmount:
		return s.handleVolumeUnmount(req)
	case ActionStats:
		return s.handleStats(req)
	case ActionClockSync:
		return s.handleClockSync(req)
	case ActionShutdown:
		return Response{Status: StatusOK, Stdout: "sync complete, shutting down"}
	default:
		return Response{Status: StatusError, Error: fmt.Sprintf("unknown action: %s", req.Action)}
	}
}

func (s *Server) handleExec(req Request) Response {
	cmdArgs := req.Cmd
	if len(cmdArgs) == 0 && req.Command != "" {
		cmdArgs = []string{"sh", "-c", req.Command}
	}
	if len(cmdArgs) == 0 {
		return Response{Status: StatusError, Error: "empty command"}
	}

	ctx := context.Background()
	var cancel context.CancelFunc
	if req.TimeoutSec > 0 {
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSec)*time.Second)
		defer cancel()
	}

	cmd := exec.CommandContext(ctx, cmdArgs[0], cmdArgs[1:]...)
	configureProcessGroupKill(cmd, false)
	if req.WorkDir != "" {
		cmd.Dir = req.WorkDir
	}
	if len(req.Env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range req.Env {
			cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
		}
	}

	if err := applyUserCredential(cmd, req); err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}

	if len(req.StdinBytes) > 0 {
		cmd.Stdin = bytes.NewReader(req.StdinBytes)
	} else if req.Stdin != "" {
		cmd.Stdin = strings.NewReader(req.Stdin)
	}

	stdoutBuf := &cappedBuffer{limit: maxExecOutputBytes}
	stderrBuf := &cappedBuffer{limit: maxExecOutputBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	start := time.Now()
	untrack, err := StartTrackedCmd(cmd)
	if err == nil {
		err = cmd.Wait()
		untrack()
	}
	duration := time.Since(start).Milliseconds()

	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
			if stderrBuf.buf.Len() == 0 {
				_, _ = stderrBuf.Write([]byte(err.Error()))
			}
		}
	}

	res := Response{
		Status:     StatusOK,
		ExitCode:   exitCode,
		DurationMS: duration,
	}
	if req.Binary {
		res.StdoutBytes = stdoutBuf.Bytes()
		res.StderrBytes = stderrBuf.Bytes()
	} else {
		res.Stdout = stdoutBuf.String()
		res.Stderr = stderrBuf.String()
	}
	return res
}

func (s *Server) handleExecStream(conn net.Conn, reader *bufio.Reader, req Request) {
	if req.Binary {
		s.handleBinaryExecStream(conn, reader, req)
		return
	}

	var writeMu sync.Mutex
	sendFrame := func(f StreamFrame) {
		writeMu.Lock()
		defer writeMu.Unlock()
		data, err := json.Marshal(f)
		if err == nil {
			_, _ = conn.Write(append(data, '\n'))
		}
	}

	cmdArgs := req.Cmd
	if len(cmdArgs) == 0 && req.Command != "" {
		cmdArgs = []string{"sh", "-c", req.Command}
	}
	if len(cmdArgs) == 0 {
		sendFrame(StreamFrame{Type: FrameError, Error: "empty command"})
		sendFrame(StreamFrame{Type: FrameExit, ExitCode: 1})
		return
	}

	var ctx context.Context
	var cancel context.CancelFunc
	if req.TimeoutSec > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), time.Duration(req.TimeoutSec)*time.Second)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	defer cancel()

	cmd := exec.CommandContext(ctx, cmdArgs[0], cmdArgs[1:]...)
	if req.WorkDir != "" {
		cmd.Dir = req.WorkDir
	}
	if len(req.Env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range req.Env {
			cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
		}
	}

	if err := applyUserCredential(cmd, req); err != nil {
		sendFrame(StreamFrame{Type: FrameError, Error: err.Error()})
		sendFrame(StreamFrame{Type: FrameExit, ExitCode: 1})
		return
	}

	if req.PTY {
		master, slave, err := openPTY(req.Rows, req.Cols)
		if err == nil {
			if cmd.SysProcAttr != nil && cmd.SysProcAttr.Credential != nil {
				chownPTYSlave(slave, cmd.SysProcAttr.Credential)
			}
			cmd.Stdin = slave
			cmd.Stdout = slave
			cmd.Stderr = slave
			configureProcessGroupKill(cmd, true)

			untrack, startErr := StartTrackedCmd(cmd)
			if startErr != nil {
				_ = master.Close()
				_ = slave.Close()
				sendFrame(StreamFrame{Type: FrameError, Error: startErr.Error()})
				sendFrame(StreamFrame{Type: FrameExit, ExitCode: 1})
				return
			}
			_ = slave.Close() // slave closed in parent

			var closeMasterOnce sync.Once
			closeMaster := func() {
				closeMasterOnce.Do(func() {
					_ = master.Close()
				})
			}
			defer closeMaster()

			readDone := make(chan struct{})
			// Read PTY output -> stream frames
			go func() {
				defer close(readDone)
				buf := make([]byte, 8192)
				for {
					n, rErr := master.Read(buf)
					if n > 0 {
						sendFrame(StreamFrame{Type: FrameStdout, Data: string(buf[:n])})
					}
					if rErr != nil {
						break
					}
				}
			}()

			// Read client frames -> PTY control
			go func() {
				for {
					line, rErr := readBoundedLine(reader, maxStreamLineBytes)
					if len(line) > 0 {
						var inFrame StreamFrame
						if jErr := json.Unmarshal(line, &inFrame); jErr == nil {
							switch inFrame.Type {
							case FrameStdin:
								_, _ = master.Write([]byte(inFrame.Data))
							case FrameResize:
								if inFrame.Rows > 0 && inFrame.Cols > 0 {
									_ = ResizePTY(master, inFrame.Rows, inFrame.Cols)
								}
							case FrameSignal:
								signalProcessGroup(cmd, parseSignal(inFrame.Signal))
							}
						}
					}
					if rErr != nil {
						cancel()
						break
					}
				}
			}()

			waitErr := cmd.Wait()
			untrack()
			select {
			case <-readDone:
			case <-time.After(500 * time.Millisecond):
			}
			closeMaster()
			<-readDone

			exitCode := 0
			if waitErr != nil {
				if exitErr, ok := waitErr.(*exec.ExitError); ok {
					exitCode = exitErr.ExitCode()
				} else {
					exitCode = 1
				}
			}
			sendFrame(StreamFrame{Type: FrameExit, ExitCode: exitCode})
			return
		}
		// Fallback to pipes if PTY creation fails
	}

	configureProcessGroupKill(cmd, false)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		sendFrame(StreamFrame{Type: FrameError, Error: err.Error()})
		sendFrame(StreamFrame{Type: FrameExit, ExitCode: 1})
		return
	}
	cmd.Stdout = callbackWriter{fn: func(b []byte) {
		sendFrame(StreamFrame{Type: FrameStdout, Data: string(b)})
	}}
	cmd.Stderr = callbackWriter{fn: func(b []byte) {
		sendFrame(StreamFrame{Type: FrameStderr, Data: string(b)})
	}}

	untrack, err := StartTrackedCmd(cmd)
	if err != nil {
		_ = stdinPipe.Close()
		sendFrame(StreamFrame{Type: FrameError, Error: err.Error()})
		sendFrame(StreamFrame{Type: FrameExit, ExitCode: 1})
		return
	}

	// Incoming frames from client
	go func() {
		for {
			line, rErr := readBoundedLine(reader, maxStreamLineBytes)
			if len(line) > 0 {
				var inFrame StreamFrame
				if jErr := json.Unmarshal(line, &inFrame); jErr == nil {
					switch inFrame.Type {
					case FrameStdin:
						_, _ = stdinPipe.Write([]byte(inFrame.Data))
					case FrameEOF:
						_ = stdinPipe.Close()
					case FrameSignal:
						signalProcessGroup(cmd, parseSignal(inFrame.Signal))
					}
				}
			}
			if rErr != nil {
				_ = stdinPipe.Close()
				cancel()
				break
			}
		}
	}()

	waitErr := cmd.Wait()
	untrack()
	_ = stdinPipe.Close()

	exitCode := 0
	if waitErr != nil {
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}
	sendFrame(StreamFrame{Type: FrameExit, ExitCode: exitCode})
}

func (s *Server) handleBinaryExecStream(conn net.Conn, reader *bufio.Reader, req Request) {
	var writeMu sync.Mutex
	sendFrame := func(typ byte, payload []byte) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = WriteBinFrame(conn, typ, payload)
	}

	cmdArgs := req.Cmd
	if len(cmdArgs) == 0 && req.Command != "" {
		cmdArgs = []string{"sh", "-c", req.Command}
	}
	if len(cmdArgs) == 0 {
		sendFrame(BinFrameError, []byte("empty command"))
		sendFrame(BinFrameExit, EncodeExitPayload(1))
		return
	}

	var ctx context.Context
	var cancel context.CancelFunc
	if req.TimeoutSec > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), time.Duration(req.TimeoutSec)*time.Second)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	defer cancel()

	cmd := exec.CommandContext(ctx, cmdArgs[0], cmdArgs[1:]...)
	if req.WorkDir != "" {
		cmd.Dir = req.WorkDir
	}
	if len(req.Env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range req.Env {
			cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
		}
	}

	if err := applyUserCredential(cmd, req); err != nil {
		sendFrame(BinFrameError, []byte(err.Error()))
		sendFrame(BinFrameExit, EncodeExitPayload(1))
		return
	}

	if req.PTY {
		master, slave, err := openPTY(req.Rows, req.Cols)
		if err == nil {
			if cmd.SysProcAttr != nil && cmd.SysProcAttr.Credential != nil {
				chownPTYSlave(slave, cmd.SysProcAttr.Credential)
			}
			cmd.Stdin = slave
			cmd.Stdout = slave
			cmd.Stderr = slave
			configureProcessGroupKill(cmd, true)

			untrack, startErr := StartTrackedCmd(cmd)
			if startErr != nil {
				_ = master.Close()
				_ = slave.Close()
				sendFrame(BinFrameError, []byte(startErr.Error()))
				sendFrame(BinFrameExit, EncodeExitPayload(1))
				return
			}
			_ = slave.Close()

			var closeMasterOnce sync.Once
			closeMaster := func() {
				closeMasterOnce.Do(func() {
					_ = master.Close()
				})
			}
			defer closeMaster()

			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				buf := make([]byte, 8192)
				for {
					n, rErr := master.Read(buf)
					if n > 0 {
						sendFrame(BinFrameStdout, buf[:n])
					}
					if rErr != nil {
						break
					}
				}
			}()

			go func() {
				for {
					typ, payload, rErr := ReadBinFrame(reader)
					if rErr != nil {
						cancel()
						break
					}
					switch typ {
					case BinFrameStdin:
						if len(payload) > 0 {
							_, _ = master.Write(payload)
						}
					case BinFrameResize:
						if rows, cols, pErr := DecodeResizePayload(payload); pErr == nil && rows > 0 && cols > 0 {
							_ = ResizePTY(master, rows, cols)
						}
					case BinFrameSignal:
						signalProcessGroup(cmd, parseSignal(string(payload)))
					}
				}
			}()

			waitErr := cmd.Wait()
			untrack()
			select {
			case <-readDone:
			case <-time.After(500 * time.Millisecond):
			}
			closeMaster()
			<-readDone

			exitCode := 0
			if waitErr != nil {
				if exitErr, ok := waitErr.(*exec.ExitError); ok {
					exitCode = exitErr.ExitCode()
				} else {
					exitCode = 1
				}
			}
			sendFrame(BinFrameExit, EncodeExitPayload(exitCode))
			return
		}
		// Fallback to pipes if PTY creation fails.
	}

	configureProcessGroupKill(cmd, false)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		sendFrame(BinFrameError, []byte(err.Error()))
		sendFrame(BinFrameExit, EncodeExitPayload(1))
		return
	}
	cmd.Stdout = callbackWriter{fn: func(b []byte) {
		sendFrame(BinFrameStdout, b)
	}}
	cmd.Stderr = callbackWriter{fn: func(b []byte) {
		sendFrame(BinFrameStderr, b)
	}}

	untrack, err := StartTrackedCmd(cmd)
	if err != nil {
		_ = stdinPipe.Close()
		sendFrame(BinFrameError, []byte(err.Error()))
		sendFrame(BinFrameExit, EncodeExitPayload(1))
		return
	}

	go func() {
		for {
			typ, payload, rErr := ReadBinFrame(reader)
			if rErr != nil {
				_ = stdinPipe.Close()
				cancel()
				break
			}
			switch typ {
			case BinFrameStdin:
				if len(payload) > 0 {
					_, _ = stdinPipe.Write(payload)
				}
			case BinFrameEOF:
				_ = stdinPipe.Close()
			case BinFrameSignal:
				signalProcessGroup(cmd, parseSignal(string(payload)))
			}
		}
	}()

	waitErr := cmd.Wait()
	untrack()
	_ = stdinPipe.Close()

	exitCode := 0
	if waitErr != nil {
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}
	sendFrame(BinFrameExit, EncodeExitPayload(exitCode))
}

func parseSignal(sig string) syscall.Signal {
	switch strings.ToUpper(strings.TrimPrefix(sig, "SIG")) {
	case "INT":
		return syscall.SIGINT
	case "KILL":
		return syscall.SIGKILL
	case "HUP":
		return syscall.SIGHUP
	case "QUIT":
		return syscall.SIGQUIT
	case "USR1":
		return syscall.SIGUSR1
	case "USR2":
		return syscall.SIGUSR2
	default:
		return syscall.SIGTERM
	}
}

func (s *Server) handleFileRead(req Request) Response {
	if req.Path == "" {
		return Response{Status: StatusError, Error: "missing file path"}
	}
	clean := filepath.Clean(req.Path)
	// Open with O_NONBLOCK so FIFOs cannot block the handler, then fstat the
	// opened descriptor to avoid TOCTOU races and reject non-regular files
	// (such as /dev/zero, pipes, sockets, or directories).
	f, err := os.OpenFile(clean, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}
	if info.IsDir() {
		return Response{Status: StatusError, Error: "path is a directory"}
	}
	if !info.Mode().IsRegular() {
		return Response{Status: StatusError, Error: "path is not a regular file"}
	}
	if info.Size() > maxFileTransferBytes {
		return Response{Status: StatusError, Error: "file size exceeds 50MB limit"}
	}

	data, err := io.ReadAll(io.LimitReader(f, maxFileTransferBytes+1))
	if err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}
	if len(data) > maxFileTransferBytes {
		return Response{Status: StatusError, Error: "file size exceeds 50MB limit"}
	}

	content := string(data)
	format := "text"
	if strings.ToLower(req.Format) == "base64" {
		content = base64.StdEncoding.EncodeToString(data)
		format = "base64"
	}

	return Response{
		Status:  StatusOK,
		Content: content,
		Format:  format,
		Size:    int64(len(data)),
	}
}

func (s *Server) handleFileWrite(req Request) Response {
	if req.Path == "" {
		return Response{Status: StatusError, Error: "missing file path"}
	}
	clean := filepath.Clean(req.Path)
	var data []byte
	var err error

	if strings.ToLower(req.Format) == "base64" {
		data, err = base64.StdEncoding.DecodeString(req.Content)
		if err != nil {
			return Response{Status: StatusError, Error: "invalid base64 content: " + err.Error()}
		}
	} else {
		data = []byte(req.Content)
	}
	if len(data) > maxFileTransferBytes {
		return Response{Status: StatusError, Error: "file size exceeds 50MB limit"}
	}

	if err := os.MkdirAll(filepath.Dir(clean), 0755); err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}

	mode := os.FileMode(0644)
	if req.Mode > 0 {
		mode = os.FileMode(req.Mode)
	}

	if err := os.WriteFile(clean, data, mode); err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}
	if req.Mode > 0 {
		_ = os.Chmod(clean, mode)
	}

	return Response{
		Status: StatusOK,
		Size:   int64(len(data)),
	}
}

func (s *Server) handleFileList(req Request) Response {
	dir := req.Path
	if dir == "" {
		dir = "."
	}
	clean := filepath.Clean(dir)

	entries, err := os.ReadDir(clean)
	if err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}

	var results []FileInfo
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		results = append(results, FileInfo{
			Name:    e.Name(),
			Path:    filepath.Join(clean, e.Name()),
			Size:    info.Size(),
			Mode:    uint32(info.Mode()),
			IsDir:   e.IsDir(),
			ModTime: info.ModTime(),
		})
	}

	return Response{
		Status:  StatusOK,
		Entries: results,
	}
}

func (s *Server) handleFileMkdir(req Request) Response {
	if req.Path == "" {
		return Response{Status: StatusError, Error: "missing directory path"}
	}
	mode := os.FileMode(0755)
	if req.Mode > 0 {
		mode = os.FileMode(req.Mode)
	}
	if err := os.MkdirAll(filepath.Clean(req.Path), mode); err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}
	return Response{Status: StatusOK}
}

func (s *Server) handleFileRemove(req Request) Response {
	if req.Path == "" {
		return Response{Status: StatusError, Error: "missing path to remove"}
	}
	clean := filepath.Clean(req.Path)
	if clean == "/" || clean == "." {
		return Response{Status: StatusError, Error: "refusing to remove root or current directory"}
	}
	var err error
	if req.Recursive {
		err = os.RemoveAll(clean)
	} else {
		err = os.Remove(clean)
	}
	if err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}
	return Response{Status: StatusOK}
}

func (s *Server) handleFileStat(req Request) Response {
	if req.Path == "" {
		return Response{Status: StatusError, Error: "missing file path"}
	}
	clean := filepath.Clean(req.Path)
	info, err := os.Stat(clean)
	if err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}
	return Response{
		Status: StatusOK,
		FileInfo: &FileInfo{
			Name:    info.Name(),
			Path:    clean,
			Size:    info.Size(),
			Mode:    uint32(info.Mode()),
			IsDir:   info.IsDir(),
			ModTime: info.ModTime(),
		},
	}
}

func (s *Server) handleProcList(req Request) Response {
	// Query processes via ps
	out, err := exec.Command("ps", "-eo", "pid,ppid,user,%cpu,%mem,stat,comm,args", "--no-headers").Output()
	if err != nil {
		return Response{Status: StatusError, Error: "failed to list processes: " + err.Error()}
	}

	var procs []Process
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		fields := strings.Fields(l)
		if len(fields) < 7 {
			continue
		}
		pid, _ := strconv.Atoi(fields[0])
		ppid, _ := strconv.Atoi(fields[1])
		cpu, _ := strconv.ParseFloat(fields[3], 64)
		mem, _ := strconv.ParseFloat(fields[4], 64)
		args := strings.Join(fields[7:], " ")
		if args == "" {
			args = fields[6]
		}
		procs = append(procs, Process{
			PID:     pid,
			PPID:    ppid,
			User:    fields[2],
			CPU:     cpu,
			Memory:  mem,
			Status:  fields[5],
			Command: fields[6],
			Args:    args,
		})
	}

	return Response{
		Status:    StatusOK,
		Processes: procs,
	}
}

func (s *Server) handleProcStart(req Request) Response {
	cmdArgs := req.Cmd
	if len(cmdArgs) == 0 && req.Command != "" {
		cmdArgs = []string{"sh", "-c", req.Command}
	}
	if len(cmdArgs) == 0 {
		return Response{Status: StatusError, Error: "empty command"}
	}

	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	if req.WorkDir != "" {
		cmd.Dir = req.WorkDir
	}
	if len(req.Env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range req.Env {
			cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", k, v))
		}
	}

	// Detach process into its own session
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}

	if err := applyUserCredential(cmd, req); err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}

	// Never write to a predictable shared /tmp file (symlink hijack & tmpfs fill).
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err == nil {
		cmd.Stdout = devNull
		cmd.Stderr = devNull
	}

	untrack, err := StartTrackedCmd(cmd)
	if err != nil {
		if devNull != nil {
			_ = devNull.Close()
		}
		return Response{Status: StatusError, Error: "failed to start process: " + err.Error()}
	}
	if devNull != nil {
		_ = devNull.Close()
	}

	pid := cmd.Process.Pid
	go func() {
		_ = cmd.Wait()
		untrack()
	}()

	return Response{
		Status: StatusOK,
		PID:    pid,
	}
}

func (s *Server) handleProcKill(req Request) Response {
	if req.PID <= 1 {
		return Response{Status: StatusError, Error: "invalid or protected pid"}
	}
	sig := parseSignal(req.Signal)
	proc, err := os.FindProcess(req.PID)
	if err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}
	if err := proc.Signal(sig); err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}
	return Response{Status: StatusOK, PID: req.PID}
}

func (s *Server) handleVolumeMount(req Request) Response {
	if req.Device == "" || req.MountPoint == "" {
		return Response{Status: StatusError, Error: "missing device or mount_point"}
	}
	if err := os.MkdirAll(req.MountPoint, 0755); err != nil {
		return Response{Status: StatusError, Error: "failed to create mountpoint: " + err.Error()}
	}
	if err := mountDev(req.Device, req.MountPoint, req.FSType, req.ReadOnly); err != nil {
		return Response{Status: StatusError, Error: "mount failed: " + err.Error()}
	}
	return Response{Status: StatusOK}
}

func (s *Server) handleVolumeUnmount(req Request) Response {
	if req.MountPoint == "" {
		return Response{Status: StatusError, Error: "missing mount_point"}
	}
	if err := unmountDev(req.MountPoint); err != nil {
		return Response{Status: StatusError, Error: "unmount failed: " + err.Error()}
	}
	return Response{Status: StatusOK}
}

func (s *Server) handleStats(req Request) Response {
	stats, err := readPlatformStats()
	if err != nil {
		return Response{Status: StatusError, Error: err.Error()}
	}
	return Response{
		Status: StatusOK,
		Stats:  stats,
	}
}

func (s *Server) handleClockSync(req Request) Response {
	nano := req.UnixNano
	if nano <= 0 {
		nano = time.Now().UnixNano()
	}
	if err := setClock(nano); err != nil {
		return Response{Status: StatusError, Error: "clock sync failed: " + err.Error()}
	}
	return Response{
		Status:          StatusOK,
		CurrentUnixNano: time.Now().UnixNano(),
	}
}
