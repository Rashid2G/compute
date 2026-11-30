package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/scheduler"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/google/uuid"
)

const (
	migrationChunkBytes       = 4 * 1024 * 1024 // 4 MiB
	migrationChunkConcurrency = 4
	migrationVMConcurrency    = 3
	pendingMigrationRetryWait = 30 * time.Second
)

// buildPlacementNodes gathers live enriched worker nodes, the local node, and cluster scheduling policy.
// Disconnected remote nodes are marked "offline" in the returned slice without mutating DB status.
func (s *Server) buildPlacementNodes(ctx context.Context) ([]*db.WorkerNode, *db.WorkerNode, db.ClusterSchedulingPolicy, error) {
	policy := db.DefaultSchedulingPolicy()
	st := s.getStore()
	if st == nil {
		return nil, nil, policy, fmt.Errorf("store not available")
	}
	if p, err := st.GetSchedulingPolicy(ctx); err == nil {
		policy = p
	}

	// Refresh nod_host_local metrics/limits in DB before listing only when local runtime is active.
	if s.hasLocalRuntime() {
		if localNode, err := st.GetWorkerNode(ctx, "nod_host_local"); err == nil && localNode != nil {
			now := time.Now().UTC()
			localNode.LastHeartbeat = &now
			limits := s.vmMgr.GetResourceLimits()
			physVCPUs, physMemMB, physDiskMB := getHostResources(0, 0, 0)
			vcpus, memMB, diskMB := getHostResources(limits.MaxTotalVCPUs, limits.MaxTotalMemoryMB, int(limits.MaxTotalDiskMB))
			localNode.TotalVCPUs = vcpus
			localNode.TotalMemMB = memMB
			localNode.TotalDiskMB = diskMB
			localNode.PhysicalVCPUs = physVCPUs
			localNode.PhysicalMemMB = physMemMB
			localNode.PhysicalDiskMB = physDiskMB
			if limits.MaxTotalVCPUs > 0 {
				localNode.AllocatedVCPUs = limits.MaxTotalVCPUs
			}
			if limits.MaxTotalMemoryMB > 0 {
				localNode.AllocatedMemMB = limits.MaxTotalMemoryMB
			}
			if limits.MaxTotalDiskMB > 0 {
				localNode.AllocatedDiskMB = int(limits.MaxTotalDiskMB)
			}
			_ = st.SaveWorkerNode(ctx, localNode)
		}
	}

	nodes, err := st.ListWorkerNodes(ctx)
	if err != nil {
		return nil, nil, policy, err
	}
	s.enrichWorkerNodes(nodes)

	var localNode *db.WorkerNode
	var workers []*db.WorkerNode
	for _, n := range nodes {
		if n == nil {
			continue
		}
		cp := *n
		if cp.ID == "nod_host_local" {
			if s.hasLocalRuntime() {
				localNode = &cp
			}
			continue
		}
		if s.workers != nil {
			if _, connected := s.workers.Get(cp.ID); !connected {
				cp.Status = "offline"
			}
		}
		workers = append(workers, &cp)
	}
	return workers, localNode, policy, nil
}

// resolveCreateSSHKeys resolves explicit SSH key and owner-wide global keys for remote worker VM creation.
func (s *Server) resolveCreateSSHKeys(ctx context.Context, req vm.CreateRequest) (string, []string, error) {
	st := s.getStore()
	if st == nil {
		return req.SSHPublicKey, nil, nil
	}
	explicitPubKey := strings.TrimSpace(req.SSHPublicKey)
	if explicitPubKey == "" && req.SSHKeyID != "" {
		var key *db.SSHKey
		var err error
		if req.AllowCrossOwner {
			key, err = st.GetSSHKey(ctx, req.SSHKeyID)
		} else {
			key, err = st.GetSSHKeyByOwner(ctx, req.OwnerID, req.SSHKeyID)
			if key == nil {
				for _, oid := range req.AuthorizedOwnerIDs {
					if oid != "" && oid != req.OwnerID {
						if k, _ := st.GetSSHKeyByOwner(ctx, oid, req.SSHKeyID); k != nil {
							key = k
							break
						}
					}
				}
			}
		}
		if err != nil {
			return "", nil, err
		}
		if key == nil {
			return "", nil, fmt.Errorf("ssh key not found: %s", req.SSHKeyID)
		}
		explicitPubKey = strings.TrimSpace(key.PublicKey)
	}
	globalKeys, err := s.globalSSHKeys(ctx, req.OwnerID)
	if err != nil {
		return explicitPubKey, nil, err
	}
	return explicitPubKey, globalKeys, nil
}

// dispatchRemoteVMCreate sends vm.create RPC to targetNode and mirrors the resulting VM record locally.
// AutoStart is always kept false on create so executeCreateVM starts the sandbox once via startVM without double-booting.
func (s *Server) dispatchRemoteVMCreate(ctx context.Context, req vm.CreateRequest, targetNode *db.WorkerNode) (*db.VM, error) {
	if s.workers == nil {
		return nil, fmt.Errorf("worker registry not available")
	}
	explicitPubKey, globalKeys, err := s.resolveCreateSSHKeys(ctx, req)
	if err != nil {
		return nil, err
	}
	allKeys := append([]string(nil), globalKeys...)
	allKeys = append(allKeys, req.AuthorizedSSHKeys...)
	if hostPub := s.masterHostPublicKey(); hostPub != "" {
		allKeys = append(allKeys, hostPub)
	}
	allKeys = dedupeSSHKeys(allKeys...)

	poolID := strings.TrimSpace(req.PoolID)
	if poolID == "" {
		poolID = targetNode.PoolID
	}
	if poolID == "" {
		poolID = "default"
	}

	rpcReq := api.WorkerVMCreateRequest{
		Name:              req.Name,
		OwnerID:           req.OwnerID,
		Tier:              req.Tier,
		VCPUs:             req.VCPUs,
		MemoryMB:          req.MemoryMB,
		DiskMB:            req.DiskMB,
		DiskGB:            req.DiskGB,
		Description:       req.Description,
		AutoStart:         false, // Started explicitly by control plane after saving record.
		Image:             req.Image,
		Template:          req.Template,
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
		WorkerID:          targetNode.ID,
	}

	var remoteVM db.VM
	if err := s.workers.CallRPC(ctx, targetNode.ID, "vm.create", rpcReq, &remoteVM); err != nil {
		return nil, err
	}
	remoteVM.WorkerID = targetNode.ID
	remoteVM.PoolID = poolID
	if remoteVM.InternalID == "" {
		remoteVM.InternalID = remoteVM.ID
	}
	if err := s.saveVMRecord(ctx, &remoteVM); err != nil {
		// Clean up on worker if DB persistence fails.
		_ = s.workers.CallRPC(context.Background(), targetNode.ID, "vm.delete", api.WorkerVMIDRequest{VMID: remoteVM.ID}, nil)
		return nil, err
	}
	return &remoteVM, nil
}

// syncRemoteVMRecord updates the control-plane DB record from a worker's returned VM state while preserving WorkerID.
func (s *Server) syncRemoteVMRecord(ctx context.Context, local *db.VM, remote *db.VM) (*db.VM, error) {
	if local == nil {
		return nil, fmt.Errorf("local vm record is nil")
	}
	if remote != nil {
		workerID := local.WorkerID
		poolID := local.PoolID
		local.Status = remote.Status
		local.DesiredRunning = remote.DesiredRunning
		local.IPAddress = remote.IPAddress
		local.PublicIP = remote.PublicIP
		local.PublicIPEnabled = remote.PublicIPEnabled
		local.MACAddress = remote.MACAddress
		local.TAPDevice = remote.TAPDevice
		local.PID = remote.PID
		local.DiskPath = remote.DiskPath
		local.SnapshotPath = remote.SnapshotPath
		local.MemFilePath = remote.MemFilePath
		local.Description = remote.Description
		local.Protected = remote.Protected
		local.NetworkIsolation = remote.NetworkIsolation
		local.SSHPasswordEnabled = remote.SSHPasswordEnabled
		local.UpdatedAt = time.Now().UTC()
		if workerID != "" {
			local.WorkerID = workerID
		}
		if poolID != "" {
			local.PoolID = poolID
		}
		if err := s.saveVMRecord(ctx, local); err != nil {
			return local, err
		}
	}
	return local, nil
}

func (s *Server) remoteVMTargetID(v *db.VM) string {
	if v == nil {
		return ""
	}
	if v.InternalID != "" {
		return v.InternalID
	}
	return v.ID
}

func (s *Server) callRemoteVMLifecycle(ctx context.Context, v *db.VM, method string) (*db.VM, error) {
	if s.workers == nil {
		return nil, fmt.Errorf("worker registry not available")
	}
	var remote db.VM
	if err := s.workers.CallRPC(ctx, v.WorkerID, method, api.WorkerVMIDRequest{VMID: s.remoteVMTargetID(v)}, &remote); err != nil {
		return nil, err
	}
	return s.syncRemoteVMRecord(ctx, v, &remote)
}

func (s *Server) syncRemoteVMSSHKeys(ctx context.Context, v *db.VM) error {
	if s.workers == nil || s.getStore() == nil {
		return fmt.Errorf("worker registry not available")
	}
	keys, err := s.globalSSHKeys(ctx, v.OwnerID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(v.SSHPublicKey) != "" {
		keys = append(keys, strings.TrimSpace(v.SSHPublicKey))
	}
	if hostPub := s.masterHostPublicKey(); hostPub != "" {
		keys = append(keys, hostPub)
	}
	keys = dedupeSSHKeys(keys...)
	return s.workers.CallRPC(ctx, v.WorkerID, "vm.ssh_sync", api.WorkerVMSSHSyncRequest{
		VMID:       s.remoteVMTargetID(v),
		PublicKeys: keys,
	}, nil)
}

func (s *Server) dialVMAddress(ctx context.Context, v *db.VM, networkName, addr string) (net.Conn, error) {
	if vm.IsRemoteVM(v) {
		if s.workers == nil {
			return nil, fmt.Errorf("worker registry not available")
		}
		return s.workers.OpenTunnel(ctx, v.WorkerID, addr)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return dialer.DialContext(ctx, networkName, addr)
}

// handleWorkerUpdate handles PATCH/PUT /api/v1/workers/:id.
func (s *Server) handleWorkerUpdate(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	st := s.getStore()

	node, err := st.GetWorkerNode(ctx, id)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if node == nil {
		httpError(w, "worker not found", http.StatusNotFound)
		return
	}
	s.enrichWorkerNodes([]*db.WorkerNode{node})

	var req api.UpdateWorkerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	if req.AllocatedVCPUs != nil {
		if *req.AllocatedVCPUs < 0 {
			httpError(w, "allocated_vcpus must be >= 0", http.StatusBadRequest)
			return
		}
		if node.PhysicalVCPUs > 0 && *req.AllocatedVCPUs > node.PhysicalVCPUs {
			httpError(w, fmt.Sprintf("allocated_vcpus (%d) cannot exceed physical_vcpus (%d)", *req.AllocatedVCPUs, node.PhysicalVCPUs), http.StatusBadRequest)
			return
		}
		node.AllocatedVCPUs = *req.AllocatedVCPUs
		if *req.AllocatedVCPUs > 0 {
			node.TotalVCPUs = *req.AllocatedVCPUs
		}
	}
	if req.AllocatedMemMB != nil {
		if *req.AllocatedMemMB < 0 {
			httpError(w, "allocated_mem_mb must be >= 0", http.StatusBadRequest)
			return
		}
		if node.PhysicalMemMB > 0 && *req.AllocatedMemMB > node.PhysicalMemMB {
			httpError(w, fmt.Sprintf("allocated_mem_mb (%d) cannot exceed physical_mem_mb (%d)", *req.AllocatedMemMB, node.PhysicalMemMB), http.StatusBadRequest)
			return
		}
		node.AllocatedMemMB = *req.AllocatedMemMB
		if *req.AllocatedMemMB > 0 {
			node.TotalMemMB = *req.AllocatedMemMB
		}
	}
	if req.AllocatedDiskMB != nil {
		if *req.AllocatedDiskMB < 0 {
			httpError(w, "allocated_disk_mb must be >= 0", http.StatusBadRequest)
			return
		}
		if node.PhysicalDiskMB > 0 && *req.AllocatedDiskMB > node.PhysicalDiskMB {
			httpError(w, fmt.Sprintf("allocated_disk_mb (%d) cannot exceed physical_disk_mb (%d)", *req.AllocatedDiskMB, node.PhysicalDiskMB), http.StatusBadRequest)
			return
		}
		node.AllocatedDiskMB = *req.AllocatedDiskMB
		if *req.AllocatedDiskMB > 0 {
			node.TotalDiskMB = *req.AllocatedDiskMB
		}
	}
	if req.PoolID != nil {
		pool := strings.TrimSpace(*req.PoolID)
		if pool == "" {
			httpError(w, "pool_id cannot be empty", http.StatusBadRequest)
			return
		}
		node.PoolID = pool
		if s.workers != nil {
			if live, ok := s.workers.Get(node.ID); ok {
				live.SetPoolID(pool)
			}
		}
	}
	if req.Labels != nil {
		b, err := json.Marshal(*req.Labels)
		if err != nil {
			httpError(w, "invalid labels: "+err.Error(), http.StatusBadRequest)
			return
		}
		node.LabelsJSON = string(b)
		if s.workers != nil {
			if live, ok := s.workers.Get(node.ID); ok {
				live.SetLabels(*req.Labels)
			}
		}
	}
	var liveWorker *scheduler.Worker
	if s.workers != nil {
		liveWorker, _ = s.workers.Get(node.ID)
	}
	var nextStatus string
	if req.Status != nil {
		stVal := strings.ToLower(strings.TrimSpace(*req.Status))
		switch stVal {
		case "ready", "cordoned", "draining", "offline":
			node.Status = stVal
			nextStatus = stVal
		default:
			httpError(w, fmt.Sprintf("invalid status %q (allowed: ready, cordoned, draining, offline)", stVal), http.StatusBadRequest)
			return
		}
	}

	var saveErr error
	saveNode := func() {
		if liveWorker != nil && nextStatus != "" {
			liveWorker.SetStatus(nextStatus)
		}
		saveErr = st.SaveWorkerNode(ctx, node)
	}
	if liveWorker != nil {
		liveWorker.WithStatusLock(saveNode)
	} else {
		saveNode()
	}
	if saveErr != nil {
		httpError(w, saveErr.Error(), http.StatusInternalServerError)
		return
	}

	// Sync nod_host_local limits directly into the local VM manager so enforcement updates immediately.
	if node.ID == "nod_host_local" && s.vmMgr != nil {
		limits := s.vmMgr.GetResourceLimits()
		if req.AllocatedVCPUs != nil {
			limits.MaxTotalVCPUs = *req.AllocatedVCPUs
		}
		if req.AllocatedMemMB != nil {
			limits.MaxTotalMemoryMB = *req.AllocatedMemMB
		}
		if req.AllocatedDiskMB != nil {
			limits.MaxTotalDiskMB = int64(*req.AllocatedDiskMB)
		}
		s.vmMgr.SetResourceLimits(limits)
	}

	s.enrichWorkerNodes([]*db.WorkerNode{node})
	s.recordEvent("worker.updated", getActor(r), node.ID, "delivered", 15, req)
	json.NewEncoder(w).Encode(node)
}

// handleSchedulerPolicy handles GET/PUT /api/v1/scheduler/policy.
func (s *Server) handleSchedulerPolicy(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	ctx := r.Context()

	switch r.Method {
	case http.MethodGet:
		policy, err := st.GetSchedulingPolicy(ctx)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(policy)

	case http.MethodPut, http.MethodPatch:
		policy, err := st.GetSchedulingPolicy(ctx)
		if err != nil {
			policy = db.DefaultSchedulingPolicy()
		}
		if err := json.NewDecoder(r.Body).Decode(&policy); err != nil {
			httpError(w, "invalid scheduling policy payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		policy.Strategy = strings.ToLower(strings.TrimSpace(policy.Strategy))
		if policy.Strategy == "" {
			policy.Strategy = "least_loaded"
		}
		switch policy.Strategy {
		case "least_loaded", "round_robin", "bin_pack", "spread":
		default:
			httpError(w, fmt.Sprintf("invalid strategy %q (allowed: least_loaded, round_robin, bin_pack, spread)", policy.Strategy), http.StatusBadRequest)
			return
		}
		if policy.CPUSoftOvercommitRatio < 1.0 {
			httpError(w, "cpu_soft_overcommit_ratio must be >= 1.0", http.StatusBadRequest)
			return
		}
		if policy.CPUHardOvercommitRatio < policy.CPUSoftOvercommitRatio {
			httpError(w, "cpu_hard_overcommit_ratio must be >= cpu_soft_overcommit_ratio", http.StatusBadRequest)
			return
		}
		if policy.CPUWeight < 0 || policy.MemoryWeight < 0 || policy.DiskWeight < 0 {
			httpError(w, "strategy weights must be >= 0", http.StatusBadRequest)
			return
		}
		if policy.HostReservedVCPUs < 0 || policy.HostReservedMemoryMB < 0 || policy.HostReservedDiskMB < 0 {
			httpError(w, "host reserved values must be >= 0", http.StatusBadRequest)
			return
		}
		if err := st.SaveSchedulingPolicy(ctx, policy); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.recordEvent("scheduler.policy_updated", getActor(r), "cluster", "delivered", 15, policy)
		json.NewEncoder(w).Encode(policy)

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleVMMigrate handles POST /api/v1/vms/:id/migrate and DELETE /api/v1/vms/:id/migrate.
func (s *Server) handleVMMigrate(w http.ResponseWriter, r *http.Request, v *db.VM) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	ctx := r.Context()
	actor := getActor(r)

	switch r.Method {
	case http.MethodDelete:
		if s.rejectIfVMMigrating(w, r, &v) {
			return
		}
		release, ok := s.acquireVMMigrationLock(v)
		if !ok {
			httpError(w, "sandbox is currently migrating", http.StatusConflict)
			return
		}
		defer release()

		if fresh, err := s.getVMRecord(ctx, vmIdentifier(v)); err == nil && fresh != nil {
			v = fresh
		}
		v.ClearPendingMigration()
		v.UpdatedAt = time.Now().UTC()
		if err := s.saveVMRecord(ctx, v); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.recordEvent("sandbox.migration_cancelled", actor, v.Name, "delivered", 100, map[string]interface{}{
			"vm_id": v.ID,
		})
		s.broadcastClusterUpdate()
		s.encodeVM(w, v)
		return

	case http.MethodPost:
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req api.MigrateVMRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
	}

	mode, err := normalizeMigrationMode(req.Mode, req.Force)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Mode = mode
	req.Force = mode == api.MigrationModeForce

	if isVMRunningForMigration(v.Status) && mode == api.MigrationModeDeferred {
		if s.rejectIfVMMigrating(w, r, &v) {
			return
		}
		release, ok := s.acquireVMMigrationLock(v)
		if !ok {
			httpError(w, "sandbox is currently migrating", http.StatusConflict)
			return
		}
		defer release()

		if fresh, err := s.getVMRecord(ctx, vmIdentifier(v)); err == nil && fresh != nil {
			v = fresh
		}
		if _, _, _, valErr := s.selectMigrationTarget(ctx, v, req.TargetWorkerID, req.TargetPoolID); valErr != nil {
			writeMigrationError(w, r, valErr)
			return
		}

		now := time.Now().UTC()
		v.PendingMigrationWorkerID = strings.TrimSpace(req.TargetWorkerID)
		v.PendingMigrationPoolID = strings.TrimSpace(req.TargetPoolID)
		v.PendingMigrationRequestedAt = &now
		v.UpdatedAt = now
		if err := s.saveVMRecord(ctx, v); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.clearPendingMigrationRetry(v)
		s.recordEvent("sandbox.migration_scheduled", actor, v.Name, "delivered", 100, map[string]interface{}{
			"vm_id":            v.ID,
			"target_worker_id": v.PendingMigrationWorkerID,
			"target_pool_id":   v.PendingMigrationPoolID,
			"mode":             string(mode),
		})
		s.broadcastClusterUpdate()
		w.WriteHeader(http.StatusAccepted)
		s.encodeVM(w, v)
		return
	}

	release, ok := s.acquireVMMigrationLock(v)
	if !ok {
		httpError(w, fmt.Sprintf("sandbox %s is already migrating", v.Name), http.StatusConflict)
		return
	}

	op, opErr := s.createOperation(ctx, operationSpec{
		OwnerID:    v.OwnerID,
		Kind:       "sandbox.migrate",
		TargetID:   vmIdentifier(v),
		TargetName: v.Name,
		Actor:      actor,
		Request: map[string]interface{}{
			"target_worker_id": req.TargetWorkerID,
			"target_pool_id":   req.TargetPoolID,
			"mode":             string(mode),
			"force":            req.Force,
		},
	})
	if opErr != nil {
		release()
		httpError(w, "could not record operation: "+opErr.Error(), http.StatusInternalServerError)
		return
	}
	migrated, err, disconnected := runDetached(r, func(bgCtx context.Context) (*db.VM, error) {
		defer release()
		s.startOperation(bgCtx, op)
		m, mErr := s.migrateSingleVMInternal(bgCtx, v, req, true)
		s.finishOperation(bgCtx, op, m, mErr)
		if mErr == nil && m != nil {
			s.recordEvent("sandbox.migrated", actor, m.Name, "delivered", 100, map[string]interface{}{
				"vm_id":     m.ID,
				"worker_id": m.WorkerID,
				"pool_id":   m.PoolID,
				"mode":      string(mode),
			})
			s.broadcastClusterUpdate()
		}
		return m, mErr
	})
	if disconnected {
		return
	}
	w.Header().Set("X-Compute-Operation-ID", op.ID)
	if err != nil {
		writeMigrationError(w, r, err)
		return
	}
	s.encodeVM(w, migrated)
}

func writeMigrationError(w http.ResponseWriter, r *http.Request, err error) {
	if writeResourceLimitError(w, r, err) {
		return
	}
	var conflictErr *migrationConflictError
	if errors.As(err, &conflictErr) {
		httpError(w, conflictErr.Error(), http.StatusConflict)
		return
	}
	if strings.Contains(err.Error(), "not found") {
		httpError(w, err.Error(), http.StatusNotFound)
		return
	}
	if strings.Contains(err.Error(), "already on") || strings.Contains(err.Error(), "invalid") || strings.Contains(err.Error(), "not ready") || strings.Contains(err.Error(), "must differ") || strings.Contains(err.Error(), "no workers available") || strings.Contains(err.Error(), "no ready workers") {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	httpError(w, err.Error(), http.StatusInternalServerError)
}

type migrationConflictError struct {
	msg string
}

func (e *migrationConflictError) Error() string { return e.msg }

func normalizeMigrationMode(mode api.MigrationMode, force bool) (api.MigrationMode, error) {
	raw := strings.ToLower(strings.TrimSpace(string(mode)))
	switch raw {
	case "":
		if force {
			return api.MigrationModeForce, nil
		}
		return api.MigrationModeDeferred, nil
	case "deferred", "graceful", "when_stopped", "on_stop", "paused_only":
		if force {
			return api.MigrationModeForce, nil
		}
		return api.MigrationModeDeferred, nil
	case "force", "immediate", "pause_resume":
		return api.MigrationModeForce, nil
	default:
		return "", fmt.Errorf("invalid migration mode %q (allowed: deferred, force)", mode)
	}
}

func isVMRunningForMigration(status db.VMStatus) bool {
	return status.IsActiveRunning() || status == db.StatusBooting || status == db.StatusQueued
}

func effectiveVMWorkerID(v *db.VM) string {
	if v == nil || strings.TrimSpace(v.WorkerID) == "" {
		return "nod_host_local"
	}
	return v.WorkerID
}

func vmMigrationKey(v *db.VM) string {
	if v == nil {
		return ""
	}
	if v.InternalID != "" {
		return v.InternalID
	}
	return v.ID
}

type vmMigrationState struct {
	committed atomic.Bool
	done      chan struct{}
}

func (s *Server) isVMMigrating(v *db.VM) bool {
	key := vmMigrationKey(v)
	if key == "" {
		return false
	}
	_, ok := s.migratingVMs.Load(key)
	return ok
}

func (s *Server) acquireVMMigrationLock(v *db.VM) (func(), bool) {
	key := vmMigrationKey(v)
	if key == "" {
		return func() {}, true
	}
	st := &vmMigrationState{done: make(chan struct{})}
	if _, loaded := s.migratingVMs.LoadOrStore(key, st); loaded {
		return nil, false
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			s.migratingVMs.Delete(key)
			close(st.done)
		})
	}, true
}

func (s *Server) markVMMigrationCommitted(v *db.VM) {
	key := vmMigrationKey(v)
	if key == "" {
		return
	}
	if raw, ok := s.migratingVMs.Load(key); ok {
		if st, ok := raw.(*vmMigrationState); ok && st != nil {
			st.committed.Store(true)
		}
	}
}

func (s *Server) rejectIfVMMigrating(w http.ResponseWriter, r *http.Request, vp **db.VM) bool {
	if vp == nil || *vp == nil {
		return false
	}
	key := vmMigrationKey(*vp)
	if key == "" {
		return false
	}
	raw, ok := s.migratingVMs.Load(key)
	if !ok {
		return false
	}
	st, ok := raw.(*vmMigrationState)
	if !ok || st == nil || !st.committed.Load() {
		httpError(w, "sandbox is currently migrating", http.StatusConflict)
		return true
	}
	waitCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-st.done:
	case <-waitCtx.Done():
		httpError(w, "sandbox is currently migrating", http.StatusConflict)
		return true
	}
	if s.isVMMigrating(*vp) {
		httpError(w, "sandbox is currently migrating", http.StatusConflict)
		return true
	}
	if fresh, err := s.getVMRecord(r.Context(), vmIdentifier(*vp)); err == nil && fresh != nil {
		*vp = fresh
	}
	return false
}

func (s *Server) selectMigrationTarget(ctx context.Context, v *db.VM, targetWorkerID, targetPoolID string) (*db.WorkerNode, string, db.ClusterSchedulingPolicy, error) {
	if v == nil {
		return nil, "", db.DefaultSchedulingPolicy(), fmt.Errorf("vm not found")
	}
	sourceWorkerID := effectiveVMWorkerID(v)
	targetWorkerID = strings.TrimSpace(targetWorkerID)
	targetPoolID = strings.TrimSpace(targetPoolID)
	if targetWorkerID != "" && targetWorkerID == sourceWorkerID {
		return nil, sourceWorkerID, db.DefaultSchedulingPolicy(), fmt.Errorf("sandbox %s is already on worker %s", v.Name, sourceWorkerID)
	}

	workers, localNode, policy, err := s.buildPlacementNodes(ctx)
	if err != nil {
		return nil, sourceWorkerID, policy, err
	}
	var filteredWorkers []*db.WorkerNode
	for _, n := range workers {
		if n.ID == sourceWorkerID {
			continue
		}
		filteredWorkers = append(filteredWorkers, n)
	}
	var filteredLocal *db.WorkerNode
	if localNode != nil && localNode.ID != sourceWorkerID {
		filteredLocal = localNode
	}

	targetNode, err := scheduler.SelectNodeForSandbox(ctx, filteredWorkers, filteredLocal, scheduler.SandboxPlacementRequest{
		WorkerID: targetWorkerID,
		PoolID:   targetPoolID,
		VCPUs:    v.VCPUs,
		MemoryMB: v.MemoryMB,
		DiskMB:   v.DiskMB,
	}, policy)
	if err != nil {
		return nil, sourceWorkerID, policy, err
	}
	if (sourceWorkerID == "nod_host_local" || targetNode.ID == "nod_host_local") && !s.hasLocalRuntime() {
		return nil, sourceWorkerID, policy, s.errLocalRuntimeUnavailable()
	}
	return targetNode, sourceWorkerID, policy, nil
}

func (s *Server) scheduleDeferredMigration(ctx context.Context, v *db.VM, targetWorkerID, targetPoolID, actor string) (*db.VM, error) {
	if s.isVMMigrating(v) {
		return nil, &migrationConflictError{msg: fmt.Sprintf("sandbox %s is currently migrating", v.Name)}
	}
	release, ok := s.acquireVMMigrationLock(v)
	if !ok {
		return nil, &migrationConflictError{msg: fmt.Sprintf("sandbox %s is currently migrating", v.Name)}
	}
	defer release()

	if fresh, err := s.getVMRecord(ctx, vmIdentifier(v)); err == nil && fresh != nil {
		v = fresh
	}
	if _, _, _, err := s.selectMigrationTarget(ctx, v, targetWorkerID, targetPoolID); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	v.PendingMigrationWorkerID = strings.TrimSpace(targetWorkerID)
	v.PendingMigrationPoolID = strings.TrimSpace(targetPoolID)
	v.PendingMigrationRequestedAt = &now
	v.UpdatedAt = now
	if err := s.saveVMRecord(ctx, v); err != nil {
		return nil, err
	}
	s.clearPendingMigrationRetry(v)
	s.recordEvent("sandbox.migration_scheduled", actor, v.Name, "delivered", 100, map[string]interface{}{
		"vm_id":            v.ID,
		"target_worker_id": v.PendingMigrationWorkerID,
		"target_pool_id":   v.PendingMigrationPoolID,
		"mode":             string(api.MigrationModeDeferred),
	})
	return v, nil
}

func (s *Server) migrateSingleVM(ctx context.Context, v *db.VM, req api.MigrateVMRequest) (*db.VM, error) {
	return s.migrateSingleVMInternal(ctx, v, req, false)
}

func (s *Server) migrateSingleVMInternal(ctx context.Context, v *db.VM, req api.MigrateVMRequest, alreadyLocked bool) (*db.VM, error) {
	if v == nil {
		return nil, fmt.Errorf("vm not found")
	}
	if !alreadyLocked {
		release, ok := s.acquireVMMigrationLock(v)
		if !ok {
			return nil, &migrationConflictError{msg: fmt.Sprintf("sandbox %s is already migrating", v.Name)}
		}
		defer release()
	}

	if fresh, err := s.getVMRecord(ctx, vmIdentifier(v)); err == nil && fresh != nil {
		v = fresh
	}

	mode, err := normalizeMigrationMode(req.Mode, req.Force)
	if err != nil {
		return nil, err
	}

	if isVMRunningForMigration(v.Status) && mode != api.MigrationModeForce {
		return nil, &migrationConflictError{msg: fmt.Sprintf("sandbox %s is currently running; deferred migration applies once stopped or paused, or pass mode=force", v.Name)}
	}

	targetNode, sourceWorkerID, _, err := s.selectMigrationTarget(ctx, v, req.TargetWorkerID, req.TargetPoolID)
	if err != nil {
		return nil, err
	}

	vmKey := s.remoteVMTargetID(v)
	cleanupTargetOnErr := func(prevSnapshot *db.VM) {
		if targetNode.ID == "nod_host_local" {
			_ = s.vmMgr.CleanupLocalVMFiles(context.Background(), vmKey)
			if prevSnapshot != nil {
				cp := *prevSnapshot
				_ = s.saveVMRecord(context.Background(), &cp)
			}
		} else if s.workers != nil {
			_ = s.workers.CallRPC(context.Background(), targetNode.ID, "vm.delete", api.WorkerVMIDRequest{VMID: vmKey, Force: true}, nil)
		}
	}

	if v.Status.IsActiveRunning() {
		return s.migrateRunningVMForce(ctx, v, sourceWorkerID, targetNode, req.TargetPoolID, vmKey, cleanupTargetOnErr)
	}

	return s.migrateQuiescentVM(ctx, v, sourceWorkerID, targetNode, req.TargetPoolID, vmKey, cleanupTargetOnErr)
}

type artifactChunkKey struct {
	kind   string
	offset int64
}

type chunkTransferTask struct {
	kind      string
	offset    int64
	length    int
	totalSize int64
	isDelta   bool
}

func (s *Server) scanArtifactMap(ctx context.Context, sourceWorkerID, vmKey, kind string, includeHashes bool) (*api.WorkerVMArtifactMapResponse, error) {
	if sourceWorkerID == "nod_host_local" {
		m, err := s.vmMgr.ScanVMArtifactMap(ctx, vmKey, kind, migrationChunkBytes, includeHashes)
		if err != nil {
			if kind != "disk" && os.IsNotExist(err) {
				return nil, os.ErrNotExist
			}
			return nil, err
		}
		return m, nil
	}
	var m api.WorkerVMArtifactMapResponse
	err := s.workers.CallRPC(ctx, sourceWorkerID, "vm.artifact_map", api.WorkerVMArtifactMapRequest{
		VMID:          vmKey,
		Kind:          kind,
		ChunkSize:     migrationChunkBytes,
		IncludeHashes: includeHashes,
	}, &m)
	if err == nil {
		return &m, nil
	}
	if kind != "disk" && strings.Contains(strings.ToLower(err.Error()), "no such file") {
		return nil, os.ErrNotExist
	}
	if strings.Contains(strings.ToLower(err.Error()), "unsupported rpc method") {
		return s.sequentialArtifactMapFallback(ctx, sourceWorkerID, vmKey, kind)
	}
	return nil, err
}

func (s *Server) sequentialArtifactMapFallback(ctx context.Context, sourceWorkerID, vmKey, kind string) (*api.WorkerVMArtifactMapResponse, error) {
	out := &api.WorkerVMArtifactMapResponse{
		ChunkSize: migrationChunkBytes,
		Chunks:    []api.MigrationChunkSpec{},
	}
	var offset int64
	for {
		c, err := s.exportArtifactChunk(ctx, sourceWorkerID, vmKey, kind, offset, migrationChunkBytes)
		if err != nil {
			if kind != "disk" && (os.IsNotExist(err) || strings.Contains(strings.ToLower(err.Error()), "no such file")) {
				return nil, os.ErrNotExist
			}
			return nil, err
		}
		out.TotalSize = c.TotalSize
		if c.Data != "" && c.RawLength > 0 {
			out.Chunks = append(out.Chunks, api.MigrationChunkSpec{
				Offset: c.Offset,
				Length: c.RawLength,
				SHA256: c.SHA256,
			})
		}
		if c.EOF || c.RawLength <= 0 {
			break
		}
		offset += int64(c.RawLength)
	}
	return out, nil
}

func (s *Server) exportArtifactChunk(ctx context.Context, sourceWorkerID, vmKey, kind string, offset int64, length int) (*api.WorkerVMExportDiskResponse, error) {
	if sourceWorkerID == "nod_host_local" {
		return s.vmMgr.ExportVMArtifactChunk(ctx, vmKey, kind, offset, length)
	}
	var c api.WorkerVMExportDiskResponse
	if err := s.workers.CallRPC(ctx, sourceWorkerID, "vm.export_disk", api.WorkerVMExportDiskRequest{
		VMID:   vmKey,
		Kind:   kind,
		Offset: offset,
		Length: length,
	}, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Server) importArtifactChunk(ctx context.Context, targetWorkerID string, req api.WorkerVMImportDiskRequest) (*db.VM, error) {
	if targetWorkerID == "nod_host_local" {
		return s.vmMgr.ImportVMArtifactChunk(ctx, req)
	}
	var res db.VM
	if err := s.workers.CallRPC(ctx, targetWorkerID, "vm.import_disk", req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (s *Server) initTargetArtifact(ctx context.Context, targetWorkerID, vmKey, kind string, totalSize int64, vmMetaJSON []byte) error {
	req := api.WorkerVMImportDiskRequest{
		VMID:      vmKey,
		Kind:      kind,
		Offset:    0,
		TotalSize: totalSize,
		Init:      true,
	}
	if kind == "disk" && len(vmMetaJSON) > 0 {
		req.VM = vmMetaJSON
	}
	_, err := s.importArtifactChunk(ctx, targetWorkerID, req)
	return err
}

func (s *Server) transferChunksPipelined(
	parentCtx context.Context,
	sourceWorkerID, targetWorkerID, vmKey string,
	tasks []chunkTransferTask,
) (map[artifactChunkKey]string, map[artifactChunkKey]int, error) {
	hashes := make(map[artifactChunkKey]string, len(tasks))
	lengths := make(map[artifactChunkKey]int, len(tasks))
	if len(tasks) == 0 {
		return hashes, lengths, nil
	}

	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	var errOnce sync.Once
	var firstErr error
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	taskCh := make(chan chunkTransferTask, len(tasks))
	for _, t := range tasks {
		taskCh <- t
	}
	close(taskCh)

	type exportedChunk struct {
		task chunkTransferTask
		resp *api.WorkerVMExportDiskResponse
	}
	exportCh := make(chan exportedChunk, migrationChunkConcurrency*2)

	nWorkers := migrationChunkConcurrency
	if len(tasks) < nWorkers {
		nWorkers = len(tasks)
	}

	var mu sync.Mutex
	var expWG sync.WaitGroup
	for i := 0; i < nWorkers; i++ {
		expWG.Add(1)
		go func() {
			defer expWG.Done()
			for t := range taskCh {
				if ctx.Err() != nil {
					return
				}
				resp, err := s.exportArtifactChunk(ctx, sourceWorkerID, vmKey, t.kind, t.offset, t.length)
				if err != nil {
					recordErr(fmt.Errorf("export %s chunk at %d from %s: %w", t.kind, t.offset, sourceWorkerID, err))
					return
				}
				if resp.Data != "" {
					key := artifactChunkKey{kind: t.kind, offset: resp.Offset}
					mu.Lock()
					if resp.SHA256 != "" {
						hashes[key] = resp.SHA256
					}
					lengths[key] = resp.RawLength
					mu.Unlock()
				} else if !t.isDelta {
					continue
				}
				select {
				case exportCh <- exportedChunk{task: t, resp: resp}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	go func() {
		expWG.Wait()
		close(exportCh)
	}()

	var impWG sync.WaitGroup
	for i := 0; i < nWorkers; i++ {
		impWG.Add(1)
		go func() {
			defer impWG.Done()
			for item := range exportCh {
				if ctx.Err() != nil {
					return
				}
				impReq := api.WorkerVMImportDiskRequest{
					VMID:       vmKey,
					Kind:       item.task.kind,
					Offset:     item.resp.Offset,
					TotalSize:  item.task.totalSize,
					Data:       item.resp.Data,
					Gzipped:    item.resp.Gzipped,
					NoTruncate: true,
					RawLength:  item.resp.RawLength,
				}
				if item.resp.Data == "" {
					impReq.WriteZero = true
					if impReq.RawLength <= 0 {
						impReq.RawLength = item.task.length
					}
				}
				if _, err := s.importArtifactChunk(ctx, targetWorkerID, impReq); err != nil {
					recordErr(fmt.Errorf("import %s chunk at %d to %s: %w", item.task.kind, item.resp.Offset, targetWorkerID, err))
					return
				}
			}
		}()
	}
	impWG.Wait()

	if firstErr != nil {
		return nil, nil, firstErr
	}
	return hashes, lengths, nil
}

func (s *Server) cleanupSourceAfterMigration(ctx context.Context, sourceWorkerID, vmKey string) {
	if sourceWorkerID == "nod_host_local" {
		if err := s.vmMgr.CleanupLocalVMFiles(ctx, vmKey); err != nil {
			log.Printf("[migration] warning: local cleanup for %s failed: %v", vmKey, err)
		}
		return
	}
	if s.workers != nil {
		if err := s.workers.CallRPC(ctx, sourceWorkerID, "vm.delete", api.WorkerVMIDRequest{VMID: vmKey, Force: true}, nil); err != nil {
			log.Printf("[migration] warning: source worker %s cleanup for %s failed: %v", sourceWorkerID, vmKey, err)
		}
	}
}

func (s *Server) applyTargetMigrationFields(v, targetVM *db.VM, targetNode *db.WorkerNode, requestedPoolID string, desiredRunning bool) {
	v.WorkerID = targetNode.ID
	if requestedPoolID != "" {
		v.PoolID = requestedPoolID
	} else if targetNode.PoolID != "" {
		v.PoolID = targetNode.PoolID
	}
	if targetVM != nil {
		v.IPAddress = targetVM.IPAddress
		v.PublicIP = targetVM.PublicIP
		v.PublicIPEnabled = targetVM.PublicIPEnabled
		v.MACAddress = targetVM.MACAddress
		v.TAPDevice = targetVM.TAPDevice
		v.DiskPath = targetVM.DiskPath
		v.KernelPath = targetVM.KernelPath
		v.RootfsPath = targetVM.RootfsPath
		v.SSHKeyPath = targetVM.SSHKeyPath
		v.SnapshotPath = targetVM.SnapshotPath
		v.MemFilePath = targetVM.MemFilePath
		v.Status = targetVM.Status
		v.PID = targetVM.PID
		v.SocketPath = targetVM.SocketPath
	}
	v.DesiredRunning = desiredRunning
	v.ClearPendingMigration()
	v.UpdatedAt = time.Now().UTC()
}

func (s *Server) migrateRunningVMForce(
	ctx context.Context,
	v *db.VM,
	sourceWorkerID string,
	targetNode *db.WorkerNode,
	requestedPoolID string,
	vmKey string,
	cleanupTargetOnErr func(prevSnapshot *db.VM),
) (*db.VM, error) {
	initialMetaJSON, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}

	// Phase 1 (live, zero downtime): pre-copy disk image to target and verify target disk capacity before pausing.
	phase1DiskMap, err := s.scanArtifactMap(ctx, sourceWorkerID, vmKey, "disk", false)
	if err != nil {
		return nil, fmt.Errorf("scan live source disk on %s: %w", sourceWorkerID, err)
	}
	if err := s.initTargetArtifact(ctx, targetNode.ID, vmKey, "disk", phase1DiskMap.TotalSize, initialMetaJSON); err != nil {
		cleanupTargetOnErr(nil)
		return nil, fmt.Errorf("prepare target disk on %s: %w", targetNode.ID, err)
	}
	phase1Tasks := make([]chunkTransferTask, 0, len(phase1DiskMap.Chunks))
	for _, c := range phase1DiskMap.Chunks {
		phase1Tasks = append(phase1Tasks, chunkTransferTask{
			kind:      "disk",
			offset:    c.Offset,
			length:    c.Length,
			totalSize: phase1DiskMap.TotalSize,
		})
	}
	phase1Hashes, phase1Lengths, err := s.transferChunksPipelined(ctx, sourceWorkerID, targetNode.ID, vmKey, phase1Tasks)
	if err != nil {
		cleanupTargetOnErr(nil)
		return nil, err
	}

	// Phase 2 (pause source -> transfer disk delta + snapshot + mem -> resume target).
	if sourceWorkerID == "nod_host_local" {
		if err := s.vmMgr.SaveState(ctx, vmIdentifier(v)); err != nil {
			cleanupTargetOnErr(nil)
			return nil, fmt.Errorf("pause local source vm before migration: %w", err)
		}
		if refreshed, gerr := s.vmMgr.GetVM(ctx, vmIdentifier(v)); gerr == nil && refreshed != nil {
			v = refreshed
		}
	} else {
		updated, err := s.callRemoteVMLifecycle(ctx, v, "vm.save_state")
		if err != nil {
			cleanupTargetOnErr(nil)
			return nil, fmt.Errorf("pause remote source vm on %s before migration: %w", sourceWorkerID, err)
		}
		v = updated
	}

	prevPausedVM := *v
	resumeSourceOnErr := func() {
		bgCtx, bgCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer bgCancel()
		if sourceWorkerID == "nod_host_local" {
			if rerr := s.vmMgr.ResumeVM(bgCtx, vmIdentifier(&prevPausedVM)); rerr != nil {
				log.Printf("[migration] warning: rollback resume local source vm %s failed: %v", vmKey, rerr)
			}
		} else {
			srcCopy := prevPausedVM
			if _, rerr := s.callRemoteVMLifecycle(bgCtx, &srcCopy, "vm.resume"); rerr != nil {
				log.Printf("[migration] warning: rollback resume remote source vm %s on %s failed: %v", vmKey, sourceWorkerID, rerr)
			}
		}
	}

	pausedMetaJSON, err := json.Marshal(v)
	if err != nil {
		cleanupTargetOnErr(&prevPausedVM)
		resumeSourceOnErr()
		return nil, err
	}

	phase2DiskMap, err := s.scanArtifactMap(ctx, sourceWorkerID, vmKey, "disk", true)
	if err != nil {
		cleanupTargetOnErr(&prevPausedVM)
		resumeSourceOnErr()
		return nil, fmt.Errorf("scan quiescent source disk on %s: %w", sourceWorkerID, err)
	}
	if phase2DiskMap.TotalSize != phase1DiskMap.TotalSize {
		if _, rerr := s.importArtifactChunk(ctx, targetNode.ID, api.WorkerVMImportDiskRequest{
			VMID:       vmKey,
			Kind:       "disk",
			TotalSize:  phase2DiskMap.TotalSize,
			NoTruncate: true,
			Resize:     true,
		}); rerr != nil {
			cleanupTargetOnErr(&prevPausedVM)
			resumeSourceOnErr()
			return nil, fmt.Errorf("resize target disk on %s: %w", targetNode.ID, rerr)
		}
	}

	var phase2Tasks []chunkTransferTask
	seenPhase2 := make(map[int64]bool, len(phase2DiskMap.Chunks))
	for _, c := range phase2DiskMap.Chunks {
		seenPhase2[c.Offset] = true
		oldHash, existed := phase1Hashes[artifactChunkKey{kind: "disk", offset: c.Offset}]
		if !existed || oldHash == "" || c.SHA256 == "" || oldHash != c.SHA256 {
			phase2Tasks = append(phase2Tasks, chunkTransferTask{
				kind:      "disk",
				offset:    c.Offset,
				length:    c.Length,
				totalSize: phase2DiskMap.TotalSize,
				isDelta:   true,
			})
		}
	}

	// Zero any chunks that existed in Phase 1 and became all-zero before Phase 2.
	for key, oldLen := range phase1Lengths {
		if key.kind != "disk" || seenPhase2[key.offset] {
			continue
		}
		if _, zerr := s.importArtifactChunk(ctx, targetNode.ID, api.WorkerVMImportDiskRequest{
			VMID:       vmKey,
			Kind:       "disk",
			Offset:     key.offset,
			TotalSize:  phase2DiskMap.TotalSize,
			NoTruncate: true,
			WriteZero:  true,
			RawLength:  oldLen,
		}); zerr != nil {
			cleanupTargetOnErr(&prevPausedVM)
			resumeSourceOnErr()
			return nil, fmt.Errorf("zero reclaimed disk chunk at %d on %s: %w", key.offset, targetNode.ID, zerr)
		}
	}

	for _, kind := range []string{"snapshot", "mem"} {
		artMap, mapErr := s.scanArtifactMap(ctx, sourceWorkerID, vmKey, kind, false)
		if mapErr != nil {
			if os.IsNotExist(mapErr) {
				continue
			}
			cleanupTargetOnErr(&prevPausedVM)
			resumeSourceOnErr()
			return nil, fmt.Errorf("scan source %s on %s: %w", kind, sourceWorkerID, mapErr)
		}
		if initErr := s.initTargetArtifact(ctx, targetNode.ID, vmKey, kind, artMap.TotalSize, nil); initErr != nil {
			cleanupTargetOnErr(&prevPausedVM)
			resumeSourceOnErr()
			return nil, fmt.Errorf("init target %s on %s: %w", kind, targetNode.ID, initErr)
		}
		for _, c := range artMap.Chunks {
			phase2Tasks = append(phase2Tasks, chunkTransferTask{
				kind:      kind,
				offset:    c.Offset,
				length:    c.Length,
				totalSize: artMap.TotalSize,
			})
		}
	}

	if _, _, err := s.transferChunksPipelined(ctx, sourceWorkerID, targetNode.ID, vmKey, phase2Tasks); err != nil {
		cleanupTargetOnErr(&prevPausedVM)
		resumeSourceOnErr()
		return nil, err
	}

	if _, err := s.importArtifactChunk(ctx, targetNode.ID, api.WorkerVMImportDiskRequest{
		VMID:       vmKey,
		Kind:       "disk",
		NoTruncate: true,
		Finalize:   true,
		VM:         pausedMetaJSON,
	}); err != nil {
		cleanupTargetOnErr(&prevPausedVM)
		resumeSourceOnErr()
		return nil, fmt.Errorf("finalize target import on %s: %w", targetNode.ID, err)
	}

	// Resume on target BEFORE deleting source so rollback can restore exact guest state on source.
	var resumedTarget *db.VM
	if targetNode.ID == "nod_host_local" {
		if err := s.vmMgr.ResumeVM(ctx, vmKey); err != nil {
			cleanupTargetOnErr(&prevPausedVM)
			resumeSourceOnErr()
			return nil, fmt.Errorf("resume migrated vm on local node: %w", err)
		}
		resumedTarget, _ = s.vmMgr.GetVM(ctx, vmKey)
	} else {
		var remote db.VM
		if err := s.workers.CallRPC(ctx, targetNode.ID, "vm.resume", api.WorkerVMIDRequest{VMID: vmKey}, &remote); err != nil {
			cleanupTargetOnErr(&prevPausedVM)
			resumeSourceOnErr()
			return nil, fmt.Errorf("resume migrated vm on worker %s: %w", targetNode.ID, err)
		}
		resumedTarget = &remote
	}

	// Phase 3: Commit authoritative control-plane DB record, re-apply serve routes, then delete source.
	s.applyTargetMigrationFields(v, resumedTarget, targetNode, requestedPoolID, true)
	if err := s.saveVMRecord(ctx, v); err != nil {
		*v = prevPausedVM
		cleanupTargetOnErr(&prevPausedVM)
		resumeSourceOnErr()
		return nil, err
	}
	s.markVMMigrationCommitted(v)
	if v.Status == db.StatusRunning {
		s.applyPortForwardsForVM(ctx, v)
	}
	s.cleanupSourceAfterMigration(ctx, sourceWorkerID, vmKey)
	return v, nil
}

func (s *Server) migrateQuiescentVM(
	ctx context.Context,
	v *db.VM,
	sourceWorkerID string,
	targetNode *db.WorkerNode,
	requestedPoolID string,
	vmKey string,
	cleanupTargetOnErr func(prevSnapshot *db.VM),
) (*db.VM, error) {
	prevVM := *v
	vmMetaJSON, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}

	kinds := []string{"disk"}
	if v.Status == db.StatusPaused {
		kinds = append(kinds, "snapshot", "mem")
	}

	var tasks []chunkTransferTask
	for _, kind := range kinds {
		artMap, mapErr := s.scanArtifactMap(ctx, sourceWorkerID, vmKey, kind, false)
		if mapErr != nil {
			if kind != "disk" && os.IsNotExist(mapErr) {
				continue
			}
			cleanupTargetOnErr(&prevVM)
			return nil, fmt.Errorf("scan source %s on %s: %w", kind, sourceWorkerID, mapErr)
		}
		var meta []byte
		if kind == "disk" {
			meta = vmMetaJSON
		}
		if initErr := s.initTargetArtifact(ctx, targetNode.ID, vmKey, kind, artMap.TotalSize, meta); initErr != nil {
			cleanupTargetOnErr(&prevVM)
			return nil, fmt.Errorf("prepare target %s on %s: %w", kind, targetNode.ID, initErr)
		}
		for _, c := range artMap.Chunks {
			tasks = append(tasks, chunkTransferTask{
				kind:      kind,
				offset:    c.Offset,
				length:    c.Length,
				totalSize: artMap.TotalSize,
			})
		}
	}

	if _, _, err := s.transferChunksPipelined(ctx, sourceWorkerID, targetNode.ID, vmKey, tasks); err != nil {
		cleanupTargetOnErr(&prevVM)
		return nil, err
	}

	importedVM, err := s.importArtifactChunk(ctx, targetNode.ID, api.WorkerVMImportDiskRequest{
		VMID:       vmKey,
		Kind:       "disk",
		NoTruncate: true,
		Finalize:   true,
		VM:         vmMetaJSON,
	})
	if err != nil {
		cleanupTargetOnErr(&prevVM)
		return nil, fmt.Errorf("finalize import on %s: %w", targetNode.ID, err)
	}

	s.applyTargetMigrationFields(v, importedVM, targetNode, requestedPoolID, false)
	if err := s.saveVMRecord(ctx, v); err != nil {
		*v = prevVM
		cleanupTargetOnErr(&prevVM)
		return nil, err
	}
	s.markVMMigrationCommitted(v)

	s.cleanupSourceAfterMigration(ctx, sourceWorkerID, vmKey)
	return v, nil
}

func (s *Server) clearPendingMigrationRetry(v *db.VM) {
	key := vmMigrationKey(v)
	if key == "" {
		return
	}
	s.pendingMigRetryMu.Lock()
	if s.pendingMigNextTry != nil {
		delete(s.pendingMigNextTry, key)
	}
	s.pendingMigRetryMu.Unlock()
}

func (s *Server) allowPendingMigrationAttempt(v *db.VM) bool {
	key := vmMigrationKey(v)
	if key == "" {
		return true
	}
	s.pendingMigRetryMu.Lock()
	defer s.pendingMigRetryMu.Unlock()
	if s.pendingMigNextTry == nil {
		return true
	}
	nextTry, ok := s.pendingMigNextTry[key]
	if !ok {
		return true
	}
	return !time.Now().Before(nextTry)
}

func (s *Server) recordPendingMigrationFailure(v *db.VM) {
	key := vmMigrationKey(v)
	if key == "" {
		return
	}
	s.pendingMigRetryMu.Lock()
	if s.pendingMigNextTry == nil {
		s.pendingMigNextTry = make(map[string]time.Time)
	}
	s.pendingMigNextTry[key] = time.Now().Add(pendingMigrationRetryWait)
	s.pendingMigRetryMu.Unlock()
}

// maybeTriggerPendingMigration immediately runs a deferred migration in the background
// once a VM reaches paused or stopped state.
func (s *Server) maybeTriggerPendingMigration(v *db.VM) {
	if v == nil || !v.HasPendingMigration() {
		return
	}
	if v.Status != db.StatusPaused && v.Status != db.StatusStopped {
		return
	}
	if !s.allowPendingMigrationAttempt(v) {
		return
	}
	release, ok := s.acquireVMMigrationLock(v)
	if !ok {
		return
	}
	vmCopy := *v
	go func() {
		defer release()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()

		cur, err := s.getVMRecord(ctx, vmIdentifier(&vmCopy))
		if err != nil || cur == nil || !cur.HasPendingMigration() {
			return
		}
		if cur.Status != db.StatusPaused && cur.Status != db.StatusStopped {
			return
		}
		sourceWorkerID := effectiveVMWorkerID(cur)
		if cur.PendingMigrationWorkerID != "" && cur.PendingMigrationWorkerID == sourceWorkerID {
			cur.ClearPendingMigration()
			cur.UpdatedAt = time.Now().UTC()
			_ = s.saveVMRecord(ctx, cur)
			s.clearPendingMigrationRetry(cur)
			s.broadcastClusterUpdate()
			return
		}

		req := api.MigrateVMRequest{
			TargetWorkerID: cur.PendingMigrationWorkerID,
			TargetPoolID:   cur.PendingMigrationPoolID,
			Mode:           api.MigrationModeDeferred,
		}
		migrated, migErr := s.migrateSingleVMInternal(ctx, cur, req, true)
		if migErr != nil {
			s.recordPendingMigrationFailure(cur)
			log.Printf("[migration] deferred migration failed for %s (%s): %v", cur.Name, cur.ID, migErr)
			s.recordEvent("sandbox.migration_deferred_retry", "system", cur.Name, "failed", 100, map[string]interface{}{
				"vm_id": cur.ID,
				"error": migErr.Error(),
			})
			return
		}
		s.clearPendingMigrationRetry(cur)
		release()
		if migrated != nil {
			s.recordEvent("sandbox.migrated", "system", migrated.Name, "delivered", 100, map[string]interface{}{
				"vm_id":     migrated.ID,
				"worker_id": migrated.WorkerID,
				"pool_id":   migrated.PoolID,
				"deferred":  true,
			})
			s.broadcastClusterUpdate()
		}
	}()
}

// StartPendingMigrationMonitor periodically sweeps VMs with pending deferred migrations
// so guest-initiated shutdowns, idle SSD hibernations, or transient target recoveries execute automatically.
func (s *Server) StartPendingMigrationMonitor(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.sweepPendingMigrations(ctx)
			}
		}
	}()
}

func (s *Server) sweepPendingMigrations(ctx context.Context) {
	st := s.getStore()
	if st == nil {
		return
	}
	vms, err := st.ListVMs(ctx)
	if err != nil {
		return
	}
	for _, v := range vms {
		if v == nil || !v.HasPendingMigration() {
			continue
		}
		if s.isVMMigrating(v) {
			continue
		}
		if isVMRunningForMigration(v.Status) && vm.IsRemoteVM(v) && s.workers != nil {
			// Check whether remote worker paused or stopped the VM autonomously (e.g. guest poweroff or idle hibernate).
			pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			var remote db.VM
			rpcErr := s.workers.CallRPC(pollCtx, v.WorkerID, "vm.status", api.WorkerVMIDRequest{VMID: s.remoteVMTargetID(v)}, &remote)
			cancel()
			if rpcErr == nil && (remote.Status == db.StatusPaused || remote.Status == db.StatusStopped) {
				if synced, serr := s.syncRemoteVMRecord(ctx, v, &remote); serr == nil && synced != nil {
					v = synced
					s.broadcastClusterUpdate()
				}
			}
		}
		if v.Status == db.StatusPaused || v.Status == db.StatusStopped {
			s.maybeTriggerPendingMigration(v)
		}
	}
}

// handleWorkerMigrate handles POST /api/v1/workers/:id/migrate.
func (s *Server) handleWorkerMigrate(w http.ResponseWriter, r *http.Request, workerID string) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	ctx := r.Context()
	node, err := st.GetWorkerNode(ctx, workerID)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if node == nil {
		httpError(w, "worker not found", http.StatusNotFound)
		return
	}

	var req api.MigrateWorkerRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	req.TargetWorkerID = strings.TrimSpace(req.TargetWorkerID)
	req.TargetPoolID = strings.TrimSpace(req.TargetPoolID)
	if req.TargetWorkerID != "" && req.TargetWorkerID == workerID {
		httpError(w, "target_worker_id must differ from source worker", http.StatusBadRequest)
		return
	}

	mode, err := normalizeMigrationMode(req.Mode, req.Force)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Mode = mode
	req.Force = mode == api.MigrationModeForce

	actor := getActor(r)
	if req.CordonSource && node.Status != "cordoned" {
		var rw *scheduler.Worker
		if s.workers != nil {
			rw, _ = s.workers.Get(workerID)
		}
		var saveErr error
		apply := func() {
			saveErr = st.UpdateWorkerNodeStatus(ctx, workerID, "cordoned")
			if saveErr == nil && rw != nil {
				rw.SetStatus("cordoned")
			}
		}
		if rw != nil {
			rw.WithStatusLock(apply)
		} else {
			apply()
		}
		if saveErr != nil {
			httpError(w, saveErr.Error(), http.StatusInternalServerError)
			return
		}
		s.recordEvent("worker.cordon", actor, workerID, "delivered", 15, map[string]string{"reason": "worker_migration"})
		s.broadcastClusterUpdate()
	}

	resp, err, disconnected := runDetached(r, func(bgCtx context.Context) (api.WorkerMigrationResponse, error) {
		allVMs, listErr := st.ListVMs(bgCtx)
		if listErr != nil {
			return api.WorkerMigrationResponse{}, listErr
		}
		var candidates []*db.VM
		for _, v := range allVMs {
			if v == nil {
				continue
			}
			if effectiveVMWorkerID(v) == workerID {
				candidates = append(candidates, v)
			}
		}

		out := api.WorkerMigrationResponse{
			SourceWorkerID: workerID,
			TargetWorkerID: req.TargetWorkerID,
			TargetPoolID:   req.TargetPoolID,
			Mode:           string(mode),
			MigratedVMIDs:  []string{},
			DeferredVMIDs:  []string{},
		}

		var immediateVMs []*db.VM
		for _, v := range candidates {
			if isVMRunningForMigration(v.Status) && mode == api.MigrationModeDeferred {
				if _, schedErr := s.scheduleDeferredMigration(bgCtx, v, req.TargetWorkerID, req.TargetPoolID, actor); schedErr != nil {
					out.SandboxesFailed++
					out.Errors = append(out.Errors, fmt.Sprintf("vm %s: %v", v.ID, schedErr))
				} else {
					out.SandboxesDeferred++
					out.DeferredVMIDs = append(out.DeferredVMIDs, v.ID)
				}
				continue
			}
			immediateVMs = append(immediateVMs, v)
		}

		if len(immediateVMs) > 0 {
			assignedTargets, planErr := s.planMigrationTargets(bgCtx, immediateVMs, req.TargetWorkerID, req.TargetPoolID)
			if planErr != nil {
				var rle *api.ResourceLimitError
				if errors.As(planErr, &rle) {
					return out, planErr
				}
				if strings.Contains(planErr.Error(), "not found") {
					return out, &httpStatusError{code: http.StatusNotFound, err: planErr}
				}
				return out, &httpStatusError{code: http.StatusBadRequest, err: planErr}
			}
			migratedIDs, errs := s.executeConcurrentVMMigrations(bgCtx, immediateVMs, assignedTargets, req.TargetPoolID, mode)
			out.SandboxesMigrated = len(migratedIDs)
			out.MigratedVMIDs = migratedIDs
			out.SandboxesFailed += len(errs)
			out.Errors = append(out.Errors, errs...)
		}

		s.recordEvent("worker.migrated", actor, workerID, "delivered", 100, out)
		s.broadcastClusterUpdate()
		return out, nil
	})
	if disconnected {
		return
	}
	if err != nil {
		writeDetachedError(w, r, err)
		return
	}
	json.NewEncoder(w).Encode(resp)
}

// handlePoolMigrate handles POST /api/v1/pools/:id/migrate.
func (s *Server) handlePoolMigrate(w http.ResponseWriter, r *http.Request, poolID string) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req api.MigratePoolRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	if req.TargetPoolID == "" && req.TargetWorkerID == "" {
		httpError(w, "target_pool_id or target_worker_id is required", http.StatusBadRequest)
		return
	}
	if req.TargetPoolID != "" && req.TargetPoolID == poolID {
		httpError(w, "target_pool_id must differ from source pool", http.StatusBadRequest)
		return
	}

	mode, err := normalizeMigrationMode(req.Mode, req.Force)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Mode = mode
	req.Force = mode == api.MigrationModeForce

	migrateWorkers := req.MigrateWorkers
	migrateSandboxes := req.MigrateSandboxes || !req.MigrateWorkers
	if migrateWorkers && req.TargetPoolID == "" {
		httpError(w, "target_pool_id is required when migrate_workers is true", http.StatusBadRequest)
		return
	}

	actor := getActor(r)
	resp, err, disconnected := runDetached(r, func(bgCtx context.Context) (api.PoolMigrationResponse, error) {
		st := s.getStore()
		allVMs, err := st.ListVMs(bgCtx)
		if err != nil {
			return api.PoolMigrationResponse{}, err
		}

		// Build worker->pool map before moving workers so VMs with empty PoolID resolve accurately.
		nodes, _ := st.ListWorkerNodes(bgCtx)
		workerPoolBefore := make(map[string]string, len(nodes))
		for _, n := range nodes {
			if n != nil {
				workerPoolBefore[n.ID] = n.PoolID
			}
		}

		var candidates []*db.VM
		for _, v := range allVMs {
			if v == nil {
				continue
			}
			effectivePool := v.PoolID
			if effectivePool == "" {
				effectivePool = workerPoolBefore[effectiveVMWorkerID(v)]
			}
			if effectivePool == poolID {
				candidates = append(candidates, v)
			}
		}

		out := api.PoolMigrationResponse{
			SourcePoolID:   poolID,
			TargetPoolID:   req.TargetPoolID,
			Mode:           string(mode),
			MovedWorkerIDs: []string{},
			MigratedVMIDs:  []string{},
			DeferredVMIDs:  []string{},
		}

		movedWorkerSet := make(map[string]bool)
		if migrateWorkers && req.TargetPoolID != "" {
			for _, n := range nodes {
				if n == nil || n.PoolID != poolID {
					continue
				}
				n.PoolID = req.TargetPoolID
				if err := st.SaveWorkerNode(bgCtx, n); err != nil {
					out.WorkersFailed++
					out.Errors = append(out.Errors, fmt.Sprintf("worker %s: %v", n.ID, err))
					continue
				}
				if s.workers != nil {
					if live, ok := s.workers.Get(n.ID); ok {
						live.SetPoolID(req.TargetPoolID)
					}
				}
				movedWorkerSet[n.ID] = true
				out.WorkersMoved++
				out.MovedWorkerIDs = append(out.MovedWorkerIDs, n.ID)
			}

			if !migrateSandboxes {
				for _, v := range allVMs {
					if v == nil {
						continue
					}
					wid := effectiveVMWorkerID(v)
					if movedWorkerSet[wid] && v.PoolID != req.TargetPoolID {
						v.PoolID = req.TargetPoolID
						v.UpdatedAt = time.Now().UTC()
						if serr := s.saveVMRecord(bgCtx, v); serr != nil {
							out.Errors = append(out.Errors, fmt.Sprintf("update pool_id for vm %s: %v", v.ID, serr))
						}
					}
				}
			}
		}

		if migrateSandboxes {
			var toMigrate []*db.VM
			for _, v := range candidates {
				wid := effectiveVMWorkerID(v)
				if movedWorkerSet[wid] && (req.TargetWorkerID == "" || req.TargetWorkerID == wid) {
					if v.PoolID != req.TargetPoolID {
						v.PoolID = req.TargetPoolID
						v.UpdatedAt = time.Now().UTC()
						if serr := s.saveVMRecord(bgCtx, v); serr != nil {
							out.SandboxesFailed++
							out.Errors = append(out.Errors, fmt.Sprintf("vm %s: %v", v.ID, serr))
						}
					}
					continue
				}
				toMigrate = append(toMigrate, v)
			}

			var immediateVMs []*db.VM
			for _, v := range toMigrate {
				if isVMRunningForMigration(v.Status) && mode == api.MigrationModeDeferred {
					if _, schedErr := s.scheduleDeferredMigration(bgCtx, v, req.TargetWorkerID, req.TargetPoolID, actor); schedErr != nil {
						out.SandboxesFailed++
						out.Errors = append(out.Errors, fmt.Sprintf("vm %s: %v", v.ID, schedErr))
					} else {
						out.SandboxesDeferred++
						out.DeferredVMIDs = append(out.DeferredVMIDs, v.ID)
					}
					continue
				}
				immediateVMs = append(immediateVMs, v)
			}

			if len(immediateVMs) > 0 {
				assignedTargets, planErr := s.planMigrationTargets(bgCtx, immediateVMs, req.TargetWorkerID, req.TargetPoolID)
				if planErr != nil {
					var rle *api.ResourceLimitError
					if errors.As(planErr, &rle) {
						return out, planErr
					}
					if strings.Contains(planErr.Error(), "not found") {
						return out, &httpStatusError{code: http.StatusNotFound, err: planErr}
					}
					return out, &httpStatusError{code: http.StatusBadRequest, err: planErr}
				}
				migratedIDs, errs := s.executeConcurrentVMMigrations(bgCtx, immediateVMs, assignedTargets, req.TargetPoolID, mode)
				out.SandboxesMigrated = len(migratedIDs)
				out.MigratedVMIDs = migratedIDs
				out.SandboxesFailed += len(errs)
				out.Errors = append(out.Errors, errs...)
			}
		}

		s.recordEvent("pool.migrated", actor, poolID, "delivered", 100, out)
		s.broadcastClusterUpdate()
		return out, nil
	})
	if disconnected {
		return
	}
	if err != nil {
		writeDetachedError(w, r, err)
		return
	}
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) planMigrationTargets(ctx context.Context, candidates []*db.VM, targetWorkerID, targetPoolID string) (map[string]string, error) {
	workers, localNode, policy, err := s.buildPlacementNodes(ctx)
	if err != nil {
		return nil, err
	}
	simWorkers := make([]*db.WorkerNode, 0, len(workers))
	for _, n := range workers {
		if n == nil {
			continue
		}
		cp := *n
		simWorkers = append(simWorkers, &cp)
	}
	var simLocal *db.WorkerNode
	if localNode != nil {
		cp := *localNode
		simLocal = &cp
	}

	assigned := make(map[string]string, len(candidates))
	for _, v := range candidates {
		sourceWorkerID := effectiveVMWorkerID(v)
		if targetWorkerID != "" && targetWorkerID == sourceWorkerID {
			return nil, fmt.Errorf("sandbox %s is already on worker %s", v.Name, sourceWorkerID)
		}
		var filteredWorkers []*db.WorkerNode
		for _, n := range simWorkers {
			if n.ID == sourceWorkerID {
				continue
			}
			filteredWorkers = append(filteredWorkers, n)
		}
		var filteredLocal *db.WorkerNode
		if simLocal != nil && simLocal.ID != sourceWorkerID {
			filteredLocal = simLocal
		}

		chosen, selErr := scheduler.SelectNodeForSandbox(ctx, filteredWorkers, filteredLocal, scheduler.SandboxPlacementRequest{
			WorkerID: targetWorkerID,
			PoolID:   targetPoolID,
			VCPUs:    v.VCPUs,
			MemoryMB: v.MemoryMB,
			DiskMB:   v.DiskMB,
		}, policy)
		if selErr != nil {
			return nil, selErr
		}
		if (sourceWorkerID == "nod_host_local" || chosen.ID == "nod_host_local") && !s.hasLocalRuntime() {
			return nil, s.errLocalRuntimeUnavailable()
		}

		assigned[vmIdentifier(v)] = chosen.ID

		chosen.UsedDiskMB += v.DiskMB
		if chosen.AvailableDiskMB > 0 {
			if chosen.AvailableDiskMB > v.DiskMB {
				chosen.AvailableDiskMB -= v.DiskMB
			} else {
				chosen.AvailableDiskMB = 0
			}
		}
		if v.Status != db.StatusPaused {
			chosen.UsedMemMB += v.MemoryMB
			if chosen.AvailableMemMB > 0 {
				if chosen.AvailableMemMB > v.MemoryMB {
					chosen.AvailableMemMB -= v.MemoryMB
				} else {
					chosen.AvailableMemMB = 0
				}
			}
		}
		if v.Status.IsActiveRunning() || v.Status == db.StatusQueued {
			chosen.RunningVMs++
			chosen.UsedVCPUs += v.VCPUs
		}
	}
	return assigned, nil
}

func (s *Server) executeConcurrentVMMigrations(
	ctx context.Context,
	candidates []*db.VM,
	assignedTargets map[string]string,
	targetPoolID string,
	mode api.MigrationMode,
) ([]string, []string) {
	type vmOutcome struct {
		vmID string
		err  error
	}
	outcomes := make([]vmOutcome, len(candidates))
	sem := make(chan struct{}, migrationVMConcurrency)
	var wg sync.WaitGroup

	for i, cand := range candidates {
		wg.Add(1)
		go func(idx int, v *db.VM) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			targetWID := assignedTargets[vmIdentifier(v)]
			_, merr := s.migrateSingleVM(ctx, v, api.MigrateVMRequest{
				TargetWorkerID: targetWID,
				TargetPoolID:   targetPoolID,
				Mode:           mode,
				Force:          mode == api.MigrationModeForce,
			})
			outcomes[idx] = vmOutcome{vmID: v.ID, err: merr}
		}(i, cand)
	}
	wg.Wait()

	migratedIDs := make([]string, 0, len(candidates))
	var errs []string
	for _, o := range outcomes {
		if o.err != nil {
			errs = append(errs, fmt.Sprintf("vm %s: %v", o.vmID, o.err))
		} else {
			migratedIDs = append(migratedIDs, o.vmID)
		}
	}
	return migratedIDs, errs
}

// handleBulkDeleteVMs handles POST /api/v1/vms/bulk-delete and /api/v1/sandboxes/bulk-delete.
func (s *Server) handleBulkDeleteVMs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req api.BulkVMsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.IDs) == 0 && len(req.VMIDs) > 0 {
		req.IDs = req.VMIDs
	}
	if len(req.IDs) == 0 {
		httpError(w, "ids is required", http.StatusBadRequest)
		return
	}
	if len(req.IDs) > maxBulkRequestItems {
		httpError(w, fmt.Sprintf("too many ids: %d (max %d per request)", len(req.IDs), maxBulkRequestItems), http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	actor := getActor(r)
	callerOwner, _ := s.currentOwnerID(r)

	// Pre-resolve accessible VMs serially (HTTP request auth check) before running workers.
	type deleteTarget struct {
		requestedID string
		vm          *db.VM
		resolveErr  string
		op          *db.Operation
	}
	targets := make([]deleteTarget, len(req.IDs))
	validCount := 0
	for i, id := range req.IDs {
		v, err := s.resolveAccessibleVM(ctx, r, id)
		if err != nil {
			targets[i] = deleteTarget{requestedID: id, resolveErr: err.Error()}
			continue
		}
		if v == nil {
			targets[i] = deleteTarget{requestedID: id, resolveErr: "vm not found"}
			continue
		}
		if v.Protected {
			display := v.Name
			if display == "" {
				display = id
			}
			targets[i] = deleteTarget{requestedID: id, resolveErr: fmt.Sprintf("item %s is protected against deletion", display)}
			continue
		}
		targets[i] = deleteTarget{requestedID: id, vm: v}
		validCount++
	}

	execOneDelete := func(bgCtx context.Context, v *db.VM) error {
		s.removePortForwardsForVM(bgCtx, v, true)
		exec, err := s.executorForVM(v)
		if err != nil {
			return err
		}
		return exec.DeleteVM(bgCtx, true, true, v)
	}

	taskID := "task_" + uuid.NewString()[:8]
	if req.Async {
		resp := api.BulkVMsResponse{
			Action:    "delete",
			Status:    "queued",
			TaskID:    taskID,
			Requested: len(req.IDs),
			Queued:    validCount,
			Succeeded: []string{},
			Failed:    []api.BulkVMItemError{},
		}
		for _, t := range targets {
			if t.resolveErr != "" {
				resp.Failed = append(resp.Failed, api.BulkVMItemError{ID: t.requestedID, Error: t.resolveErr})
			}
		}
		if validCount > 0 && s.ensureOpQueue().wouldExceed(validCount) {
			httpError(w, errBackendQueueFull.Error(), http.StatusTooManyRequests)
			return
		}
		specs := make([]bulkOperationSpec, len(targets))
		for i, t := range targets {
			targetID := t.requestedID
			targetName := t.requestedID
			if t.vm != nil {
				targetID = vmIdentifier(t.vm)
				targetName = t.vm.Name
			}
			specs[i] = bulkOperationSpec{
				TargetID:   targetID,
				TargetName: targetName,
				Skip:       t.resolveErr != "",
				Request:    map[string]interface{}{"id": t.requestedID},
			}
		}
		ops, opErr := s.prepareBulkOperations(ctx, callerOwner, "sandbox.delete", taskID, actor, specs)
		if opErr != nil {
			httpError(w, "could not persist queued operations: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		for i := range ops {
			targets[i].op = ops[i]
		}
		resp.OperationIDs = operationIDs(ops)
		if err := s.recordQueuedTask(ctx, callerOwner, resp); err != nil {
			for _, op := range ops {
				s.finishOperation(ctx, op, nil, err)
			}
			httpError(w, "could not persist task record: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if validCount > 0 {
			var remaining atomic.Int64
			remaining.Store(int64(validCount))
			var mu sync.Mutex
			succeeded := make([]string, 0, validCount)
			failed := append([]api.BulkVMItemError{}, resp.Failed...)
			reconcileOwners := make(map[string]bool)
			localDeleted := false

			finish := func(bgCtx context.Context, lastID string) {
				if remaining.Add(-1) != 0 {
					mu.Lock()
					done := len(succeeded) + len(failed)
					stage := fmt.Sprintf("Deleting sandboxes (%d/%d finished · %s)", done, len(req.IDs), lastID)
					s.recordTaskProgress(bgCtx, callerOwner, taskID, "delete", len(req.IDs), succeeded, failed, nil, stage)
					mu.Unlock()
					return
				}
				mu.Lock()
				ownersCopy := make([]string, 0, len(reconcileOwners))
				for owner := range reconcileOwners {
					ownersCopy = append(ownersCopy, owner)
				}
				doReconcile := localDeleted
				summary := api.BulkVMsResponse{
					Action:    "delete",
					Status:    "completed",
					TaskID:    taskID,
					Requested: len(req.IDs),
					Succeeded: succeeded,
					Failed:    failed,
				}
				mu.Unlock()
				s.recordTaskSummary(bgCtx, callerOwner, summary)
				if doReconcile && s.vmMgr != nil {
					for _, owner := range ownersCopy {
						s.vmMgr.ReconcileAccountNetworkIsolation(bgCtx, owner)
					}
					s.vmMgr.ProcessQueue(bgCtx)
				}
				s.recordEvent("sandbox.bulk_deleted", actor, fmt.Sprintf("%d sandboxes", len(summary.Succeeded)), "delivered", 50, summary)
				s.broadcastClusterUpdate()
			}

			for _, t := range targets {
				if t.resolveErr != "" {
					continue
				}
				target := t
				enqErr := s.enqueueBackendOp(func(bgCtx context.Context) {
					s.startOperation(bgCtx, target.op)
					delErr := execOneDelete(bgCtx, target.vm)
					s.finishOperation(bgCtx, target.op, nil, delErr)
					mu.Lock()
					if delErr != nil {
						failed = append(failed, api.BulkVMItemError{ID: target.requestedID, Error: delErr.Error()})
					} else {
						succeeded = append(succeeded, target.requestedID)
						if !vm.IsRemoteVM(target.vm) {
							localDeleted = true
							owner := target.vm.OwnerID
							if owner == "" {
								owner = "default"
							}
							reconcileOwners[owner] = true
						}
					}
					mu.Unlock()
					s.broadcastClusterUpdate()
					finish(bgCtx, target.requestedID)
				})
				if enqErr != nil {
					s.finishOperation(context.Background(), target.op, nil, enqErr)
					mu.Lock()
					failed = append(failed, api.BulkVMItemError{ID: target.requestedID, Error: enqErr.Error()})
					mu.Unlock()
					finish(context.Background(), target.requestedID)
				}
			}
		}
		s.recordEvent("sandbox.bulk_queued", actor, fmt.Sprintf("delete %d sandboxes", validCount), "queued", 0, resp)
		s.broadcastClusterUpdate()
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(resp)
		return
	}

	syncSpecs := make([]bulkOperationSpec, len(targets))
	for i, t := range targets {
		targetID := t.requestedID
		targetName := t.requestedID
		if t.vm != nil {
			targetID = vmIdentifier(t.vm)
			targetName = t.vm.Name
		}
		syncSpecs[i] = bulkOperationSpec{
			TargetID:   targetID,
			TargetName: targetName,
			Skip:       t.resolveErr != "",
			Request:    map[string]interface{}{"id": t.requestedID},
		}
	}
	syncOps, syncOpErr := s.prepareBulkOperations(ctx, callerOwner, "sandbox.delete", taskID, actor, syncSpecs)
	if syncOpErr != nil {
		httpError(w, "could not persist operations: "+syncOpErr.Error(), http.StatusInternalServerError)
		return
	}
	for i := range syncOps {
		targets[i].op = syncOps[i]
	}

	resp, _, disconnected := runDetached(r, func(bgCtx context.Context) (api.BulkVMsResponse, error) {
		const maxBulkWorkers = 4
		sem := make(chan struct{}, maxBulkWorkers)
		var wg sync.WaitGroup
		var resMu sync.Mutex

		out := api.BulkVMsResponse{
			Action:       "delete",
			Requested:    len(req.IDs),
			Succeeded:    []string{},
			Failed:       []api.BulkVMItemError{},
			OperationIDs: operationIDs(syncOps),
		}
		reconcileOwners := make(map[string]bool)
		localDeleted := false

		for _, t := range targets {
			if t.resolveErr != "" {
				resMu.Lock()
				out.Failed = append(out.Failed, api.BulkVMItemError{ID: t.requestedID, Error: t.resolveErr})
				resMu.Unlock()
				continue
			}
			wg.Add(1)
			go func(t deleteTarget) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				s.startOperation(bgCtx, t.op)
				delErr := execOneDelete(bgCtx, t.vm)
				s.finishOperation(bgCtx, t.op, nil, delErr)

				resMu.Lock()
				if delErr != nil {
					out.Failed = append(out.Failed, api.BulkVMItemError{ID: t.requestedID, Error: delErr.Error()})
				} else {
					out.Succeeded = append(out.Succeeded, t.requestedID)
					if !vm.IsRemoteVM(t.vm) {
						localDeleted = true
						owner := t.vm.OwnerID
						if owner == "" {
							owner = "default"
						}
						reconcileOwners[owner] = true
					}
				}
				resMu.Unlock()
			}(t)
		}
		wg.Wait()

		if localDeleted && s.vmMgr != nil {
			for owner := range reconcileOwners {
				s.vmMgr.ReconcileAccountNetworkIsolation(bgCtx, owner)
			}
			s.vmMgr.ProcessQueue(bgCtx)
		}

		s.recordEvent("sandbox.bulk_deleted", actor, fmt.Sprintf("%d sandboxes", len(out.Succeeded)), "delivered", 50, out)
		s.broadcastClusterUpdate()
		return out, nil
	})
	if disconnected {
		return
	}
	json.NewEncoder(w).Encode(resp)
}

// handleBulkActionVMs handles POST /api/v1/vms/bulk-action and /api/v1/sandboxes/bulk-action.
func (s *Server) handleBulkActionVMs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req api.BulkVMsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.IDs) == 0 && len(req.VMIDs) > 0 {
		req.IDs = req.VMIDs
	}
	if len(req.IDs) == 0 {
		httpError(w, "ids is required", http.StatusBadRequest)
		return
	}
	if len(req.IDs) > maxBulkRequestItems {
		httpError(w, fmt.Sprintf("too many ids: %d (max %d per request)", len(req.IDs), maxBulkRequestItems), http.StatusBadRequest)
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "start", "run", "stop", "restart", "save-state", "snapshot", "resume", "protect", "unprotect", "delete":
	default:
		httpError(w, fmt.Sprintf("unsupported bulk action %q (allowed: start, stop, restart, save-state, snapshot, resume, protect, unprotect, delete)", req.Action), http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	callerOwner, isAdmin := s.currentOwnerID(r)
	actor := getActor(r)

	type actionTarget struct {
		requestedID string
		vm          *db.VM
		resolveErr  string
		op          *db.Operation
	}
	targets := make([]actionTarget, len(req.IDs))
	validCount := 0
	for i, id := range req.IDs {
		v, err := s.resolveAccessibleVM(ctx, r, id)
		if err != nil {
			targets[i] = actionTarget{requestedID: id, resolveErr: err.Error()}
			continue
		}
		if v == nil {
			targets[i] = actionTarget{requestedID: id, resolveErr: "vm not found"}
			continue
		}
		if s.isVMMigrating(v) {
			targets[i] = actionTarget{requestedID: id, resolveErr: "sandbox is currently migrating"}
			continue
		}
		if action == "delete" && v.Protected {
			display := v.Name
			if display == "" {
				display = id
			}
			targets[i] = actionTarget{requestedID: id, resolveErr: fmt.Sprintf("item %s is protected against deletion", display)}
			continue
		}
		if action == "start" || action == "run" || action == "resume" {
			if qErr := s.enforceRunQuotaWithAdmin(ctx, isAdmin, v); qErr != nil {
				targets[i] = actionTarget{requestedID: id, resolveErr: qErr.Error()}
				continue
			}
		}
		targets[i] = actionTarget{requestedID: id, vm: v}
		validCount++
	}

	execOneAction := func(bgCtx context.Context, v *db.VM) error {
		switch action {
		case "delete":
			s.removePortForwardsForVM(bgCtx, v, true)
			exec, err := s.executorForVM(v)
			if err != nil {
				return err
			}
			return exec.DeleteVM(bgCtx, true, true, v)

		case "protect":
			t := true
			_, opErr := s.updateVMConfig(bgCtx, v, vm.UpdateVMConfigRequest{Protected: &t})
			return opErr

		case "unprotect":
			f := false
			_, opErr := s.updateVMConfig(bgCtx, v, vm.UpdateVMConfigRequest{Protected: &f})
			return opErr

		case "restart":
			_, opErr := s.restartSingleVM(bgCtx, isAdmin, v, false)
			return opErr
		}

		exec, err := s.executorForVM(v)
		if err != nil {
			return err
		}
		switch action {
		case "start", "run":
			if qErr := s.enforceRunQuotaWithAdmin(bgCtx, isAdmin, v); qErr != nil {
				return qErr
			}
			refreshed, opErr := exec.StartVM(bgCtx, v)
			if opErr == nil && refreshed != nil && refreshed.Status == db.StatusRunning {
				s.mountAttachedVolumes(bgCtx, refreshed)
				s.applyEnvironment(bgCtx, refreshed)
				s.applyPortForwardsForVM(bgCtx, refreshed)
				if strings.TrimSpace(refreshed.StartupScript) != "" {
					s.schedulePostBootStartupScript(bgCtx, refreshed, refreshed.StartupScript, "")
				}
			}
			return opErr
		case "stop":
			out, opErr := exec.StopVM(bgCtx, isAdmin, v)
			if opErr == nil {
				s.removePortForwardsForVM(bgCtx, v, false)
				if out != nil {
					s.maybeTriggerPendingMigration(out)
				}
			}
			return opErr
		case "save-state", "snapshot":
			out, opErr := exec.SaveState(bgCtx, v)
			if opErr == nil && out != nil {
				s.maybeTriggerPendingMigration(out)
			}
			return opErr
		case "resume":
			if qErr := s.enforceRunQuotaWithAdmin(bgCtx, isAdmin, v); qErr != nil {
				return qErr
			}
			refreshed, opErr := exec.ResumeVM(bgCtx, v)
			if opErr == nil && refreshed != nil && refreshed.Status == db.StatusRunning {
				s.mountAttachedVolumes(bgCtx, refreshed)
				s.applyEnvironment(bgCtx, refreshed)
				s.applyPortForwardsForVM(bgCtx, refreshed)
				if strings.TrimSpace(refreshed.StartupScript) != "" {
					s.schedulePostBootStartupScript(bgCtx, refreshed, refreshed.StartupScript, "")
				}
			}
			return opErr
		}
		return nil
	}

	taskID := "task_" + uuid.NewString()[:8]
	if req.Async {
		resp := api.BulkVMsResponse{
			Action:    action,
			Status:    "queued",
			TaskID:    taskID,
			Requested: len(req.IDs),
			Queued:    validCount,
			Succeeded: []string{},
			Failed:    []api.BulkVMItemError{},
		}
		for _, t := range targets {
			if t.resolveErr != "" {
				resp.Failed = append(resp.Failed, api.BulkVMItemError{ID: t.requestedID, Error: t.resolveErr})
			}
		}
		if validCount > 0 && s.ensureOpQueue().wouldExceed(validCount) {
			httpError(w, errBackendQueueFull.Error(), http.StatusTooManyRequests)
			return
		}
		specs := make([]bulkOperationSpec, len(targets))
		for i, t := range targets {
			targetID := t.requestedID
			targetName := t.requestedID
			if t.vm != nil {
				targetID = vmIdentifier(t.vm)
				targetName = t.vm.Name
			}
			specs[i] = bulkOperationSpec{
				TargetID:   targetID,
				TargetName: targetName,
				Skip:       t.resolveErr != "",
				Request:    map[string]interface{}{"id": t.requestedID, "action": action},
			}
		}
		ops, opErr := s.prepareBulkOperations(ctx, callerOwner, "sandbox."+action, taskID, actor, specs)
		if opErr != nil {
			httpError(w, "could not persist queued operations: "+opErr.Error(), http.StatusInternalServerError)
			return
		}
		for i := range ops {
			targets[i].op = ops[i]
		}
		resp.OperationIDs = operationIDs(ops)
		if err := s.recordQueuedTask(ctx, callerOwner, resp); err != nil {
			for _, op := range ops {
				s.finishOperation(ctx, op, nil, err)
			}
			httpError(w, "could not persist task record: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if validCount > 0 {
			var remaining atomic.Int64
			remaining.Store(int64(validCount))
			var mu sync.Mutex
			succeeded := make([]string, 0, validCount)
			failed := append([]api.BulkVMItemError{}, resp.Failed...)
			reconcileOwners := make(map[string]bool)
			localNeedsReconcile := false

			finish := func(bgCtx context.Context, lastID string) {
				if remaining.Add(-1) != 0 {
					mu.Lock()
					done := len(succeeded) + len(failed)
					stage := fmt.Sprintf("Running %s (%d/%d finished · %s)", action, done, len(req.IDs), lastID)
					s.recordTaskProgress(bgCtx, callerOwner, taskID, action, len(req.IDs), succeeded, failed, nil, stage)
					mu.Unlock()
					return
				}
				mu.Lock()
				ownersCopy := make([]string, 0, len(reconcileOwners))
				for owner := range reconcileOwners {
					ownersCopy = append(ownersCopy, owner)
				}
				doReconcile := localNeedsReconcile
				summary := api.BulkVMsResponse{
					Action:    action,
					Status:    "completed",
					TaskID:    taskID,
					Requested: len(req.IDs),
					Succeeded: succeeded,
					Failed:    failed,
				}
				mu.Unlock()
				s.recordTaskSummary(bgCtx, callerOwner, summary)
				if doReconcile && s.vmMgr != nil {
					for _, owner := range ownersCopy {
						s.vmMgr.ReconcileAccountNetworkIsolation(bgCtx, owner)
					}
					s.vmMgr.ProcessQueue(bgCtx)
				}
				s.recordEvent("sandbox.bulk_"+action, actor, fmt.Sprintf("%d sandboxes", len(summary.Succeeded)), "delivered", 50, summary)
				s.broadcastClusterUpdate()
			}

			for _, t := range targets {
				if t.resolveErr != "" {
					continue
				}
				target := t
				enqErr := s.enqueueBackendOp(func(bgCtx context.Context) {
					s.startOperation(bgCtx, target.op)
					opErr := execOneAction(bgCtx, target.vm)
					s.finishOperation(bgCtx, target.op, nil, opErr)
					mu.Lock()
					if opErr != nil {
						failed = append(failed, api.BulkVMItemError{ID: target.requestedID, Error: opErr.Error()})
					} else {
						succeeded = append(succeeded, target.requestedID)
						if !vm.IsRemoteVM(target.vm) && (action == "stop" || action == "delete") {
							localNeedsReconcile = true
							owner := target.vm.OwnerID
							if owner == "" {
								owner = "default"
							}
							reconcileOwners[owner] = true
						}
					}
					mu.Unlock()
					s.broadcastClusterUpdate()
					finish(bgCtx, target.requestedID)
				})
				if enqErr != nil {
					s.finishOperation(context.Background(), target.op, nil, enqErr)
					mu.Lock()
					failed = append(failed, api.BulkVMItemError{ID: target.requestedID, Error: enqErr.Error()})
					mu.Unlock()
					finish(context.Background(), target.requestedID)
				}
			}
		}
		s.recordEvent("sandbox.bulk_queued", actor, fmt.Sprintf("%s %d sandboxes", action, validCount), "queued", 0, resp)
		s.broadcastClusterUpdate()
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(resp)
		return
	}

	syncSpecs := make([]bulkOperationSpec, len(targets))
	for i, t := range targets {
		targetID := t.requestedID
		targetName := t.requestedID
		if t.vm != nil {
			targetID = vmIdentifier(t.vm)
			targetName = t.vm.Name
		}
		syncSpecs[i] = bulkOperationSpec{
			TargetID:   targetID,
			TargetName: targetName,
			Skip:       t.resolveErr != "",
			Request:    map[string]interface{}{"id": t.requestedID, "action": action},
		}
	}
	syncOps, syncOpErr := s.prepareBulkOperations(ctx, callerOwner, "sandbox."+action, taskID, actor, syncSpecs)
	if syncOpErr != nil {
		httpError(w, "could not persist operations: "+syncOpErr.Error(), http.StatusInternalServerError)
		return
	}
	for i := range syncOps {
		targets[i].op = syncOps[i]
	}

	resp, _, disconnected := runDetached(r, func(bgCtx context.Context) (api.BulkVMsResponse, error) {
		const maxBulkWorkers = 4
		sem := make(chan struct{}, maxBulkWorkers)
		var wg sync.WaitGroup
		var resMu sync.Mutex

		out := api.BulkVMsResponse{
			Action:       action,
			Requested:    len(req.IDs),
			Succeeded:    []string{},
			Failed:       []api.BulkVMItemError{},
			OperationIDs: operationIDs(syncOps),
		}
		reconcileOwners := make(map[string]bool)
		localNeedsReconcile := false

		for _, t := range targets {
			if t.resolveErr != "" {
				resMu.Lock()
				out.Failed = append(out.Failed, api.BulkVMItemError{ID: t.requestedID, Error: t.resolveErr})
				resMu.Unlock()
				continue
			}
			wg.Add(1)
			go func(t actionTarget) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				s.startOperation(bgCtx, t.op)
				opErr := execOneAction(bgCtx, t.vm)
				s.finishOperation(bgCtx, t.op, nil, opErr)

				resMu.Lock()
				if opErr != nil {
					out.Failed = append(out.Failed, api.BulkVMItemError{ID: t.requestedID, Error: opErr.Error()})
				} else {
					out.Succeeded = append(out.Succeeded, t.requestedID)
					if !vm.IsRemoteVM(t.vm) && (action == "stop" || action == "delete") {
						localNeedsReconcile = true
						owner := t.vm.OwnerID
						if owner == "" {
							owner = "default"
						}
						reconcileOwners[owner] = true
					}
				}
				resMu.Unlock()
			}(t)
		}
		wg.Wait()

		if localNeedsReconcile && s.vmMgr != nil {
			for owner := range reconcileOwners {
				s.vmMgr.ReconcileAccountNetworkIsolation(bgCtx, owner)
			}
			s.vmMgr.ProcessQueue(bgCtx)
		}

		s.recordEvent("sandbox.bulk_"+action, actor, fmt.Sprintf("%d sandboxes", len(out.Succeeded)), "delivered", 50, out)
		s.broadcastClusterUpdate()
		return out, nil
	})
	if disconnected {
		return
	}
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) proxyRemoteFiles(w http.ResponseWriter, r *http.Request, v *db.VM, subParts []string) {
	ctx := r.Context()
	subAction := ""
	if len(subParts) > 0 {
		subAction = subParts[0]
	}

	var rpcReq api.WorkerVMFilesRequest
	rpcReq.VMID = s.remoteVMTargetID(v)

	switch {
	case r.Method == http.MethodPost && (subAction == "" || subAction == "write"):
		var req FileWriteRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.Path == "" {
			httpError(w, "missing path", http.StatusBadRequest)
			return
		}
		rpcReq.Action = "write"
		rpcReq.Path = req.Path
		rpcReq.Content = req.Content
		rpcReq.Format = req.Format

	case r.Method == http.MethodPost && subAction == "mkdir":
		var req struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Path == "" {
			httpError(w, "missing or invalid path", http.StatusBadRequest)
			return
		}
		rpcReq.Action = "mkdir"
		rpcReq.Path = req.Path

	case r.Method == http.MethodDelete || (r.Method == http.MethodPost && subAction == "remove"):
		path := r.URL.Query().Get("path")
		if path == "" && r.Method == http.MethodPost {
			var req struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			path = req.Path
		}
		if path == "" {
			httpError(w, "missing path query parameter", http.StatusBadRequest)
			return
		}
		rpcReq.Action = "remove"
		rpcReq.Path = path

	case r.Method == http.MethodGet && (subAction == "list" || r.URL.Query().Get("action") == "list"):
		path := r.URL.Query().Get("path")
		if path == "" {
			path = "/workspace"
		}
		rpcReq.Action = "list"
		rpcReq.Path = path

	case r.Method == http.MethodGet:
		path := r.URL.Query().Get("path")
		if path == "" {
			httpError(w, "missing path query parameter", http.StatusBadRequest)
			return
		}
		rpcReq.Action = "read"
		rpcReq.Path = path
		rpcReq.Format = r.URL.Query().Get("format")

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var raw json.RawMessage
	if err := s.workers.CallRPC(ctx, v.WorkerID, "vm.files", rpcReq, &raw); err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) proxyRemoteProcesses(w http.ResponseWriter, r *http.Request, v *db.VM, subParts []string) {
	ctx := r.Context()
	subAction := ""
	if len(subParts) > 0 {
		subAction = subParts[0]
	}

	var rpcReq api.WorkerVMProcessesRequest
	rpcReq.VMID = s.remoteVMTargetID(v)

	switch {
	case r.Method == http.MethodGet:
		rpcReq.Action = "list"
	case r.Method == http.MethodPost && subAction == "kill":
		var req ProcessKillRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PID <= 0 {
			httpError(w, "invalid process kill request", http.StatusBadRequest)
			return
		}
		rpcReq.Action = "kill"
		rpcReq.PID = req.PID
		rpcReq.Signal = req.Signal
	case r.Method == http.MethodPost && subAction == "":
		var req ProcessStartRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Command) == "" {
			httpError(w, "missing command", http.StatusBadRequest)
			return
		}
		rpcReq.Action = "start"
		rpcReq.Command = req.Command
		rpcReq.Cwd = req.Cwd
		rpcReq.Env = req.Env
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var raw json.RawMessage
	if err := s.workers.CallRPC(ctx, v.WorkerID, "vm.processes", rpcReq, &raw); err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// execRemoteVMStream streams exec output via vm.exec RPC and emits SSE events.
func (s *Server) execRemoteVMStream(ctx context.Context, v *db.VM, req vm.ExecRequest, emit func(vm.ExecStreamEvent) error) error {
	var res vm.ExecResponse
	err := s.workers.CallRPC(ctx, v.WorkerID, "vm.exec", api.WorkerVMExecRequest{
		VMID:           s.remoteVMTargetID(v),
		Command:        req.Command,
		User:           req.User,
		TimeoutSeconds: req.Timeout,
	}, &res)
	if err != nil {
		return err
	}
	if res.Stdout != "" {
		if err := emit(vm.ExecStreamEvent{Stream: "stdout", Data: res.Stdout}); err != nil {
			return err
		}
	}
	if res.Stderr != "" {
		if err := emit(vm.ExecStreamEvent{Stream: "stderr", Data: res.Stderr}); err != nil {
			return err
		}
	}
	code := res.ExitCode
	return emit(vm.ExecStreamEvent{ExitCode: &code, DurationMs: res.DurationMs})
}

// syncRemoteSSHKeysForOwner reconciles SSH keys on remote VMs owned by ownerID.
func (s *Server) syncRemoteSSHKeysForOwner(ctx context.Context, ownerID string) *vm.SSHKeySyncResult {
	res := &vm.SSHKeySyncResult{}
	st := s.getStore()
	if st == nil || s.workers == nil {
		return res
	}
	vms, err := st.ListVMsByOwner(ctx, ownerID)
	if err != nil {
		return res
	}
	for _, v := range vms {
		if !vm.IsRemoteVM(v) {
			continue
		}
		if err := s.syncRemoteVMSSHKeys(ctx, v); err != nil {
			res.Failed = append(res.Failed, vm.SSHKeySyncFailure{VMID: v.ID, Name: v.Name, Error: err.Error()})
		} else {
			res.Applied = append(res.Applied, v.ID)
		}
	}
	return res
}

// Unused import guard for base64
var _ = base64.StdEncoding
