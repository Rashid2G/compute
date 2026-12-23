package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Rashid2G/compute/internal/db"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/google/uuid"
	"runtime"
)

type clientTunnel struct {
	id   string
	conn net.Conn

	writeMu   sync.Mutex
	writeCh   chan []byte
	writeDone bool

	closeOnce sync.Once
	closedCh  chan struct{}
}

func newClientTunnel(id string, conn net.Conn) *clientTunnel {
	ct := &clientTunnel{
		id:       id,
		conn:     conn,
		writeCh:  make(chan []byte, 128),
		closedCh: make(chan struct{}),
	}
	go ct.writeLoop()
	return ct
}

func (ct *clientTunnel) enqueueWrite(data []byte) {
	if len(data) == 0 {
		return
	}
	ct.writeMu.Lock()
	if ct.writeDone {
		ct.writeMu.Unlock()
		return
	}
	ch := ct.writeCh
	ct.writeMu.Unlock()

	select {
	case ch <- data:
	case <-ct.closedCh:
	}
}

func (ct *clientTunnel) markRemoteEOF() {
	ct.writeMu.Lock()
	if !ct.writeDone {
		ct.writeDone = true
		close(ct.writeCh)
	}
	ct.writeMu.Unlock()
}

func (ct *clientTunnel) writeLoop() {
	for data := range ct.writeCh {
		if len(data) == 0 {
			continue
		}
		if _, err := ct.conn.Write(data); err != nil {
			ct.close()
			return
		}
	}
	if cw, ok := ct.conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	} else {
		ct.close()
	}
}

func (ct *clientTunnel) close() {
	ct.closeOnce.Do(func() {
		close(ct.closedCh)
		ct.markRemoteEOF()
		_ = ct.conn.Close()
	})
}

func (c *Client) closeAllTunnels() {
	c.tunMu.Lock()
	defer c.tunMu.Unlock()
	for id, cancel := range c.dialCancels {
		cancel()
		delete(c.dialCancels, id)
	}
	for id, ct := range c.tunnels {
		ct.close()
		delete(c.tunnels, id)
	}
}

func validateTunnelTarget(targetAddr string) error {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(targetAddr))
	if err != nil {
		return fmt.Errorf("invalid tunnel target %q: %w", targetAddr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid tunnel port %q", portStr)
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip != nil {
		if ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
			return fmt.Errorf("disallowed tunnel target IP %s", ip.String())
		}
	}
	return nil
}

func (c *Client) handleTunnelOpen(ctx context.Context, open api.WorkerTunnelOpen) {
	if open.TunnelID == "" || open.TargetAddr == "" {
		return
	}
	var conn net.Conn
	err := validateTunnelTarget(open.TargetAddr)
	if err == nil {
		timeout := 10 * time.Second
		if open.TimeoutMS > 0 {
			d := time.Duration(open.TimeoutMS) * time.Millisecond
			if d < 100*time.Millisecond {
				d = 100 * time.Millisecond
			} else if d > 30*time.Second {
				d = 30 * time.Second
			}
			timeout = d
		}
		dialCtx, cancelDial := context.WithTimeout(ctx, timeout)
		c.tunMu.Lock()
		if c.dialCancels == nil {
			c.dialCancels = make(map[string]context.CancelFunc)
		}
		c.dialCancels[open.TunnelID] = cancelDial
		c.tunMu.Unlock()

		dialer := &net.Dialer{Timeout: timeout}
		conn, err = dialer.DialContext(dialCtx, "tcp", open.TargetAddr)

		c.tunMu.Lock()
		delete(c.dialCancels, open.TunnelID)
		c.tunMu.Unlock()
		cancelDial()
	}
	if err != nil {
		_ = c.send(ctx, api.WorkerTunnelClose{
			WorkerMessage: api.WorkerMessage{
				Version:  1,
				Type:     "worker.tunnel.close",
				ID:       uuid.NewString(),
				WorkerID: c.workerID,
			},
			TunnelID: open.TunnelID,
			Error:    err.Error(),
		})
		return
	}

	ct := newClientTunnel(open.TunnelID, conn)
	c.tunMu.Lock()
	if c.tunnels == nil {
		c.tunnels = make(map[string]*clientTunnel)
	}
	c.tunnels[open.TunnelID] = ct
	c.tunMu.Unlock()

	removeTunnel := func() {
		c.tunMu.Lock()
		delete(c.tunnels, open.TunnelID)
		c.tunMu.Unlock()
	}

	// Send ready acknowledgement frame before streaming bytes.
	if err := c.send(ctx, api.WorkerTunnelData{
		WorkerMessage: api.WorkerMessage{
			Version:  1,
			Type:     "worker.tunnel.data",
			ID:       uuid.NewString(),
			WorkerID: c.workerID,
		},
		TunnelID: open.TunnelID,
	}); err != nil {
		removeTunnel()
		ct.close()
		return
	}

	buf := make([]byte, 32*1024)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			frame := api.WorkerTunnelData{
				WorkerMessage: api.WorkerMessage{
					Version:  1,
					Type:     "worker.tunnel.data",
					ID:       uuid.NewString(),
					WorkerID: c.workerID,
				},
				TunnelID: open.TunnelID,
				Data:     base64.StdEncoding.EncodeToString(buf[:n]),
			}
			if sendErr := c.send(ctx, frame); sendErr != nil {
				removeTunnel()
				ct.close()
				return
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				_ = c.send(ctx, api.WorkerTunnelData{
					WorkerMessage: api.WorkerMessage{
						Version:  1,
						Type:     "worker.tunnel.data",
						ID:       uuid.NewString(),
						WorkerID: c.workerID,
					},
					TunnelID: open.TunnelID,
					EOF:      true,
				})
			} else {
				_ = c.send(ctx, api.WorkerTunnelClose{
					WorkerMessage: api.WorkerMessage{
						Version:  1,
						Type:     "worker.tunnel.close",
						ID:       uuid.NewString(),
						WorkerID: c.workerID,
					},
					TunnelID: open.TunnelID,
					Error:    err.Error(),
				})
			}
			removeTunnel()
			ct.close()
			return
		}
	}
}

func (c *Client) handleTunnelData(frame api.WorkerTunnelData) {
	c.tunMu.Lock()
	ct := c.tunnels[frame.TunnelID]
	c.tunMu.Unlock()
	if ct == nil {
		return
	}
	if frame.Data != "" {
		data, err := base64.StdEncoding.DecodeString(frame.Data)
		if err == nil && len(data) > 0 {
			ct.enqueueWrite(data)
		}
	}
	if frame.EOF {
		ct.markRemoteEOF()
	}
}

func (c *Client) handleTunnelClose(frame api.WorkerTunnelClose) {
	c.tunMu.Lock()
	if cancel := c.dialCancels[frame.TunnelID]; cancel != nil {
		cancel()
		delete(c.dialCancels, frame.TunnelID)
	}
	ct := c.tunnels[frame.TunnelID]
	delete(c.tunnels, frame.TunnelID)
	c.tunMu.Unlock()
	if ct != nil {
		ct.close()
	}
}

func (c *Client) handleRPC(ctx context.Context, req api.WorkerRPCRequest) {
	resObj, err := c.dispatchRPC(ctx, req)
	resp := api.WorkerRPCResponse{
		WorkerMessage: api.WorkerMessage{
			Version:  1,
			Type:     "worker.rpc.resp",
			ID:       uuid.NewString(),
			WorkerID: c.workerID,
		},
		RequestID: req.RequestID,
	}
	if err != nil {
		resp.Error = err.Error()
		var rle *api.ResourceLimitError
		if errors.As(err, &rle) {
			resp.Code = rle.Code
			if b, merr := json.Marshal(rle); merr == nil {
				resp.Result = b
			}
		}
	} else if resObj != nil {
		b, merr := json.Marshal(resObj)
		if merr != nil {
			resp.Error = fmt.Sprintf("marshal rpc result: %v", merr)
		} else {
			resp.Result = b
		}
	}
	_ = c.send(ctx, resp)
}

func (c *Client) dispatchRPC(ctx context.Context, req api.WorkerRPCRequest) (interface{}, error) {
	switch req.Method {
	case "host.probe":
		return c.handleHostProbeRPC(ctx)
	case "host.provision":
		var payload api.WorkerProvisionRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid host.provision payload: %w", err)
		}
		return c.handleHostProvisionRPC(ctx, payload)
	case "host.uninstall":
		var payload api.WorkerHostUninstallRequest
		if len(req.Payload) > 0 {
			if err := json.Unmarshal(req.Payload, &payload); err != nil {
				return nil, fmt.Errorf("invalid host.uninstall payload: %w", err)
			}
		}
		return c.handleHostUninstallRPC(ctx, payload)
	}

	mgr := c.getVMManager()
	if mgr == nil {
		return nil, fmt.Errorf("worker vm manager is not initialized")
	}

	switch req.Method {
	case "vm.list":
		if svc := c.getSandboxService(); svc != nil {
			if _, recErr := c.ReconcileDriverSandboxes(ctx, mgr, svc); recErr != nil {
				log.Printf("[worker] vm.list driver reconcile warning: %v", recErr)
			}
		}
		vms, err := mgr.ListVMs(ctx)
		if err != nil {
			return nil, err
		}
		if vms == nil {
			vms = []*db.VM{}
		}
		return vms, nil

	case "vm.create":
		var payload api.WorkerVMCreateRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.create payload: %w", err)
		}
		createReq := vmCreateRequestFromWorkerPayload(payload)
		rtKind, rtErr := cruntime.NormalizeKind(payload.Runtime)
		if rtErr != nil {
			return nil, rtErr
		}
		if isDriverManagedRuntimeKind(rtKind) {
			svc := c.getSandboxService()
			if svc == nil {
				return nil, fmt.Errorf("worker sandbox service is not initialized for runtime %q", rtKind)
			}
			created, err := c.createDriverSandbox(ctx, mgr, svc, createReq, rtKind)
			if err != nil {
				return nil, err
			}
			if payload.AutoStart {
				started, runErr := c.startDriverSandbox(ctx, mgr, svc, created)
				if runErr != nil {
					_ = c.deleteDriverSandbox(context.Background(), mgr, svc, created)
					return nil, runErr
				}
				created = started
			}
			return created, nil
		}
		created, err := mgr.CreateVM(ctx, createReq)
		if err != nil {
			return nil, err
		}
		if payload.AutoStart {
			if runErr := mgr.RunVM(ctx, created.ID); runErr != nil {
				_ = mgr.DeleteVM(context.Background(), created.ID)
				return nil, runErr
			}
			if updated, gerr := mgr.GetVM(ctx, created.ID); gerr == nil && updated != nil {
				created = updated
			}
		}
		return created, nil

	case "vm.clone":
		var payload api.WorkerVMCloneRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.clone payload: %w", err)
		}
		if strings.TrimSpace(payload.SourceVMID) == "" {
			return nil, fmt.Errorf("source_vm_id is required")
		}
		cloneReq := vmCreateRequestFromWorkerPayload(payload.Create)
		if src, gerr := mgr.GetVM(ctx, payload.SourceVMID); gerr == nil && isDriverManagedVM(src) {
			cloned, err := c.cloneDriverSandbox(ctx, mgr, c.getSandboxService(), src, cloneReq)
			if err != nil {
				return nil, err
			}
			if payload.Create.AutoStart {
				started, runErr := c.startDriverSandbox(ctx, mgr, c.getSandboxService(), cloned)
				if runErr != nil {
					_ = c.deleteDriverSandbox(context.Background(), mgr, c.getSandboxService(), cloned)
					return nil, runErr
				}
				cloned = started
			}
			return cloned, nil
		}
		cloned, err := mgr.CloneVM(ctx, payload.SourceVMID, cloneReq)
		if err != nil {
			return nil, err
		}
		if payload.Create.AutoStart {
			if runErr := mgr.RunVM(ctx, cloned.ID); runErr != nil {
				_ = mgr.DeleteVM(context.Background(), cloned.ID)
				return nil, runErr
			}
			if updated, gerr := mgr.GetVM(ctx, cloned.ID); gerr == nil && updated != nil {
				cloned = updated
			}
		}
		return cloned, nil

	case "vm.update_config":
		var payload api.WorkerVMUpdateConfigRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.update_config payload: %w", err)
		}
		if strings.TrimSpace(payload.VMID) == "" {
			return nil, fmt.Errorf("vm_id is required")
		}
		updReq := vm.UpdateVMConfigRequest{
			PublicIP:           payload.PublicIP,
			PublicIPEnabled:    payload.PublicIPEnabled,
			DedicatedIP:        payload.DedicatedIP,
			Protected:          payload.Protected,
			NetworkIsolation:   payload.NetworkIsolation,
			Isolated:           payload.Isolated,
			Description:        payload.Description,
			SSHPasswordEnabled: payload.SSHPasswordEnabled,
			PoolID:             payload.PoolID,
		}
		return mgr.UpdateVMConfig(ctx, payload.VMID, updReq)

	case "vm.start":
		var payload api.WorkerVMIDRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.start payload: %w", err)
		}
		if v, gerr := mgr.GetVM(ctx, payload.VMID); gerr == nil && isDriverManagedVM(v) {
			return c.startDriverSandbox(ctx, mgr, c.getSandboxService(), v, payload.AuthorizedSSHKeys...)
		}
		if len(payload.AuthorizedSSHKeys) > 0 {
			if err := mgr.SyncOfflineSSHKeysIfExt4(ctx, payload.VMID, payload.AuthorizedSSHKeys); err != nil {
				log.Printf("[worker] warning: pre-start SSH key sync for %s: %v", payload.VMID, err)
			}
		}
		if err := mgr.RunVM(ctx, payload.VMID); err != nil {
			return nil, err
		}
		return mgr.GetVM(ctx, payload.VMID)

	case "vm.stop":
		var payload api.WorkerVMIDRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.stop payload: %w", err)
		}
		if v, gerr := mgr.GetVM(ctx, payload.VMID); gerr == nil && isDriverManagedVM(v) {
			return c.stopDriverSandbox(ctx, mgr, c.getSandboxService(), v)
		}
		if err := mgr.StopVM(ctx, payload.VMID); err != nil {
			return nil, err
		}
		return mgr.GetVM(ctx, payload.VMID)

	case "vm.delete":
		var payload api.WorkerVMIDRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.delete payload: %w", err)
		}
		if v, gerr := mgr.GetVM(ctx, payload.VMID); gerr == nil && isDriverManagedVM(v) {
			if err := c.deleteDriverSandbox(ctx, mgr, c.getSandboxService(), v); err != nil {
				return nil, err
			}
			return map[string]interface{}{"deleted": true, "vm_id": payload.VMID}, nil
		}
		if payload.Force {
			if err := mgr.ForceDeleteVM(ctx, payload.VMID); err != nil {
				return nil, err
			}
		} else {
			if err := mgr.DeleteVM(ctx, payload.VMID); err != nil {
				return nil, err
			}
		}
		return map[string]interface{}{"deleted": true, "vm_id": payload.VMID}, nil

	case "vm.save_state":
		var payload api.WorkerVMIDRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.save_state payload: %w", err)
		}
		if v, gerr := mgr.GetVM(ctx, payload.VMID); gerr == nil && isDriverManagedVM(v) {
			return c.suspendDriverSandbox(ctx, mgr, c.getSandboxService(), v)
		}
		if err := mgr.SaveState(ctx, payload.VMID); err != nil {
			return nil, err
		}
		return mgr.GetVM(ctx, payload.VMID)

	case "vm.resume":
		var payload api.WorkerVMIDRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.resume payload: %w", err)
		}
		if v, gerr := mgr.GetVM(ctx, payload.VMID); gerr == nil && isDriverManagedVM(v) {
			return c.resumeDriverSandbox(ctx, mgr, c.getSandboxService(), v)
		}
		if err := mgr.ResumeVM(ctx, payload.VMID); err != nil {
			return nil, err
		}
		return mgr.GetVM(ctx, payload.VMID)

	case "vm.status":
		var payload api.WorkerVMIDRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.status payload: %w", err)
		}
		v, err := mgr.GetVM(ctx, payload.VMID)
		if err != nil {
			return nil, err
		}
		if v == nil {
			return nil, fmt.Errorf("vm %s not found", payload.VMID)
		}
		return v, nil

	case "vm.exec":
		var payload api.WorkerVMExecRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.exec payload: %w", err)
		}
		execReq := vm.ExecRequest{
			Command: payload.Command,
			User:    payload.User,
			Timeout: payload.TimeoutSeconds,
		}
		var stdin io.Reader
		if payload.StdinBase64 != "" {
			raw, err := base64.StdEncoding.DecodeString(payload.StdinBase64)
			if err != nil {
				return nil, fmt.Errorf("invalid stdin_base64: %w", err)
			}
			stdin = bytes.NewReader(raw)
		}
		if v, gerr := mgr.GetVM(ctx, payload.VMID); gerr == nil && isDriverManagedVM(v) {
			return c.execDriverSandbox(ctx, mgr, c.getSandboxService(), v, execReq, stdin)
		}
		if stdin != nil {
			return mgr.ExecVMInput(ctx, payload.VMID, execReq, stdin)
		}
		return mgr.ExecVM(ctx, payload.VMID, execReq)

	case "vm.files":
		var payload api.WorkerVMFilesRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.files payload: %w", err)
		}
		return c.handleVMFilesRPC(ctx, mgr, payload)

	case "vm.processes":
		var payload api.WorkerVMProcessesRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.processes payload: %w", err)
		}
		return c.handleVMProcessesRPC(ctx, mgr, payload)

	case "vm.ssh_sync":
		var payload api.WorkerVMSSHSyncRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.ssh_sync payload: %w", err)
		}
		if v, gerr := mgr.GetVM(ctx, payload.VMID); gerr == nil && isDriverManagedVM(v) {
			if err := c.syncDriverSSHKeys(ctx, mgr, c.getSandboxService(), v, payload.PublicKeys); err != nil {
				return nil, err
			}
			return map[string]interface{}{"status": "synced", "vm_id": payload.VMID}, nil
		}
		if err := mgr.SyncExplicitSSHKeysForVM(ctx, payload.VMID, payload.PublicKeys); err != nil {
			return nil, err
		}
		return map[string]interface{}{"status": "synced", "vm_id": payload.VMID}, nil

	case "vm.ensure_sshd":
		var payload api.WorkerVMIDRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.ensure_sshd payload: %w", err)
		}
		if v, gerr := mgr.GetVM(ctx, payload.VMID); gerr == nil && isDriverManagedVM(v) {
			if err := c.ensureDriverSSHD(ctx, mgr, c.getSandboxService(), v); err != nil {
				return nil, err
			}
			return map[string]interface{}{"status": "ensured", "vm_id": payload.VMID}, nil
		}
		if err := mgr.EnsureGuestSSHD(ctx, payload.VMID); err != nil {
			return nil, err
		}
		return map[string]interface{}{"status": "ensured", "vm_id": payload.VMID}, nil

	case "vm.artifact_map":
		var payload api.WorkerVMArtifactMapRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.artifact_map payload: %w", err)
		}
		if v, gerr := mgr.GetVM(ctx, payload.VMID); gerr == nil && isDriverManagedVM(v) {
			return c.scanDriverMigrationArtifact(ctx, mgr, c.getSandboxService(), v, payload.ChunkSize, payload.IncludeHashes)
		}
		return mgr.ScanVMArtifactMap(ctx, payload.VMID, payload.Kind, payload.ChunkSize, payload.IncludeHashes)
	case "vm.base_image_map":
		var payload api.WorkerBaseImageMapRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.base_image_map payload: %w", err)
		}
		return mgr.ScanBaseImageMap(ctx, payload.Image, payload.ChunkSize, payload.IncludeHashes)

	case "vm.export_disk":
		var payload api.WorkerVMExportDiskRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.export_disk payload: %w", err)
		}
		if v, gerr := mgr.GetVM(ctx, payload.VMID); gerr == nil && isDriverManagedVM(v) {
			return c.exportDriverMigrationChunk(ctx, mgr, v, payload.Offset, payload.Length)
		}
		return mgr.ExportVMArtifactChunk(ctx, payload.VMID, payload.Kind, payload.Offset, payload.Length)

	case "vm.import_disk":
		var payload api.WorkerVMImportDiskRequest
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return nil, fmt.Errorf("invalid vm.import_disk payload: %w", err)
		}
		if drvKind, incoming, ok := c.detectIncomingDriverMigrationKind(ctx, mgr, payload); ok {
			return c.importDriverMigrationChunk(ctx, mgr, drvKind, incoming, payload)
		}
		return mgr.ImportVMArtifactChunk(ctx, payload)

	default:
		return nil, fmt.Errorf("unsupported rpc method %q", req.Method)
	}
}

func vmCreateRequestFromWorkerPayload(payload api.WorkerVMCreateRequest) vm.CreateRequest {
	return vm.CreateRequest{
		Name:              payload.Name,
		OwnerID:           payload.OwnerID,
		Tier:              payload.Tier,
		VCPUs:             payload.VCPUs,
		MemoryMB:          payload.MemoryMB,
		DiskMB:            payload.DiskMB,
		DiskGB:            payload.DiskGB,
		Description:       payload.Description,
		AutoStart:         payload.AutoStart,
		Image:             payload.Image,
		Template:          payload.Template,
		CloneFrom:         payload.CloneFrom,
		Runtime:           payload.Runtime,
		RuntimeConfig:     payload.RuntimeConfig,
		NetworkID:         payload.NetworkID,
		IPAddress:         payload.IPAddress,
		MACAddress:        payload.MACAddress,
		PublicIP:          payload.PublicIP,
		PublicIPEnabled:   payload.PublicIPEnabled,
		DedicatedIP:       payload.DedicatedIP,
		NetworkIsolation:  payload.NetworkIsolation,
		Isolated:          payload.Isolated,
		NetworkIsolated:   payload.NetworkIsolated,
		DHCP:              payload.DHCP,
		SSHPublicKey:      payload.SSHPublicKey,
		AuthorizedSSHKeys: payload.AuthorizedSSHKeys,
		SSHPassword:       payload.SSHPassword,
		Protected:         payload.Protected,
		StartupScript:     payload.StartupScript,
		Command:           payload.Command,
		BuildCommand:      payload.BuildCommand,
		ExecUser:          payload.ExecUser,
		PoolID:            payload.PoolID,
		// On the worker itself, leave WorkerID local ("nod_host_local").
	}
}

func (c *Client) handleVMFilesRPC(ctx context.Context, mgr *vm.Manager, payload api.WorkerVMFilesRequest) (interface{}, error) {
	v, err := mgr.GetVM(ctx, payload.VMID)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, fmt.Errorf("sandbox not found")
	}
	if v.Status != db.StatusRunning {
		return nil, fmt.Errorf("sandbox is not running")
	}

	switch strings.ToLower(strings.TrimSpace(payload.Action)) {
	case "write":
		if payload.Path == "" {
			return nil, fmt.Errorf("missing path")
		}
		var data []byte
		if strings.EqualFold(payload.Format, "base64") {
			decoded, err := base64.StdEncoding.DecodeString(payload.Content)
			if err != nil {
				return nil, fmt.Errorf("invalid base64 content: %w", err)
			}
			data = decoded
		} else {
			data = []byte(payload.Content)
		}
		writeCmd := fmt.Sprintf("sh -c 'mkdir -p \"$(dirname \"$1\")\" && cat > \"$1\"' _ %q", payload.Path)
		res, err := c.execVMOrDriver(ctx, mgr, v, vm.ExecRequest{Command: writeCmd, Timeout: 30}, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("write failed: %s", res.Stderr)
		}
		return map[string]interface{}{"status": "success", "path": payload.Path, "size": len(data)}, nil

	case "mkdir":
		if payload.Path == "" {
			return nil, fmt.Errorf("missing path")
		}
		res, err := c.execVMOrDriver(ctx, mgr, v, vm.ExecRequest{Command: fmt.Sprintf("mkdir -p %q", payload.Path), Timeout: 10}, nil)
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("mkdir failed: %s", res.Stderr)
		}
		return map[string]interface{}{"status": "success", "path": payload.Path}, nil

	case "remove":
		if payload.Path == "" {
			return nil, fmt.Errorf("missing path")
		}
		res, err := c.execVMOrDriver(ctx, mgr, v, vm.ExecRequest{Command: fmt.Sprintf("rm -rf %q", payload.Path), Timeout: 15}, nil)
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("remove failed: %s", res.Stderr)
		}
		return map[string]interface{}{"status": "success", "path": payload.Path}, nil

	case "list":
		path := payload.Path
		if path == "" {
			path = "/workspace"
		}
		pyCmd := fmt.Sprintf(`python3 -c "import os, sys, json; p = sys.argv[1]; res = []; [res.append({'name': e, 'path': os.path.join(p, e), 'is_dir': os.path.isdir(os.path.join(p, e)), 'size': os.path.getsize(os.path.join(p, e)) if not os.path.islink(os.path.join(p, e)) and os.path.exists(os.path.join(p, e)) else 0}) for e in sorted(os.listdir(p))]; print(json.dumps(res))" %q`, path)
		res, err := c.execVMOrDriver(ctx, mgr, v, vm.ExecRequest{Command: pyCmd, Timeout: 15}, nil)
		if err == nil && res.ExitCode == 0 {
			var entries []map[string]interface{}
			if jsonErr := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &entries); jsonErr == nil {
				return map[string]interface{}{"path": path, "entries": entries}, nil
			}
		}
		fbRes, fbErr := c.execVMOrDriver(ctx, mgr, v, vm.ExecRequest{Command: fmt.Sprintf("ls -1p %q", path), Timeout: 10}, nil)
		if fbErr != nil || fbRes.ExitCode != 0 {
			errMsg := ""
			if res != nil {
				errMsg = res.Stderr
			}
			return nil, fmt.Errorf("failed to list directory: %s", errMsg)
		}
		var entries []map[string]interface{}
		for _, line := range strings.Split(strings.TrimSpace(fbRes.Stdout), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			isDir := strings.HasSuffix(line, "/")
			name := strings.TrimSuffix(line, "/")
			entries = append(entries, map[string]interface{}{
				"name":   name,
				"path":   path + "/" + name,
				"is_dir": isDir,
				"size":   0,
			})
		}
		return map[string]interface{}{"path": path, "entries": entries}, nil

	case "read":
		if payload.Path == "" {
			return nil, fmt.Errorf("missing path")
		}
		res, err := c.execVMOrDriver(ctx, mgr, v, vm.ExecRequest{Command: fmt.Sprintf("base64 %q", payload.Path), Timeout: 20}, nil)
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("file read failed: %s", res.Stderr)
		}
		rawB64 := strings.ReplaceAll(strings.ReplaceAll(res.Stdout, "\n", ""), "\r", "")
		decoded, err := base64.StdEncoding.DecodeString(rawB64)
		if err != nil {
			return nil, fmt.Errorf("failed to decode file data: %w", err)
		}
		format := "text"
		contentStr := string(decoded)
		if strings.EqualFold(payload.Format, "base64") || !utf8.Valid(decoded) {
			format = "base64"
			contentStr = rawB64
		}
		return map[string]interface{}{
			"path":    payload.Path,
			"content": contentStr,
			"format":  format,
			"size":    len(decoded),
		}, nil

	default:
		return nil, fmt.Errorf("unsupported vm.files action %q", payload.Action)
	}
}

func (c *Client) handleVMProcessesRPC(ctx context.Context, mgr *vm.Manager, payload api.WorkerVMProcessesRequest) (interface{}, error) {
	v, err := mgr.GetVM(ctx, payload.VMID)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, fmt.Errorf("sandbox not found")
	}
	if v.Status != db.StatusRunning {
		return nil, fmt.Errorf("sandbox is not running")
	}

	switch strings.ToLower(strings.TrimSpace(payload.Action)) {
	case "", "list":
		res, err := c.execVMOrDriver(ctx, mgr, v, vm.ExecRequest{
			Command: "ps -eo pid,ppid,user,%cpu,%mem,stat,comm,args --no-headers",
			Timeout: 10,
		}, nil)
		if err != nil {
			return nil, err
		}
		var processes []map[string]interface{}
		for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			fields := strings.Fields(line)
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
			processes = append(processes, map[string]interface{}{
				"pid":     pid,
				"ppid":    ppid,
				"user":    fields[2],
				"cpu":     cpu,
				"memory":  mem,
				"status":  fields[5],
				"command": fields[6],
				"args":    args,
			})
		}
		return map[string]interface{}{"processes": processes}, nil

	case "kill":
		if payload.PID <= 0 {
			return nil, fmt.Errorf("invalid pid")
		}
		sig, sigErr := vm.NormalizeKillSignal(payload.Signal)
		if sigErr != nil {
			return nil, sigErr
		}
		res, err := c.execVMOrDriver(ctx, mgr, v, vm.ExecRequest{
			Command: fmt.Sprintf("kill -s %s %d", sig, payload.PID),
			Timeout: 10,
		}, nil)
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("kill failed: %s", res.Stderr)
		}
		return map[string]interface{}{"status": "killed", "pid": payload.PID, "signal": sig}, nil

	case "start":
		if strings.TrimSpace(payload.Command) == "" {
			return nil, fmt.Errorf("missing command")
		}
		bgCmd := buildDetachedProcessCommand(payload.Command, payload.Cwd, payload.Env)
		res, err := c.execVMOrDriver(ctx, mgr, v, vm.ExecRequest{Command: bgCmd, Timeout: 10}, nil)
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("failed to start process: %s", res.Stderr)
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(res.Stdout))
		return map[string]interface{}{"status": "started", "pid": pid, "command": payload.Command}, nil

	default:
		return nil, fmt.Errorf("unsupported vm.processes action %q", payload.Action)
	}
}

func (c *Client) getProvisioner() *HostProvisioner {
	if c.Provisioner != nil {
		return c.Provisioner
	}
	return defaultHostProvisioner()
}

func (c *Client) pushCapabilities(ctx context.Context, caps map[string]interface{}, runtimes map[string]api.RuntimeCapability) {
	if caps == nil {
		caps = c.buildCapabilities()
	}
	if runtimes == nil {
		runtimes, _ = caps["runtimes"].(map[string]api.RuntimeCapability)
	}
	_ = c.send(ctx, api.WorkerCapabilities{
		WorkerMessage: api.WorkerMessage{
			Version:  ProtocolVersion,
			Type:     "worker.capabilities",
			ID:       uuid.NewString(),
			WorkerID: c.WorkerID(),
		},
		Features:     c.Config.AdvertisedFeatures(),
		Runtimes:     runtimes,
		Capabilities: caps,
	})
}

func (c *Client) handleHostProbeRPC(ctx context.Context) (api.WorkerHostProbeResult, error) {
	caps := c.buildCapabilities()
	runtimes, _ := caps["runtimes"].(map[string]api.RuntimeCapability)
	features := c.Config.AdvertisedFeatures()
	prov := c.getProvisioner()
	distro, pkgMgr := prov.DetectDistroAndPkgManager()

	doctorOK := false
	var readyRuntimes []string
	for name, rt := range runtimes {
		if rt.Available {
			readyRuntimes = append(readyRuntimes, name)
			doctorOK = true
		}
	}
	summary := "no runtimes available yet"
	if len(readyRuntimes) > 0 {
		summary = fmt.Sprintf("available runtimes: %s", strings.Join(readyRuntimes, ", "))
	}

	runtimeReady := true
	runtimeErr := ""
	if c.RuntimeReady != nil {
		runtimeReady, runtimeErr = c.RuntimeReady()
	}

	c.pushCapabilities(ctx, caps, runtimes)

	return api.WorkerHostProbeResult{
		WorkerID:        c.WorkerID(),
		HomeDir:         c.Config.HomeDir,
		HostControlMode: c.Config.EffectiveHostControlMode(),
		Features:        features,
		Runtimes:        runtimes,
		Capabilities:    caps,
		OS:              runtime.GOOS,
		Distro:          distro,
		PackageManager:  pkgMgr,
		RuntimeReady:    runtimeReady,
		RuntimeError:    runtimeErr,
		DoctorOK:        doctorOK,
		DoctorSummary:   summary,
	}, nil
}

func (c *Client) handleHostUninstallRPC(ctx context.Context, payload api.WorkerHostUninstallRequest) (api.WorkerHostUninstallResult, error) {
	if !c.Config.AllowsHostProvision() {
		return api.WorkerHostUninstallResult{}, fmt.Errorf("host uninstall disabled by worker policy (host_control=%s)", c.Config.EffectiveHostControlMode())
	}
	homeDir := strings.TrimSpace(c.Config.HomeDir)
	if homeDir == "" {
		homeDir = DefaultWorkerHome
	}
	if c.OnUninstall != nil {
		// Schedule teardown synchronously before replying so detached uninstall
		// (e.g. systemd-run) is registered before the control plane revokes the
		// worker's credentials and triggers process exit.
		if err := c.OnUninstall(ctx, payload); err != nil {
			return api.WorkerHostUninstallResult{}, err
		}
	} else {
		if err := ScheduleDetachedUninstall(ctx, UninstallOptions{
			HomeDir:     homeDir,
			KeepData:    payload.KeepData,
			PurgeLegacy: payload.PurgeLegacy,
		}); err != nil {
			return api.WorkerHostUninstallResult{}, err
		}
	}
	return api.WorkerHostUninstallResult{
		Accepted: true,
		HomeDir:  homeDir,
		Message:  fmt.Sprintf("scheduled clean uninstall for %s", homeDir),
	}, nil
}

func (c *Client) handleHostProvisionRPC(ctx context.Context, payload api.WorkerProvisionRequest) (api.WorkerProvisionResult, error) {
	if !c.Config.AllowsHostProvision() {
		return api.WorkerProvisionResult{}, fmt.Errorf("host provisioning disabled by worker policy (host_control=%s)", c.Config.EffectiveHostControlMode())
	}
	prov := c.getProvisioner()
	emit := func(component, step, status string, progress int, logLine string) {
		if payload.OperationID == "" {
			return
		}
		_ = c.send(ctx, api.WorkerProvisionProgress{
			WorkerMessage: api.WorkerMessage{
				Version:  ProtocolVersion,
				Type:     "worker.provision.progress",
				ID:       uuid.NewString(),
				WorkerID: c.WorkerID(),
			},
			OperationID: payload.OperationID,
			Component:   component,
			Step:        step,
			Status:      status,
			Progress:    progress,
			LogLine:     logLine,
		})
	}

	res, provErr := prov.Provision(ctx, c.Config, payload, emit)
	// Attempt to activate/re-initialize the microVM runtime now that new
	// host dependencies may be installed, so the worker becomes ready without
	// requiring a manual restart.
	if c.ReinitRuntime != nil {
		if err := c.ReinitRuntime(ctx); err != nil {
			res.Logs = append(res.Logs, fmt.Sprintf("[runtime] deferred activation: %v", err))
		} else {
			res.Logs = append(res.Logs, "[runtime] microVM supervisor active")
		}
	}
	// Always re-probe capabilities after provisioning (even on partial failure)
	// so newly installed runtimes become visible immediately.
	caps := c.buildCapabilities()
	runtimes, _ := caps["runtimes"].(map[string]api.RuntimeCapability)
	res.Capabilities = caps
	res.Runtimes = runtimes
	res.Features = c.Config.AdvertisedFeatures()
	c.pushCapabilities(ctx, caps, runtimes)
	_ = c.sendHeartbeat(ctx)

	return res, provErr
}

// posixShellQuote wraps s in POSIX single quotes, safely escaping any embedded
// single quotes as '\” so arbitrary commands, spaces, quotes, and expansions
// are passed verbatim to sh -c.
func posixShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildDetachedProcessCommand constructs a POSIX sh command that changes into
// cwd (if set), applies env (sorted deterministically), starts command in the
// background detached from stdio, and prints the background PID.
func buildDetachedProcessCommand(command, cwd string, env map[string]string) string {
	var b strings.Builder
	if cwd != "" {
		b.WriteString("cd ")
		b.WriteString(posixShellQuote(cwd))
		b.WriteString(" && ")
	}
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(posixShellQuote(env[k]))
			b.WriteByte(' ')
		}
	}
	b.WriteString("nohup sh -c ")
	b.WriteString(posixShellQuote(command))
	b.WriteString(" >/tmp/proc.log 2>&1 </dev/null & echo $!")
	return b.String()
}
