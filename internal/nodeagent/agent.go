package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Rashid2G/compute/internal/cni"
	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/csi"
	"github.com/Rashid2G/compute/internal/janitor"
	"github.com/Rashid2G/compute/internal/nodelink"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

type reconcileKind string

const (
	keySandbox        reconcileKind = "sandbox"
	keyNetwork        reconcileKind = "network"
	keyVolume         reconcileKind = "volume"
	keyVolumeSnapshot reconcileKind = "volume_snapshot"
	keyArtifact       reconcileKind = "artifact"
)

type reconcileKey struct {
	kind reconcileKind
	id   string
}

// Agent is the uniform kubelet-like node engine used identically by both
// --mode all-in-one (PipeTransport) and standalone compute-worker (WebSocket).
type Agent struct {
	Config    Config
	CRI       *cri.Registry
	CNI       *cni.Manager
	Artifacts *csi.ArtifactCache
	Volumes   *csi.VolumeManager
	Janitor   *janitor.HostJanitor
	Logger    *slog.Logger
	Metrics   *telemetry.ComputeMetrics

	initOnce sync.Once
	client   *nodelink.Client
	queue    *store.WorkQueue[reconcileKey]

	cacheMu         sync.RWMutex
	sandboxes       map[string]model.Sandbox
	networks        map[string]model.Network
	endpoints       map[string]model.NetworkEndpoint
	volumes         map[string]model.Volume
	volumeSnapshots map[string]model.VolumeSnapshot
	attachments     map[string]model.VolumeAttachment
	portForwards    map[string]model.PortForward
	artifacts       map[string]model.Artifact
	nodes           map[string]model.Node
	selfNode        model.Node
	lastRV          int64

	// Node-local runtime bookkeeping.
	localMu                 sync.Mutex
	acquiredArtifacts       map[string]string   // sandboxID -> artifact digest
	activeMigrations        map[string]struct{} // migrationID -> active
	activeSandboxMigrations map[string]int      // sandboxID -> active migration refcount
	startupScriptDone       map[string]struct{} // sandboxID -> startup script already executed

	watchMu     sync.Mutex
	watchCancel context.CancelFunc
	watchWG     sync.WaitGroup
}

// New constructs a nodeagent Agent with the provided configuration.
// Callers may attach CRI, CNI, Artifacts, Volumes, Janitor, Logger, and Metrics
// before invoking Run.
func New(cfg Config) *Agent {
	a := &Agent{
		Config: cfg,
	}
	a.ensureInit()
	return a
}

func (a *Agent) ensureInit() {
	a.initOnce.Do(func() {
		a.Config = a.Config.withDefaults()
		if a.Logger == nil {
			a.Logger = slog.Default()
		}
		if a.CRI == nil {
			a.CRI = cri.NewRegistry()
		}
		a.queue = store.NewWorkQueue[reconcileKey]()
		a.sandboxes = make(map[string]model.Sandbox)
		a.networks = make(map[string]model.Network)
		a.endpoints = make(map[string]model.NetworkEndpoint)
		a.volumes = make(map[string]model.Volume)
		a.volumeSnapshots = make(map[string]model.VolumeSnapshot)
		a.attachments = make(map[string]model.VolumeAttachment)
		a.portForwards = make(map[string]model.PortForward)
		a.artifacts = make(map[string]model.Artifact)
		a.nodes = make(map[string]model.Node)
		a.acquiredArtifacts = make(map[string]string)
		a.activeMigrations = make(map[string]struct{})
		a.activeSandboxMigrations = make(map[string]int)
		a.startupScriptDone = make(map[string]struct{})

		a.client = nodelink.NewClient(nodelink.ClientConfig{
			NodeID:             a.Config.NodeID,
			Logger:             a.Logger,
			EndpointAuthorizer: a.authorizeTunnelEndpoints,
		})
		a.registerStreamHandlers()
	})
}

// Client returns the underlying nodelink.Client (initialized on New or Run).
func (a *Agent) Client() *nodelink.Client {
	a.ensureInit()
	return a.client
}

// Run starts the nodeagent control loops and blocks until ctx is cancelled or
// a fatal error occurs.
func (a *Agent) Run(ctx context.Context) error {
	a.ensureInit()

	if strings.TrimSpace(a.Config.NodeID) == "" {
		return errors.New("nodeagent: Config.NodeID is required")
	}
	if a.Config.PipeConn == nil && strings.TrimSpace(a.Config.ControlPlaneURL) == "" {
		return errors.New("nodeagent: either Config.PipeConn or Config.ControlPlaneURL is required")
	}

	// Restore disk-scanned artifact refcounts before any GC/eviction can run.
	if a.Artifacts != nil && strings.TrimSpace(a.Config.StateDir) != "" {
		sandboxesDir := filepath.Join(a.Config.StateDir, "sandboxes")
		if refs, err := a.Artifacts.ScanRefs(sandboxesDir); err != nil {
			a.Logger.Warn("nodeagent artifact ref scan failed", slog.String("error", err.Error()))
		} else {
			a.Logger.Info("nodeagent scanned artifact refs", slog.Int("referenced_digests", len(refs)))
		}
	}

	g, gctx := errgroup.WithContext(ctx)

	// Shut down queue and client cleanly when root group context finishes.
	go func() {
		<-gctx.Done()
		a.stopWatch()
		a.queue.ShutDown()
		_ = a.client.Close()
	}()

	// 1. Connect to control plane (Pipe or WebSocket) + Register + ListSnapshot + Watch.
	if a.Config.PipeConn != nil {
		if err := a.client.ConnectPipe(gctx, a.Config.PipeConn); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("nodeagent connect pipe: %w", err)
		}
		if err := a.onConnected(gctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("nodeagent initial sync: %w", err)
		}
		g.Go(func() error {
			return a.runWatchLoop(gctx)
		})
	} else {
		g.Go(func() error {
			err := a.client.RunWebSocket(gctx, a.Config.ControlPlaneURL, a.Config.Token, a.Config.TLSConfig, func(connCtx context.Context) error {
				if err := a.onConnected(connCtx); err != nil {
					return err
				}
				a.startSessionWatch(gctx)
				return nil
			})
			if errors.Is(err, context.Canceled) && gctx.Err() != nil {
				return nil
			}
			return err
		})
	}

	// 2. Periodic NodeLease renewer + ActualUsage telemetry updater.
	g.Go(func() error {
		return a.runLeaseLoop(gctx)
	})

	// 3. Level-triggered WorkQueue reconciliation loop.
	g.Go(func() error {
		return a.runReconcileLoop(gctx)
	})

	// 4. Periodic runtime liveness loop for restart_policy enforcement.
	g.Go(func() error {
		return a.runLivenessLoop(gctx)
	})

	// 5. Periodic HostJanitor sweep loop.
	if a.Janitor != nil {
		g.Go(func() error {
			return a.runJanitorLoop(gctx)
		})
	}

	err := g.Wait()
	a.stopWatch()
	a.watchWG.Wait()
	if err != nil && !errors.Is(err, context.Canceled) && ctx.Err() == nil {
		return err
	}
	return nil
}

func (a *Agent) onConnected(ctx context.Context) error {
	node := a.buildNodeRegistration(ctx)
	regResp, err := a.client.Register(ctx, node)
	if err != nil {
		return fmt.Errorf("register node: %w", err)
	}

	a.cacheMu.Lock()
	a.selfNode = regResp.Node
	a.nodes[regResp.Node.ID] = regResp.Node
	needSnapshot := a.lastRV == 0
	a.cacheMu.Unlock()

	a.recordAllocatableMetrics(node.Status.Allocatable)

	// Renew lease immediately upon connection so the node transitions Ready without waiting 5s.
	if _, err := a.client.RenewLease(ctx, a.Config.NodeID, a.Config.LeaseDurationSec); err != nil {
		a.Logger.Warn("nodeagent initial lease renewal failed", slog.String("error", err.Error()))
	}

	if needSnapshot {
		if err := a.syncSnapshot(ctx); err != nil {
			return fmt.Errorf("list initial snapshot: %w", err)
		}
	}
	return nil
}

func (a *Agent) buildNodeRegistration(ctx context.Context) model.Node {
	capVec, allocVec, usageVec := ProbeHostCapacityWithReserved(a.Config.StateDir, a.Config.SystemReserved)
	caps := a.CRI.Capabilities(ctx)

	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = a.Config.NodeName
	}

	labels := make(map[string]string, len(a.Config.Labels))
	for k, v := range a.Config.Labels {
		labels[k] = v
	}

	wgPubKey := a.Config.WireGuardPubKey
	if wgPubKey == "" && a.CNI != nil {
		wgPubKey = a.CNI.WireGuardPublicKey()
	}

	return model.Node{
		ObjectMeta: model.ObjectMeta{
			ID:     a.Config.NodeID,
			Name:   a.Config.NodeName,
			Labels: labels,
		},
		Spec: model.NodeSpec{
			PoolID: a.Config.PoolID,
			Labels: labels,
		},
		Status: model.NodeStatus{
			Phase:             "Ready",
			Capacity:          capVec,
			Allocatable:       allocVec,
			ActualUsage:       usageVec,
			Runtimes:          caps,
			WireGuardPubKey:   wgPubKey,
			WireGuardEndpoint: a.Config.WireGuardEndpoint,
			Arch:              runtime.GOARCH,
			OS:                runtime.GOOS,
			KernelVersion:     probeKernelVersion(),
			AgentVersion:      a.Config.AgentVersion,
			Hostname:          hostname,
			IPAddress:         a.Config.IPAddress,
		},
	}
}

func (a *Agent) syncSnapshot(ctx context.Context) error {
	snap, err := a.client.ListSnapshot(ctx, nodelink.DefaultNodeWatchKinds(), true)
	if err != nil {
		return err
	}

	a.cacheMu.Lock()
	a.sandboxes = make(map[string]model.Sandbox)
	a.networks = make(map[string]model.Network)
	a.endpoints = make(map[string]model.NetworkEndpoint)
	a.volumes = make(map[string]model.Volume)
	a.volumeSnapshots = make(map[string]model.VolumeSnapshot)
	a.attachments = make(map[string]model.VolumeAttachment)
	a.portForwards = make(map[string]model.PortForward)
	a.artifacts = make(map[string]model.Artifact)
	a.nodes = make(map[string]model.Node)

	var enqueue []reconcileKey
	var needNetwork bool

	for kind, rawList := range snap.Items {
		for _, raw := range rawList {
			switch kind {
			case model.KindSandbox:
				var obj model.Sandbox
				if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
					a.sandboxes[obj.ID] = obj
					enqueue = append(enqueue, reconcileKey{kind: keySandbox, id: obj.ID})
					needNetwork = true
				}
			case model.KindNetwork:
				var obj model.Network
				if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
					a.networks[obj.ID] = obj
					needNetwork = true
				}
			case model.KindNetworkEndpoint:
				var obj model.NetworkEndpoint
				if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
					a.endpoints[obj.ID] = obj
					needNetwork = true
					if obj.Spec.SandboxID != "" {
						enqueue = append(enqueue, reconcileKey{kind: keySandbox, id: obj.Spec.SandboxID})
					}
				}
			case model.KindVolume:
				var obj model.Volume
				if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
					a.volumes[obj.ID] = obj
					enqueue = append(enqueue, reconcileKey{kind: keyVolume, id: obj.ID})
				}
			case model.KindVolumeSnapshot:
				var obj model.VolumeSnapshot
				if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
					a.volumeSnapshots[obj.ID] = obj
					enqueue = append(enqueue, reconcileKey{kind: keyVolumeSnapshot, id: obj.ID})
				}
			case model.KindVolumeAttachment:
				var obj model.VolumeAttachment
				if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
					a.attachments[obj.ID] = obj
					if obj.Spec.SandboxID != "" {
						enqueue = append(enqueue, reconcileKey{kind: keySandbox, id: obj.Spec.SandboxID})
					}
				}
			case model.KindPortForward:
				var obj model.PortForward
				if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
					a.portForwards[obj.ID] = obj
					needNetwork = true
				}
			case model.KindArtifact:
				var obj model.Artifact
				if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
					a.artifacts[obj.ID] = obj
					enqueue = append(enqueue, reconcileKey{kind: keyArtifact, id: obj.ID})
				}
			case model.KindNode:
				var obj model.Node
				if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
					a.nodes[obj.ID] = obj
					if obj.ID == a.Config.NodeID {
						a.selfNode = obj
					}
					needNetwork = true
				}
			}
		}
	}

	if snap.ResourceVersion > a.lastRV {
		a.lastRV = snap.ResourceVersion
	}
	a.cacheMu.Unlock()

	if needNetwork {
		a.queue.Add(reconcileKey{kind: keyNetwork, id: "all"})
	}
	for _, k := range enqueue {
		a.queue.Add(k)
	}
	return nil
}

func (a *Agent) startSessionWatch(parentCtx context.Context) {
	a.stopWatch()
	wCtx, cancel := context.WithCancel(parentCtx)
	a.watchMu.Lock()
	a.watchCancel = cancel
	a.watchMu.Unlock()

	a.watchWG.Add(1)
	go func() {
		defer a.watchWG.Done()
		defer cancel()
		_ = a.consumeWatchOnce(wCtx)
	}()
}

func (a *Agent) stopWatch() {
	a.watchMu.Lock()
	cancel := a.watchCancel
	a.watchCancel = nil
	a.watchMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *Agent) runWatchLoop(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := a.consumeWatchOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if errors.Is(err, nodelink.ErrClientClosed) || errors.Is(err, nodelink.ErrNodeNotConnected) {
				return nil
			}
			a.Logger.Warn("nodeagent watch ended; resyncing", slog.String("error", err.Error()))
		}
		if err := a.syncSnapshot(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
}

func (a *Agent) consumeWatchOnce(ctx context.Context) error {
	a.cacheMu.RLock()
	sinceRV := a.lastRV
	a.cacheMu.RUnlock()

	evCh, err := a.client.Watch(ctx, nodelink.DefaultNodeWatchKinds(), sinceRV)
	if err != nil {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-evCh:
			if !ok {
				return nil
			}
			if ev.Type == store.WatchEventClosed {
				// Slow consumer evicted; re-list snapshot to catch up cleanly.
				if err := a.syncSnapshot(ctx); err != nil {
					return err
				}
				return nil
			}
			a.applyWatchEvent(ev)
		}
	}
}

func (a *Agent) applyWatchEvent(ev model.WatchEvent) {
	a.cacheMu.Lock()
	if ev.ResourceVersion > a.lastRV {
		a.lastRV = ev.ResourceVersion
	}

	var enqueue []reconcileKey
	var needNetwork bool

	switch ev.Kind {
	case model.KindSandbox:
		if ev.Type == model.WatchEventDeleted {
			delete(a.sandboxes, ev.ObjectID)
			if ev.ObjectID != "" {
				enqueue = append(enqueue, reconcileKey{kind: keySandbox, id: ev.ObjectID})
			}
			needNetwork = true
		} else {
			var obj model.Sandbox
			if json.Unmarshal(ev.Object, &obj) == nil && obj.ID != "" {
				a.sandboxes[obj.ID] = obj
				enqueue = append(enqueue, reconcileKey{kind: keySandbox, id: obj.ID})
				needNetwork = true
			}
		}

	case model.KindNetwork:
		if ev.Type == model.WatchEventDeleted {
			delete(a.networks, ev.ObjectID)
		} else {
			var obj model.Network
			if json.Unmarshal(ev.Object, &obj) == nil && obj.ID != "" {
				a.networks[obj.ID] = obj
			}
		}
		needNetwork = true

	case model.KindNetworkEndpoint:
		if ev.Type == model.WatchEventDeleted {
			if prev, ok := a.endpoints[ev.ObjectID]; ok && prev.Spec.SandboxID != "" {
				enqueue = append(enqueue, reconcileKey{kind: keySandbox, id: prev.Spec.SandboxID})
			}
			delete(a.endpoints, ev.ObjectID)
		} else {
			var obj model.NetworkEndpoint
			if json.Unmarshal(ev.Object, &obj) == nil && obj.ID != "" {
				a.endpoints[obj.ID] = obj
				if obj.Spec.SandboxID != "" {
					enqueue = append(enqueue, reconcileKey{kind: keySandbox, id: obj.Spec.SandboxID})
				}
			}
		}
		needNetwork = true

	case model.KindVolume:
		if ev.Type == model.WatchEventDeleted {
			delete(a.volumes, ev.ObjectID)
		} else {
			var obj model.Volume
			if json.Unmarshal(ev.Object, &obj) == nil && obj.ID != "" {
				a.volumes[obj.ID] = obj
				enqueue = append(enqueue, reconcileKey{kind: keyVolume, id: obj.ID})
			}
		}

	case model.KindVolumeSnapshot:
		if ev.Type == model.WatchEventDeleted {
			delete(a.volumeSnapshots, ev.ObjectID)
		} else {
			var obj model.VolumeSnapshot
			if json.Unmarshal(ev.Object, &obj) == nil && obj.ID != "" {
				a.volumeSnapshots[obj.ID] = obj
				enqueue = append(enqueue, reconcileKey{kind: keyVolumeSnapshot, id: obj.ID})
			}
		}

	case model.KindVolumeAttachment:
		if ev.Type == model.WatchEventDeleted {
			if prev, ok := a.attachments[ev.ObjectID]; ok && prev.Spec.SandboxID != "" {
				enqueue = append(enqueue, reconcileKey{kind: keySandbox, id: prev.Spec.SandboxID})
			}
			delete(a.attachments, ev.ObjectID)
		} else {
			var obj model.VolumeAttachment
			if json.Unmarshal(ev.Object, &obj) == nil && obj.ID != "" {
				a.attachments[obj.ID] = obj
				if obj.Spec.SandboxID != "" {
					enqueue = append(enqueue, reconcileKey{kind: keySandbox, id: obj.Spec.SandboxID})
				}
			}
		}

	case model.KindPortForward:
		if ev.Type == model.WatchEventDeleted {
			delete(a.portForwards, ev.ObjectID)
		} else {
			var obj model.PortForward
			if json.Unmarshal(ev.Object, &obj) == nil && obj.ID != "" {
				a.portForwards[obj.ID] = obj
			}
		}
		needNetwork = true

	case model.KindArtifact:
		if ev.Type == model.WatchEventDeleted {
			delete(a.artifacts, ev.ObjectID)
		} else {
			var obj model.Artifact
			if json.Unmarshal(ev.Object, &obj) == nil && obj.ID != "" {
				a.artifacts[obj.ID] = obj
				enqueue = append(enqueue, reconcileKey{kind: keyArtifact, id: obj.ID})
			}
		}

	case model.KindNode:
		if ev.Type == model.WatchEventDeleted {
			delete(a.nodes, ev.ObjectID)
		} else {
			var obj model.Node
			if json.Unmarshal(ev.Object, &obj) == nil && obj.ID != "" {
				a.nodes[obj.ID] = obj
				if obj.ID == a.Config.NodeID {
					a.selfNode = obj
				}
			}
		}
		needNetwork = true
	}

	a.cacheMu.Unlock()

	if needNetwork {
		a.queue.Add(reconcileKey{kind: keyNetwork, id: "all"})
	}
	for _, k := range enqueue {
		a.queue.Add(k)
	}
}

func (a *Agent) runLeaseLoop(ctx context.Context) error {
	ticker := time.NewTicker(a.Config.LeaseInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if _, err := a.client.RenewLease(ctx, a.Config.NodeID, a.Config.LeaseDurationSec); err != nil {
				if !errors.Is(err, nodelink.ErrNodeNotConnected) && !errors.Is(err, context.Canceled) {
					a.Logger.Warn("nodeagent lease renewal failed", slog.String("error", err.Error()))
				}
				continue
			}
			a.reportActualUsage(ctx)
		}
	}
}

// reportActualUsage updates NodeStatus.ActualUsage (and fresh Capacity/Allocatable)
// without ever touching NodeStatus.Allocated (which is owned exclusively by the scheduler).
func (a *Agent) reportActualUsage(ctx context.Context) {
	capVec, allocVec, usageVec := ProbeHostCapacityWithReserved(a.Config.StateDir, a.Config.SystemReserved)
	a.recordAllocatableMetrics(allocVec)

	a.cacheMu.RLock()
	self := a.selfNode
	a.cacheMu.RUnlock()

	if self.ID == "" || self.ResourceVersion == 0 {
		return
	}

	nextStatus := self.Status
	nextStatus.Capacity = capVec
	nextStatus.Allocatable = allocVec
	nextStatus.ActualUsage = usageVec
	if nextStatus.WireGuardPubKey == "" && a.CNI != nil {
		nextStatus.WireGuardPubKey = a.CNI.WireGuardPublicKey()
	}
	if nextStatus.WireGuardEndpoint == "" && a.Config.WireGuardEndpoint != "" {
		nextStatus.WireGuardEndpoint = a.Config.WireGuardEndpoint
	}
	// Explicitly preserve nextStatus.Allocated untouched from self.Status.Allocated.

	newRV, err := a.client.ReportStatus(ctx, model.KindNode, a.Config.NodeID, self.ResourceVersion, nextStatus, nextStatus.Phase)
	if err != nil {
		if !errors.Is(err, store.ErrConflict) && !errors.Is(err, nodelink.ErrNodeNotConnected) && !errors.Is(err, context.Canceled) {
			a.Logger.Debug("nodeagent actual usage status update failed", slog.String("error", err.Error()))
		}
		return
	}

	a.cacheMu.Lock()
	if a.selfNode.ResourceVersion == self.ResourceVersion {
		a.selfNode.ResourceVersion = newRV
		a.selfNode.Status = nextStatus
		a.nodes[a.Config.NodeID] = a.selfNode
	}
	a.cacheMu.Unlock()
}

func (a *Agent) recordAllocatableMetrics(alloc model.ResourceVector) {
	if a.Metrics == nil || a.Metrics.NodeAllocatable == nil {
		return
	}
	a.Metrics.NodeAllocatable.Set(float64(alloc.MilliVCPU), a.Config.NodeID, "milli_vcpu")
	a.Metrics.NodeAllocatable.Set(float64(alloc.MemoryMB), a.Config.NodeID, "memory_mb")
	a.Metrics.NodeAllocatable.Set(float64(alloc.DiskMB), a.Config.NodeID, "disk_mb")
}

func (a *Agent) runReconcileLoop(ctx context.Context) error {
	for {
		key, ok := a.queue.Get(ctx)
		if !ok {
			return nil
		}
		start := time.Now()
		err := a.reconcileKey(ctx, key)
		dur := time.Since(start).Seconds()

		if a.Metrics != nil {
			if a.Metrics.ReconcileDurationSeconds != nil {
				a.Metrics.ReconcileDurationSeconds.Observe(dur, "nodeagent_"+string(key.kind))
			}
			if a.Metrics.ReconcileTotal != nil {
				res := "ok"
				if err != nil {
					res = "error"
				}
				a.Metrics.ReconcileTotal.Inc("nodeagent_"+string(key.kind), res)
			}
		}

		if err != nil {
			if ctx.Err() == nil {
				a.Logger.Warn("nodeagent reconcile error; requeuing",
					slog.String("kind", string(key.kind)),
					slog.String("id", key.id),
					slog.String("error", err.Error()),
				)
				a.queue.AddRateLimited(key)
			}
		} else {
			a.queue.Forget(key)
		}
		a.queue.Done(key)
	}
}

func (a *Agent) runLivenessLoop(ctx context.Context) error {
	ticker := time.NewTicker(a.Config.HealthCheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			a.checkSandboxLiveness(ctx)
		}
	}
}

func (a *Agent) checkSandboxLiveness(ctx context.Context) {
	a.cacheMu.RLock()
	candidates := make([]model.Sandbox, 0, len(a.sandboxes))
	for _, sbx := range a.sandboxes {
		if sbx.Binding == nil || sbx.Binding.NodeID != a.Config.NodeID {
			continue
		}
		if sbx.IsDeleting() {
			continue
		}
		if sbx.Spec.DesiredState != model.DesiredStateRunning && sbx.Spec.DesiredState != "" {
			continue
		}
		candidates = append(candidates, sbx)
	}
	a.cacheMu.RUnlock()

	for _, sbx := range candidates {
		a.localMu.Lock()
		migrating := a.activeSandboxMigrations[sbx.ID] > 0
		a.localMu.Unlock()
		if migrating {
			continue
		}
		rt, ok := a.CRI.Get(sbx.Spec.Runtime)
		if !ok {
			continue
		}
		st, err := rt.Status(ctx, sbx.ID)
		if err == nil && st.State == cri.StateRunning {
			continue
		}
		if err != nil && !errors.Is(err, cri.ErrNotFound) {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(sbx.Spec.RestartPolicy), "never") {
			if sbx.Status.Phase != "Failed" || sbx.Status.Reason != "Exited" {
				next := sbx.Status
				next.Phase = "Failed"
				next.Reason = "Exited"
				next.Message = "sandbox runtime exited with restart_policy=Never"
				now := time.Now().UTC()
				next.StoppedAt = &now
				_ = a.reportSandboxStatus(ctx, sbx, next)
			}
			continue
		}
		a.queue.Add(reconcileKey{kind: keySandbox, id: sbx.ID})
	}
}

func (a *Agent) runJanitorLoop(ctx context.Context) error {
	ticker := time.NewTicker(a.Config.JanitorInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			active := a.currentActiveSet()
			_ = a.Janitor.Sweep(ctx, active)
		}
	}
}

func (a *Agent) currentActiveSet() janitor.ActiveSet {
	a.cacheMu.RLock()
	sbxIDs := make(map[string]struct{}, len(a.sandboxes))
	for id, sbx := range a.sandboxes {
		if !sbx.IsDeleting() {
			sbxIDs[id] = struct{}{}
		}
	}
	for _, ep := range a.endpoints {
		if !ep.IsDeleting() && ep.Spec.NodeID == a.Config.NodeID && ep.Spec.SandboxID != "" {
			sbxIDs[ep.Spec.SandboxID] = struct{}{}
		}
	}
	vnis := make(map[string]struct{}, len(a.networks))
	for _, nw := range a.networks {
		if !nw.IsDeleting() && nw.Spec.VNI > 0 {
			vnis[strconv.FormatUint(uint64(nw.Spec.VNI), 10)] = struct{}{}
		}
	}
	a.cacheMu.RUnlock()

	a.localMu.Lock()
	migIDs := make(map[string]struct{}, len(a.activeMigrations))
	for id := range a.activeMigrations {
		migIDs[id] = struct{}{}
	}
	a.localMu.Unlock()

	return janitor.ActiveSet{
		SandboxIDs:   sbxIDs,
		NetworkVNIs:  vnis,
		MigrationIDs: migIDs,
	}
}

func (a *Agent) chunkFetcher() csi.ChunkFetcher {
	if a.Config.ChunkFetcher != nil {
		return a.Config.ChunkFetcher
	}
	return csi.ChunkFetcherFunc(func(ctx context.Context, art model.Artifact, chunkHash string) (io.ReadCloser, error) {
		base := strings.TrimRight(strings.TrimSpace(a.Config.ArtifactBaseURL), "/")
		var url string
		if base != "" {
			url = fmt.Sprintf("%s/api/v1/artifacts/%s/chunks/%s", base, art.ID, chunkHash)
		} else if strings.TrimSpace(art.Spec.SourceURL) != "" {
			url = strings.TrimSpace(art.Spec.SourceURL)
		} else {
			return nil, fmt.Errorf("nodeagent: no ArtifactBaseURL or SourceURL configured for artifact %s", art.ID)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		if a.Config.Token != "" {
			req.Header.Set("Authorization", "Bearer "+a.Config.Token)
		}
		resp, err := a.Config.HTTPClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("fetch artifact chunk %s: HTTP %d", chunkHash, resp.StatusCode)
		}
		return resp.Body, nil
	})
}

func (a *Agent) acquireSandboxArtifact(sandboxID, digest string) {
	if a.Artifacts == nil || digest == "" {
		return
	}
	a.localMu.Lock()
	defer a.localMu.Unlock()
	if prev, ok := a.acquiredArtifacts[sandboxID]; ok {
		if prev == digest {
			return
		}
		a.Artifacts.Release(prev)
	}
	if err := a.Artifacts.Acquire(digest); err == nil {
		a.acquiredArtifacts[sandboxID] = digest
	}
}

func (a *Agent) releaseSandboxArtifact(sandboxID string) {
	if a.Artifacts == nil {
		return
	}
	a.localMu.Lock()
	digest, ok := a.acquiredArtifacts[sandboxID]
	if ok {
		delete(a.acquiredArtifacts, sandboxID)
	}
	a.localMu.Unlock()
	if ok && digest != "" {
		a.Artifacts.Release(digest)
	}
}
