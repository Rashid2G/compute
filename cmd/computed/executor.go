package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/network"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
)

func (s *Server) getStore() *db.Store {
	if s == nil {
		return nil
	}
	if s.store != nil {
		return s.store
	}
	if s.vmMgr != nil {
		return s.vmMgr.GetStore()
	}
	return nil
}

func (s *Server) hasLocalRuntime() bool {
	return s != nil && s.vmMgr != nil && !s.cfg.IsMasterOnly()
}

func (s *Server) errLocalRuntimeUnavailable() error {
	return &httpStatusError{
		code: http.StatusNotImplemented,
		err:  errors.New("operation requires a local Firecracker runtime; daemon is running in master control-plane mode"),
	}
}

func (s *Server) resourceLimits() config.ResourceLimits {
	if s.vmMgr != nil {
		return s.vmMgr.GetResourceLimits()
	}
	return s.cfg.Resources
}

func (s *Server) defaultsConfig() config.DefaultsConfig {
	if s.vmMgr != nil {
		return s.vmMgr.GetDefaults()
	}
	return s.cfg.Defaults
}

func (s *Server) networkConfig() network.Config {
	if s.vmMgr != nil && s.vmMgr.GetNetworkManager() != nil {
		return s.vmMgr.GetNetworkManager().GetConfig()
	}
	return s.cfg.Network
}

func (s *Server) getVMRecord(ctx context.Context, idOrName string) (*db.VM, error) {
	if s.vmMgr != nil {
		return s.vmMgr.GetVM(ctx, idOrName)
	}
	st := s.getStore()
	if st == nil {
		return nil, fmt.Errorf("store not available")
	}
	return st.GetVM(ctx, idOrName)
}

func (s *Server) listVMRecords(ctx context.Context) ([]*db.VM, error) {
	if s.vmMgr != nil {
		return s.vmMgr.ListVMs(ctx)
	}
	st := s.getStore()
	if st == nil {
		return nil, fmt.Errorf("store not available")
	}
	return st.ListVMs(ctx)
}

func (s *Server) saveVMRecord(ctx context.Context, v *db.VM) error {
	if s.vmMgr != nil {
		return s.vmMgr.SaveVMRecord(ctx, v)
	}
	st := s.getStore()
	if st == nil {
		return fmt.Errorf("store not available")
	}
	return st.SaveVM(ctx, v)
}

func (s *Server) deleteVMRecord(ctx context.Context, idOrInternalID string) error {
	if s.vmMgr != nil {
		return s.vmMgr.DeleteVMRecord(ctx, idOrInternalID)
	}
	st := s.getStore()
	if st == nil {
		return fmt.Errorf("store not available")
	}
	if v, err := st.GetVM(ctx, idOrInternalID); err == nil && v != nil {
		return st.DeleteVM(ctx, v.ID)
	}
	if err := st.DeleteVMByInternalID(ctx, idOrInternalID); err == nil {
		return nil
	}
	return st.DeleteVM(ctx, idOrInternalID)
}

func (s *Server) getImageRecord(ctx context.Context, nameOrID string) (*db.CustomImage, error) {
	if s.vmMgr != nil {
		return s.vmMgr.GetImage(ctx, nameOrID)
	}
	st := s.getStore()
	if st == nil {
		return nil, fmt.Errorf("store not available")
	}
	return st.GetImage(ctx, nameOrID)
}

func (s *Server) listImageRecords(ctx context.Context) ([]*db.CustomImage, error) {
	if s.vmMgr != nil {
		return s.vmMgr.ListImages(ctx)
	}
	st := s.getStore()
	if st == nil {
		return nil, fmt.Errorf("store not available")
	}
	return st.ListImages(ctx)
}

func (s *Server) getTemplateRecord(ctx context.Context, nameOrID string) (*db.Template, error) {
	if s.vmMgr != nil {
		return s.vmMgr.GetTemplate(ctx, nameOrID)
	}
	st := s.getStore()
	if st == nil {
		return nil, fmt.Errorf("store not available")
	}
	return st.GetTemplate(ctx, nameOrID)
}

func (s *Server) listTemplateRecords(ctx context.Context) ([]*db.Template, error) {
	if s.vmMgr != nil {
		return s.vmMgr.ListTemplates(ctx)
	}
	st := s.getStore()
	if st == nil {
		return nil, fmt.Errorf("store not available")
	}
	return st.ListTemplates(ctx)
}

func (s *Server) isPlatformBaseImage(name string) bool {
	if s.vmMgr != nil {
		return s.vmMgr.IsPlatformBaseImage(name)
	}
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	switch n {
	case "default", "ubuntu-24", "ubuntu-24.04", strings.ToLower(strings.TrimSpace(s.cfg.Defaults.Image)), strings.ToLower(strings.TrimSpace(s.cfg.Images.DefaultRootfs)):
		return true
	}
	for _, img := range s.cfg.Images.Available {
		if strings.EqualFold(strings.TrimSpace(img.Name), n) || strings.EqualFold(strings.TrimSpace(img.Rootfs), n) {
			return true
		}
	}
	return false
}

func (s *Server) globalSSHKeys(ctx context.Context, ownerID string) ([]string, error) {
	if s.vmMgr != nil {
		return s.vmMgr.GlobalSSHKeys(ctx, ownerID)
	}
	st := s.getStore()
	if st == nil {
		return nil, nil
	}
	keys, err := st.ListSSHKeys(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	var result []string
	for _, k := range keys {
		if k != nil && k.AllSandboxes && strings.TrimSpace(k.PublicKey) != "" {
			result = append(result, strings.TrimSpace(k.PublicKey))
		}
	}
	return result, nil
}

func (s *Server) replaceSandboxSSHKey(ctx context.Context, ownerID, oldKey, newKey string) ([]string, error) {
	if s.vmMgr != nil {
		return s.vmMgr.ReplaceSandboxSSHKey(ctx, ownerID, oldKey, newKey)
	}
	st := s.getStore()
	if st == nil {
		return nil, fmt.Errorf("store not available")
	}
	oldKey = strings.TrimSpace(oldKey)
	newKey = strings.TrimSpace(newKey)
	if oldKey == "" || oldKey == newKey {
		return nil, nil
	}
	vms, err := st.ListVMsByOwner(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	var affected []string
	for _, v := range vms {
		if v == nil || strings.TrimSpace(v.SSHPublicKey) != oldKey {
			continue
		}
		v.SSHPublicKey = newKey
		if err := st.SaveVM(ctx, v); err != nil {
			return affected, err
		}
		affected = append(affected, v.ID)
	}
	return affected, nil
}

func (s *Server) touchVMActivity(ctx context.Context, idOrInternalID string) {
	if s.vmMgr != nil {
		s.vmMgr.TouchVMActivity(ctx, idOrInternalID)
		return
	}
	if st := s.getStore(); st != nil {
		_ = st.TouchVMActivity(ctx, idOrInternalID)
	}
}

func (s *Server) getQueueItems(ctx context.Context) ([]*vm.QueueItem, error) {
	if s.vmMgr != nil {
		return s.vmMgr.GetQueue(ctx)
	}
	st := s.getStore()
	if st == nil {
		return []*vm.QueueItem{}, nil
	}
	vms, err := st.ListVMs(ctx)
	if err != nil {
		return nil, err
	}
	var items []*vm.QueueItem
	pos := 1
	for _, v := range vms {
		if v == nil || v.Status != db.StatusQueued {
			continue
		}
		items = append(items, &vm.QueueItem{
			Position: pos,
			VMID:     v.ID,
			VMName:   v.Name,
			OwnerID:  v.OwnerID,
			VCPUs:    v.VCPUs,
			MemoryMB: v.MemoryMB,
			QueuedAt: v.UpdatedAt,
			Reason:   "waiting for worker capacity",
		})
		pos++
	}
	return items, nil
}

func (s *Server) getStatsResult(ctx context.Context) (*vm.StatsResult, error) {
	if s.vmMgr != nil {
		return s.vmMgr.GetStats(ctx)
	}
	st := s.getStore()
	if st == nil {
		return nil, fmt.Errorf("store not available")
	}
	vms, err := st.ListVMs(ctx)
	if err != nil {
		return nil, err
	}
	stats := snapshotStats(vms, s.resourceLimits())
	if allocs, err := st.GetNetworkAllocations(ctx); err == nil {
		stats.AllocatedIPs = len(allocs)
	}
	return stats, nil
}

func (s *Server) getNetworkInfo(ctx context.Context) (*network.NetworkInfo, error) {
	if s.vmMgr != nil {
		return s.vmMgr.GetNetworkInfo(ctx)
	}
	st := s.getStore()
	allocCount := 0
	if st != nil {
		if allocs, err := st.GetNetworkAllocations(ctx); err == nil {
			allocCount = len(allocs)
		}
	}
	cfg := s.networkConfig()
	return &network.NetworkInfo{
		Mode:           cfg.Mode,
		BridgeName:     cfg.BridgeName,
		BridgeIP:       cfg.BridgeIP,
		SubnetCIDR:     cfg.SubnetCIDR,
		GatewayIP:      cfg.GatewayIP,
		PhysicalNIC:    cfg.PhysicalNIC,
		NATEnabled:     cfg.Mode == "" || cfg.Mode == network.ModeNAT,
		WiredDedicated: cfg.Mode == network.ModeNIC || cfg.Mode == network.ModeWired,
		ActiveTAPs:     []string{},
		AllocatedIPs:   allocCount,
	}, nil
}

func (s *Server) masterHostPublicKey() string {
	_, pub, err := s.EnsureHostSSHKey()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(pub)
}

func dedupeSSHKeys(keys ...string) []string {
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// NodeExecutor dispatches sandbox lifecycle and guest operations to either the
// local Firecracker runtime or a remote compute-worker over WebSocket RPC.
type NodeExecutor interface {
	StartVM(ctx context.Context, v *db.VM) (*db.VM, error)
	StopVM(ctx context.Context, isAdmin bool, v *db.VM) (*db.VM, error)
	SaveState(ctx context.Context, v *db.VM) (*db.VM, error)
	ResumeVM(ctx context.Context, v *db.VM) (*db.VM, error)
	DeleteVM(ctx context.Context, isAdmin, deferred bool, v *db.VM) error
	UpdateConfig(ctx context.Context, v *db.VM, req vm.UpdateVMConfigRequest) (*db.VM, error)
	CloneVM(ctx context.Context, src *db.VM, req vm.CreateRequest) (*db.VM, error)
	SyncSSHKeys(ctx context.Context, v *db.VM) error
	Exec(ctx context.Context, v *db.VM, req vm.ExecRequest, stdin io.Reader) (*vm.ExecResponse, error)
}

func (s *Server) executorForVM(v *db.VM) (NodeExecutor, error) {
	if vm.IsRemoteVM(v) {
		return &remoteNodeExecutor{s: s}, nil
	}
	if s.hasLocalRuntime() {
		return &localNodeExecutor{s: s}, nil
	}
	workerLabel := "nod_host_local"
	if v != nil && v.WorkerID != "" {
		workerLabel = v.WorkerID
	}
	return nil, &httpStatusError{
		code: http.StatusNotImplemented,
		err:  fmt.Errorf("sandbox is assigned to local node %q which is unavailable in master mode", workerLabel),
	}
}

type localNodeExecutor struct {
	s *Server
}

func (e *localNodeExecutor) StartVM(ctx context.Context, v *db.VM) (*db.VM, error) {
	if isDriverManagedVM(v) {
		return e.s.startLocalDriverSandbox(ctx, v)
	}
	id := vmIdentifier(v)
	if err := e.s.vmMgr.RunVM(ctx, id); err != nil {
		return nil, err
	}
	return e.s.vmMgr.GetVM(ctx, id)
}

func (e *localNodeExecutor) StopVM(ctx context.Context, isAdmin bool, v *db.VM) (*db.VM, error) {
	if isDriverManagedVM(v) {
		return e.s.stopLocalDriverSandbox(ctx, v)
	}
	id := vmIdentifier(v)
	if isAdmin {
		if err := e.s.vmMgr.StopVM(ctx, id); err != nil {
			return nil, err
		}
	} else {
		if err := e.s.vmMgr.StopVMForOwner(ctx, v.OwnerID, id); err != nil {
			return nil, err
		}
	}
	return e.s.vmMgr.GetVM(ctx, id)
}

func (e *localNodeExecutor) SaveState(ctx context.Context, v *db.VM) (*db.VM, error) {
	if isDriverManagedVM(v) {
		return nil, &httpStatusError{
			code: http.StatusNotImplemented,
			err:  fmt.Errorf("%w: save-state/suspend is not supported for %s sandboxes", cruntime.ErrUnsupported, v.Runtime),
		}
	}
	id := vmIdentifier(v)
	if err := e.s.vmMgr.SaveState(ctx, id); err != nil {
		return nil, err
	}
	return e.s.vmMgr.GetVM(ctx, id)
}

func (e *localNodeExecutor) ResumeVM(ctx context.Context, v *db.VM) (*db.VM, error) {
	if isDriverManagedVM(v) {
		return nil, &httpStatusError{
			code: http.StatusNotImplemented,
			err:  fmt.Errorf("%w: resume is not supported for %s sandboxes", cruntime.ErrUnsupported, v.Runtime),
		}
	}
	id := vmIdentifier(v)
	if err := e.s.vmMgr.ResumeVM(ctx, id); err != nil {
		return nil, err
	}
	return e.s.vmMgr.GetVM(ctx, id)
}

func (e *localNodeExecutor) DeleteVM(ctx context.Context, isAdmin, deferred bool, v *db.VM) error {
	if isDriverManagedVM(v) {
		return e.s.deleteLocalDriverSandbox(ctx, v)
	}
	id := vmIdentifier(v)
	if deferred {
		return e.s.vmMgr.DeleteVMDeferred(ctx, id)
	}
	if isAdmin {
		return e.s.vmMgr.DeleteVM(ctx, id)
	}
	return e.s.vmMgr.DeleteVMForOwner(ctx, v.OwnerID, id)
}

func (e *localNodeExecutor) UpdateConfig(ctx context.Context, v *db.VM, req vm.UpdateVMConfigRequest) (*db.VM, error) {
	return e.s.vmMgr.UpdateVMConfig(ctx, vmIdentifier(v), req)
}

func (e *localNodeExecutor) CloneVM(ctx context.Context, src *db.VM, req vm.CreateRequest) (*db.VM, error) {
	return e.s.vmMgr.CloneVM(ctx, vmIdentifier(src), req)
}

func (e *localNodeExecutor) SyncSSHKeys(ctx context.Context, v *db.VM) error {
	if isDriverManagedVM(v) {
		return nil
	}
	return e.s.vmMgr.SyncSSHKeysForVM(ctx, v.ID)
}

func (e *localNodeExecutor) Exec(ctx context.Context, v *db.VM, req vm.ExecRequest, stdin io.Reader) (*vm.ExecResponse, error) {
	if isDriverManagedVM(v) {
		return e.s.execLocalDriverSandbox(ctx, v, req, stdin)
	}
	if stdin != nil {
		return e.s.vmMgr.ExecVMInput(ctx, v.ID, req, stdin)
	}
	return e.s.vmMgr.ExecVM(ctx, v.ID, req)
}

type remoteNodeExecutor struct {
	s *Server
}

func (e *remoteNodeExecutor) StartVM(ctx context.Context, v *db.VM) (*db.VM, error) {
	return e.s.callRemoteVMLifecycle(ctx, v, "vm.start")
}

func (e *remoteNodeExecutor) StopVM(ctx context.Context, _ bool, v *db.VM) (*db.VM, error) {
	return e.s.callRemoteVMLifecycle(ctx, v, "vm.stop")
}

func (e *remoteNodeExecutor) SaveState(ctx context.Context, v *db.VM) (*db.VM, error) {
	return e.s.callRemoteVMLifecycle(ctx, v, "vm.save_state")
}

func (e *remoteNodeExecutor) ResumeVM(ctx context.Context, v *db.VM) (*db.VM, error) {
	return e.s.callRemoteVMLifecycle(ctx, v, "vm.resume")
}

func (e *remoteNodeExecutor) DeleteVM(ctx context.Context, _, _ bool, v *db.VM) error {
	var err error
	if e.s.workers != nil {
		err = e.s.workers.CallRPC(ctx, v.WorkerID, "vm.delete", api.WorkerVMIDRequest{VMID: e.s.remoteVMTargetID(v)}, nil)
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "not found") {
			err = nil
		}
	}
	if err == nil {
		err = e.s.deleteVMRecord(ctx, vmIdentifier(v))
	}
	return err
}

func (e *remoteNodeExecutor) UpdateConfig(ctx context.Context, v *db.VM, req vm.UpdateVMConfigRequest) (*db.VM, error) {
	if e.s.workers == nil {
		return nil, fmt.Errorf("worker registry not available")
	}
	var remote db.VM
	payload := api.WorkerVMUpdateConfigRequest{
		VMID:               e.s.remoteVMTargetID(v),
		PublicIP:           req.PublicIP,
		PublicIPEnabled:    req.PublicIPEnabled,
		DedicatedIP:        req.DedicatedIP,
		Protected:          req.Protected,
		NetworkIsolation:   req.NetworkIsolation,
		Isolated:           req.Isolated,
		Description:        req.Description,
		SSHPasswordEnabled: req.SSHPasswordEnabled,
		PoolID:             req.PoolID,
	}
	if err := e.s.workers.CallRPC(ctx, v.WorkerID, "vm.update_config", payload, &remote); err != nil {
		return nil, err
	}
	return e.s.syncRemoteVMRecord(ctx, v, &remote)
}

func (e *remoteNodeExecutor) CloneVM(ctx context.Context, src *db.VM, req vm.CreateRequest) (*db.VM, error) {
	if e.s.workers == nil {
		return nil, fmt.Errorf("worker registry not available")
	}
	explicitPubKey, globalKeys, err := e.s.resolveCreateSSHKeys(ctx, req)
	if err != nil {
		return nil, err
	}
	allKeys := append([]string(nil), globalKeys...)
	allKeys = append(allKeys, req.AuthorizedSSHKeys...)
	if hostPub := e.s.masterHostPublicKey(); hostPub != "" {
		allKeys = append(allKeys, hostPub)
	}
	allKeys = dedupeSSHKeys(allKeys...)

	poolID := strings.TrimSpace(req.PoolID)
	if poolID == "" {
		poolID = src.PoolID
	}
	if poolID == "" {
		poolID = "default"
	}

	srcTargetID := e.s.remoteVMTargetID(src)
	rpcReq := api.WorkerVMCloneRequest{
		SourceVMID: srcTargetID,
		Create: api.WorkerVMCreateRequest{
			Name:              req.Name,
			OwnerID:           req.OwnerID,
			Tier:              req.Tier,
			VCPUs:             req.VCPUs,
			MemoryMB:          req.MemoryMB,
			DiskMB:            req.DiskMB,
			DiskGB:            req.DiskGB,
			Description:       req.Description,
			CloneFrom:         srcTargetID,
			AutoStart:         false, // Control plane explicitly starts after persistence & quota checks.
			IPAddress:         req.IPAddress,
			MACAddress:        req.MACAddress,
			PublicIP:          req.PublicIP,
			PublicIPEnabled:   req.PublicIPEnabled,
			DedicatedIP:       req.DedicatedIP,
			NetworkIsolation:  req.NetworkIsolation,
			Isolated:          req.Isolated,
			NetworkIsolated:   req.NetworkIsolated,
			DHCP:              req.DHCP,
			SSHPublicKey:      explicitPubKey,
			AuthorizedSSHKeys: allKeys,
			SSHPassword:       req.SSHPassword,
			Protected:         req.Protected,
			StartupScript:     req.StartupScript,
			Command:           req.Command,
			BuildCommand:      req.BuildCommand,
			ExecUser:          req.ExecUser,
			PoolID:            poolID,
			WorkerID:          src.WorkerID,
		},
	}

	var remoteVM db.VM
	if err := e.s.workers.CallRPC(ctx, src.WorkerID, "vm.clone", rpcReq, &remoteVM); err != nil {
		return nil, err
	}
	remoteVM.WorkerID = src.WorkerID
	remoteVM.PoolID = poolID
	if remoteVM.InternalID == "" {
		remoteVM.InternalID = remoteVM.ID
	}
	if err := e.s.saveVMRecord(ctx, &remoteVM); err != nil {
		_ = e.s.workers.CallRPC(context.Background(), src.WorkerID, "vm.delete", api.WorkerVMIDRequest{VMID: remoteVM.ID}, nil)
		return nil, err
	}
	return &remoteVM, nil
}

func (e *remoteNodeExecutor) SyncSSHKeys(ctx context.Context, v *db.VM) error {
	return e.s.syncRemoteVMSSHKeys(ctx, v)
}

func (e *remoteNodeExecutor) Exec(ctx context.Context, v *db.VM, req vm.ExecRequest, stdin io.Reader) (*vm.ExecResponse, error) {
	if e.s.workers == nil {
		return nil, fmt.Errorf("worker registry not available")
	}
	var stdinB64 string
	if stdin != nil {
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, stdin); err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		if buf.Len() > 0 {
			stdinB64 = base64.StdEncoding.EncodeToString(buf.Bytes())
		}
	}
	var remoteRes vm.ExecResponse
	if err := e.s.workers.CallRPC(ctx, v.WorkerID, "vm.exec", api.WorkerVMExecRequest{
		VMID:           e.s.remoteVMTargetID(v),
		Command:        req.Command,
		User:           req.User,
		TimeoutSeconds: req.Timeout,
		StdinBase64:    stdinB64,
	}, &remoteRes); err != nil {
		return nil, err
	}
	return &remoteRes, nil
}

func (s *Server) execOnVM(ctx context.Context, v *db.VM, req vm.ExecRequest, stdin io.Reader) (*vm.ExecResponse, error) {
	exec, err := s.executorForVM(v)
	if err != nil {
		return nil, err
	}
	return exec.Exec(ctx, v, req, stdin)
}

func (s *Server) startVM(ctx context.Context, v *db.VM) (*db.VM, error) {
	exec, err := s.executorForVM(v)
	if err != nil {
		return nil, err
	}
	started, err := exec.StartVM(ctx, v)
	if err == nil && started != nil && started.NetworkID != "" {
		s.syncNetworkDNSToWorkers(ctx, started.NetworkID)
	}
	return started, err
}

func (s *Server) updateVMConfig(ctx context.Context, v *db.VM, req vm.UpdateVMConfigRequest) (*db.VM, error) {
	exec, err := s.executorForVM(v)
	if err != nil {
		return nil, err
	}
	return exec.UpdateConfig(ctx, v, req)
}

// reconcileWorkerState queries a connected worker for its persisted/live VMs
// (Firecracker, QEMU, and Podman) and reconciles the master database so worker
// restarts, transient disconnects, or worker node re-joins adopt untracked VMs and
// re-bind VMs from offline/deleted worker IDs without stealing VMs from actively
// connected workers.
func (s *Server) reconcileWorkerState(ctx context.Context, workerID string) {
	s.reconcileWorkerStateDetailed(ctx, workerID, true)
}

func (s *Server) reconcileWorkerStateDetailed(ctx context.Context, workerID string, force bool) ReconcileSummary {
	var summary ReconcileSummary
	st := s.getStore()
	if st == nil || s.workers == nil || workerID == "" {
		return summary
	}
	rec := s.getReconciler()
	if !rec.tryBegin(workerID) {
		summary.SkippedInFlight = 1
		return summary
	}

	rpcCtx, cancel := context.WithTimeout(ctx, rec.cfg.RPCTimeout)
	defer cancel()

	nodePoolID := ""
	if node, err := st.GetWorkerNode(rpcCtx, workerID); err == nil && node != nil {
		nodePoolID = strings.TrimSpace(node.PoolID)
	}

	var remoteVMs []*db.VM
	if err := s.workers.CallRPC(rpcCtx, workerID, "vm.list", struct{}{}, &remoteVMs); err != nil {
		rec.finish(workerID, err, 0)
		summary.FailedWorkers = 1
		log.Printf("[computed] worker=%s vm.list reconciliation skipped: %v", workerID, err)
		return summary
	}

	// Steady-state fast path: load only this worker's indexed VMs first.
	// Only scan all VMs when at least one remote VM does not match this worker's
	// own rows (adoption, rebind, or conflict candidate).
	workerVMs, err := st.ListVMsByWorker(rpcCtx, workerID)
	if err != nil {
		rec.finish(workerID, err, 0)
		summary.FailedWorkers = 1
		return summary
	}

	vmOwner := func(v *db.VM) string {
		if v != nil && strings.TrimSpace(v.OwnerID) != "" {
			return strings.TrimSpace(v.OwnerID)
		}
		return "default"
	}
	ownerKey := func(owner, val string) string {
		return owner + "\x00" + val
	}
	compatibleInternalID := func(a, b *db.VM) bool {
		ai := strings.TrimSpace(a.InternalID)
		bi := strings.TrimSpace(b.InternalID)
		return ai == "" || bi == "" || ai == bi
	}
	isWorkerCurrentlyConnected := func(otherWorkerID string) bool {
		otherWorkerID = strings.TrimSpace(otherWorkerID)
		if otherWorkerID == "" || otherWorkerID == "nod_host_local" || otherWorkerID == workerID {
			return false
		}
		w, ok := s.workers.Get(otherWorkerID)
		return ok && w != nil
	}
	applyRemoteFields := func(dst, src *db.VM) {
		if strings.TrimSpace(src.Runtime) != "" {
			dst.Runtime = strings.TrimSpace(src.Runtime)
		}
		if src.VCPUs > 0 {
			dst.VCPUs = src.VCPUs
		}
		if src.MemoryMB > 0 {
			dst.MemoryMB = src.MemoryMB
		}
		if src.DiskMB > 0 {
			dst.DiskMB = src.DiskMB
		}
		if dst.KernelPath == "" && src.KernelPath != "" {
			dst.KernelPath = src.KernelPath
		}
		if dst.SSHKeyName == "" && src.SSHKeyName != "" {
			dst.SSHKeyName = src.SSHKeyName
		}
		if dst.SSHPublicKey == "" && src.SSHPublicKey != "" {
			dst.SSHPublicKey = src.SSHPublicKey
		}
		if dst.NetworkID == "" && src.NetworkID != "" {
			dst.NetworkID = src.NetworkID
		}
		if dst.ProjectKey == "" && src.ProjectKey != "" {
			dst.ProjectKey = src.ProjectKey
		}
		if dst.EnvHash == "" && src.EnvHash != "" {
			dst.EnvHash = src.EnvHash
		}
	}

	localByInternalID := make(map[string]*db.VM, len(workerVMs))
	localByOwnerName := make(map[string]*db.VM, len(workerVMs))
	localByOwnerID := make(map[string]*db.VM, len(workerVMs))

	indexLocalVM := func(lv *db.VM) {
		if lv == nil {
			return
		}
		owner := vmOwner(lv)
		if iid := strings.TrimSpace(lv.InternalID); iid != "" {
			if _, exists := localByInternalID[iid]; !exists {
				localByInternalID[iid] = lv
			}
		}
		if name := strings.TrimSpace(lv.Name); name != "" {
			k := ownerKey(owner, name)
			if _, exists := localByOwnerName[k]; !exists {
				localByOwnerName[k] = lv
			}
		}
		if id := strings.TrimSpace(lv.ID); id != "" {
			k := ownerKey(owner, id)
			if _, exists := localByOwnerID[k]; !exists {
				localByOwnerID[k] = lv
			}
		}
	}

	for _, lv := range workerVMs {
		indexLocalVM(lv)
	}

	fullIndexLoaded := false
	ensureFullIndex := func() error {
		if fullIndexLoaded {
			return nil
		}
		allVMs, listErr := st.ListVMs(rpcCtx)
		if listErr != nil {
			return listErr
		}
		for _, lv := range allVMs {
			if lv == nil || lv.WorkerID == workerID {
				continue
			}
			indexLocalVM(lv)
		}
		fullIndexLoaded = true
		return nil
	}

	now := time.Now().UTC()
	matchedLocal := make(map[*db.VM]bool, len(workerVMs))
	adopted, rebound, updated, stopped, skippedConflicts := 0, 0, 0, 0, 0

	// Pass 1: process every VM returned by the worker's vm.list.
	for _, rv := range remoteVMs {
		if rv == nil {
			continue
		}
		rvOwner := vmOwner(rv)
		rvInternalID := strings.TrimSpace(rv.InternalID)
		rvID := strings.TrimSpace(rv.ID)
		rvName := strings.TrimSpace(rv.Name)
		if rvInternalID == "" && rvID == "" && rvName == "" {
			continue
		}

		var lv *db.VM
		// 1. Prefer exact InternalID match.
		if rvInternalID != "" {
			lv = localByInternalID[rvInternalID]
		}
		// 2. Fallback to same-worker owner+id / owner+internal_id / owner+name match.
		if lv == nil {
			for _, candidate := range []*db.VM{
				func() *db.VM {
					if rvID == "" {
						return nil
					}
					return localByOwnerID[ownerKey(rvOwner, rvID)]
				}(),
				func() *db.VM {
					if rvInternalID == "" {
						return nil
					}
					return localByOwnerID[ownerKey(rvOwner, rvInternalID)]
				}(),
				func() *db.VM {
					if rvName == "" {
						return nil
					}
					return localByOwnerName[ownerKey(rvOwner, rvName)]
				}(),
			} {
				if candidate != nil && candidate.WorkerID == workerID && compatibleInternalID(candidate, rv) {
					lv = candidate
					break
				}
			}
		}

		// Lazily load cross-worker VMs only when a remote VM did not match this worker's rows.
		if lv == nil && !fullIndexLoaded {
			if loadErr := ensureFullIndex(); loadErr != nil {
				rec.finish(workerID, loadErr, 0)
				summary.FailedWorkers = 1
				log.Printf("[computed] worker=%s failed loading full VM index for reconciliation: %v", workerID, loadErr)
				return summary
			}
			if rvInternalID != "" {
				lv = localByInternalID[rvInternalID]
			}
		}

		// 3. Fallback to owner+id / owner+name match on an offline/deleted/local worker.
		// Never match two records with distinct non-empty InternalIDs.
		if lv == nil {
			step3Conflict := false
			for _, candidate := range []*db.VM{
				func() *db.VM {
					if rvID == "" {
						return nil
					}
					return localByOwnerID[ownerKey(rvOwner, rvID)]
				}(),
				func() *db.VM {
					if rvName == "" {
						return nil
					}
					return localByOwnerName[ownerKey(rvOwner, rvName)]
				}(),
			} {
				if candidate == nil {
					continue
				}
				if !compatibleInternalID(candidate, rv) {
					log.Printf("[computed] refusing to reconcile VM %s (internal_id=%s, owner=%s) from worker=%s: conflicts with existing VM %s (internal_id=%s, worker=%s)",
						rvName, rvInternalID, rvOwner, workerID, candidate.Name, candidate.InternalID, candidate.WorkerID)
					skippedConflicts++
					step3Conflict = true
					break
				}
				if isWorkerCurrentlyConnected(candidate.WorkerID) {
					log.Printf("[computed] refusing to rebind VM %s (internal_id=%s) from connected worker=%s to worker=%s",
						candidate.Name, candidate.InternalID, candidate.WorkerID, workerID)
					skippedConflicts++
					step3Conflict = true
					break
				}
				lv = candidate
				break
			}
			if step3Conflict {
				continue
			}
		}

		// Case A: matched VM already assigned to this worker.
		if lv != nil && lv.WorkerID == workerID {
			matchedLocal[lv] = true
			changed := lv.Status != rv.Status ||
				lv.IPAddress != rv.IPAddress ||
				lv.PublicIP != rv.PublicIP ||
				lv.PID != rv.PID ||
				lv.DesiredRunning != rv.DesiredRunning ||
				(strings.TrimSpace(rv.Runtime) != "" && lv.Runtime != strings.TrimSpace(rv.Runtime)) ||
				(strings.TrimSpace(rv.RuntimeConfigJSON) != "" && lv.RuntimeConfigJSON != rv.RuntimeConfigJSON) ||
				lv.MACAddress != rv.MACAddress ||
				lv.TAPDevice != rv.TAPDevice ||
				lv.DiskPath != rv.DiskPath ||
				(rv.RootfsPath != "" && lv.RootfsPath != rv.RootfsPath) ||
				(rv.SocketPath != "" && lv.SocketPath != rv.SocketPath) ||
				(rv.VCPUs > 0 && lv.VCPUs != rv.VCPUs) ||
				(rv.MemoryMB > 0 && lv.MemoryMB != rv.MemoryMB) ||
				(rv.DiskMB > 0 && lv.DiskMB != rv.DiskMB)
			if changed {
				applyRemoteFields(lv, rv)
				if synced, err := s.syncRemoteVMRecord(rpcCtx, lv, rv); err == nil {
					updated++
					if synced != nil {
						lv = synced
					}
				} else {
					log.Printf("[computed] failed to sync VM %s (internal_id=%s) from worker=%s: %v", lv.Name, lv.InternalID, workerID, err)
				}
			}
			continue
		}

		// Case B: matched VM assigned to a different worker (rejoin/rebind case).
		if lv != nil && lv.WorkerID != workerID {
			matchedLocal[lv] = true
			if isWorkerCurrentlyConnected(lv.WorkerID) {
				log.Printf("[computed] refusing to rebind VM %s (internal_id=%s) from connected worker=%s to worker=%s",
					lv.Name, lv.InternalID, lv.WorkerID, workerID)
				skippedConflicts++
				continue
			}
			prevWorkerID := lv.WorkerID
			prevPoolID := lv.PoolID
			rebindCopy := *lv
			rebindCopy.WorkerID = workerID
			if nodePoolID != "" {
				rebindCopy.PoolID = nodePoolID
			} else if strings.TrimSpace(rebindCopy.PoolID) == "" {
				if strings.TrimSpace(rv.PoolID) != "" {
					rebindCopy.PoolID = strings.TrimSpace(rv.PoolID)
				} else {
					rebindCopy.PoolID = "default"
				}
			}
			applyRemoteFields(&rebindCopy, rv)
			if synced, err := s.syncRemoteVMRecord(rpcCtx, &rebindCopy, rv); err != nil {
				lv.WorkerID = prevWorkerID
				lv.PoolID = prevPoolID
				log.Printf("[computed] failed to rebind VM %s (internal_id=%s) from worker=%s to worker=%s: %v",
					lv.Name, lv.InternalID, prevWorkerID, workerID, err)
			} else {
				if synced != nil {
					*lv = *synced
				} else {
					*lv = rebindCopy
				}
				rebound++
				log.Printf("[computed] rebound VM %s (internal_id=%s, owner=%s) from worker=%s to worker=%s status=%s",
					lv.Name, lv.InternalID, vmOwner(lv), prevWorkerID, workerID, lv.Status)
			}
			continue
		}

		// Case C: no match in master DB — adopt untracked VM from worker.
		adoptedVM := *rv
		adoptedVM.WorkerID = workerID
		adoptedPool := nodePoolID
		if adoptedPool == "" {
			adoptedPool = strings.TrimSpace(rv.PoolID)
		}
		if adoptedPool == "" {
			adoptedPool = "default"
		}
		adoptedVM.PoolID = adoptedPool
		adoptedVM.OwnerID = rvOwner
		if strings.TrimSpace(adoptedVM.Runtime) == "" {
			adoptedVM.Runtime = "firecracker"
		}
		if strings.TrimSpace(adoptedVM.ID) == "" {
			if strings.TrimSpace(adoptedVM.Name) != "" {
				adoptedVM.ID = strings.TrimSpace(adoptedVM.Name)
			} else {
				adoptedVM.ID = strings.TrimSpace(adoptedVM.InternalID)
			}
		}
		if strings.TrimSpace(adoptedVM.Name) == "" {
			adoptedVM.Name = adoptedVM.ID
		}
		if strings.TrimSpace(adoptedVM.RuntimeConfigJSON) == "" {
			adoptedVM.RuntimeConfigJSON = "{}"
		}
		if adoptedVM.CreatedAt.IsZero() {
			adoptedVM.CreatedAt = now
		}
		adoptedVM.UpdatedAt = now

		// Defense in depth: SaveVM updates WHERE internal_id = ? OR (owner_id = ? AND (id = ? OR name = ?)).
		// Refuse to adopt if any of those keys collide with an existing VM record.
		collision := false
		for _, k := range []string{
			ownerKey(adoptedVM.OwnerID, adoptedVM.ID),
			ownerKey(adoptedVM.OwnerID, adoptedVM.Name),
		} {
			if existing := localByOwnerID[k]; existing != nil {
				collision = true
				log.Printf("[computed] refusing to adopt VM %s (internal_id=%s, owner=%s) from worker=%s: id/name collision with %s (internal_id=%s, worker=%s)",
					adoptedVM.Name, adoptedVM.InternalID, adoptedVM.OwnerID, workerID, existing.Name, existing.InternalID, existing.WorkerID)
				break
			}
			if existing := localByOwnerName[k]; existing != nil {
				collision = true
				log.Printf("[computed] refusing to adopt VM %s (internal_id=%s, owner=%s) from worker=%s: name collision with %s (internal_id=%s, worker=%s)",
					adoptedVM.Name, adoptedVM.InternalID, adoptedVM.OwnerID, workerID, existing.Name, existing.InternalID, existing.WorkerID)
				break
			}
		}
		if collision {
			skippedConflicts++
			continue
		}

		if err := s.saveVMRecord(rpcCtx, &adoptedVM); err != nil {
			log.Printf("[computed] failed to adopt VM %s (internal_id=%s, owner=%s) from worker=%s: %v",
				adoptedVM.Name, adoptedVM.InternalID, adoptedVM.OwnerID, workerID, err)
			continue
		}
		indexLocalVM(&adoptedVM)
		matchedLocal[&adoptedVM] = true
		adopted++
		log.Printf("[computed] adopted untracked VM %s (internal_id=%s, owner=%s, runtime=%s, status=%s) from worker=%s",
			adoptedVM.Name, adoptedVM.InternalID, adoptedVM.OwnerID, adoptedVM.Runtime, adoptedVM.Status, workerID)
	}

	// Pass 2: mark active VMs previously assigned to workerID that are absent from remoteVMs as stopped.
	for _, lv := range workerVMs {
		if lv == nil || matchedLocal[lv] {
			continue
		}
		if isActiveVMStatus(lv.Status) {
			// Skip flipping newly created/updated VMs whose vm.create/start RPC may still be in flight.
			if !force && rec.cfg.CreateGracePeriod > 0 {
				refTime := lv.UpdatedAt
				if refTime.IsZero() {
					refTime = lv.CreatedAt
				}
				if !refTime.IsZero() && now.Sub(refTime) < rec.cfg.CreateGracePeriod {
					continue
				}
			}
			lv.Status = db.StatusStopped
			lv.PID = 0
			lv.UpdatedAt = now
			if err := s.saveVMRecord(rpcCtx, lv); err == nil {
				stopped++
			}
		}
	}

	shouldLogOrphans := rec.finish(workerID, nil, skippedConflicts)
	summary.ReconciledWorkers = 1
	summary.UpdatedVMs = updated + stopped
	summary.AdoptedVMs = adopted
	summary.ReboundVMs = rebound
	summary.Conflicts = skippedConflicts
	summary.OrphanVMsDetected = skippedConflicts

	if shouldLogOrphans {
		log.Printf("[reconciler] skipped %d conflicting/orphan VM(s) on worker=%s (not auto-deleted)", skippedConflicts, workerID)
	}
	if adopted > 0 || rebound > 0 || updated > 0 || stopped > 0 {
		log.Printf("[computed] reconciled worker=%s: adopted=%d rebound=%d updated=%d stopped=%d conflicts=%d",
			workerID, adopted, rebound, updated, stopped, skippedConflicts)
		s.recordEvent("worker.reconciled", "system:reconcile", workerID, "delivered", 0, map[string]any{
			"adopted":   adopted,
			"rebound":   rebound,
			"updated":   updated,
			"stopped":   stopped,
			"conflicts": skippedConflicts,
		})
		s.broadcastClusterUpdate()
	} else if skippedConflicts > 0 {
		log.Printf("[computed] reconciled worker=%s: adopted=0 rebound=0 updated=0 stopped=0 conflicts=%d",
			workerID, skippedConflicts)
	}
	return summary
}
