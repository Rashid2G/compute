package main

import (
	"context"
	"log"
	"math/rand"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/db"
)

// ReconcilerConfig tunes background worker liveness and dangling-VM reconciliation.
type ReconcilerConfig struct {
	SweepInterval     time.Duration
	HeartbeatTimeout  time.Duration
	ReconcileInterval time.Duration
	OfflineVMGrace    time.Duration
	CreateGracePeriod time.Duration
	RPCTimeout        time.Duration
	MaxConcurrent     int
	MinRetryBackoff   time.Duration
	MaxRetryBackoff   time.Duration
}

// DefaultReconcilerConfig returns conservative, scale-safe defaults.
func DefaultReconcilerConfig() ReconcilerConfig {
	return ReconcilerConfig{
		SweepInterval:     30 * time.Second,
		HeartbeatTimeout:  45 * time.Second,
		ReconcileInterval: 60 * time.Second,
		OfflineVMGrace:    2 * time.Minute,
		CreateGracePeriod: 60 * time.Second,
		RPCTimeout:        15 * time.Second,
		MaxConcurrent:     16,
		MinRetryBackoff:   10 * time.Second,
		MaxRetryBackoff:   5 * time.Minute,
	}
}

func (c ReconcilerConfig) withDefaults() ReconcilerConfig {
	def := DefaultReconcilerConfig()
	if c.SweepInterval <= 0 {
		c.SweepInterval = def.SweepInterval
	}
	if c.HeartbeatTimeout <= 0 {
		c.HeartbeatTimeout = def.HeartbeatTimeout
	}
	if c.ReconcileInterval <= 0 {
		c.ReconcileInterval = def.ReconcileInterval
	}
	if c.OfflineVMGrace <= 0 {
		c.OfflineVMGrace = def.OfflineVMGrace
	}
	if c.CreateGracePeriod <= 0 {
		c.CreateGracePeriod = def.CreateGracePeriod
	}
	if c.RPCTimeout <= 0 {
		c.RPCTimeout = def.RPCTimeout
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = def.MaxConcurrent
	}
	if c.MinRetryBackoff <= 0 {
		c.MinRetryBackoff = def.MinRetryBackoff
	}
	if c.MaxRetryBackoff <= 0 {
		c.MaxRetryBackoff = def.MaxRetryBackoff
	}
	if c.MaxRetryBackoff < c.MinRetryBackoff {
		c.MaxRetryBackoff = c.MinRetryBackoff
	}
	return c
}

// ReconcileSummary aggregates counts from a sweep or manual reconcile run.
type ReconcileSummary struct {
	ReapedWorkers      int `json:"reaped_workers"`
	ReconciledWorkers  int `json:"reconciled_workers"`
	FailedWorkers      int `json:"failed_workers"`
	UpdatedVMs         int `json:"updated_vms"`
	AdoptedVMs         int `json:"adopted_vms"`
	ReboundVMs         int `json:"rebound_vms"`
	Conflicts          int `json:"conflicts"`
	DanglingVMsStopped int `json:"dangling_vms_stopped"`
	DeletedWorkerVMs   int `json:"deleted_worker_vms_stopped"`
	OfflineWorkerVMs   int `json:"offline_worker_vms_stopped"`
	OrphanVMsDetected  int `json:"orphan_vms_detected"`
	SkippedInFlight    int `json:"skipped_in_flight"`
}

type workerReconcileState struct {
	inFlight            bool
	lastReconciledAt    time.Time
	nextReconcileAt     time.Time
	offlineSince        time.Time
	consecutiveFailures int
	lastError           string
	lastOrphanCount     int
	lastOrphanLoggedAt  time.Time
}

type workerReconciler struct {
	cfg ReconcilerConfig
	sem chan struct{}

	mu     sync.Mutex
	states map[string]*workerReconcileState
	rng    *rand.Rand
}

func newWorkerReconciler(cfg ReconcilerConfig) *workerReconciler {
	cfg = cfg.withDefaults()
	return &workerReconciler{
		cfg:    cfg,
		sem:    make(chan struct{}, cfg.MaxConcurrent),
		states: make(map[string]*workerReconcileState),
		rng:    rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

func (r *workerReconciler) getStateLocked(workerID string) *workerReconcileState {
	st, ok := r.states[workerID]
	if !ok {
		st = &workerReconcileState{}
		r.states[workerID] = st
	}
	return st
}

func (r *workerReconciler) jitteredIntervalLocked(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	// +/- 20% jitter to avoid thundering-herd vm.list RPC bursts at scale.
	factor := 0.8 + r.rng.Float64()*0.4
	return time.Duration(float64(base) * factor)
}

func (r *workerReconciler) markConnected(workerID string) {
	if workerID == "" {
		return
	}
	r.mu.Lock()
	st := r.getStateLocked(workerID)
	st.offlineSince = time.Time{}
	st.consecutiveFailures = 0
	st.nextReconcileAt = time.Time{}
	st.lastError = ""
	r.mu.Unlock()
}

func (r *workerReconciler) markOffline(workerID string, at time.Time) {
	if workerID == "" {
		return
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	r.mu.Lock()
	st := r.getStateLocked(workerID)
	if st.offlineSince.IsZero() {
		st.offlineSince = at
	}
	r.mu.Unlock()
}

func (r *workerReconciler) forgetWorker(workerID string) {
	if workerID == "" {
		return
	}
	r.mu.Lock()
	delete(r.states, workerID)
	r.mu.Unlock()
}

func (r *workerReconciler) offlineSince(workerID string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, ok := r.states[workerID]; ok {
		return st.offlineSince
	}
	return time.Time{}
}

func (r *workerReconciler) tryBegin(workerID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.getStateLocked(workerID)
	if st.inFlight {
		return false
	}
	st.inFlight = true
	return true
}

func (r *workerReconciler) finish(workerID string, err error, orphanCount int) (shouldLogOrphans bool) {
	now := time.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.getStateLocked(workerID)
	st.inFlight = false
	if err != nil {
		st.consecutiveFailures++
		st.lastError = err.Error()
		backoff := r.cfg.MinRetryBackoff
		for i := 1; i < st.consecutiveFailures && backoff < r.cfg.MaxRetryBackoff; i++ {
			backoff *= 2
			if backoff > r.cfg.MaxRetryBackoff {
				backoff = r.cfg.MaxRetryBackoff
			}
		}
		st.nextReconcileAt = now.Add(r.jitteredIntervalLocked(backoff))
		return false
	}
	st.consecutiveFailures = 0
	st.lastError = ""
	st.lastReconciledAt = now
	st.nextReconcileAt = now.Add(r.jitteredIntervalLocked(r.cfg.ReconcileInterval))
	if orphanCount > 0 && (orphanCount != st.lastOrphanCount || now.Sub(st.lastOrphanLoggedAt) >= 10*time.Minute) {
		st.lastOrphanLoggedAt = now
		shouldLogOrphans = true
	}
	st.lastOrphanCount = orphanCount
	return shouldLogOrphans
}

func (r *workerReconciler) isDue(workerID string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.states[workerID]
	if !ok {
		return true
	}
	if st.inFlight {
		return false
	}
	return st.nextReconcileAt.IsZero() || !now.Before(st.nextReconcileAt)
}

func (s *Server) getReconciler() *workerReconciler {
	s.reconcilerOnce.Do(func() {
		if s.reconciler == nil {
			s.reconciler = newWorkerReconciler(DefaultReconcilerConfig())
		}
	})
	return s.reconciler
}

func isActiveVMStatus(status db.VMStatus) bool {
	switch status {
	case db.StatusBooting,
		db.StatusRunningStartupScript,
		db.StatusRunningBuildScript,
		db.StatusRunning,
		db.StatusPaused:
		return true
	default:
		return false
	}
}

// StartReconciler starts the background worker liveness reaper and dangling-VM reconciler.
func (s *Server) StartReconciler(ctx context.Context) {
	rec := s.getReconciler()
	go func() {
		ticker := time.NewTicker(rec.cfg.SweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.reconcileClusterOnce(ctx, false)
			}
		}
	}()
}

// reconcileClusterOnce runs one full, bounded reconciliation pass:
//  1. Reap silent/half-open worker WebSocket connections past HeartbeatTimeout.
//  2. Clean up active VMs whose worker record was deleted or has been offline past OfflineVMGrace.
//  3. Periodically sync connected workers via vm.list with bounded concurrency and backoff.
func (s *Server) reconcileClusterOnce(ctx context.Context, force bool) ReconcileSummary {
	var summary ReconcileSummary
	rec := s.getReconciler()
	st := s.getStore()
	if st == nil {
		return summary
	}
	now := time.Now().UTC()

	// 1. Reap half-open/silent worker streams.
	if s.workers != nil && !force {
		reaped := s.workers.ReapStale(rec.cfg.HeartbeatTimeout)
		if len(reaped) > 0 {
			summary.ReapedWorkers = len(reaped)
			for _, w := range reaped {
				rec.markOffline(w.ID, now)
				if existing, err := st.GetWorkerNode(ctx, w.ID); err == nil && existing != nil && existing.Status != "cordoned" && existing.Status != "revoked" {
					_ = st.UpdateWorkerNodeStatus(ctx, w.ID, "offline")
				}
				log.Printf("[reconciler] reaped stale worker connection id=%s last_seen=%s", w.ID, w.LastSeen().Format(time.RFC3339))
			}
			s.broadcastClusterUpdate()
		}
	}

	// 2. Load worker nodes index once for the sweep (small table).
	nodes, err := st.ListWorkerNodes(ctx)
	if err != nil {
		log.Printf("[reconciler] failed to list worker nodes: %v", err)
		return summary
	}
	nodeByID := make(map[string]*db.WorkerNode, len(nodes))
	for _, n := range nodes {
		if n != nil && n.ID != "" {
			nodeByID[n.ID] = n
		}
	}

	// 3. Reconcile dangling active VMs (deleted worker or offline worker past grace).
	if activeVMs, err := st.ListActiveVMsWithWorker(ctx); err == nil && len(activeVMs) > 0 {
		deletedChanged := 0
		offlineChanged := 0
		for _, lv := range activeVMs {
			if lv == nil || lv.WorkerID == "" || lv.WorkerID == "nod_host_local" {
				continue
			}
			// Never disrupt a VM while a worker stream is currently connected.
			if s.workers != nil {
				if _, connected := s.workers.Get(lv.WorkerID); connected {
					continue
				}
			}
			node, exists := nodeByID[lv.WorkerID]
			if !exists {
				// Worker row was permanently deleted: mark VM stopped & clear DesiredRunning.
				lv.Status = db.StatusStopped
				lv.PID = 0
				lv.DesiredRunning = false
				lv.UpdatedAt = now
				if err := s.saveVMRecord(ctx, lv); err == nil {
					deletedChanged++
				}
				continue
			}
			// Worker exists but is not connected: wait for OfflineVMGrace unless forced.
			offlineAt := rec.offlineSince(lv.WorkerID)
			if offlineAt.IsZero() {
				if node.LastHeartbeat != nil && !node.LastHeartbeat.IsZero() {
					offlineAt = *node.LastHeartbeat
				} else if !node.UpdatedAt.IsZero() {
					offlineAt = node.UpdatedAt
				}
			}
			if !force && (offlineAt.IsZero() || now.Sub(offlineAt) < rec.cfg.OfflineVMGrace) {
				continue
			}
			// Preserve DesiredRunning so a returning worker reconciles the VM back to running
			// if it survived the outage.
			lv.Status = db.StatusStopped
			lv.PID = 0
			lv.UpdatedAt = now
			if err := s.saveVMRecord(ctx, lv); err == nil {
				offlineChanged++
			}
		}
		summary.DeletedWorkerVMs = deletedChanged
		summary.OfflineWorkerVMs = offlineChanged
		summary.DanglingVMsStopped = deletedChanged + offlineChanged
		if deletedChanged > 0 || offlineChanged > 0 {
			log.Printf("[reconciler] stopped dangling active VMs: deleted_worker=%d offline_worker=%d", deletedChanged, offlineChanged)
			s.broadcastClusterUpdate()
		}
	}

	// 4. Periodically reconcile connected workers with bounded concurrency and jittered intervals.
	if s.workers != nil {
		connected := s.workers.List()
		var wg sync.WaitGroup
		var sumMu sync.Mutex
		for _, w := range connected {
			if w == nil || w.ID == "" {
				continue
			}
			if !force && !rec.isDue(w.ID, now) {
				continue
			}
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			workerID := w.ID
			go func() {
				defer wg.Done()
				select {
				case rec.sem <- struct{}{}:
					defer func() { <-rec.sem }()
				case <-ctx.Done():
					return
				}
				res := s.reconcileWorkerStateDetailed(ctx, workerID, force)
				sumMu.Lock()
				summary.ReconciledWorkers += res.ReconciledWorkers
				summary.FailedWorkers += res.FailedWorkers
				summary.UpdatedVMs += res.UpdatedVMs
				summary.AdoptedVMs += res.AdoptedVMs
				summary.ReboundVMs += res.ReboundVMs
				summary.Conflicts += res.Conflicts
				summary.OrphanVMsDetected += res.OrphanVMsDetected
				summary.SkippedInFlight += res.SkippedInFlight
				sumMu.Unlock()
			}()
		}
		wg.Wait()
	}

	return summary
}

// reconcileDeletedWorkerVMs immediately transitions active VMs referencing a deleted worker
// to stopped with DesiredRunning=false while keeping the VM records intact.
func (s *Server) reconcileDeletedWorkerVMs(ctx context.Context, workerID string) int {
	st := s.getStore()
	if st == nil || workerID == "" || workerID == "nod_host_local" {
		return 0
	}
	vms, err := st.ListVMsByWorker(ctx, workerID)
	if err != nil {
		log.Printf("[reconciler] failed listing VMs for deleted worker=%s: %v", workerID, err)
		return 0
	}
	now := time.Now().UTC()
	stopped := 0
	for _, lv := range vms {
		if lv == nil || !isActiveVMStatus(lv.Status) {
			continue
		}
		lv.Status = db.StatusStopped
		lv.PID = 0
		lv.DesiredRunning = false
		lv.UpdatedAt = now
		if err := s.saveVMRecord(ctx, lv); err == nil {
			stopped++
		}
	}
	if stopped > 0 {
		log.Printf("[reconciler] stopped %d dangling VM(s) for deleted worker=%s", stopped, workerID)
		s.broadcastClusterUpdate()
	}
	return stopped
}
