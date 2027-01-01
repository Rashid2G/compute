package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Client handles communication with Firecracker process API over Unix domain socket
type Client struct {
	socketPath string
	httpClient *http.Client
	transport  *http.Transport
}

// NewClient creates an HTTP client connected to Firecracker's Unix domain socket
func NewClient(socketPath string) *Client {
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
	}
	httpClient := &http.Client{
		Transport: transport,
		Timeout:   60 * time.Second,
	}

	return &Client{
		socketPath: socketPath,
		httpClient: httpClient,
		transport:  transport,
	}
}

// Close releases any idle connections held by the underlying HTTP transport.
func (c *Client) Close() {
	if c != nil && c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

func (c *Client) request(ctx context.Context, method, endpoint string, body interface{}) error {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("failed to marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	// In unix socket http requests, host is ignored but must be present
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("firecracker api request failed (%s %s): %w", method, endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		return nil
	}

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return fmt.Errorf("firecracker api error (%s %s, status %d): %s", method, endpoint, resp.StatusCode, string(respBody))
}

// SetMachineConfig configures vCPUs and memory
func (c *Client) SetMachineConfig(ctx context.Context, cfg MachineConfig) error {
	return c.request(ctx, http.MethodPut, "/machine-config", cfg)
}

// SetBootSource sets the kernel image and boot arguments
func (c *Client) SetBootSource(ctx context.Context, bs BootSource) error {
	return c.request(ctx, http.MethodPut, "/boot-source", bs)
}

// AttachDrive attaches a drive (e.g. rootfs)
func (c *Client) AttachDrive(ctx context.Context, drive Drive) error {
	return c.request(ctx, http.MethodPut, "/drives/"+url.PathEscape(drive.DriveID), drive)
}

// AttachNetworkInterface attaches a network TAP interface
func (c *Client) AttachNetworkInterface(ctx context.Context, iface NetworkInterface) error {
	return c.request(ctx, http.MethodPut, "/network-interfaces/"+url.PathEscape(iface.IfaceID), iface)
}

// SetVsock configures the virtio-vsock device
func (c *Client) SetVsock(ctx context.Context, vsock VsockConfig) error {
	return c.request(ctx, http.MethodPut, "/vsock", vsock)
}

// SetEntropy configures the virtio-rng entropy device
func (c *Client) SetEntropy(ctx context.Context) error {
	return c.request(ctx, http.MethodPut, "/entropy", EntropyDevice{})
}

// SetBalloon configures the virtio-balloon memory device
func (c *Client) SetBalloon(ctx context.Context, balloon BalloonConfig) error {
	return c.request(ctx, http.MethodPut, "/balloon", balloon)
}

// StartInstance sends the InstanceStart action
func (c *Client) StartInstance(ctx context.Context) error {
	return c.request(ctx, http.MethodPut, "/actions", Action{ActionType: "InstanceStart"})
}

// Pause pauses the microVM execution
func (c *Client) Pause(ctx context.Context) error {
	return c.request(ctx, http.MethodPatch, "/vm", VMState{State: "Paused"})
}

// Resume resumes a paused microVM
func (c *Client) Resume(ctx context.Context) error {
	return c.request(ctx, http.MethodPatch, "/vm", VMState{State: "Resumed"})
}

// CreateSnapshot creates a snapshot of the microVM state and memory
func (c *Client) CreateSnapshot(ctx context.Context, snapshotPath, memFilePath string) error {
	params := SnapshotCreateParams{
		SnapshotType: "Full",
		SnapshotPath: snapshotPath,
		MemFilePath:  memFilePath,
	}
	return c.request(ctx, http.MethodPut, "/snapshot/create", params)
}

// LoadSnapshot loads a microVM from snapshot files
func (c *Client) LoadSnapshot(ctx context.Context, snapshotPath, memFilePath string, resume bool) error {
	return c.LoadSnapshotWithOptions(ctx, SnapshotLoadParams{
		SnapshotPath: snapshotPath,
		MemFilePath:  memFilePath,
		ResumeVM:     resume,
	})
}

// LoadSnapshotWithOptions loads a microVM snapshot with optional device overrides (TAP/vsock).
// Older Firecracker releases (e.g. v1.10.x) reject unknown fields such as
// network_overrides or vsock_override on PUT /snapshot/load; when Firecracker
// reports an unknown override field, retry without those overrides.
func (c *Client) LoadSnapshotWithOptions(ctx context.Context, params SnapshotLoadParams) error {
	err := c.request(ctx, http.MethodPut, "/snapshot/load", params)
	if err == nil || (len(params.NetworkOverrides) == 0 && params.VsockOverride == nil) {
		return err
	}
	msg := err.Error()
	if strings.Contains(msg, "status 400") && strings.Contains(msg, "unknown field") &&
		(strings.Contains(msg, "network_overrides") || strings.Contains(msg, "vsock_override")) {
		fallback := params
		fallback.NetworkOverrides = nil
		fallback.VsockOverride = nil
		return c.request(ctx, http.MethodPut, "/snapshot/load", fallback)
	}
	return err
}

// SendCtrlAltDel sends Ctrl+Alt+Del for graceful reboot/shutdown
func (c *Client) SendCtrlAltDel(ctx context.Context) error {
	return c.request(ctx, http.MethodPut, "/actions", Action{ActionType: "SendCtrlAltDel"})
}

// WaitForSocket polls until the Firecracker Unix socket exists and accepts connections
func WaitForSocket(socketPath string, timeout time.Duration) error {
	return WaitForSocketContext(context.Background(), socketPath, timeout, nil)
}

// WaitForSocketContext polls until socketPath accepts connections, respecting ctx
// cancellation, timeout, and an optional child-liveness probe checkAlive.
func WaitForSocketContext(ctx context.Context, socketPath string, timeout time.Duration, checkAlive func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	for {
		if checkAlive != nil {
			if err := checkAlive(); err != nil {
				return err
			}
		}
		var d net.Dialer
		dialCtx, dialCancel := context.WithTimeout(ctx, 100*time.Millisecond)
		conn, err := d.DialContext(dialCtx, "unix", socketPath)
		dialCancel()
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if timeout <= 0 {
			return fmt.Errorf("timeout waiting for socket %s: %w", socketPath, err)
		}
		if ctx.Err() != nil {
			return fmt.Errorf("timeout waiting for socket %s: %w", socketPath, ctx.Err())
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timeout waiting for socket %s: %w", socketPath, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// LaunchProcess spawns the Firecracker background process
func LaunchProcess(binaryPath, socketPath, vmID, logPath string) (*exec.Cmd, error) {
	// Clean stale socket
	os.Remove(socketPath)

	args := []string{
		"--api-sock", socketPath,
		"--id", vmID,
	}

	resolvedBin := binaryPath
	if filepath.IsAbs(socketPath) && !filepath.IsAbs(binaryPath) {
		if lookedUp, err := exec.LookPath(binaryPath); err == nil {
			if absBin, absErr := filepath.Abs(lookedUp); absErr == nil {
				resolvedBin = absBin
			} else {
				resolvedBin = lookedUp
			}
		}
	}

	cmd := exec.Command(resolvedBin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if filepath.IsAbs(socketPath) {
		// Run in the VM directory so relative drive/vsock paths baked into snapshots
		// remain portable across worker hosts with different --vms-dir roots.
		cmd.Dir = filepath.Dir(socketPath)
	}

	if logPath != "" {
		logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err == nil {
			defer logFile.Close()
			cmd.Stdout = logFile
			cmd.Stderr = logFile
		}
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start firecracker: %w", err)
	}

	// Callers own reaping cmd via cmd.Wait() (e.g. vm.Manager.watchProcessExit
	// or failure rollback cleanup) to avoid concurrent cmd.Wait() races.
	return cmd, nil
}
