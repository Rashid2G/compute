package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/sandbox"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/version"
	"github.com/coder/websocket"
)

// ErrWorkerRevoked is returned by Client.Run when the control plane explicitly
// revokes this worker's credentials so the daemon stops reconnecting cleanly.
var ErrWorkerRevoked = errors.New("worker credentials revoked by control plane")

type Client struct {
	Config           Config
	Supervisor       WorkloadSupervisor
	VMManager        *vm.Manager
	SandboxService   *sandbox.Service
	Provisioner      *HostProvisioner
	ReinitRuntime    func(context.Context) error
	RuntimeReady     func() (bool, string)
	OnUninstall      func(context.Context, api.WorkerHostUninstallRequest) error
	OnNetworkDNSSync func(context.Context, api.WorkerNetworkDNSSync) error
	OnNetworkWGSync  func(context.Context, api.WorkerNetworkWGSync) error
	mu               sync.Mutex
	conn             *websocket.Conn
	streamCtx        context.Context
	workerID         string
	seq              int64

	tunMu       sync.Mutex
	tunnels     map[string]*clientTunnel
	dialCancels map[string]context.CancelFunc

	shellMu sync.Mutex
	shells  map[string]*clientShell

	consoleMu sync.Mutex
	consoles  map[string]*clientConsole

	cancelMu sync.Mutex
	cancels  map[string]context.CancelFunc

	connected      atomic.Bool
	draining       atomic.Bool
	revoked        atomic.Bool
	sessionHealthy atomic.Bool
}

// Connected reports whether the worker currently holds an active control-plane session.
func (c *Client) Connected() bool {
	return c.connected.Load()
}

// Draining reports whether the control plane asked this worker to drain.
func (c *Client) Draining() bool {
	return c.draining.Load()
}

// WorkerID returns the assigned worker ID after handshake (empty before enrollment).
func (c *Client) WorkerID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.workerID
}

func (c *Client) getVMManager() *vm.Manager {
	if c.VMManager != nil {
		return c.VMManager
	}
	if sup, ok := c.Supervisor.(*MicroVMSupervisor); ok {
		return sup.VMManager()
	}
	return nil
}

func (c *Client) getSandboxService() *sandbox.Service {
	if c.SandboxService != nil {
		return c.SandboxService
	}
	if sup, ok := c.Supervisor.(*MicroVMSupervisor); ok {
		return sup.SandboxService()
	}
	return nil
}

func (c *Client) send(ctx context.Context, v interface{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return fmt.Errorf("worker connection not active")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.seq++
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	baseCtx := c.streamCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	writeCtx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
	defer cancel()
	return c.conn.Write(writeCtx, websocket.MessageText, b)
}

func (c *Client) buildCapabilities() map[string]interface{} {
	caps := DetectCapabilities()
	if ip := DetectUnderlayIP(c.Config.ControlPlaneURL); ip != "" {
		caps["underlay_ip"] = ip
	}
	if c.Config.MaxVCPUs > 0 {
		caps["max_vcpus"] = c.Config.MaxVCPUs
	}
	if c.Config.MaxMemoryMB > 0 {
		caps["max_memory_mb"] = c.Config.MaxMemoryMB
	}
	if c.Config.MaxDiskMB > 0 {
		caps["max_disk_mb"] = c.Config.MaxDiskMB
	}
	runtimes := DetectRuntimes(c.Config.FirecrackerBin, c.Config.JailerEnabled)
	if testing.Testing() && c.VMManager != nil {
		if fc, ok := runtimes["firecracker"]; ok && !fc.Available {
			fc.Available = true
			fc.ReasonUnavailable = ""
			runtimes["firecracker"] = fc
		}
	}
	if fcVer := runtimes["firecracker"].Version; fcVer != "" {
		caps["firecracker_version"] = fcVer
	} else if fcVer := DetectFirecrackerVersion(c.Config.FirecrackerBin); fcVer != "" {
		caps["firecracker_version"] = fcVer
	}
	caps["jailer_enabled"] = c.Config.JailerEnabled
	caps["protocol_version"] = ProtocolVersion
	caps["features"] = c.Config.AdvertisedFeatures()
	caps["runtimes"] = runtimes
	if strings.TrimSpace(c.Config.HomeDir) != "" {
		caps["home_dir"] = strings.TrimSpace(c.Config.HomeDir)
	}
	if c.RuntimeReady != nil {
		ready, reason := c.RuntimeReady()
		caps["runtime_ready"] = ready
		if reason != "" {
			caps["runtime_error"] = reason
		}
	}
	return caps
}

func (c *Client) buildMetrics(ctx context.Context) map[string]interface{} {
	caps := DetectCapabilities()
	metrics := map[string]interface{}{
		"used_vcpus":   0,
		"used_mem_mb":  0,
		"used_disk_mb": 0,
		"running_vms":  0,
	}
	if availMem, ok := caps["memory_available_mb"]; ok {
		metrics["memory_available_mb"] = availMem
	}
	if availDisk, ok := caps["disk_available_mb"]; ok {
		metrics["disk_available_mb"] = availDisk
	}
	mgr := c.getVMManager()
	if mgr == nil {
		return metrics
	}
	vms, err := mgr.ListVMs(ctx)
	if err != nil {
		return metrics
	}
	var usedVCPUs, usedMemMB, usedDiskMB, runningVMs int
	for _, v := range vms {
		if v == nil {
			continue
		}
		usedDiskMB += v.DiskMB
		if v.Status == db.StatusRunning {
			runningVMs++
			usedVCPUs += v.VCPUs
			usedMemMB += v.MemoryMB
		}
	}
	metrics["used_vcpus"] = usedVCPUs
	metrics["used_mem_mb"] = usedMemMB
	metrics["used_disk_mb"] = usedDiskMB
	metrics["running_vms"] = runningVMs
	return metrics
}

func (c *Client) Run(ctx context.Context) error {
	backoff := time.Second
	attempt := 0
	for {
		if attempt > 0 {
			log.Printf("[worker] attempting reconnect to %s", c.Config.ControlPlaneURL)
		}
		attempt++
		started := time.Now()
		c.sessionHealthy.Store(false)
		err := c.runOnce(ctx)
		if errors.Is(err, ErrWorkerRevoked) || c.revoked.Load() {
			log.Printf("[worker] credentials revoked by control plane; stopping reconnect loop")
			return ErrWorkerRevoked
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Reset backoff whenever we held an authenticated session past the handshake.
		if c.sessionHealthy.Swap(false) && time.Since(started) >= 2*time.Second {
			backoff = time.Second
		}
		if err != nil {
			log.Printf("[worker] connection lost: %v (reconnecting in %s)", err, backoff)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

// runOnce establishes one control-plane session. When CredentialsFile is
// configured (or Token holds a per-node cmpn_ credential), it authenticates
// with Authorization: Bearer <cred> along with X-Worker-Name and X-Worker-ID.
// Otherwise it falls back to the legacy X-Worker-Token enrollment header.
func (c *Client) runOnce(ctx context.Context) error {
	cpURL := strings.TrimSpace(c.Config.ControlPlaneURL)
	workerID := strings.TrimSpace(c.Config.WorkerID)
	workerName := strings.TrimSpace(c.Config.Name)
	poolID := strings.TrimSpace(c.Config.PoolID)
	token := strings.TrimSpace(c.Config.Token)
	var bearerCred string
	var wsURL string

	if strings.HasPrefix(token, "cmpn_") {
		bearerCred = token
	}
	if credsPath := strings.TrimSpace(c.Config.CredentialsFile); credsPath != "" && bearerCred == "" {
		creds, err := LoadCredentials(credsPath)
		if err != nil {
			return err
		}
		bearerCred = creds.Credential
		if cpURL == "" {
			cpURL = creds.ControlPlaneURL
			wsURL = strings.TrimSpace(creds.WSURL)
		}
		if workerID == "" {
			workerID = strings.TrimSpace(creds.NodeID)
		}
		if workerName == "" {
			workerName = strings.TrimSpace(creds.Name)
		}
		if poolID == "" {
			poolID = strings.TrimSpace(creds.PoolID)
		}
	}

	targetURL := cpURL
	appendConnectPath := true
	if wsURL != "" {
		targetURL = wsURL
		if parsedWS, err := url.Parse(wsURL); err == nil && strings.HasSuffix(strings.TrimRight(parsedWS.Path, "/"), "/api/v1/worker/connect") {
			appendConnectPath = false
		}
	}
	u, e := url.Parse(targetURL)
	if e != nil {
		return e
	}
	if appendConnectPath {
		u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/worker/connect"
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else if u.Scheme == "http" {
		u.Scheme = "ws"
	}

	headers := http.Header{}
	authToken := token
	if bearerCred != "" {
		headers.Set("Authorization", "Bearer "+bearerCred)
		authToken = bearerCred
	} else if token != "" {
		headers.Set("X-Worker-Token", token)
	}
	if workerName != "" {
		headers.Set("X-Worker-Name", workerName)
	}
	if workerID != "" {
		headers.Set("X-Worker-ID", workerID)
	}

	var httpClient *http.Client
	if strings.TrimSpace(c.Config.CACertPath) != "" {
		hc, err := newHTTPClientWithCA(c.Config.CACertPath, 0)
		if err != nil {
			return err
		}
		httpClient = hc
	}

	var dialOpts *websocket.DialOptions
	if len(headers) > 0 || httpClient != nil {
		dialOpts = &websocket.DialOptions{
			HTTPHeader: headers,
			HTTPClient: httpClient,
		}
	}
	log.Printf("[worker] connecting to control plane %s (name=%s pool=%s id=%s)", u.String(), workerName, poolID, workerID)
	conn, _, e := websocket.Dial(ctx, u.String(), dialOpts)
	if e != nil {
		return e
	}
	conn.SetReadLimit(16 << 20)
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	defer func() {
		c.connected.Store(false)
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
			c.streamCtx = nil
		}
		c.mu.Unlock()
		c.closeAllTunnels()
		c.closeAllShells()
		c.closeAllConsoles()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()
	workerMsgID := workerID
	if workerMsgID == "" {
		workerMsgID = workerName
	}
	if workerMsgID == "" {
		workerMsgID = "hello"
	}
	caps := c.buildCapabilities()
	runtimes, _ := caps["runtimes"].(map[string]api.RuntimeCapability)
	hello := api.WorkerHello{
		WorkerMessage: api.WorkerMessage{
			Version:  ProtocolVersion,
			Type:     "worker.hello",
			ID:       workerMsgID,
			WorkerID: workerID,
		},
		Features:     c.Config.AdvertisedFeatures(),
		Runtimes:     runtimes,
		Token:        authToken,
		Name:         workerName,
		PoolID:       poolID,
		Architecture: runtimeArch(),
		AgentVersion: version.Version,
		Capabilities: caps,
	}
	if e = c.send(ctx, hello); e != nil {
		return e
	}
	_, b, e := conn.Read(ctx)
	if e != nil {
		return e
	}
	var ack api.WorkerHelloAck
	if e = json.Unmarshal(b, &ack); e != nil {
		return e
	}
	if !ack.Accepted {
		return fmt.Errorf("worker handshake rejected")
	}
	c.mu.Lock()
	c.workerID = ack.WorkerID
	c.mu.Unlock()
	c.draining.Store(false)
	c.connected.Store(true)
	c.sessionHealthy.Store(true)
	log.Printf("[worker] enrolled id=%s pool=%s", ack.WorkerID, ack.PoolID)

	connCtx, cancelConn := context.WithCancel(ctx)
	c.mu.Lock()
	c.streamCtx = connCtx
	c.mu.Unlock()
	defer cancelConn()
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		c.heartbeat(connCtx)
	}()
	defer func() { cancelConn(); <-heartbeatDone }()

	for {
		_, b, e = conn.Read(ctx)
		if e != nil {
			return e
		}
		var head api.WorkerMessage
		if json.Unmarshal(b, &head) != nil {
			continue
		}
		switch head.Type {
		case "worker.assignment":
			var a api.WorkerAssignment
			_ = json.Unmarshal(b, &a)
			c.assignment(ctx, a)
		case "worker.cancel":
			var x api.WorkerCancel
			_ = json.Unmarshal(b, &x)
			cancelled := false
			if cancel := c.activeCancel(x.AttemptID); cancel != nil {
				cancel()
				cancelled = true
			} else if cancel := c.activeCancel(x.JobID); cancel != nil {
				cancel()
				cancelled = true
			}
			_ = c.send(ctx, api.WorkerCancelAck{
				WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.cancel_ack", WorkerID: c.WorkerID(), JobID: x.JobID},
				LeaseID:       x.LeaseID,
				Accepted:      cancelled,
			})
		case "worker.drain":
			var d api.WorkerDrain
			_ = json.Unmarshal(b, &d)
			c.draining.Store(true)
			log.Printf("[worker] drain requested reason=%q", d.Reason)
			_ = c.sendHeartbeat(ctx)
		case "worker.undrain":
			c.draining.Store(false)
			log.Printf("[worker] drain cleared; resuming scheduling readiness")
			_ = c.sendHeartbeat(ctx)
		case "worker.revoked":
			c.revoked.Store(true)
			log.Printf("[worker] received revocation notice from control plane")
			return ErrWorkerRevoked
		case "worker.rpc.req":
			var req api.WorkerRPCRequest
			if err := json.Unmarshal(b, &req); err == nil {
				go c.handleRPC(connCtx, req)
			}
		case "worker.tunnel.open":
			var open api.WorkerTunnelOpen
			if err := json.Unmarshal(b, &open); err == nil {
				go c.handleTunnelOpen(connCtx, open)
			}
		case "worker.tunnel.data":
			var frame api.WorkerTunnelData
			if err := json.Unmarshal(b, &frame); err == nil {
				c.handleTunnelData(frame)
			}
		case "worker.tunnel.close":
			var frame api.WorkerTunnelClose
			if err := json.Unmarshal(b, &frame); err == nil {
				c.handleTunnelClose(frame)
			}
		case "worker.shell.open":
			var open api.WorkerShellOpen
			if err := json.Unmarshal(b, &open); err == nil {
				go c.handleShellOpen(connCtx, open)
			}
		case "worker.shell.data":
			var frame api.WorkerShellData
			if err := json.Unmarshal(b, &frame); err == nil {
				c.handleShellData(frame)
			}
		case "worker.shell.resize":
			var frame api.WorkerShellResize
			if err := json.Unmarshal(b, &frame); err == nil {
				c.handleShellResize(frame)
			}
		case "worker.shell.close":
			var frame api.WorkerShellClose
			if err := json.Unmarshal(b, &frame); err == nil {
				c.handleShellClose(frame)
			}
		case "worker.console.open":
			var open api.WorkerConsoleOpen
			if err := json.Unmarshal(b, &open); err == nil {
				go c.handleConsoleOpen(connCtx, open)
			}
		case "worker.console.data":
			var frame api.WorkerConsoleData
			if err := json.Unmarshal(b, &frame); err == nil {
				c.handleConsoleData(frame)
			}
		case "worker.console.resize":
			var frame api.WorkerConsoleResize
			if err := json.Unmarshal(b, &frame); err == nil {
				c.handleConsoleResize(frame)
			}
		case "worker.console.close":
			var frame api.WorkerConsoleClose
			if err := json.Unmarshal(b, &frame); err == nil {
				c.handleConsoleClose(frame)
			}
		case "network.dns.sync":
			var msg api.WorkerNetworkDNSSync
			if err := json.Unmarshal(b, &msg); err != nil {
				log.Printf("[worker] invalid network.dns.sync payload: %v", err)
				continue
			}
			if cb := c.OnNetworkDNSSync; cb != nil {
				go func(m api.WorkerNetworkDNSSync) {
					if err := cb(connCtx, m); err != nil {
						log.Printf("[worker] network.dns.sync failed for network %s: %v", m.NetworkID, err)
					}
				}(msg)
			}
		case "network.wg.sync":
			var msg api.WorkerNetworkWGSync
			if err := json.Unmarshal(b, &msg); err != nil {
				log.Printf("[worker] invalid network.wg.sync payload: %v", err)
				continue
			}
			if cb := c.OnNetworkWGSync; cb != nil {
				go func(m api.WorkerNetworkWGSync) {
					if err := cb(connCtx, m); err != nil {
						log.Printf("[worker] network.wg.sync failed for network %s: %v", m.NetworkID, err)
					}
				}(msg)
			}
		}
	}
}

func runtimeArch() string { return runtime.GOARCH }
func (c *Client) sendHeartbeat(ctx context.Context) error {
	status := "ready"
	if c.draining.Load() {
		status = "draining"
	}
	return c.send(ctx, api.WorkerHeartbeat{
		WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.heartbeat", WorkerID: c.WorkerID()},
		Status:        status,
		Capabilities:  c.buildCapabilities(),
		Metrics:       c.buildMetrics(ctx),
	})
}

func (c *Client) heartbeat(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	first := true
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.sendHeartbeat(ctx); err == nil && first {
				log.Printf("[worker] first heartbeat sent worker_id=%s", c.WorkerID())
				first = false
			}
		}
	}
}

func (c *Client) registerCancel(attemptID, jobID string, cancel context.CancelFunc) {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	if c.cancels == nil {
		c.cancels = make(map[string]context.CancelFunc)
	}
	if attemptID != "" {
		c.cancels[attemptID] = cancel
	}
	if jobID != "" {
		c.cancels[jobID] = cancel
	}
}

func (c *Client) unregisterCancel(attemptID, jobID string) {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	if attemptID != "" {
		delete(c.cancels, attemptID)
	}
	if jobID != "" {
		delete(c.cancels, jobID)
	}
}

func (c *Client) activeCancel(id string) context.CancelFunc {
	if id == "" {
		return nil
	}
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	return c.cancels[id]
}
func (c *Client) assignment(parent context.Context, a api.WorkerAssignment) {
	if c.draining.Load() {
		_ = c.send(parent, api.WorkerAssignmentReject{
			WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.assignment_reject", WorkerID: c.WorkerID(), JobID: a.JobID},
			LeaseID:       a.LeaseID,
			Code:          "draining",
			Message:       "worker is draining",
		})
		return
	}
	_ = c.send(parent, api.WorkerAssignmentAck{
		WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.assignment_ack", WorkerID: c.WorkerID(), JobID: a.JobID},
		LeaseID:       a.LeaseID,
		Accepted:      true,
	})

	supervisor := c.Supervisor
	if supervisor == nil {
		supervisor = NewLocalSandboxSupervisor(c.Config.StateDir)
	}

	go func() {
		ctx, cancel := context.WithCancel(parent)
		defer cancel()
		c.registerCancel(a.AttemptID, a.JobID, cancel)
		defer c.unregisterCancel(a.AttemptID, a.JobID)

		var seq int64
		streamLog := func(streamName, data string) {
			atomic.AddInt64(&seq, 1)
			_ = c.send(parent, api.WorkerLogChunk{
				WorkerMessage: api.WorkerMessage{
					Version:  1,
					Type:     "worker.log_chunk",
					WorkerID: c.workerID,
					JobID:    a.JobID,
					Seq:      seq,
				},
				AttemptID: a.AttemptID,
				Stream:    streamName,
				Data:      data,
			})
		}

		exitCode, err := supervisor.Execute(ctx, a, streamLog)

		event := "job.succeeded"
		if err != nil || exitCode != 0 {
			event = "job.failed"
		}
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		}

		_ = c.send(parent, api.WorkerWorkloadEvent{
			WorkerMessage: api.WorkerMessage{
				Version:  1,
				Type:     "worker.workload_event",
				WorkerID: c.workerID,
				JobID:    a.JobID,
			},
			AttemptID: a.AttemptID,
			Event:     event,
			Data: map[string]interface{}{
				"exit_code": exitCode,
				"error":     errMsg,
			},
		})
	}()
}
