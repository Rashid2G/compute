package qemu

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultQMPHandshakeTimeout = 5 * time.Second
	maxQMPLineBytes            = 4 * 1024 * 1024
)

// QMPStatus represents the result of QMP query-status.
type QMPStatus struct {
	Running    bool   `json:"running"`
	Singlestep bool   `json:"singlestep"`
	Status     string `json:"status"`
}

// QMPMigrationInfo represents the result of QMP query-migrate.
type QMPMigrationInfo struct {
	Status    string `json:"status"`
	ErrorDesc string `json:"error-desc,omitempty"`
}

// QMPConn is the minimal interface used by Driver for QMP lifecycle control.
type QMPConn interface {
	SystemPowerdown(ctx context.Context) error
	Quit(ctx context.Context) error
	Stop(ctx context.Context) error
	Cont(ctx context.Context) error
	Migrate(ctx context.Context, uri string) error
	QueryMigrate(ctx context.Context) (*QMPMigrationInfo, error)
	QueryStatus(ctx context.Context) (*QMPStatus, error)
	Close() error
}

// QMPClient speaks the QEMU Machine Protocol (JSON-lines) over a Unix domain socket.
type QMPClient struct {
	conn    net.Conn
	reader  *bufio.Reader
	mu      sync.Mutex
	tainted bool
	closed  atomic.Bool
}

type qmpGreeting struct {
	QMP json.RawMessage `json:"QMP"`
}

type qmpCommand struct {
	Execute   string `json:"execute"`
	Arguments any    `json:"arguments,omitempty"`
}

type qmpError struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

type qmpMessage struct {
	Return json.RawMessage `json:"return"`
	Error  *qmpError       `json:"error"`
	Event  string          `json:"event"`
}

// DialQMP connects to a QEMU QMP Unix socket, consumes the greeting banner,
// and negotiates capabilities via `qmp_capabilities`.
func DialQMP(ctx context.Context, sockPath string) (*QMPClient, error) {
	if sockPath == "" {
		return nil, errors.New("qemu: QMP socket path is required")
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("qemu: dial QMP socket %q: %w", sockPath, err)
	}

	dl, ok := ctx.Deadline()
	if !ok {
		dl = time.Now().Add(defaultQMPHandshakeTimeout)
	}
	_ = conn.SetDeadline(dl)
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})

	c := &QMPClient{
		conn:   conn,
		reader: bufio.NewReader(conn),
	}

	line, err := readBoundedLine(c.reader, maxQMPLineBytes)
	stopCancel()
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("qemu: read QMP greeting: %w", ctx.Err())
		}
		return nil, fmt.Errorf("qemu: read QMP greeting: %w", err)
	}
	var greet qmpGreeting
	if err := json.Unmarshal(line, &greet); err != nil || len(greet.QMP) == 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("qemu: invalid QMP greeting banner: %q", string(line))
	}

	if _, err := c.executeLocked(ctx, "qmp_capabilities", nil); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("qemu: negotiate qmp_capabilities: %w", err)
	}

	_ = conn.SetDeadline(time.Time{})
	return c, nil
}

// Execute sends a QMP command and waits for its corresponding return or error
// response, skipping any asynchronous QMP event messages.
func (c *QMPClient) Execute(ctx context.Context, cmd string, args any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.executeLocked(ctx, cmd, args)
}

func (c *QMPClient) executeLocked(ctx context.Context, cmd string, args any) (json.RawMessage, error) {
	if c.tainted || c.closed.Load() {
		return nil, errors.New("qemu: QMP connection closed or tainted after prior transport error")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(dl)
	} else {
		_ = c.conn.SetDeadline(time.Now().Add(defaultQMPHandshakeTimeout))
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = c.conn.SetDeadline(time.Now())
	})
	defer func() {
		stopCancel()
		if !c.tainted && !c.closed.Load() {
			_ = c.conn.SetDeadline(time.Time{})
		}
	}()

	payload, err := json.Marshal(qmpCommand{
		Execute:   cmd,
		Arguments: args,
	})
	if err != nil {
		return nil, fmt.Errorf("qemu: marshal QMP command %q: %w", cmd, err)
	}
	payload = append(payload, '\r', '\n')

	if _, err := c.conn.Write(payload); err != nil {
		c.taintAndCloseLocked()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("qemu: write QMP command %q: %w", cmd, ctx.Err())
		}
		return nil, fmt.Errorf("qemu: write QMP command %q: %w", cmd, err)
	}

	for {
		line, err := readBoundedLine(c.reader, maxQMPLineBytes)
		if err != nil {
			// Taint & close on any post-write error/timeout so a late response
			// cannot desynchronize future commands on this connection.
			c.taintAndCloseLocked()
			if ctx.Err() != nil {
				return nil, fmt.Errorf("qemu: read QMP response for %q: %w", cmd, ctx.Err())
			}
			return nil, fmt.Errorf("qemu: read QMP response for %q: %w", cmd, err)
		}

		var msg qmpMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			c.taintAndCloseLocked()
			return nil, fmt.Errorf("qemu: parse QMP response for %q: %w", cmd, err)
		}

		if msg.Event != "" && msg.Error == nil && len(msg.Return) == 0 {
			continue
		}

		if msg.Error != nil {
			return nil, fmt.Errorf("qemu: QMP %s error (%s): %s", cmd, msg.Error.Class, msg.Error.Desc)
		}
		return msg.Return, nil
	}
}

func (c *QMPClient) taintAndCloseLocked() {
	c.tainted = true
	if c.closed.CompareAndSwap(false, true) && c.conn != nil {
		_ = c.conn.Close()
	}
}

func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(out)+len(frag) > limit {
			return nil, fmt.Errorf("QMP message exceeds %d bytes", limit)
		}
		out = append(out, frag...)
		if err == nil {
			return out, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) && len(out) > 0 {
				return out, nil
			}
			return nil, err
		}
	}
}

// SystemPowerdown requests a graceful ACPI powerdown of the guest VM.
func (c *QMPClient) SystemPowerdown(ctx context.Context) error {
	_, err := c.Execute(ctx, "system_powerdown", nil)
	return err
}

// Quit asks QEMU to exit immediately.
func (c *QMPClient) Quit(ctx context.Context) error {
	_, err := c.Execute(ctx, "quit", nil)
	return err
}

// Stop pauses guest vCPU execution via QMP `stop`.
func (c *QMPClient) Stop(ctx context.Context) error {
	_, err := c.Execute(ctx, "stop", nil)
	return err
}

// Cont resumes paused guest vCPU execution via QMP `cont`.
func (c *QMPClient) Cont(ctx context.Context) error {
	_, err := c.Execute(ctx, "cont", nil)
	return err
}

// Migrate initiates a QMP `migrate` to the given URI (e.g. file snapshot for hibernation).
func (c *QMPClient) Migrate(ctx context.Context, uri string) error {
	_, err := c.Execute(ctx, "migrate", map[string]any{"uri": uri})
	return err
}

// QueryMigrate queries the state of an asynchronous QMP migration via `query-migrate`.
func (c *QMPClient) QueryMigrate(ctx context.Context) (*QMPMigrationInfo, error) {
	raw, err := c.Execute(ctx, "query-migrate", nil)
	if err != nil {
		return nil, err
	}
	var info QMPMigrationInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("qemu: parse query-migrate return: %w", err)
	}
	return &info, nil
}

// QueryStatus queries the VM runstate via QMP query-status.
func (c *QMPClient) QueryStatus(ctx context.Context) (*QMPStatus, error) {
	raw, err := c.Execute(ctx, "query-status", nil)
	if err != nil {
		return nil, err
	}
	var st QMPStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("qemu: parse query-status return: %w", err)
	}
	return &st, nil
}

// Close closes the underlying QMP Unix socket connection without blocking on an
// in-flight Execute call.
func (c *QMPClient) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	return c.conn.Close()
}
